import { useCallback, useEffect, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import {
  ArrowUpRight,
  Check,
  ChevronDown,
  ChevronRight,
  Copy,
  Lock,
  RefreshCw,
  Terminal,
  XCircle,
} from 'lucide-react';
import type { AgentAuthMethod, AgentAuthSessionView, AgentProbe, MachineView } from '../generated/protocol';
import { ApiError, api, errMsg } from '../lib/api';
import {
  agentAuthSessionKey,
  isAgentAuthTerminal,
  isSafeAuthAuthorizationUrl,
  shouldAutoStartAuthAfterInstall,
} from '../lib/v41';
import { toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import { StatusMark } from './StatusMark';

export function agentDisplayName(adapter: string): string {
  switch (adapter) {
    case 'agy':
      return 'Antigravity';
    case 'claude':
      return 'Claude Code';
    case 'codex':
      return 'Codex';
    default:
      return adapter;
  }
}

function loginCommandFor(adapter: string): string {
  switch (adapter) {
    case 'claude':
      return 'claude';
    case 'codex':
      return 'codex login';
    default:
      return 'agy login';
  }
}

async function copyText(text: string, label: string) {
  try {
    await navigator.clipboard.writeText(text);
    toast(`已复制${label}`);
  } catch {
    toast(text);
  }
}

/** Copies sensitive one-time device codes without ever leaking raw codes into global toasts on failure. */
async function copySensitiveCode(code: string) {
  try {
    await navigator.clipboard.writeText(code);
    toast('已复制设备码');
  } catch {
    toast('复制失败，请在卡片内手动复制', 'err');
  }
}

function formatSecondsLeft(sec: number): string {
  const clamped = Math.max(0, Math.ceil(sec));
  const m = Math.floor(clamped / 60);
  const s = clamped % 60;
  return `${m}:${String(s).padStart(2, '0')}`;
}

function isApiKeyMethod(session: AgentAuthSessionView): boolean {
  const selected = (session.selectedMethodId || '').toLowerCase();
  const matchedMethod = (session.authMethods ?? []).find((m) => m.id === session.selectedMethodId);
  const kind = (matchedMethod?.kind || '').toLowerCase();
  const name = (matchedMethod?.name || '').toLowerCase();
  if (
    kind.includes('api') ||
    kind.includes('key') ||
    selected.includes('api') ||
    selected.includes('key') ||
    name.includes('api key')
  ) {
    return true;
  }
  if (session.acceptsCode) return false;
  return true;
}

function isAuthSessionNotFoundError(err: unknown): boolean {
  return (
    err instanceof ApiError &&
    (err.status === 404 ||
      err.code === 'ERR_AUTH_SESSION_NOT_FOUND' ||
      err.code === 'ERR_SESSION_NOT_FOUND')
  );
}

function AgentAuthCard({
  machine,
  probe,
  session,
  legacyFallback,
  starting,
  onStart,
  onCancel,
  onRefreshDone,
}: {
  machine: MachineView;
  probe: AgentProbe;
  session: AgentAuthSessionView | null;
  legacyFallback: boolean;
  starting: boolean;
  onStart: (methodId?: string) => Promise<void>;
  onCancel: () => Promise<void>;
  onRefreshDone: () => void;
}) {
  const applyAgentAuthSession = useWorkbenchStore((s) => s.applyAgentAuthSession);
  const wsStatus = useWorkbenchStore((s) => s.wsStatus);
  const wsReconnectSeq = useWorkbenchStore((s) => s.wsReconnectSeq);

  // Local ephemeral secret/code input states — NEVER persisted to localStorage or drafts.
  const [codeInput, setCodeInput] = useState('');
  const [apiKeyInput, setApiKeyInput] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const [testingFallback, setTestingFallback] = useState(false);
  const [syncingStatus, setSyncingStatus] = useState(false);
  const [localError, setLocalError] = useState('');
  const [sessionExpiredError, setSessionExpiredError] = useState('');
  const [syncWarning, setSyncWarning] = useState('');
  const [nowMs, setNowMs] = useState(() => Date.now());

  const sessionId = session?.sessionId ?? '';
  const sessionStatus = session?.status ?? null;
  const sessionExpiresSec = session?.expiresInSeconds ?? 0;
  const sessionUpdatedAt = session?.updatedAt ?? 0;
  const isTerminal = sessionStatus ? isAgentAuthTerminal(sessionStatus) : false;

  const activeSessionIdRef = useRef(sessionId);
  activeSessionIdRef.current = sessionId;
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      setCodeInput('');
      setApiKeyInput('');
    };
  }, []);

  // Reset per-session transient errors when switching to a newly started session
  useEffect(() => {
    setLocalError('');
    setSessionExpiredError('');
    setSyncWarning('');
  }, [sessionId]);

  const refreshSessionStatus = useCallback(
    async (targetSessionId: string) => {
      if (!targetSessionId) return;
      setSyncingStatus(true);
      try {
        const res = await api.getAgentAuthStatus(machine.machineId, probe.adapter, targetSessionId);
        if (!mountedRef.current || activeSessionIdRef.current !== targetSessionId) return;
        setSessionExpiredError('');
        setSyncWarning('');
        applyAgentAuthSession(res.session);
        if (res.session.status === 'authenticated') {
          onRefreshDone();
        }
      } catch (e) {
        if (!mountedRef.current || activeSessionIdRef.current !== targetSessionId) return;
        if (isAuthSessionNotFoundError(e)) {
          setSyncWarning('');
          setSessionExpiredError('登录会话已失效，请重新发起');
        } else {
          setSyncWarning(`状态同步失败：${errMsg(e)}`);
        }
      } finally {
        if (mountedRef.current && activeSessionIdRef.current === targetSessionId) {
          setSyncingStatus(false);
        }
      }
    },
    [machine.machineId, probe.adapter, applyAgentAuthSession, onRefreshDone],
  );

  // Countdown clock when expiresInSeconds is present
  useEffect(() => {
    if (!sessionId || !sessionExpiresSec || isTerminal || sessionExpiredError) return;
    setNowMs(Date.now());
    const id = window.setInterval(() => setNowMs(Date.now()), 1000);
    return () => window.clearInterval(id);
  }, [sessionId, sessionExpiresSec, isTerminal, sessionExpiredError]);

  // Reconnect catchup via GET /api/machines/{machineId}/agents/{adapter}/auth/{sessionId}
  const prevReconnectRef = useRef(wsReconnectSeq);
  useEffect(() => {
    if (wsReconnectSeq === prevReconnectRef.current) return;
    prevReconnectRef.current = wsReconnectSeq;
    if (!sessionId || isTerminal || sessionExpiredError) return;
    void refreshSessionStatus(sessionId);
  }, [wsReconnectSeq, sessionId, isTerminal, sessionExpiredError, refreshSessionStatus]);

  // Light fallback GET polling ONLY while WS is not live and auth session is non-terminal
  useEffect(() => {
    if (!sessionId || isTerminal || sessionExpiredError || wsStatus === 'live') return;
    const timer = window.setInterval(() => {
      void refreshSessionStatus(sessionId);
    }, 3000);
    return () => {
      window.clearInterval(timer);
    };
  }, [sessionId, isTerminal, sessionExpiredError, wsStatus, refreshSessionStatus]);

  const submitMethod = async (method: AgentAuthMethod) => {
    if (!session || submitting) return;
    const targetId = session.sessionId;
    setSubmitting(true);
    setLocalError('');
    try {
      const res = await api.submitAgentAuthInput(machine.machineId, probe.adapter, targetId, {
        methodId: method.id,
      });
      if (!mountedRef.current || activeSessionIdRef.current !== targetId) return;
      applyAgentAuthSession(res.session);
    } catch (e) {
      if (!mountedRef.current || activeSessionIdRef.current !== targetId) return;
      if (isAuthSessionNotFoundError(e)) {
        setSessionExpiredError('登录会话已失效，请重新发起');
      } else {
        setLocalError(errMsg(e));
      }
    } finally {
      if (mountedRef.current && activeSessionIdRef.current === targetId) {
        setSubmitting(false);
      }
    }
  };

  const submitCode = async () => {
    const val = codeInput.trim();
    if (!session || !val || submitting) return;
    const targetId = session.sessionId;
    setSubmitting(true);
    setLocalError('');
    // Immediately clear ephemeral input state before/on submit.
    setCodeInput('');
    try {
      const res = await api.submitAgentAuthInput(machine.machineId, probe.adapter, targetId, {
        code: val,
      });
      if (!mountedRef.current || activeSessionIdRef.current !== targetId) return;
      applyAgentAuthSession(res.session);
      if (res.session.status === 'authenticated') {
        onRefreshDone();
      }
    } catch (e) {
      if (!mountedRef.current || activeSessionIdRef.current !== targetId) return;
      if (isAuthSessionNotFoundError(e)) {
        setSessionExpiredError('登录会话已失效，请重新发起');
      } else {
        setLocalError(errMsg(e));
      }
    } finally {
      if (mountedRef.current && activeSessionIdRef.current === targetId) {
        setSubmitting(false);
      }
    }
  };

  const submitApiKey = async () => {
    const val = apiKeyInput.trim();
    if (!session || !val || submitting) return;
    const targetId = session.sessionId;
    setSubmitting(true);
    setLocalError('');
    // Immediately clear ephemeral secret state; never persist.
    setApiKeyInput('');
    try {
      const res = await api.submitAgentAuthInput(machine.machineId, probe.adapter, targetId, {
        apiKey: val,
      });
      if (!mountedRef.current || activeSessionIdRef.current !== targetId) return;
      applyAgentAuthSession(res.session);
      if (res.session.status === 'authenticated') {
        onRefreshDone();
      }
    } catch (e) {
      if (!mountedRef.current || activeSessionIdRef.current !== targetId) return;
      if (isAuthSessionNotFoundError(e)) {
        setSessionExpiredError('登录会话已失效，请重新发起');
      } else {
        setLocalError(errMsg(e));
      }
    } finally {
      if (mountedRef.current && activeSessionIdRef.current === targetId) {
        setSubmitting(false);
      }
    }
  };

  const recheckFallback = async () => {
    setTestingFallback(true);
    try {
      const res = await api.testMachineAgent(machine.machineId, probe.adapter);
      if (res.probe?.lastTest?.ok) {
        toast(`${agentDisplayName(probe.adapter)} 已就绪`);
      } else {
        toast(res.probe?.detail || '尚未检测到有效登录态', 'err');
      }
      onRefreshDone();
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setTestingFallback(false);
    }
  };

  const remainingSec =
    session && session.expiresInSeconds && session.expiresInSeconds > 0
      ? Math.max(0, Math.ceil((sessionUpdatedAt + session.expiresInSeconds * 1000 - nowMs) / 1000))
      : null;

  const safeAuthUrl =
    session && isSafeAuthAuthorizationUrl(session.authorizationUrl) ? session.authorizationUrl!.trim() : '';

  const toneClass = sessionExpiredError
    ? 'is-bad'
    : session?.status === 'authenticated'
      ? 'is-ok'
      : session?.status === 'error'
        ? 'is-bad'
        : session?.status === 'cancelled'
          ? 'is-muted'
          : '';

  return (
    <div className={`ag-auth-card ${toneClass}`}>
      {legacyFallback ? (
        <>
          <div className="ag-auth-top">
            <span className="ag-auth-title">当前节点版本暂不支持内置登录流</span>
            <button type="button" className="btn ghost sm" onClick={() => void onCancel()}>
              收起
            </button>
          </div>
          <div className="ag-auth-desc">
            请在目标设备终端运行 <code className="mono">{loginCommandFor(probe.adapter)}</code> 完成登录，然后点击重新检测。
          </div>
          <div className="ag-auth-oauth-row">
            <button
              type="button"
              className="btn ghost sm"
              onClick={() => void copyText(loginCommandFor(probe.adapter), '登录命令')}
            >
              <Copy size={11.5} strokeWidth={1.7} /> 复制登录命令
            </button>
            <button
              type="button"
              className="btn pri sm"
              disabled={testingFallback || machine.status !== 'online'}
              onClick={() => void recheckFallback()}
            >
              {testingFallback ? '检测中…' : '重新检测'}
            </button>
          </div>
        </>
      ) : sessionExpiredError ? (
        <div className="ag-auth-top">
          <span className="bad-t" style={{ fontSize: 12 }}>
            {sessionExpiredError}
          </span>
          <div style={{ display: 'inline-flex', gap: 6 }}>
            <button type="button" className="btn ghost sm" onClick={() => void onCancel()}>
              关闭
            </button>
            <button
              type="button"
              className="btn pri sm"
              disabled={machine.status !== 'online' || starting}
              onClick={() => void onStart()}
            >
              重新登录
            </button>
          </div>
        </div>
      ) : starting || !session || session.status === 'starting' ? (
        <div className="ag-auth-top">
          <span className="ag-auth-wait">
            <StatusMark mark="running" />
            <span>{session?.message || '正在准备应用内登录流程…'}</span>
          </span>
          <button type="button" className="btn ghost sm" onClick={() => void onCancel()}>
            取消
          </button>
        </div>
      ) : session.status === 'auth_methods' ? (
        <>
          <div className="ag-auth-top">
            <span className="ag-auth-title">{session.message || '选择登录方式'}</span>
            <button type="button" className="btn ghost sm" disabled={submitting} onClick={() => void onCancel()}>
              取消
            </button>
          </div>
          <div className="ag-auth-methods">
            {(session.authMethods ?? []).map((m) => (
              <button
                key={m.id}
                type="button"
                className="ag-auth-method-btn"
                disabled={submitting}
                onClick={() => void submitMethod(m)}
              >
                <span className="ag-auth-method-name">{m.name}</span>
                {m.description && <span className="ag-auth-method-desc">{m.description}</span>}
              </button>
            ))}
          </div>
          {localError && <div className="bad-t" style={{ fontSize: 11.5 }}>{localError}</div>}
        </>
      ) : session.status === 'authorization' ? (
        <>
          <div className="ag-auth-top">
            <span className="ag-auth-wait">
              <StatusMark mark="running" />
              <span>{session.message || '等待浏览器完成授权…'}</span>
            </span>
            <div style={{ display: 'inline-flex', alignItems: 'center', gap: 6 }}>
              {remainingSec !== null && (
                <span className="mono faint" style={{ fontSize: 11 }}>
                  剩余 {formatSecondsLeft(remainingSec)}
                </span>
              )}
              <button type="button" className="btn ghost sm" disabled={submitting} onClick={() => void onCancel()}>
                取消
              </button>
            </div>
          </div>

          <div className="ag-auth-oauth-row">
            {safeAuthUrl && (
              <a
                className="btn pri sm"
                href={safeAuthUrl}
                target="_blank"
                rel="noopener noreferrer"
              >
                <span>在浏览器打开授权</span>
                <ArrowUpRight size={12} strokeWidth={1.8} />
              </a>
            )}
            {session.userCode && (
              <span className="ag-auth-code-box">
                <span>设备码</span>
                <span className="ag-auth-code-val mono">{session.userCode}</span>
                <button
                  type="button"
                  className="ib"
                  style={{ width: 20, height: 20 }}
                  title="复制设备码"
                  aria-label="复制设备码"
                  onClick={() => void copySensitiveCode(session.userCode!)}
                >
                  <Copy size={11} strokeWidth={1.7} />
                </button>
              </span>
            )}
          </div>

          {session.acceptsCode && (
            <div className="ag-auth-input-row">
              <input
                type="text"
                className="ag-auth-input mono"
                value={codeInput}
                disabled={submitting}
                autoComplete="off"
                spellCheck={false}
                placeholder="粘贴授权码或回调 URL（如未自动完成）"
                onChange={(e) => setCodeInput(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === 'Enter' && codeInput.trim()) {
                    e.preventDefault();
                    void submitCode();
                  }
                }}
              />
              <button
                type="button"
                className="btn ghost sm"
                disabled={submitting || !codeInput.trim()}
                onClick={() => void submitCode()}
              >
                {submitting ? '提交中…' : '提交授权码'}
              </button>
            </div>
          )}
          {localError && <div className="bad-t" style={{ fontSize: 11.5 }}>{localError}</div>}
        </>
      ) : session.status === 'input_required' ? (
        <>
          <div className="ag-auth-top">
            <span className="ag-auth-title">
              {session.message || (isApiKeyMethod(session) ? '输入 API Key' : '输入授权码')}
            </span>
            <button type="button" className="btn ghost sm" disabled={submitting} onClick={() => void onCancel()}>
              取消
            </button>
          </div>
          {isApiKeyMethod(session) ? (
            <div className="ag-auth-input-row">
              <input
                type="password"
                className="ag-auth-input mono"
                value={apiKeyInput}
                disabled={submitting}
                autoComplete="off"
                spellCheck={false}
                placeholder={
                  probe.adapter === 'claude'
                    ? '输入 Anthropic API Key（sk-ant-...）'
                    : probe.adapter === 'codex'
                      ? '输入 OpenAI API Key（sk-...）'
                      : '输入 API Key'
                }
                onChange={(e) => setApiKeyInput(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === 'Enter' && apiKeyInput.trim()) {
                    e.preventDefault();
                    void submitApiKey();
                  }
                }}
              />
              <button
                type="button"
                className="btn pri sm"
                disabled={submitting || !apiKeyInput.trim()}
                onClick={() => void submitApiKey()}
              >
                {submitting ? '验证中…' : '验证并登录'}
              </button>
            </div>
          ) : (
            <div className="ag-auth-input-row">
              <input
                type="text"
                className="ag-auth-input mono"
                value={codeInput}
                disabled={submitting}
                autoComplete="off"
                spellCheck={false}
                placeholder="粘贴授权码或回调 URL"
                onChange={(e) => setCodeInput(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === 'Enter' && codeInput.trim()) {
                    e.preventDefault();
                    void submitCode();
                  }
                }}
              />
              <button
                type="button"
                className="btn pri sm"
                disabled={submitting || !codeInput.trim()}
                onClick={() => void submitCode()}
              >
                {submitting ? '提交中…' : '提交'}
              </button>
            </div>
          )}
          {localError && <div className="bad-t" style={{ fontSize: 11.5 }}>{localError}</div>}
        </>
      ) : session.status === 'authenticated' ? (
        <div className="ag-auth-top">
          <span className="ag-auth-wait ok-t">
            <Check size={13} strokeWidth={2.2} />
            <span>{session.message || '已完成登录，Agent 已就绪'}</span>
          </span>
          <button type="button" className="btn ghost sm" onClick={() => void onCancel()}>
            完成
          </button>
        </div>
      ) : (
        <div className="ag-auth-top">
          <span className={session.status === 'error' ? 'bad-t' : 'muted'} style={{ fontSize: 12 }}>
            {session.error || session.message || (session.status === 'cancelled' ? '已取消登录' : '登录未完成')}
          </span>
          <div style={{ display: 'inline-flex', gap: 6 }}>
            <button type="button" className="btn ghost sm" onClick={() => void onCancel()}>
              关闭
            </button>
            <button
              type="button"
              className="btn pri sm"
              disabled={machine.status !== 'online' || starting}
              onClick={() => void onStart()}
            >
              重试
            </button>
          </div>
        </div>
      )}

      {syncWarning && !sessionExpiredError && !isTerminal && sessionId && (
        <div className="ag-auth-sync-warn">
          <span className="muted">{syncWarning}</span>
          <div style={{ display: 'inline-flex', gap: 6 }}>
            <button
              type="button"
              className="btn ghost sm"
              disabled={syncingStatus || machine.status !== 'online'}
              onClick={() => void refreshSessionStatus(sessionId)}
            >
              <RefreshCw size={11} strokeWidth={1.7} className={syncingStatus ? 'spin-ico' : ''} />
              <span>刷新状态</span>
            </button>
            <button
              type="button"
              className="btn ghost sm"
              disabled={starting || machine.status !== 'online'}
              onClick={() => void onStart()}
            >
              重新登录
            </button>
          </div>
        </div>
      )}

      {!legacyFallback && session?.status !== 'authenticated' && (
        <div className="ag-auth-foot">
          <span>授权完成后自动就绪，凭据仅保存于目标设备</span>
          <button
            type="button"
            className="ag-auth-cli-fallback"
            title="复制终端登录命令作为兜底"
            onClick={() => void copyText(loginCommandFor(probe.adapter), '登录命令')}
          >
            <Terminal size={11} strokeWidth={1.7} />
            <span>终端命令 · {loginCommandFor(probe.adapter)}</span>
          </button>
        </div>
      )}
    </div>
  );
}

interface AgentRowProps {
  machine: MachineView;
  probe: AgentProbe;
  canControl: boolean;
  supportsInAppAuth: boolean;
  showAdvanced?: boolean;
  onRefreshDone: () => void;
}

function AgentRow({
  machine,
  probe,
  canControl,
  supportsInAppAuth,
  showAdvanced,
  onRefreshDone,
}: AgentRowProps) {
  const [busy, setBusy] = useState<'test' | 'install' | 'save' | null>(null);
  const [expanded, setExpanded] = useState(false);
  const [authOpen, setAuthOpen] = useState(false);
  const [authStarting, setAuthStarting] = useState(false);
  const [authLegacyFallback, setAuthLegacyFallback] = useState(false);
  // Strictly owned sessionId initiated by THIS component instance via startAgentAuth.
  const [ownedSessionId, setOwnedSessionId] = useState<string | null>(null);
  const [binDraft, setBinDraft] = useState(probe.bridgeBin ?? '');
  const [modelDraft, setModelDraft] = useState(probe.defaultModel ?? '');
  const [workersDraft, setWorkersDraft] = useState(probe.maxLiveWorkers ? String(probe.maxLiveWorkers) : '');

  const authStoreKey = ownedSessionId
    ? agentAuthSessionKey(machine.machineId, probe.adapter, ownedSessionId)
    : '';
  const authSession = useWorkbenchStore((s) =>
    authStoreKey ? (s.agentAuthSessionsById[authStoreKey] ?? null) : null,
  );
  const applyAgentAuthSession = useWorkbenchStore((s) => s.applyAgentAuthSession);
  const clearAgentAuthSession = useWorkbenchStore((s) => s.clearAgentAuthSession);

  // Ownership & concurrency guards: prevent cross-client cancel, late-start leaks, and stale session clobber.
  const mountedRef = useRef(true);
  const opSeqRef = useRef(0);
  const machineIdRef = useRef(machine.machineId);
  machineIdRef.current = machine.machineId;
  const adapterRef = useRef(probe.adapter);
  adapterRef.current = probe.adapter;
  const ownedSessionIdRef = useRef<string | null>(null);
  ownedSessionIdRef.current = ownedSessionId;
  const authSessionRef = useRef<AgentAuthSessionView | null>(null);
  authSessionRef.current = authSession;

  const online = machine.status === 'online';
  const locked = new Set(probe.lockedFields ?? []);
  const name = agentDisplayName(probe.adapter);

  // On unmount, invalidate any in-flight start op and cancel ONLY this instance's owned non-terminal session.
  useEffect(() => {
    mountedRef.current = true;
    const mid = machine.machineId;
    const adp = probe.adapter;
    return () => {
      mountedRef.current = false;
      opSeqRef.current += 1;
      const ownedId = ownedSessionIdRef.current;
      const ownedSess = authSessionRef.current;
      if (ownedId) {
        if (!ownedSess || !isAgentAuthTerminal(ownedSess.status)) {
          void api.cancelAgentAuth(mid, adp, ownedId).catch(() => {});
        }
        useWorkbenchStore.getState().clearAgentAuthSession(mid, adp, ownedId);
      }
    };
  }, [machine.machineId, probe.adapter]);

  // Smoothly converge card to ready when our owned auth session succeeds
  useEffect(() => {
    if (!authOpen || !ownedSessionId || authSession?.status !== 'authenticated') return;
    onRefreshDone();
    const targetId = ownedSessionId;
    const timer = window.setTimeout(() => {
      if (!mountedRef.current || ownedSessionIdRef.current !== targetId) return;
      setAuthOpen(false);
      setOwnedSessionId(null);
      clearAgentAuthSession(machine.machineId, probe.adapter, targetId);
    }, 1400);
    return () => window.clearTimeout(timer);
  }, [authOpen, ownedSessionId, authSession?.status, machine.machineId, probe.adapter, clearAgentAuthSession, onRefreshDone]);

  // Auto-close auth card if probe transitions directly to ready
  useEffect(() => {
    if (probe.state === 'ready' && authOpen && authSession?.status !== 'authenticated') {
      const targetId = ownedSessionIdRef.current;
      opSeqRef.current += 1;
      setAuthOpen(false);
      setAuthStarting(false);
      setOwnedSessionId(null);
      if (targetId) {
        clearAgentAuthSession(machine.machineId, probe.adapter, targetId);
      }
    }
  }, [probe.state, authOpen, authSession?.status, machine.machineId, probe.adapter, clearAgentAuthSession]);

  const startAuthFlow = useCallback(
    async (methodId?: string) => {
      if (!mountedRef.current) return;
      const myOp = ++opSeqRef.current;
      const prevOwnedId = ownedSessionIdRef.current;
      const prevOwnedSess = authSessionRef.current;
      // Clear previous owned session cleanly before starting a new one.
      setOwnedSessionId(null);
      ownedSessionIdRef.current = null;
      if (prevOwnedId) {
        if (!prevOwnedSess || !isAgentAuthTerminal(prevOwnedSess.status)) {
          void api.cancelAgentAuth(machine.machineId, probe.adapter, prevOwnedId).catch(() => {});
        }
        clearAgentAuthSession(machine.machineId, probe.adapter, prevOwnedId);
      }

      setAuthOpen(true);
      setAuthLegacyFallback(false);
      if (!supportsInAppAuth) {
        setAuthStarting(false);
        setAuthLegacyFallback(true);
        return;
      }

      setAuthStarting(true);
      try {
        const res = await api.startAgentAuth(machine.machineId, probe.adapter, methodId ? { methodId } : {});
        // If component unmounted, collapsed, cancelled, or started another flow while RPC was in-flight:
        // cancel the late-arriving session on the backend and discard it so no orphan session leaks!
        if (!mountedRef.current || opSeqRef.current !== myOp) {
          if (res.session?.sessionId && !isAgentAuthTerminal(res.session.status)) {
            void api.cancelAgentAuth(machine.machineId, probe.adapter, res.session.sessionId).catch(() => {});
          }
          return;
        }
        setOwnedSessionId(res.session.sessionId);
        ownedSessionIdRef.current = res.session.sessionId;
        applyAgentAuthSession(res.session);
      } catch (e) {
        if (!mountedRef.current || opSeqRef.current !== myOp) return;
        if (e instanceof ApiError && (e.status === 501 || e.code === 'ERR_CAPABILITY_UNSUPPORTED')) {
          setAuthLegacyFallback(true);
        } else {
          toast(errMsg(e), 'err');
          setAuthOpen(false);
        }
      } finally {
        if (mountedRef.current && opSeqRef.current === myOp) {
          setAuthStarting(false);
        }
      }
    },
    [supportsInAppAuth, machine.machineId, probe.adapter, applyAgentAuthSession, clearAgentAuthSession],
  );

  const cancelAuthFlow = useCallback(async () => {
    opSeqRef.current += 1;
    const ownedId = ownedSessionIdRef.current;
    const ownedSess = authSessionRef.current;
    setAuthOpen(false);
    setAuthStarting(false);
    setAuthLegacyFallback(false);
    setOwnedSessionId(null);
    ownedSessionIdRef.current = null;
    if (ownedId) {
      if (!ownedSess || !isAgentAuthTerminal(ownedSess.status)) {
        try {
          await api.cancelAgentAuth(machine.machineId, probe.adapter, ownedId);
        } catch {
          // ignore cancel failure
        }
      }
      clearAgentAuthSession(machine.machineId, probe.adapter, ownedId);
    }
  }, [machine.machineId, probe.adapter, clearAgentAuthSession]);

  const runTest = async () => {
    setBusy('test');
    try {
      const res = await api.testMachineAgent(machine.machineId, probe.adapter);
      if (res.probe?.lastTest?.ok) {
        toast(`${name} 连通正常`);
      } else {
        toast(res.probe?.detail || `${name} 连通性检查未通过`, 'err');
      }
      onRefreshDone();
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setBusy(null);
    }
  };

  const runInstall = async () => {
    const installOpSeq = opSeqRef.current;
    const installMachineId = machine.machineId;
    const installAdapter = probe.adapter;
    setBusy('install');
    try {
      const res = await api.installMachineAgent(installMachineId, installAdapter);
      onRefreshDone();
      if (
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
        toast(`${name} 已安装至 Orbit 私有目录，请完成登录`);
        await startAuthFlow();
      } else if (!mountedRef.current || machineIdRef.current !== installMachineId) {
        return;
      } else if (res.probe?.state === 'ready') {
        toast(`${name} 已隔离安装并就绪`);
      } else {
        toast(`${name} 安装已完成`);
      }
    } catch (e) {
      if (mountedRef.current) toast(errMsg(e), 'err');
    } finally {
      if (mountedRef.current) setBusy(null);
    }
  };

  const toggleEnabled = async (next: boolean) => {
    setBusy('save');
    try {
      await api.updateMachineAgent(machine.machineId, probe.adapter, { enabled: next });
      toast(`${name} 已${next ? '启用' : '停用'}`);
      onRefreshDone();
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setBusy(null);
    }
  };

  const saveAdvanced = async () => {
    setBusy('save');
    try {
      const req: { bin?: string; defaultModel?: string; maxLiveWorkers?: number } = {
        defaultModel: modelDraft.trim(),
      };
      if (!locked.has('bin')) {
        req.bin = binDraft.trim();
      }
      if (!locked.has('maxLiveWorkers')) {
        const w = Number(workersDraft.trim());
        req.maxLiveWorkers = Number.isFinite(w) && w > 0 ? Math.round(w) : 0;
      }
      await api.updateMachineAgent(machine.machineId, probe.adapter, req);
      toast(`已保存 ${name} 配置`);
      onRefreshDone();
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setBusy(null);
    }
  };

  const isInstalling = busy === 'install' || probe.state === 'installing';
  const canSingleStepInstall = probe.state === 'not_installed' || probe.state === 'missing_bridge';

  let statusNote = '';
  let noteTone = '';
  if (isInstalling) {
    statusNote = '隔离安装至 Orbit 私有目录…';
  } else if (busy === 'test' || probe.state === 'checking') {
    statusNote = '验证连通性中…';
  } else if (probe.state === 'ready') {
    const modelCnt = probe.models?.length ?? 0;
    const parts = [probe.bridgeVersion ? `v${probe.bridgeVersion.replace(/^v/i, '')}` : '已就绪'];
    if (modelCnt > 0) parts.push(`${modelCnt} 个模型`);
    statusNote = parts.join(' · ');
  } else if (probe.state === 'needs_login') {
    statusNote = '已安装，未登录';
    noteTone = 'is-warn';
  } else if (probe.state === 'missing_bridge') {
    statusNote = probe.hintCode === 'missing_npm' ? '需先安装 Node.js / npm' : '缺少适配器';
  } else if (probe.state === 'disabled') {
    statusNote = '已停用';
  } else if (probe.state === 'error') {
    statusNote = probe.detail || '检查未通过';
    noteTone = 'bad-t';
  } else {
    statusNote = '未安装';
  }

  return (
    <div className={`ag-row ${probe.state === 'disabled' ? 'is-off' : ''}`}>
      <div className="ag-main">
        <div className="ag-left">
          {showAdvanced ? (
            <button
              type="button"
              className="ag-expand"
              onClick={() => setExpanded((v) => !v)}
              aria-label={`展开 ${name} 配置`}
            >
              {expanded ? <ChevronDown size={13} strokeWidth={1.7} /> : <ChevronRight size={13} strokeWidth={1.7} />}
            </button>
          ) : null}
          <span className="ag-name">{name}</span>
          {statusNote && (
            <span
              className={`ag-note ${probe.state === 'ready' ? 'mono' : ''} ell ${noteTone}`}
              title={probe.detail || statusNote}
            >
              {statusNote}
            </span>
          )}
        </div>

        <div className="ag-right">
          {isInstalling ? (
            <button type="button" className="btn ghost sm" disabled>
              安装中…
            </button>
          ) : canSingleStepInstall ? (
            <button
              type="button"
              className="btn ghost sm"
              disabled={!online || !canControl || busy !== null}
              title={!online ? '设备离线' : '隔离安装至 Orbit 私有目录，不影响系统原 CLI'}
              onClick={() => void runInstall()}
            >
              一键安装
            </button>
          ) : probe.state === 'needs_login' ? (
            authOpen ? (
              <button type="button" className="btn ghost sm" onClick={() => void cancelAuthFlow()}>
                收起
              </button>
            ) : (
              <button
                type="button"
                className="btn ghost sm"
                disabled={!online || busy !== null}
                title={!online ? '设备离线' : '在 Orbit 内直接完成登录授权'}
                onClick={() => void startAuthFlow()}
              >
                登录
              </button>
            )
          ) : probe.state === 'ready' && !showAdvanced && (online ? canControl : true) ? (
            <button
              type="button"
              className="btn ghost sm"
              disabled={!online || !canControl || busy !== null}
              title={!online ? '设备离线' : '验证连通性'}
              onClick={() => void runTest()}
            >
              {busy === 'test' ? '验证中…' : '验证连通性'}
            </button>
          ) : probe.state === 'error' && (online ? canControl : true) ? (
            <button
              type="button"
              className="btn ghost sm"
              disabled={!online || !canControl || busy !== null}
              title={!online ? '设备离线' : '重试检测'}
              onClick={() => void runTest()}
            >
              {busy === 'test' ? '检查中…' : '重试'}
            </button>
          ) : null}

          <span className="ag-mark" title={statusNote || probe.state}>
            {probe.state === 'ready' ? (
              <Check size={14} strokeWidth={2.2} className="ok-t" />
            ) : probe.state === 'error' ? (
              <XCircle size={13.5} strokeWidth={2} className="bad-t" />
            ) : null}
          </span>
        </div>
      </div>

      {authOpen && (probe.state === 'needs_login' || authSession?.status === 'authenticated') && (
        <AgentAuthCard
          machine={machine}
          probe={probe}
          session={authSession}
          legacyFallback={authLegacyFallback}
          starting={authStarting}
          onStart={startAuthFlow}
          onCancel={cancelAuthFlow}
          onRefreshDone={onRefreshDone}
        />
      )}

      {showAdvanced && expanded && (
        <div className="ag-adv">
          <div className="ag-adv-row">
            <span className="ag-adv-lbl">启用</span>
            <label className="chk">
              <input
                type="checkbox"
                checked={probe.enabled}
                disabled={busy !== null}
                onChange={(e) => void toggleEnabled(e.target.checked)}
              />
              <span>{probe.enabled ? '允许调度到这台设备' : '已停用'}</span>
            </label>
          </div>
          <div className="ag-adv-row">
            <span className="ag-adv-lbl">
              可执行路径
              {locked.has('bin') && (
                <span className="ag-lock" title="在配置文件中设定">
                  <Lock size={11} />
                </span>
              )}
            </span>
            <input
              className="field mono"
              value={binDraft}
              disabled={locked.has('bin') || busy !== null}
              placeholder="自动探测"
              onChange={(e) => setBinDraft(e.target.value)}
            />
          </div>
          <div className="ag-adv-row">
            <span className="ag-adv-lbl">默认模型</span>
            <input
              className="field"
              value={modelDraft}
              disabled={busy !== null}
              placeholder="跟随系统默认"
              onChange={(e) => setModelDraft(e.target.value)}
            />
          </div>
          <div className="ag-adv-row">
            <span className="ag-adv-lbl">
              并发上限
              {locked.has('maxLiveWorkers') && (
                <span className="ag-lock" title="在配置文件中设定">
                  <Lock size={11} />
                </span>
              )}
            </span>
            <input
              className="field mono"
              style={{ maxWidth: 96 }}
              value={workersDraft}
              disabled={locked.has('maxLiveWorkers') || busy !== null}
              placeholder="4"
              onChange={(e) => setWorkersDraft(e.target.value)}
            />
          </div>
          <div className="ag-adv-foot">
            {(online ? canControl : true) && (
              <button
                type="button"
                className="btn ghost sm"
                disabled={!online || !canControl || busy !== null}
                title={!online ? '设备离线' : '验证连通性'}
                onClick={() => void runTest()}
              >
                {busy === 'test' ? '检查中…' : !online ? '验证连通性（离线）' : '验证连通性'}
              </button>
            )}
            <button type="button" className="btn pri sm" disabled={busy !== null} onClick={() => void saveAdvanced()}>
              保存
            </button>
          </div>
        </div>
      )}
    </div>
  );
}

export function AgentList({
  machine,
  showAdvanced = false,
}: {
  machine: MachineView;
  showAdvanced?: boolean;
}) {
  const qc = useQueryClient();
  const [probing, setProbing] = useState(false);

  const caps = machine.runnerCapabilities ?? [];
  const canControl = caps.includes('agents.v1');
  const supportsInAppAuth = caps.includes('agent_auth.v1');
  const online = machine.status === 'online';
  const agents = machine.agents ?? [];

  const refresh = useCallback(() => {
    void qc.invalidateQueries({ queryKey: ['bootstrap'] });
    void qc.invalidateQueries({ queryKey: ['machines'] });
  }, [qc]);

  const runProbeAll = async () => {
    setProbing(true);
    try {
      await api.probeMachineAgents(machine.machineId);
      refresh();
      toast('已刷新 Agent 状态');
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setProbing(false);
    }
  };

  return (
    <div className="ag-block">
      <div className="ag-block-hd">
        <div className="ag-block-title-wrap">
          <span className="ag-block-lbl">Agent</span>
          <span className="ag-sub-note">隔离安装在 Orbit 私有目录，不影响原 CLI</span>
        </div>
        <div className="ag-block-acts">
          {!online && <span className="ag-offline-hint">设备离线</span>}
          {(online ? canControl : true) && (
            <button
              type="button"
              className="ib"
              title={!online ? '设备离线' : '刷新 Agent 状态'}
              aria-label={!online ? '设备离线，无法刷新 Agent 状态' : '刷新 Agent 状态'}
              disabled={!online || !canControl || probing}
              onClick={() => void runProbeAll()}
            >
              <RefreshCw size={12.5} strokeWidth={1.7} className={probing ? 'spin-ico' : ''} />
            </button>
          )}
        </div>
      </div>
      <div className="ag-list">
        {agents.map((probe) => (
          <AgentRow
            key={probe.adapter}
            machine={machine}
            probe={probe}
            canControl={canControl}
            supportsInAppAuth={supportsInAppAuth}
            showAdvanced={showAdvanced}
            onRefreshDone={refresh}
          />
        ))}
      </div>
    </div>
  );
}
