import { useRef, useState, type Dispatch, type SetStateAction } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import {
  ArrowLeftRight,
  ArrowUp,
  ArrowUpRight,
  Check,
  CircleAlert,
  Copy,
  Globe,
  GripVertical,
  Hand,
  LogOut,
  MonitorSmartphone,
  Radar,
  RefreshCw,
  X,
} from 'lucide-react';
import type {
  BootstrapResponse,
  HubHostView,
  ClientDeviceView,
  MachineView,
  NetworkDiscoverResponse,
  NetworkSettingsView,
  TailscaleEnableResponse,
} from '../../generated/protocol';
import { DeviceRoleIcon } from '../../components/DeviceRoleIcon';
import { StatusMark } from '../../components/StatusMark';
import { api, errMsg, openDesktopSetup, setStoredClientToken } from '../../lib/api';
import { cleanMachineName, relTime } from '../../lib/format';
import {
  isSafeMigrationOrigin,
  mapHandoverResultToState,
  reconcileHandoverState,
  resolveMachineLatency,
  type HandoverUIState,
} from '../../lib/v41';
import { toast } from '../../store/useWorkbenchStore';
import { HubHostRow } from './HubHostRow';

export interface SettingsNetworkSectionProps {
  boot: BootstrapResponse;
  hubHost?: HubHostView | null;
  net?: NetworkSettingsView;
  clients: ClientDeviceView[];
  inDesktop: boolean;
  canOpenHostSetup?: boolean;
  actualHubMachineId: string;
  effectiveLocalId: string;
  handover: HandoverUIState | null;
  setHandover: Dispatch<SetStateAction<HandoverUIState | null>>;
  handoverBusy: boolean;
  setHandoverBusy: Dispatch<SetStateAction<boolean>>;
  onRefreshAll: () => void;
  onCopyValue: (val: string, label: string) => void;
}

export function SettingsNetworkSection({
  boot,
  hubHost,
  net,
  clients,
  inDesktop,
  canOpenHostSetup,
  actualHubMachineId,
  effectiveLocalId,
  handover,
  setHandover,
  handoverBusy,
  setHandoverBusy,
  onRefreshAll,
  onCopyValue,
}: SettingsNetworkSectionProps) {
  const qc = useQueryClient();
  const showHostSetup = canOpenHostSetup ?? inDesktop;

  const dutyPriority = net?.dutyPriority ?? boot.setup?.dutyPriority ?? [];
  const activeDutyId = net?.activeDutyMachineId || boot.setup?.activeDutyMachineId || '';

  const [savingDuty, setSavingDuty] = useState(false);
  const [optimisticDutyOrder, setOptimisticDutyOrder] = useState<string[] | null>(null);
  const [draggingDutyId, setDraggingDutyId] = useState<string | null>(null);
  const [dropTarget, setDropTarget] = useState<{ id: string; edge: 'before' | 'after' } | null>(null);
  const draggingDutyRef = useRef<string | null>(null);

  const [tsLoading, setTsLoading] = useState(false);
  const [tsConfirm, setTsConfirm] = useState<TailscaleEnableResponse | null>(null);
  const [discovering, setDiscovering] = useState(false);
  const [discoveryRes, setDiscoveryRes] = useState<NetworkDiscoverResponse | null>(null);

  const machineMap = new Map(boot.machines.map((m) => [m.machineId, m]));
  const effectiveDutyPriority = optimisticDutyOrder ?? dutyPriority;
  const dutyMachines = effectiveDutyPriority
    .map((id) => machineMap.get(id))
    .filter((m): m is MachineView => !!m);
  const primaryDutyMachine = dutyMachines[0];
  const pureHub = hubHost?.mode === 'pure_hub';
  const isFailoverActive =
    !pureHub &&
    !!primaryDutyMachine &&
    !!activeDutyId &&
    primaryDutyMachine.machineId !== activeDutyId &&
    primaryDutyMachine.status !== 'online';

  const saveDutyOrder = async (nextOrder: string[]) => {
    setOptimisticDutyOrder(nextOrder);
    setSavingDuty(true);
    try {
      const updated = await api.updateNetworkSettings({ dutyPriority: nextOrder });
      qc.setQueryData<NetworkSettingsView>(['network-settings'], updated);
      qc.setQueryData<BootstrapResponse>(['bootstrap'], (prev) =>
        prev
          ? {
              ...prev,
              setup: prev.setup
                ? {
                    ...prev.setup,
                    dutyPriority: updated.dutyPriority,
                    activeDutyMachineId: updated.activeDutyMachineId,
                  }
                : prev.setup,
            }
          : prev,
      );
      setOptimisticDutyOrder(null);
      onRefreshAll();
      toast('已调整主控顺位');
    } catch (e) {
      setOptimisticDutyOrder(null);
      toast(errMsg(e), 'err');
    } finally {
      setSavingDuty(false);
    }
  };

  const pinDutyMachine = async (machineId: string) => {
    const base = optimisticDutyOrder ?? dutyPriority;
    const next = [machineId, ...base.filter((id) => id !== machineId)];
    await saveDutyOrder(next);
  };

  const openHandoverConfirm = (targetMachineId: string) => {
    if (handoverBusy) return;
    const fromId = actualHubMachineId;
    if (!fromId || (!pureHub && fromId === targetMachineId)) return;
    setHandover({
      phase: 'confirm',
      fromMachineId: fromId,
      targetMachineId,
    });
  };

  /** Runs strictly `dryRun: true` preflight check; when ready, returns to `confirm` without executing handover. */
  const runHandoverPreflight = async (fromMachineId: string, targetMachineId: string) => {
    if (handoverBusy) return;
    setHandoverBusy(true);
    try {
      const preflight = await api.handoverHub({ targetMachineId, dryRun: true });
      const nextState = mapHandoverResultToState({ fromMachineId, targetMachineId }, preflight, {
        dryRun: true,
      });
      setHandover((cur) => reconcileHandoverState(cur, nextState));
    } finally {
      setHandoverBusy(false);
    }
  };

  /** Executes the real primary handover (`dryRun: false`) ONLY after explicit user confirmation. */
  const executeHandover = async (fromMachineId: string, targetMachineId: string) => {
    if (handoverBusy) return;
    setHandoverBusy(true);
    setHandover((cur) =>
      reconcileHandoverState(cur, {
        phase: 'transferring',
        fromMachineId,
        targetMachineId,
        newHubUrl: cur?.targetMachineId === targetMachineId ? cur.newHubUrl : undefined,
      }),
    );
    try {
      const res = await api.handoverHub({ targetMachineId, dryRun: false });
      const nextState = mapHandoverResultToState({ fromMachineId, targetMachineId }, res);
      setHandover((cur) => reconcileHandoverState(cur, nextState));
      if (nextState.phase === 'completed') {
        onRefreshAll();
      }
    } finally {
      setHandoverBusy(false);
    }
  };

  const handleDutyDrop = (targetId: string, edge: 'before' | 'after', transferredId?: string) => {
    const dragId = draggingDutyRef.current || transferredId || '';
    draggingDutyRef.current = null;
    setDraggingDutyId(null);
    setDropTarget(null);
    if (!dragId || dragId === targetId || savingDuty || handover?.phase === 'transferring') return;
    const currentOrder = dutyMachines.map((m) => m.machineId);
    if (!currentOrder.includes(dragId) || !currentOrder.includes(targetId)) return;
    const without = currentOrder.filter((id) => id !== dragId);
    const targetIdx = without.indexOf(targetId);
    if (targetIdx < 0) return;
    const insertIdx = edge === 'before' ? targetIdx : targetIdx + 1;
    without.splice(insertIdx, 0, dragId);
    if (without.every((id, i) => id === currentOrder[i])) return;

    // Dragging an online full standby node into index 0 initiates controlled primary handover
    // against the current Hub, including a standalone controller.
    const draggedMachine = machineMap.get(dragId);
    if (
      insertIdx === 0 &&
      draggedMachine &&
      draggedMachine.role === 'full' &&
      draggedMachine.status === 'online' &&
      draggedMachine.transportMode !== 'local_ws' &&
      draggedMachine.transportMode !== 'ssh_outbound' &&
      actualHubMachineId &&
      (pureHub || dragId !== actualHubMachineId)
    ) {
      openHandoverConfirm(dragId);
      return;
    }

    void saveDutyOrder(without);
  };

  const triggerTailscaleShare = async (confirm = false, port?: number) => {
    setTsLoading(true);
    try {
      const res = await api.enableTailscaleShare({ confirm, port });
      if (res.needsConfirm) {
        setTsConfirm(res);
      } else {
        setTsConfirm(null);
        onRefreshAll();
        toast(res.origin ? `已开启 Tailscale 共享：${res.origin}` : '已开启外部接入');
      }
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setTsLoading(false);
    }
  };

  const triggerTailscaleDisable = async () => {
    setTsLoading(true);
    try {
      await api.disableTailscaleShare();
      setTsConfirm(null);
      onRefreshAll();
      toast('已关闭 Tailscale 外部接入');
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setTsLoading(false);
    }
  };

  const scanNetworks = async () => {
    setDiscovering(true);
    try {
      const res = await api.discoverNetworks();
      setDiscoveryRes(res);
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setDiscovering(false);
    }
  };

  const revokeClientDevice = async (clientId: string, name: string, isCurrent?: boolean) => {
    try {
      await api.revokeClient(clientId);
      if (isCurrent) {
        setStoredClientToken('');
        window.location.reload();
        return;
      }
      onRefreshAll();
      toast(`已移除客户端设备：${name}`);
    } catch (e) {
      toast(errMsg(e), 'err');
    }
  };

  return (
    <div className="set-stack">
      <section className="set-sec">
        <div className="set-hd">
          <h2>网络与主控</h2>
        </div>

        {hubHost && <HubHostRow key={hubHost.machineId} host={hubHost} onRefresh={onRefreshAll} onCopyValue={onCopyValue} />}
        {dutyMachines.length > 0 && (
          <div className="set-row">
            <div className="set-k">主控顺位</div>
            <div className="set-v">
              <div className="duty-list">
                {dutyMachines.map((m, idx) => {
                  const isActualHub = !pureHub && m.machineId === actualHubMachineId;
                  const isDuty = isActualHub;
                  const isTakeover = isFailoverActive && isActualHub;
                  const online = m.status === 'online';
                  const label = m.displayAlias || cleanMachineName(m);
                  const hoLocked = handover?.phase === 'transferring';
                  const canDrag = dutyMachines.length > 1 && !savingDuty && !hoLocked;
                  const isDragging = draggingDutyId === m.machineId;
                  const dropEdge = dropTarget?.id === m.machineId ? dropTarget.edge : null;
                  const lat = resolveMachineLatency(m, { offlineRelative: false });
                  const latToneClass = lat.hasLatency ? lat.tone : lat.tone === 'off' ? 'off' : 'faint';
                  const canHandover =
                    Boolean(actualHubMachineId) &&
                    online &&
                    !isActualHub &&
                    m.role === 'full' &&
                    m.transportMode !== 'local_ws' &&
                    m.transportMode !== 'ssh_outbound';
                  const isTarget = handover?.targetMachineId === m.machineId && hoLocked;
                  return (
                    <div
                      className={`duty-row ${isTakeover ? 'is-takeover' : isDuty ? 'is-active-duty' : ''} ${canDrag ? 'is-draggable' : ''} ${hoLocked ? 'is-locked' : ''} ${isDragging ? 'is-dragging' : ''} ${dropEdge === 'before' ? 'is-drop-before' : dropEdge === 'after' ? 'is-drop-after' : ''}`}
                      key={m.machineId}
                      draggable={canDrag}
                      onDragStart={(e) => {
                        if (!canDrag) return;
                        draggingDutyRef.current = m.machineId;
                        setDraggingDutyId(m.machineId);
                        e.dataTransfer.effectAllowed = 'move';
                        e.dataTransfer.setData('text/plain', m.machineId);
                      }}
                      onDragOver={(e) => {
                        const dragId = draggingDutyRef.current;
                        if (!canDrag || !dragId || dragId === m.machineId) return;
                        e.preventDefault();
                        e.dataTransfer.dropEffect = 'move';
                        const rect = e.currentTarget.getBoundingClientRect();
                        const edge: 'before' | 'after' = e.clientY - rect.top < rect.height / 2 ? 'before' : 'after';
                        if (dropTarget?.id !== m.machineId || dropTarget.edge !== edge) {
                          setDropTarget({ id: m.machineId, edge });
                        }
                      }}
                      onDragLeave={(e) => {
                        if (!e.currentTarget.contains(e.relatedTarget as Node | null)) {
                          setDropTarget((cur) => (cur?.id === m.machineId ? null : cur));
                        }
                      }}
                      onDrop={(e) => {
                        e.preventDefault();
                        const rect = e.currentTarget.getBoundingClientRect();
                        const edge: 'before' | 'after' = e.clientY - rect.top < rect.height / 2 ? 'before' : 'after';
                        handleDutyDrop(m.machineId, edge, e.dataTransfer.getData('text/plain'));
                      }}
                      onDragEnd={() => {
                        draggingDutyRef.current = null;
                        setDraggingDutyId(null);
                        setDropTarget(null);
                      }}
                    >
                      {dutyMachines.length > 1 && (
                        <span className="duty-grip" title="拖拽调整主控顺位" aria-hidden="true">
                          <GripVertical size={13} strokeWidth={1.7} />
                        </span>
                      )}
                      <DeviceRoleIcon
                        machine={m}
                        isActiveDuty={isDuty}
                        isCurrentDevice={m.machineId === effectiveLocalId}
                        size={13.5}
                      />
                      <span className={`duty-name ell ${!online ? 'muted' : ''}`}>{label}</span>
                      {isTakeover ? (
                        <span className="duty-takeover">当前接管</span>
                      ) : isDuty ? (
                        <span className="duty-cur">当前主控</span>
                      ) : null}
                      <span className="duty-right">
                        <span className={`duty-lat mono ${latToneClass}`}>{lat.label}</span>
                        {canHandover ? (
                          <button
                            type="button"
                            className="btn ghost sm"
                            draggable={false}
                            disabled={savingDuty || hoLocked || handoverBusy}
                            onMouseDown={(e) => e.stopPropagation()}
                            onClick={() => openHandoverConfirm(m.machineId)}
                          >
                            {isTarget ? '切换中…' : '设为主控'}
                          </button>
                        ) : idx > 0 ? (
                          <button
                            type="button"
                            className="btn ghost sm"
                            draggable={false}
                            disabled={savingDuty || hoLocked}
                            onMouseDown={(e) => e.stopPropagation()}
                            onClick={() => void pinDutyMachine(m.machineId)}
                          >
                            <ArrowUp size={11.5} strokeWidth={1.8} /> 置顶
                          </button>
                        ) : null}
                      </span>
                    </div>
                  );
                })}

                {!actualHubMachineId && !handover && (
                  <div
                    className="faint"
                    style={{ fontSize: 11.5, padding: '8px 12px', borderTop: '1px solid var(--line)' }}
                  >
                    当前主控身份未确认，暂不支持切换
                  </div>
                )}

                {handover && (() => {
                  const fromM = pureHub ? undefined : machineMap.get(handover.fromMachineId);
                  const targetM = machineMap.get(handover.targetMachineId);
                  const fromName = fromM ? fromM.displayAlias || cleanMachineName(fromM)
                    : hubHost?.displayAlias || hubHost?.displayName || handover.fromMachineId || '原主控';
                  const targetName = targetM ? targetM.displayAlias || cleanMachineName(targetM) : handover.targetMachineId || '目标节点';

                  if (handover.phase === 'confirm') {
                    return (
                      <div className="handover-panel is-confirm" role="region" aria-label="确认切换主控">
                        <div className="handover-top">
                          <div>
                            <div className="handover-title">
                              <span>将主控交接至 {targetName}？</span>
                              <span className="handover-route mono">
                                {fromName} → {targetName}
                              </span>
                            </div>
                            <div className="handover-desc">
                              {handover.preflightPassed
                                ? `预检已通过（无活跃阻塞任务）。确认后将安全快照迁移主库至 ${targetName} 并自动重连在线节点。`
                                : `将安全快照迁移主库至 ${targetName} 并自动重连全部在线节点；交接期间短暂暂停新任务派发（约 2–5 秒）。`}
                            </div>
                            {pureHub && <div className="handover-desc">交接完成后，原纯主控节点将自动安全退位并停止写入。</div>}
                          </div>
                          <div className="handover-acts">
                            <button
                              type="button"
                              className="btn ghost sm"
                              disabled={handoverBusy}
                              onClick={() => setHandover(null)}
                            >
                              取消
                            </button>
                            <button
                              type="button"
                              className="btn pri sm"
                              disabled={handoverBusy}
                              onClick={() => void executeHandover(handover.fromMachineId, handover.targetMachineId)}
                            >
                              {handoverBusy ? '切换中…' : '确认切换'}
                            </button>
                          </div>
                        </div>
                      </div>
                    );
                  }

                  if (handover.phase === 'blocked') {
                    const blockers = handover.blockers ?? [];
                    return (
                      <div className="handover-panel is-blocked" role="region" aria-label="活跃任务阻断">
                        <div className="handover-top">
                          <div>
                            <div className="handover-title">
                              <Hand size={13.5} strokeWidth={1.9} style={{ color: 'var(--warn)', flexShrink: 0 }} />
                              <span>
                                {blockers.length > 0
                                  ? `当前有 ${blockers.length} 个运行中任务，暂不可切换主控`
                                  : '当前存在活跃任务，暂不可切换主控'}
                              </span>
                            </div>
                            <div className="handover-desc">
                              为确保零脑裂与零状态丢失，请等待以下活跃回合结束或手动停止后再重新预检（不支持强制切换）：
                            </div>
                          </div>
                          <div className="handover-acts">
                            <button type="button" className="btn ghost sm" onClick={() => setHandover(null)}>
                              取消
                            </button>
                            <button
                              type="button"
                              className="btn ghost sm"
                              disabled={handoverBusy}
                              onClick={() =>
                                void runHandoverPreflight(handover.fromMachineId, handover.targetMachineId)
                              }
                            >
                              <RefreshCw size={11.5} strokeWidth={1.7} className={handoverBusy ? 'spin-ico' : ''} />
                              <span>{handoverBusy ? '预检中…' : '重新预检'}</span>
                            </button>
                          </div>
                        </div>
                        {blockers.length > 0 && (
                          <div className="handover-block-list">
                            {blockers.map((b) => (
                              <div className="handover-block-row" key={b.taskId}>
                                <StatusMark mark="running" />
                                <span className="ell">{b.title || b.taskId}</span>
                                <span className="handover-block-meta mono">{b.state}</span>
                              </div>
                            ))}
                          </div>
                        )}
                      </div>
                    );
                  }

                  if (handover.phase === 'transferring') {
                    return (
                      <div className="handover-panel is-transferring" role="status" aria-label="正在交接主控">
                        <div className="handover-top">
                          <div>
                            <div className="handover-title">
                              <StatusMark mark="running" />
                              <span>正在执行主控交接（快照校验 · 目标接管 · 全网切址）…</span>
                              <span className="handover-route mono">
                                {fromName} → {targetName}
                              </span>
                            </div>
                            <div className="handover-desc">
                              顺位已锁定，等待服务端完成快照迁移与目标主控激活，请勿重复操作。
                            </div>
                          </div>
                        </div>
                        <div className="handover-indeterminate" aria-hidden="true">
                          <span className="handover-indeterminate-bar" />
                        </div>
                      </div>
                    );
                  }

                  if (handover.phase === 'busy') {
                    return (
                      <div className="handover-panel is-blocked" role="status">
                        <div className="handover-top">
                          <div>
                            <div className="handover-title">
                              <Hand size={13.5} strokeWidth={1.9} style={{ color: 'var(--warn)', flexShrink: 0 }} />
                              <span>已有主控切换正在进行中</span>
                            </div>
                            <div className="handover-desc">
                              {handover.errorDetail || '请等待当前交接完成后再刷新状态，避免并发操作。'}
                            </div>
                          </div>
                          <div className="handover-acts">
                            <button type="button" className="btn ghost sm" onClick={() => setHandover(null)}>
                              关闭
                            </button>
                            <button type="button" className="btn ghost sm" onClick={onRefreshAll}>
                              <RefreshCw size={11.5} strokeWidth={1.7} /> 刷新状态
                            </button>
                          </div>
                        </div>
                      </div>
                    );
                  }

                  if (handover.phase === 'rejected') {
                    return (
                      <div className="handover-panel is-blocked" role="alert">
                        <div className="handover-top">
                          <div>
                            <div className="handover-title">
                              <CircleAlert size={13.5} strokeWidth={2} style={{ color: 'var(--warn)', flexShrink: 0 }} />
                              <span>预检未通过，未进入主控交接</span>
                            </div>
                            <div className="handover-desc">
                              {handover.errorDetail || `目标节点 ${targetName} 当前不符合主控切换条件，原主控 ${fromName} 未受影响。`}
                            </div>
                          </div>
                          <div className="handover-acts">
                            <button type="button" className="btn ghost sm" onClick={() => setHandover(null)}>
                              关闭
                            </button>
                            <button
                              type="button"
                              className="btn ghost sm"
                              disabled={handoverBusy}
                              onClick={() =>
                                void runHandoverPreflight(handover.fromMachineId, handover.targetMachineId)
                              }
                            >
                              <RefreshCw size={11.5} strokeWidth={1.7} /> 重新预检
                            </button>
                          </div>
                        </div>
                      </div>
                    );
                  }

                  if (handover.phase === 'rolled_back') {
                    return (
                      <div className="handover-panel is-rollback" role="alert">
                        <div className="handover-top">
                          <div>
                            <div className="handover-title">
                              <CircleAlert size={13.5} strokeWidth={2} style={{ color: 'var(--bad)', flexShrink: 0 }} />
                              <span>主控交接未完成，已安全回滚至 {fromName}</span>
                            </div>
                            <div className="handover-desc">
                              {handover.errorDetail || `目标节点 ${targetName} 激活未通过。原主控已恢复写入，现有连接未受影响。`}
                            </div>
                          </div>
                          <div className="handover-acts">
                            <button type="button" className="btn ghost sm" onClick={() => setHandover(null)}>
                              关闭
                            </button>
                            <button
                              type="button"
                              className="btn ghost sm"
                              disabled={handoverBusy}
                              onClick={() =>
                                void runHandoverPreflight(handover.fromMachineId, handover.targetMachineId)
                              }
                            >
                              {handoverBusy ? '预检中…' : '重新预检'}
                            </button>
                          </div>
                        </div>
                      </div>
                    );
                  }

                  if (handover.phase === 'commit_pending') {
                    return (
                      <div className="handover-panel is-rollback" role="alert">
                        <div className="handover-top">
                          <div>
                            <div className="handover-title">
                              <CircleAlert size={13.5} strokeWidth={2} style={{ color: 'var(--bad)', flexShrink: 0 }} />
                              <span>交接提交状态待确认（源主控可能已封锁写入）</span>
                            </div>
                            <div className="handover-desc">
                              {handover.errorDetail ||
                                `请检查目标节点 ${targetName} 是否已接管服务，勿假定原主控 ${fromName} 已回滚。`}
                            </div>
                          </div>
                          <div className="handover-acts">
                            <button type="button" className="btn ghost sm" onClick={() => setHandover(null)}>
                              关闭
                            </button>
                            <button type="button" className="btn ghost sm" onClick={onRefreshAll}>
                              <RefreshCw size={11.5} strokeWidth={1.7} /> 刷新状态
                            </button>
                          </div>
                        </div>
                      </div>
                    );
                  }

                  if (handover.phase === 'unknown') {
                    return (
                      <div className="handover-panel is-blocked" role="alert">
                        <div className="handover-top">
                          <div>
                            <div className="handover-title">
                              <CircleAlert size={13.5} strokeWidth={2} style={{ color: 'var(--warn)', flexShrink: 0 }} />
                              <span>连接中断，交接结果未知</span>
                            </div>
                            <div className="handover-desc">
                              {handover.errorDetail ||
                                `无法确认交接是否已在 ${targetName} 生效，请刷新页面或检查目标节点状态（切勿假定已回滚）。`}
                            </div>
                          </div>
                          <div className="handover-acts">
                            <button type="button" className="btn ghost sm" onClick={() => setHandover(null)}>
                              关闭
                            </button>
                            <button type="button" className="btn ghost sm" onClick={onRefreshAll}>
                              <RefreshCw size={11.5} strokeWidth={1.7} /> 刷新状态
                            </button>
                          </div>
                        </div>
                      </div>
                    );
                  }

                  const nextUrl =
                    handover.newHubUrl && isSafeMigrationOrigin(handover.newHubUrl)
                      ? `${handover.newHubUrl.replace(/\/+$/, '')}/${typeof window !== 'undefined' ? window.location.hash || '#/' : '#/'}`
                      : '';

                  return (
                    <div className="handover-panel is-completed" role="status">
                      <div className="handover-top">
                        <div>
                          <div className="handover-title">
                            <Check size={14} strokeWidth={2.2} className="ok-t" />
                            <span>主控已切换至 {targetName}</span>
                          </div>
                          <div className="handover-desc">
                            {handover.newHubUrl ? (
                              <>
                                新主节点地址 <code className="mono">{handover.newHubUrl}</code>
                                {inDesktop ? ' · 桌面端正在自动平滑重连' : ' · 请前往新主节点继续使用'}
                              </>
                            ) : (
                              pureHub ? `原纯主控 ${fromName} 已退位并停止写入。` : `在线节点已自动重连；原主控 ${fromName} 已转入热备顺位。`
                            )}
                          </div>
                        </div>
                        <div className="handover-acts">
                          {!inDesktop && nextUrl && (
                            <a className="btn pri sm" href={nextUrl}>
                              <span>前往新主控</span>
                              <ArrowUpRight size={12} strokeWidth={1.8} />
                            </a>
                          )}
                          <button
                            type="button"
                            className="ib"
                            title="关闭提示"
                            aria-label="关闭提示"
                            onClick={() => setHandover(null)}
                          >
                            <X size={13} strokeWidth={1.8} />
                          </button>
                        </div>
                      </div>
                    </div>
                  );
                })()}
              </div>
            </div>
          </div>
        )}

        <div className="set-row">
          <div className="set-k">外部接入</div>
          <div className="set-v">
            {net?.tailscaleShared ? (
              <div className="set-inline">
                <span className="ok-t">已开启</span>
                <span className="mono muted ell">{net.tailscaleOrigin || net.hubOrigin}</span>
                <button
                  type="button"
                  className="btn ghost sm"
                  onClick={() => onCopyValue(net.tailscaleOrigin || net.hubOrigin, '接入地址')}
                >
                  <Copy size={11.5} strokeWidth={1.7} /> 复制
                </button>
                <button
                  type="button"
                  className="btn ghost sm"
                  disabled={tsLoading}
                  onClick={() => void triggerTailscaleDisable()}
                >
                  关闭
                </button>
              </div>
            ) : net?.tailscaleAvailable ? (
              <div className="set-col">
                <div className="set-inline">
                  <span className="muted">仅本机</span>
                  <button
                    type="button"
                    className="btn ghost sm"
                    disabled={tsLoading}
                    onClick={() => void triggerTailscaleShare(false)}
                  >
                    <Globe size={12} strokeWidth={1.7} />
                    {tsLoading ? '检查中…' : '开启外部接入'}
                  </button>
                </div>
                {tsConfirm && (
                  <div className="set-confirm">
                    <div className="muted">
                      {tsConfirm.conflictDetail ||
                        (tsConfirm.targetOrigin
                          ? `开启后将通过 ${tsConfirm.targetOrigin} 接入。`
                          : `将使用端口 ${tsConfirm.suggestedPort} 开启外部接入。`)}
                    </div>
                    <div className="set-inline" style={{ marginTop: 8 }}>
                      <button
                        type="button"
                        className="btn pri sm"
                        disabled={tsLoading}
                        onClick={() => void triggerTailscaleShare(true, tsConfirm.suggestedPort)}
                      >
                        确认开启
                      </button>
                      <button type="button" className="btn ghost sm" onClick={() => setTsConfirm(null)}>
                        取消
                      </button>
                    </div>
                  </div>
                )}
              </div>
            ) : (
              <span className="muted">{net?.tailscaleHint || '登录 Tailscale 后可开启'}</span>
            )}
          </div>
        </div>

        <div className="set-row">
          <div className="set-k">发现网络</div>
          <div className="set-v">
            <div className="set-col">
              <div className="set-inline">
                <button
                  type="button"
                  className="btn ghost sm"
                  disabled={discovering}
                  onClick={() => void scanNetworks()}
                >
                  <Radar size={12} strokeWidth={1.7} className={discovering ? 'spin-ico' : ''} />
                  {discovering ? '扫描中…' : '扫描网络'}
                </button>
                {discoveryRes && discoveryRes.tailscaleAvailable && !discoveryRes.tailscaleOnline && (
                  <span className="faint" style={{ fontSize: 11.5 }}>
                    Tailscale 未连接
                  </span>
                )}
              </div>

              {discoveryRes && (
                discoveryRes.hubs.length === 0 ? (
                  <div className="faint" style={{ fontSize: 12, marginTop: 4 }}>
                    未发现其他网络
                  </div>
                ) : (
                  <div className="disc-list">
                    {discoveryRes.hubs.map((h) => (
                      <div className="disc-row" key={`${h.origin}:${h.discoveryId ?? ''}`}>
                        <div className="disc-main">
                          <div className="disc-hd">
                            <span className="disc-host ell">{h.hostName || h.dnsName || h.origin}</span>
                            {h.discoveryId && <span className="disc-id mono">{h.discoveryId}</span>}
                            {h.isSelf && <span className="duty-cur">当前</span>}
                          </div>
                          <div className="disc-url mono ell">{h.origin}</div>
                        </div>
                        <div className="disc-acts">
                          <button
                            type="button"
                            className="btn ghost sm"
                            onClick={() => onCopyValue(h.origin, '网络地址')}
                          >
                            <Copy size={11.5} strokeWidth={1.7} /> 复制
                          </button>
                          {!h.isSelf && (
                            showHostSetup ? (
                              <button
                                type="button"
                                className="btn pri sm"
                                onClick={() =>
                                  openDesktopSetup({
                                    origin: h.origin,
                                    hostName: h.hostName || h.dnsName,
                                    discoveryId: h.discoveryId,
                                  })
                                }
                              >
                                <ArrowLeftRight size={11.5} strokeWidth={1.7} /> 切换 / 配对
                              </button>
                            ) : (
                              <button
                                type="button"
                                className="btn pri sm"
                                onClick={() => {
                                  window.open(h.origin, '_blank', 'noopener,noreferrer');
                                }}
                              >
                                <ArrowLeftRight size={11.5} strokeWidth={1.7} /> 配对访问
                              </button>
                            )
                          )}
                        </div>
                      </div>
                    ))}
                  </div>
                )
              )}
            </div>
          </div>
        </div>
      </section>

      <section className="set-sec">
        <div className="set-hd">
          <h2>已登录客户端设备</h2>
          <span className="faint" style={{ fontSize: 11.5 }}>
            通过配对码登录的浏览器/桌面端（仅访问，不作为执行主机）
          </span>
        </div>
        <div className="client-dev-list">
          {clients.length === 0 ? (
            <div className="faint" style={{ fontSize: 12, padding: '6px 0' }}>
              暂无已配对的远程客户端设备
            </div>
          ) : (
            clients.map((c) => (
              <div className="client-dev-row" key={c.id}>
                <MonitorSmartphone size={14} strokeWidth={1.7} className="muted" />
                <div className="client-dev-main">
                  <div className="client-dev-hd">
                    <span className="ell">{c.name}</span>
                    {c.isCurrent && <span className="duty-cur">当前设备</span>}
                    <span className="faint mono" style={{ fontSize: 11 }}>{c.scope}</span>
                  </div>
                  <div className="faint" style={{ fontSize: 11.5 }}>
                    {c.lastUsedAt ? `最近活跃 · ${relTime(c.lastUsedAt)}` : `登录于 ${relTime(c.createdAt)}`}
                  </div>
                </div>
                <button
                  type="button"
                  className="btn ghost sm bad-t"
                  onClick={() => void revokeClientDevice(c.id, c.name, c.isCurrent)}
                >
                  <LogOut size={11.5} strokeWidth={1.7} /> {c.isCurrent ? '登出' : '移除'}
                </button>
              </div>
            ))
          )}
        </div>
      </section>
    </div>
  );
}
