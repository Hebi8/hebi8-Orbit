import { useEffect, useState } from 'react';
import {
  Check,
  ChevronDown,
  ChevronRight,
  Plus,
  Sparkles,
  Trash2,
} from 'lucide-react';
import { RunnerSpool } from '../../components/RunnerSpool';
import { useVisibleMachines } from '../../hooks/queries';
import { WorkbenchIcon } from '../../components/WorkbenchIcon';
import type { HubHostView, MachineRole, MachineView } from '../../generated/protocol';
import { AgentList, agentDisplayName } from '../../components/AgentList';
import { DeviceRoleIcon } from '../../components/DeviceRoleIcon';
import { api, errMsg } from '../../lib/api';
import { cleanMachineName } from '../../lib/format';
import { useImeGuard } from '../../lib/ime';
import { navigate, paths } from '../../lib/router';
import { resolveMachineLatency } from '../../lib/v41';
import { toast, useResting } from '../../store/useWorkbenchStore';
import { HubHostRow } from './HubHostRow';

export interface SettingsMachinesSectionProps {
  hubHost?: HubHostView | null;
  machines: MachineView[];
  actualHubMachineId: string;
  effectiveLocalId: string;
  expandedMachine: string;
  onToggleMachine: (machineId: string) => void;
  onClearExpanded: () => void;
  onOpenPair: (bindMachineId?: string) => void;
  onRefreshAll: () => void;
}

export function SettingsMachinesSection({
  hubHost,
  machines: initialMachines,
  actualHubMachineId,
  effectiveLocalId,
  expandedMachine,
  onToggleMachine,
  onClearExpanded,
  onOpenPair,
  onRefreshAll,
}: SettingsMachinesSectionProps) {
  const machines = useVisibleMachines(initialMachines);
  const resting = useResting();
  const [aliasEdits, setAliasEdits] = useState<Record<string, string>>({});
  const [sshAliasEdits, setSshAliasEdits] = useState<Record<string, string>>({});
  const [rootDrafts, setRootDrafts] = useState<Record<string, string>>({});
  const [confirmRemoveId, setConfirmRemoveId] = useState<string | null>(null);
  const ime = useImeGuard();

  useEffect(() => {
    if (!confirmRemoveId) return;
    const onDown = (e: MouseEvent) => {
      const target = e.target as HTMLElement | null;
      if (target?.closest('[data-remove-machine-confirm]')) return;
      setConfirmRemoveId(null);
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setConfirmRemoveId(null);
    };
    document.addEventListener('mousedown', onDown);
    window.addEventListener('keydown', onKey);
    return () => {
      document.removeEventListener('mousedown', onDown);
      window.removeEventListener('keydown', onKey);
    };
  }, [confirmRemoveId]);

  const saveMachineAlias = async (m: MachineView) => {
    const alias = (aliasEdits[m.machineId] ?? m.displayAlias ?? '').trim();
    try {
      await api.updateMachine(m.machineId, { displayAlias: alias });
      setAliasEdits((prev) => ({ ...prev, [m.machineId]: alias }));
      onRefreshAll();
      toast('已更新设备名称');
    } catch (e) {
      toast(errMsg(e), 'err');
    }
  };

  const saveMachineSshAlias = async (m: MachineView) => {
    const sshAlias = (sshAliasEdits[m.machineId] ?? m.sshAlias ?? '').trim();
    try {
      await api.updateMachine(m.machineId, { sshAlias });
      setSshAliasEdits((prev) => ({ ...prev, [m.machineId]: sshAlias }));
      onRefreshAll();
      toast(sshAlias ? '已更新 SSH 别名' : '已清除自定义 SSH 别名');
    } catch (e) {
      toast(errMsg(e), 'err');
    }
  };

  const updateMachineRole = async (m: MachineView, nextRole: MachineRole) => {
    try {
      await api.updateMachine(m.machineId, { role: nextRole });
      onRefreshAll();
      toast(nextRole === 'full' ? '已设为完整设备' : '已设为受限节点');
    } catch (e) {
      toast(errMsg(e), 'err');
    }
  };

  const addAllowedRoot = async (m: MachineView) => {
    if (resting) return;
    const raw = (rootDrafts[m.machineId] ?? '').trim();
    if (!raw) return;
    const existing = m.allowedRoots ?? [];
    if (existing.includes(raw)) {
      setRootDrafts((d) => ({ ...d, [m.machineId]: '' }));
      toast('该目录已在白名单中');
      return;
    }
    const next = [...existing, raw];
    try {
      await api.updateMachine(m.machineId, { allowedRoots: next });
      setRootDrafts((d) => ({ ...d, [m.machineId]: '' }));
      onRefreshAll();
      toast('已添加目录白名单');
    } catch (e) {
      toast(errMsg(e), 'err');
    }
  };

  const removeAllowedRoot = async (m: MachineView, target: string) => {
    if (resting) return;
    const next = (m.allowedRoots ?? []).filter((r) => r !== target);
    try {
      await api.updateMachine(m.machineId, { allowedRoots: next });
      onRefreshAll();
    } catch (e) {
      toast(errMsg(e), 'err');
    }
  };

  const removeMachine = async (m: MachineView) => {
    try {
      await api.deleteMachine(m.machineId);
      if (expandedMachine === m.machineId) {
        onClearExpanded();
      }
      onRefreshAll();
      toast(`已移除 ${m.displayAlias || cleanMachineName(m)}`);
    } catch (e) {
      toast(errMsg(e), 'err');
    }
  };

  return (
    <div className="set-stack">
      <section className="set-sec">
        <div className="set-hd">
          <h2>机器与 Agent</h2>
          <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap' }}>
            <button
              type="button"
              className="btn ghost sm"
              onClick={() => navigate(paths.onboarding())}
            >
              <Sparkles size={12} strokeWidth={1.7} /> Agent 接入引导
            </button>
            <button
              type="button"
              className="btn pri sm"
              onClick={() => onOpenPair(undefined)}
            >
              <Plus size={12.5} strokeWidth={1.8} /> 添加机器 / 配对码
            </button>
          </div>
        </div>

        {hubHost?.mode === 'pure_hub' && (
          <HubHostRow key={hubHost.machineId} host={hubHost} onRefresh={onRefreshAll} />
        )}
        <div className="set-mach-list">
          {machines.map((m) => {
            const isExec = m.transportMode !== 'ssh_outbound';
            const expanded = expandedMachine === m.machineId;
            const lat = resolveMachineLatency(m);
            const latToneClass = lat.hasLatency ? lat.tone : lat.tone === 'off' ? 'off' : 'faint';
            const readyAgents = (m.agents ?? []).filter((a) => a.state === 'ready' && a.enabled);
            const needsPair = isExec && !m.hasCredentials;
            const label = m.displayAlias || cleanMachineName(m);
            const isDuty = hubHost?.mode !== 'pure_hub' && m.machineId === actualHubMachineId;
            const isCurrent = !!effectiveLocalId && m.machineId === effectiveLocalId;
            const curRole: MachineRole =
              m.role === 'worker' || !isExec ? 'worker' : 'full';
            const isWorker = curRole === 'worker';

            const toggleCard = () => {
              setConfirmRemoveId(null);
              onToggleMachine(m.machineId);
            };

            return (
              <div className={`set-mach-card ${expanded ? 'open' : ''}`} key={m.machineId}>
                <div
                  className="set-mach-hd"
                  role="button"
                  tabIndex={0}
                  aria-expanded={expanded}
                  onClick={toggleCard}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter' || e.key === ' ') {
                      e.preventDefault();
                      toggleCard();
                    }
                  }}
                >
                  <DeviceRoleIcon
                    machine={m}
                    isActiveDuty={isDuty}
                    isCurrentDevice={isCurrent}
                    size={14}
                  />
                  <span className="set-mach-name ell">{label}</span>
                  {m.os && <span className="set-mach-os faint">{m.os}</span>}

                  <div className="set-mach-summary">
                    {isExec && readyAgents.length > 0 && !expanded && (
                      <span className="muted set-ag-chips">
                        {readyAgents.map((a) => (
                          <span key={a.adapter} className="set-ag-chip">
                            {agentDisplayName(a.adapter)}
                            <Check size={11} strokeWidth={2.2} className="ok-t" />
                          </span>
                        ))}
                      </span>
                    )}

                    {needsPair && (
                      <button
                        type="button"
                        className="btn ghost sm"
                        onClick={(e) => {
                          e.stopPropagation();
                          onOpenPair(m.machineId);
                        }}
                      >
                        <WorkbenchIcon name="Laptop" size={12} /> 连接这台机器
                      </button>
                    )}

                    <span className={`node-right mono ${latToneClass}`} style={{ fontSize: 11.5 }}>
                      {lat.label}
                    </span>

                    <span className="muted" aria-hidden="true">
                      {expanded ? <ChevronDown size={14} /> : <ChevronRight size={14} />}
                    </span>
                  </div>
                </div>

                <RunnerSpool machine={m} />
                {expanded && (
                  <div className="set-mach-body">
                    {isWorker && (
                      <div className="worker-scope-note">
                        <WorkbenchIcon name="Server" size={13.5} className="muted" />
                        <span>
                          <strong>受限节点权限</strong> · 仅执行显式派发任务，不保存全局历史，且仅限访问下方白名单目录。
                        </span>
                      </div>
                    )}

                    <div className="set-mach-alias">
                      <span className="muted">显示名称</span>
                      <input
                        className="field"
                        style={{ maxWidth: 200 }}
                        value={aliasEdits[m.machineId] ?? m.displayAlias ?? ''}
                        placeholder={cleanMachineName(m)}
                        onChange={(e) =>
                          setAliasEdits((prev) => ({ ...prev, [m.machineId]: e.target.value }))
                        }
                        {...ime.compositionProps}
                        onKeyDown={(e) => {
                          if (ime.isImeEnter(e)) return;
                          if (e.key === 'Enter') void saveMachineAlias(m);
                        }}
                      />
                      <button type="button" className="btn ghost sm" onClick={() => void saveMachineAlias(m)}>
                        保存
                      </button>

                      {isExec ? (
                        <div className="role-seg" style={{ marginLeft: 'auto' }}>
                          <button
                            type="button"
                            className={curRole === 'full' ? 'on' : ''}
                            onClick={() => curRole !== 'full' && void updateMachineRole(m, 'full')}
                          >
                            完整设备
                          </button>
                          <button
                            type="button"
                            className={curRole === 'worker' ? 'on' : ''}
                            onClick={() => curRole !== 'worker' && void updateMachineRole(m, 'worker')}
                          >
                            受限节点
                          </button>
                        </div>
                      ) : (
                        <span className="faint" style={{ marginLeft: 'auto', fontSize: 11.5 }}>
                          受限节点（SSH 目标）
                        </span>
                      )}
                    </div>

                    {m.transportMode !== 'local_ws' && (
                      <div className="set-mach-alias">
                        <span className="muted">SSH 别名</span>
                        <input
                          className="field mono"
                          style={{ maxWidth: 200 }}
                          value={sshAliasEdits[m.machineId] ?? m.sshAlias ?? ''}
                          placeholder={m.tailscaleHost || '~/.ssh/config 中的 Host'}
                          onChange={(e) =>
                            setSshAliasEdits((prev) => ({ ...prev, [m.machineId]: e.target.value }))
                          }
                          {...ime.compositionProps}
                          onKeyDown={(e) => {
                            if (ime.isImeEnter(e)) return;
                            if (e.key === 'Enter') void saveMachineSshAlias(m);
                          }}
                        />
                        <button type="button" className="btn ghost sm" onClick={() => void saveMachineSshAlias(m)}>
                          保存
                        </button>
                        {m.tailscaleHost && (
                          <span className="faint mono ell" style={{ fontSize: 11 }}>
                            {m.tailscaleHost}
                          </span>
                        )}
                      </div>
                    )}

                    {isExec && <AgentList machine={m} showAdvanced />}

                    <div className="roots-block">
                      <div className="ag-block-lbl">
                        {isWorker ? '允许访问目录白名单' : '工作目录范围'}
                      </div>
                      <div className="roots-list">
                        {(m.allowedRoots ?? []).length === 0 ? (
                          <span className="faint" style={{ fontSize: 12 }}>
                            {isWorker
                              ? '未配置白名单时默认限制在用户主目录（~），可添加明确允许访问的目录路径'
                              : '默认使用用户主目录（~）'}
                          </span>
                        ) : (
                          (m.allowedRoots ?? []).map((rt) => (
                            <span className="root-chip mono" key={rt}>
                              <WorkbenchIcon name="Folder" size={11} />
                              <span>{rt}</span>
                              <button
                                type="button"
                                aria-label={`移除 ${rt}`}
                                disabled={resting}
                                onClick={() => void removeAllowedRoot(m, rt)}
                              >
                                ×
                              </button>
                            </span>
                          ))
                        )}
                      </div>
                      <div className="set-inline" style={{ marginTop: 6 }}>
                        <input
                          className="field mono"
                          style={{ maxWidth: 260 }}
                          placeholder={
                            isWorker ? '添加白名单目录路径（如 /srv/apps）' : '添加允许浏览/扫描的路径（如 ~/dev）'
                          }
                          value={rootDrafts[m.machineId] ?? ''}
                          disabled={resting}
                          onChange={(e) =>
                            setRootDrafts((d) => ({ ...d, [m.machineId]: e.target.value }))
                          }
                          {...ime.compositionProps}
                          onKeyDown={(e) => {
                            if (ime.isImeEnter(e)) return;
                            if (e.key === 'Enter') {
                              e.preventDefault();
                              void addAllowedRoot(m);
                            }
                          }}
                        />
                        <button
                          type="button"
                          className="btn ghost sm"
                          disabled={resting || !(rootDrafts[m.machineId] ?? '').trim()}
                          onClick={() => void addAllowedRoot(m)}
                        >
                          <Plus size={12} strokeWidth={1.8} /> 添加
                        </button>
                        {m.transportMode !== 'local_ws' && (
                          confirmRemoveId === m.machineId ? (
                            <button
                              type="button"
                              data-remove-machine-confirm="1"
                              className="btn sm set-mach-rm-confirm"
                              style={{ marginLeft: 'auto' }}
                              onClick={() => {
                                setConfirmRemoveId(null);
                                void removeMachine(m);
                              }}
                            >
                              <Trash2 size={12} strokeWidth={1.8} /> 确认移除
                            </button>
                          ) : (
                            <button
                              type="button"
                              data-remove-machine-confirm="1"
                              className="btn ghost sm bad-t"
                              style={{ marginLeft: 'auto' }}
                              onClick={() => setConfirmRemoveId(m.machineId)}
                            >
                              <Trash2 size={12} strokeWidth={1.7} /> 移除设备
                            </button>
                          )
                        )}
                      </div>
                    </div>
                  </div>
                )}
              </div>
            );
          })}
        </div>
      </section>
    </div>
  );
}
