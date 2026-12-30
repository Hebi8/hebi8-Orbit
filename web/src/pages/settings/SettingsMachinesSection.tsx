import { useCallback, useEffect, useState } from 'react';
import {
  Check,
  ChevronDown,
  ChevronRight,
  KeyRound,
  Plus,
  Trash2,
} from 'lucide-react';
import { RunnerSpool } from '../../components/RunnerSpool';
import { useVisibleMachines } from '../../hooks/queries';
import { WorkbenchIcon } from '../../components/WorkbenchIcon';
import type { ArmStatusResponse, HubHostView, MachineRole, MachineView } from '../../generated/protocol';
import { agentDisplayName } from '../../components/AgentAuthCard';
import { DeviceRoleIcon } from '../../components/DeviceRoleIcon';
import { api, canOpenHostSetup, errMsg, getHubOrigin, openExternalBrowserUrl } from '../../lib/api';
import { cleanMachineName } from '../../lib/format';
import { useImeGuard } from '../../lib/ime';
import { navigate, paths } from '../../lib/router';
import { resolveMachineLatency } from '../../lib/v41';
import { toast, useResting } from '../../store/useWorkbenchStore';
import { HubHostRow } from './HubHostRow';
import { MachineMcpBlock } from './MachineMcpBlock';
import { findFirstAttentionAdapter, findFirstNeedsLoginAdapter } from './settingsHelpers';

function isBareIPv4OrIPv6Host(hostname: string): boolean {
  const h = hostname.trim().replace(/^\[|\]$/g, '');
  if (!h) return false;
  if (/^\d{1,3}(\.\d{1,3}){3}$/.test(h)) return true;
  if (h.includes(':')) return true;
  return false;
}

function isLoopbackHost(hostname: string): boolean {
  const h = hostname.trim().toLowerCase().replace(/^\[|\]$/g, '');
  return h === 'localhost' || h === '127.0.0.1' || h === '::1';
}

function isUsableWebAuthnUrl(raw?: string): boolean {
  if (!raw) return false;
  try {
    const u = new URL(raw);
    return (
      (u.protocol === 'https:' && !isBareIPv4OrIPv6Host(u.hostname)) ||
      ((u.protocol === 'http:' || u.protocol === 'https:') && u.hostname === 'localhost')
    );
  } catch {
    return false;
  }
}

function canonicalizeLoopbackOrigin(origin: string): string {
  try {
    const u = new URL(origin);
    if (u.hostname === '127.0.0.1' || u.hostname === '::1' || u.hostname === '[::1]') {
      u.hostname = 'localhost';
      return u.origin;
    }
    return u.origin;
  } catch {
    return origin;
  }
}

function formatArmRemaining(expiresAt?: number, nowMs: number = Date.now()): string {
  if (!expiresAt) return '';
  const diffMs = expiresAt - nowMs;
  if (diffMs <= 0) return '即将过期';
  const mins = Math.max(1, Math.ceil(diffMs / 60_000));
  return `${mins}m`;
}

function isPreviewSearch(): boolean {
  if (typeof window === 'undefined') return false;
  try {
    return new URLSearchParams(window.location.search).get('preview') === '1';
  } catch {
    return false;
  }
}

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
  const [armStatus, setArmStatus] = useState<ArmStatusResponse | null>(null);
  const [armBusy, setArmBusy] = useState<string | null>(null);
  const [nowMs, setNowMs] = useState<number>(() => Date.now());
  const ime = useImeGuard();
  const isPreview = isPreviewSearch();

  const desktopShell = canOpenHostSetup();
  const webAuthnAvailable =
    typeof window !== 'undefined' && typeof window.PublicKeyCredential !== 'undefined';
  const effectiveOrigin = getHubOrigin() || (typeof window !== 'undefined' ? window.location.origin : '');
  const currentHostname = (() => {
    if (effectiveOrigin) {
      try {
        return new URL(effectiveOrigin).hostname || '';
      } catch {
        // Fall through to window.location.hostname.
      }
    }
    return typeof window !== 'undefined' ? window.location.hostname || '' : '';
  })();
  const hostnameIsRawIP = isBareIPv4OrIPv6Host(currentHostname);
  const hostnameIsLoopback = isLoopbackHost(currentHostname);
  const hostnameIsNonLoopbackIP = hostnameIsRawIP && !hostnameIsLoopback;

  const loadArmStatus = useCallback(async () => {
    try {
      const st = await api.getArmStatus();
      setNowMs(Date.now());
      setArmStatus(st);
    } catch {
      // Ignore arm status failures when disconnected or unsupported.
    }
  }, []);

  useEffect(() => {
    void loadArmStatus();
  }, [loadArmStatus, initialMachines]);

  useEffect(() => {
    if (typeof window === 'undefined') return undefined;
    const onArmUpdated = () => {
      void loadArmStatus();
    };
    window.addEventListener('orbit:arm-updated', onArmUpdated);
    const intervalId = isPreview
      ? null
      : window.setInterval(() => {
          void loadArmStatus();
        }, 10_000);
    return () => {
      window.removeEventListener('orbit:arm-updated', onArmUpdated);
      if (intervalId !== null) window.clearInterval(intervalId);
    };
  }, [loadArmStatus, isPreview]);

  useEffect(() => {
    if (typeof window === 'undefined') return undefined;
    const now = Date.now();
    let earliest = Number.POSITIVE_INFINITY;
    for (const m of machines) {
      if (m.armed && m.armExpiresAt && m.armExpiresAt > now && m.armExpiresAt < earliest) {
        earliest = m.armExpiresAt;
      }
    }
    for (const a of armStatus?.armedMachines ?? []) {
      if (a.expiresAt && a.expiresAt > now && a.expiresAt < earliest) {
        earliest = a.expiresAt;
      }
    }
    for (const r of armStatus?.pendingRequests ?? []) {
      if (r.expiresAt && r.expiresAt > now && r.expiresAt < earliest) {
        earliest = r.expiresAt;
      }
    }
    if (!Number.isFinite(earliest)) return undefined;
    const delay = Math.max(250, earliest - now + 50);
    const timer = window.setTimeout(() => {
      setNowMs(Date.now());
      if (!isPreview) {
        void loadArmStatus();
      }
    }, delay);
    return () => window.clearTimeout(timer);
  }, [machines, armStatus, isPreview, loadArmStatus]);

  const handleEnrollPasskey = async () => {
    setArmBusy('enroll');
    try {
      if (!isPreview && canOpenHostSetup()) {
        const { setupUrl } = await api.createArmSetupLink();
        openExternalBrowserUrl(setupUrl);
        toast('已在系统浏览器打开 Passkey 绑定页，验证后自动同步');
        return;
      }
      await api.beginPasskeyCeremony({ purpose: 'register' });
      await loadArmStatus();
      onRefreshAll();
      toast('Passkey 已就绪');
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setArmBusy(null);
    }
  };

  const handleApproveArm = async (machineId: string, requestId?: string) => {
    setArmBusy(requestId || machineId);
    try {
      if (!isPreview && desktopShell) {
        if (requestId) {
          const pending = armStatus?.pendingRequests?.find((r) => r.requestId === requestId);
          const candidateUrl = isUsableWebAuthnUrl(pending?.approveUrl)
            ? pending!.approveUrl!
            : armStatus?.origin
              ? `${armStatus.origin}/arm/${encodeURIComponent(requestId)}`
              : !hostnameIsNonLoopbackIP
                ? `${canonicalizeLoopbackOrigin(effectiveOrigin)}/arm/${encodeURIComponent(requestId)}`
                : '';
          if (!isUsableWebAuthnUrl(candidateUrl)) {
            toast('WebAuthn Passkey 需要 HTTPS 域名（如 Tailscale Serve *.ts.net）或 localhost，不支持局域网裸 IP', 'err');
            return;
          }
          openExternalBrowserUrl(candidateUrl);
          toast('已在系统浏览器打开 Passkey 提权确认页');
          return;
        }
        const created = await api.createArmRequest({ machineId });
        openExternalBrowserUrl(created.approveUrl);
        await loadArmStatus();
        toast('已在系统浏览器打开 Passkey 提权确认页');
        return;
      }
      await api.beginPasskeyCeremony({ purpose: 'arm', machineId, requestId });
      await loadArmStatus();
      onRefreshAll();
      toast('已通过 Passkey 临时提权');
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setArmBusy(null);
    }
  };

  const handleRejectArm = async (requestId: string) => {
    setArmBusy(requestId);
    try {
      await api.rejectArmRequest(requestId);
      await loadArmStatus();
      toast('已拒绝提权请求');
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setArmBusy(null);
    }
  };

  const handleDisarm = async (machineId: string) => {
    setArmBusy(`disarm:${machineId}`);
    try {
      await api.disarmMachine(machineId);
      await loadArmStatus();
      onRefreshAll();
      toast('已收回临时提权');
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setArmBusy(null);
    }
  };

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
      toast(nextRole === 'full' ? '已设为常规机器' : '已设为仅执行机器');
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
          <h2>机器与目录</h2>
          <div style={{ display: 'flex', gap: 6, flexWrap: 'wrap', alignItems: 'center' }}>
            {armStatus?.passkeyEnrolled ? (
              <span className="muted" style={{ fontSize: 11.5, display: 'inline-flex', alignItems: 'center', gap: 4, padding: '0 6px' }}>
                <KeyRound size={11.5} strokeWidth={1.7} /> Passkey 已就绪
              </span>
            ) : (
              <button
                type="button"
                className="btn ghost sm"
                disabled={
                  armBusy === 'enroll' ||
                  (!desktopShell && (!webAuthnAvailable || hostnameIsRawIP)) ||
                  (desktopShell && hostnameIsNonLoopbackIP)
                }
                title={
                  desktopShell
                    ? hostnameIsNonLoopbackIP
                      ? 'WebAuthn Passkey 需要 HTTPS 域名（如 Tailscale Serve *.ts.net）或 localhost，不支持局域网裸 IP'
                      : '在系统浏览器打开 Passkey 绑定页'
                    : hostnameIsRawIP
                      ? hostnameIsLoopback
                        ? 'WebAuthn Passkey 不支持 127.0.0.1，请改用 localhost 或 HTTPS 域名访问，或在桌面端点击跳转系统浏览器'
                        : 'WebAuthn Passkey 需要 HTTPS 域名（如 Tailscale Serve *.ts.net）或 localhost，不支持裸 IP'
                      : !webAuthnAvailable
                        ? '当前浏览器不支持 WebAuthn Passkey'
                        : '注册用于临时跨机提权的 Passkey'
                }
                onClick={() => void handleEnrollPasskey()}
              >
                <KeyRound size={12} strokeWidth={1.7} /> 注册 Passkey
              </button>
            )}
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
            const armedInfo = armStatus?.armedMachines?.find((a) => a.machineId === m.machineId);
            const armExpiresAt = m.armExpiresAt || armedInfo?.expiresAt;
            const isArmed = Boolean((m.armed || armedInfo) && (!armExpiresAt || armExpiresAt > nowMs));
            const pendingReq = armStatus?.pendingRequests?.find(
              (r) => r.machineId === m.machineId && (!r.expiresAt || r.expiresAt > nowMs),
            );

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
                      <div className="worker-scope-note" style={{ display: 'flex', flexWrap: 'wrap', alignItems: 'center', gap: 8 }}>
                        <WorkbenchIcon name="Server" size={13.5} className="muted" />
                        <span style={{ flex: '1 1 220px' }}>
                          <strong>仅执行机器权限</strong> · 仅运行显式派发的任务，不自动同步通用密钥与全局历史，仅访问下方白名单目录。
                        </span>
                        {pendingReq ? (
                          <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
                            <span className="muted" style={{ fontSize: 11.5 }}>请求临时跨机提权</span>
                            <button
                              type="button"
                              className="btn ghost sm"
                              disabled={
                                armBusy === pendingReq.requestId ||
                                (desktopShell && hostnameIsNonLoopbackIP && !armStatus?.origin && !isUsableWebAuthnUrl(pendingReq.approveUrl))
                              }
                              onClick={() => void handleApproveArm(m.machineId, pendingReq.requestId)}
                            >
                              Passkey 批准
                            </button>
                            <button
                              type="button"
                              className="btn ghost sm bad-t"
                              disabled={armBusy === pendingReq.requestId}
                              onClick={() => void handleRejectArm(pendingReq.requestId)}
                            >
                              拒绝
                            </button>
                          </span>
                        ) : isArmed ? (
                          <span style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
                            <span className="ok-t mono" style={{ fontSize: 11.5 }}>
                              已提权 · 剩余 {formatArmRemaining(armExpiresAt, nowMs)}
                            </span>
                            <button
                              type="button"
                              className="btn ghost sm"
                              disabled={armBusy === `disarm:${m.machineId}`}
                              onClick={() => void handleDisarm(m.machineId)}
                            >
                              收回
                            </button>
                          </span>
                        ) : armStatus?.passkeyEnrolled ? (
                          <button
                            type="button"
                            className="btn ghost sm"
                            disabled={
                              armBusy === m.machineId ||
                              (desktopShell && hostnameIsNonLoopbackIP && !armStatus?.origin)
                            }
                            onClick={() => void handleApproveArm(m.machineId)}
                          >
                            Passkey 提权
                          </button>
                        ) : null}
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
                            常规机器
                          </button>
                          <button
                            type="button"
                            className={curRole === 'worker' ? 'on' : ''}
                            onClick={() => curRole !== 'worker' && void updateMachineRole(m, 'worker')}
                          >
                            仅执行机器
                          </button>
                        </div>
                      ) : (
                        <span className="faint" style={{ marginLeft: 'auto', fontSize: 11.5 }}>
                          仅执行机器（SSH 目标）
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

                    {isExec && (() => {
                      const allProbes = m.agents ?? [];
                      const needsLoginCount = allProbes.filter((a) => a.state === 'needs_login' && a.enabled).length;
                      const configuredCount = allProbes.filter((a) => a.enabled && a.state !== 'not_installed').length;
                      const firstAttentionAdapter = findFirstAttentionAdapter(m);
                      const firstLoginAdapter = findFirstNeedsLoginAdapter(m) ?? firstAttentionAdapter;
                      return (
                        <div className="set-mach-agent-row">
                          <span className="ag-block-lbl">Agent</span>
                          <div className="set-mach-agent-meta">
                            {readyAgents.length > 0 ? (
                              <span className="set-ag-chips">
                                {readyAgents.map((a) => (
                                  <span key={a.adapter} className="set-ag-chip">
                                    {agentDisplayName(a.adapter)}
                                    <Check size={11} strokeWidth={2.2} className="ok-t" />
                                  </span>
                                ))}
                              </span>
                            ) : (
                              <span className="faint" style={{ fontSize: 12 }}>
                                {configuredCount > 0 ? `已检测到 ${configuredCount} 项，尚未就绪` : '暂未配置可用 Agent'}
                              </span>
                            )}
                            {needsLoginCount > 0 && (
                              <button
                                type="button"
                                className="lk muted"
                                style={{ fontSize: 11.5 }}
                                onClick={() => navigate(paths.settingsAgents(m.machineId, firstLoginAdapter))}
                              >
                                · {needsLoginCount} 项待登录
                              </button>
                            )}
                          </div>
                          <button
                            type="button"
                            className="btn ghost sm"
                            onClick={() => navigate(paths.settingsAgents(m.machineId, firstAttentionAdapter))}
                          >
                            管理 Agent →
                          </button>
                        </div>
                      );
                    })()}
                    {isExec && <MachineMcpBlock machine={m} isWorker={isWorker} />}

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
