import { useEffect } from 'react';
import { useQueryClient, type QueryClient } from '@tanstack/react-query';
import { api, errMsg, hasDesktopBridge } from '../lib/api';
import {
  checkedReleaseTag, compareSemver, formatVersionTag, hasKnownSemverVersion, isAppBundleManagedNode, isUpdateStateActive,
  shouldClearDesktopPending, summarizeFleetUpdates, type MatchedDesktopAsset,
} from '../pages/settings/settingsHelpers';
import { toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import { useDesktopLocalUpdate, useFleetUpdates } from './queries';

export async function applyDesktopRelease(qc: QueryClient, asset: MatchedDesktopAsset, baselineUpdatedAt: number) {
  // Claim the approved update before the first await, including under StrictMode.
  useWorkbenchStore.setState({
    pendingAutoDesktopUpdate: null,
    desktopUpdatePending: { inFlight: true, awaitingTransition: false, baselineUpdatedAt },
  });
  try {
    const { version, assetName, assetUrl, sha256 } = asset;
    const next = await api.applyDesktopUpdate({ version, assetName, assetUrl, sha256 });
    await qc.cancelQueries({ queryKey: ['desktop-local-update'] });
    qc.setQueryData(['desktop-local-update'], next);
    useWorkbenchStore.setState({
      desktopUpdatePending: next.state === 'idle' ? {
        inFlight: false, awaitingTransition: true, baselineUpdatedAt: Math.max(baselineUpdatedAt, next.updatedAt ?? 0),
      } : null,
    });
    toast(`正在更新桌面端至 ${formatVersionTag(version)}`);
  } catch (error) {
    useWorkbenchStore.setState({ desktopUpdatePending: null });
    toast(errMsg(error), 'err');
    void qc.invalidateQueries({ queryKey: ['desktop-local-update'] });
  }
}

/** Keep the approved job alive across route changes and the Hub restart. */
export function useCoordinatedDesktopUpdate() {
  const qc = useQueryClient();
  const rollout = useWorkbenchStore((s) => s.pendingAutoDesktopUpdate);
  const pending = useWorkbenchStore((s) => s.desktopUpdatePending);
  const enabled = !!(rollout || pending) && hasDesktopBridge();
  const fleet = useFleetUpdates(enabled && !!rollout, enabled && !!rollout).data;
  const desktop = useDesktopLocalUpdate(enabled, enabled).data;

  useEffect(() => {
    if (!enabled) return;
    // A restarted Hub may have no release cache or a failed first check.
    // Use the approved release only for this rollout until a live check succeeds.
    const hasLiveRelease = Boolean(checkedReleaseTag(fleet?.latest));
    const current = fleet && rollout && !hasLiveRelease ? {
      ...fleet,
      latest: rollout.release,
      nodes: fleet.nodes.map((node) => ({
        ...node,
        updateAvailable: hasKnownSemverVersion(node.currentVersion) && compareSemver(node.currentVersion, rollout.version) < 0,
      })),
    } : fleet;
    const summary = summarizeFleetUpdates(current, desktop);
    if (shouldClearDesktopPending(pending, desktop, summary)) {
      useWorkbenchStore.setState({ desktopUpdatePending: null });
    }
    if (!rollout || !fleet || useWorkbenchStore.getState().pendingAutoDesktopUpdate !== rollout) return;
    const job = fleet.fleetJob;
    if (job && job.id !== rollout.jobId) {
      // An older poll can race the acceptance response. History proves the
      // approved job actually ended and was superseded by another client.
      if (fleet.history?.some((previous) => previous.id === rollout.jobId)) {
        useWorkbenchStore.setState({ pendingAutoDesktopUpdate: null });
        toast('全网更新已切换批次，请单独确认桌面端更新');
      }
      return;
    }
    // Runners can connect or disconnect between confirmation and Hub selection.
    const runnerIds = job?.machineIds?.filter((id) => id !== job.hubMachineId) ?? rollout.runnerIds;
    const failed = Object.keys(job?.failures ?? {});
    const onlyRemoteFailed = !!job && job.target === 'all' && failed.length > 0 &&
      failed.every((id) => id !== job.hubMachineId && runnerIds.includes(id));
    if (((job?.state === 'failed' || job?.state === 'partial') && !onlyRemoteFailed) ||
        (summary.latestTag && summary.latestTag !== rollout.version)) {
      useWorkbenchStore.setState({ pendingAutoDesktopUpdate: null });
      toast('全网更新未完成或版本已变化，已取消桌面端自动更新', 'err');
      return;
    }
    const restarted = !job && hasKnownSemverVersion(fleet.hubVersion) &&
      compareSemver(fleet.hubVersion, rollout.version) >= 0 && summary.updatableFleetNodes.length === 0;
    if (job?.state !== 'succeeded' && !restarted &&
        !(onlyRemoteFailed && (job?.state === 'partial' || job?.state === 'failed'))) return;
    if (!desktop || !summary.hasCheckedRelease) return;
    // A missing or offline Runner can disappear from the actionable list during restart.
    const runnersReady = runnerIds.every((id) =>
      (onlyRemoteFailed && failed.includes(id)) ||
      fleet.nodes.some((node) =>
        !node.isPrimaryHub && node.machineId === id && hasKnownSemverVersion(node.currentVersion) &&
        compareSemver(node.currentVersion, rollout.version) >= 0,
      ));
    if (!runnersReady) return;
    // The active desktop profile may have resolved after the fleet request was submitted.
    const localId = summary.localDesktopId;
    const bundleUpdated = localId && runnerIds.includes(localId) &&
      fleet.nodes.some((n) => n.machineId === localId && isAppBundleManagedNode(n));
    if (bundleUpdated || isUpdateStateActive(desktop.state) || !summary.desktopUpdateAvailable) {
      useWorkbenchStore.setState({ pendingAutoDesktopUpdate: null });
    } else if (summary.desktopCanApply && summary.desktopMatchedAsset) {
      void applyDesktopRelease(qc, summary.desktopMatchedAsset, desktop.updatedAt);
    }
  }, [enabled, rollout, pending, fleet, desktop, qc]);
}
