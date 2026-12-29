import { useEffect, useMemo, useRef, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import {
  Bot,
  Cpu,
  Download,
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
  useVoiceSettings,
} from '../hooks/queries';
import { api, canOpenHostSetup, errMsg, hasDesktopBridge, isDesktopShell } from '../lib/api';
import { resolveEffectiveLocalMachineId, resolveStoredOrServerLocalMachineId } from '../lib/ide';
import { navigate, paths, replaceHash } from '../lib/router';
import {
  applyHubMigrationToHandover,
  resolveHubControllerId,
  type HandoverUIState,
} from '../lib/v41';
import { toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import { SettingsAgentsSection } from './settings/SettingsAgentsSection';
import { SettingsGeneralSection } from './settings/SettingsGeneralSection';
import { SettingsMachinesSection } from './settings/SettingsMachinesSection';
import { SettingsNetworkSection } from './settings/SettingsNetworkSection';
import { SettingsUpdatesSection } from './settings/SettingsUpdatesSection';
import {
  GLOBAL_AGENT_SCOPE,
  SETTINGS_SECTIONS,
  resolveAgentScopeOnInit,
  resolveExpandedMachineOnInit,
  resolveInitialSettingsSection,
  resolveMachineDeepLinkTransition,
  formatVersionTag,
  summarizeFleetUpdates,
  type SettingsSectionId,
} from './settings/settingsHelpers';

function sectionIcon(id: SettingsSectionId) {
  switch (id) {
    case 'general':
      return <SlidersHorizontal size={13.5} strokeWidth={1.7} />;
    case 'network':
      return <Network size={13.5} strokeWidth={1.7} />;
    case 'agents':
      return <Bot size={13.5} strokeWidth={1.7} />;
    case 'machines':
      return <Cpu size={13.5} strokeWidth={1.7} />;
    case 'updates':
      return <Download size={13.5} strokeWidth={1.7} />;
  }
}

export function SettingsPage({
  boot,
  initialMachineId,
  section,
  check,
}: {
  boot: BootstrapResponse;
  initialMachineId?: string;
  section?: SettingsSectionId;
  check?: boolean;
}) {
  const qc = useQueryClient();
  const netQ = useNetworkSettings(true);
  const voiceQ = useVoiceSettings(true);
  const clientsQ = useClientDevices(true);
  const inDesktop = isDesktopShell();
  const canSwitchHost = canOpenHostSetup();
  const hasDesktopHelper = hasDesktopBridge();
  const localCoreQ = useDesktopLocalCore(hasDesktopHelper);
  const fleetUpdatesQ = useFleetUpdates(true);
  const desktopUpdatePending = useWorkbenchStore((s) => s.desktopUpdatePending);
  const desktopUpdateQ = useDesktopLocalUpdate(hasDesktopHelper);

  const storedLocalId = useWorkbenchStore((s) => s.localMachineId);
  const storedLocalSource = useWorkbenchStore((s) => s.localMachineIdSource);
  const hubMigration = useWorkbenchStore((s) => s.hubMigration);

  const net = netQ.data;
  const workspaceName = net?.workspaceName || boot.workspaceName || 'Home LAN';
  const discoveryId = net?.discoveryId || boot.setup?.discoveryId || '';
  const hubHost = net?.hubHost ?? boot.setup?.hubHost;
  const actualHubMachineId = resolveHubControllerId(boot.machines, hubHost);
  const fleetHubVersion = fleetUpdatesQ.data?.hubVersion;
  useEffect(() => {
    if (!fleetHubVersion || !hubHost?.hubVersion || fleetHubVersion === hubHost.hubVersion) return;
    void qc.invalidateQueries({ queryKey: ['bootstrap'] });
    void qc.invalidateQueries({ queryKey: ['network-settings'] });
  }, [fleetHubVersion, hubHost?.hubVersion, qc]);
  const effectiveLocalId = resolveEffectiveLocalMachineId(
    boot.machines,
    resolveStoredOrServerLocalMachineId({
      storedLocalId,
      storedLocalSource,
      serverCurrentMachineId: boot.setup?.currentMachineId,
    }),
    boot.setup?.currentMachineId,
  );

  const [activeSection, setActiveSection] = useState<SettingsSectionId>(() =>
    resolveInitialSettingsSection(initialMachineId, boot.machines, section),
  );

  const [agentScope, setAgentScope] = useState<string>(() =>
    resolveAgentScopeOnInit(boot.machines, section === 'agents' ? initialMachineId : undefined),
  );

  const consumedInitialRef = useRef<string | null>(
    section !== 'agents' && initialMachineId && boot.machines.some((m) => m.machineId === initialMachineId)
      ? initialMachineId
      : null,
  );

  const [expandedMachine, setExpandedMachine] = useState<string>(() =>
    resolveExpandedMachineOnInit(boot.machines, section === 'agents' ? undefined : initialMachineId),
  );

  // Sync Agent Workbench scope when navigating to `#/settings?section=agents&machine=<id|_global>`.
  useEffect(() => {
    if (section !== 'agents') return;
    setActiveSection('agents');
    if (initialMachineId) {
      setAgentScope(resolveAgentScopeOnInit(boot.machines, initialMachineId));
    }
  }, [section, initialMachineId, boot.machines]);

  // Preserve deep-link behavior: navigating to `#/settings?machine=<id>` (without `section=agents`)
  // switches to `machines` and expands the target machine card only when the target exists; clears
  // invalid deep-links so subsequent machine list updates never bounce the user back to `machines`.
  useEffect(() => {
    const tr = resolveMachineDeepLinkTransition({
      initialMachineId,
      consumedInitialId: consumedInitialRef.current,
      machines: boot.machines,
      section,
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
  }, [initialMachineId, boot.machines, section]);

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
        desktopPending: desktopUpdatePending !== null, localDesktopId: effectiveLocalId,
      }),
    [fleetUpdatesQ.data, desktopUpdateQ.data, desktopUpdatePending, effectiveLocalId],
  );

  const { mutate: checkUpdates, isPending: checking } = useMutation({
    mutationFn: api.checkFleetUpdate,
    onSuccess: async (next) => {
      await qc.cancelQueries({ queryKey: ['fleet-updates'] });
      qc.setQueryData(['fleet-updates'], next);
      toast(next.latest?.tag && !next.latest.error ? `已检查最新版本：${formatVersionTag(next.latest.tag)}` : '已完成版本检查');
    },
    onError: (error) => {
      toast(errMsg(error), 'err');
      void qc.invalidateQueries({ queryKey: ['fleet-updates'] });
    },
    onSettled: () => {
      if (hasDesktopHelper) void qc.invalidateQueries({ queryKey: ['desktop-local-update'] });
    },
  });
  const consumedCheck = useRef(false);
  useEffect(() => {
    if (section) setActiveSection(section);
    if (!check) consumedCheck.current = false;
    if (section === 'updates' && check && !consumedCheck.current) {
      consumedCheck.current = true;
      replaceHash(paths.settingsSection('updates'));
      checkUpdates();
    }
  }, [section, check, checkUpdates]);

  const refreshAgents = () => {
    void qc.invalidateQueries({ queryKey: ['bootstrap'] });
    void qc.invalidateQueries({ queryKey: ['machines'] });
    void qc.invalidateQueries({ queryKey: ['agent-defaults'] });
  };

  const refreshAll = () => {
    refreshAgents();
    void qc.invalidateQueries({ queryKey: ['network-settings'] });
    void qc.invalidateQueries({ queryKey: ['voice-settings'] });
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
    if (nextSection !== 'machines') {
      consumedInitialRef.current = null;
    }
    setActiveSection(nextSection);
    if (nextSection === 'agents') {
      replaceHash(
        agentScope && agentScope !== GLOBAL_AGENT_SCOPE
          ? paths.settingsAgents(agentScope)
          : paths.settingsAgents(),
      );
      return;
    }
    replaceHash(paths.settingsSection(nextSection));
  };

  const handleAgentScopeChange = (nextScope: string) => {
    setAgentScope(nextScope);
    replaceHash(paths.settingsAgents(nextScope));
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
      <PageHeader mobileBack={{ label: '返回总览', onClick: () => navigate(paths.home()) }}>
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

        <div className={`set-pane ${activeSection === 'agents' ? 'is-agents' : ''}`}>
          <div className={`set-wrap ${activeSection === 'agents' ? 'is-agents' : ''}`}>
            {activeSection === 'general' && (
              <SettingsGeneralSection
                workspaceName={workspaceName}
                discoveryId={discoveryId}
                inDesktop={inDesktop}
                canOpenHostSetup={canSwitchHost}
                hasCurrentClient={Boolean(boot.setup?.currentClientId)}
                voiceSettings={voiceQ.data ?? boot.voiceSettings ?? undefined}
                onRefreshAll={refreshAll}
                onCopyValue={(val, label) => void copyValue(val, label)}
              />
            )}

            {activeSection === 'network' && (
              <SettingsNetworkSection
                boot={boot}
                hubHost={hubHost}
                net={net}
                clients={clientsQ.data ?? []}
                inDesktop={inDesktop}
                canOpenHostSetup={canSwitchHost}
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

            {activeSection === 'agents' && (
              <SettingsAgentsSection
                machines={boot.machines}
                initialAgentDefaults={boot.agentDefaults}
                scope={agentScope}
                onScopeChange={handleAgentScopeChange}
                onOpenPair={() => {
                  setPairBindMachine(undefined);
                  setPairOpen(true);
                }}
                onRefreshAgents={refreshAgents}
              />
            )}

            {activeSection === 'machines' && (
              <SettingsMachinesSection
                machines={boot.machines}
                hubHost={hubHost}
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

            {activeSection === 'updates' && (
              <SettingsUpdatesSection
                boot={boot}
                fleet={fleetUpdatesQ.data}
                fleetLoading={fleetUpdatesQ.isLoading}
                fleetError={fleetUpdatesQ.error}
                desktop={desktopUpdateQ.data}
                desktopLoading={desktopUpdateQ.isLoading}
                desktopPending={desktopUpdatePending}
                checking={checking}
                onCheckUpdates={checkUpdates}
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
