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
import type {
  AgentAuthSessionView,
  AgentProbe,
  MachineView,
  UpdateMachineAgentRequest,
} from '../generated/protocol';
import { isSingleTrackAdapter, validateAgentEnvKey } from '../lib/agentCaps';
import { ApiError, api, errMsg } from '../lib/api';
import {
  agentAuthSessionKey,
  isAgentAuthTerminal,
  shouldAutoStartAuthAfterInstall,
} from '../lib/v41';
import { toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import { AgentAuthCard, agentDisplayName } from './AgentAuthCard';

export { agentDisplayName };

function stripLeadingV(ver?: string): string {
  return (ver ?? '').trim().replace(/^v/i, '');
}

function formatReadySummary(probe: AgentProbe): string {
  const singleTrack = isSingleTrackAdapter(probe.adapter);
  const mainVer = stripLeadingV(probe.mainCliVersion);
  const bridgeVer = stripLeadingV(probe.bridgeVersion);
  const modelCnt = probe.models?.length ?? 0;
  const parts: string[] = [];
  if (!singleTrack && mainVer && bridgeVer && mainVer !== bridgeVer) {
    parts.push(`CLI v${mainVer}`, `Bridge v${bridgeVer}`);
  } else {
    const ver = bridgeVer || mainVer;
    parts.push(ver ? `v${ver}` : '已就绪');
  }
  if (modelCnt > 0) parts.push(`${modelCnt} 个模型`);
  return parts.join(' · ');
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
  const singleTrack = isSingleTrackAdapter(probe.adapter);
  const initialSingleBin = probe.mainCli || probe.bridgeBin || '';

  const [busy, setBusy] = useState<'test' | 'install' | 'upgrade' | 'save' | null>(null);
  const [expanded, setExpanded] = useState(false);
  const [authOpen, setAuthOpen] = useState(false);
  const [authStarting, setAuthStarting] = useState(false);
  const [authLegacyFallback, setAuthLegacyFallback] = useState(false);
  // Strictly owned sessionId initiated by THIS component instance via startAgentAuth.
  const [ownedSessionId, setOwnedSessionId] = useState<string | null>(null);

  const [binDraft, setBinDraft] = useState(singleTrack ? initialSingleBin : (probe.bridgeBin ?? ''));
  const [binDirty, setBinDirty] = useState(false);
  const [mainCliDraft, setMainCliDraft] = useState(probe.mainCli ?? '');
  const [mainCliDirty, setMainCliDirty] = useState(false);
  const [modelDraft, setModelDraft] = useState(probe.defaultModel ?? '');
  const [modelDirty, setModelDirty] = useState(false);
  const [workersDraft, setWorkersDraft] = useState(probe.maxLiveWorkers ? String(probe.maxLiveWorkers) : '');
  const [workersDirty, setWorkersDirty] = useState(false);

  // Single in-memory source of truth for pending env value edits/additions (Map avoids
  // prototype-key collisions like __proto__, never persisted to localStorage, cleared on save/unmount).
  const [draftEnv, setDraftEnv] = useState<Map<string, string>>(() => new Map());
  const [editingEnvKeys, setEditingEnvKeys] = useState<Set<string>>(() => new Set());
  const [pendingUnsetEnv, setPendingUnsetEnv] = useState<Set<string>>(() => new Set());
  const [newEnvKey, setNewEnvKey] = useState('');
  const [newEnvVal, setNewEnvVal] = useState('');
  const [envError, setEnvError] = useState('');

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
  const existingEnvKeys = probe.envKeys ?? [];
  const singleTrackLocked = locked.has('bin') || locked.has('mainCliBin');

  // Keep untouched drafts synchronized when probe refreshes from server.
  useEffect(() => {
    if (!binDirty) {
      setBinDraft(singleTrack ? (probe.mainCli || probe.bridgeBin || '') : (probe.bridgeBin ?? ''));
    }
  }, [singleTrack, probe.mainCli, probe.bridgeBin, binDirty]);

  useEffect(() => {
    if (!mainCliDirty) {
      setMainCliDraft(probe.mainCli ?? '');
    }
  }, [probe.mainCli, mainCliDirty]);

  useEffect(() => {
    if (!modelDirty) {
      setModelDraft(probe.defaultModel ?? '');
    }
  }, [probe.defaultModel, modelDirty]);

  useEffect(() => {
    if (!workersDirty) {
      setWorkersDraft(probe.maxLiveWorkers ? String(probe.maxLiveWorkers) : '');
    }
  }, [probe.maxLiveWorkers, workersDirty]);

  // On unmount, invalidate any in-flight start op, clear ephemeral env secrets,
  // and cancel ONLY this instance's owned non-terminal auth session.
  useEffect(() => {
    mountedRef.current = true;
    const mid = machine.machineId;
    const adp = probe.adapter;
    return () => {
      mountedRef.current = false;
      opSeqRef.current += 1;
      setDraftEnv(new Map());
      setEditingEnvKeys(new Set());
      setPendingUnsetEnv(new Set());
      setNewEnvKey('');
      setNewEnvVal('');
      setEnvError('');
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

  const prevProbeStateRef = useRef(probe.state);

  // Auto-close auth card ONLY when probe transitions from needs_login -> ready (e.g., external CLI login),
  // never when opening re-login / credential switching while probe is already ready.
  useEffect(() => {
    const prevState = prevProbeStateRef.current;
    prevProbeStateRef.current = probe.state;
    if (prevState === 'needs_login' && probe.state === 'ready' && authOpen && authSession?.status !== 'authenticated') {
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

  const runInstall = async (upgrade = false) => {
    const installOpSeq = opSeqRef.current;
    const installMachineId = machine.machineId;
    const installAdapter = probe.adapter;
    setBusy(upgrade ? 'upgrade' : 'install');
    try {
      const res = upgrade
        ? await api.installMachineAgent(installMachineId, installAdapter, { upgrade: true })
        : await api.installMachineAgent(installMachineId, installAdapter);
      onRefreshDone();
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
        toast(`${name} 已安装至 Orbit 私有目录，请完成登录`);
        await startAuthFlow();
      } else if (!mountedRef.current || machineIdRef.current !== installMachineId) {
        return;
      } else if (upgrade) {
        toast(res.probe?.state === 'needs_login' ? `${name} 已更新，请完成登录` : `${name} 已更新`);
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

  const clearMatchingPendingInput = (key: string) => {
    if (newEnvKey.trim() === key) {
      setNewEnvKey('');
      setNewEnvVal('');
    }
  };

  const startEditExistingEnv = (key: string) => {
    clearMatchingPendingInput(key);
    setPendingUnsetEnv((prev) => {
      if (!prev.has(key)) return prev;
      const next = new Set(prev);
      next.delete(key);
      return next;
    });
    setEditingEnvKeys((prev) => {
      if (prev.has(key)) return prev;
      const next = new Set(prev);
      next.add(key);
      return next;
    });
    setEnvError('');
  };

  const updateEditingEnvValue = (key: string, val: string) => {
    clearMatchingPendingInput(key);
    setDraftEnv((prev) => {
      const next = new Map(prev);
      if (val === '') {
        next.delete(key);
      } else {
        next.set(key, val);
      }
      return next;
    });
  };

  const cancelEditExistingEnv = (key: string) => {
    clearMatchingPendingInput(key);
    setEditingEnvKeys((prev) => {
      if (!prev.has(key)) return prev;
      const next = new Set(prev);
      next.delete(key);
      return next;
    });
    setDraftEnv((prev) => {
      if (!prev.has(key)) return prev;
      const next = new Map(prev);
      next.delete(key);
      return next;
    });
  };

  const markRemoveEnv = (key: string) => {
    cancelEditExistingEnv(key);
    if (existingEnvKeys.includes(key)) {
      setPendingUnsetEnv((prev) => {
        if (prev.has(key)) return prev;
        const next = new Set(prev);
        next.add(key);
        return next;
      });
    }
    setEnvError('');
  };

  const undoRemoveEnv = (key: string) => {
    clearMatchingPendingInput(key);
    setPendingUnsetEnv((prev) => {
      if (!prev.has(key)) return prev;
      const next = new Set(prev);
      next.delete(key);
      return next;
    });
    setEnvError('');
  };

  const clearStagedEnv = (key: string) => {
    clearMatchingPendingInput(key);
    setDraftEnv((prev) => {
      if (!prev.has(key)) return prev;
      const next = new Map(prev);
      next.delete(key);
      return next;
    });
    setEnvError('');
  };

  const liveNewKeyError = newEnvKey.trim() ? validateAgentEnvKey(newEnvKey) : null;

  const stageNewEnv = () => {
    const key = newEnvKey.trim();
    const keyErr = validateAgentEnvKey(key);
    if (keyErr) {
      setEnvError(keyErr);
      return;
    }
    if (!newEnvVal) {
      setEnvError('请输入变量值');
      return;
    }
    setPendingUnsetEnv((prev) => {
      if (!prev.has(key)) return prev;
      const next = new Set(prev);
      next.delete(key);
      return next;
    });
    setEditingEnvKeys((prev) => {
      if (!prev.has(key)) return prev;
      const next = new Set(prev);
      next.delete(key);
      return next;
    });
    setDraftEnv((prev) => {
      const next = new Map(prev);
      next.set(key, newEnvVal);
      return next;
    });
    setNewEnvKey('');
    setNewEnvVal('');
    setEnvError('');
  };

  const saveAdvanced = async () => {
    setEnvError('');
    const pendingKey = newEnvKey.trim();
    if (pendingKey) {
      const keyErr = validateAgentEnvKey(pendingKey);
      if (keyErr) {
        setEnvError(keyErr);
        return;
      }
      if (!newEnvVal) {
        setEnvError('请输入变量值');
        return;
      }
      if (pendingUnsetEnv.has(pendingKey) || editingEnvKeys.has(pendingKey) || draftEnv.has(pendingKey)) {
        setEnvError(`变量 ${pendingKey} 已有待保存变更，请先点击「添加」确认覆盖或清空底部输入`);
        return;
      }
    }

    const setEnvMap = new Map<string, string>();
    for (const [k, v] of draftEnv.entries()) {
      if (!pendingUnsetEnv.has(k) && v !== '') {
        setEnvMap.set(k, v);
      }
    }
    if (pendingKey && newEnvVal !== '') {
      setEnvMap.set(pendingKey, newEnvVal);
    }
    for (const k of setEnvMap.keys()) {
      const keyErr = validateAgentEnvKey(k);
      if (keyErr) {
        setEnvError(keyErr);
        return;
      }
    }

    const unsetEnv = [...pendingUnsetEnv].filter(
      (k) => existingEnvKeys.includes(k) && !setEnvMap.has(k),
    );
    for (const k of unsetEnv) {
      const keyErr = validateAgentEnvKey(k);
      if (keyErr) {
        setEnvError(keyErr);
        return;
      }
    }

    const req: UpdateMachineAgentRequest = {};
    if (modelDirty) {
      req.defaultModel = modelDraft.trim();
    }
    if (singleTrack) {
      if (binDirty && !singleTrackLocked) {
        const trimmed = binDraft.trim();
        req.bin = trimmed;
        req.mainCliBin = trimmed;
      }
    } else {
      if (mainCliDirty && !locked.has('mainCliBin')) {
        req.mainCliBin = mainCliDraft.trim();
      }
      if (binDirty && !locked.has('bin')) {
        req.bin = binDraft.trim();
      }
    }
    if (workersDirty && !locked.has('maxLiveWorkers')) {
      const w = Number(workersDraft.trim());
      req.maxLiveWorkers = Number.isFinite(w) && w > 0 ? Math.round(w) : 0;
    }
    if (setEnvMap.size > 0) {
      req.setEnv = Object.fromEntries(setEnvMap);
    }
    if (unsetEnv.length > 0) {
      req.unsetEnv = unsetEnv;
    }
    if (Object.keys(req).length === 0) {
      setEditingEnvKeys(new Set());
      toast('没有待保存的更改');
      return;
    }

    setBusy('save');
    try {
      await api.updateMachineAgent(machine.machineId, probe.adapter, req);
      if (mountedRef.current) {
        setDraftEnv(new Map());
        setEditingEnvKeys(new Set());
        setPendingUnsetEnv(new Set());
        setNewEnvKey('');
        setNewEnvVal('');
        setEnvError('');
        setBinDirty(false);
        setMainCliDirty(false);
        setModelDirty(false);
        setWorkersDirty(false);
      }
      toast(`已保存 ${name} 配置`);
      onRefreshDone();
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      if (mountedRef.current) setBusy(null);
    }
  };

  const isInstalling = busy === 'install' || busy === 'upgrade' || probe.state === 'installing';
  const canSingleStepInstall =
    Boolean(probe.canInstall) && (probe.state === 'not_installed' || probe.state === 'missing_bridge');
  const canUpgradeManaged =
    Boolean(probe.canInstall) && Boolean(probe.managedInstalled) && !isInstalling;

  const stagedExtraKeys = [...draftEnv.keys()]
    .filter((k) => !existingEnvKeys.includes(k))
    .sort();

  let statusNote = '';
  let noteTone = '';
  if (busy === 'upgrade') {
    statusNote = '正在更新受管适配器…';
  } else if (isInstalling) {
    statusNote = '隔离安装至 Orbit 私有目录…';
  } else if (busy === 'test' || probe.state === 'checking') {
    statusNote = '验证连通性中…';
  } else if (probe.state === 'ready') {
    statusNote = formatReadySummary(probe);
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
              {busy === 'upgrade' ? '更新中…' : '安装中…'}
            </button>
          ) : canSingleStepInstall ? (
            <button
              type="button"
              className="btn ghost sm"
              disabled={!online || !canControl || busy !== null}
              title={!online ? '设备离线' : '隔离安装至 Orbit 私有目录，不影响系统原 CLI'}
              onClick={() => void runInstall(false)}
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

      {authOpen && (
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

          {singleTrack ? (
            <div className="ag-adv-row">
              <span className="ag-adv-lbl">
                可执行路径
                {singleTrackLocked && (
                  <span className="ag-lock" title="在配置文件中设定">
                    <Lock size={11} />
                  </span>
                )}
              </span>
              <input
                className="field mono"
                aria-label={`${name} 可执行路径`}
                value={binDraft}
                disabled={singleTrackLocked || busy !== null}
                placeholder={probe.mainCli || probe.bridgeBin || '自动探测'}
                onChange={(e) => {
                  setBinDraft(e.target.value);
                  setBinDirty(true);
                }}
              />
            </div>
          ) : (
            <>
              <div className="ag-adv-row">
                <span className="ag-adv-lbl">
                  主 CLI 路径
                  {locked.has('mainCliBin') && (
                    <span className="ag-lock" title="在配置文件中设定">
                      <Lock size={11} />
                    </span>
                  )}
                </span>
                <input
                  className="field mono"
                  aria-label={`${name} 主 CLI 路径`}
                  value={mainCliDraft}
                  disabled={locked.has('mainCliBin') || busy !== null}
                  placeholder={probe.mainCli || '自动探测'}
                  onChange={(e) => {
                    setMainCliDraft(e.target.value);
                    setMainCliDirty(true);
                  }}
                />
              </div>
              <div className="ag-adv-row">
                <span className="ag-adv-lbl">
                  ACP Bridge 路径
                  {locked.has('bin') && (
                    <span className="ag-lock" title="在配置文件中设定">
                      <Lock size={11} />
                    </span>
                  )}
                </span>
                <input
                  className="field mono"
                  aria-label={`${name} ACP Bridge 路径`}
                  value={binDraft}
                  disabled={locked.has('bin') || busy !== null}
                  placeholder={probe.bridgeBin || '自动探测'}
                  onChange={(e) => {
                    setBinDraft(e.target.value);
                    setBinDirty(true);
                  }}
                />
              </div>
            </>
          )}

          <div className="ag-adv-row">
            <span className="ag-adv-lbl">默认模型</span>
            <input
              className="field"
              aria-label={`${name} 默认模型`}
              value={modelDraft}
              disabled={busy !== null}
              placeholder="跟随系统默认"
              onChange={(e) => {
                setModelDraft(e.target.value);
                setModelDirty(true);
              }}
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
              aria-label={`${name} 并发上限`}
              value={workersDraft}
              disabled={locked.has('maxLiveWorkers') || busy !== null}
              placeholder="4"
              onChange={(e) => {
                setWorkersDraft(e.target.value);
                setWorkersDirty(true);
              }}
            />
          </div>

          <div className="ag-adv-row is-top">
            <span className="ag-adv-lbl">环境变量</span>
            <div className="ag-env-wrap">
              {(existingEnvKeys.length > 0 || stagedExtraKeys.length > 0) && (
                <div className="ag-env-list">
                  {existingEnvKeys.map((k) => {
                    const isRemoved = pendingUnsetEnv.has(k);
                    const isEditing = editingEnvKeys.has(k);
                    const hasStaged = draftEnv.has(k);
                    return (
                      <div key={k} className={`ag-env-item ${isRemoved ? 'is-removed' : ''}`}>
                        <code className="ag-env-key mono">{k}</code>
                        {isRemoved ? (
                          <>
                            <span className="ag-env-hint">待移除</span>
                            <span className="ag-env-acts">
                              <button
                                type="button"
                                className="btn ghost sm"
                                disabled={busy !== null}
                                onClick={() => undoRemoveEnv(k)}
                              >
                                撤销
                              </button>
                            </span>
                          </>
                        ) : isEditing ? (
                          <>
                            <input
                              type="password"
                              className="field mono ag-env-edit"
                              aria-label={`更新环境变量 ${k} 的值`}
                              value={draftEnv.get(k) ?? ''}
                              disabled={busy !== null}
                              autoComplete="off"
                              spellCheck={false}
                              placeholder="输入新值（不回显旧值）"
                              onChange={(e) => updateEditingEnvValue(k, e.target.value)}
                            />
                            <span className="ag-env-acts">
                              <button
                                type="button"
                                className="btn ghost sm"
                                disabled={busy !== null}
                                onClick={() => cancelEditExistingEnv(k)}
                              >
                                取消
                              </button>
                              <button
                                type="button"
                                className="btn ghost sm"
                                disabled={busy !== null}
                                onClick={() => markRemoveEnv(k)}
                              >
                                移除
                              </button>
                            </span>
                          </>
                        ) : (
                          <>
                            <span className="ag-env-mask mono">••••••••</span>
                            {hasStaged && <span className="ag-env-hint">待更新</span>}
                            <span className="ag-env-acts">
                              <button
                                type="button"
                                className="btn ghost sm"
                                disabled={busy !== null}
                                aria-label={`更新环境变量 ${k}`}
                                onClick={() => startEditExistingEnv(k)}
                              >
                                更新值
                              </button>
                              {hasStaged && (
                                <button
                                  type="button"
                                  className="btn ghost sm"
                                  disabled={busy !== null}
                                  onClick={() => clearStagedEnv(k)}
                                >
                                  撤销
                                </button>
                              )}
                              <button
                                type="button"
                                className="btn ghost sm"
                                disabled={busy !== null}
                                aria-label={`移除环境变量 ${k}`}
                                onClick={() => markRemoveEnv(k)}
                              >
                                移除
                              </button>
                            </span>
                          </>
                        )}
                      </div>
                    );
                  })}

                  {stagedExtraKeys.map((k) => (
                    <div key={k} className="ag-env-item">
                      <code className="ag-env-key mono">{k}</code>
                      <span className="ag-env-mask mono">••••••••</span>
                      <span className="ag-env-hint">待新增</span>
                      <span className="ag-env-acts">
                        <button
                          type="button"
                          className="btn ghost sm"
                          disabled={busy !== null}
                          onClick={() => clearStagedEnv(k)}
                        >
                          移除
                        </button>
                      </span>
                    </div>
                  ))}
                </div>
              )}

              <div className="ag-env-add">
                <input
                  type="text"
                  className="field mono"
                  aria-label={`${name} 新增环境变量名`}
                  value={newEnvKey}
                  disabled={busy !== null}
                  autoComplete="off"
                  spellCheck={false}
                  placeholder="KEY（如 OLLAMA_HOST）"
                  onChange={(e) => {
                    setNewEnvKey(e.target.value);
                    if (envError) setEnvError('');
                  }}
                />
                <input
                  type="password"
                  className="field mono"
                  aria-label={`${name} 新增环境变量值`}
                  value={newEnvVal}
                  disabled={busy !== null}
                  autoComplete="off"
                  spellCheck={false}
                  placeholder="VALUE（单向写入）"
                  onChange={(e) => {
                    setNewEnvVal(e.target.value);
                    if (envError) setEnvError('');
                  }}
                  onKeyDown={(e) => {
                    if (e.key === 'Enter') {
                      e.preventDefault();
                      stageNewEnv();
                    }
                  }}
                />
                <button
                  type="button"
                  className="btn ghost sm"
                  disabled={busy !== null || !newEnvKey.trim() || !newEnvVal || Boolean(liveNewKeyError)}
                  onClick={stageNewEnv}
                >
                  添加
                </button>
              </div>
              {(liveNewKeyError || envError) && (
                <div className="ag-env-err" role="alert">
                  {liveNewKeyError || envError}
                </div>
              )}
            </div>
          </div>

          <div className="ag-adv-foot">
            {canUpgradeManaged && (online ? canControl : true) && (
              <button
                type="button"
                className="btn ghost sm"
                disabled={!online || !canControl || busy !== null}
                title={!online ? '设备离线' : '按需更新 Orbit 私有目录中的受管适配器'}
                onClick={() => void runInstall(true)}
              >
                {!online ? '按需更新（离线）' : '按需更新'}
              </button>
            )}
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
