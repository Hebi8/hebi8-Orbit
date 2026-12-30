export const SEEN_TASK_KEY_PREFIX = 'orbit.seen.v2.';
export const SEEN_PENDING_KEY_PREFIX = 'orbit.seen.pending.v1.';
export const SEEN_UPGRADE_MIGRATED_KEY_PREFIX = 'orbit.seen.migrated.v3c.';
export const SEEN_TASKS_MAX = 2000;

function getDesktopHubStorageScope(): string {
  if (typeof document === 'undefined') return '';
  const meta = document.querySelector<HTMLMetaElement>('meta[name="orbit-hub-origin"]');
  const raw = meta?.content?.trim();
  if (!raw) return '';
  try {
    const u = new URL(raw);
    return `hub.${encodeURIComponent(u.origin.toLowerCase())}.`;
  } catch {
    return `hub.${encodeURIComponent(raw.toLowerCase())}.`;
  }
}

function seenTaskPrefix(): string {
  return `${getDesktopHubStorageScope()}${SEEN_TASK_KEY_PREFIX}`;
}

function pendingSeenTaskPrefix(): string {
  return `${getDesktopHubStorageScope()}${SEEN_PENDING_KEY_PREFIX}`;
}

export interface StorageLike {
  readonly length: number;
  key(index: number): string | null;
  getItem(key: string): string | null;
  setItem(key: string, value: string): void;
  removeItem(key: string): void;
}

export interface SeenEventCursor {
  seq: number;
  eventId?: string;
}

export interface SeenTaskEntry {
  taskId: string;
  watermark?: number;
  seenEventSeq?: number;
  seenEventId?: string;
}

export interface SeenSyncWireEntry {
  taskId: string;
  readyVersion?: number;
  seenEventSeq?: number;
  seenEventId?: string;
}

export interface SeenSyncHubResponse {
  seenTasks?: Readonly<Record<string, number>> | null;
  seenEvents?: Readonly<Record<string, SeenEventCursor>> | null;
}

export interface SeenTaskRecord {
  /** Hub monotonic readyVersion watermark (NEVER browser wall clock). */
  w: number;
  /** Local last-read timestamp used strictly for LRU eviction order. */
  r: number;
  /** Hub monotonic seenEventSeq watermark (optional). */
  es?: number;
  /** Hub seenEventId anchor corresponding to es (optional). */
  ei?: string;
}

export function seenTaskStorageKey(taskId: string): string {
  return `${seenTaskPrefix()}${taskId}`;
}

export function pendingSeenTaskStorageKey(taskId: string): string {
  return `${pendingSeenTaskPrefix()}${taskId}`;
}

export function upgradeSeenMigratedStorageKey(workspaceScope = 'default'): string {
  const clean = workspaceScope.trim() || 'default';
  return `${getDesktopHubStorageScope()}${SEEN_UPGRADE_MIGRATED_KEY_PREFIX}${clean}`;
}

export function parseSeenTaskKey(key: string | null | undefined): string | null {
  const prefix = seenTaskPrefix();
  if (!key || !key.startsWith(prefix)) return null;
  const taskId = key.slice(prefix.length).trim();
  return taskId || null;
}

export function parsePendingSeenTaskKey(key: string | null | undefined): string | null {
  const prefix = pendingSeenTaskPrefix();
  if (!key || !key.startsWith(prefix)) return null;
  const taskId = key.slice(prefix.length).trim();
  return taskId || null;
}

export function parseSeenTaskRecord(raw: string | null | undefined): SeenTaskRecord | null {
  if (!raw) return null;
  try {
    const parsed: unknown = JSON.parse(raw);
    if (!parsed || typeof parsed !== 'object' || Array.isArray(parsed)) return null;
    const obj = parsed as { w?: unknown; r?: unknown; es?: unknown; ei?: unknown };
    const es = typeof obj.es === 'number' && Number.isFinite(obj.es) && obj.es > 0 ? Math.trunc(obj.es) : 0;
    const w = typeof obj.w === 'number' && Number.isFinite(obj.w) && obj.w > 0 ? obj.w : 0;
    if (w <= 0 && es <= 0) return null;
    const r = typeof obj.r === 'number' && Number.isFinite(obj.r) && obj.r >= 0 ? obj.r : 0;
    const ei = typeof obj.ei === 'string' && obj.ei.trim() ? obj.ei.trim() : undefined;
    if (es > 0) {
      return { w, r, es, ...(ei ? { ei } : {}) };
    }
    return { w, r };
  } catch {
    return null;
  }
}

function mergeCursor(
  prev: SeenEventCursor | undefined,
  seq: number | undefined,
  eventId?: string,
): SeenEventCursor | undefined {
  if (typeof seq !== 'number' || !Number.isFinite(seq) || seq <= 0) return prev;
  const cleanSeq = Math.trunc(seq);
  const cleanId = eventId?.trim() || undefined;
  if (!prev || cleanSeq > prev.seq) {
    return { seq: cleanSeq, ...(cleanId ? { eventId: cleanId } : {}) };
  }
  if (cleanSeq === prev.seq && !prev.eventId && cleanId) {
    return { seq: prev.seq, eventId: cleanId };
  }
  return prev;
}

function isCursorNewer(
  candidate: SeenEventCursor | undefined,
  baseline: SeenEventCursor | undefined,
): boolean {
  if (!candidate || candidate.seq <= 0) return false;
  if (!baseline) return true;
  if (candidate.seq > baseline.seq) return true;
  return candidate.seq === baseline.seq && Boolean(candidate.eventId) && !baseline.eventId;
}

function serializeSeenRecord(rec: SeenTaskRecord): string {
  const out: SeenTaskRecord = { w: rec.w, r: rec.r };
  if (rec.es && rec.es > 0) {
    out.es = rec.es;
    if (rec.ei) out.ei = rec.ei;
  }
  return JSON.stringify(out);
}

/** Loads all per-task `orbit.seen.v2.<taskId>` records from storage into a `taskId -> watermark` map. */
export function readSeenTasksFromStorage(
  storage: Pick<StorageLike, 'length' | 'key' | 'getItem'> | null | undefined,
): Record<string, number> {
  if (!storage) return {};
  const out: Record<string, number> = {};
  try {
    const len = storage.length;
    for (let i = 0; i < len; i++) {
      const k = storage.key(i);
      const taskId = parseSeenTaskKey(k);
      if (!taskId || !k) continue;
      const rec = parseSeenTaskRecord(storage.getItem(k));
      if (rec && rec.w > (out[taskId] ?? 0)) {
        out[taskId] = rec.w;
      }
    }
  } catch {
    // storage may be unavailable (private mode)
  }
  return out;
}

/** Loads all per-task `orbit.seen.v2.<taskId>` event cursors from storage. */
export function readSeenEventsFromStorage(
  storage: Pick<StorageLike, 'length' | 'key' | 'getItem'> | null | undefined,
): Record<string, SeenEventCursor> {
  if (!storage) return {};
  const out: Record<string, SeenEventCursor> = {};
  try {
    const len = storage.length;
    for (let i = 0; i < len; i++) {
      const k = storage.key(i);
      const taskId = parseSeenTaskKey(k);
      if (!taskId || !k) continue;
      const rec = parseSeenTaskRecord(storage.getItem(k));
      if (rec?.es && rec.es > 0) {
        const merged = mergeCursor(out[taskId], rec.es, rec.ei);
        if (merged) out[taskId] = merged;
      }
    }
  } catch {
    // storage may be unavailable (private mode)
  }
  return out;
}

/** Loads all unsynced `orbit.seen.pending.v1.<taskId>` entries preserving the exact observed readyVersion. */
export function readPendingSeenTasksFromStorage(
  storage: Pick<StorageLike, 'length' | 'key' | 'getItem'> | null | undefined,
): Record<string, number> {
  if (!storage) return {};
  const out: Record<string, number> = {};
  try {
    const len = storage.length;
    for (let i = 0; i < len; i++) {
      const k = storage.key(i);
      const taskId = parsePendingSeenTaskKey(k);
      if (!taskId || !k) continue;
      const rec = parseSeenTaskRecord(storage.getItem(k));
      if (rec && rec.w > (out[taskId] ?? 0)) {
        out[taskId] = rec.w;
      }
    }
  } catch {
    // storage may be unavailable
  }
  return out;
}

function readPendingSeenEventsFromStorage(
  storage: Pick<StorageLike, 'length' | 'key' | 'getItem'> | null | undefined,
): Record<string, SeenEventCursor> {
  if (!storage) return {};
  const out: Record<string, SeenEventCursor> = {};
  try {
    const len = storage.length;
    for (let i = 0; i < len; i++) {
      const k = storage.key(i);
      const taskId = parsePendingSeenTaskKey(k);
      if (!taskId || !k) continue;
      const rec = parseSeenTaskRecord(storage.getItem(k));
      if (rec?.es && rec.es > 0) {
        const merged = mergeCursor(out[taskId], rec.es, rec.ei);
        if (merged) out[taskId] = merged;
      }
    }
  } catch {
    // storage may be unavailable
  }
  return out;
}

/** Monotonically enqueues locally observed read watermarks & event cursors into `orbit.seen.pending.v1.<taskId>`. */
export function enqueuePendingSeenTasks(
  storage: StorageLike | null | undefined,
  entries: ReadonlyArray<SeenTaskEntry>,
  opts?: {
    confirmedRemote?: Readonly<Record<string, number>>;
    confirmedRemoteEvents?: Readonly<Record<string, SeenEventCursor>>;
    nowMs?: number;
  },
): boolean {
  if (!storage || !entries || entries.length === 0) return false;
  const nowMs = typeof opts?.nowMs === 'number' && Number.isFinite(opts.nowMs) ? opts.nowMs : Date.now();
  let wrote = false;
  for (const entry of entries) {
    const id = entry.taskId?.trim();
    if (!id) continue;
    const candW =
      typeof entry.watermark === 'number' && Number.isFinite(entry.watermark) && entry.watermark > 0
        ? entry.watermark
        : 0;
    const candEv = mergeCursor(undefined, entry.seenEventSeq, entry.seenEventId);
    const needW = candW > (opts?.confirmedRemote?.[id] ?? 0);
    const needEv = isCursorNewer(candEv, opts?.confirmedRemoteEvents?.[id]);
    if (!needW && !needEv) continue;

    const key = pendingSeenTaskStorageKey(id);
    try {
      const prev = parseSeenTaskRecord(storage.getItem(key));
      const prevW = prev?.w ?? 0;
      const prevEv: SeenEventCursor | undefined = prev?.es ? { seq: prev.es, ...(prev.ei ? { eventId: prev.ei } : {}) } : undefined;
      const nextW = needW ? Math.max(prevW, candW) : prevW;
      const nextEv = needEv ? mergeCursor(prevEv, candEv?.seq, candEv?.eventId) : prevEv;
      if (nextW > prevW || isCursorNewer(nextEv, prevEv)) {
        storage.setItem(
          key,
          serializeSeenRecord({
            w: nextW,
            r: Math.max(nowMs, (prev?.r ?? 0) + 1),
            ...(nextEv ? { es: nextEv.seq, ...(nextEv.eventId ? { ei: nextEv.eventId } : {}) } : {}),
          }),
        );
        wrote = true;
      }
    } catch {
      // storage may be unavailable or full
    }
  }
  return wrote;
}

/**
 * Acknowledges synced pending entries up to `Math.max(sentWatermark, serverAckWatermark)` and optional event seq.
 * Preserves any newer local observation that occurred while the request was in flight.
 */
export function ackPendingSeenTasks(
  storage: StorageLike | null | undefined,
  acknowledged: Readonly<Record<string, number>>,
  acknowledgedEvents?: Readonly<Record<string, number>>,
): void {
  if (!storage) return;
  const ids = new Set<string>([
    ...Object.keys(acknowledged),
    ...Object.keys(acknowledgedEvents ?? {}),
  ]);
  for (const rawId of ids) {
    const id = rawId.trim();
    if (!id) continue;
    const ackW = acknowledged[rawId] ?? 0;
    const ackSeq = acknowledgedEvents?.[rawId] ?? 0;
    if ((!Number.isFinite(ackW) || ackW <= 0) && (!Number.isFinite(ackSeq) || ackSeq <= 0)) continue;
    const key = pendingSeenTaskStorageKey(id);
    try {
      const cur = parseSeenTaskRecord(storage.getItem(key));
      if (!cur) continue;
      const remW = cur.w > 0 && ackW >= cur.w ? 0 : cur.w;
      const remEs = cur.es && cur.es > 0 && ackSeq >= cur.es ? 0 : (cur.es ?? 0);
      if (remW <= 0 && remEs <= 0) {
        storage.removeItem(key);
      } else if (remW !== cur.w || remEs !== (cur.es ?? 0)) {
        storage.setItem(
          key,
          serializeSeenRecord({
            w: remW,
            r: cur.r,
            ...(remEs > 0 ? { es: remEs, ...(cur.ei ? { ei: cur.ei } : {}) } : {}),
          }),
        );
      }
    } catch {
      // ignore storage errors
    }
  }
}

/**
 * One-time Wave 3C-3 upgrade migration:
 * Scans pre-existing `orbit.seen.v2.<taskId>` local watermarks and enqueues only tasks whose local
 * seen watermark exceeds Hub's current `serverSeenTasks[taskId]` into `orbit.seen.pending.v1.<taskId>`.
 */
export function enqueueUpgradeSeenMigration(
  storage: StorageLike | null | undefined,
  workspaceScope: string,
  serverSeenTasks: Readonly<Record<string, number>>,
  nowMs = Date.now(),
): SeenTaskEntry[] {
  if (!storage) return [];
  const migKey = upgradeSeenMigratedStorageKey(workspaceScope);
  try {
    if (storage.getItem(migKey) === '1') return [];
  } catch {
    return [];
  }
  const localSeen = readSeenTasksFromStorage(storage);
  const toEnqueue: SeenTaskEntry[] = [];
  for (const [taskId, localW] of Object.entries(localSeen)) {
    if (localW > (serverSeenTasks[taskId] ?? 0)) {
      toEnqueue.push({ taskId, watermark: localW });
    }
  }
  if (toEnqueue.length > 0) {
    enqueuePendingSeenTasks(storage, toEnqueue, { confirmedRemote: serverSeenTasks, nowMs });
  }
  try {
    storage.setItem(migKey, '1');
  } catch {
    // ignore storage errors
  }
  return toEnqueue;
}

/** Monotonically merges a single task watermark into `base`; returns null when unchanged (strictly idempotent). */
export function mergeSeenTaskWatermark(
  base: Readonly<Record<string, number>>,
  taskId: string,
  watermark: number,
  max = SEEN_TASKS_MAX,
): Record<string, number> | null {
  const id = taskId.trim();
  if (!id || !Number.isFinite(watermark) || watermark <= 0) return null;
  if (watermark <= (base[id] ?? 0)) return null;
  const next: Record<string, number> = { ...base };
  delete next[id];
  next[id] = watermark;
  pruneMemoryMapByInsertionOrder(next, max);
  return next;
}

/** Monotonically merges a single task event cursor into `base`; returns null when unchanged. */
export function mergeSeenEventCursor(
  base: Readonly<Record<string, SeenEventCursor>>,
  taskId: string,
  seq: number,
  eventId?: string,
  max = SEEN_TASKS_MAX,
): Record<string, SeenEventCursor> | null {
  const id = taskId.trim();
  if (!id || !Number.isFinite(seq) || seq <= 0) return null;
  const prev = base[id];
  const merged = mergeCursor(prev, seq, eventId);
  if (!merged || (prev && prev.seq === merged.seq && prev.eventId === merged.eventId)) return null;
  const next: Record<string, SeenEventCursor> = { ...base };
  delete next[id];
  next[id] = merged;
  pruneMemoryMapByInsertionOrder(next, max);
  return next;
}

function pruneMemoryMapByInsertionOrder<T>(map: Record<string, T>, max: number) {
  const keys = Object.keys(map);
  if (keys.length <= max) return;
  for (const k of keys.slice(0, keys.length - max)) {
    delete map[k];
  }
}

function evictOverflowSeenTasksInStorage(
  storage: StorageLike,
  max: number,
  protectedIds: ReadonlySet<string>,
): string[] {
  const records: Array<{ key: string; taskId: string; r: number }> = [];
  try {
    const len = storage.length;
    for (let i = 0; i < len; i++) {
      const k = storage.key(i);
      const taskId = parseSeenTaskKey(k);
      if (!taskId || !k) continue;
      const rec = parseSeenTaskRecord(storage.getItem(k));
      records.push({ key: k, taskId, r: rec?.r ?? 0 });
    }
  } catch {
    return [];
  }
  if (records.length <= max) return [];

  records.sort((a, b) => a.r - b.r || a.key.localeCompare(b.key));
  let toRemove = records.length - max;
  const evicted: string[] = [];
  for (const item of records) {
    if (toRemove <= 0) break;
    if (protectedIds.has(item.taskId)) continue;
    try {
      storage.removeItem(item.key);
      evicted.push(item.taskId);
      toRemove -= 1;
    } catch {
      // ignore individual storage removal errors
    }
  }
  return evicted;
}

/**
 * Per-task lock-free multi-tab-safe persistence for seenTasks & seenEvents:
 * 1. Each task occupies its own `orbit.seen.v2.<taskId>` key (`{ w, r, es?, ei? }`).
 * 2. Before writing a task's key, reads that task's latest persisted record and writes ONLY when
 *    monotonic watermarks advance.
 * 3. When total persisted keys exceed `max`, evicts strictly by oldest `r` (LRU).
 */
export function persistMergedSeenTasks(
  storage: StorageLike | null | undefined,
  currentMem: Readonly<Record<string, number>>,
  entries: ReadonlyArray<SeenTaskEntry>,
  opts?: {
    max?: number;
    nowMs?: number;
    currentEventsMem?: Readonly<Record<string, SeenEventCursor>>;
  },
): {
  nextMem: Record<string, number> | null;
  nextEventsMem: Record<string, SeenEventCursor> | null;
  wroteStorage: boolean;
  evictedTaskIds: string[];
} {
  const max = opts?.max ?? SEEN_TASKS_MAX;
  if (!entries || entries.length === 0) {
    return { nextMem: null, nextEventsMem: null, wroteStorage: false, evictedTaskIds: [] };
  }

  const delta = new Map<string, { w: number; ev?: SeenEventCursor }>();
  for (const entry of entries) {
    const id = entry.taskId?.trim();
    if (!id) continue;
    const w = typeof entry.watermark === 'number' && Number.isFinite(entry.watermark) && entry.watermark > 0 ? entry.watermark : 0;
    const ev = mergeCursor(undefined, entry.seenEventSeq, entry.seenEventId);
    if (w <= 0 && !ev) continue;
    const prev = delta.get(id);
    if (!prev) {
      delta.set(id, { w, ...(ev ? { ev } : {}) });
    } else {
      delta.set(id, {
        w: Math.max(prev.w, w),
        ev: mergeCursor(prev.ev, ev?.seq, ev?.eventId),
      });
    }
  }
  if (delta.size === 0) {
    return { nextMem: null, nextEventsMem: null, wroteStorage: false, evictedTaskIds: [] };
  }

  const touchBase = typeof opts?.nowMs === 'number' && Number.isFinite(opts.nowMs) ? opts.nowMs : Date.now();
  let nextMem: Record<string, number> | null = null;
  let nextEventsMem: Record<string, SeenEventCursor> | null = null;
  let wroteStorage = false;
  const protectedIds = new Set<string>(delta.keys());
  const curEvents = opts?.currentEventsMem ?? {};

  for (const [id, cand] of delta) {
    const key = seenTaskStorageKey(id);
    let storedRec: SeenTaskRecord | null = null;
    if (storage) {
      try {
        storedRec = parseSeenTaskRecord(storage.getItem(key));
      } catch {
        storedRec = null;
      }
    }
    const storedW = storedRec?.w ?? 0;
    const memW = currentMem[id] ?? 0;
    const finalW = Math.max(storedW, memW, cand.w);

    const storedEv: SeenEventCursor | undefined = storedRec?.es
      ? { seq: storedRec.es, ...(storedRec.ei ? { eventId: storedRec.ei } : {}) }
      : undefined;
    const memEv = curEvents[id];
    const finalEv = mergeCursor(mergeCursor(storedEv, memEv?.seq, memEv?.eventId), cand.ev?.seq, cand.ev?.eventId);

    const storageAdvanced = finalW > storedW || isCursorNewer(finalEv, storedEv);
    if (storage && storageAdvanced) {
      const nextTouch = Math.max(touchBase, (storedRec?.r ?? 0) + 1);
      try {
        storage.setItem(
          key,
          serializeSeenRecord({
            w: finalW,
            r: nextTouch,
            ...(finalEv ? { es: finalEv.seq, ...(finalEv.eventId ? { ei: finalEv.eventId } : {}) } : {}),
          }),
        );
        wroteStorage = true;
      } catch {
        // storage may be unavailable or full
      }
    }

    if (finalW > memW) {
      if (!nextMem) nextMem = { ...currentMem };
      delete nextMem[id];
      nextMem[id] = finalW;
    }
    if (isCursorNewer(finalEv, memEv) && finalEv) {
      if (!nextEventsMem) nextEventsMem = { ...curEvents };
      delete nextEventsMem[id];
      nextEventsMem[id] = finalEv;
    }
  }

  let evictedTaskIds: string[] = [];
  if (wroteStorage && storage) {
    evictedTaskIds = evictOverflowSeenTasksInStorage(storage, max, protectedIds);
    if (evictedTaskIds.length > 0) {
      for (const evictedId of evictedTaskIds) {
        if (nextMem) delete nextMem[evictedId];
        if (nextEventsMem) delete nextEventsMem[evictedId];
      }
    }
  }

  if (nextMem) pruneMemoryMapByInsertionOrder(nextMem, max);
  if (nextEventsMem) pruneMemoryMapByInsertionOrder(nextEventsMem, max);

  return { nextMem, nextEventsMem, wroteStorage, evictedTaskIds };
}

/** Extracts monotonic SeenTaskEntry items (including seenEventSeq/seenEventId) from a live BootstrapResponse. */
export function extractBootstrapSeenEntries(boot: {
  seenTasks?: Readonly<Record<string, number>> | null;
  seenEvents?: Readonly<Record<string, SeenEventCursor>> | null;
  activeTasks?: ReadonlyArray<{
    taskId: string;
    seenReadyVersion?: number | null;
    seenEventSeq?: number | null;
    seenEventId?: string | null;
  }>;
  openInboxItems?: ReadonlyArray<{ taskId?: string; seenReadyVersion?: number | null }>;
}): SeenTaskEntry[] {
  const byId = new Map<string, { w: number; ev?: SeenEventCursor }>();
  const addW = (taskId: string | undefined, w: number | null | undefined) => {
    const id = taskId?.trim();
    if (!id || typeof w !== 'number' || !Number.isFinite(w) || w <= 0) return;
    const prev = byId.get(id);
    if (!prev) byId.set(id, { w });
    else if (w > prev.w) prev.w = w;
  };
  const addEv = (taskId: string | undefined, seq: number | null | undefined, eventId?: string | null) => {
    const id = taskId?.trim();
    if (!id || typeof seq !== 'number' || !Number.isFinite(seq) || seq <= 0) return;
    const prev = byId.get(id);
    const merged = mergeCursor(prev?.ev, seq, eventId ?? undefined);
    if (!merged) return;
    if (!prev) byId.set(id, { w: 0, ev: merged });
    else prev.ev = merged;
  };

  if (boot.seenTasks) {
    for (const [id, w] of Object.entries(boot.seenTasks)) addW(id, w);
  }
  if (boot.seenEvents) {
    for (const [id, cur] of Object.entries(boot.seenEvents)) {
      if (cur) addEv(id, cur.seq, cur.eventId);
    }
  }
  for (const t of boot.activeTasks ?? []) {
    addW(t.taskId, t.seenReadyVersion);
    addEv(t.taskId, t.seenEventSeq, t.seenEventId);
  }
  for (const it of boot.openInboxItems ?? []) {
    addW(it.taskId, it.seenReadyVersion);
  }
  return [...byId.entries()].map(([taskId, rec]) => ({
    taskId,
    ...(rec.w > 0 ? { watermark: rec.w } : {}),
    ...(rec.ev ? { seenEventSeq: rec.ev.seq, ...(rec.ev.eventId ? { seenEventId: rec.ev.eventId } : {}) } : {}),
  }));
}

export interface SeenFlushOptions {
  keepalive?: boolean;
}

export interface SeenSyncClient {
  getSeenTasks(): Record<string, number>;
  getSeenEvents(): Record<string, SeenEventCursor>;
  markLocalSeen(entries: ReadonlyArray<SeenTaskEntry>, nowMs?: number): Record<string, number>;
  markLocalSeenEvent(taskId: string, seq: number, eventId?: string, nowMs?: number): Record<string, SeenEventCursor>;
  ingestStorageObservation(taskId: string, watermark: number, seenEventSeq?: number, seenEventId?: string): Record<string, number>;
  ingestRemoteSeen(entries: ReadonlyArray<SeenTaskEntry> | Readonly<Record<string, number>>, nowMs?: number): Record<string, number>;
  ingestRemoteSeenEvents(
    entries: ReadonlyArray<{ taskId: string; seq: number; eventId?: string }> | Readonly<Record<string, SeenEventCursor>>,
    nowMs?: number,
  ): Record<string, SeenEventCursor>;
  reconcileBootstrap(
    workspaceScope: string,
    boot: {
      seenTasks?: Readonly<Record<string, number>> | null;
      seenEvents?: Readonly<Record<string, SeenEventCursor>> | null;
      activeTasks?: ReadonlyArray<{
        taskId: string;
        seenReadyVersion?: number | null;
        seenEventSeq?: number | null;
        seenEventId?: string | null;
      }>;
      openInboxItems?: ReadonlyArray<{ taskId?: string; seenReadyVersion?: number | null }>;
    },
    nowMs?: number,
  ): Promise<Record<string, number>>;
  flushPending(opts?: SeenFlushOptions): Promise<boolean>;
}

function shallowEqualSeenMaps(a: Readonly<Record<string, number>>, b: Readonly<Record<string, number>>): boolean {
  const aKeys = Object.keys(a);
  const bKeys = Object.keys(b);
  if (aKeys.length !== bKeys.length) return false;
  for (const k of aKeys) {
    if (a[k] !== b[k]) return false;
  }
  return true;
}

function shallowEqualSeenEventMaps(
  a: Readonly<Record<string, SeenEventCursor>>,
  b: Readonly<Record<string, SeenEventCursor>>,
): boolean {
  const aKeys = Object.keys(a);
  const bKeys = Object.keys(b);
  if (aKeys.length !== bKeys.length) return false;
  for (const k of aKeys) {
    if (a[k]?.seq !== b[k]?.seq || a[k]?.eventId !== b[k]?.eventId) return false;
  }
  return true;
}

function normalizeHubResponse(raw: Record<string, number> | SeenSyncHubResponse | null | undefined): {
  seenTasks: Record<string, number>;
  seenEvents: Record<string, SeenEventCursor>;
} {
  if (!raw || typeof raw !== 'object') return { seenTasks: {}, seenEvents: {} };
  if ('seenTasks' in raw || 'seenEvents' in raw) {
    const resp = raw as SeenSyncHubResponse;
    return {
      seenTasks: { ...(resp.seenTasks ?? {}) },
      seenEvents: { ...(resp.seenEvents ?? {}) },
    };
  }
  return { seenTasks: { ...(raw as Record<string, number>) }, seenEvents: {} };
}

/**
 * Creates a standalone cross-device seen-watermark & seen-event-cursor sync client backed by an
 * isolated `StorageLike` and an async `sendToHub` transport.
 */
export function createSeenSyncClient(opts: {
  getStorage: () => StorageLike | null | undefined;
  sendToHub?: (
    entries: SeenSyncWireEntry[],
    flushOpts?: SeenFlushOptions,
  ) => Promise<Record<string, number> | SeenSyncHubResponse>;
  onChange?: (nextSeen: Record<string, number>, nextSeenEvents: Record<string, SeenEventCursor>) => void;
}): SeenSyncClient {
  let baseSeenTasks: Record<string, number> = readSeenTasksFromStorage(opts.getStorage());
  let baseSeenEvents: Record<string, SeenEventCursor> = readSeenEventsFromStorage(opts.getStorage());
  const pendingMem = new Map<string, number>();
  const pendingEventsMem = new Map<string, SeenEventCursor>();
  const confirmedRemote: Record<string, number> = {};
  const confirmedRemoteEvents: Record<string, SeenEventCursor> = {};
  let inFlight: Promise<boolean> | null = null;
  let reflushRequested = false;
  let reflushOnSuccessOnly = false;

  const hydratePendingFromStorage = (storage: StorageLike | null | undefined) => {
    for (const [id, w] of Object.entries(readPendingSeenTasksFromStorage(storage))) {
      if (w > (confirmedRemote[id] ?? 0) && w > (pendingMem.get(id) ?? 0)) {
        pendingMem.set(id, w);
      }
    }
    for (const [id, ev] of Object.entries(readPendingSeenEventsFromStorage(storage))) {
      if (isCursorNewer(ev, confirmedRemoteEvents[id]) && isCursorNewer(ev, pendingEventsMem.get(id))) {
        pendingEventsMem.set(id, ev);
      }
    }
  };
  hydratePendingFromStorage(opts.getStorage());

  const buildVisibleSeenTasks = (base: Readonly<Record<string, number>>): Record<string, number> => {
    const merged: Record<string, number> = { ...base };
    for (const [id, remoteW] of Object.entries(confirmedRemote)) {
      if (remoteW > (merged[id] ?? 0)) merged[id] = remoteW;
    }
    for (const [id, pendingW] of pendingMem) {
      if (pendingW > (merged[id] ?? 0)) merged[id] = pendingW;
    }
    return merged;
  };

  const buildVisibleSeenEvents = (
    base: Readonly<Record<string, SeenEventCursor>>,
  ): Record<string, SeenEventCursor> => {
    const merged: Record<string, SeenEventCursor> = { ...base };
    for (const [id, remoteEv] of Object.entries(confirmedRemoteEvents)) {
      const next = mergeCursor(merged[id], remoteEv.seq, remoteEv.eventId);
      if (next) merged[id] = next;
    }
    for (const [id, pendingEv] of pendingEventsMem) {
      const next = mergeCursor(merged[id], pendingEv.seq, pendingEv.eventId);
      if (next) merged[id] = next;
    }
    return merged;
  };

  let visibleSeenTasks: Record<string, number> = buildVisibleSeenTasks(baseSeenTasks);
  let visibleSeenEvents: Record<string, SeenEventCursor> = buildVisibleSeenEvents(baseSeenEvents);

  const commitMem = (
    nextBase: Record<string, number> | null,
    nextEventsBase: Record<string, SeenEventCursor> | null,
    forceRecompute = false,
  ) => {
    if (nextBase) baseSeenTasks = nextBase;
    if (nextEventsBase) baseSeenEvents = nextEventsBase;
    if (!nextBase && !nextEventsBase && !forceRecompute) {
      return visibleSeenTasks;
    }
    const candTasks = buildVisibleSeenTasks(baseSeenTasks);
    const candEvents = buildVisibleSeenEvents(baseSeenEvents);
    const tasksChanged = !shallowEqualSeenMaps(visibleSeenTasks, candTasks);
    const eventsChanged = !shallowEqualSeenEventMaps(visibleSeenEvents, candEvents);
    if (tasksChanged || eventsChanged) {
      if (tasksChanged) visibleSeenTasks = candTasks;
      if (eventsChanged) visibleSeenEvents = candEvents;
      opts.onChange?.(visibleSeenTasks, visibleSeenEvents);
    }
    return visibleSeenTasks;
  };

  const toEntryArray = (
    input: ReadonlyArray<SeenTaskEntry> | Readonly<Record<string, number>>,
  ): SeenTaskEntry[] => {
    if (Array.isArray(input)) return [...input];
    return Object.entries(input as Readonly<Record<string, number>>).map(([taskId, watermark]) => ({
      taskId,
      watermark,
    }));
  };

  const ingestRemoteSeen = (
    input: ReadonlyArray<SeenTaskEntry> | Readonly<Record<string, number>>,
    nowMs?: number,
  ): Record<string, number> => {
    const entries = toEntryArray(input);
    const storage = opts.getStorage();
    hydratePendingFromStorage(storage);
    if (entries.length === 0) return commitMem(null, null, true);
    const ackMap: Record<string, number> = {};
    const ackEventsMap: Record<string, number> = {};
    let stateChanged = false;
    for (const e of entries) {
      const id = e.taskId?.trim();
      if (!id) continue;
      if (typeof e.watermark === 'number' && Number.isFinite(e.watermark) && e.watermark > 0) {
        if (e.watermark > (confirmedRemote[id] ?? 0)) {
          confirmedRemote[id] = e.watermark;
          stateChanged = true;
        }
        ackMap[id] = Math.max(ackMap[id] ?? 0, e.watermark);
        if (pendingMem.has(id) && (pendingMem.get(id) ?? 0) <= e.watermark) {
          pendingMem.delete(id);
          stateChanged = true;
        }
      }
      const ev = mergeCursor(undefined, e.seenEventSeq, e.seenEventId);
      if (ev) {
        if (isCursorNewer(ev, confirmedRemoteEvents[id])) {
          confirmedRemoteEvents[id] = mergeCursor(confirmedRemoteEvents[id], ev.seq, ev.eventId)!;
          stateChanged = true;
        }
        ackEventsMap[id] = Math.max(ackEventsMap[id] ?? 0, ev.seq);
        const pendEv = pendingEventsMem.get(id);
        if (pendEv && pendEv.seq <= ev.seq) {
          pendingEventsMem.delete(id);
          stateChanged = true;
        }
      }
    }
    ackPendingSeenTasks(storage, ackMap, ackEventsMap);
    const { nextMem, nextEventsMem } = persistMergedSeenTasks(storage, baseSeenTasks, entries, {
      nowMs,
      currentEventsMem: baseSeenEvents,
    });
    return commitMem(nextMem, nextEventsMem, stateChanged || pendingMem.size > 0 || pendingEventsMem.size > 0);
  };

  const ingestRemoteSeenEvents = (
    input: ReadonlyArray<{ taskId: string; seq: number; eventId?: string }> | Readonly<Record<string, SeenEventCursor>>,
    nowMs?: number,
  ): Record<string, SeenEventCursor> => {
    const entries: SeenTaskEntry[] = Array.isArray(input)
      ? input.map((e) => ({ taskId: e.taskId, seenEventSeq: e.seq, seenEventId: e.eventId }))
      : Object.entries(input as Readonly<Record<string, SeenEventCursor>>).map(([taskId, cur]) => ({
          taskId,
          seenEventSeq: cur.seq,
          seenEventId: cur.eventId,
        }));
    ingestRemoteSeen(entries, nowMs);
    return visibleSeenEvents;
  };

  const runSingleFlushPass = async (flushOpts?: SeenFlushOptions): Promise<boolean> => {
    const storage = opts.getStorage();
    hydratePendingFromStorage(storage);

    const taskIds = new Set<string>([...pendingMem.keys(), ...pendingEventsMem.keys()]);
    const batch: SeenSyncWireEntry[] = [];
    for (const taskId of taskIds) {
      let w = pendingMem.get(taskId) ?? 0;
      if (w > 0 && w <= (confirmedRemote[taskId] ?? 0)) {
        pendingMem.delete(taskId);
        ackPendingSeenTasks(storage, { [taskId]: w });
        w = 0;
      }
      let ev = pendingEventsMem.get(taskId);
      if (ev && !isCursorNewer(ev, confirmedRemoteEvents[taskId])) {
        pendingEventsMem.delete(taskId);
        ackPendingSeenTasks(storage, {}, { [taskId]: ev.seq });
        ev = undefined;
      }
      if (w > 0 || ev) {
        batch.push({
          taskId,
          ...(w > 0 ? { readyVersion: w } : {}),
          ...(ev ? { seenEventSeq: ev.seq, ...(ev.eventId ? { seenEventId: ev.eventId } : {}) } : {}),
        });
      }
    }
    if (batch.length === 0) return true;

    const sentBatch = batch.slice(0, SEEN_TASKS_MAX);
    const hasMorePages = batch.length > sentBatch.length;
    try {
      const rawResp = await opts.sendToHub!(sentBatch, flushOpts);
      const { seenTasks: remoteSeen, seenEvents: remoteEvents } = normalizeHubResponse(rawResp);
      const ackMap: Record<string, number> = {};
      const ackEventsMap: Record<string, number> = {};
      let pendingChanged = false;

      for (const sent of sentBatch) {
        if (sent.readyVersion && sent.readyVersion > 0) {
          const srvW = remoteSeen[sent.taskId] ?? 0;
          const effectiveAck = Math.max(sent.readyVersion, srvW);
          ackMap[sent.taskId] = effectiveAck;
          if (srvW > (confirmedRemote[sent.taskId] ?? 0)) {
            confirmedRemote[sent.taskId] = srvW;
          } else if (sent.readyVersion > (confirmedRemote[sent.taskId] ?? 0) && srvW === sent.readyVersion) {
            confirmedRemote[sent.taskId] = sent.readyVersion;
          }
          if (pendingMem.has(sent.taskId) && (pendingMem.get(sent.taskId) ?? 0) <= effectiveAck) {
            pendingMem.delete(sent.taskId);
            pendingChanged = true;
          }
        }
        if (sent.seenEventSeq && sent.seenEventSeq > 0) {
          const srvEv = remoteEvents[sent.taskId];
          const effectiveSeq = Math.max(sent.seenEventSeq, srvEv?.seq ?? 0);
          ackEventsMap[sent.taskId] = effectiveSeq;
          if (srvEv && isCursorNewer(srvEv, confirmedRemoteEvents[sent.taskId])) {
            confirmedRemoteEvents[sent.taskId] = mergeCursor(confirmedRemoteEvents[sent.taskId], srvEv.seq, srvEv.eventId)!;
          }
          const pendEv = pendingEventsMem.get(sent.taskId);
          if (pendEv && pendEv.seq <= effectiveSeq) {
            pendingEventsMem.delete(sent.taskId);
            pendingChanged = true;
          }
        }
      }
      ackPendingSeenTasks(opts.getStorage(), ackMap, ackEventsMap);

      const mergedRemoteEntries: SeenTaskEntry[] = [];
      const remoteIds = new Set<string>([...Object.keys(remoteSeen), ...Object.keys(remoteEvents)]);
      for (const id of remoteIds) {
        const w = remoteSeen[id];
        const ev = remoteEvents[id];
        mergedRemoteEntries.push({
          taskId: id,
          ...(w && w > 0 ? { watermark: w } : {}),
          ...(ev && ev.seq > 0 ? { seenEventSeq: ev.seq, ...(ev.eventId ? { seenEventId: ev.eventId } : {}) } : {}),
        });
      }
      if (mergedRemoteEntries.length > 0) {
        ingestRemoteSeen(mergedRemoteEntries);
      } else if (pendingChanged) {
        commitMem(null, null, true);
      }
      if (hasMorePages) {
        reflushOnSuccessOnly = true;
      }
      return true;
    } catch {
      return false;
    }
  };

  const startFlush = (hasNewPending: boolean, flushOpts?: SeenFlushOptions): Promise<boolean> => {
    if (!opts.sendToHub) return Promise.resolve(false);
    if (inFlight) {
      if (flushOpts?.keepalive) {
        return runSingleFlushPass(flushOpts);
      }
      if (hasNewPending) reflushRequested = true;
      else reflushOnSuccessOnly = true;
      return inFlight;
    }

    const runLoop = async (): Promise<boolean> => {
      let ok = true;
      do {
        reflushRequested = false;
        reflushOnSuccessOnly = false;
        ok = await runSingleFlushPass(flushOpts);
      } while (reflushRequested || (ok && reflushOnSuccessOnly));
      return ok;
    };

    inFlight = runLoop().finally(() => {
      inFlight = null;
    });
    return inFlight;
  };

  const flushPending = async (flushOpts?: SeenFlushOptions): Promise<boolean> => startFlush(true, flushOpts);

  const markLocalSeen = (entries: ReadonlyArray<SeenTaskEntry>, nowMs?: number): Record<string, number> => {
    if (!entries || entries.length === 0) return visibleSeenTasks;
    const storage = opts.getStorage();
    hydratePendingFromStorage(storage);

    let addedPending = false;
    for (const e of entries) {
      const id = e.taskId?.trim();
      if (!id) continue;
      if (typeof e.watermark === 'number' && Number.isFinite(e.watermark) && e.watermark > 0) {
        if (e.watermark > (confirmedRemote[id] ?? 0) && e.watermark > (pendingMem.get(id) ?? 0)) {
          pendingMem.set(id, e.watermark);
          addedPending = true;
        }
      }
      const ev = mergeCursor(undefined, e.seenEventSeq, e.seenEventId);
      if (ev && isCursorNewer(ev, confirmedRemoteEvents[id]) && isCursorNewer(ev, pendingEventsMem.get(id))) {
        pendingEventsMem.set(id, mergeCursor(pendingEventsMem.get(id), ev.seq, ev.eventId)!);
        addedPending = true;
      }
    }
    if (enqueuePendingSeenTasks(storage, entries, { confirmedRemote, confirmedRemoteEvents, nowMs })) {
      addedPending = true;
    }

    const { nextMem, nextEventsMem } = persistMergedSeenTasks(storage, baseSeenTasks, entries, {
      nowMs,
      currentEventsMem: baseSeenEvents,
    });
    commitMem(nextMem, nextEventsMem, addedPending);

    if (addedPending) {
      void startFlush(true);
    }
    return visibleSeenTasks;
  };

  const markLocalSeenEvent = (
    taskId: string,
    seq: number,
    eventId?: string,
    nowMs?: number,
  ): Record<string, SeenEventCursor> => {
    const id = taskId.trim();
    if (!id || !Number.isFinite(seq) || seq <= 0) return visibleSeenEvents;
    markLocalSeen([{ taskId: id, seenEventSeq: Math.trunc(seq), seenEventId: eventId?.trim() || undefined }], nowMs);
    return visibleSeenEvents;
  };

  const reconcileBootstrap = async (
    workspaceScope: string,
    boot: {
      seenTasks?: Readonly<Record<string, number>> | null;
      seenEvents?: Readonly<Record<string, SeenEventCursor>> | null;
      activeTasks?: ReadonlyArray<{
        taskId: string;
        seenReadyVersion?: number | null;
        seenEventSeq?: number | null;
        seenEventId?: string | null;
      }>;
      openInboxItems?: ReadonlyArray<{ taskId?: string; seenReadyVersion?: number | null }>;
    },
    nowMs?: number,
  ): Promise<Record<string, number>> => {
    const storage = opts.getStorage();
    hydratePendingFromStorage(storage);
    const storedTasks = readSeenTasksFromStorage(storage);
    const storedEvents = readSeenEventsFromStorage(storage);
    const storedIds = new Set<string>([...Object.keys(storedTasks), ...Object.keys(storedEvents)]);
    const fromStorage: SeenTaskEntry[] = [...storedIds].map((taskId) => ({
      taskId,
      ...(storedTasks[taskId] ? { watermark: storedTasks[taskId] } : {}),
      ...(storedEvents[taskId]
        ? { seenEventSeq: storedEvents[taskId].seq, seenEventId: storedEvents[taskId].eventId }
        : {}),
    }));
    if (fromStorage.length > 0) {
      const { nextMem, nextEventsMem } = persistMergedSeenTasks(storage, baseSeenTasks, fromStorage, {
        nowMs,
        currentEventsMem: baseSeenEvents,
      });
      commitMem(nextMem, nextEventsMem, true);
    } else if (pendingMem.size > 0 || pendingEventsMem.size > 0) {
      commitMem(null, null, true);
    }

    const remoteEntries = extractBootstrapSeenEntries(boot);
    const serverMap: Record<string, number> = {};
    for (const e of remoteEntries) {
      if (e.watermark && e.watermark > 0) serverMap[e.taskId] = e.watermark;
    }

    const migrated = enqueueUpgradeSeenMigration(storage, workspaceScope, serverMap, nowMs);
    for (const m of migrated) {
      if (
        m.watermark &&
        m.watermark > (confirmedRemote[m.taskId] ?? 0) &&
        m.watermark > (pendingMem.get(m.taskId) ?? 0)
      ) {
        pendingMem.set(m.taskId, m.watermark);
      }
    }
    ingestRemoteSeen(remoteEntries, nowMs);
    await startFlush(migrated.length > 0 || pendingMem.size > 0 || pendingEventsMem.size > 0);
    return visibleSeenTasks;
  };

  const ingestStorageObservation = (
    taskId: string,
    watermark: number,
    seenEventSeq?: number,
    seenEventId?: string,
  ): Record<string, number> => {
    const id = taskId.trim();
    if (!id) return visibleSeenTasks;
    const storage = opts.getStorage();
    hydratePendingFromStorage(storage);
    const mergedW = Number.isFinite(watermark) && watermark > 0 ? mergeSeenTaskWatermark(baseSeenTasks, id, watermark) : null;
    const mergedEv =
      typeof seenEventSeq === 'number' && Number.isFinite(seenEventSeq) && seenEventSeq > 0
        ? mergeSeenEventCursor(baseSeenEvents, id, seenEventSeq, seenEventId)
        : null;
    return commitMem(mergedW, mergedEv, true);
  };

  return {
    getSeenTasks: () => visibleSeenTasks,
    getSeenEvents: () => visibleSeenEvents,
    markLocalSeen,
    markLocalSeenEvent,
    ingestStorageObservation,
    ingestRemoteSeen,
    ingestRemoteSeenEvents,
    reconcileBootstrap,
    flushPending,
  };
}
