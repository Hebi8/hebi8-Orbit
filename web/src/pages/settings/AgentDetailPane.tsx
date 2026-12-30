import { useEffect, useId, useMemo, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Check, Lock, RefreshCw, XCircle } from 'lucide-react';
import type {
  AgentProbe,
  GlobalAgentDefaultView,
  MachineView,
  SessionAdapter,
  UpdateMachineAgentRequest,
} from '../../generated/protocol';
import { AgentAuthCard, agentDisplayName, useAgentAuthFlow } from '../../components/AgentAuthCard';
import {
  collectDiscoveredEfforts,
  collectDiscoveredModels,
  effortLabel,
  formatAgentVersionLine,
  isSingleTrackAdapter,
  synthesizeFallbackProbe,
  validateAgentEnvKey,
} from '../../lib/agentCaps';
import { api, errMsg } from '../../lib/api';
import { shouldAutoStartAuthAfterInstall } from '../../lib/v41';
import { toast, useResting } from '../../store/useWorkbenchStore';
import { AgentPrefillMenu, buildPrefillSources, type PrefillSourceCandidate } from './AgentPrefillMenu';
import { AgentEnvSection } from './SettingsAgentsSection';
import { GLOBAL_AGENT_SCOPE } from './settingsHelpers';

type InheritableField = 'defaultModel' | 'defaultEffort' | 'systemPrompt' | 'maxLiveWorkers';

interface DraftSnapshot {
  modelDraft: string;
  modelDirty: boolean;
  effortDraft: string;
  effortDirty: boolean;
  promptDraft: string;
  promptDirty: boolean;
  workersDraft: string;
  workersDirty: boolean;
  binDraft: string;
  binDirty: boolean;
  mainCliDraft: string;
  mainCliDirty: boolean;
  resetFields: Set<InheritableField>;
  draftEnv: Map<string, string>;
  editingEnvKeys: Set<string>;
  pendingUnsetEnv: Set<string>;
  newEnvKey: string;
  newEnvVal: string;
}

export interface AgentDetailPaneProps {
  scope: string;
  adapter: SessionAdapter;
  machine?: MachineView;
  machines: readonly MachineView[];
  globalDefaults: Record<string, GlobalAgentDefaultView>;
  onRefreshAgents: () => void;
}

export function AgentDetailPane({
  scope,
  adapter,
  machine,
  machines,
  globalDefaults,
  onRefreshAgents,
}: AgentDetailPaneProps) {
  const qc = useQueryClient();
  const resting = useResting();
  const modelListId = useId();
  const isGlobal = scope === GLOBAL_AGENT_SCOPE || !machine;
  const globalDef = globalDefaults[adapter];
  const isWorker = !isGlobal && machine.role === 'worker';
  const probe: AgentProbe | undefined = isGlobal
    ? undefined
    : machine.agents?.find((a) => a.adapter === adapter) ?? synthesizeFallbackProbe(adapter, globalDef, isWorker);

  const name = agentDisplayName(adapter);
  const singleTrack = isSingleTrackAdapter(adapter);
  const online = !isGlobal && machine.status === 'online';
  const caps = machine?.runnerCapabilities ?? [];
  const canControl = !isGlobal && caps.includes('agents.v1');
  const supportsInAppAuth = !isGlobal && caps.includes('agent_auth.v1');
  const locked = new Set(probe?.lockedFields ?? []);
  const singleTrackLocked = locked.has('bin') || locked.has('mainCliBin');

  const inheritedSet = new Set(probe?.inheritedFields ?? []);
  const overriddenSet = new Set(probe?.overriddenFields ?? []);
  const existingEnvKeys = isGlobal ? (globalDef?.envKeys ?? []) : (probe?.envKeys ?? []);
  const readableEnv = (isGlobal ? globalDef?.readableEnv : probe?.readableEnv) ?? {};
  const inheritedEnvKeys = isGlobal ? [] : (probe?.inheritedEnvKeys ?? []);
  const globalEnvKeys = globalDef?.envKeys ?? [];
  const globalSecretCount = globalEnvKeys.filter(
    (k) => !Object.prototype.hasOwnProperty.call(globalDef?.readableEnv ?? {}, k),
  ).length;

  const currentModel = isGlobal ? (globalDef?.defaultModel ?? '') : (probe?.defaultModel ?? '');
  const currentEffort = isGlobal ? (globalDef?.defaultEffort ?? '') : (probe?.defaultEffort ?? '');
  const currentPrompt = isGlobal ? (globalDef?.systemPrompt ?? '') : (probe?.systemPrompt ?? '');
  const currentWorkers = isGlobal
    ? (globalDef?.maxLiveWorkers ? String(globalDef.maxLiveWorkers) : '')
    : (probe?.maxLiveWorkers ? String(probe.maxLiveWorkers) : '');
  const currentBin = probe ? (singleTrack ? (probe.mainCli || probe.bridgeBin || '') : (probe.bridgeBin ?? '')) : '';
  const currentMainCli = probe?.mainCli ?? '';

  const [actionBusy, setActionBusy] = useState<'test' | 'install' | 'upgrade' | 'probe' | 'toggle' | 'save' | null>(null);
  const [modelDraft, setModelDraft] = useState(currentModel);
  const [modelDirty, setModelDirty] = useState(false);
  const [effortDraft, setEffortDraft] = useState(currentEffort);
  const [effortDirty, setEffortDirty] = useState(false);
  const [promptDraft, setPromptDraft] = useState(currentPrompt);
  const [promptDirty, setPromptDirty] = useState(false);
  const [workersDraft, setWorkersDraft] = useState(currentWorkers);
  const [workersDirty, setWorkersDirty] = useState(false);
  const [binDraft, setBinDraft] = useState(currentBin);
  const [binDirty, setBinDirty] = useState(false);
  const [mainCliDraft, setMainCliDraft] = useState(currentMainCli);
  const [mainCliDirty, setMainCliDirty] = useState(false);
  const [resetFields, setResetFields] = useState<Set<InheritableField>>(() => new Set());

  // Ephemeral in-memory env state — NEVER persisted to localStorage or URL params.
  const [draftEnv, setDraftEnv] = useState<Map<string, string>>(() => new Map());
  const [editingEnvKeys, setEditingEnvKeys] = useState<Set<string>>(() => new Set());
  const [pendingUnsetEnv, setPendingUnsetEnv] = useState<Set<string>>(() => new Set());
  const [newEnvKey, setNewEnvKey] = useState('');
  const [newEnvVal, setNewEnvVal] = useState('');
  const [envError, setEnvError] = useState('');

  // Cross-machine / global prefill state with full pre-prefill undo snapshot.
  const [prefillSource, setPrefillSource] = useState<PrefillSourceCandidate | null>(null);
  const [copySecretsChecked, setCopySecretsChecked] = useState(true);
  const [stagedCopyKeys, setStagedCopyKeys] = useState<string[]>([]);
  const [manualPendingKeys, setManualPendingKeys] = useState<string[]>([]);
  const prefillUndoRef = useRef<DraftSnapshot | null>(null);

  const machineIdRef = useRef(machine?.machineId ?? '');
  machineIdRef.current = machine?.machineId ?? '';
  const adapterRef = useRef(adapter);
  adapterRef.current = adapter;

  const auth = useAgentAuthFlow({
    isGlobal,
    machine,
    adapter,
    probe,
    supportsInAppAuth,
    onRefreshDone: onRefreshAgents,
  });

  useEffect(() => {
    if (!modelDirty) setModelDraft(currentModel);
  }, [currentModel, modelDirty]);
  useEffect(() => {
    if (!effortDirty) setEffortDraft(currentEffort);
  }, [currentEffort, effortDirty]);
  useEffect(() => {
    if (!promptDirty) setPromptDraft(currentPrompt);
  }, [currentPrompt, promptDirty]);
  useEffect(() => {
    if (!workersDirty) setWorkersDraft(currentWorkers);
  }, [currentWorkers, workersDirty]);
  useEffect(() => {
    if (!binDirty) setBinDraft(currentBin);
  }, [currentBin, binDirty]);
  useEffect(() => {
    if (!mainCliDirty) setMainCliDraft(currentMainCli);
  }, [currentMainCli, mainCliDirty]);

  // Wipe ephemeral secret inputs on unmount / scope switch.
  useEffect(() => {
    return () => {
      prefillUndoRef.current = null;
      setDraftEnv(new Map());
      setEditingEnvKeys(new Set());
      setPendingUnsetEnv(new Set());
      setNewEnvKey('');
      setNewEnvVal('');
      setEnvError('');
      setStagedCopyKeys([]);
      setManualPendingKeys([]);
    };
  }, [machine?.machineId, adapter]);

  const discoveredModels = useMemo(
    () => collectDiscoveredModels(machines, adapter, modelDraft),
    [machines, adapter, modelDraft],
  );
  const discoveredEfforts = useMemo(
    () => collectDiscoveredEfforts(machines, adapter, machine, effortDraft),
    [machines, adapter, machine, effortDraft],
  );
  const prefillSources = useMemo(
    () => buildPrefillSources({ targetScope: scope, targetOs: machine?.os, adapter, globalDefaults, machines }),
    [scope, machine?.os, adapter, globalDefaults, machines],
  );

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
      if (auth.mountedRef.current) setActionBusy(null);
    }
  };

  const runTest = async () => {
    if (isGlobal || !machine) return;
    setActionBusy('test');
    try {
      const res = await api.testMachineAgent(machine.machineId, adapter);
      if (res.probe?.lastTest?.ok) toast(`${name} 连通正常`);
      else toast(res.probe?.detail || `${name} 连通性检查未通过`, 'err');
      onRefreshAgents();
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      if (auth.mountedRef.current) setActionBusy(null);
    }
  };

  const runInstall = async (upgrade = false) => {
    if (isGlobal || !machine) return;
    const installOpSeq = auth.opSeqRef.current;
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
          mounted: auth.mountedRef.current,
          installOpSeq,
          currentOpSeq: auth.opSeqRef.current,
          installMachineId,
          currentMachineId: machineIdRef.current,
          installAdapter,
          currentAdapter: adapterRef.current,
          probeState: res.probe?.state,
        })
      ) {
        toast(`${name} 已安装，请完成登录`);
        await auth.startAuthFlow();
      } else if (!auth.mountedRef.current || machineIdRef.current !== installMachineId) {
        return;
      } else if (upgrade) {
        toast(res.probe?.state === 'needs_login' ? `${name} 已更新，请完成登录` : `${name} 已更新`);
      } else if (res.probe?.state === 'ready') {
        toast(`${name} 已安装并就绪`);
      } else {
        toast(`${name} 安装已完成`);
      }
    } catch (e) {
      if (auth.mountedRef.current) toast(errMsg(e), 'err');
    } finally {
      if (auth.mountedRef.current) setActionBusy(null);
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
      if (auth.mountedRef.current) setActionBusy(null);
    }
  };

  const clearResetField = (field: InheritableField) => {
    setResetFields((prev) => {
      if (!prev.has(field)) return prev;
      const next = new Set(prev);
      next.delete(field);
      return next;
    });
  };

  const markResetToDefault = (field: InheritableField) => {
    if (!overriddenSet.has(field)) {
      clearResetField(field);
      if (field === 'defaultModel') { setModelDraft(currentModel); setModelDirty(false); }
      else if (field === 'defaultEffort') { setEffortDraft(currentEffort); setEffortDirty(false); }
      else if (field === 'systemPrompt') { setPromptDraft(currentPrompt); setPromptDirty(false); }
      else if (field === 'maxLiveWorkers') { setWorkersDraft(currentWorkers); setWorkersDirty(false); }
      return;
    }
    setResetFields((prev) => new Set(prev).add(field));
    if (field === 'defaultModel') { setModelDraft(globalDef?.defaultModel ?? ''); setModelDirty(true); }
    else if (field === 'defaultEffort') { setEffortDraft(globalDef?.defaultEffort ?? ''); setEffortDirty(true); }
    else if (field === 'systemPrompt') { setPromptDraft(globalDef?.systemPrompt ?? ''); setPromptDirty(true); }
    else if (field === 'maxLiveWorkers') { setWorkersDraft(globalDef?.maxLiveWorkers ? String(globalDef.maxLiveWorkers) : ''); setWorkersDirty(true); }
  };

  const applySnapshot = (snap: DraftSnapshot) => {
    setModelDraft(snap.modelDraft);
    setModelDirty(snap.modelDirty);
    setEffortDraft(snap.effortDraft);
    setEffortDirty(snap.effortDirty);
    setPromptDraft(snap.promptDraft);
    setPromptDirty(snap.promptDirty);
    setWorkersDraft(snap.workersDraft);
    setWorkersDirty(snap.workersDirty);
    setBinDraft(snap.binDraft);
    setBinDirty(snap.binDirty);
    setMainCliDraft(snap.mainCliDraft);
    setMainCliDirty(snap.mainCliDirty);
    setResetFields(new Set(snap.resetFields));
    setDraftEnv(new Map(snap.draftEnv));
    setEditingEnvKeys(new Set(snap.editingEnvKeys));
    setPendingUnsetEnv(new Set(snap.pendingUnsetEnv));
    setNewEnvKey(snap.newEnvKey);
    setNewEnvVal(snap.newEnvVal);
  };

  const selectPrefillSource = (src: PrefillSourceCandidate) => {
    const base: DraftSnapshot = prefillUndoRef.current ?? {
      modelDraft,
      modelDirty,
      effortDraft,
      effortDirty,
      promptDraft,
      promptDirty,
      workersDraft,
      workersDirty,
      binDraft,
      binDirty,
      mainCliDraft,
      mainCliDirty,
      resetFields: new Set(resetFields),
      draftEnv: new Map(draftEnv),
      editingEnvKeys: new Set(editingEnvKeys),
      pendingUnsetEnv: new Set(pendingUnsetEnv),
      newEnvKey,
      newEnvVal,
    };
    prefillUndoRef.current = base;

    // Reset to pre-prefill baseline first so switching between two prefill sources never leaks stale fields.
    const nextReset = new Set(base.resetFields);
    const nextDraftEnv = new Map(base.draftEnv);
    const nextEditing = new Set(base.editingEnvKeys);
    const nextUnset = new Set(base.pendingUnsetEnv);

    if (src.defaultModel !== undefined) {
      nextReset.delete('defaultModel');
      setModelDraft(src.defaultModel);
      setModelDirty(true);
    } else {
      setModelDraft(base.modelDraft);
      setModelDirty(base.modelDirty);
    }
    if (src.defaultEffort !== undefined) {
      nextReset.delete('defaultEffort');
      setEffortDraft(src.defaultEffort);
      setEffortDirty(true);
    } else {
      setEffortDraft(base.effortDraft);
      setEffortDirty(base.effortDirty);
    }
    if (src.systemPrompt !== undefined) {
      nextReset.delete('systemPrompt');
      setPromptDraft(src.systemPrompt);
      setPromptDirty(true);
    } else {
      setPromptDraft(base.promptDraft);
      setPromptDirty(base.promptDirty);
    }
    if (src.maxLiveWorkers !== undefined && !locked.has('maxLiveWorkers')) {
      nextReset.delete('maxLiveWorkers');
      setWorkersDraft(String(src.maxLiveWorkers));
      setWorkersDirty(true);
    } else {
      setWorkersDraft(base.workersDraft);
      setWorkersDirty(base.workersDirty);
    }
    if (!isGlobal) {
      if (singleTrack) {
        const nextBin = src.mainCliBin || src.bin;
        if (nextBin && !singleTrackLocked) {
          setBinDraft(nextBin);
          setBinDirty(true);
        } else {
          setBinDraft(base.binDraft);
          setBinDirty(base.binDirty);
        }
      } else {
        if (src.mainCliBin && !locked.has('mainCliBin')) {
          setMainCliDraft(src.mainCliBin);
          setMainCliDirty(true);
        } else {
          setMainCliDraft(base.mainCliDraft);
          setMainCliDirty(base.mainCliDirty);
        }
        if (src.bin && !locked.has('bin')) {
          setBinDraft(src.bin);
          setBinDirty(true);
        } else {
          setBinDraft(base.binDraft);
          setBinDirty(base.binDirty);
        }
      }
    }
    for (const [k, v] of Object.entries(src.readableEnv)) {
      nextDraftEnv.set(k, v);
      nextUnset.delete(k);
    }
    // Enforce mutual exclusion: default checked copy clears any prior manual values for those secret keys.
    for (const k of src.secretEnvKeys) {
      nextDraftEnv.delete(k);
      nextEditing.delete(k);
      nextUnset.delete(k);
    }
    setResetFields(nextReset);
    setDraftEnv(nextDraftEnv);
    setEditingEnvKeys(nextEditing);
    setPendingUnsetEnv(nextUnset);
    setNewEnvKey(src.secretEnvKeys.includes(base.newEnvKey.trim()) ? '' : base.newEnvKey);
    setNewEnvVal(src.secretEnvKeys.includes(base.newEnvKey.trim()) ? '' : base.newEnvVal);

    setPrefillSource(src);
    setCopySecretsChecked(true);
    setStagedCopyKeys([...src.secretEnvKeys]);
    setManualPendingKeys([]);
    setEnvError('');
  };

  const toggleCopySecrets = (checked: boolean) => {
    setCopySecretsChecked(checked);
    if (!prefillSource) return;
    const secretSet = new Set(prefillSource.secretEnvKeys);
    // Strict mutual exclusion: toggling copy vs manual always clears ephemeral manual values for those keys.
    setDraftEnv((prev) => {
      const next = new Map(prev);
      for (const k of secretSet) next.delete(k);
      return next;
    });
    setEditingEnvKeys((prev) => {
      const next = new Set(prev);
      for (const k of secretSet) next.delete(k);
      return next;
    });
    setPendingUnsetEnv((prev) => {
      const next = new Set(prev);
      for (const k of secretSet) next.delete(k);
      return next;
    });
    if (secretSet.has(newEnvKey.trim())) {
      setNewEnvKey('');
      setNewEnvVal('');
    }
    if (checked) {
      setStagedCopyKeys([...prefillSource.secretEnvKeys]);
      setManualPendingKeys([]);
    } else {
      setStagedCopyKeys([]);
      setManualPendingKeys([...prefillSource.secretEnvKeys]);
    }
    setEnvError('');
  };

  const undoPrefill = () => {
    if (prefillUndoRef.current) {
      applySnapshot(prefillUndoRef.current);
      prefillUndoRef.current = null;
    }
    setPrefillSource(null);
    setStagedCopyKeys([]);
    setManualPendingKeys([]);
    setCopySecretsChecked(true);
    setEnvError('');
  };

  const clearMatchingPendingInput = (key: string) => {
    if (newEnvKey.trim() === key) {
      setNewEnvKey('');
      setNewEnvVal('');
    }
  };

  const startEditEnv = (key: string, initialValue?: string) => {
    clearMatchingPendingInput(key);
    setPendingUnsetEnv((prev) => {
      if (!prev.has(key)) return prev;
      const next = new Set(prev);
      next.delete(key);
      return next;
    });
    setEditingEnvKeys((prev) => new Set(prev).add(key));
    if (initialValue !== undefined && !draftEnv.has(key)) {
      setDraftEnv((prev) => new Map(prev).set(key, initialValue));
    }
    setEnvError('');
  };

  const updateEditEnvValue = (key: string, val: string) => {
    clearMatchingPendingInput(key);
    setDraftEnv((prev) => {
      const next = new Map(prev);
      if (val === '') next.delete(key);
      else next.set(key, val);
      return next;
    });
  };

  const cancelEditEnv = (key: string) => {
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
    cancelEditEnv(key);
    setStagedCopyKeys((prev) => prev.filter((k) => k !== key));
    setManualPendingKeys((prev) => prev.filter((k) => k !== key));
    if (existingEnvKeys.includes(key)) {
      setPendingUnsetEnv((prev) => new Set(prev).add(key));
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

  const stageNewEnv = () => {
    const key = newEnvKey.trim();
    const keyErr = validateAgentEnvKey(key);
    if (keyErr) { setEnvError(keyErr); return; }
    if (!newEnvVal) { setEnvError('请输入变量值'); return; }
    setStagedCopyKeys((prev) => prev.filter((k) => k !== key));
    setManualPendingKeys((prev) => prev.filter((k) => k !== key));
    setPendingUnsetEnv((prev) => { const next = new Set(prev); next.delete(key); return next; });
    setEditingEnvKeys((prev) => { const next = new Set(prev); next.delete(key); return next; });
    setDraftEnv((prev) => new Map(prev).set(key, newEnvVal));
    setNewEnvKey('');
    setNewEnvVal('');
    setEnvError('');
  };

  const handleSave = async () => {
    setEnvError('');
    const pendingKey = newEnvKey.trim();
    if (pendingKey) {
      const keyErr = validateAgentEnvKey(pendingKey);
      if (keyErr) { setEnvError(keyErr); return; }
      if (!newEnvVal) { setEnvError('请输入变量值'); return; }
      if (pendingUnsetEnv.has(pendingKey) || editingEnvKeys.has(pendingKey) || draftEnv.has(pendingKey)) {
        setEnvError(`变量 ${pendingKey} 已有待保存变更，请先点击「添加」确认覆盖或清空底部输入`);
        return;
      }
    }

    const activeCopySet = new Set(effectiveCopyKeys);
    const setEnvMap = new Map<string, string>();
    for (const [k, v] of draftEnv.entries()) {
      if (!pendingUnsetEnv.has(k) && !activeCopySet.has(k) && v !== '') setEnvMap.set(k, v);
    }
    if (pendingKey && newEnvVal !== '') {
      activeCopySet.delete(pendingKey);
      setEnvMap.set(pendingKey, newEnvVal);
    }
    for (const k of setEnvMap.keys()) {
      const keyErr = validateAgentEnvKey(k);
      if (keyErr) { setEnvError(keyErr); return; }
    }

    const unsetEnv = [...pendingUnsetEnv].filter((k) => existingEnvKeys.includes(k) && !setEnvMap.has(k));
    const finalCopyKeys = [...activeCopySet].filter((k) => !setEnvMap.has(k) && !pendingUnsetEnv.has(k));

    const req: UpdateMachineAgentRequest = {};
    if (modelDirty) req.defaultModel = resetFields.has('defaultModel') ? '' : modelDraft.trim();
    if (effortDirty) req.defaultEffort = resetFields.has('defaultEffort') ? '' : effortDraft.trim();
    if (promptDirty) req.systemPrompt = resetFields.has('systemPrompt') ? '' : promptDraft.trim();
    if (workersDirty && !locked.has('maxLiveWorkers')) {
      if (resetFields.has('maxLiveWorkers')) req.maxLiveWorkers = 0;
      else {
        const w = Number(workersDraft.trim());
        req.maxLiveWorkers = Number.isFinite(w) && w > 0 ? Math.round(w) : 0;
      }
    }
    if (!isGlobal) {
      if (singleTrack) {
        if (binDirty && !singleTrackLocked) {
          const trimmed = binDraft.trim();
          req.bin = trimmed;
          req.mainCliBin = trimmed;
        }
      } else {
        if (mainCliDirty && !locked.has('mainCliBin')) req.mainCliBin = mainCliDraft.trim();
        if (binDirty && !locked.has('bin')) req.bin = binDraft.trim();
      }
    }
    if (prefillSource && finalCopyKeys.length > 0) {
      req.copyEnvFrom = prefillSource.scopeId;
      req.copyEnvKeys = finalCopyKeys;
    }
    if (setEnvMap.size > 0) req.setEnv = Object.fromEntries(setEnvMap);
    if (unsetEnv.length > 0) req.unsetEnv = unsetEnv;

    if (Object.keys(req).length === 0) {
      setEditingEnvKeys(new Set());
      toast('没有待保存的更改');
      return;
    }

    setActionBusy('save');
    try {
      if (isGlobal || !machine) {
        const nextDefaults = await api.updateGlobalAgentDefault(adapter, req);
        qc.setQueryData(['agent-defaults'], nextDefaults);
      } else {
        await api.updateMachineAgent(machine.machineId, adapter, req);
      }
      if (auth.mountedRef.current) {
        prefillUndoRef.current = null;
        setDraftEnv(new Map());
        setEditingEnvKeys(new Set());
        setPendingUnsetEnv(new Set());
        setNewEnvKey('');
        setNewEnvVal('');
        setEnvError('');
        setModelDirty(false);
        setEffortDirty(false);
        setPromptDirty(false);
        setWorkersDirty(false);
        setBinDirty(false);
        setMainCliDirty(false);
        setResetFields(new Set());
        setPrefillSource(null);
        setStagedCopyKeys([]);
        setManualPendingKeys([]);
        setCopySecretsChecked(true);
      }
      toast(isGlobal ? `已保存 ${name} 通用默认` : `已保存 ${name} 配置`);
      onRefreshAgents();
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      if (auth.mountedRef.current) setActionBusy(null);
    }
  };

  const isInstalling = actionBusy === 'install' || actionBusy === 'upgrade' || probe?.state === 'installing';
  const canSingleStepInstall =
    !isGlobal && Boolean(probe?.canInstall) && (probe?.state === 'not_installed' || probe?.state === 'missing_bridge');
  const canUpgradeManaged =
    !isGlobal && Boolean(probe?.canInstall) && Boolean(probe?.managedInstalled) && !isInstalling;
  const canReauth = !isGlobal && probe?.state === 'ready' && supportsInAppAuth;
  const versionLine = probe ? formatAgentVersionLine(probe) : '';
  const pathSummary = probe
    ? singleTrack
      ? (probe.mainCli || probe.bridgeBin || '')
      : [probe.mainCli, probe.bridgeBin].filter(Boolean).join(' · ')
    : '';
  const isDisabled = resting || actionBusy !== null;
  const effectiveCopyKeys = useMemo(
    () =>
      prefillSource && copySecretsChecked
        ? stagedCopyKeys.filter((k) => {
            if (pendingUnsetEnv.has(k) || editingEnvKeys.has(k)) return false;
            const manual = draftEnv.get(k);
            return manual === undefined || manual === '';
          })
        : [],
    [prefillSource, copySecretsChecked, stagedCopyKeys, pendingUnsetEnv, editingEnvKeys, draftEnv],
  );
  const activeCopyKeys = effectiveCopyKeys;

  const renderFieldOrigin = (field: InheritableField, dirty: boolean, hasResetTarget: boolean) => {
    if (isGlobal) return null;
    if (resetFields.has(field)) return <span className="ag-origin-note">待恢复为通用默认</span>;
    if (!dirty && inheritedSet.has(field)) return <span className="ag-origin-note">继承自通用默认</span>;
    if (hasResetTarget && (overriddenSet.has(field) || (dirty && inheritedSet.has(field)))) {
      const labels: Record<InheritableField, string> = {
        defaultModel: '默认模型',
        defaultEffort: '默认思考档位',
        systemPrompt: '附加提示词',
        maxLiveWorkers: '并发上限',
      };
      return (
        <button
          type="button"
          className="lk ag-reset-btn"
          disabled={isDisabled}
          aria-label={`恢复${labels[field]}为通用默认`}
          onClick={() => markResetToDefault(field)}
        >
          恢复默认
        </button>
      );
    }
    return null;
  };

  return (
    <div className="ag-detail">
      <div className="ag-detail-hd">
        <div className="ag-detail-head-main">
          <div className="ag-detail-title-row">
            <h3 className="ag-detail-title">{name}</h3>
            {!isGlobal && probe && (
              <span className="ag-detail-state-mark" aria-hidden="true">
                {probe.state === 'ready' ? (
                  <Check size={14} strokeWidth={2.2} className="ok-t" />
                ) : probe.state === 'error' ? (
                  <XCircle size={13.5} strokeWidth={2} className="bad-t" />
                ) : null}
              </span>
            )}
            {!isGlobal && versionLine && <span className="mono faint ag-detail-ver">{versionLine}</span>}
          </div>
          {isGlobal ? (
            <p className="ag-detail-sub">常规机器自动继承以下通用配置；仅执行机器仅继承非密钥项与公开端点地址。</p>
          ) : (
            <p className="ag-detail-sub ell" title={probe?.detail || pathSummary}>
              {probe?.state === 'error' && probe.detail
                ? probe.detail
                : pathSummary || (probe?.state === 'not_installed' ? '尚未在本机检测到可执行文件' : '自动探测路径')}
            </p>
          )}
        </div>

        <div className="ag-detail-acts">
          <AgentPrefillMenu
            targetScope={scope}
            sources={prefillSources}
            disabled={isDisabled}
            onSelectSource={selectPrefillSource}
          />
          {!isGlobal && probe && (
            <>
              {isInstalling ? (
                <button type="button" className="btn ghost sm" disabled>
                  {actionBusy === 'upgrade' ? '更新中…' : '安装中…'}
                </button>
              ) : canSingleStepInstall ? (
                <button
                  type="button"
                  className="btn pri sm"
                  disabled={!online || !canControl || isDisabled}
                  title={!online ? '设备离线' : '由 Orbit 独立安装（不改动系统原有 CLI）'}
                  onClick={() => void runInstall(false)}
                >
                  一键安装
                </button>
              ) : probe.state === 'needs_login' ? (
                auth.authOpen ? (
                  <button type="button" className="btn ghost sm" onClick={() => void auth.cancelAuthFlow()}>
                    收起登录
                  </button>
                ) : (
                  <button
                    type="button"
                    className="btn pri sm"
                    disabled={!online || isDisabled}
                    title={!online ? '设备离线' : '在 Orbit 内直接完成登录授权'}
                    onClick={() => void auth.startAuthFlow()}
                  >
                    登录
                  </button>
                )
              ) : canReauth ? (
                auth.authOpen ? (
                  <button type="button" className="btn ghost sm" onClick={() => void auth.cancelAuthFlow()}>
                    收起登录
                  </button>
                ) : (
                  <button
                    type="button"
                    className="btn ghost sm"
                    disabled={!online || isDisabled}
                    title={!online ? '设备离线' : '切换账号、更换 API Key 或新增 Provider 凭据'}
                    onClick={() => void auth.startAuthFlow()}
                  >
                    重新登录 / 切换凭据
                  </button>
                )
              ) : null}

              {canUpgradeManaged && (online ? canControl : true) && (
                <button
                  type="button"
                  className="btn ghost sm"
                  disabled={!online || !canControl || isDisabled}
                  title={!online ? '设备离线' : '更新 Orbit 独立安装的连接组件'}
                  onClick={() => void runInstall(true)}
                >
                  更新组件
                </button>
              )}

              {(online ? canControl : true) && (
                <button
                  type="button"
                  className="btn ghost sm"
                  disabled={!online || !canControl || isDisabled}
                  title={!online ? '设备离线' : '验证连通性'}
                  onClick={() => void runTest()}
                >
                  {actionBusy === 'test' ? '验证中…' : '验证连通性'}
                </button>
              )}

              {(online ? canControl : true) && (
                <button
                  type="button"
                  className="ib"
                  aria-label="刷新探测"
                  title={!online ? '设备离线' : '刷新 Agent 探测状态'}
                  disabled={!online || !canControl || isDisabled}
                  onClick={() => void runProbe()}
                >
                  <RefreshCw size={12.5} strokeWidth={1.7} className={actionBusy === 'probe' ? 'spin-ico' : ''} />
                </button>
              )}
            </>
          )}
        </div>
      </div>

      {!isGlobal && probe && (
        <div className="ag-detail-enable">
          <label className="chk">
            <input
              type="checkbox"
              checked={probe.enabled}
              disabled={isDisabled}
              onChange={(e) => void toggleEnabled(e.target.checked)}
            />
            <span>允许调度到这台设备</span>
          </label>
          {!online && <span className="faint" style={{ fontSize: 11.5 }}>设备离线 · 保存后上线自动下发</span>}
        </div>
      )}

      {!isGlobal && probe && auth.authOpen && (
        <AgentAuthCard
          machine={machine}
          probe={probe}
          session={auth.authSession}
          legacyFallback={auth.authLegacyFallback}
          starting={auth.authStarting}
          onStart={auth.startAuthFlow}
          onCancel={auth.cancelAuthFlow}
          onRefreshDone={onRefreshAgents}
        />
      )}

      {prefillSource && (
        <div className="ag-prefill-banner" role="status">
          <div className="ag-prefill-banner-top">
            <span>
              已从「{prefillSource.label}」预填配置，保存后生效
              {prefillSource.crossOsBinSkipped ? '（跨系统已跳过可执行路径）' : ''}
            </span>
            <button type="button" className="lk faint" style={{ fontSize: 11.5 }} onClick={undoPrefill}>
              撤销预填
            </button>
          </div>
          {prefillSource.secretEnvKeys.length > 0 && (
            <label className="ag-prefill-chk">
              <input
                type="checkbox"
                checked={copySecretsChecked && effectiveCopyKeys.length > 0}
                disabled={isDisabled}
                onChange={(e) => toggleCopySecrets(e.target.checked)}
              />
              <span>
                同时沿用源配置的 {effectiveCopyKeys.length || prefillSource.secretEnvKeys.length} 项已存密钥（服务端内部复制，零明文回显）
              </span>
            </label>
          )}
        </div>
      )}

      <div className="ag-form">
        <div className="set-row ag-form-row">
          <div className="set-k ag-form-k">
            <label htmlFor={`${modelListId}-in`}>默认模型</label>
            {renderFieldOrigin('defaultModel', modelDirty, true)}
          </div>
          <div className="set-v ag-form-v">
            <input
              id={`${modelListId}-in`}
              list={discoveredModels.length > 0 ? modelListId : undefined}
              className="field"
              aria-label={`${name} 默认模型`}
              value={resetFields.has('defaultModel') ? '' : modelDraft}
              disabled={isDisabled}
              placeholder={
                !isGlobal && globalDef?.defaultModel
                  ? `通用默认（${globalDef.defaultModel}）`
                  : '跟随系统默认（支持手输或下拉选择）'
              }
              onChange={(e) => { clearResetField('defaultModel'); setModelDraft(e.target.value); setModelDirty(true); }}
            />
            {discoveredModels.length > 0 && (
              <datalist id={modelListId}>
                {discoveredModels.map((m) => <option key={m} value={m} />)}
              </datalist>
            )}
          </div>
        </div>

        <div className="set-row ag-form-row">
          <div className="set-k ag-form-k">
            <span>默认思考档位</span>
            {renderFieldOrigin('defaultEffort', effortDirty, true)}
          </div>
          <div className="set-v ag-form-v">
            <div className="seg set-seg" role="radiogroup" aria-label={`${name} 默认思考档位`}>
              <button
                type="button"
                role="radio"
                aria-checked={!resetFields.has('defaultEffort') && effortDraft === ''}
                className={!resetFields.has('defaultEffort') && effortDraft === '' ? 'on' : ''}
                disabled={isDisabled}
                onClick={() => { clearResetField('defaultEffort'); setEffortDraft(''); setEffortDirty(true); }}
              >
                不指定
              </button>
              {discoveredEfforts.map((eff) => {
                const active = !resetFields.has('defaultEffort') && effortDraft === eff;
                return (
                  <button
                    key={eff}
                    type="button"
                    role="radio"
                    aria-checked={active}
                    className={active ? 'on' : ''}
                    disabled={isDisabled}
                    onClick={() => { clearResetField('defaultEffort'); setEffortDraft(eff); setEffortDirty(true); }}
                  >
                    {effortLabel(eff)}
                  </button>
                );
              })}
            </div>
          </div>
        </div>

        <div className="set-row ag-form-row is-top">
          <div className="set-k ag-form-k">
            <label htmlFor={`${modelListId}-prompt`}>Agent 附加提示词</label>
            {renderFieldOrigin('systemPrompt', promptDirty, true)}
          </div>
          <div className="set-v ag-form-v">
            <textarea
              id={`${modelListId}-prompt`}
              className="field ag-prompt-area"
              rows={4}
              aria-label={`${name} Agent 附加提示词`}
              value={resetFields.has('systemPrompt') ? '' : promptDraft}
              disabled={isDisabled}
              placeholder="为该 Agent 追加通用指令（与项目提示词叠加生效）"
              onChange={(e) => { clearResetField('systemPrompt'); setPromptDraft(e.target.value); setPromptDirty(true); }}
            />
          </div>
        </div>

        <div className="set-row ag-form-row">
          <div className="set-k ag-form-k">
            <span className="ag-form-k-inline">
              <span>并发上限</span>
              {!isGlobal && locked.has('maxLiveWorkers') && (
                <span className="ag-lock" title="在配置文件中设定"><Lock size={11} /></span>
              )}
            </span>
            {renderFieldOrigin('maxLiveWorkers', workersDirty, !locked.has('maxLiveWorkers'))}
          </div>
          <div className="set-v ag-form-v">
            <input
              type="number"
              min={0}
              step={1}
              className="field mono"
              style={{ maxWidth: 108 }}
              aria-label={`${name} 并发上限`}
              value={resetFields.has('maxLiveWorkers') ? '' : workersDraft}
              disabled={isDisabled || (!isGlobal && locked.has('maxLiveWorkers'))}
              placeholder={!isGlobal && globalDef?.maxLiveWorkers ? String(globalDef.maxLiveWorkers) : '4'}
              onChange={(e) => { clearResetField('maxLiveWorkers'); setWorkersDraft(e.target.value); setWorkersDirty(true); }}
            />
          </div>
        </div>

        <div className="set-row ag-form-row is-top">
          <div className="set-k ag-form-k">
            <span>{isGlobal ? '通用环境变量' : '环境变量'}</span>
          </div>
          <div className="set-v ag-form-v">
            <AgentEnvSection
              adapterLabel={name}
              isGlobal={isGlobal}
              isWorker={isWorker}
              disabled={isDisabled}
              existingEnvKeys={existingEnvKeys}
              readableEnv={readableEnv}
              inheritedEnvKeys={inheritedEnvKeys}
              globalEnvKeys={globalEnvKeys}
              globalSecretCount={globalSecretCount}
              draftEnv={draftEnv}
              editingEnvKeys={editingEnvKeys}
              pendingUnsetEnv={pendingUnsetEnv}
              prefillSourceLabel={prefillSource?.label}
              activeCopyKeys={activeCopyKeys}
              manualPendingKeys={manualPendingKeys}
              newEnvKey={newEnvKey}
              newEnvVal={newEnvVal}
              envError={envError}
              onStartEdit={startEditEnv}
              onUpdateEditValue={updateEditEnvValue}
              onCancelEdit={cancelEditEnv}
              onMarkRemove={markRemoveEnv}
              onUndoRemove={undoRemoveEnv}
              onClearStaged={clearStagedEnv}
              onRemoveCopyKey={(k) => setStagedCopyKeys((prev) => prev.filter((x) => x !== k))}
              onRemoveManualKey={(k) => {
                setManualPendingKeys((prev) => prev.filter((x) => x !== k));
                clearStagedEnv(k);
              }}
              onNewEnvKeyChange={(val) => { setNewEnvKey(val); if (envError) setEnvError(''); }}
              onNewEnvValChange={(val) => { setNewEnvVal(val); if (envError) setEnvError(''); }}
              onStageNewEnv={stageNewEnv}
            />
          </div>
        </div>

        {!isGlobal && probe && (
          singleTrack ? (
            <div className="set-row ag-form-row">
              <div className="set-k ag-form-k">
                <span className="ag-form-k-inline">
                  <span>可执行路径</span>
                  {singleTrackLocked && <span className="ag-lock" title="在配置文件中设定"><Lock size={11} /></span>}
                </span>
              </div>
              <div className="set-v ag-form-v">
                <input
                  className="field mono"
                  aria-label={`${name} 可执行路径`}
                  value={binDraft}
                  disabled={singleTrackLocked || isDisabled}
                  placeholder={probe.mainCli || probe.bridgeBin || '自动探测'}
                  onChange={(e) => { setBinDraft(e.target.value); setBinDirty(true); }}
                />
              </div>
            </div>
          ) : (
            <>
              <div className="set-row ag-form-row">
                <div className="set-k ag-form-k">
                  <span className="ag-form-k-inline">
                    <span>CLI 路径</span>
                    {locked.has('mainCliBin') && <span className="ag-lock" title="在配置文件中设定"><Lock size={11} /></span>}
                  </span>
                </div>
                <div className="set-v ag-form-v">
                  <input
                    className="field mono"
                    aria-label={`${name} CLI 路径`}
                    value={mainCliDraft}
                    disabled={locked.has('mainCliBin') || isDisabled}
                    placeholder={probe.mainCli || '自动探测'}
                    onChange={(e) => { setMainCliDraft(e.target.value); setMainCliDirty(true); }}
                  />
                </div>
              </div>
              <div className="set-row ag-form-row">
                <div className="set-k ag-form-k">
                  <span className="ag-form-k-inline">
                    <span>协议桥接路径</span>
                    {locked.has('bin') && <span className="ag-lock" title="在配置文件中设定"><Lock size={11} /></span>}
                  </span>
                </div>
                <div className="set-v ag-form-v">
                  <input
                    className="field mono"
                    aria-label={`${name} 协议桥接路径`}
                    value={binDraft}
                    disabled={locked.has('bin') || isDisabled}
                    placeholder={probe.bridgeBin || '自动探测'}
                    onChange={(e) => { setBinDraft(e.target.value); setBinDirty(true); }}
                  />
                </div>
              </div>
            </>
          )
        )}

        <div className="ag-form-foot">
          <button type="button" className="btn pri sm" disabled={isDisabled} onClick={() => void handleSave()}>
            {actionBusy === 'save' ? '保存中…' : '保存'}
          </button>
        </div>
      </div>
    </div>
  );
}
