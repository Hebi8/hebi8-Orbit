import { useEffect, useId, useMemo, useRef, useState } from 'react';
import { Check, MoreHorizontal, RefreshCw, Sparkles, Trash2, XCircle } from 'lucide-react';
import type { MachineView, SessionAdapter } from '../../generated/protocol';
import { StatusMark } from '../../components/StatusMark';
import { formatAgentVersionLine, isSingleTrackAdapter } from '../../lib/agentCaps';
import { api, errMsg, type AgentAuthProviderStatus, type AgentProbeExt, type AgentTestResultExt } from '../../lib/api';
import { hhmm, relTime, type SessionMark } from '../../lib/format';
import { shouldAutoStartAuthAfterInstall } from '../../lib/v41';
import { toast } from '../../store/useWorkbenchStore';
import { AgentPrefillMenu, type PrefillSourceCandidate } from './AgentPrefillMenu';

function headerStatusMark(probe: AgentProbeExt | undefined, isInstalling: boolean, isTesting: boolean): SessionMark {
  if (!probe) return null;
  if (isInstalling || isTesting || probe.state === 'installing' || probe.state === 'checking') return 'running';
  if (probe.state === 'ready') return 'ready';
  if (probe.state === 'needs_login') return 'needs-you';
  if (probe.state === 'error') return 'failed';
  return null;
}

function formatProviderSource(p: AgentAuthProviderStatus): string {
  const k = (p.kind ?? '').trim().toLowerCase();
  let kindLabel = '';
  if (k === 'api_key') {
    kindLabel = '凭据库 (API Key)';
  } else if (k === 'oauth') {
    kindLabel = '凭据库 (OAuth)';
  } else if (k === 'environment') {
    kindLabel = '环境变量';
  } else if (k === 'config') {
    kindLabel = '配置文件';
  } else if (p.kind?.trim()) {
    kindLabel = p.kind.trim();
  }
  const extra = p.label?.trim();
  if (kindLabel && extra && extra !== kindLabel) return `${kindLabel} · ${extra}`;
  return extra || kindLabel || '已配置';
}

function buildDiagnosticMessage(params: {
  adapter: SessionAdapter;
  probe: AgentProbeExt;
  pathSummary: string;
}): { text: string; tone: 'muted' | 'warn' | 'bad' } {
  const { adapter, probe, pathSummary } = params;
  const singleTrack = isSingleTrackAdapter(adapter);
  const detail = (probe.detail ?? '').trim();
  const hint = (probe.hintCode ?? '').trim();

  if (hint === 'missing_npm') {
    const base = '缺少 Node.js / npm，请先在目标设备安装 Node.js（含 npm）后再一键安装。';
    return { text: detail && !detail.includes('npm') ? `${base} ${detail}` : base, tone: 'warn' };
  }
  if (probe.state === 'missing_bridge') {
    const base = probe.mainCli
      ? '主 CLI 已安装，仅缺少协议桥接组件；点击「一键安装」可自动补齐。'
      : '缺少协议桥接组件；点击「一键安装」可自动补齐。';
    return { text: detail || base, tone: 'warn' };
  }
  if (hint === 'missing_main_cli' || (probe.state === 'not_installed' && !probe.mainCli && !singleTrack)) {
    if (adapter === 'agy') {
      return { text: detail || '主 CLI 未安装；请先在目标设备安装 Antigravity CLI 或在下方指定可执行路径。', tone: 'warn' };
    }
    return {
      text: detail || '主 CLI 未安装；可点击「一键安装」由 Orbit 独立安装或在下方填写路径。',
      tone: 'warn',
    };
  }
  if (probe.state === 'needs_login') {
    return {
      text: detail || '已安装，尚未登录或凭据已失效；请点击「登录」或在下方配置环境变量。',
      tone: 'warn',
    };
  }
  if (probe.state === 'error') {
    return {
      text: detail || '检查未通过；可尝试「重新登录 / 切换凭据」或查看下方最近一次检查详情。',
      tone: 'bad',
    };
  }
  if (probe.state === 'disabled') {
    return { text: '已停用（不参与任务调度）；打开上方开关即可重新启用。', tone: 'muted' };
  }
  if (probe.state === 'not_installed') {
    return { text: detail || '尚未在该设备检测到可执行文件。', tone: 'muted' };
  }
  return { text: pathSummary || '自动探测路径', tone: 'muted' };
}

export interface AgentStatusHeaderProps {
  scope: string;
  isGlobal: boolean;
  machine?: MachineView;
  adapter: SessionAdapter;
  name: string;
  probe?: AgentProbeExt;
  activeModelKey: string;
  disabled: boolean;
  authOpen: boolean;
  mountedRef: React.RefObject<boolean>;
  opSeqRef: React.RefObject<number>;
  existingEnvKeys: readonly string[];
  readableEnv: Record<string, string>;
  prefillSources: readonly PrefillSourceCandidate[];
  onSelectPrefillSource: (src: PrefillSourceCandidate) => void;
  onStartAuth: () => Promise<void>;
  onCancelAuth: () => Promise<void>;
  onRefreshAgents: () => void;
}

export function AgentStatusHeader({
  scope,
  isGlobal,
  machine,
  adapter,
  name,
  probe,
  activeModelKey,
  disabled,
  authOpen,
  mountedRef,
  opSeqRef,
  existingEnvKeys,
  readableEnv,
  prefillSources,
  onSelectPrefillSource,
  onStartAuth,
  onCancelAuth,
  onRefreshAgents,
}: AgentStatusHeaderProps) {
  const [actionBusy, setActionBusy] = useState<'test' | 'live_test' | 'install' | 'upgrade' | 'probe' | 'toggle' | 'logout' | null>(null);
  const [removingProviderId, setRemovingProviderId] = useState<string | null>(null);
  const [localLastTest, setLocalLastTest] = useState<AgentTestResultExt | null>(null);
  const [moreOpen, setMoreOpen] = useState(false);
  const [errorExpanded, setErrorExpanded] = useState(false);
  const moreWrapRef = useRef<HTMLDivElement>(null);
  const moreMenuId = useId();
  const machineIdRef = useRef(machine?.machineId ?? '');
  machineIdRef.current = machine?.machineId ?? '';
  const adapterRef = useRef(adapter);
  adapterRef.current = adapter;

  const singleTrack = isSingleTrackAdapter(adapter);
  const online = !isGlobal && Boolean(machine) && machine?.status === 'online';
  const caps = machine?.runnerCapabilities ?? [];
  const canControl = !isGlobal && caps.includes('agents.v1');
  const supportsInAppAuth = !isGlobal && caps.includes('agent_auth.v1');
  const versionLine = probe ? formatAgentVersionLine(probe) : '';
  const pathSummary = probe
    ? singleTrack
      ? (probe.mainCli || probe.bridgeBin || '')
      : [probe.mainCli, probe.bridgeBin].filter(Boolean).join(' · ')
    : '';
  const isDisabled = disabled || actionBusy !== null;

  const lastTest: AgentTestResultExt | null = useMemo(() => {
    const serverTest = probe?.lastTest ?? null;
    if (!localLastTest) return serverTest;
    if (!serverTest) return localLastTest;
    return localLastTest.at >= serverTest.at ? localLastTest : serverTest;
  }, [probe?.lastTest, localLastTest]);

  useEffect(() => {
    setErrorExpanded(false);
  }, [lastTest?.at, lastTest?.error]);

  useEffect(() => {
    if (!moreOpen) return;
    const close = () => setMoreOpen(false);
    const onDown = (e: MouseEvent) => {
      if (!moreWrapRef.current?.contains(e.target as Node)) close();
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape') close();
    };
    document.addEventListener('mousedown', onDown);
    window.addEventListener('keydown', onKey);
    window.addEventListener('orbit:dismiss-popovers', close);
    return () => {
      document.removeEventListener('mousedown', onDown);
      window.removeEventListener('keydown', onKey);
      window.removeEventListener('orbit:dismiss-popovers', close);
    };
  }, [moreOpen]);

  const runProbe = async () => {
    if (isGlobal || !machine) return;
    setActionBusy('probe');
    try {
      await api.probeMachineAgents(machine.machineId);
      onRefreshAgents();
      toast('已刷新 Agent 状态');
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      if (mountedRef.current) setActionBusy(null);
    }
  };

  const runHandshakeTest = async () => {
    if (isGlobal || !machine) return;
    setActionBusy('test');
    try {
      const res = await api.testMachineAgent(machine.machineId, adapter);
      const nextLast = (res.probe as AgentProbeExt | null | undefined)?.lastTest ?? null;
      if (nextLast && mountedRef.current) setLocalLastTest(nextLast);
      if (nextLast?.ok) toast(`${name} 连通正常`);
      else toast(nextLast?.error || res.probe?.detail || `${name} 连通性检查未通过`, 'err');
      onRefreshAgents();
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      if (mountedRef.current) setActionBusy(null);
    }
  };

  const runLiveTest = async () => {
    if (isGlobal || !machine) return;
    setActionBusy('live_test');
    const targetModel = activeModelKey || probe?.defaultModel?.trim() || '';
    try {
      const res = await api.testMachineAgent(machine.machineId, adapter, {
        livePrompt: true,
        ...(targetModel ? { model: targetModel } : {}),
      });
      const nextLast = (res.probe as AgentProbeExt | null | undefined)?.lastTest ?? null;
      if (nextLast && mountedRef.current) setLocalLastTest(nextLast);
      if (nextLast?.ok && nextLast.live === true) {
        toast(`${name} 实测推理通过`);
      } else if (nextLast?.ok) {
        toast(`${name} 握手连通通过（当前节点暂未返回实测推理结果）`);
      } else if (nextLast && nextLast.live === true) {
        toast(nextLast.error || res.probe?.detail || `${name} 实测推理未通过`, 'err');
      } else {
        toast(nextLast?.error || res.probe?.detail || `${name} 连通性检查未通过`, 'err');
      }
      onRefreshAgents();
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      if (mountedRef.current) setActionBusy(null);
    }
  };

  const runRemoveProvider = async (providerId: string) => {
    if (isGlobal || !machine) return;
    setActionBusy('logout');
    setRemovingProviderId(providerId);
    try {
      await api.logoutMachineAgent(machine.machineId, adapter, providerId);
      toast(`已移除 ${providerId} 凭据`);
      onRefreshAgents();
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      if (mountedRef.current) {
        setActionBusy(null);
        setRemovingProviderId(null);
      }
    }
  };

  const runInstall = async (upgrade = false) => {
    if (isGlobal || !machine) return;
    const installOpSeq = opSeqRef.current;
    const installMachineId = machine.machineId;
    const installAdapter = adapter;
    setActionBusy(upgrade ? 'upgrade' : 'install');
    try {
      const res = upgrade
        ? await api.installMachineAgent(installMachineId, installAdapter, { upgrade: true })
        : await api.installMachineAgent(installMachineId, installAdapter);
      onRefreshAgents();
      if (
        !upgrade &&
        shouldAutoStartAuthAfterInstall({
          mounted: mountedRef.current,
          installOpSeq,
          currentOpSeq: opSeqRef.current,
          installMachineId,
          currentMachineId: machineIdRef.current,
          installAdapter,
          currentAdapter: adapterRef.current,
          probeState: res.probe?.state,
        })
      ) {
        toast(`${name} 已安装，请完成登录`);
        await onStartAuth();
      } else if (!mountedRef.current || machineIdRef.current !== installMachineId) {
        return;
      } else if (upgrade) {
        toast(res.probe?.state === 'needs_login' ? `${name} 已更新，请完成登录` : `${name} 已更新`);
      } else if (res.probe?.state === 'ready') {
        toast(`${name} 已安装并就绪`);
      } else {
        toast(`${name} 安装已完成`);
      }
    } catch (e) {
      if (mountedRef.current) toast(errMsg(e), 'err');
      onRefreshAgents();
    } finally {
      if (mountedRef.current) setActionBusy(null);
    }
  };

  const toggleEnabled = async (next: boolean) => {
    if (isGlobal || !machine) return;
    setActionBusy('toggle');
    try {
      await api.updateMachineAgent(machine.machineId, adapter, { enabled: next });
      toast(`${name} 已${next ? '启用' : '停用'}`);
      onRefreshAgents();
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      if (mountedRef.current) setActionBusy(null);
    }
  };

  const isMissingNpm = probe?.hintCode === 'missing_npm';
  const isInstalling = actionBusy === 'install' || actionBusy === 'upgrade' || probe?.state === 'installing';
  const isTesting = actionBusy === 'test' || actionBusy === 'live_test';
  const canSingleStepInstall =
    !isGlobal && Boolean(probe?.canInstall) && (probe?.state === 'not_installed' || probe?.state === 'missing_bridge');
  const canUpgradeManaged =
    !isGlobal && Boolean(probe?.canInstall) && Boolean(probe?.managedInstalled) && !isInstalling;
  const canReauth =
    !isGlobal && (probe?.state === 'ready' || probe?.state === 'error') && supportsInAppAuth;
  const canLiveTest =
    !isGlobal &&
    Boolean(probe) &&
    probe?.state !== 'not_installed' &&
    probe?.state !== 'missing_bridge' &&
    (online ? canControl : true);

  const diag = !isGlobal && probe ? buildDiagnosticMessage({ adapter, probe, pathSummary }) : null;
  const mark = !isGlobal ? headerStatusMark(probe, isInstalling, isTesting) : null;
  const authProviders = (!isGlobal ? probe?.authProviders : undefined) ?? [];

  const testErrorText = lastTest && !lastTest.ok ? (lastTest.error ?? '').trim() : '';
  const isLongError = testErrorText.length > 180 || testErrorText.includes('\n');

  const envFallbackSummary =
    !isGlobal && authProviders.length === 0 && existingEnvKeys.length > 0
      ? existingEnvKeys.map((k) =>
          Object.prototype.hasOwnProperty.call(readableEnv, k) ? `${k}=${readableEnv[k]}` : k,
        )
      : [];

  return (
    <>
      <div className="ag-detail-hd">
        <div className="ag-detail-head-main">
          <div className="ag-detail-title-row">
            <h3 className="ag-detail-title">{name}</h3>
            {mark && (
              <span className="ag-detail-state-mark">
                <StatusMark mark={mark} />
              </span>
            )}
            {!isGlobal && versionLine && <span className="mono faint ag-detail-ver">{versionLine}</span>}
            {!isGlobal && probe && (
              <label className="chk" style={{ marginLeft: 4, fontSize: 11.5, color: 'var(--muted)' }}>
                <input
                  type="checkbox"
                  checked={probe.enabled}
                  disabled={isDisabled}
                  aria-label={`启用 ${name}`}
                  onChange={(e) => void toggleEnabled(e.target.checked)}
                />
                <span>{probe.enabled ? '允许调度' : '已停用'}</span>
              </label>
            )}
          </div>

          {isGlobal ? (
            <p className="ag-detail-sub">常规机器自动继承以下通用配置；仅执行机器仅继承非密钥项与公开端点地址。</p>
          ) : diag ? (
            <p
              className={`ag-detail-sub ${diag.tone === 'bad' ? 'bad-t' : ''}`}
              style={{
                whiteSpace: diag.tone === 'muted' ? undefined : 'pre-wrap',
                wordBreak: 'break-word',
                color: diag.tone === 'warn' ? 'var(--warn)' : undefined,
              }}
              title={diag.text}
            >
              {diag.text}
            </p>
          ) : null}

          {!isGlobal && !online && (
            <span className="faint" style={{ fontSize: 11.5 }}>
              设备离线 · 保存后上线自动下发
            </span>
          )}
        </div>

        <div className="ag-detail-acts">
          {isGlobal ? (
            <AgentPrefillMenu
              targetScope={scope}
              sources={prefillSources}
              disabled={isDisabled}
              onSelectSource={onSelectPrefillSource}
            />
          ) : probe ? (
            <>
              {isInstalling ? (
                <button type="button" className="btn ghost sm" disabled>
                  {actionBusy === 'upgrade' ? '更新中…' : '安装中…'}
                </button>
              ) : canSingleStepInstall ? (
                <button
                  type="button"
                  className="btn pri sm"
                  disabled={!online || !canControl || isDisabled || isMissingNpm}
                  title={
                    !online
                      ? '设备离线'
                      : isMissingNpm
                        ? '目标设备缺少 Node.js / npm，请先安装 Node.js'
                        : '由 Orbit 独立安装（不改动系统原有 CLI）'
                  }
                  onClick={() => void runInstall(false)}
                >
                  一键安装
                </button>
              ) : probe.state === 'needs_login' ? (
                authOpen ? (
                  <button type="button" className="btn ghost sm" onClick={() => void onCancelAuth()}>
                    取消登录
                  </button>
                ) : (
                  <button
                    type="button"
                    className="btn pri sm"
                    disabled={!online || isDisabled}
                    title={!online ? '设备离线' : '在 Orbit 内直接完成登录授权'}
                    onClick={() => void onStartAuth()}
                  >
                    登录
                  </button>
                )
              ) : canReauth ? (
                authOpen ? (
                  <button type="button" className="btn ghost sm" onClick={() => void onCancelAuth()}>
                    取消登录
                  </button>
                ) : (
                  <button
                    type="button"
                    className="btn ghost sm"
                    disabled={!online || isDisabled}
                    title={!online ? '设备离线' : '切换账号、更换 API Key 或新增 Provider 凭据'}
                    onClick={() => void onStartAuth()}
                  >
                    重新登录 / 切换凭据
                  </button>
                )
              ) : null}

              {canLiveTest && (
                <button
                  type="button"
                  className="btn ghost sm"
                  disabled={!online || !canControl || isDisabled}
                  title={!online ? '设备离线' : '发送 1-token 推理实测，验证凭据、站点与当前模型是否可用'}
                  onClick={() => void runLiveTest()}
                >
                  <Sparkles size={11.5} strokeWidth={1.7} />
                  <span>{actionBusy === 'live_test' ? '实测中…' : '实测可用性'}</span>
                </button>
              )}

              {(online ? canControl : true) && (
                <div ref={moreWrapRef} className="ag-prefill-wrap">
                  <button
                    type="button"
                    className="ib"
                    aria-label="更多操作"
                    aria-haspopup="menu"
                    aria-expanded={moreOpen}
                    aria-controls={moreOpen ? moreMenuId : undefined}
                    title={!online ? '设备离线' : '更多操作（握手连通、刷新探测、更新组件）'}
                    disabled={!online || !canControl || isDisabled}
                    onClick={() => setMoreOpen((v) => !v)}
                  >
                    <MoreHorizontal size={14} strokeWidth={1.7} />
                  </button>
                  {moreOpen && (
                    <div
                      id={moreMenuId}
                      role="menu"
                      aria-label="更多操作"
                      className="ag-prefill-menu"
                      style={{ minWidth: 184 }}
                    >
                      <button
                        type="button"
                        role="menuitem"
                        className="ag-prefill-item"
                        onClick={() => {
                          setMoreOpen(false);
                          void runHandshakeTest();
                        }}
                      >
                        <span className="ag-prefill-item-name">
                          {actionBusy === 'test' ? '验证中…' : '验证连通性（仅握手）'}
                        </span>
                      </button>
                      <button
                        type="button"
                        role="menuitem"
                        className="ag-prefill-item"
                        onClick={() => {
                          setMoreOpen(false);
                          void runProbe();
                        }}
                      >
                        <span className="ag-prefill-item-name">
                          <RefreshCw size={11.5} strokeWidth={1.7} className={actionBusy === 'probe' ? 'spin-ico' : ''} />
                          <span>刷新探测</span>
                        </span>
                      </button>
                      {canUpgradeManaged && (
                        <button
                          type="button"
                          role="menuitem"
                          className="ag-prefill-item"
                          onClick={() => {
                            setMoreOpen(false);
                            void runInstall(true);
                          }}
                        >
                          <span className="ag-prefill-item-name">更新组件</span>
                        </button>
                      )}
                    </div>
                  )}
                </div>
              )}
            </>
          ) : null}
        </div>
      </div>

      {!isGlobal && probe && (authProviders.length > 0 || envFallbackSummary.length > 0) && (
        <div
          data-agent-credentials="true"
          style={{
            display: 'flex',
            flexDirection: 'column',
            gap: 5,
            paddingBottom: 10,
            background: 'var(--filament) bottom / 100% 1px no-repeat',
          }}
        >
          <span className="faint" style={{ fontSize: 11 }}>
            当前凭据来源
          </span>
          {authProviders.length > 0 ? (
            <div style={{ display: 'flex', flexDirection: 'column', gap: 4 }}>
              {authProviders.map((p) => {
                const displayTitle = p.name?.trim() && p.name.trim() !== p.providerId ? p.name.trim() : '';
                const sourceText = formatProviderSource(p);
                const isRemoving = removingProviderId === p.providerId;
                return (
                  <div
                    key={p.providerId}
                    data-auth-provider={p.providerId}
                    style={{
                      display: 'flex',
                      alignItems: 'center',
                      justifyContent: 'space-between',
                      gap: 8,
                      flexWrap: 'wrap',
                      fontSize: 12,
                      minHeight: 24,
                    }}
                  >
                    <div style={{ display: 'inline-flex', alignItems: 'center', gap: 7, minWidth: 0, flexWrap: 'wrap' }}>
                      <code className="mono" style={{ fontSize: 11.5, color: 'var(--fg)' }}>
                        {p.providerId}
                      </code>
                      {displayTitle && <span className="muted" style={{ fontSize: 11.5 }}>{displayTitle}</span>}
                      <span className="faint" style={{ fontSize: 11 }}>
                        {sourceText}
                      </span>
                    </div>
                    {p.removable && (
                      <button
                        type="button"
                        className="btn ghost sm"
                        aria-label={`移除凭据 ${p.providerId}`}
                        disabled={!online || isDisabled || removingProviderId !== null}
                        title={!online ? '设备离线' : `移除 ${p.providerId} 的已存凭据`}
                        onClick={() => void runRemoveProvider(p.providerId)}
                      >
                        <Trash2 size={11} strokeWidth={1.7} />
                        <span>{isRemoving ? '移除中…' : '移除'}</span>
                      </button>
                    )}
                  </div>
                );
              })}
            </div>
          ) : (
            <div className="muted mono" style={{ fontSize: 11.5, lineHeight: 1.5, wordBreak: 'break-all' }}>
              环境变量：{envFallbackSummary.join(' · ')}
            </div>
          )}
        </div>
      )}

      {!isGlobal && lastTest && (
        <div
          data-agent-last-test="true"
          style={{
            display: 'flex',
            flexDirection: 'column',
            gap: 5,
            padding: '8px 11px',
            borderLeft: `2px solid ${lastTest.ok ? 'var(--ok)' : 'var(--bad)'}`,
            background: 'color-mix(in srgb, var(--raised) 36%, transparent)',
            fontSize: 12,
          }}
        >
          <div style={{ display: 'flex', alignItems: 'center', gap: 7, flexWrap: 'wrap' }}>
            {lastTest.ok ? (
              <Check size={12.5} strokeWidth={2.2} className="ok-t" />
            ) : (
              <XCircle size={12.5} strokeWidth={2} className="bad-t" />
            )}
            <span className={lastTest.ok ? 'ok-t' : 'bad-t'} style={{ fontWeight: 500 }}>
              {lastTest.live ? '实测推理' : '握手连通'}
              {lastTest.ok ? '通过' : '未通过'}
            </span>
            {lastTest.model && (
              <code className="mono muted" style={{ fontSize: 11 }}>
                {lastTest.model}
              </code>
            )}
            {typeof lastTest.latencyMs === 'number' && lastTest.latencyMs > 0 && (
              <span className="mono faint" style={{ fontSize: 11 }}>
                {Math.round(lastTest.latencyMs)}ms
              </span>
            )}
            {lastTest.at > 0 && (
              <span
                className="faint"
                style={{ marginLeft: 'auto', fontSize: 11 }}
                title={hhmm(lastTest.at)}
              >
                {relTime(lastTest.at)} · {hhmm(lastTest.at)}
              </span>
            )}
          </div>

          {testErrorText && (
            <div style={{ display: 'flex', flexDirection: 'column', gap: 4 }}>
              <pre
                className="mono bad-t"
                data-last-test-error="true"
                style={{
                  margin: 0,
                  fontSize: 11.5,
                  lineHeight: 1.5,
                  whiteSpace: 'pre-wrap',
                  wordBreak: 'break-word',
                }}
              >
                {isLongError && !errorExpanded ? `${testErrorText.slice(0, 180)}…` : testErrorText}
              </pre>
              {isLongError && (
                <button
                  type="button"
                  className="lk faint"
                  style={{ alignSelf: 'flex-start', fontSize: 11 }}
                  onClick={() => setErrorExpanded((v) => !v)}
                >
                  {errorExpanded ? '收起错误详情' : '展开完整错误'}
                </button>
              )}
            </div>
          )}
        </div>
      )}
    </>
  );
}
