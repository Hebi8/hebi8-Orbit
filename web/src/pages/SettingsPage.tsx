import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type KeyboardEvent as ReactKeyboardEvent } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import {
  Bot,
  Cpu,
  Download,
  Network,
  SlidersHorizontal,
  Sparkles,
  Volume2,
  X,
} from 'lucide-react';
import type { BootstrapResponse } from '../generated/protocol';
import { PairDialog } from '../components/PairDialog';
import {
  useClientDevices,
  useCompanionSettings,
  useDesktopLocalCore,
  useDesktopLocalUpdate,
  useFleetUpdates,
  useNetworkSettings,
  useVoiceSettings,
} from '../hooks/queries';
import { api, canOpenHostSetup, errMsg, hasDesktopBridge, isDesktopShell } from '../lib/api';
import { resolveEffectiveLocalMachineId, resolveStoredOrServerLocalMachineId } from '../lib/ide';
import { parseHash, paths, replaceHash, useRoute } from '../lib/router';
import {
  applyHubMigrationToHandover,
  resolveHubControllerId,
  type HandoverUIState,
} from '../lib/v41';
import { toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import { SettingsAgentsSection } from './settings/SettingsAgentsSection';
import { SettingsAudioSection } from './settings/SettingsAudioSection';
import { SettingsCompanionSection } from './settings/SettingsCompanionSection';
import { SettingsGeneralSection } from './settings/SettingsGeneralSection';
import { SettingsMachinesSection } from './settings/SettingsMachinesSection';
import { SettingsNetworkSection } from './settings/SettingsNetworkSection';
import { SettingsUpdatesSection } from './settings/SettingsUpdatesSection';
import {
  SETTINGS_SECTIONS,
  resolveAgentScopeOnInit,
  resolveExpandedMachineOnInit,
  resolveInitialSettingsSection,
  resolveMachineDeepLinkTransition,
  formatVersionTag,
  summarizeAgentAttention,
  summarizeFleetUpdates,
  type SettingsSectionId,
} from './settings/settingsHelpers';

function sectionIcon(id: SettingsSectionId) {
  switch (id) {
    case 'general':
      return <SlidersHorizontal size={13.5} strokeWidth={1.7} />;
    case 'companion':
      return <Sparkles size={13.5} strokeWidth={1.7} />;
    case 'audio':
      return <Volume2 size={13.5} strokeWidth={1.7} />;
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
  initialAdapter,
  section,
  check,
  onClose,
}: {
  boot: BootstrapResponse;
  initialMachineId?: string;
  initialAdapter?: string;
  section?: SettingsSectionId;
  check?: boolean;
  onClose?: () => void;
}) {
  const qc = useQueryClient();
  const netQ = useNetworkSettings(true);
  const voiceQ = useVoiceSettings(true);
  const companionQ = useCompanionSettings(true);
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

  const hashRoute = useRoute();
  const urlAdapter = hashRoute.name === 'settings' ? hashRoute.adapter : undefined;
  const effectiveInitialAdapter = initialAdapter ?? urlAdapter;

  const [activeSection, setActiveSection] = useState<SettingsSectionId>(() =>
    resolveInitialSettingsSection(initialMachineId, boot.machines, section),
  );

  const [agentScope, setAgentScope] = useState<string>(() =>
    resolveAgentScopeOnInit(boot.machines, section === 'agents' ? initialMachineId : undefined, effectiveLocalId),
  );
  const [agentAdapter, setAgentAdapter] = useState<string | undefined>(effectiveInitialAdapter);

  const consumedInitialRef = useRef<string | null>(
    section !== 'agents' && initialMachineId && boot.machines.some((m) => m.machineId === initialMachineId)
      ? initialMachineId
      : null,
  );

  const [expandedMachine, setExpandedMachine] = useState<string>(() =>
    resolveExpandedMachineOnInit(boot.machines, section === 'agents' ? undefined : initialMachineId),
  );

  // Sync Agent Workbench scope & adapter when navigating to `#/settings?section=agents&machine=<id|_global>&adapter=<adp>`.
  useEffect(() => {
    if (section !== 'agents') return;
    setActiveSection('agents');
    if (initialMachineId) {
      setAgentScope(resolveAgentScopeOnInit(boot.machines, initialMachineId, effectiveLocalId));
    }
    if (effectiveInitialAdapter) {
      setAgentAdapter(effectiveInitialAdapter);
    }
  }, [section, initialMachineId, effectiveInitialAdapter, boot.machines, effectiveLocalId]);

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
    if (tr.shouldClearUrlParam && parseHash(window.location.hash).name === 'settings') {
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
  const dialogRef = useRef<HTMLElement | null>(null);
  const returnFocusRef = useRef<HTMLElement | null>(null);

  useLayoutEffect(() => {
    const prev = typeof document !== 'undefined' ? document.activeElement : null;
    returnFocusRef.current = prev instanceof HTMLElement ? prev : null;
    const dialogEl = dialogRef.current;
    if (dialogEl) {
      if (prev instanceof HTMLElement && !dialogEl.contains(prev)) {
        prev.blur();
      }
      dialogEl.focus({ preventScroll: true });
    }
  }, []);

  useEffect(() => {
    return () => {
      const target = returnFocusRef.current;
      returnFocusRef.current = null;
      if (!target || !target.isConnected) return;
      const active = typeof document !== 'undefined' ? document.activeElement : null;
      if (!active || active === document.body || active === document.documentElement) {
        try {
          target.focus({ preventScroll: true });
        } catch {
          // ignore unfocusable element
        }
      }
    };
  }, []);

  const handleDialogKeyDown = (e: ReactKeyboardEvent<HTMLElement>) => {
    if (e.key !== 'Tab' || pairOpen) return;
    const dialogEl = dialogRef.current;
    if (!dialogEl) return;
    const focusables = [
      ...dialogEl.querySelectorAll<HTMLElement>(
        'button:not([disabled]), [href], input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])',
      ),
    ].filter((el) => el.getAttribute('aria-hidden') !== 'true' && el.style.display !== 'none');
    if (focusables.length === 0) {
      e.preventDefault();
      dialogEl.focus({ preventScroll: true });
      return;
    }
    const first = focusables[0];
    const last = focusables[focusables.length - 1];
    const active = document.activeElement as HTMLElement | null;
    if (e.shiftKey) {
      if (!active || active === dialogEl || active === first || !dialogEl.contains(active)) {
        e.preventDefault();
        last.focus();
      }
    } else if (!active || active === last || !dialogEl.contains(active)) {
      e.preventDefault();
      first.focus();
    }
  };

  useEffect(() => {
    if (!pairOpen) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && !e.isComposing) {
        e.preventDefault();
        setPairOpen(false);
        setPairBindMachine(undefined);
      }
    };
    window.addEventListener('keydown', onKey, true);
    return () => window.removeEventListener('keydown', onKey, true);
  }, [pairOpen]);

  const agentAttention = useMemo(() => summarizeAgentAttention(boot.machines), [boot.machines]);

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
      if (parseHash(window.location.hash).name === 'settings') {
        replaceHash(paths.settingsSection('updates'));
      }
      useWorkbenchStore.setState((s) =>
        s.settingsModal.open && s.settingsModal.check
          ? { settingsModal: { ...s.settingsModal, check: false } }
          : s,
      );
      checkUpdates();
    }
  }, [section, check, checkUpdates]);

  const refreshAgents = useCallback(() => {
    void qc.invalidateQueries({ queryKey: ['bootstrap'] });
    void qc.invalidateQueries({ queryKey: ['machines'] });
    void qc.invalidateQueries({ queryKey: ['agent-defaults'] });
  }, [qc]);

  const refreshAll = useCallback(() => {
    refreshAgents();
    void qc.invalidateQueries({ queryKey: ['network-settings'] });
    void qc.invalidateQueries({ queryKey: ['voice-settings'] });
    void qc.invalidateQueries({ queryKey: ['companion-settings'] });
    void qc.invalidateQueries({ queryKey: ['client-devices'] });
  }, [qc, refreshAgents]);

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
    useWorkbenchStore.setState((s) =>
      s.settingsModal.open ? { settingsModal: { ...s.settingsModal, section: nextSection } } : s,
    );
    if (parseHash(window.location.hash).name === 'settings') {
      if (nextSection === 'agents') {
        replaceHash(paths.settingsAgents(agentScope || undefined, agentAdapter));
        return;
      }
      replaceHash(paths.settingsSection(nextSection));
    }
  };

  const handleAgentScopeChange = (nextScope: string) => {
    setAgentScope(nextScope);
    if (parseHash(window.location.hash).name === 'settings') {
      replaceHash(paths.settingsAgents(nextScope, agentAdapter));
    }
  };

  const handleAgentAdapterChange = (nextAdapter: string) => {
    setAgentAdapter(nextAdapter);
    if (parseHash(window.location.hash).name === 'settings') {
      replaceHash(paths.settingsAgents(agentScope || undefined, nextAdapter));
    }
  };

  const handleToggleMachine = (machineId: string) => {
    consumedInitialRef.current = initialMachineId ?? '__manual__';
    setExpandedMachine((cur) => (cur === machineId ? '' : machineId));
    if (initialMachineId && parseHash(window.location.hash).name === 'settings') {
      replaceHash(paths.settings());
    }
  };

  const handleClose = () => {
    if (onClose) onClose();
    else useWorkbenchStore.getState().closeSettings();
  };

  return (
    <div
      className="settings-modal-layer"
      data-settings-backdrop="true"
      onClick={(e) => {
        if (e.target === e.currentTarget) handleClose();
      }}
    >
      <section
        ref={dialogRef}
        className="settings-modal-dialog"
        role="dialog"
        aria-modal="true"
        aria-label="设置"
        tabIndex={-1}
        onKeyDown={handleDialogKeyDown}
      >
        <header className="settings-modal-hd">
          <span className="settings-modal-title">设置</span>
          <button
            type="button"
            className="ib settings-modal-close"
            title="关闭设置 (Esc)"
            aria-label="关闭设置"
            onClick={handleClose}
          >
            <X size={15} strokeWidth={1.7} />
          </button>
        </header>

        <div className="set-layout">
          <nav className="set-nav" aria-label="设置分区">
            <div className="set-nav-list">
              {SETTINGS_SECTIONS.map((sec) => {
                const active = activeSection === sec.id;
                const showUpdateDot = sec.id === 'updates' && updateSummary.hasAnyUpdate;
                const showAgentDot = sec.id === 'agents' && agentAttention.count > 0;
                const agentDotHint =
                  agentAttention.needsLoginCount > 0 && agentAttention.errorCount > 0
                    ? `有 ${agentAttention.needsLoginCount} 个 Agent 待登录、${agentAttention.errorCount} 个异常`
                    : agentAttention.needsLoginCount > 0
                      ? `有 ${agentAttention.needsLoginCount} 个 Agent 待登录`
                      : `有 ${agentAttention.errorCount} 个 Agent 异常`;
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
                    {showAgentDot && (
                      <span
                        className="set-nav-dot"
                        data-agent-attention-dot="true"
                        title={agentDotHint}
                        aria-label={agentDotHint}
                      />
                    )}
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
                  canOpenHostSetup={canSwitchHost}
                  hasCurrentClient={Boolean(boot.setup?.currentClientId)}
                  onRefreshAll={refreshAll}
                  onCopyValue={(val, label) => void copyValue(val, label)}
                />
              )}

              {activeSection === 'companion' && (
                <SettingsCompanionSection
                  companionSettings={companionQ.data ?? boot.companionSettings ?? undefined}
                  onRefreshAll={refreshAll}
                />
              )}

              {activeSection === 'audio' && (
                <SettingsAudioSection
                  voiceSettings={voiceQ.data ?? boot.voiceSettings ?? undefined}
                  onRefreshAll={refreshAll}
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
                  hubHost={hubHost}
                  actualHubMachineId={actualHubMachineId}
                  effectiveLocalId={effectiveLocalId}
                  initialAgentDefaults={boot.agentDefaults}
                  scope={agentScope}
                  initialAdapter={agentAdapter}
                  onScopeChange={handleAgentScopeChange}
                  onAdapterChange={handleAgentAdapterChange}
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
      </section>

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
    </div>
  );
}
