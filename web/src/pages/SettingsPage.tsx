import { useEffect, useMemo, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import {
  Cpu,
  Download,
  MessageSquareText,
  Network,
  SlidersHorizontal,
} from 'lucide-react';
import type { BootstrapResponse } from '../generated/protocol';
import { PageHeader } from '../components/PageHeader';
import { PairDialog } from '../components/PairDialog';
import {
  useClientDevices,
  useDesktopLocalCore,
  useDesktopLocalUpdate,
  useFleetUpdates,
  useNetworkSettings,
} from '../hooks/queries';
import { getDesktopHelperPort, isDesktopShell } from '../lib/api';
import { resolveEffectiveLocalMachineId } from '../lib/ide';
import { paths, replaceHash } from '../lib/router';
import {
  applyHubMigrationToHandover,
  resolveActualHubMachine,
  type HandoverUIState,
} from '../lib/v41';
import { toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import { SettingsGeneralSection } from './settings/SettingsGeneralSection';
import { SettingsMachinesSection } from './settings/SettingsMachinesSection';
import { SettingsNetworkSection } from './settings/SettingsNetworkSection';
import { SettingsSessionSection } from './settings/SettingsSessionSection';
import { SettingsUpdatesSection } from './settings/SettingsUpdatesSection';
import {
  SETTINGS_SECTIONS,
  resolveExpandedMachineOnInit,
  resolveInitialSettingsSection,
  resolveMachineDeepLinkTransition,
  shouldClearDesktopPending,
  summarizeFleetUpdates,
  type DesktopUpdatePendingState,
  type SettingsSectionId,
} from './settings/settingsHelpers';

function sectionIcon(id: SettingsSectionId) {
  switch (id) {
    case 'general':
      return <SlidersHorizontal size={13.5} strokeWidth={1.7} />;
    case 'network':
      return <Network size={13.5} strokeWidth={1.7} />;
    case 'machines':
      return <Cpu size={13.5} strokeWidth={1.7} />;
    case 'session':
      return <MessageSquareText size={13.5} strokeWidth={1.7} />;
    case 'updates':
      return <Download size={13.5} strokeWidth={1.7} />;
  }
}

export function SettingsPage({
  boot,
  initialMachineId,
}: {
  boot: BootstrapResponse;
  initialMachineId?: string;
}) {
  const qc = useQueryClient();
  const netQ = useNetworkSettings(true);
  const clientsQ = useClientDevices(true);
  const inDesktop = isDesktopShell();
  const desktopHelperPort = inDesktop ? getDesktopHelperPort() : null;
  const hasDesktopHelper = inDesktop && desktopHelperPort !== null;
  const localCoreQ = useDesktopLocalCore(hasDesktopHelper);
  const fleetUpdatesQ = useFleetUpdates(true);
  const [desktopUpdatePending, setDesktopUpdatePending] = useState<DesktopUpdatePendingState | null>(null);
  const desktopUpdateQ = useDesktopLocalUpdate(hasDesktopHelper, desktopUpdatePending !== null);

  const storedLocalId = useWorkbenchStore((s) => s.localMachineId);
  const hubMigration = useWorkbenchStore((s) => s.hubMigration);

  const net = netQ.data;
  const workspaceName = net?.workspaceName || boot.workspaceName || 'Home LAN';
  const discoveryId = net?.discoveryId || boot.setup?.discoveryId || '';
  const actualHubMachine = resolveActualHubMachine(boot.machines);
  const actualHubMachineId = actualHubMachine?.machineId || '';
  const effectiveLocalId = resolveEffectiveLocalMachineId(
    boot.machines,
    boot.setup?.currentMachineId || storedLocalId,
  );

  const [activeSection, setActiveSection] = useState<SettingsSectionId>(() =>
    resolveInitialSettingsSection(initialMachineId, boot.machines),
  );

  const consumedInitialRef = useRef<string | null>(
    initialMachineId && boot.machines.some((m) => m.machineId === initialMachineId) ? initialMachineId : null,
  );

  const [expandedMachine, setExpandedMachine] = useState<string>(() =>
    resolveExpandedMachineOnInit(boot.machines, initialMachineId),
  );

  // Preserve deep-link behavior: navigating to `#/settings?machine=<id>` switches to `machines`
  // and expands the target machine card only when the target exists; clears invalid deep-links
  // so subsequent machine list updates never bounce the user back to `machines`.
  useEffect(() => {
    const tr = resolveMachineDeepLinkTransition({
      initialMachineId,
      consumedInitialId: consumedInitialRef.current,
      machines: boot.machines,
    });
    consumedInitialRef.current = tr.nextConsumedId;
    if (tr.shouldActivateMachinesSection) {
      setActiveSection('machines');
    }
    if (tr.nextExpandedMachine) {
      setExpandedMachine(tr.nextExpandedMachine);
    }
    if (tr.shouldClearUrlParam) {
      replaceHash(paths.settings());
    }
  }, [initialMachineId, boot.machines]);

  // Lift handover state to shell so switching sections mid-handover keeps live state intact.
  const [handover, setHandover] = useState<HandoverUIState | null>(null);
  const [handoverBusy, setHandoverBusy] = useState(false);

  useEffect(() => {
    if (!hubMigration || !handover) return;
    const next = applyHubMigrationToHandover(handover, hubMigration);
    if (next && next !== handover) {
      setHandoverBusy(false);
      setHandover(next);
    }
  }, [hubMigration, handover]);

  const [pairOpen, setPairOpen] = useState(false);
  const [pairBindMachine, setPairBindMachine] = useState<string | undefined>(undefined);

  const updateSummary = useMemo(
    () =>
      summarizeFleetUpdates(fleetUpdatesQ.data, desktopUpdateQ.data, {
        desktopPending: desktopUpdatePending !== null,
      }),
    [fleetUpdatesQ.data, desktopUpdateQ.data, desktopUpdatePending],
  );

  // Stop forced desktop polling only after POST has finished and a newer post-submit state arrives
  // (never cleared prematurely by a stale pre-submit `failed` state during retry).
  useEffect(() => {
    if (shouldClearDesktopPending(desktopUpdatePending, desktopUpdateQ.data, updateSummary)) {
      setDesktopUpdatePending(null);
    }
  }, [desktopUpdatePending, desktopUpdateQ.data, updateSummary]);

  const refreshAll = () => {
    void qc.invalidateQueries({ queryKey: ['bootstrap'] });
    void qc.invalidateQueries({ queryKey: ['machines'] });
    void qc.invalidateQueries({ queryKey: ['network-settings'] });
    void qc.invalidateQueries({ queryKey: ['client-devices'] });
  };

  const copyValue = async (val: string, label: string) => {
    try {
      if (!navigator.clipboard?.writeText) {
        throw new Error('clipboard unavailable');
      }
      await navigator.clipboard.writeText(val);
      toast(`已复制${label}`);
    } catch {
      toast(val);
    }
  };

  const handleSelectSection = (nextSection: SettingsSectionId) => {
    setActiveSection(nextSection);
    if (nextSection !== 'machines' && initialMachineId) {
      replaceHash(paths.settings());
    }
  };

  const handleToggleMachine = (machineId: string) => {
    consumedInitialRef.current = initialMachineId ?? '__manual__';
    setExpandedMachine((cur) => (cur === machineId ? '' : machineId));
    if (initialMachineId) {
      replaceHash(paths.settings());
    }
  };

  return (
    <main className="main">
      <PageHeader>
        <span className="ttl">设置</span>
      </PageHeader>

      <div className="set-layout">
        <nav className="set-nav" aria-label="设置分区">
          <div className="set-nav-list">
            {SETTINGS_SECTIONS.map((sec) => {
              const active = activeSection === sec.id;
              const showUpdateDot = sec.id === 'updates' && updateSummary.hasAnyUpdate;
              return (
                <button
                  key={sec.id}
                  type="button"
                  className={`set-nav-item ${active ? 'on' : ''}`}
                  aria-current={active ? 'page' : undefined}
                  onClick={() => handleSelectSection(sec.id)}
                >
                  <span className="set-nav-ico" aria-hidden="true">
                    {sectionIcon(sec.id)}
                  </span>
                  <span className="set-nav-lbl ell">{sec.label}</span>
                  {showUpdateDot && (
                    <span
                      className="set-nav-dot"
                      title={
                        updateSummary.totalAvailableCount > 0
                          ? `有 ${updateSummary.totalAvailableCount} 台设备可一键更新`
                          : `有 ${updateSummary.bundleManagedUpdatableCount} 台设备需本机桌面更新`
                      }
                      aria-label={
                        updateSummary.totalAvailableCount > 0
                          ? `有 ${updateSummary.totalAvailableCount} 台设备可一键更新`
                          : `有 ${updateSummary.bundleManagedUpdatableCount} 台设备需本机桌面更新`
                      }
                    />
                  )}
                </button>
              );
            })}
          </div>
        </nav>

        <div className="set-pane">
          <div className="set-wrap">
            {activeSection === 'general' && (
              <SettingsGeneralSection
                workspaceName={workspaceName}
                discoveryId={discoveryId}
                inDesktop={inDesktop}
                hasCurrentClient={Boolean(boot.setup?.currentClientId)}
                onRefreshAll={refreshAll}
                onCopyValue={(val, label) => void copyValue(val, label)}
              />
            )}

            {activeSection === 'network' && (
              <SettingsNetworkSection
                boot={boot}
                net={net}
                clients={clientsQ.data ?? []}
                inDesktop={inDesktop}
                actualHubMachineId={actualHubMachineId}
                effectiveLocalId={effectiveLocalId}
                handover={handover}
                setHandover={setHandover}
                handoverBusy={handoverBusy}
                setHandoverBusy={setHandoverBusy}
                onRefreshAll={refreshAll}
                onCopyValue={(val, label) => void copyValue(val, label)}
              />
            )}

            {activeSection === 'machines' && (
              <SettingsMachinesSection
                machines={boot.machines}
                actualHubMachineId={actualHubMachineId}
                effectiveLocalId={effectiveLocalId}
                expandedMachine={expandedMachine}
                onToggleMachine={handleToggleMachine}
                onClearExpanded={() => setExpandedMachine('')}
                onOpenPair={(bindMachineId) => {
                  setPairBindMachine(bindMachineId);
                  setPairOpen(true);
                }}
                onRefreshAll={refreshAll}
              />
            )}

            {activeSection === 'session' && <SettingsSessionSection />}

            {activeSection === 'updates' && (
              <SettingsUpdatesSection
                boot={boot}
                fleet={fleetUpdatesQ.data}
                fleetLoading={fleetUpdatesQ.isLoading}
                fleetError={fleetUpdatesQ.error}
                desktop={desktopUpdateQ.data}
                desktopLoading={desktopUpdateQ.isLoading}
                desktopPending={desktopUpdatePending}
                onDesktopPendingChange={setDesktopUpdatePending}
                localCore={localCoreQ.data}
                inDesktop={inDesktop}
                hasDesktopHelper={hasDesktopHelper}
                actualHubMachineId={actualHubMachineId}
                effectiveLocalId={effectiveLocalId}
                onCopyValue={(val, label) => void copyValue(val, label)}
              />
            )}
          </div>
        </div>
      </div>

      <PairDialog
        open={pairOpen}
        bindMachineId={pairBindMachine}
        machines={boot.machines}
        onPaired={(machineId) => {
          consumedInitialRef.current = initialMachineId ?? '__paired__';
          setActiveSection('machines');
          setExpandedMachine(machineId);
          refreshAll();
        }}
        onClose={() => {
          setPairOpen(false);
          setPairBindMachine(undefined);
        }}
      />
    </main>
  );
}
