import { useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { ArrowLeftRight, SlidersHorizontal } from 'lucide-react';
import type { HubHostView, MachineView } from '../generated/protocol';
import { api, canOpenHostSetup, errMsg, isDesktopShell, openDesktopSetup } from '../lib/api';
import { cleanMachineName, humanResourceLabel } from '../lib/format';
import { resolveEffectiveLocalMachineId, resolveStoredOrServerLocalMachineId } from '../lib/ide';
import { useImeGuard } from '../lib/ime';
import { navigate, paths } from '../lib/router';
import { resolveMachineLatency } from '../lib/v41';
import { toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import { useDesktopLocalUpdate, useFleetUpdates, useVisibleMachines } from '../hooks/queries';
import { formatVersionTag, summarizeFleetUpdates } from '../pages/settings/settingsHelpers';
import { RunnerSpool } from './RunnerSpool';
import { DeviceRoleIcon } from './DeviceRoleIcon';
import { WorkbenchIcon } from './WorkbenchIcon';

const OK_RESOURCE_STATES = new Set(['free', 'available', 'ok', 'idle', 'ready', 'unlocked', 'online']);

function NodeRow({
  m,
  isActiveDuty,
  isLocal,
  onOpen,
}: {
  m: MachineView;
  isActiveDuty: boolean;
  isLocal: boolean;
  onOpen: () => void;
}) {
  const res = Object.entries(m.resources ?? {});
  const busyRes = res.filter(([, v]) => !OK_RESOURCE_STATES.has((v.state || '').toLowerCase()));
  const lat = resolveMachineLatency(m);
  const rightToneClass = lat.hasLatency ? lat.tone : lat.tone === 'off' ? 'off' : 'faint';

  return (
    <div className={`node-row-wrap ${lat.tone === 'off' ? 'is-off' : ''}`}>
      <button
        type="button"
        className={`node-row ${lat.tone === 'off' ? 'is-off' : ''}`}
        onClick={onOpen}
        title={m.runnerVersion ? `${m.machineId} · ${m.runnerVersion} · 点击管理` : `${m.machineId} · 点击管理`}
      >
        <DeviceRoleIcon machine={m} isActiveDuty={isActiveDuty} isCurrentDevice={isLocal} size={13.5} />
        <span className="node-name">{m.displayAlias || cleanMachineName(m)}</span>
        <span className={`node-right mono ${rightToneClass}`}>{lat.label}</span>
      </button>
      <RunnerSpool machine={m} />
      {busyRes.length > 0 && (
        <div className="mbusy" style={{ paddingLeft: 22, paddingBottom: 4 }}>
          {busyRes.map(([k, v]) => (
            <div key={k} className="mbusy-i" title={`${k}: ${v.state}`}>
              {humanResourceLabel(k, v.state, v.reason)}
            </div>
          ))}
        </div>
      )}
    </div>
  );
}

export function MachinesPopover({
  machines: initialMachines,
  hubHost,
  defaultWorkspaceName,
  dutyPriority,
  activeDutyMachineId,
  currentMachineId,
}: {
  machines: MachineView[];
  hubHost?: HubHostView | null;
  defaultWorkspaceName?: string;
  dutyPriority?: string[];
  activeDutyMachineId?: string;
  currentMachineId?: string;
}) {
  const qc = useQueryClient();
  const machines = useVisibleMachines(initialMachines);
  const setOpen = useWorkbenchStore((s) => s.setMachinesOpen);
  const storedLocalId = useWorkbenchStore((s) => s.localMachineId);
  const storedLocalSource = useWorkbenchStore((s) => s.localMachineIdSource);
  const workspaceNameOverride = useWorkbenchStore((s) => s.workspaceNameOverride);
  const setWorkspaceNameOverride = useWorkbenchStore((s) => s.setWorkspaceNameOverride);
  const latency = useWorkbenchStore((s) => s.hubLatency);

  // Observe cached update results without starting network checks from this popover.
  const fleet = useFleetUpdates(false);
  const desktop = useDesktopLocalUpdate(false);
  const pureHub = hubHost?.mode === 'pure_hub';
  const workspaceName = workspaceNameOverride || defaultWorkspaceName || 'Home LAN';
  const [renaming, setRenaming] = useState(false);
  const [draftName, setDraftName] = useState(workspaceName);
  const ime = useImeGuard();

  const effectiveLocalId = resolveEffectiveLocalMachineId(
    machines,
    resolveStoredOrServerLocalMachineId({
      storedLocalId,
      storedLocalSource,
      serverCurrentMachineId: currentMachineId,
    }),
    currentMachineId,
  );
  const summary = summarizeFleetUpdates(fleet.data, isDesktopShell() ? desktop.data : undefined, { localDesktopId: effectiveLocalId });
  const onlineCount = machines.filter((m) => m.status === 'online').length;
  const anyOnline = pureHub || machines.length === 0 || onlineCount > 0;

  const primaryDutyId = dutyPriority?.[0] ?? '';
  const primaryMachine = primaryDutyId ? machines.find((m) => m.machineId === primaryDutyId) : undefined;
  const activeDutyMachine = activeDutyMachineId
    ? machines.find((m) => m.machineId === activeDutyMachineId)
    : undefined;
  const isFailoverActive =
    !pureHub &&
    !!primaryDutyId &&
    !!activeDutyMachineId &&
    primaryDutyId !== activeDutyMachineId &&
    (!primaryMachine || primaryMachine.status !== 'online');

  const headerTone =
    latency === null || !anyOnline
      ? 'off'
      : isFailoverActive || (typeof latency === 'number' && latency > 800)
        ? 'mid'
        : 'good';

  const primaryName = primaryMachine ? primaryMachine.displayAlias || cleanMachineName(primaryMachine) : primaryDutyId;
  const dutyName = activeDutyMachine
    ? activeDutyMachine.displayAlias || cleanMachineName(activeDutyMachine)
    : activeDutyMachineId || '';
  const subText =
    headerTone === 'off'
      ? '未连接'
      : isFailoverActive
        ? `${primaryName} 离线 · ${dutyName} 接管`
        : pureHub
          ? `已连接 · 纯主控 + ${onlineCount}/${machines.length} 节点在线`
          : `已连接 · ${onlineCount}/${machines.length} 在线`;

  const saveName = async () => {
    const trimmed = draftName.trim();
    try {
      await api.updateNetworkSettings({ workspaceName: trimmed });
      setWorkspaceNameOverride('');
      setRenaming(false);
      void qc.invalidateQueries({ queryKey: ['bootstrap'] });
      void qc.invalidateQueries({ queryKey: ['network-settings'] });
      toast(`已更新空间名称：${trimmed || defaultWorkspaceName || 'Home LAN'}`);
    } catch (e) {
      toast(errMsg(e), 'err');
    }
  };

  return (
    <>
      <div
        className="scrim"
        style={{ background: 'transparent', backdropFilter: 'none', zIndex: 54 }}
        onClick={() => setOpen(false)}
      />
      <section
        className="pop mach ws-pop"
        style={{ left: 10, bottom: 48, width: 268, maxHeight: 'calc(100vh - 80px)' }}
        role="dialog"
        aria-label="网络与节点状态"
      >
        <div className="pop-b">
          <div className="ws-pop-hd">
            <div>
              <div className="ws-pop-title">
                <span className={`ws-dot ${headerTone}`} aria-hidden="true" />
                <span>{workspaceName}</span>
              </div>
              <div className="ws-pop-sub">{subText}</div>
            </div>
            <button
              type="button"
              className="ws-rename-btn"
              onClick={() => {
                setDraftName(workspaceName);
                setRenaming((v) => !v);
              }}
            >
              {renaming ? '取消' : '改名'}
            </button>
          </div>

          {renaming && (
            <div className="ws-rename-row">
              <input
                className="ws-rename-input"
                value={draftName}
                onChange={(e) => setDraftName(e.target.value)}
                {...ime.compositionProps}
                onKeyDown={(e) => {
                  if (ime.isImeEnter(e)) return;
                  if (e.key === 'Enter') void saveName();
                  if (e.key === 'Escape') setRenaming(false);
                }}
                autoFocus
                aria-label="全局空间名称"
              />
              <button type="button" className="btn pri" onClick={() => void saveName()}>
                确定
              </button>
            </div>
          )}

          <div className="ws-section-lbl">节点</div>
          <div className="node-list">
            {pureHub && (
              <button type="button" className="node-row" onClick={() => {
                setOpen(false);
                navigate(paths.settingsSection('network'));
              }}>
                <WorkbenchIcon name="Crown" size={13.5} />
                <span className="node-name">{hubHost.displayAlias || hubHost.displayName}</span>
                <span className="node-right muted">纯主控{typeof latency === 'number' && ` · ${latency}ms`}</span>
              </button>
            )}
            {machines.length === 0 && !pureHub ? (
              <div className="node-row faint">未检测到节点</div>
            ) : (
              machines.map((m) => {
                const isHubLocal = m.transportMode === 'local_ws';
                return (
                  <NodeRow
                    key={m.machineId}
                    m={m}
                    isActiveDuty={!pureHub && (activeDutyMachineId ? m.machineId === activeDutyMachineId : isHubLocal)}
                    isLocal={!!effectiveLocalId && m.machineId === effectiveLocalId}
                    onOpen={() => {
                      setOpen(false);
                      navigate(paths.settings(m.machineId));
                    }}
                  />
                );
              })
            )}
          </div>

          <div className="ws-pop-foot">
            {summary.totalAvailableCount > 0 && (
              <button type="button" className="ws-settings-btn" onClick={() => {
                setOpen(false);
                navigate(paths.settingsSection('updates'));
              }}>
                可更新至 {formatVersionTag(summary.latestTag)}
              </button>
            )}
            {canOpenHostSetup() && (
              <button
                type="button"
                className="ws-settings-btn"
                onClick={() => {
                  setOpen(false);
                  openDesktopSetup();
                }}
              >
                <ArrowLeftRight size={12} strokeWidth={1.6} />
                <span>切换网络</span>
              </button>
            )}
            <button
              type="button"
              className="ws-settings-btn"
              onClick={() => {
                setOpen(false);
                navigate(paths.settingsSection('network'));
              }}
            >
              <SlidersHorizontal size={12} strokeWidth={1.6} />
              <span>网络与节点设置</span>
            </button>
          </div>
        </div>
      </section>
    </>
  );
}
