import { useEffect, useId, useMemo, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Lock } from 'lucide-react';
import type {
  GlobalAgentDefaultView,
  MachineView,
  SessionAdapter,
  UpdateMachineAgentRequest,
} from '../../generated/protocol';
import { AgentAuthCard, agentDisplayName } from '../../components/AgentAuthCard';
import { OrbitUiInfo } from '../../components/OrbitUiInfo';
import { useAgentAuthFlow } from '../../components/useAgentAuthFlow';
import {
  collectDiscoveredEfforts,
  collectDiscoveredModels,
  effortLabel,
  isReadableAgentEnvValue,
  isSingleTrackAdapter,
  synthesizeFallbackProbe,
  validateAgentEnvKey,
} from '../../lib/agentCaps';
import { api, errMsg, type AgentProbeExt } from '../../lib/api';
import { toast, useResting } from '../../store/useWorkbenchStore';
import { AgentPrefillMenu, buildPrefillSources, type PrefillSourceCandidate } from './AgentPrefillMenu';
import { AgentStatusHeader } from './AgentStatusHeader';
import { AgentEnvSection } from './SettingsAgentsSection';
import { GLOBAL_AGENT_SCOPE } from './settingsHelpers';

export type InheritableField = 'defaultModel' | 'defaultEffort' | 'systemPrompt' | 'maxLiveWorkers';
type FormFieldKey = 'model' | 'effort' | 'prompt' | 'workers' | 'bin' | 'mainCli';
type FieldValues = Record<FormFieldKey, string>;
type FieldDirty = Record<FormFieldKey, boolean>;

const FIELD_KEYS: readonly FormFieldKey[] = ['model', 'effort', 'prompt', 'workers', 'bin', 'mainCli'];
const INHERITABLE_TO_FORM: Record<InheritableField, FormFieldKey> = {
  defaultModel: 'model',
  defaultEffort: 'effort',
  systemPrompt: 'prompt',
  maxLiveWorkers: 'workers',
};
const INHERITABLE_LABELS: Record<InheritableField, string> = {
  defaultModel: '默认模型',
  defaultEffort: '默认思考档位',
  systemPrompt: '附加提示词',
  maxLiveWorkers: '并发上限',
};
const CLEAN_DIRTY: FieldDirty = { model: false, effort: false, prompt: false, workers: false, bin: false, mainCli: false };
const EMPTY_STRING_MAP: Record<string, string> = {};
const EMPTY_STRING_LIST: readonly string[] = [];

export interface NonSecretDraftSnapshot {
  values: FieldValues;
  dirty: FieldDirty;
  resetFields: InheritableField[];
  readableDraftEnv: Record<string, string>;
  pendingUnsetEnv: string[];
}

/** Non-secret form draft cached per `scope::adapter` across tab/scope switches (secrets are NEVER cached). */
export interface AgentFormDraftCache {
  values: FieldValues;
  dirty: FieldDirty;
  resetFields: InheritableField[];
  readableDraftEnv: Record<string, string>;
  pendingUnsetEnv: string[];
  prefillSource: PrefillSourceCandidate | null;
  prefillUndo: NonSecretDraftSnapshot | null;
  copySecretsChecked: boolean;
  stagedCopyKeys: string[];
  manualPendingKeys: string[];
}

function sanitizeReadableDraftEnv(params: {
  draftEnv: ReadonlyMap<string, string>;
  readableEnv: Record<string, string>;
  existingEnvKeys: readonly string[];
  inheritedEnvKeys: readonly string[];
  editingEnvKeys: ReadonlySet<string>;
  isGlobal: boolean;
}): Record<string, string> {
  const { draftEnv, readableEnv, existingEnvKeys, inheritedEnvKeys, editingEnvKeys, isGlobal } = params;
  const out: Record<string, string> = {};
  for (const [k, v] of draftEnv.entries()) {
    if (v.trim() === '') {
      if (
        Object.prototype.hasOwnProperty.call(readableEnv, k) &&
        existingEnvKeys.includes(k) &&
        (isGlobal || !inheritedEnvKeys.includes(k))
      ) {
        out[k] = '';
      }
      continue;
    }
    if (!isReadableAgentEnvValue(k, v)) continue;
    const untouchedOwnReadable =
      editingEnvKeys.has(k) &&
      (isGlobal || !inheritedEnvKeys.includes(k)) &&
      Object.prototype.hasOwnProperty.call(readableEnv, k) &&
      readableEnv[k] === v;
    if (!untouchedOwnReadable) out[k] = v;
  }
  return out;
}

interface DraftSnapshot {
  values: FieldValues;
  dirty: FieldDirty;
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
  cachedDraft?: AgentFormDraftCache;
  cachedDraftRev?: number;
  onDraftChange?: (cacheKey: string, draft: AgentFormDraftCache | null, expectedRev?: number) => number;
  onRefreshAgents: () => void;
}

export function AgentDetailPane({
  scope,
  adapter,
  machine,
  machines,
  globalDefaults,
  cachedDraft,
  cachedDraftRev,
  onDraftChange,
  onRefreshAgents,
}: AgentDetailPaneProps) {
  const qc = useQueryClient();
  const resting = useResting();
  const modelListId = useId();
  const cacheKey = `${scope}::${adapter}`;
  const isGlobal = scope === GLOBAL_AGENT_SCOPE || !machine;
  const globalDef = globalDefaults[adapter];
  const isWorker = !isGlobal && machine.role === 'worker';
  const probe: AgentProbeExt | undefined = isGlobal
    ? undefined
    : ((machine.agents?.find((a) => a.adapter === adapter) ??
        synthesizeFallbackProbe(adapter, globalDef, isWorker)) as AgentProbeExt);

  const name = agentDisplayName(adapter);
  const singleTrack = isSingleTrackAdapter(adapter);
  const supportsInAppAuth = !isGlobal && (machine?.runnerCapabilities ?? []).includes('agent_auth.v1');
  const locked = new Set(probe?.lockedFields ?? []);
  const singleTrackLocked = locked.has('bin') || locked.has('mainCliBin');

  const inheritedSet = new Set(probe?.inheritedFields ?? []);
  const overriddenSet = new Set(probe?.overriddenFields ?? []);
  const existingEnvKeys = (isGlobal ? globalDef?.envKeys : probe?.envKeys) ?? EMPTY_STRING_LIST;
  const readableEnv = (isGlobal ? globalDef?.readableEnv : probe?.readableEnv) ?? EMPTY_STRING_MAP;
  const inheritedEnvKeys = (!isGlobal ? probe?.inheritedEnvKeys : undefined) ?? EMPTY_STRING_LIST;
  const globalEnvKeys = globalDef?.envKeys ?? EMPTY_STRING_LIST;
  const globalSecretCount = globalEnvKeys.filter(
    (k) => !Object.prototype.hasOwnProperty.call(globalDef?.readableEnv ?? {}, k),
  ).length;

  const currentValues: FieldValues = useMemo(
    () => ({
      model: isGlobal ? (globalDef?.defaultModel ?? '') : (probe?.defaultModel ?? ''),
      effort: isGlobal ? (globalDef?.defaultEffort ?? '') : (probe?.defaultEffort ?? ''),
      prompt: isGlobal ? (globalDef?.systemPrompt ?? '') : (probe?.systemPrompt ?? ''),
      workers: isGlobal
        ? (globalDef?.maxLiveWorkers ? String(globalDef.maxLiveWorkers) : '')
        : (probe?.maxLiveWorkers ? String(probe.maxLiveWorkers) : ''),
      bin: probe ? (singleTrack ? (probe.mainCli || probe.bridgeBin || '') : (probe.bridgeBin ?? '')) : '',
      mainCli: probe?.mainCli ?? '',
    }),
    [
      isGlobal,
      globalDef?.defaultModel,
      globalDef?.defaultEffort,
      globalDef?.systemPrompt,
      globalDef?.maxLiveWorkers,
      probe?.defaultModel,
      probe?.defaultEffort,
      probe?.systemPrompt,
      probe?.maxLiveWorkers,
      probe?.mainCli,
      probe?.bridgeBin,
      singleTrack,
    ],
  );

  const [saving, setSaving] = useState(false);

  const [form, setForm] = useState<{ values: FieldValues; dirty: FieldDirty }>(() => {
    if (!cachedDraft) return { values: { ...currentValues }, dirty: { ...CLEAN_DIRTY } };
    const values = { ...currentValues };
    for (const k of FIELD_KEYS) {
      if (cachedDraft.dirty[k]) values[k] = cachedDraft.values[k];
    }
    return { values, dirty: { ...cachedDraft.dirty } };
  });
  const [resetFields, setResetFields] = useState<Set<InheritableField>>(() => new Set(cachedDraft?.resetFields ?? []));

  // Ephemeral in-memory env state — secrets NEVER persisted to localStorage or cached across switches.
  const [draftEnv, setDraftEnv] = useState<Map<string, string>>(
    () => new Map(Object.entries(cachedDraft?.readableDraftEnv ?? {})),
  );
  const [editingEnvKeys, setEditingEnvKeys] = useState<Set<string>>(() => new Set());
  const [pendingUnsetEnv, setPendingUnsetEnv] = useState<Set<string>>(() => new Set(cachedDraft?.pendingUnsetEnv ?? []));
  const [newEnvKey, setNewEnvKey] = useState('');
  const [newEnvVal, setNewEnvVal] = useState('');
  const [envError, setEnvError] = useState('');

  // Cross-machine / global prefill state with full pre-prefill undo snapshot.
  const [prefillSource, setPrefillSource] = useState<PrefillSourceCandidate | null>(() => cachedDraft?.prefillSource ?? null);
  const [copySecretsChecked, setCopySecretsChecked] = useState(() => cachedDraft?.copySecretsChecked ?? true);
  const [stagedCopyKeys, setStagedCopyKeys] = useState<string[]>(() => cachedDraft?.stagedCopyKeys ?? []);
  const [manualPendingKeys, setManualPendingKeys] = useState<string[]>(() => cachedDraft?.manualPendingKeys ?? []);
  const prefillUndoRef = useRef<DraftSnapshot | null>(
    cachedDraft?.prefillUndo
      ? {
          values: { ...cachedDraft.prefillUndo.values },
          dirty: { ...cachedDraft.prefillUndo.dirty },
          resetFields: new Set(cachedDraft.prefillUndo.resetFields),
          draftEnv: new Map(Object.entries(cachedDraft.prefillUndo.readableDraftEnv)),
          editingEnvKeys: new Set(),
          pendingUnsetEnv: new Set(cachedDraft.prefillUndo.pendingUnsetEnv),
          newEnvKey: '',
          newEnvVal: '',
        }
      : null,
  );
  const lastSyncedDraftRevRef = useRef<number>(cachedDraftRev ?? 0);

  const auth = useAgentAuthFlow({
    isGlobal,
    machine,
    adapter,
    probe,
    supportsInAppAuth,
    onRefreshDone: onRefreshAgents,
  });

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

  // Synchronize untouched fields whenever server probe/defaults refresh.
  useEffect(() => {
    setForm((prev) => {
      let changed = false;
      const nextValues = { ...prev.values };
      for (const k of FIELD_KEYS) {
        if (!prev.dirty[k] && nextValues[k] !== currentValues[k]) {
          nextValues[k] = currentValues[k];
          changed = true;
        }
      }
      return changed ? { values: nextValues, dirty: prev.dirty } : prev;
    });
  }, [currentValues]);

  // Wipe ephemeral secret inputs on unmount / scope switch.
  useEffect(() => {
    return () => {
      prefillUndoRef.current = null;
      setNewEnvKey('');
      setNewEnvVal('');
      setEnvError('');
    };
  }, [machine?.machineId, adapter]);

  // Sync non-secret draft cache to parent SettingsAgentsSection so switching tabs never drops unsaved edits,
  // never re-enables abandoned source secrets, and never caches sensitive URLs or secrets.
  useEffect(() => {
    if (!onDraftChange) return;
    const readableDraftEnv = sanitizeReadableDraftEnv({
      draftEnv,
      readableEnv,
      existingEnvKeys,
      inheritedEnvKeys,
      editingEnvKeys,
      isGlobal,
    });
    const anyFieldDirty = FIELD_KEYS.some((k) => form.dirty[k]);
    const hasAnyCacheable =
      anyFieldDirty ||
      resetFields.size > 0 ||
      Object.keys(readableDraftEnv).length > 0 ||
      pendingUnsetEnv.size > 0 ||
      prefillSource !== null;
    if (!hasAnyCacheable) {
      lastSyncedDraftRevRef.current = onDraftChange(cacheKey, null, lastSyncedDraftRevRef.current);
      return;
    }
    const cachedCopyKeys = [...effectiveCopyKeys];
    const cachedManualKeys = [...manualPendingKeys];
    for (const k of prefillSource?.secretEnvKeys ?? []) {
      if (
        !cachedCopyKeys.includes(k) &&
        !cachedManualKeys.includes(k) &&
        !pendingUnsetEnv.has(k) &&
        (editingEnvKeys.has(k) || draftEnv.has(k))
      ) {
        cachedManualKeys.push(k);
      }
    }
    const undoSnap = prefillUndoRef.current;
    const prefillUndo: NonSecretDraftSnapshot | null =
      prefillSource && undoSnap
        ? {
            values: { ...undoSnap.values },
            dirty: { ...undoSnap.dirty },
            resetFields: [...undoSnap.resetFields],
            readableDraftEnv: sanitizeReadableDraftEnv({
              draftEnv: undoSnap.draftEnv,
              readableEnv,
              existingEnvKeys,
              inheritedEnvKeys,
              editingEnvKeys: undoSnap.editingEnvKeys,
              isGlobal,
            }),
            pendingUnsetEnv: [...undoSnap.pendingUnsetEnv],
          }
        : null;
    lastSyncedDraftRevRef.current = onDraftChange(cacheKey, {
      values: { ...form.values },
      dirty: { ...form.dirty },
      resetFields: [...resetFields],
      readableDraftEnv,
      pendingUnsetEnv: [...pendingUnsetEnv],
      prefillSource,
      prefillUndo,
      copySecretsChecked: copySecretsChecked && cachedCopyKeys.length > 0,
      stagedCopyKeys: cachedCopyKeys,
      manualPendingKeys: cachedManualKeys,
    });
  }, [
    onDraftChange,
    cacheKey,
    isGlobal,
    existingEnvKeys,
    inheritedEnvKeys,
    editingEnvKeys,
    form,
    resetFields,
    draftEnv,
    readableEnv,
    pendingUnsetEnv,
    prefillSource,
    copySecretsChecked,
    effectiveCopyKeys,
    manualPendingKeys,
  ]);

  const discoveredModels = useMemo(
    () => collectDiscoveredModels(machines, adapter, form.values.model, isGlobal ? undefined : machine),
    [machines, adapter, form.values.model, isGlobal, machine],
  );
  const discoveredEfforts = useMemo(
    () => collectDiscoveredEfforts(machines, adapter, machine, form.values.effort),
    [machines, adapter, machine, form.values.effort],
  );
  const prefillSources = useMemo(
    () => buildPrefillSources({ targetScope: scope, targetOs: machine?.os, adapter, globalDefaults, machines }),
    [scope, machine?.os, adapter, globalDefaults, machines],
  );

  const unavailableModels = (!isGlobal ? probe?.unavailableModels : undefined) ?? EMPTY_STRING_MAP;
  const unavailableEntries = Object.entries(unavailableModels);
  const activeModelKey = (resetFields.has('defaultModel') ? (globalDef?.defaultModel ?? '') : form.values.model).trim();
  const activeModelUnavailableReason =
    activeModelKey && Object.prototype.hasOwnProperty.call(unavailableModels, activeModelKey)
      ? unavailableModels[activeModelKey]
      : '';

  const updateField = (key: FormFieldKey, val: string, inheritable?: InheritableField) => {
    if (inheritable) {
      setResetFields((prev) => {
        if (!prev.has(inheritable)) return prev;
        const next = new Set(prev);
        next.delete(inheritable);
        return next;
      });
    }
    setForm((prev) => ({
      values: { ...prev.values, [key]: val },
      dirty: { ...prev.dirty, [key]: val !== currentValues[key] },
    }));
  };

  const markResetToDefault = (field: InheritableField) => {
    const key = INHERITABLE_TO_FORM[field];
    if (!overriddenSet.has(field)) {
      setResetFields((prev) => {
        if (!prev.has(field)) return prev;
        const next = new Set(prev);
        next.delete(field);
        return next;
      });
      setForm((prev) => ({
        values: { ...prev.values, [key]: currentValues[key] },
        dirty: { ...prev.dirty, [key]: false },
      }));
      return;
    }
    const globalFallback =
      field === 'defaultModel'
        ? (globalDef?.defaultModel ?? '')
        : field === 'defaultEffort'
          ? (globalDef?.defaultEffort ?? '')
          : field === 'systemPrompt'
            ? (globalDef?.systemPrompt ?? '')
            : (globalDef?.maxLiveWorkers ? String(globalDef.maxLiveWorkers) : '');
    setResetFields((prev) => new Set(prev).add(field));
    setForm((prev) => ({
      values: { ...prev.values, [key]: globalFallback },
      dirty: { ...prev.dirty, [key]: true },
    }));
  };

  const selectPrefillSource = (src: PrefillSourceCandidate) => {
    const base: DraftSnapshot = prefillUndoRef.current ?? {
      values: { ...form.values },
      dirty: { ...form.dirty },
      resetFields: new Set(resetFields),
      draftEnv: new Map(draftEnv),
      editingEnvKeys: new Set(editingEnvKeys),
      pendingUnsetEnv: new Set(pendingUnsetEnv),
      newEnvKey,
      newEnvVal,
    };
    prefillUndoRef.current = base;

    const nextValues = { ...base.values };
    const nextDirty = { ...base.dirty };
    const nextReset = new Set(base.resetFields);
    const nextDraftEnv = new Map(base.draftEnv);
    const nextEditing = new Set(base.editingEnvKeys);
    const nextUnset = new Set(base.pendingUnsetEnv);

    const applyField = (k: FormFieldKey, val: string | undefined, inheritable?: InheritableField, isLocked = false) => {
      if (val !== undefined && !isLocked) {
        if (inheritable) nextReset.delete(inheritable);
        nextValues[k] = val;
        nextDirty[k] = true;
      }
    };
    applyField('model', src.defaultModel, 'defaultModel');
    applyField('effort', src.defaultEffort, 'defaultEffort');
    applyField('prompt', src.systemPrompt, 'systemPrompt');
    applyField(
      'workers',
      src.maxLiveWorkers !== undefined ? String(src.maxLiveWorkers) : undefined,
      'maxLiveWorkers',
      locked.has('maxLiveWorkers'),
    );
    if (!isGlobal) {
      if (singleTrack) {
        applyField('bin', src.mainCliBin || src.bin || undefined, undefined, singleTrackLocked);
      } else {
        applyField('mainCli', src.mainCliBin || undefined, undefined, locked.has('mainCliBin'));
        applyField('bin', src.bin || undefined, undefined, locked.has('bin'));
      }
    }
    for (const [k, v] of Object.entries(src.readableEnv)) {
      nextDraftEnv.set(k, v);
      nextUnset.delete(k);
    }
    for (const k of src.secretEnvKeys) {
      nextDraftEnv.delete(k);
      nextEditing.delete(k);
      nextUnset.delete(k);
    }
    setForm({ values: nextValues, dirty: nextDirty });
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
    setDraftEnv((prev) => { const next = new Map(prev); for (const k of secretSet) next.delete(k); return next; });
    setEditingEnvKeys((prev) => { const next = new Set(prev); for (const k of secretSet) next.delete(k); return next; });
    setPendingUnsetEnv((prev) => { const next = new Set(prev); for (const k of secretSet) next.delete(k); return next; });
    if (secretSet.has(newEnvKey.trim())) { setNewEnvKey(''); setNewEnvVal(''); }
    setStagedCopyKeys(checked ? [...prefillSource.secretEnvKeys] : []);
    setManualPendingKeys(checked ? [] : [...prefillSource.secretEnvKeys]);
    setEnvError('');
  };

  const undoPrefill = () => {
    const snap = prefillUndoRef.current;
    if (snap) {
      setForm({ values: { ...snap.values }, dirty: { ...snap.dirty } });
      setResetFields(new Set(snap.resetFields));
      setDraftEnv(new Map(snap.draftEnv));
      setEditingEnvKeys(new Set(snap.editingEnvKeys));
      setPendingUnsetEnv(new Set(snap.pendingUnsetEnv));
      setNewEnvKey(snap.newEnvKey);
      setNewEnvVal(snap.newEnvVal);
      prefillUndoRef.current = null;
    } else {
      setForm({ values: { ...currentValues }, dirty: { ...CLEAN_DIRTY } });
      setResetFields(new Set());
      setDraftEnv(new Map());
      setEditingEnvKeys(new Set());
      setPendingUnsetEnv(new Set());
    }
    setPrefillSource(null);
    setStagedCopyKeys([]);
    setManualPendingKeys([]);
    setCopySecretsChecked(true);
    setEnvError('');
  };

  const clearMatchingPendingInput = (key: string) => {
    if (newEnvKey.trim() === key) { setNewEnvKey(''); setNewEnvVal(''); }
  };

  const startEditEnv = (key: string, initialValue?: string) => {
    clearMatchingPendingInput(key);
    setPendingUnsetEnv((prev) => { if (!prev.has(key)) return prev; const next = new Set(prev); next.delete(key); return next; });
    setEditingEnvKeys((prev) => new Set(prev).add(key));
    if (initialValue !== undefined && !draftEnv.has(key)) {
      setDraftEnv((prev) => new Map(prev).set(key, initialValue));
    }
    setEnvError('');
  };

  const updateEditEnvValue = (key: string, val: string) => {
    clearMatchingPendingInput(key);
    const canClearReadableToUnset =
      Object.prototype.hasOwnProperty.call(readableEnv, key) &&
      existingEnvKeys.includes(key) &&
      (isGlobal || !inheritedEnvKeys.includes(key));
    setDraftEnv((prev) => {
      const next = new Map(prev);
      if (val === '') {
        if (canClearReadableToUnset) next.set(key, '');
        else next.delete(key);
      } else {
        next.set(key, val);
      }
      return next;
    });
  };

  const cancelEditEnv = (key: string) => {
    clearMatchingPendingInput(key);
    setEditingEnvKeys((prev) => { if (!prev.has(key)) return prev; const next = new Set(prev); next.delete(key); return next; });
    setDraftEnv((prev) => { if (!prev.has(key)) return prev; const next = new Map(prev); next.delete(key); return next; });
  };

  const markRemoveEnv = (key: string) => {
    cancelEditEnv(key);
    setStagedCopyKeys((prev) => prev.filter((k) => k !== key));
    setManualPendingKeys((prev) => prev.filter((k) => k !== key));
    if (existingEnvKeys.includes(key)) setPendingUnsetEnv((prev) => new Set(prev).add(key));
    setEnvError('');
  };

  const undoRemoveEnv = (key: string) => {
    clearMatchingPendingInput(key);
    setPendingUnsetEnv((prev) => { if (!prev.has(key)) return prev; const next = new Set(prev); next.delete(key); return next; });
    setEnvError('');
  };

  const clearStagedEnv = (key: string) => {
    clearMatchingPendingInput(key);
    setDraftEnv((prev) => { if (!prev.has(key)) return prev; const next = new Map(prev); next.delete(key); return next; });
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

  const clearedReadableEnvKeys = useMemo(() => {
    const out: string[] = [];
    for (const [k, v] of draftEnv.entries()) {
      if (
        v.trim() === '' &&
        Object.prototype.hasOwnProperty.call(readableEnv, k) &&
        existingEnvKeys.includes(k) &&
        (isGlobal || !inheritedEnvKeys.includes(k))
      ) {
        out.push(k);
      }
    }
    return out;
  }, [draftEnv, readableEnv, existingEnvKeys, isGlobal, inheritedEnvKeys]);

  const dirtyLabels = useMemo(() => {
    const labels: string[] = [];
    if (form.dirty.model) labels.push('默认模型');
    if (form.dirty.effort) labels.push('思考档位');
    if (form.dirty.prompt) labels.push('附加提示词');
    if (form.dirty.workers) labels.push('并发上限');
    if (!isGlobal && (form.dirty.bin || form.dirty.mainCli)) labels.push('可执行路径');
    const hasEnvEdit =
      [...draftEnv.entries()].some(([k, v]) => {
        if (v.trim() === '') return clearedReadableEnvKeys.includes(k);
        if (
          editingEnvKeys.has(k) &&
          (isGlobal || !inheritedEnvKeys.includes(k)) &&
          Object.prototype.hasOwnProperty.call(readableEnv, k) &&
          readableEnv[k] === v
        ) {
          return false;
        }
        return true;
      }) ||
      pendingUnsetEnv.size > 0 ||
      effectiveCopyKeys.length > 0 ||
      (newEnvKey.trim().length > 0 && newEnvVal.length > 0);
    if (hasEnvEdit) labels.push('环境变量');
    return labels;
  }, [
    form.dirty,
    isGlobal,
    draftEnv,
    clearedReadableEnvKeys,
    editingEnvKeys,
    inheritedEnvKeys,
    readableEnv,
    pendingUnsetEnv,
    effectiveCopyKeys,
    newEnvKey,
    newEnvVal,
  ]);
  const hasDirty = dirtyLabels.length > 0;
  const hasPendingInput = hasDirty || newEnvKey.trim().length > 0 || newEnvVal.length > 0;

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
    const unsetSet = new Set<string>(pendingUnsetEnv);
    for (const k of clearedReadableEnvKeys) unsetSet.add(k);

    for (const [k, v] of draftEnv.entries()) {
      if (!unsetSet.has(k) && !activeCopySet.has(k) && v !== '') setEnvMap.set(k, v);
    }
    if (pendingKey && newEnvVal !== '') {
      activeCopySet.delete(pendingKey);
      unsetSet.delete(pendingKey);
      setEnvMap.set(pendingKey, newEnvVal);
    }
    for (const k of setEnvMap.keys()) {
      const keyErr = validateAgentEnvKey(k);
      if (keyErr) { setEnvError(keyErr); return; }
    }

    const unsetEnv = [...unsetSet].filter((k) => existingEnvKeys.includes(k) && !setEnvMap.has(k));
    const finalCopyKeys = [...activeCopySet].filter((k) => !setEnvMap.has(k) && !unsetSet.has(k));

    const req: UpdateMachineAgentRequest = {};
    if (form.dirty.model) req.defaultModel = resetFields.has('defaultModel') ? '' : form.values.model.trim();
    if (form.dirty.effort) req.defaultEffort = resetFields.has('defaultEffort') ? '' : form.values.effort.trim();
    if (form.dirty.prompt) req.systemPrompt = resetFields.has('systemPrompt') ? '' : form.values.prompt.trim();
    if (form.dirty.workers && !locked.has('maxLiveWorkers')) {
      if (resetFields.has('maxLiveWorkers')) req.maxLiveWorkers = 0;
      else {
        const w = Number(form.values.workers.trim());
        req.maxLiveWorkers = Number.isFinite(w) && w > 0 ? Math.round(w) : 0;
      }
    }
    if (!isGlobal) {
      if (singleTrack) {
        if (form.dirty.bin && !singleTrackLocked) {
          const trimmed = form.values.bin.trim();
          req.bin = trimmed;
          req.mainCliBin = trimmed;
        }
      } else {
        if (form.dirty.mainCli && !locked.has('mainCliBin')) req.mainCliBin = form.values.mainCli.trim();
        if (form.dirty.bin && !locked.has('bin')) req.bin = form.values.bin.trim();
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

    const submittedDraftRev = lastSyncedDraftRevRef.current;
    setSaving(true);
    try {
      if (isGlobal || !machine) {
        const nextDefaults = await api.updateGlobalAgentDefault(adapter, req);
        qc.setQueryData(['agent-defaults'], nextDefaults);
      } else {
        await api.updateMachineAgent(machine.machineId, adapter, req);
      }
      lastSyncedDraftRevRef.current = onDraftChange?.(cacheKey, null, submittedDraftRev) ?? 0;
      if (auth.mountedRef.current) {
        prefillUndoRef.current = null;
        setForm((prev) => ({ values: { ...prev.values }, dirty: { ...CLEAN_DIRTY } }));
        setDraftEnv(new Map());
        setEditingEnvKeys(new Set());
        setPendingUnsetEnv(new Set());
        setNewEnvKey('');
        setNewEnvVal('');
        setEnvError('');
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
      if (auth.mountedRef.current) setSaving(false);
    }
  };

  const isDisabled = resting || saving;

  const renderFieldOrigin = (field: InheritableField, dirty: boolean, hasResetTarget: boolean) => {
    if (isGlobal) return null;
    if (resetFields.has(field)) return <span className="ag-origin-note">待恢复为通用默认</span>;
    if (!dirty && inheritedSet.has(field)) return <span className="ag-origin-note">继承自通用默认</span>;
    if (hasResetTarget && (overriddenSet.has(field) || (dirty && inheritedSet.has(field)))) {
      return (
        <button
          type="button"
          className="lk ag-reset-btn"
          disabled={isDisabled}
          aria-label={`恢复${INHERITABLE_LABELS[field]}为通用默认`}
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
      <AgentStatusHeader
        scope={scope}
        isGlobal={isGlobal}
        machine={machine}
        adapter={adapter}
        name={name}
        probe={probe}
        activeModelKey={activeModelKey}
        disabled={isDisabled}
        authOpen={auth.authOpen}
        mountedRef={auth.mountedRef}
        opSeqRef={auth.opSeqRef}
        existingEnvKeys={existingEnvKeys}
        readableEnv={readableEnv}
        prefillSources={prefillSources}
        onSelectPrefillSource={selectPrefillSource}
        onStartAuth={auth.startAuthFlow}
        onCancelAuth={auth.cancelAuthFlow}
        onRefreshAgents={onRefreshAgents}
      />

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

      {!isGlobal && prefillSources.length > 0 && (
        <div style={{ display: 'flex', alignItems: 'center', justifyContent: 'space-between', gap: 8 }}>
          <span className="faint" style={{ fontSize: 11 }}>
            配置表单（修改后点击底部保存生效）
          </span>
          <AgentPrefillMenu
            targetScope={scope}
            sources={prefillSources}
            disabled={isDisabled}
            onSelectSource={selectPrefillSource}
          />
        </div>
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
                {copySecretsChecked && effectiveCopyKeys.length > 0
                  ? `同时沿用源配置的 ${effectiveCopyKeys.length} 项已存密钥（服务端内部复制，零明文回显）`
                  : `已沿用 0 / ${prefillSource.secretEnvKeys.length} 项源密钥（勾选可重新沿用，服务端内部复制）`}
              </span>
            </label>
          )}
        </div>
      )}

      <div className="ag-form">
        <div className="set-row ag-form-row">
          <div className="set-k ag-form-k">
            <span className="ag-form-k-inline">
              <label htmlFor={`${modelListId}-in`}>默认模型</label>
              {unavailableEntries.length > 0 && (
                <OrbitUiInfo
                  label="已排除的不可用模型"
                  info={`以下模型在当前机器上不可用，已从候选列表排除：\n${unavailableEntries
                    .map(([m, reason]) => `\`${m}\`：${reason}`)
                    .join('\n')}`}
                />
              )}
            </span>
            {renderFieldOrigin('defaultModel', form.dirty.model, true)}
          </div>
          <div className="set-v ag-form-v">
            <input
              id={`${modelListId}-in`}
              list={discoveredModels.length > 0 ? modelListId : undefined}
              className="field"
              aria-label={`${name} 默认模型`}
              value={resetFields.has('defaultModel') ? '' : form.values.model}
              disabled={isDisabled}
              placeholder={
                !isGlobal && globalDef?.defaultModel
                  ? `通用默认（${globalDef.defaultModel}）`
                  : '跟随系统默认（支持手输或下拉选择）'
              }
              onChange={(e) => updateField('model', e.target.value, 'defaultModel')}
            />
            {discoveredModels.length > 0 && (
              <datalist id={modelListId}>
                {discoveredModels.map((m) => <option key={m} value={m} />)}
              </datalist>
            )}
            {activeModelUnavailableReason && (
              <div className="ag-field-note" style={{ color: 'var(--warn)', marginTop: 4 }}>
                当前模型在目标机器不可用：{activeModelUnavailableReason}
              </div>
            )}
          </div>
        </div>

        <div className="set-row ag-form-row">
          <div className="set-k ag-form-k">
            <span>默认思考档位</span>
            {renderFieldOrigin('defaultEffort', form.dirty.effort, true)}
          </div>
          <div className="set-v ag-form-v">
            <div className="seg set-seg" role="radiogroup" aria-label={`${name} 默认思考档位`}>
              <button
                type="button"
                role="radio"
                aria-checked={!resetFields.has('defaultEffort') && form.values.effort === ''}
                className={!resetFields.has('defaultEffort') && form.values.effort === '' ? 'on' : ''}
                disabled={isDisabled}
                onClick={() => updateField('effort', '', 'defaultEffort')}
              >
                不指定
              </button>
              {discoveredEfforts.map((eff) => {
                const active = !resetFields.has('defaultEffort') && form.values.effort === eff;
                return (
                  <button
                    key={eff}
                    type="button"
                    role="radio"
                    aria-checked={active}
                    className={active ? 'on' : ''}
                    disabled={isDisabled}
                    onClick={() => updateField('effort', eff, 'defaultEffort')}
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
            {renderFieldOrigin('systemPrompt', form.dirty.prompt, true)}
          </div>
          <div className="set-v ag-form-v">
            <textarea
              id={`${modelListId}-prompt`}
              className="field ag-prompt-area"
              rows={4}
              aria-label={`${name} Agent 附加提示词`}
              value={resetFields.has('systemPrompt') ? '' : form.values.prompt}
              disabled={isDisabled}
              placeholder="为该 Agent 追加通用指令（与项目提示词叠加生效）"
              onChange={(e) => updateField('prompt', e.target.value, 'systemPrompt')}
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
            {renderFieldOrigin('maxLiveWorkers', form.dirty.workers, !locked.has('maxLiveWorkers'))}
          </div>
          <div className="set-v ag-form-v">
            <input
              type="number"
              min={0}
              step={1}
              className="field mono"
              style={{ maxWidth: 108 }}
              aria-label={`${name} 并发上限`}
              value={resetFields.has('maxLiveWorkers') ? '' : form.values.workers}
              disabled={isDisabled || (!isGlobal && locked.has('maxLiveWorkers'))}
              placeholder={!isGlobal && globalDef?.maxLiveWorkers ? String(globalDef.maxLiveWorkers) : '4'}
              onChange={(e) => updateField('workers', e.target.value, 'maxLiveWorkers')}
            />
          </div>
        </div>

        <div className="set-row ag-form-row is-top">
          <div className="set-k ag-form-k">
            <span className="ag-form-k-inline">
              <span>{isGlobal ? '通用环境变量' : '环境变量'}</span>
              {!isGlobal && isWorker && (
                <OrbitUiInfo
                  label="仅执行机器环境变量规则"
                  info={
                    globalSecretCount > 0
                      ? `仅执行机器不自动继承通用密钥（通用默认含 ${globalSecretCount} 项密钥）；如需复用，可通过上方「从其他配置预填」显式导入。`
                      : '仅执行机器不自动继承通用密钥；如需复用，可通过上方「从其他配置预填」显式导入。'
                  }
                />
              )}
            </span>
          </div>
          <div className="set-v ag-form-v">
            <AgentEnvSection
              adapterLabel={name}
              isGlobal={isGlobal}
              disabled={isDisabled}
              existingEnvKeys={existingEnvKeys}
              readableEnv={readableEnv}
              inheritedEnvKeys={inheritedEnvKeys}
              globalEnvKeys={globalEnvKeys}
              draftEnv={draftEnv}
              editingEnvKeys={editingEnvKeys}
              pendingUnsetEnv={pendingUnsetEnv}
              prefillSourceLabel={prefillSource?.label}
              activeCopyKeys={effectiveCopyKeys}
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
                  value={form.values.bin}
                  disabled={singleTrackLocked || isDisabled}
                  placeholder={probe.mainCli || probe.bridgeBin || '自动探测'}
                  onChange={(e) => updateField('bin', e.target.value)}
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
                    value={form.values.mainCli}
                    disabled={locked.has('mainCliBin') || isDisabled}
                    placeholder={probe.mainCli || '自动探测'}
                    onChange={(e) => updateField('mainCli', e.target.value)}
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
                    value={form.values.bin}
                    disabled={locked.has('bin') || isDisabled}
                    placeholder={probe.bridgeBin || '自动探测'}
                    onChange={(e) => updateField('bin', e.target.value)}
                  />
                </div>
              </div>
            </>
          )
        )}

        <div className="ag-form-foot" style={{ alignItems: 'center', justifyContent: hasDirty ? 'space-between' : 'flex-end' }}>
          {hasDirty && (
            <span className="muted" data-unsaved-hint="true" style={{ fontSize: 11.5 }}>
              未保存更改：{dirtyLabels.join('、')}
            </span>
          )}
          <button
            type="button"
            className={hasDirty ? 'btn pri sm' : 'btn ghost sm'}
            disabled={isDisabled || !hasPendingInput}
            onClick={() => void handleSave()}
          >
            {saving ? '保存中…' : '保存'}
          </button>
        </div>
      </div>
    </div>
  );
}
