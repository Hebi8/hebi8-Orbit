import { useCallback, useEffect, useRef, useState } from 'react';
import {
  ArrowUpRight,
  Check,
  Copy,
  RefreshCw,
  Terminal,
} from 'lucide-react';
import type { AgentAuthMethod, AgentAuthSessionView, AgentProbe, MachineView } from '../generated/protocol';
import { ApiError, api, errMsg } from '../lib/api';
import {
  isAgentAuthTerminal,
  isSafeAuthAuthorizationUrl,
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
    case 'opencode':
      return 'OpenCode';
    case 'pi':
      return 'Pi';
    default:
      return adapter;
  }
}

export function loginCommandFor(adapter: string): string {
  switch (adapter) {
    case 'claude':
      return 'claude';
    case 'codex':
      return 'codex login';
    case 'opencode':
      return 'opencode auth login';
    case 'pi':
      return 'pi-acp --terminal-login';
    case 'agy':
      return 'agy login';
    default:
      return `${adapter} login`;
  }
}

function apiKeyPlaceholderFor(adapter: string): string {
  switch (adapter) {
    case 'claude':
      return '输入 Anthropic API Key（sk-ant-...）';
    case 'codex':
      return '输入 OpenAI API Key（sk-...）';
    case 'opencode':
    case 'pi':
      return '输入对应 Provider API Key';
    default:
      return '输入 API Key';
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

export function AgentAuthCard({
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

  useEffect(() => {
    if (!sessionId || !sessionExpiresSec || isTerminal || sessionExpiredError) return;
    setNowMs(Date.now());
    const id = window.setInterval(() => setNowMs(Date.now()), 1000);
    return () => window.clearInterval(id);
  }, [sessionId, sessionExpiresSec, isTerminal, sessionExpiredError]);

  const prevReconnectRef = useRef(wsReconnectSeq);
  useEffect(() => {
    if (wsReconnectSeq === prevReconnectRef.current) return;
    prevReconnectRef.current = wsReconnectSeq;
    if (!sessionId || isTerminal || sessionExpiredError) return;
    void refreshSessionStatus(sessionId);
  }, [wsReconnectSeq, sessionId, isTerminal, sessionExpiredError, refreshSessionStatus]);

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
                placeholder={apiKeyPlaceholderFor(probe.adapter)}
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
