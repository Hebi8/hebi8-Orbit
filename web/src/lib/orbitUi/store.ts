import { useSyncExternalStore } from 'react';
import { isPreview, workspaceKey } from '../../preview/mode';
import { ApiError, api, assertWorkWrite, errMsg } from '../api';
import { toast } from '../../store/useWorkbenchStore';
import {
  ORBIT_UI_ACTION_COALESCE_MS,
  ORBIT_UI_DISCRETE_DEBOUNCE_MS,
  ORBIT_UI_MAX_BYTES,
  ORBIT_UI_MAX_ENTRIES,
  ORBIT_UI_STORAGE_KEY_BASE,
  clampOrbitUiValueBytes,
  clampStepNumber,
  compareOrbitUiOrder,
  makeOrbitUiDeliveryScopeKey,
  makeOrbitUiGroupScopeKey,
  makeOrbitUiMessageScopeKey,
  utf8ByteLength,
  type OrbitUiDeliveryChannel,
  type OrbitUiDeliveryStatus,
  type OrbitUiMessageOrder,
  type OrbitUiMode,
  type OrbitUiOption,
  type OrbitUiStoreSnapshot,
  type OrbitUiTaskChannel,
  type OrbitUiValue,
  type OrbitUiValueConstraint,
  type StagedOrbitUiAdjustment,
} from './types';

const STATUS_FADE_MS = 2400;
const STATUS_ERROR_FADE_MS = 3500;

interface StoredScopeEntry {
  values: Record<string, OrbitUiValue>;
  latestOrder?: OrbitUiMessageOrder;
  updatedAt: number;
}

interface PendingDeliveryEntry {
  controlId: string;
  label: string;
  displayValue: string;
  rawValue?: OrbitUiValue;
  updatedAt: number;
}

interface PendingDeliveryBucket {
  taskId: string;
  rootMessageId: string;
  channel: OrbitUiDeliveryChannel;
  entries: Map<string, PendingDeliveryEntry>;
  actionNote?: { label: string; payload?: string };
  contextSnapshot?: PendingDeliveryEntry[];
  timer: ReturnType<typeof setTimeout> | null;
}

// ============================================================================
// Formatting Helpers
// ============================================================================

export function formatOrbitUiValue(
  value: OrbitUiValue,
  opts?: { unit?: string; options?: readonly OrbitUiOption[] },
): string {
  if (typeof value === 'boolean') return value ? '开启' : '关闭';
  if (typeof value === 'number') {
    return opts?.unit ? `${value} ${opts.unit}` : String(value);
  }
  if (Array.isArray(value)) {
    if (value.length === 0) return '无';
    const labelMap = new Map(opts?.options?.map((o) => [o.value, o.label]) ?? []);
    return value.map((v) => labelMap.get(v) ?? v).join('、');
  }
  const matched = opts?.options?.find((o) => o.value === value);
  return matched ? matched.label : value;
}

export function formatStagedOrbitUiAdjustments(items: readonly StagedOrbitUiAdjustment[]): string {
  if (items.length === 0) return '';
  const lines = items.map((item) => `- ${item.label}: ${item.displayValue}`);
  return `[界面交互调整]\n${lines.join('\n')}`;
}

function formatDeliveryPayload(
  entries: readonly PendingDeliveryEntry[],
  actionNote?: { label: string; payload?: string },
): string {
  const lines = entries.map((e) => `- ${e.label}: ${e.displayValue}`);
  if (actionNote) {
    const head =
      actionNote.payload && actionNote.payload !== actionNote.label
        ? `[界面交互操作] ${actionNote.label}（${actionNote.payload}）`
        : `[界面交互操作] ${actionNote.label}`;
    return lines.length > 0 ? `${head}\n${lines.join('\n')}` : head;
  }
  if (lines.length === 0) return '';
  return `[界面交互调整]\n${lines.join('\n')}`;
}

export function resolveConstrainedValue<T extends OrbitUiValue>(
  candidate: OrbitUiValue | undefined,
  defaultValue: T,
  constraint?: OrbitUiValueConstraint,
): T | undefined {
  if (candidate === undefined) return undefined;
  if (typeof defaultValue === 'boolean') {
    return typeof candidate === 'boolean' ? (candidate as T) : undefined;
  }
  if (typeof defaultValue === 'number') {
    if (typeof candidate !== 'number' || !Number.isFinite(candidate)) return undefined;
    if (
      constraint?.min !== undefined ||
      constraint?.max !== undefined ||
      constraint?.step !== undefined
    ) {
      return clampStepNumber(candidate, constraint.min, constraint.max, constraint.step) as T;
    }
    return candidate as T;
  }
  if (Array.isArray(defaultValue)) {
    if (!Array.isArray(candidate)) return undefined;
    const options = constraint?.options;
    if (!options) return [...candidate] as T;
    const valid = new Set(options.map((o) => o.value));
    const filtered = candidate.filter((v) => typeof v === 'string' && valid.has(v));
    return [...new Set(filtered)] as T;
  }
  if (typeof defaultValue === 'string') {
    if (typeof candidate !== 'string') return undefined;
    const options = constraint?.options;
    if (options && options.length > 0) {
      return options.some((o) => o.value === candidate) ? (candidate as T) : undefined;
    }
    return candidate as T;
  }
  return undefined;
}

const NON_FALLBACK_INJECT_CODES = new Set([
  'CURFEW_ACTIVE',
  'OFFLINE',
  'ERR_TASK_ARCHIVED',
  'ERR_VERIFICATION_REQUIRED',
  'ERR_TASK_CANCELLED',
]);

function isInjectRaceFallbackError(err: unknown): boolean {
  if (!(err instanceof ApiError)) return false;
  if (err.status !== 400 && err.status !== 409) return false;
  return !NON_FALLBACK_INJECT_CODES.has(err.code);
}

// ============================================================================
// Bounded LRU Host Store + Continuous Async / Sync / Inbox Delivery Engine
// ============================================================================

interface PersistedOrbitUiPayload {
  v: 1;
  messages: Record<string, StoredScopeEntry>;
  groups: Record<string, StoredScopeEntry>;
}

const EMPTY_STAGED: readonly StagedOrbitUiAdjustment[] = [];

function createOrbitUiStore() {
  const messageEntries = new Map<string, StoredScopeEntry>();
  const groupEntries = new Map<string, StoredScopeEntry>();
  const defaultsByScope = new Map<string, Record<string, OrbitUiValue>>();
  const stagedByTask = new Map<string, Map<string, StagedOrbitUiAdjustment>>();
  const statusByScope = new Map<string, OrbitUiDeliveryStatus>();
  const statusTimers = new Map<string, ReturnType<typeof setTimeout>>();
  const pendingDeliveries = new Map<string, PendingDeliveryBucket>();
  const taskChannels = new Map<string, OrbitUiTaskChannel>();
  const listeners = new Set<() => void>();

  let version = 0;
  let stageSeqCounter = 0;
  let hydrated = false;
  let cachedSnapshot: OrbitUiStoreSnapshot | null = null;

  const storageKey = () => workspaceKey(ORBIT_UI_STORAGE_KEY_BASE);

  const emit = () => {
    version += 1;
    cachedSnapshot = null;
    for (const fn of listeners) fn();
  };

  const serializeState = (): string => {
    const payload: PersistedOrbitUiPayload = {
      v: 1,
      messages: Object.fromEntries(messageEntries),
      groups: Object.fromEntries(groupEntries),
    };
    return JSON.stringify(payload);
  };

  const evictOldestEntry = (skipKeys?: ReadonlySet<string>): boolean => {
    let oldestKey: string | undefined;
    let oldestKind: 'msg' | 'grp' | null = null;
    let oldestTime = Infinity;
    for (const [k, entry] of messageEntries) {
      if (skipKeys?.has(k)) continue;
      if (entry.updatedAt < oldestTime) {
        oldestTime = entry.updatedAt;
        oldestKey = k;
        oldestKind = 'msg';
      }
    }
    for (const [k, entry] of groupEntries) {
      if (skipKeys?.has(k)) continue;
      if (entry.updatedAt < oldestTime) {
        oldestTime = entry.updatedAt;
        oldestKey = k;
        oldestKind = 'grp';
      }
    }
    if (!oldestKey || !oldestKind) return false;
    if (oldestKind === 'msg') messageEntries.delete(oldestKey);
    else groupEntries.delete(oldestKey);
    return true;
  };

  const enforceBudget = (protectedKeys?: ReadonlySet<string>): string => {
    while (messageEntries.size + groupEntries.size > ORBIT_UI_MAX_ENTRIES) {
      if (!evictOldestEntry(protectedKeys) && !evictOldestEntry()) break;
    }
    let raw = serializeState();
    while (utf8ByteLength(raw) > ORBIT_UI_MAX_BYTES && evictOldestEntry(protectedKeys)) {
      raw = serializeState();
    }
    return raw;
  };

  const persist = (serialized?: string) => {
    if (isPreview || typeof sessionStorage === 'undefined') return;
    try {
      const raw = serialized ?? enforceBudget();
      if (utf8ByteLength(raw) <= ORBIT_UI_MAX_BYTES) {
        sessionStorage.setItem(storageKey(), raw);
      } else {
        sessionStorage.removeItem(storageKey());
      }
    } catch {
      // ignore storage quota errors
    }
  };

  const hydrate = () => {
    if (hydrated) return;
    hydrated = true;
    if (isPreview || typeof sessionStorage === 'undefined') return;
    try {
      const raw = sessionStorage.getItem(storageKey());
      if (!raw || utf8ByteLength(raw) > ORBIT_UI_MAX_BYTES * 2) return;
      const parsed = JSON.parse(raw) as Partial<PersistedOrbitUiPayload>;
      if (!parsed || parsed.v !== 1) return;
      if (parsed.messages && typeof parsed.messages === 'object') {
        for (const [k, v] of Object.entries(parsed.messages)) {
          if (v && typeof v === 'object' && v.values && typeof v.values === 'object') {
            messageEntries.set(k, { values: { ...v.values }, updatedAt: v.updatedAt ?? Date.now() });
          }
        }
      }
      if (parsed.groups && typeof parsed.groups === 'object') {
        for (const [k, v] of Object.entries(parsed.groups)) {
          if (v && typeof v === 'object' && v.values && typeof v.values === 'object') {
            groupEntries.set(k, {
              values: { ...v.values },
              ...(v.latestOrder ? { latestOrder: v.latestOrder } : {}),
              updatedAt: v.updatedAt ?? Date.now(),
            });
          }
        }
      }
      enforceBudget();
    } catch {
      // ignore malformed storage
    }
  };

  const touchMessageEntry = (scopeKey: string): StoredScopeEntry => {
    const existing = messageEntries.get(scopeKey);
    if (existing) {
      messageEntries.delete(scopeKey);
      existing.updatedAt = Date.now();
      messageEntries.set(scopeKey, existing);
      return existing;
    }
    const created: StoredScopeEntry = { values: {}, updatedAt: Date.now() };
    messageEntries.set(scopeKey, created);
    return created;
  };

  const setDeliveryStatus = (
    deliveryKey: string,
    status: OrbitUiDeliveryStatus | null,
    autoFadeMs?: number,
  ) => {
    const prevTimer = statusTimers.get(deliveryKey);
    if (prevTimer !== undefined) {
      clearTimeout(prevTimer);
      statusTimers.delete(deliveryKey);
    }
    if (!status) {
      if (statusByScope.delete(deliveryKey)) emit();
      return;
    }
    statusByScope.set(deliveryKey, status);
    if (autoFadeMs && autoFadeMs > 0) {
      const timer = setTimeout(() => {
        statusTimers.delete(deliveryKey);
        const cur = statusByScope.get(deliveryKey);
        if (cur && cur.updatedAt === status.updatedAt) {
          statusByScope.delete(deliveryKey);
          emit();
        }
      }, autoFadeMs);
      statusTimers.set(deliveryKey, timer);
    }
    emit();
  };

  const clearCommittedStagedRefs = (
    taskId: string,
    refs: readonly { stageKey: string; stageSeq: number }[],
  ) => {
    if (refs.length === 0) return;
    const taskStage = stagedByTask.get(taskId);
    if (!taskStage) return;
    let removed = false;
    for (const ref of refs) {
      const cur = taskStage.get(ref.stageKey);
      if (cur && (cur.stageSeq ?? 0) === ref.stageSeq) {
        taskStage.delete(ref.stageKey);
        removed = true;
      }
    }
    if (taskStage.size === 0) stagedByTask.delete(taskId);
    if (removed) emit();
  };

  const executeDeliveryBucket = async (bucket: PendingDeliveryBucket) => {
    const deliveryKey = makeOrbitUiDeliveryScopeKey(bucket.taskId, bucket.rootMessageId, bucket.channel);
    const channelBinding = taskChannels.get(bucket.taskId);
    if (channelBinding?.isReadOnly?.()) {
      setDeliveryStatus(deliveryKey, null);
      return;
    }

    // For actions, merge current group context snapshot with dirty pending entries by controlId
    // so mixed async + sync controls in the same block are never dropped.
    let entries: PendingDeliveryEntry[];
    if (bucket.actionNote) {
      const merged = new Map<string, PendingDeliveryEntry>();
      for (const snapEntry of bucket.contextSnapshot ?? []) {
        merged.set(snapEntry.controlId, snapEntry);
      }
      for (const dirtyEntry of bucket.entries.values()) {
        merged.set(dirtyEntry.controlId, dirtyEntry);
      }
      entries = [...merged.values()];
    } else {
      entries = [...bucket.entries.values()];
    }
    const message = formatDeliveryPayload(entries, bucket.actionNote);
    if (!message) {
      setDeliveryStatus(deliveryKey, null);
      return;
    }

    // Snapshot matching staged refs strictly for controls present in the final outgoing payload.
    const committedRefs: Array<{ stageKey: string; stageSeq: number }> = [];
    if (bucket.actionNote) {
      const taskStage = stagedByTask.get(bucket.taskId);
      if (taskStage && taskStage.size > 0) {
        for (const entry of entries) {
          const stageKey = `${bucket.rootMessageId}:${entry.controlId}`;
          const staged = taskStage.get(stageKey);
          if (staged) {
            committedRefs.push({ stageKey, stageSeq: staged.stageSeq ?? 0 });
          }
        }
      }
    }

    setDeliveryStatus(deliveryKey, {
      phase: 'sending',
      channel: bucket.channel,
      text: bucket.channel === 'inbox' ? '写入信箱…' : '同步中…',
      updatedAt: Date.now(),
    });

    try {
      assertWorkWrite(true);

      if (isPreview) {
        // Pure in-memory completion with zero network requests in preview mode.
        clearCommittedStagedRefs(bucket.taskId, committedRefs);
        setDeliveryStatus(
          deliveryKey,
          {
            phase: 'synced',
            channel: bucket.channel,
            text: bucket.channel === 'inbox' ? '已入信箱' : '已同步',
            updatedAt: Date.now(),
          },
          STATUS_FADE_MS,
        );
        return;
      }

      if (bucket.channel === 'inbox') {
        await api.busSay({
          to: `task:${bucket.taskId}`,
          body: message,
          priority: 'normal',
          wake: false,
          meta: { no_wake: true },
        });
        clearCommittedStagedRefs(bucket.taskId, committedRefs);
        setDeliveryStatus(
          deliveryKey,
          {
            phase: 'synced',
            channel: 'inbox',
            text: '已入信箱',
            updatedAt: Date.now(),
          },
          STATUS_FADE_MS,
        );
        return;
      }

      // channel === 'sync': mid-turn inject when busy, immediate lightweight wakeup queue when idle.
      const isBusy = channelBinding ? channelBinding.isBusy() : false;
      const canInject = channelBinding ? channelBinding.canInjectInTurn() : true;
      if (isBusy) {
        if (canInject) {
          try {
            await api.followup(bucket.taskId, { message, mode: 'inject' });
          } catch (err) {
            // Only fall back to queue on an explicit Hub inject-race rejection (400/409),
            // never on ambiguous network errors where the first request may already have landed.
            if (!isInjectRaceFallbackError(err)) {
              throw err;
            }
            await api.followup(bucket.taskId, { message, mode: 'queue' });
          }
        } else {
          await api.followup(bucket.taskId, { message, mode: 'queue', deferToNextTurn: true });
        }
      } else {
        await api.followup(bucket.taskId, { message, mode: 'queue' });
      }
      clearCommittedStagedRefs(bucket.taskId, committedRefs);
      channelBinding?.onDelivered?.();
      setDeliveryStatus(
        deliveryKey,
        {
          phase: 'synced',
          channel: 'sync',
          text: '已同步',
          updatedAt: Date.now(),
        },
        STATUS_FADE_MS,
      );
    } catch (err) {
      setDeliveryStatus(
        deliveryKey,
        {
          phase: 'error',
          channel: bucket.channel,
          text: '同步失败',
          updatedAt: Date.now(),
        },
        STATUS_ERROR_FADE_MS,
      );
      toast(errMsg(err), 'err');
    }
  };

  const flushBucket = (deliveryKey: string) => {
    const bucket = pendingDeliveries.get(deliveryKey);
    if (!bucket) return;
    if (bucket.timer !== null) {
      clearTimeout(bucket.timer);
      bucket.timer = null;
    }
    pendingDeliveries.delete(deliveryKey);
    void executeDeliveryBucket(bucket);
  };

  return {
    subscribe(listener: () => void): () => void {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },

    getSnapshot(): OrbitUiStoreSnapshot {
      hydrate();
      if (cachedSnapshot) return cachedSnapshot;
      const messageValues: Record<string, Readonly<Record<string, OrbitUiValue>>> = {};
      for (const [k, entry] of messageEntries) {
        messageValues[k] = { ...entry.values };
      }
      const groupValues: Record<string, Readonly<Record<string, OrbitUiValue>>> = {};
      for (const [k, entry] of groupEntries) {
        groupValues[k] = { ...entry.values };
      }
      const stagedSnap: Record<string, readonly StagedOrbitUiAdjustment[]> = {};
      for (const [tid, map] of stagedByTask) {
        if (map.size > 0) {
          stagedSnap[tid] = [...map.values()];
        }
      }
      const statusSnap: Record<string, OrbitUiDeliveryStatus> = {};
      for (const [k, st] of statusByScope) {
        statusSnap[k] = st;
      }
      cachedSnapshot = {
        version,
        messageValues,
        groupValues,
        stagedByTask: stagedSnap,
        statusByScope: statusSnap,
      };
      return cachedSnapshot;
    },

    bindTaskChannel(taskId: string, channel: OrbitUiTaskChannel): () => void {
      if (!taskId) return () => {};
      taskChannels.set(taskId, channel);
      return () => {
        if (taskChannels.get(taskId) === channel) {
          taskChannels.delete(taskId);
        }
      };
    },

    registerDefaults(taskId: string, rootMessageId: string, defaults: Record<string, OrbitUiValue>): void {
      if (!taskId || !rootMessageId) return;
      const scopeKey = makeOrbitUiMessageScopeKey(taskId, rootMessageId);
      const existing = defaultsByScope.get(scopeKey);
      let changed = false;
      const next: Record<string, OrbitUiValue> = existing ? { ...existing } : {};
      // First-wins population: never overwrite existing keys so duplicate control IDs across
      // sibling blocks in the same message cannot ping-pong emit() in a render loop.
      for (const [id, val] of Object.entries(defaults)) {
        if (!(id in next)) {
          next[id] = val;
          changed = true;
        }
      }
      if (changed) {
        defaultsByScope.set(scopeKey, next);
        while (defaultsByScope.size > ORBIT_UI_MAX_ENTRIES) {
          const oldest = defaultsByScope.keys().next().value;
          if (oldest === undefined) break;
          defaultsByScope.delete(oldest);
        }
        emit();
      }
    },

    resolveControlValue<T extends OrbitUiValue>(params: {
      taskId: string;
      rootMessageId: string;
      controlId: string;
      defaultValue: T;
      groupId?: string;
      constraint?: OrbitUiValueConstraint;
    }): T {
      hydrate();
      const { taskId, rootMessageId, controlId, defaultValue, groupId, constraint } = params;
      const msgScope = makeOrbitUiMessageScopeKey(taskId, rootMessageId);
      const msgEntry = messageEntries.get(msgScope);
      if (msgEntry) {
        const resolved = resolveConstrainedValue(msgEntry.values[controlId], defaultValue, constraint);
        if (resolved !== undefined) return resolved;
      }
      if (groupId) {
        const grpScope = makeOrbitUiGroupScopeKey(taskId, groupId);
        const grpEntry = groupEntries.get(grpScope);
        const resolved = resolveConstrainedValue(grpEntry?.values[controlId], defaultValue, constraint);
        if (resolved !== undefined) return resolved;
      }
      return defaultValue;
    },

    lookupMetricVar(params: {
      taskId: string;
      rootMessageId: string;
      controlId: string;
      groupId?: string;
      resolvedLocalValues?: Readonly<Record<string, OrbitUiValue>>;
    }): OrbitUiValue | undefined {
      hydrate();
      const { taskId, rootMessageId, controlId, groupId, resolvedLocalValues } = params;
      if (resolvedLocalValues && controlId in resolvedLocalValues) {
        return resolvedLocalValues[controlId];
      }
      const msgScope = makeOrbitUiMessageScopeKey(taskId, rootMessageId);
      const msgEntry = messageEntries.get(msgScope);
      if (msgEntry && controlId in msgEntry.values) {
        return msgEntry.values[controlId];
      }
      if (groupId) {
        const grpEntry = groupEntries.get(makeOrbitUiGroupScopeKey(taskId, groupId));
        if (grpEntry && controlId in grpEntry.values) {
          return grpEntry.values[controlId];
        }
      }
      const scopeDefaults = defaultsByScope.get(msgScope);
      if (scopeDefaults && controlId in scopeDefaults) {
        return scopeDefaults[controlId];
      }
      return undefined;
    },

    setControlValue(params: {
      taskId: string;
      rootMessageId: string;
      controlId: string;
      label: string;
      value: OrbitUiValue;
      displayValue: string;
      mode: OrbitUiMode;
      groupId?: string;
      order?: OrbitUiMessageOrder;
      debounceMs?: number;
      deferDelivery?: boolean;
    }): void {
      hydrate();
      const {
        taskId,
        rootMessageId,
        controlId,
        label,
        value,
        displayValue,
        mode,
        groupId,
        order,
        debounceMs,
        deferDelivery = false,
      } = params;
      const boundedValue = clampOrbitUiValueBytes(Array.isArray(value) ? [...value] : value);
      const msgScope = makeOrbitUiMessageScopeKey(taskId, rootMessageId);
      const entry = touchMessageEntry(msgScope);
      entry.values[controlId] = Array.isArray(boundedValue) ? [...boundedValue] : boundedValue;

      const protectedKeys = new Set<string>([msgScope]);
      if (groupId) {
        const grpScope = makeOrbitUiGroupScopeKey(taskId, groupId);
        protectedKeys.add(grpScope);
        const existingGrp = groupEntries.get(grpScope);
        const orderCmp = existingGrp?.latestOrder && order
          ? compareOrbitUiOrder(order, existingGrp.latestOrder)
          : 1;
        if (!existingGrp) {
          groupEntries.set(grpScope, {
            values: { [controlId]: Array.isArray(boundedValue) ? [...boundedValue] : boundedValue },
            latestOrder: order,
            updatedAt: Date.now(),
          });
        } else if (orderCmp >= 0) {
          groupEntries.delete(grpScope);
          existingGrp.values[controlId] = Array.isArray(boundedValue) ? [...boundedValue] : boundedValue;
          if (order) existingGrp.latestOrder = order;
          existingGrp.updatedAt = Date.now();
          groupEntries.set(grpScope, existingGrp);
        }
      }

      const serialized = enforceBudget(protectedKeys);
      const finalStoredValue = entry.values[controlId] ?? boundedValue;
      const effectiveDisplay =
        typeof finalStoredValue === 'string' && finalStoredValue !== value
          ? (finalStoredValue || '（空）')
          : displayValue;

      if (mode === 'async') {
        let taskStage = stagedByTask.get(taskId);
        if (!taskStage) {
          taskStage = new Map();
          stagedByTask.set(taskId, taskStage);
        }
        const stageKey = `${rootMessageId}:${controlId}`;
        taskStage.set(stageKey, {
          taskId,
          rootMessageId,
          controlId,
          label,
          displayValue: effectiveDisplay,
          rawValue: Array.isArray(finalStoredValue) ? [...finalStoredValue] : finalStoredValue,
          updatedAt: Date.now(),
          stageSeq: ++stageSeqCounter,
        });
        persist(serialized);
        emit();
        return;
      }

      persist(serialized);
      emit();

      if (deferDelivery) {
        // Keep local value & live derived metrics updated while user is actively dragging a slider.
        return;
      }

      this.queueControlDelivery({
        taskId,
        rootMessageId,
        controlId,
        label,
        displayValue: effectiveDisplay,
        channel: mode,
        debounceMs: debounceMs ?? ORBIT_UI_DISCRETE_DEBOUNCE_MS,
      });
    },

    accelerateDelivery(
      taskId: string,
      rootMessageId: string,
      channel: OrbitUiDeliveryChannel,
      delayMs: number,
    ): void {
      const deliveryKey = makeOrbitUiDeliveryScopeKey(taskId, rootMessageId, channel);
      const bucket = pendingDeliveries.get(deliveryKey);
      if (!bucket || bucket.timer === null) return;
      clearTimeout(bucket.timer);
      bucket.timer = setTimeout(() => flushBucket(deliveryKey), Math.max(0, delayMs));
    },

    pauseDelivery(taskId: string, rootMessageId: string, channel: OrbitUiDeliveryChannel): void {
      const deliveryKey = makeOrbitUiDeliveryScopeKey(taskId, rootMessageId, channel);
      const bucket = pendingDeliveries.get(deliveryKey);
      if (!bucket || bucket.timer === null) return;
      clearTimeout(bucket.timer);
      bucket.timer = null;
    },

    resumeDelivery(
      taskId: string,
      rootMessageId: string,
      channel: OrbitUiDeliveryChannel,
      delayMs: number,
    ): void {
      const deliveryKey = makeOrbitUiDeliveryScopeKey(taskId, rootMessageId, channel);
      const bucket = pendingDeliveries.get(deliveryKey);
      if (!bucket || bucket.timer !== null) return;
      bucket.timer = setTimeout(() => flushBucket(deliveryKey), Math.max(0, delayMs));
    },

    queueControlDelivery(params: {
      taskId: string;
      rootMessageId: string;
      controlId: string;
      label: string;
      displayValue: string;
      channel: OrbitUiDeliveryChannel;
      debounceMs: number;
    }): void {
      const { taskId, rootMessageId, controlId, label, displayValue, channel, debounceMs } = params;
      const channelBinding = taskChannels.get(taskId);
      if (channelBinding?.isReadOnly?.()) return;

      const deliveryKey = makeOrbitUiDeliveryScopeKey(taskId, rootMessageId, channel);
      let bucket = pendingDeliveries.get(deliveryKey);
      if (!bucket) {
        bucket = {
          taskId,
          rootMessageId,
          channel,
          entries: new Map(),
          timer: null,
        };
        pendingDeliveries.set(deliveryKey, bucket);
      }
      bucket.entries.set(controlId, {
        controlId,
        label,
        displayValue,
        updatedAt: Date.now(),
      });
      if (bucket.timer !== null) {
        clearTimeout(bucket.timer);
      }
      const delay = Math.max(0, debounceMs);
      bucket.timer = setTimeout(() => flushBucket(deliveryKey), delay);

      setDeliveryStatus(deliveryKey, {
        phase: 'armed',
        channel,
        text: channel === 'inbox' ? '待入信箱' : '待同步',
        updatedAt: Date.now(),
      });
    },

    triggerAction(params: {
      taskId: string;
      rootMessageId: string;
      controlId: string;
      label: string;
      payload?: string;
      mode: OrbitUiMode;
      contextEntries?: readonly PendingDeliveryEntry[];
    }): void {
      const { taskId, rootMessageId, controlId, label, payload, mode, contextEntries } = params;
      if (mode === 'async') {
        let taskStage = stagedByTask.get(taskId);
        if (!taskStage) {
          taskStage = new Map();
          stagedByTask.set(taskId, taskStage);
        }
        // Stage untouched group control entries before the action so Composer receives both
        // group parameters and the triggered action, without overwriting already-staged edits.
        for (const ce of contextEntries ?? []) {
          const ceStageKey = `${rootMessageId}:${ce.controlId}`;
          if (!taskStage.has(ceStageKey)) {
            const rawVal = ce.rawValue !== undefined
              ? (Array.isArray(ce.rawValue) ? [...ce.rawValue] : ce.rawValue)
              : ce.displayValue;
            taskStage.set(ceStageKey, {
              taskId,
              rootMessageId,
              controlId: ce.controlId,
              label: ce.label,
              displayValue: ce.displayValue,
              rawValue: rawVal,
              updatedAt: Date.now(),
              stageSeq: ++stageSeqCounter,
            });
          }
        }
        const stageKey = `${rootMessageId}:${controlId}`;
        taskStage.set(stageKey, {
          taskId,
          rootMessageId,
          controlId,
          label: '执行操作',
          displayValue: payload && payload !== label ? `${label}（${payload}）` : label,
          rawValue: payload || label,
          updatedAt: Date.now(),
          stageSeq: ++stageSeqCounter,
        });
        emit();
        return;
      }

      const channelBinding = taskChannels.get(taskId);
      if (channelBinding?.isReadOnly?.()) return;

      const deliveryKey = makeOrbitUiDeliveryScopeKey(taskId, rootMessageId, mode);
      const existing = pendingDeliveries.get(deliveryKey);
      const hadSiblingTimer = Boolean(existing && existing.timer !== null);

      const bucket: PendingDeliveryBucket = existing ?? {
        taskId,
        rootMessageId,
        channel: mode,
        entries: new Map(),
        timer: null,
      };
      bucket.actionNote = { label, payload };
      if (contextEntries && contextEntries.length > 0) {
        bucket.contextSnapshot = [...contextEntries];
      }

      if (bucket.timer !== null) {
        clearTimeout(bucket.timer);
        bucket.timer = null;
      }
      pendingDeliveries.set(deliveryKey, bucket);

      if (hadSiblingTimer) {
        bucket.timer = setTimeout(() => flushBucket(deliveryKey), ORBIT_UI_ACTION_COALESCE_MS);
        setDeliveryStatus(deliveryKey, {
          phase: 'armed',
          channel: mode,
          text: mode === 'inbox' ? '待入信箱' : '待同步',
          updatedAt: Date.now(),
        });
      } else {
        flushBucket(deliveryKey);
      }
    },

    flushNow(taskId: string, rootMessageId: string, channel: OrbitUiDeliveryChannel): void {
      const deliveryKey = makeOrbitUiDeliveryScopeKey(taskId, rootMessageId, channel);
      flushBucket(deliveryKey);
    },

    getStaged(taskId: string): readonly StagedOrbitUiAdjustment[] {
      const map = stagedByTask.get(taskId);
      if (!map || map.size === 0) return EMPTY_STAGED;
      return [...map.values()];
    },

    clearStaged(taskId: string): void {
      if (stagedByTask.delete(taskId)) {
        emit();
      }
    },

    restoreStaged(taskId: string, items: readonly StagedOrbitUiAdjustment[]): void {
      if (!taskId || items.length === 0) return;
      let taskStage = stagedByTask.get(taskId);
      if (!taskStage) {
        taskStage = new Map();
        stagedByTask.set(taskId, taskStage);
      }
      let changed = false;
      for (const item of items) {
        const key = `${item.rootMessageId}:${item.controlId}`;
        if (!taskStage.has(key)) {
          taskStage.set(key, item);
          changed = true;
        }
      }
      if (changed) emit();
    },

    resetForTests(): void {
      for (const bucket of pendingDeliveries.values()) {
        if (bucket.timer !== null) clearTimeout(bucket.timer);
      }
      pendingDeliveries.clear();
      for (const timer of statusTimers.values()) {
        clearTimeout(timer);
      }
      statusTimers.clear();
      statusByScope.clear();
      messageEntries.clear();
      groupEntries.clear();
      defaultsByScope.clear();
      stagedByTask.clear();
      taskChannels.clear();
      hydrated = true;
      if (!isPreview && typeof sessionStorage !== 'undefined') {
        try {
          sessionStorage.removeItem(storageKey());
        } catch {
          // ignore
        }
      }
      emit();
    },
  };
}

export const orbitUiStore = createOrbitUiStore();

export function useOrbitUiSnapshot(): OrbitUiStoreSnapshot {
  return useSyncExternalStore(orbitUiStore.subscribe, orbitUiStore.getSnapshot);
}

export function useStagedOrbitUiAdjustments(taskId: string | undefined): readonly StagedOrbitUiAdjustment[] {
  const snap = useOrbitUiSnapshot();
  if (!taskId) return EMPTY_STAGED;
  return snap.stagedByTask[taskId] ?? EMPTY_STAGED;
}
