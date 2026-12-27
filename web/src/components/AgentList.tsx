import { useCallback, useEffect, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import {
  Check,
  ChevronDown,
  ChevronRight,
  Lock,
  RefreshCw,
  XCircle,
} from 'lucide-react';
import type { AgentAuthSessionView, AgentProbe, MachineView } from '../generated/protocol';
import { ApiError, api, errMsg } from '../lib/api';
import {
  agentAuthSessionKey,
  isAgentAuthTerminal,
  shouldAutoStartAuthAfterInstall,
} from '../lib/v41';
import { toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import { AgentAuthCard, agentDisplayName } from './AgentAuthCard';

export { agentDisplayName };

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
