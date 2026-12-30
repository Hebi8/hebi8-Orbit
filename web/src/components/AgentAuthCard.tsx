import { useCallback, useEffect, useRef, useState } from 'react';
import {
  ArrowUpRight,
  Check,
  Copy,
  RefreshCw,
  Terminal,
} from 'lucide-react';
import type {
  AgentAuthMethod,
  AgentAuthSessionView,
  AgentProbe,
  MachineView,
  SessionAdapter,
} from '../generated/protocol';
import { ApiError, api, errMsg } from '../lib/api';
import {
  agentAuthSessionKey,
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
      return 'agy acp --login';
    default:
      return `${adapter} login`;
  }
}

function apiKeyPlaceholderFor(adapter: string): string {
  switch (adapter) {
    case 'agy':
      return '输入 Gemini API Key';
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

/** Copies sensitive one-time device codes or OAuth links without ever leaking raw values into global toasts on failure. */
async function copySensitiveValue(val: string, label: string) {
  try {
    await navigator.clipboard.writeText(val);
    toast(`已复制${label}`);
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

  // Local ephemeral secret/code/form input states — NEVER persisted to localStorage or drafts.
  const [codeInput, setCodeInput] = useState('');
  const [apiKeyInput, setApiKeyInput] = useState('');
  const [formValues, setFormValues] = useState<Record<string, string>>({});
  const [submitting, setSubmitting] = useState(false);
  const [testingFallback, setTestingFallback] = useState(false);
  const [syncingStatus, setSyncingStatus] = useState(false);
  const [localError, setLocalError] = useState('');
  const [sessionExpiredError, setSessionExpiredError] = useState('');
  const [syncWarning, setSyncWarning] = useState('');
  const [startingSlow, setStartingSlow] = useState(false);
  const [retrySeq, setRetrySeq] = useState(0);
  const [nowMs, setNowMs] = useState(() => Date.now());

  const sessionId = session?.sessionId ?? '';
  const sessionStatus = session?.status ?? null;
  const sessionExpiresSec = session?.expiresInSeconds ?? 0;
  const sessionUpdatedAt = session?.updatedAt ?? 0;
  const isTerminal = sessionStatus ? isAgentAuthTerminal(sessionStatus) : false;
  const isTerminalRequired = session?.errorCode === 'auth_terminal_required';
  const formFields = session?.form?.fields ?? [];
  const formStructKey = formFields.length > 0
    ? `${sessionId}::${session?.form?.title ?? ''}::${formFields
        .map((f) => `${f.id}:${f.type}:${f.defaultValue ?? ''}:${(f.options ?? []).map((o) => o.value).join(',')}`)
        .join('|')}`
    : '';
  const safeAuthUrl =
    session && isSafeAuthAuthorizationUrl(session.authorizationUrl) ? session.authorizationUrl!.trim() : '';
  const hasOAuthBlock = Boolean(session && !isTerminal && (safeAuthUrl || session.userCode));
  const hasForm = Boolean(session && !isTerminal && formFields.length > 0);
  const isStartingWithoutUI =
    !legacyFallback &&
    !sessionExpiredError &&
    !hasOAuthBlock &&
    !hasForm &&
    (starting || !session || session.status === 'starting');

  const activeSessionIdRef = useRef(sessionId);
  activeSessionIdRef.current = sessionId;
  const syncInFlightSessionRef = useRef<string | null>(null);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      syncInFlightSessionRef.current = null;
      setCodeInput('');
      setApiKeyInput('');
      setFormValues({});
    };
  }, []);

  useEffect(() => {
    syncInFlightSessionRef.current = null;
    setSubmitting(false);
    setSyncingStatus(false);
    setCodeInput('');
    setApiKeyInput('');
    setLocalError('');
    setSessionExpiredError('');
    setSyncWarning('');
  }, [sessionId]);

  useEffect(() => {
    setStartingSlow(false);
    if (!isStartingWithoutUI) return;
    const timer = window.setTimeout(() => {
      if (mountedRef.current) setStartingSlow(true);
    }, 12_000);
    return () => window.clearTimeout(timer);
  }, [isStartingWithoutUI, sessionId, retrySeq]);

  useEffect(() => {
    if (!formStructKey) {
      setFormValues({});
      return;
    }
    const next: Record<string, string> = {};
    for (const field of formFields) {
      if (field.type === 'select') {
        next[field.id] = field.defaultValue || field.options?.[0]?.value || '';
      } else {
        next[field.id] = field.defaultValue || '';
      }
    }
    setFormValues(next);
    // formFields structure is fully encoded in formStructKey.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [formStructKey]);

  const refreshSessionStatus = useCallback(
    async (targetSessionId: string) => {
      if (!targetSessionId || syncInFlightSessionRef.current === targetSessionId) return;
      syncInFlightSessionRef.current = targetSessionId;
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
        if (syncInFlightSessionRef.current === targetSessionId) {
          syncInFlightSessionRef.current = null;
        }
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

  const pollIntervalMs =
    !sessionId || isTerminal || sessionExpiredError
      ? null
      : sessionStatus === 'starting'
        ? 2000
        : sessionStatus === 'authorization'
          ? 4000
          : wsStatus !== 'live'
            ? 3000
            : null;

  useEffect(() => {
    if (!sessionId || pollIntervalMs === null) return;
    const timer = window.setInterval(() => {
      void refreshSessionStatus(sessionId);
    }, pollIntervalMs);
    return () => {
      window.clearInterval(timer);
    };
  }, [sessionId, pollIntervalMs, refreshSessionStatus]);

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

  const submitForm = async () => {
    if (!session || formFields.length === 0 || submitting) return;
    const content: Record<string, string> = {};
    for (const field of formFields) {
      const raw = formValues[field.id] ?? '';
      const val = field.type === 'select' ? raw : raw.trim();
      if (field.required && !val) return;
      content[field.id] = val;
    }
    const targetId = session.sessionId;
    setSubmitting(true);
    setLocalError('');
    setFormValues((prev) => {
      const cleaned: Record<string, string> = {};
      for (const field of formFields) {
        cleaned[field.id] = field.type === 'select' ? (prev[field.id] ?? '') : '';
      }
      return cleaned;
    });
    try {
      const res = await api.submitAgentAuthInput(machine.machineId, probe.adapter, targetId, {
        content,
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

  const isFormValid = formFields.every((field) => {
    if (!field.required) return true;
    const raw = formValues[field.id] ?? '';
    return field.type === 'select' ? raw.length > 0 : raw.trim().length > 0;
  });

  const renderOAuthBlock = () => {
    if (!hasOAuthBlock || !session) return null;
    return (
      <div className="ag-auth-oauth-row">
        {safeAuthUrl && (
          <>
            <a
              className="btn pri sm"
              href={safeAuthUrl}
              target="_blank"
              rel="noopener noreferrer"
            >
              <span>在浏览器打开授权</span>
              <ArrowUpRight size={12} strokeWidth={1.8} />
            </a>
            <button
              type="button"
              className="btn ghost sm"
              title="复制授权链接"
              aria-label="复制授权链接"
              onClick={() => void copySensitiveValue(safeAuthUrl, '授权链接')}
            >
              <Copy size={11.5} strokeWidth={1.7} /> 复制链接
            </button>
          </>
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
              onClick={() => void copySensitiveValue(session.userCode!, '设备码')}
            >
              <Copy size={11} strokeWidth={1.7} />
            </button>
          </span>
        )}
      </div>
    );
  };

  const renderStructuredForm = () => {
    if (!hasForm || !session?.form) return null;
    return (
      <form
        className="ag-auth-form"
        onSubmit={(e) => {
          e.preventDefault();
          void submitForm();
        }}
      >
        {session.form.title && session.form.title !== (session.message || '') && (
          <div className="ag-auth-form-title">{session.form.title}</div>
        )}
        {session.form.description && (
          <div className="ag-auth-desc">{session.form.description}</div>
        )}
        <div className="ag-auth-form-fields">
          {formFields.map((field) => {
            const fieldDomId = `ag-auth-f-${sessionId}-${field.id}`;
            const val = formValues[field.id] ?? '';
            return (
              <div className="ag-auth-field" key={field.id}>
                <label className="ag-auth-field-lbl" htmlFor={fieldDomId}>
                  <span>{field.label}</span>
                  {field.required && <span className="ag-auth-req" aria-hidden="true">*</span>}
                </label>
                {field.description && (
                  <div className="ag-auth-field-desc">{field.description}</div>
                )}
                {field.type === 'select' ? (
                  <select
                    id={fieldDomId}
                    className="ag-auth-select"
                    aria-label={field.label}
                    required={field.required}
                    disabled={submitting}
                    value={val}
                    onChange={(e) =>
                      setFormValues((prev) => ({ ...prev, [field.id]: e.target.value }))
                    }
                  >
                    {(field.options ?? []).map((opt) => (
                      <option key={opt.value} value={opt.value}>
                        {opt.label}
                      </option>
                    ))}
                  </select>
                ) : (
                  <input
                    id={fieldDomId}
                    type={field.type === 'secret' ? 'password' : 'text'}
                    className="ag-auth-input mono"
                    aria-label={field.label}
                    required={field.required}
                    disabled={submitting}
                    autoComplete="off"
                    spellCheck={false}
                    value={val}
                    placeholder={
                      field.type === 'secret'
                        ? '输入凭据（不回显）'
                        : field.description || `输入 ${field.label}`
                    }
                    onChange={(e) =>
                      setFormValues((prev) => ({ ...prev, [field.id]: e.target.value }))
                    }
                  />
                )}
              </div>
            );
          })}
        </div>
        <div className="ag-auth-form-foot">
          <button
            type="submit"
            className="btn pri sm"
            disabled={submitting || !isFormValid}
          >
            {submitting ? '提交中…' : '提交'}
          </button>
        </div>
      </form>
    );
  };

  const toneClass = sessionExpiredError
    ? 'is-bad'
    : session?.status === 'authenticated'
      ? 'is-ok'
      : session?.status === 'error' && !isTerminalRequired
        ? 'is-bad'
        : session?.status === 'cancelled'
          ? 'is-muted'
          : '';

  return (
    <div className={`ag-auth-card ${toneClass}`}>
      {legacyFallback ? (
        <>
          <div className="ag-auth-top">
            <span className="ag-auth-title">当前机器上的 Runner 版本较旧，暂不支持网页端直接登录</span>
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
        <>
          <div className="ag-auth-top">
            <span className="ag-auth-wait">
              <StatusMark mark="running" />
              <span>{session?.message || '正在获取登录授权信息…'}</span>
            </span>
            <button type="button" className="btn ghost sm" onClick={() => void onCancel()}>
              取消
            </button>
          </div>
          {startingSlow && (
            <div className="ag-auth-slow-escape">
              <div className="ag-auth-desc">等待授权信息时间较长，可直接重试或复制终端备用命令登录。</div>
              <div className="ag-auth-oauth-row">
                <button
                  type="button"
                  className="btn pri sm"
                  disabled={machine.status !== 'online'}
                  onClick={() => {
                    setRetrySeq((n) => n + 1);
                    void onStart();
                  }}
                >
                  重试
                </button>
                <button
                  type="button"
                  className="btn ghost sm"
                  onClick={() => void copyText(loginCommandFor(probe.adapter), '登录命令')}
                >
                  <Copy size={11.5} strokeWidth={1.7} /> 复制终端备用命令
                </button>
              </div>
            </div>
          )}
        </>
      ) : session.status === 'auth_methods' ? (
        <div className="ag-auth-top">
          <span className="ag-auth-title">{session.message || '选择登录方式'}</span>
          <button type="button" className="btn ghost sm" disabled={submitting} onClick={() => void onCancel()}>
            取消
          </button>
        </div>
      ) : session.status === 'authorization' ? (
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
      ) : session.status === 'input_required' ? (
        <div className="ag-auth-top">
          <span className="ag-auth-title">
            {session.message || session.form?.title || (isApiKeyMethod(session) ? '输入 API Key' : '输入授权码')}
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
      ) : isTerminalRequired ? (
        <>
          <div className="ag-auth-top">
            <span className="ag-auth-title">
              通过环境变量或终端完成 {agentDisplayName(probe.adapter)} 配置
            </span>
            <button type="button" className="btn ghost sm" onClick={() => void onCancel()}>
              关闭
            </button>
          </div>
          <div className="ag-auth-desc">
            可直接在下方「环境变量」配置对应 Provider API Key 或本地端点（如{' '}
            {probe.adapter === 'pi' ? (
              <>
                <code className="mono">MINIMAX_CN_API_KEY</code>、
                <code className="mono">MINIMAX_API_KEY</code>、
                <code className="mono">ANTHROPIC_API_KEY</code>、
                <code className="mono">OPENAI_API_KEY</code>、
                <code className="mono">GEMINI_API_KEY</code>
              </>
            ) : (
              <>
                <code className="mono">ANTHROPIC_API_KEY</code>、
                <code className="mono">OPENAI_API_KEY</code>、
                <code className="mono">GEMINI_API_KEY</code>、
                <code className="mono">OLLAMA_HOST</code>
              </>
            )}
            ）后保存；也可复制终端命令在目标机器完成后点击「重新检测」。
          </div>
          <div className="ag-auth-oauth-row">
            <button
              type="button"
              className="btn ghost sm"
              onClick={() => void copyText(loginCommandFor(probe.adapter), '登录命令')}
            >
              <Copy size={11.5} strokeWidth={1.7} /> 复制终端命令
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

      {!legacyFallback && !sessionExpiredError && renderOAuthBlock()}

      {!legacyFallback && !sessionExpiredError && !starting && session && !isTerminal && (
        <>
          {session.status === 'auth_methods' && (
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
          )}

          {renderStructuredForm()}

          {!hasForm && session.status === 'authorization' && session.acceptsCode && (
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

          {!hasForm && session.status === 'input_required' && (
            isApiKeyMethod(session) ? (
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
            )
          )}

          {localError && <div className="bad-t" style={{ fontSize: 11.5 }}>{localError}</div>}
        </>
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

      {!legacyFallback && !isTerminalRequired && session?.status !== 'authenticated' && (
        <div className="ag-auth-foot">
          <span>
            {probe.adapter === 'claude'
              ? '授权完成后自动就绪，凭据仅保存于目标设备（也可在下方「环境变量」配置 ANTHROPIC_API_KEY）'
              : '授权完成后自动就绪，凭据仅保存于目标设备'}
          </span>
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

/** Shared inline ACP auth lifecycle hook with `ready`-state re-login preservation and unmount cancellation. */
export function useAgentAuthFlow(params: {
  isGlobal: boolean;
  machine?: MachineView;
  adapter: SessionAdapter;
  probe?: AgentProbe;
  supportsInAppAuth: boolean;
  onRefreshDone: () => void;
}) {
  const { isGlobal, machine, adapter, probe, supportsInAppAuth, onRefreshDone } = params;
  const [authOpen, setAuthOpen] = useState(false);
  const [authStarting, setAuthStarting] = useState(false);
  const [authLegacyFallback, setAuthLegacyFallback] = useState(false);
  const [ownedSessionId, setOwnedSessionId] = useState<string | null>(null);

  const authStoreKey =
    !isGlobal && machine && ownedSessionId
      ? agentAuthSessionKey(machine.machineId, adapter, ownedSessionId)
      : '';
  const authSession = useWorkbenchStore((s) =>
    authStoreKey ? (s.agentAuthSessionsById[authStoreKey] ?? null) : null,
  );
  const applyAgentAuthSession = useWorkbenchStore((s) => s.applyAgentAuthSession);
  const clearAgentAuthSession = useWorkbenchStore((s) => s.clearAgentAuthSession);

  const mountedRef = useRef(true);
  const opSeqRef = useRef(0);
  const ownedSessionIdRef = useRef<string | null>(null);
  ownedSessionIdRef.current = ownedSessionId;
  const authSessionRef = useRef<AgentAuthSessionView | null>(null);
  authSessionRef.current = authSession;
  const prevProbeStateRef = useRef(probe?.state);

  useEffect(() => {
    mountedRef.current = true;
    const mid = machine?.machineId ?? '';
    const adp = adapter;
    return () => {
      mountedRef.current = false;
      opSeqRef.current += 1;
      const ownedId = ownedSessionIdRef.current;
      const ownedSess = authSessionRef.current;
      if (mid && ownedId) {
        if (!ownedSess || !isAgentAuthTerminal(ownedSess.status)) {
          void api.cancelAgentAuth(mid, adp, ownedId).catch(() => {});
        }
        useWorkbenchStore.getState().clearAgentAuthSession(mid, adp, ownedId);
      }
    };
  }, [machine?.machineId, adapter]);

  useEffect(() => {
    if (isGlobal || !machine || !authOpen || !ownedSessionId || authSession?.status !== 'authenticated') return;
    onRefreshDone();
    const targetId = ownedSessionId;
    const mid = machine.machineId;
    const timer = window.setTimeout(() => {
      if (!mountedRef.current || ownedSessionIdRef.current !== targetId) return;
      setAuthOpen(false);
      setOwnedSessionId(null);
      clearAgentAuthSession(mid, adapter, targetId);
    }, 1400);
    return () => window.clearTimeout(timer);
  }, [isGlobal, machine, authOpen, ownedSessionId, authSession?.status, adapter, clearAgentAuthSession, onRefreshDone]);

  useEffect(() => {
    const prevState = prevProbeStateRef.current;
    prevProbeStateRef.current = probe?.state;
    if (
      !isGlobal &&
      machine &&
      prevState === 'needs_login' &&
      probe?.state === 'ready' &&
      authOpen &&
      authSession?.status !== 'authenticated'
    ) {
      const targetId = ownedSessionIdRef.current;
      opSeqRef.current += 1;
      setAuthOpen(false);
      setAuthStarting(false);
      setOwnedSessionId(null);
      if (targetId) clearAgentAuthSession(machine.machineId, adapter, targetId);
    }
  }, [isGlobal, machine, probe?.state, authOpen, authSession?.status, adapter, clearAgentAuthSession]);

  const startAuthFlow = useCallback(
    async (methodId?: string) => {
      if (isGlobal || !machine || !mountedRef.current) return;
      const myOp = ++opSeqRef.current;
      const prevOwnedId = ownedSessionIdRef.current;
      const prevOwnedSess = authSessionRef.current;
      setOwnedSessionId(null);
      ownedSessionIdRef.current = null;
      if (prevOwnedId) {
        if (!prevOwnedSess || !isAgentAuthTerminal(prevOwnedSess.status)) {
          void api.cancelAgentAuth(machine.machineId, adapter, prevOwnedId).catch(() => {});
        }
        clearAgentAuthSession(machine.machineId, adapter, prevOwnedId);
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
        const res = await api.startAgentAuth(machine.machineId, adapter, methodId ? { methodId } : {});
        if (!mountedRef.current || opSeqRef.current !== myOp) {
          if (res.session?.sessionId && !isAgentAuthTerminal(res.session.status)) {
            void api.cancelAgentAuth(machine.machineId, adapter, res.session.sessionId).catch(() => {});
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
        if (mountedRef.current && opSeqRef.current === myOp) setAuthStarting(false);
      }
    },
    [isGlobal, machine, adapter, supportsInAppAuth, applyAgentAuthSession, clearAgentAuthSession],
  );

  const cancelAuthFlow = useCallback(async () => {
    if (isGlobal || !machine) return;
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
          await api.cancelAgentAuth(machine.machineId, adapter, ownedId);
        } catch {
          // ignore cancel failure
        }
      }
      clearAgentAuthSession(machine.machineId, adapter, ownedId);
    }
  }, [isGlobal, machine, adapter, clearAgentAuthSession]);

  return {
    authOpen,
    authStarting,
    authLegacyFallback,
    authSession,
    mountedRef,
    opSeqRef,
    startAuthFlow,
    cancelAuthFlow,
  };
}
