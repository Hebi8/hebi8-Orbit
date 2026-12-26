import { createContext, useCallback, useContext, useEffect, useId, useMemo, useRef, useSyncExternalStore } from 'react';
import { useMutation, useQueries, useQuery, useQueryClient, type Query, type QueryClient, type UseQueryResult } from '@tanstack/react-query';
import type {
  Adapter, BootstrapResponse, BusBackplaneResponse, ChildTaskView, CreateChildTaskRequest, EventRecord,
  GoalTrailView, Hebi8InboxAckRequest, Hebi8MainResponse, ListChildrenResponse, MachineView, ProjectView,
  RecordContextDecisionRequest, TaskSummary, TaskTimelineResponse, UpdateTaskMCPsResponse,
} from '../generated/protocol';
import {
  api, ApiError, errMsg, hasDesktopBridge, getStoredClientToken, getStoredDevToken,
  readBootSnapshot, setStoredClientToken, setStoredDevToken, workOffline,
} from '../lib/api';
import { isPreview, workspaceKey } from '../preview/mode';
import {
  readBootSnapshotMeta,
  readHebi8Main,
  readHebi8MainMeta,
  readProjectTaskEntryMeta,
  readProjectTasks,
  readTimelineMeta,
  saveBootSnapshot,
  saveHebi8Main,
  saveProjectTasks,
  snapshotWriter,
  watchTimeline,
} from '../lib/viewCache';
import { mergeApprovalsListMonotonic } from '../lib/approvalCache';
import { reportSnapshotQuery, unregisterSnapshot } from '../lib/freshness';
import { pipelineMark } from '../lib/bus';
import {
  TIMELINE_INLINE_RECENT_TURNS,
  attemptWatchRegistry,
  bindAttemptRawSyncToQueryClient,
  mergeAttemptRawEvents,
  type AttemptRawSyncController,
  type BoundAttemptRawSync,
} from '../lib/attemptStream';
import { isAttemptLive } from '../lib/format';
import { isDesktopRemoteViewerOnly, readDesktopLocalMachineIdMeta, resolveClientLocalMachineId } from '../lib/ide';
import { getPreferredIDEWriteSeq, hasPendingPreferredIDEWrite } from '../lib/idePreference';
import { normalizeMCPNames, parseMCPNamesCSV } from '../lib/mcp';
import { toast, useResting, useWorkbenchStore } from '../store/useWorkbenchStore';

export const BUS_KEY = workspaceKey('bus');
// Only a live bootstrap authorizes writes, seen watermarks and telemetry.
export const WorkspaceReady = createContext(true);

export function useWorkReadOnly(displayOnly = false) {
  const ready = useContext(WorkspaceReady);
  const resting = useResting();
  const offline = useWorkbenchStore(workOffline);
  return displayOnly || !ready || resting || offline || navigator.onLine === false;
}

// Run the API's live write guard immediately. An offline mutation must never pause and replay.
const liveMutation = { networkMode: 'always', retry: false } as const;

function unauthorized(error: unknown) {
  return error instanceof ApiError && error.status === 401;
}

function snapshotOptions<T>(read: () => T | undefined) {
  const recovering = ({ state }: Query<T>) =>
    state.status === 'error' && !unauthorized(state.error) && (state.data !== undefined || read() !== undefined);
  return {
    placeholderData: read,
    retry: (count: number, error: Error) => count < 1 && !unauthorized(error),
    refetchOnWindowFocus: recovering,
    refetchInterval: (query: Query<T>): number | false => recovering(query) ? 15_000 : false,
  };
}

// TanStack drops placeholderData after a failed fetch. Keep the saved view
// outside the QueryClient so it never acquires an authenticated cursor or freshness.
function displayQuery<T>(query: UseQueryResult<T>, read: () => T | undefined, ready = true) {
  if ((ready && !query.isError) || unauthorized(query.error)) return query;
  const data = query.data ?? read();
  if (data === undefined) return query;
  return { ...query, data, isPlaceholderData: true, isLoadingError: false };
}

function useTrackSnapshotQuery(
  trackingKey: string,
  query: { isError: boolean; error: unknown; isPlaceholderData: boolean; data: unknown },
  savedAt: number | null,
  enabled = true,
) {
  const observerId = `${trackingKey}#${useId()}`;
  const mode: 'initial' | 'fallback' | null = !enabled
    ? null
    : query.isError && !unauthorized(query.error) && query.data !== undefined
      ? 'fallback'
      : query.isPlaceholderData && query.data !== undefined
        ? 'initial'
        : null;
  useEffect(() => {
    if (!mode) {
      unregisterSnapshot(observerId);
      return;
    }
    reportSnapshotQuery(observerId, { mode, savedAt });
    return () => {
      unregisterSnapshot(observerId);
    };
  }, [observerId, mode, savedAt]);
}

export function busScope(boot: BootstrapResponse) {
  return [BUS_KEY, boot.setup?.discoveryId || boot.workspaceName, boot.setup?.hubOrigin] as const;
}

function subscribeVisibility(notify: () => void) {
  document.addEventListener('visibilitychange', notify);
  return () => document.removeEventListener('visibilitychange', notify);
}

export function usePageVisible() {
  return useSyncExternalStore(subscribeVisibility, () => !document.hidden, () => false);
}

// Hidden observers go inactive. Enabling a stale observer reconciles exactly once on return.
export function useBusQuery<T>(key: readonly unknown[], read: () => Promise<T>, active: boolean, interval: number | false = 30_000) {
  const visible = usePageVisible();
  const ready = useContext(WorkspaceReady);
  return useQuery({
    queryKey: key, queryFn: read, enabled: ready && active && visible, staleTime: 0, retry: false,
    refetchInterval: ready && active && visible && interval, refetchOnWindowFocus: false, refetchOnReconnect: false,
    networkMode: 'always',
  });
}

export function refreshBus(qc: QueryClient, boot?: BootstrapResponse, options?: { force?: boolean }) {
  const force = Boolean(options?.force);
  return qc.invalidateQueries({
    queryKey: boot ? busScope(boot) : [BUS_KEY],
    refetchType: force || !document.hidden ? 'active' : 'none',
  });
}

export type BackplaneSample = BusBackplaneResponse & { retainedAt?: Record<string, number> };

// Partial daemon failures are HTTP 200. Preserve only previously observed sections and
// their actual sampling times. Counts absent from this sample remain unknown.
export function retainBusSections(next: BusBackplaneResponse, previous?: BackplaneSample): BackplaneSample {
  if (!previous || !next.unavailable.length) return next;
  const retainedAt: Record<string, number> = {};
  const merged: BackplaneSample = { ...next, retainedAt };
  for (const part of ['wakeTickets', 'mailboxes', 'subscriptions', 'schedules', 'recentFeedItems'] as const) {
    if (!next.unavailable.includes(part)) continue;
    const time = previous.unavailable.includes(part) ? previous.retainedAt?.[part] : previous.sampledAt;
    if (time === undefined) continue;
    retainedAt[part] = time;
    Object.assign(merged, { [part]: previous[part] });
  }
  return merged;
}

function backplaneKey(boot: BootstrapResponse, includeSettled: boolean) {
  const options = { includeSettled, feedLimit: 30, ticketLimit: 50 };
  return { key: [...busScope(boot), 'backplane', options], options };
}

export function useBusBackplane(boot: BootstrapResponse, active: boolean, fast: boolean, includeSettled = false) {
  const qc = useQueryClient();
  const ready = useContext(WorkspaceReady);
  const { key, options } = backplaneKey(boot, includeSettled);
  const query = useBusQuery(key, async () => {
    const next = await api.getBusBackplane(options);
    const previous = qc.getQueryData<BackplaneSample>(key)
      ?? (includeSettled ? qc.getQueryData<BackplaneSample>(backplaneKey(boot, false).key) : undefined);
    return retainBusSections(next, previous);
  }, active, fast ? 5_000 : 60_000);
  const wasFast = useRef(fast);
  useEffect(() => {
    if (ready && active && fast && !wasFast.current && !document.hidden) {
      void query.refetch({ cancelRefetch: false });
    }
    wasFast.current = fast;
  }, [ready, active, fast, query.refetch]);
  // The settled sample is a superset. Feed the inactive navigation observer without another GET.
  useEffect(() => {
    const sample = query.data;
    if (!includeSettled || !active || !sample) return;
    qc.setQueryData<BackplaneSample>(backplaneKey(boot, false).key, (old) =>
      old && old.sampledAt >= sample.sampledAt ? old : {
        ...sample, wakeTickets: sample.wakeTickets.filter((t) => t.state !== 'acked' && t.state !== 'skipped'),
      });
  }, [active, boot, includeSettled, query.data, qc]);
  return query;
}

export function usePipelineMark(boot: BootstrapResponse, active = false) {
  const query = useBusBackplane(boot, active, false);
  return pipelineMark(query.data?.counts);
}

export function useBootstrap(enabled = true, onAuthRestored?: () => void) {
  const attemptedHandoff = useRef(false);
  const restoreDesktopAuth = async () => {
    if (attemptedHandoff.current || !hasDesktopBridge()) return false;
    attemptedHandoff.current = true;
    try {
      const { code } = await api.requestDesktopAuthHandoff();
      const { clientToken, machineId } = await api.claimAuthHandoff(code);
      setStoredClientToken(clientToken);
      setStoredDevToken('');
      const metaLocal = readDesktopLocalMachineIdMeta();
      if (metaLocal) {
        useWorkbenchStore.getState().setLocalMachineId(metaLocal, 'auto');
      } else if (machineId && !isDesktopRemoteViewerOnly()) {
        useWorkbenchStore.getState().setLocalMachineId(machineId, 'auto');
      }
      onAuthRestored?.();
      return true;
    } catch {
      // The Hub may allow a direct local connection or require manual pairing.
      return false;
    }
  };
  const snapshot = useCallback(() => enabled ? readBootSnapshot() : undefined, [enabled]);
  const query = useQuery({
    queryKey: ['bootstrap'],
    enabled,
    staleTime: 10_000,
    ...snapshotOptions(snapshot),
    queryFn: async () => {
      const seqAtStart = getPreferredIDEWriteSeq();
      const pendingAtStart = hasPendingPreferredIDEWrite();
      const preserveLocalPreferredIDE = (boot: BootstrapResponse): BootstrapResponse => {
        if (boot.setup && (pendingAtStart || getPreferredIDEWriteSeq() !== seqAtStart || hasPendingPreferredIDEWrite())) {
          return {
            ...boot,
            setup: { ...boot.setup, preferredIde: useWorkbenchStore.getState().preferredIDE },
          };
        }
        return boot;
      };
      const syncBootSeen = (boot: BootstrapResponse) => {
        void useWorkbenchStore.getState().reconcileConfirmedBootstrapSeen(boot);
        return boot;
      };
      if (isPreview) return api.bootstrap().then(preserveLocalPreferredIDE).then(syncBootSeen);
      if (!getStoredClientToken() && !getStoredDevToken()) await restoreDesktopAuth();
      const load = () =>
        api
          .bootstrap()
          .then(preserveLocalPreferredIDE)
          .then(syncBootSeen)
          .then(snapshotWriter<BootstrapResponse>(saveBootSnapshot));
      return load().catch(async (error) => {
        if (!unauthorized(error) || !await restoreDesktopAuth()) throw error;
        return load();
      });
    },
  });
  const displayed = displayQuery(query, snapshot);
  const bootSavedAt = useMemo(() => (enabled ? readBootSnapshotMeta()?.savedAt ?? null : null), [enabled, query.isPlaceholderData, query.isError]);
  useTrackSnapshotQuery('bootstrap', displayed, bootSavedAt, enabled && !isPreview);
  return displayed;
}

export function useMachines(enabled = true, refetchInterval: number | false = false) {
  return useQuery({
    queryKey: ['machines'], queryFn: api.listMachines, enabled,
    staleTime: refetchInterval || 60_000, refetchInterval,
  });
}

// Only the mounted machine list and workspace popover poll. Keep the bootstrap view while offline.
export function useVisibleMachines(initial: MachineView[]) {
  return useMachines(true, 15_000).data ?? initial;
}

export function useMachineMCPCatalog(machineId: string | undefined, enabled = true) {
  return useQuery({
    queryKey: ['machine-mcps', machineId],
    queryFn: () => api.getMachineMCPCatalog(machineId!),
    enabled: !!machineId && enabled,
    staleTime: 15_000,
    retry: false,
  });
}

export function useNetworkSettings(enabled = true) {
  return useQuery({
    queryKey: ['network-settings'],
    queryFn: api.getNetworkSettings,
    enabled,
    staleTime: 15_000,
  });
}

export function useVoiceSettings(enabled = true) {
  return useQuery({
    queryKey: ['voice-settings'],
    queryFn: api.getVoiceSettings,
    enabled,
    staleTime: 15_000,
  });
}

export function useClientDevices(enabled = true) {
  return useQuery({
    queryKey: ['client-devices'],
    queryFn: api.listClients,
    enabled,
    staleTime: 15_000,
  });
}

export function useDesktopLocalCore(enabled = true) {
  return useQuery({
    queryKey: ['desktop-local-core'],
    queryFn: api.getDesktopLocalCoreStatus,
    enabled,
    staleTime: 5_000,
    retry: false,
  });
}

function isActiveUpdatePhase(state?: string | null): boolean {
  return (
    state === 'checking' ||
    state === 'downloading' ||
    state === 'verifying' ||
    state === 'installing' ||
    state === 'restarting'
  );
}

export function useFleetUpdates(enabled = true, forcePoll = false) {
  return useQuery({
    queryKey: ['fleet-updates'],
    queryFn: api.getFleetUpdateStatus,
    enabled,
    refetchIntervalInBackground: forcePoll,
    staleTime: 15_000,
    refetchInterval: (query) => {
      if (forcePoll) return 3_000;
      const data = query.state.data;
      if (!data) return false;
      if (isActiveUpdatePhase(data.fleetJob?.state)) return 3_000;
      if ((data.nodes ?? []).some((n) => isActiveUpdatePhase(n.state))) return 3_000;
      return false;
    },
  });
}

export function useDesktopLocalUpdate(enabled = true, forcePoll = false) {
  return useQuery({
    queryKey: ['desktop-local-update'],
    queryFn: api.getDesktopUpdateStatus,
    enabled,
    staleTime: 5_000,
    retry: false,
    refetchInterval: (query) => {
      if (forcePoll) return 1_000;
      return isActiveUpdatePhase(query.state.data?.state) ? 1_000 : false;
    },
  });
}

export function useRolloverSettings(enabled = true) {
  return useQuery({
    queryKey: ['rollover-settings'],
    queryFn: api.getRolloverSettings,
    enabled,
    staleTime: 15_000,
    retry: false,
  });
}

export function useAllTasks(opts?: {
  limit?: number;
  excludeProject?: string;
  projectId?: string;
  q?: string;
  archived?: 'active' | 'only' | 'all';
  enabled?: boolean;
}) {
  const trimmedQ = opts?.q?.trim() ?? '';
  const archived = opts?.archived ?? 'active';
  return useQuery({
    queryKey: ['all-tasks', opts?.excludeProject ?? '', opts?.projectId ?? '', archived, opts?.limit ?? 80, trimmedQ],
    queryFn: () =>
      api.listAllTasks({
        limit: opts?.limit,
        excludeProject: opts?.excludeProject,
        projectId: opts?.projectId,
        q: trimmedQ || undefined,
        archived,
      }),
    enabled: opts?.enabled ?? true,
    staleTime: 10_000,
  });
}

export function useArchivedTasks(opts?: {
  projectId?: string;
  machineId?: string;
  q?: string;
  sort?: 'archived_at' | 'updated_at' | 'title';
  limit?: number;
  enabled?: boolean;
}) {
  const trimmedQ = opts?.q?.trim() ?? '';
  const sort = opts?.sort ?? 'archived_at';
  return useQuery({
    queryKey: ['archived-tasks', opts?.projectId ?? '', opts?.machineId ?? '', sort, opts?.limit ?? 200, trimmedQ],
    queryFn: () =>
      api.listTasksWithMeta({
        limit: opts?.limit ?? 200,
        projectId: opts?.projectId || undefined,
        machineId: opts?.machineId || undefined,
        q: trimmedQ || undefined,
        archived: 'only',
        sort,
        topLevelOnly: true,
      }),
    enabled: opts?.enabled ?? true,
    staleTime: 10_000,
    placeholderData: (prev) => prev,
  });
}

export function useGlobalArtifacts(enabled = true) {
  return useQuery({
    queryKey: ['global-artifacts'],
    queryFn: api.listGlobalArtifacts,
    enabled,
    staleTime: 10_000,
  });
}

function loadProjectTasks(projectId: string) {
  return api.listProjectTasks(projectId).then(snapshotWriter<TaskSummary[]>((tasks) => saveProjectTasks(projectId, tasks)));
}

export function useProjectTasks(
  projectId: string | undefined,
  enabled = true,
  archived: 'active' | 'only' | 'all' = 'active',
) {
  const wsStatus = useWorkbenchStore((s) => s.wsStatus);
  const snapshot = useCallback(() => enabled && projectId && archived === 'active' ? readProjectTasks()[projectId] : undefined,
    [enabled, projectId, archived]);
  const query = useQuery({
    queryKey: archived === 'active' ? ['project-tasks', projectId] : ['project-tasks', projectId, archived],
    queryFn: () => archived === 'active' ? loadProjectTasks(projectId!) : api.listProjectTasks(projectId!, archived),
    enabled: !!projectId && enabled,
    staleTime: wsStatus === 'live' ? 30_000 : 10_000,
    ...snapshotOptions(snapshot),
  });
  const displayed = displayQuery(query, snapshot);
  const projSavedAt = useMemo(
    () => (enabled && projectId && archived === 'active' ? readProjectTaskEntryMeta(projectId)?.savedAt ?? null : null),
    [enabled, projectId, archived, query.isPlaceholderData, query.isError],
  );
  useTrackSnapshotQuery(
    `project-tasks:${projectId ?? ''}`,
    displayed,
    projSavedAt,
    enabled && !!projectId && archived === 'active' && !isPreview,
  );
  return displayed;
}

export function useMachineSSHCandidates(machine?: MachineView | null, enabled = true) {
  return useQuery({
    queryKey: [
      'ssh-candidates',
      machine?.machineId ?? '',
      machine?.tailscaleHost ?? '',
      machine?.sshAlias ?? '',
      machine?.displayAlias || machine?.displayName || '',
    ],
    queryFn: () => api.getMachineSSHCandidates(machine!),
    enabled: !!machine && enabled,
    staleTime: 60_000,
    retry: false,
  });
}

/**
 * Reuses the exact `useMachineSSHCandidates` cache key and client local-machine detection as `IdeOpenButton`
 * to resolve the recommended `~/.ssh/config` host alias for remote `<Md />` file links without duplicate requests.
 */
export function useMdLinkRecommendedSshHost(
  machineId: string | undefined,
  machines: MachineView[] | undefined,
  enabled = true,
  hubCurrentMachineId?: string,
): string | undefined {
  const storedLocalId = useWorkbenchStore((s) => s.localMachineId);
  const list = machines ?? [];
  const effectiveLocalId = resolveClientLocalMachineId({
    machines: list,
    storedLocalId,
    hubCurrentMachineId,
  });
  const targetMachine = machineId ? (list.find((m) => m.machineId === machineId) ?? null) : null;
  const isRemote = !!targetMachine && effectiveLocalId !== targetMachine.machineId;
  const sshQ = useMachineSSHCandidates(targetMachine, enabled && isRemote);
  return sshQ.data?.recommended || undefined;
}

export function useRyugiArtifactContent(
  deliveryId: string | undefined,
  bindingId: string | undefined,
  enabled = true,
) {
  return useQuery({
    queryKey: ['ryugi-content', deliveryId, bindingId],
    queryFn: () => api.getRyugiArtifactContent(deliveryId!, bindingId!),
    enabled: !!deliveryId && !!bindingId && enabled,
    staleTime: 60_000,
    retry: false,
  });
}

export function useProjectSuggestions(projectId: string | undefined, enabled = true) {
  return useQuery({
    queryKey: ['project-suggestions', projectId],
    queryFn: () => api.getProjectSuggestions(projectId!),
    enabled: !!projectId && enabled,
    staleTime: 30_000,
  });
}

/** Fetches task lists for many projects at once (sidebar tree, ⌘K search, "全部" session filter). */
export function useManyProjectTasks(projects: ProjectView[], enabled = true) {
  const wsStatus = useWorkbenchStore((s) => s.wsStatus);
  const observerId = `many-project-tasks#${useId()}`;
  const snapshots = useMemo(() => enabled ? readProjectTasks() : {}, [enabled]);
  const results = useQueries({
    queries: projects.map((p) => ({
      queryKey: ['project-tasks', p.projectId],
      queryFn: () => loadProjectTasks(p.projectId),
      enabled,
      staleTime: wsStatus === 'live' ? 30_000 : 10_000,
      ...snapshotOptions(() => snapshots[p.projectId]),
    })),
  });
  let hasFallback = false;
  let hasInitial = false;
  let oldestFallbackSavedAt: number | null = null;
  const byProject: Record<string, TaskSummary[]> = {};
  projects.forEach((p, i) => {
    const displayed = displayQuery(results[i], () => snapshots[p.projectId]);
    byProject[p.projectId] = displayed.data ?? [];
    if (!enabled || isPreview || displayed.data === undefined) return;
    if (displayed.isError && !unauthorized(displayed.error)) {
      hasFallback = true;
      const savedAt = readProjectTaskEntryMeta(p.projectId)?.savedAt ?? null;
      if (savedAt !== null && (oldestFallbackSavedAt === null || savedAt < oldestFallbackSavedAt)) {
        oldestFallbackSavedAt = savedAt;
      }
    } else if (displayed.isPlaceholderData) {
      hasInitial = true;
    }
  });
  const mode: 'initial' | 'fallback' | null = hasFallback ? 'fallback' : hasInitial ? 'initial' : null;
  useEffect(() => {
    if (!mode || !enabled || isPreview) {
      unregisterSnapshot(observerId);
      return;
    }
    reportSnapshotQuery(observerId, { mode, savedAt: oldestFallbackSavedAt });
    return () => {
      unregisterSnapshot(observerId);
    };
  }, [observerId, mode, oldestFallbackSavedAt, enabled]);
  return byProject;
}

export function cachedTaskSummary(qc: QueryClient, taskId: string, boot: BootstrapResponse): TaskSummary | ChildTaskView | undefined {
  for (const prefix of ['project-tasks', 'all-tasks']) {
    for (const [, tasks] of qc.getQueriesData<TaskSummary[]>({ queryKey: [prefix] })) {
      const task = tasks?.find((t) => t.taskId === taskId);
      if (task) return task;
    }
  }
  const active = (qc.getQueryData<BootstrapResponse>(['bootstrap']) ?? boot).activeTasks.find((t) => t.taskId === taskId);
  if (active) return active;
  for (const [, data] of qc.getQueriesData<ListChildrenResponse>({ queryKey: ['task-children'] })) {
    const child = data?.children.find((t) => t.taskId === taskId);
    if (child) return child;
  }
  // Observer placeholders are not in the QueryClient cache.
  return Object.values(readProjectTasks()).flat().find((t) => t.taskId === taskId);
}

export function prefetchTimeline(qc: QueryClient, taskId: string) {
  if (isPreview) return;
  void qc.prefetchQuery({
    queryKey: ['task-timeline', taskId],
    queryFn: async () => {
      const tl = await api.getTaskTimeline(taskId);
      const approvals = Array.isArray(tl?.approvals) ? mergeApprovalsListMonotonic(qc, taskId, tl.approvals) : tl?.approvals;
      return approvals && approvals !== tl.approvals ? { ...tl, approvals } : tl;
    },
    staleTime: 15_000,
  });
}

interface TimelineSeqTracker {
  requiredSeq: number;
  reconciledSeq: number;
  timer?: number;
}

interface TimelineClientState {
  activeHydrated: Set<string>;
  seqTrackers: Map<string, TimelineSeqTracker>;
}

const timelineStateByClient = new WeakMap<QueryClient, TimelineClientState>();

function getTimelineClientState(qc: QueryClient): TimelineClientState {
  let state = timelineStateByClient.get(qc);
  if (!state) {
    const activeHydrated = new Set<string>();
    const seqTrackers = new Map<string, TimelineSeqTracker>();
    state = { activeHydrated, seqTrackers };
    timelineStateByClient.set(qc, state);
    qc.getQueryCache().subscribe((ev) => {
      const key = ev.query?.queryKey;
      if (!Array.isArray(key) || key.length !== 2 || key[0] !== 'task-timeline' || typeof key[1] !== 'string' || !key[1]) {
        return;
      }
      const tid = key[1];
      if (ev.type === 'removed') {
        activeHydrated.delete(tid);
        const tracker = seqTrackers.get(tid);
        if (tracker?.timer !== undefined) window.clearTimeout(tracker.timer);
        seqTrackers.delete(tid);
        return;
      }
      if (ev.type === 'observerRemoved' && ev.query.getObserversCount() === 0) {
        activeHydrated.delete(tid);
      }
    });
  }
  return state;
}

/** Records the highest WS/bootstrap seq required for an existing timeline query so pending cold loads reconcile if behind. */
export function noteTaskTimelineRequiredSeq(qc: QueryClient, taskId: string, targetSeq: number) {
  if (!taskId || targetSeq <= 0) return;
  if (!qc.getQueryCache().find({ queryKey: ['task-timeline', taskId], exact: true })) return;
  const { seqTrackers } = getTimelineClientState(qc);
  const prev = seqTrackers.get(taskId);
  if (!prev) {
    seqTrackers.set(taskId, { requiredSeq: targetSeq, reconciledSeq: 0 });
  } else if (targetSeq > prev.requiredSeq) {
    prev.requiredSeq = targetSeq;
  }
}

/**
 * Reconciles mounted or pending timeline queries started from a saved bootstrap placeholder against
 * the first authoritative `bootstrap.snapshotSeq` (before WS `sinceSeq` begins streaming).
 */
export function reconcileConfirmedBootTimelines(qc: QueryClient, bootSnapshotSeq: number | undefined) {
  if (typeof bootSnapshotSeq !== 'number' || bootSnapshotSeq <= 0) return;
  for (const query of qc.getQueryCache().findAll({ queryKey: ['task-timeline'] })) {
    const key = query.queryKey;
    if (!Array.isArray(key) || key.length !== 2 || typeof key[1] !== 'string' || !key[1]) continue;
    const tid = key[1];
    noteTaskTimelineRequiredSeq(qc, tid, bootSnapshotSeq);
    const tl = query.state.data as TaskTimelineResponse | undefined;
    if (typeof tl?.snapshotSeq === 'number' && tl.snapshotSeq > 0 && tl.snapshotSeq < bootSnapshotSeq) {
      void qc.invalidateQueries({ queryKey: ['task-timeline', tid], exact: true }, { cancelRefetch: false });
    }
  }
}

/** Hydrates ['attempt-raw', attemptId] caches and contiguous HTTP cursors from inline timeline tail frames. */
export function seedTimelineAttemptRaw(qc: QueryClient, tl: TaskTimelineResponse | undefined) {
  const recent = tl?.recentAttemptRaw;
  if (!recent) return;
  const taskId = tl?.task?.taskId;
  const snapshotSeq = typeof tl?.snapshotSeq === 'number' ? tl.snapshotSeq : 0;
  if (taskId && snapshotSeq > 0) {
    const cachedTl = qc.getQueryData<TaskTimelineResponse>(['task-timeline', taskId]);
    if (typeof cachedTl?.snapshotSeq === 'number' && cachedTl.snapshotSeq > snapshotSeq) {
      return;
    }
  }
  const completeMap = tl?.attemptRawComplete ?? {};
  const stateById = new Map((tl?.attempts ?? []).map((a) => [a.attemptId, a.state]));
  const boundSync = getBoundAttemptRawSync(qc);
  for (const [attemptId, events] of Object.entries(recent)) {
    if (!attemptId || !Array.isArray(events)) continue;
    const prevCached = qc.getQueryData<EventRecord[]>(['attempt-raw', attemptId]);
    if (prevCached === undefined) {
      boundSync.controller.rewindCursor(attemptId);
    }
    const attState = stateById.get(attemptId);
    const immutable = attState !== undefined ? !isAttemptLive(attState) : false;
    const wasCaughtUp = boundSync.controller.isCaughtUp(attemptId);
    const complete = Boolean(completeMap[attemptId]);
    boundSync.controller.seedFromTimeline(attemptId, events, complete, snapshotSeq, immutable);
    const merged = mergeAttemptRawEvents(prevCached, events);
    // Avoid redundant setQueryData when an incomplete prefix brings no new frames over an errored continuation,
    // preserving React Query's error status alongside the controller's failedGen state.
    if (prevCached === undefined || merged !== prevCached || !boundSync.controller.isFailedCurrentGen(attemptId)) {
      qc.setQueryData<EventRecord[]>(['attempt-raw', attemptId], merged);
    }
    if (wasCaughtUp && !boundSync.controller.isCaughtUp(attemptId)) {
      void qc.invalidateQueries({ queryKey: ['attempt-raw', attemptId], exact: true, refetchType: 'active' }, { cancelRefetch: false });
    }
  }
}

export function useTimeline(taskId: string | undefined, remember = true) {
  const qc = useQueryClient();
  const ready = useContext(WorkspaceReady);
  const wsStatus = useWorkbenchStore((s) => s.wsStatus);
  const snapshot = useCallback(() => (taskId ? readTimelineMeta(taskId)?.data : undefined), [taskId]);
  const query = displayQuery(useQuery({
    queryKey: ['task-timeline', taskId],
    queryFn: async ({ signal }) => {
      const id = taskId!;
      const { activeHydrated: activeTimelines, seqTrackers } = getTimelineClientState(qc);
      const boundSync = getBoundAttemptRawSync(qc);
      const prevTl = qc.getQueryData<TaskTimelineResponse>(['task-timeline', id]);
      const prevState = qc.getQueryState(['task-timeline', id]);
      const prevTail = prevTl?.attempts?.slice(-TIMELINE_INLINE_RECENT_TURNS) ?? [];
      const isColdOrInactive = !activeTimelines.has(id) || !prevTl || prevTail.length === 0;
      const missingTailRaw =
        isColdOrInactive &&
        (!prevTl ||
          prevTail.length === 0 ||
          prevTail.some((a) => qc.getQueryData<EventRecord[]>(['attempt-raw', a.attemptId]) === undefined));
      const inactiveStale =
        !activeTimelines.has(id) &&
        (Boolean(prevState?.isInvalidated) ||
          prevTail.some(
            (a) =>
              isAttemptLive(a.state) ||
              (boundSync.controller.hasState(a.attemptId) && !boundSync.controller.isCaughtUp(a.attemptId)),
          ));
      const needInlineRaw = missingTailRaw || inactiveStale;
      const tl = needInlineRaw
        ? await api.getTaskTimeline(id, { inlineRecentRaw: true })
        : await api.getTaskTimeline(id);
      if (signal?.aborted) {
        return tl;
      }
      const latestTl = qc.getQueryData<TaskTimelineResponse>(['task-timeline', id]);
      if (
        typeof tl?.snapshotSeq === 'number' &&
        tl.snapshotSeq > 0 &&
        typeof latestTl?.snapshotSeq === 'number' &&
        latestTl.snapshotSeq > tl.snapshotSeq
      ) {
        return latestTl;
      }
      seedTimelineAttemptRaw(qc, tl);

      const tracker = seqTrackers.get(id);
      const snapSeq = typeof tl?.snapshotSeq === 'number' ? tl.snapshotSeq : 0;
      const isBehindRequired = Boolean(tracker && snapSeq > 0 && tracker.requiredSeq > snapSeq);
      if (
        !isBehindRequired &&
        (needInlineRaw || Boolean(tl?.recentAttemptRaw) || (tl?.attempts?.length ?? 0) === 0 || prevTl !== undefined)
      ) {
        activeTimelines.add(id);
      }

      if (tracker && isBehindRequired && tracker.requiredSeq > tracker.reconciledSeq) {
        tracker.reconciledSeq = tracker.requiredSeq;
        if (tracker.timer === undefined) {
          tracker.timer = window.setTimeout(() => {
            tracker.timer = undefined;
            const cur = qc.getQueryData<TaskTimelineResponse>(['task-timeline', id]);
            const curSeq = typeof cur?.snapshotSeq === 'number' ? cur.snapshotSeq : 0;
            if (curSeq < tracker.requiredSeq) {
              void qc.invalidateQueries({ queryKey: ['task-timeline', id], exact: true, refetchType: 'active' }, { cancelRefetch: false });
            }
          }, 0);
        }
      } else if (tracker && snapSeq >= tracker.requiredSeq) {
        tracker.reconciledSeq = snapSeq;
      }
      const mergedApprovals = Array.isArray(tl?.approvals)
        ? mergeApprovalsListMonotonic(qc, id, tl.approvals)
        : tl?.approvals;
      return mergedApprovals && mergedApprovals !== tl.approvals ? { ...tl, approvals: mergedApprovals } : tl;
    },
    ...snapshotOptions(snapshot),
    staleTime: wsStatus === 'live' ? 30_000 : 0,
    enabled: !!taskId,
  }), snapshot, ready);
  const wasPlaceholder = useRef(false);
  // Only actual views promote an entry in the LRU, never a hover prefetch.
  useEffect(() => {
    if (!remember) return;
    const recovering = wasPlaceholder.current;
    wasPlaceholder.current = query.isPlaceholderData;
    if (!query.data || query.isPlaceholderData) return;
    if (recovering) {
      // These turns stayed mounted throughout the outage, so refetchOnMount won't run.
      const boundSync = getBoundAttemptRawSync(qc);
      const attempts = new Set(query.data.attempts.map((a) => a.attemptId));
      for (const aid of attempts) {
        if (boundSync.controller.isFailedCurrentGen(aid)) {
          scheduleAttemptRawCatchup(qc, aid);
        }
      }
      void qc.refetchQueries({
        queryKey: ['attempt-raw'], type: 'active',
        predicate: (q) => q.state.status === 'error' && attempts.has(String(q.queryKey[1])),
      });
    }
    return watchTimeline(qc, query.data);
  }, [qc, query.data, query.isPlaceholderData, remember]);
  const tlSavedAt = useMemo(
    () => (taskId ? readTimelineMeta(taskId)?.savedAt ?? null : null),
    [taskId, query.isPlaceholderData, query.isError],
  );
  useTrackSnapshotQuery(`task-timeline:${taskId ?? ''}`, query, tlSavedAt, !!taskId && !isPreview);
  return query;
}

export function useTaskChildren(taskId: string | undefined, enabled = true, includeArchived = false) {
  const wsStatus = useWorkbenchStore((s) => s.wsStatus);
  return useQuery({
    queryKey: ['task-children', taskId, includeArchived ? 'all' : 'active'],
    queryFn: () => api.listChildren(taskId!, includeArchived),
    enabled: !!taskId && enabled,
    staleTime: 5_000,
    refetchInterval: (query) => {
      const children = query.state.data?.children ?? [];
      const hasLive = children.some(
        (c) =>
          c.state === 'running' ||
          c.state === 'queued' ||
          c.state === 'waiting_approval' ||
          c.state === 'waiting_resource' ||
          c.openApprovalCount > 0,
      );
      return hasLive && wsStatus !== 'live' ? 4_000 : false;
    },
  });
}

export function useSpawnChild(parentId: string) {
  const qc = useQueryClient();
  return useMutation({
    ...liveMutation,
    mutationFn: (req: CreateChildTaskRequest) => api.spawnChild(parentId, req),
    onSuccess: () => Promise.all([
      qc.invalidateQueries({ queryKey: ['task-children', parentId] }),
      qc.invalidateQueries({ queryKey: ['task-timeline', parentId] }),
      qc.invalidateQueries({ queryKey: ['project-tasks'] }),
      qc.invalidateQueries({ queryKey: ['all-tasks'] }),
      qc.invalidateQueries({ queryKey: ['bootstrap'] }),
      refreshBus(qc),
    ]),
  });
}

export function useContextDecisions(taskId: string, hebi8: boolean) {
  return useQuery({
    queryKey: ['context-decisions', taskId],
    queryFn: () => hebi8 ? api.getHebi8Decisions() : api.getTaskContextDecisions(taskId),
    staleTime: 0,
  });
}

export function useContextInputs(taskId: string, enabled: boolean) {
  return useQuery({
    queryKey: ['context-inputs', taskId], queryFn: () => api.getTaskContextInputs(taskId), enabled,
  });
}

export function useWorkingView(taskId: string, adapter: Adapter, enabled: boolean) {
  return useQuery({
    queryKey: ['working-view', taskId, adapter], queryFn: () => api.getTaskWorkingView(taskId, adapter),
    enabled, staleTime: 0,
  });
}

export function useRecordContextDecision(taskId: string, hebi8: boolean, refreshView: () => Promise<unknown>) {
  const qc = useQueryClient();
  return useMutation({
    ...liveMutation,
    mutationFn: (req: RecordContextDecisionRequest) =>
      hebi8 ? api.recordHebi8Decision(req) : api.recordTaskContextDecision(taskId, req),
    onSuccess: () => Promise.all([
      qc.invalidateQueries({ queryKey: ['context-decisions', taskId] }),
      refreshView(),
    ]),
  });
}

export function useHebi8Inbox() {
  return useQuery({
    queryKey: ['hebi8-inbox'], queryFn: api.getHebi8Inbox, staleTime: 0, refetchOnWindowFocus: true,
  });
}

export function useAckHebi8Inbox() {
  const qc = useQueryClient();
  return useMutation({
    ...liveMutation,
    mutationFn: (req: Hebi8InboxAckRequest) => api.ackHebi8Inbox(req),
    onSuccess: () => Promise.all([
      qc.invalidateQueries({ queryKey: ['hebi8-inbox'] }),
      qc.invalidateQueries({ queryKey: ['hebi8-main'] }),
    ]),
  });
}

export function useWorkerStream(taskId: string | undefined, workerName: string | undefined, live: boolean) {
  return useQuery({
    queryKey: ['worker-stream', taskId, workerName],
    queryFn: () => api.getWorkerStream(taskId!, workerName!),
    enabled: !!taskId && !!workerName,
    // Raw ACP frames never travel over the client WS, so a working worker is tailed by light polling.
    refetchInterval: live ? 3000 : false,
  });
}

export function useDelivery(deliveryId: string | undefined) {
  return useQuery({
    queryKey: ['delivery', deliveryId],
    queryFn: () => api.getDelivery(deliveryId!),
    enabled: !!deliveryId,
  });
}

/** Recent approvals (any state) so inbox rows can tell "still pending" from "already decided / expired". */
export function useRecentApprovals(enabled = true) {
  const qc = useQueryClient();
  return useQuery({
    queryKey: ['approvals', 'recent'],
    queryFn: async () => mergeApprovalsListMonotonic(qc, undefined, await api.listApprovals()),
    enabled,
  });
}

export function usePAThreads() {
  return useQuery({ queryKey: ['pa-threads'], queryFn: api.listPAThreads });
}

export function usePAThread(threadId: string | undefined) {
  return useQuery({
    queryKey: ['pa-thread', threadId],
    queryFn: () => api.getPAThread(threadId!),
    enabled: !!threadId,
  });
}

function loadHebi8Main() {
  return api.getHebi8Main().then(snapshotWriter(saveHebi8Main));
}

export function cachedHebi8Task(qc: QueryClient) {
  return qc.getQueryData<Hebi8MainResponse>(['hebi8-main'])?.task ?? readHebi8Main()?.task;
}

export function prefetchHebi8(qc: QueryClient) {
  if (isPreview) return;
  const taskId = cachedHebi8Task(qc)?.taskId;
  void qc.prefetchQuery({ queryKey: ['hebi8-main'], queryFn: loadHebi8Main, staleTime: 15_000 });
  if (taskId) prefetchTimeline(qc, taskId);
}

export function useHebi8Main(enabled = true) {
  const ready = useContext(WorkspaceReady);
  const wsStatus = useWorkbenchStore((s) => s.wsStatus);
  const snapshot = useCallback(() => enabled ? readHebi8Main() : undefined, [enabled]);
  const query = useQuery({
    queryKey: ['hebi8-main'],
    queryFn: loadHebi8Main,
    enabled,
    ...snapshotOptions(snapshot),
    staleTime: wsStatus === 'live' ? 30_000 : 0,
  });
  const displayed = displayQuery(query, snapshot, ready);
  const savedAt = useMemo(
    () => (enabled ? readHebi8MainMeta()?.savedAt ?? null : null),
    [enabled, query.isPlaceholderData, query.isError],
  );
  useTrackSnapshotQuery('hebi8-main', displayed, savedAt, enabled && !isPreview);
  return displayed;
}

export function useHebi8Line(enabled = true) {
  return useQuery({
    queryKey: ['hebi8-line'],
    queryFn: api.getHebi8Line,
    enabled,
    staleTime: 10_000,
  });
}

export function useHebi8Expand(nodeId: string | undefined, opts?: { offset?: number; limit?: number; enabled?: boolean }) {
  const offset = opts?.offset ?? 0;
  const limit = opts?.limit ?? 20;
  return useQuery({
    queryKey: ['hebi8-expand', nodeId, offset, limit],
    queryFn: () => api.expandHebi8Node(nodeId!, { offset, limit }),
    enabled: !!nodeId && (opts?.enabled ?? true),
    staleTime: 30_000,
  });
}

const rawSyncByClient = new WeakMap<QueryClient, BoundAttemptRawSync>();

function getBoundAttemptRawSync(qc: QueryClient): BoundAttemptRawSync {
  let bound = rawSyncByClient.get(qc);
  if (!bound) {
    bound = bindAttemptRawSyncToQueryClient(qc);
    rawSyncByClient.set(qc, bound);
  }
  return bound;
}

export function getAttemptRawSyncController(qc: QueryClient): AttemptRawSyncController {
  return getBoundAttemptRawSync(qc).controller;
}

/**
 * Hydrates raw ACP pages for an attempt via the shared AttemptRawSyncController
 * (preserving httpCursor, multi-page >500-frame pagination, and live WS frames)
 * until `targetEventId` is found or raw history reaches EOF.
 */
export async function hydrateAttemptRawUntilEvent(
  qc: QueryClient,
  attemptId: string,
  targetEventId: string,
  opts?: { live?: boolean },
): Promise<EventRecord | undefined> {
  const ref = targetEventId.trim();
  if (!attemptId || !ref) return undefined;
  const cached = qc.getQueryData<EventRecord[]>(['attempt-raw', attemptId]);
  const initialHit = cached?.find((e) => e.eventId === ref);
  if (initialHit) return initialHit;

  const boundSync = getBoundAttemptRawSync(qc);
  if (cached !== undefined && boundSync.controller.isCaughtUp(attemptId)) {
    if (opts?.live) {
      boundSync.controller.markNeedsCatchup(attemptId);
    } else {
      return undefined;
    }
  } else if (cached !== undefined && !boundSync.controller.hasState(attemptId)) {
    // Cache only holds unseeded live WS frames; ensure HTTP cursor starts at 0 without discarding cached frames.
    boundSync.controller.rewindCursor(attemptId);
  }

  for (let pass = 0; pass < 32; pass++) {
    const res = await boundSync.fetchAndMergePass(
      attemptId,
      (aid, afterSeq, limit) => api.getAttemptRaw(aid, afterSeq, limit),
      { live: opts?.live, maxPages: 4 },
    );
    qc.setQueryData<EventRecord[]>(['attempt-raw', attemptId], res.merged);
    const hit = res.merged.find((e) => e.eventId === ref);
    if (hit) return hit;
    if (!res.needsMore || boundSync.controller.isCaughtUp(attemptId)) {
      break;
    }
  }
  return qc.getQueryData<EventRecord[]>(['attempt-raw', attemptId])?.find((e) => e.eventId === ref);
}

/** Marks an attempt as requiring a contiguous HTTP catchup from its independent `httpCursor` and refetches if active. */
export function scheduleAttemptRawCatchup(qc: QueryClient, attemptId: string, targetSeq = 0) {
  if (!attemptId) return;
  getAttemptRawSyncController(qc).markNeedsCatchup(attemptId, targetSeq);
  void qc.invalidateQueries({ queryKey: ['attempt-raw', attemptId], exact: true, refetchType: 'active' }, { cancelRefetch: false });
}

/**
 * Real-time raw ACP stream for one attempt:
 * - Tracks an independent contiguous `httpCursor` per attempt (NEVER advanced by high-seq WS pushes).
 * - Automatically resets `httpCursor = 0` whenever React Query GCs/removes or clears the cache entry.
 * - Multi-page catchup continues cleanly across passes for >10,000-frame attempts until a short page is reached.
 * - While `opts.live` is true, registers `attemptId` in `attemptWatchRegistry` so `/ws/client`
 *   pushes live `raw_acp` chunks directly into `['attempt-raw', attemptId]` in-place (zero 2s polling).
 * - Automatically falls back to 2s HTTP polling only while WS is disconnected/reconnecting.
 */
export function useAttemptRaw(
  attemptId: string | undefined,
  opts: { enabled: boolean; live: boolean; immutable?: boolean },
) {
  const qc = useQueryClient();
  const wsStatus = useWorkbenchStore((s) => s.wsStatus);
  const watching = !!attemptId && opts.enabled && opts.live;
  const boundSync = getBoundAttemptRawSync(qc);
  const settled = !opts.live && boundSync.controller.isSettled(attemptId);
  const lastLive = useRef<string | undefined>(undefined);

  const subscribeSync = useCallback(
    (onStoreChange: () => void) =>
      boundSync.controller.subscribe((aid) => {
        if (!aid || aid === attemptId) onStoreChange();
      }),
    [boundSync, attemptId],
  );
  const syncFailed = useSyncExternalStore(
    subscribeSync,
    () => (attemptId ? boundSync.controller.isFailedCurrentGen(attemptId) : false),
    () => false,
  );

  useEffect(() => {
    if (!attemptId || !opts.enabled) return;
    const release = watching ? attemptWatchRegistry.retain(attemptId) : undefined;
    if (!watching) {
      attemptWatchRegistry.forget(attemptId);
      if (lastLive.current === attemptId) scheduleAttemptRawCatchup(qc, attemptId);
    }
    lastLive.current = watching ? attemptId : undefined;
    return () => {
      release?.();
      if (watching) {
        boundSync.controller.markNeedsCatchup(attemptId);
      } else {
        queueMicrotask(() => {
          const q = qc.getQueryCache().find({ queryKey: ['attempt-raw', attemptId], exact: true });
          if (q && q.state.fetchStatus === 'paused' && !q.isActive()) {
            void qc.cancelQueries({ queryKey: ['attempt-raw', attemptId], exact: true }, { revert: true, silent: true });
          }
        });
      }
    };
  }, [attemptId, opts.enabled, watching, boundSync, qc]);

  const query = useQuery({
    enabled: !!attemptId && opts.enabled,
    refetchInterval: watching && wsStatus !== 'live' ? 2000 : false,
    queryKey: ['attempt-raw', attemptId],
    queryFn: async ({ signal }) => {
      const id = attemptId!;
      if (
        boundSync.controller.consumeTimelineSeed(id) &&
        qc.getQueryData<EventRecord[]>(['attempt-raw', id]) !== undefined
      ) {
        return qc.getQueryData<EventRecord[]>(['attempt-raw', id])!;
      }
      const startGen = boundSync.controller.getState(id).catchupGen;
      try {
        const res = await boundSync.fetchAndMergePass(
          id,
          (aid, afterSeq, limit) => api.getAttemptRaw(aid, afterSeq, limit),
          { live: opts.live, signal },
        );
        if (res.needsMore) {
          window.setTimeout(() => {
            void qc.invalidateQueries({ queryKey: ['attempt-raw', id], exact: true, refetchType: 'active' }, { cancelRefetch: false });
          }, 0);
        }
        return res.merged;
      } catch (err) {
        if (boundSync.controller.hasState(id) && boundSync.controller.getState(id).catchupGen !== startGen) {
          window.setTimeout(() => {
            const qState = qc.getQueryState(['attempt-raw', id]);
            if (
              qState?.fetchStatus === 'idle' &&
              !boundSync.controller.isCaughtUp(id) &&
              !boundSync.controller.isFailedCurrentGen(id)
            ) {
              void qc.invalidateQueries({ queryKey: ['attempt-raw', id], exact: true, refetchType: 'active' }, { cancelRefetch: false });
            }
          }, 0);
        }
        throw err;
      }
    },
    staleTime: settled ? Infinity : 0,
    refetchOnMount: settled ? false : 'always',
  });

  if (!query.isError && syncFailed && !query.isFetching) {
    const fallbackErr = boundSync.controller.getFailedError(attemptId);
    const errObj = fallbackErr instanceof Error ? fallbackErr : new Error(String(fallbackErr ?? '载入原始事件流失败'));
    const hasData = query.data !== undefined;
    return {
      ...query,
      status: 'error',
      isError: true,
      isSuccess: false,
      isPending: false,
      isLoading: false,
      isLoadingError: !hasData,
      isRefetchError: hasData,
      error: errObj,
    } as unknown as UseQueryResult<EventRecord[], Error>;
  }
  return query;
}

export function useTaskGoals(taskId: string | undefined, enabled = true): UseQueryResult<GoalTrailView, Error> {
  const wsStatus = useWorkbenchStore((s) => s.wsStatus);
  return useQuery({
    queryKey: ['task-goals', taskId],
    queryFn: () => api.getTaskGoals(taskId!),
    enabled: !!taskId && enabled,
    staleTime: wsStatus === 'live' ? 30_000 : 10_000,
  });
}

type TaskMCPMutationEntry = {
  chain: Promise<void>;
  pendingCount: number;
  hasConfirmed: boolean;
  lastConfirmedMcps: string[];
};

const taskMcpMutations = new Map<string, TaskMCPMutationEntry>();
const taskMcpListeners = new Set<() => void>();

function notifyTaskMcpListeners() {
  for (const listener of taskMcpListeners) listener();
}

function subscribeTaskMcpMutations(listener: () => void) {
  taskMcpListeners.add(listener);
  return () => {
    taskMcpListeners.delete(listener);
  };
}

export function isTaskMCPsPending(taskId?: string): boolean {
  if (!taskId) return false;
  return (taskMcpMutations.get(taskId)?.pendingCount ?? 0) > 0;
}

export function useTaskMCPsPending(taskId?: string): boolean {
  return useSyncExternalStore(
    subscribeTaskMcpMutations,
    () => isTaskMCPsPending(taskId),
    () => false,
  );
}

/**
 * Serializes per-task MCP attach/detach PUTs across Composer and RightCard in FIFO order
 * without optimistically mutating timeline runtimeConfig before server confirmation.
 */
export function updateTaskMCPsSerialized(
  qc: QueryClient,
  taskId: string,
  computeNext: (currentMcps: string[]) => string[],
  fallbackCurrentMcps?: readonly string[],
): Promise<UpdateTaskMCPsResponse | null> {
  let entry = taskMcpMutations.get(taskId);
  if (!entry) {
    entry = {
      chain: Promise.resolve(),
      pendingCount: 0,
      hasConfirmed: false,
      lastConfirmedMcps: [],
    };
    taskMcpMutations.set(taskId, entry);
  }
  entry.pendingCount += 1;
  notifyTaskMcpListeners();

  const currentEntry = entry;
  const run = async (): Promise<UpdateTaskMCPsResponse | null> => {
    try {
      const key = ['task-timeline', taskId] as const;
      await qc.cancelQueries({ queryKey: key, exact: true });
      const cachedTl = qc.getQueryData<TaskTimelineResponse>(key);
      const baseMcps = cachedTl
        ? parseMCPNamesCSV(cachedTl.runtimeConfig?.mcps)
        : currentEntry.hasConfirmed
          ? currentEntry.lastConfirmedMcps
          : normalizeMCPNames(fallbackCurrentMcps);
      const nextMcps = normalizeMCPNames(computeNext(baseMcps));
      const res = await api.updateTaskMCPs(taskId, { mcps: nextMcps });
      currentEntry.lastConfirmedMcps = parseMCPNamesCSV(res.runtimeConfig?.mcps);
      currentEntry.hasConfirmed = true;
      qc.setQueryData<TaskTimelineResponse>(key, (prev) =>
        prev ? { ...prev, task: res.task, runtimeConfig: res.runtimeConfig } : prev,
      );
      return res;
    } catch (e) {
      toast(errMsg(e), 'err');
      return null;
    } finally {
      currentEntry.pendingCount -= 1;
      const drained = currentEntry.pendingCount === 0;
      if (drained && taskMcpMutations.get(taskId) === currentEntry) {
        taskMcpMutations.delete(taskId);
        void qc.invalidateQueries({ queryKey: ['task-timeline', taskId] });
      }
      notifyTaskMcpListeners();
    }
  };

  const resultPromise = currentEntry.chain.then(run, run);
  currentEntry.chain = resultPromise.then(
    () => undefined,
    () => undefined,
  );
  return resultPromise;
}
