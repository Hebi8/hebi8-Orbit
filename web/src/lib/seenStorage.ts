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

export interface SeenTaskEntry {
  taskId: string;
  watermark: number;
}

export interface SeenSyncWireEntry {
  taskId: string;
  readyVersion: number;
}

export interface SeenTaskRecord {
  /** Hub monotonic readyVersion watermark (NEVER browser wall clock). */
  w: number;
  /** Local last-read timestamp used strictly for LRU eviction order. */
  r: number;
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
    const obj = parsed as { w?: unknown; r?: unknown };
    if (typeof obj.w !== 'number' || !Number.isFinite(obj.w) || obj.w <= 0) return null;
    const r = typeof obj.r === 'number' && Number.isFinite(obj.r) && obj.r >= 0 ? obj.r : 0;
    return { w: obj.w, r };
  } catch {
    return null;
  }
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

/** Monotonically enqueues locally observed read watermarks into `orbit.seen.pending.v1.<taskId>`. */
export function enqueuePendingSeenTasks(
  storage: StorageLike | null | undefined,
  entries: ReadonlyArray<SeenTaskEntry>,
  opts?: { confirmedRemote?: Readonly<Record<string, number>>; nowMs?: number },
): boolean {
  if (!storage || !entries || entries.length === 0) return false;
  const nowMs = typeof opts?.nowMs === 'number' && Number.isFinite(opts.nowMs) ? opts.nowMs : Date.now();
  let wrote = false;
  for (const entry of entries) {
    const id = entry.taskId?.trim();
    if (!id || !Number.isFinite(entry.watermark) || entry.watermark <= 0) continue;
    if ((opts?.confirmedRemote?.[id] ?? 0) >= entry.watermark) continue;
    const key = pendingSeenTaskStorageKey(id);
    try {
      const prev = parseSeenTaskRecord(storage.getItem(key));
      const prevW = prev?.w ?? 0;
      if (entry.watermark > prevW) {
        storage.setItem(key, JSON.stringify({ w: entry.watermark, r: Math.max(nowMs, (prev?.r ?? 0) + 1) } satisfies SeenTaskRecord));
        wrote = true;
      }
    } catch {
      // storage may be unavailable or full
    }
  }
  return wrote;
}

/**
 * Acknowledges synced pending entries up to `Math.max(sentWatermark, serverAckWatermark)`.
 * Preserves any newer local observation (`pending.w > ackW`) that occurred while the request was in flight.
 */
export function ackPendingSeenTasks(
  storage: StorageLike | null | undefined,
  acknowledged: Readonly<Record<string, number>>,
): void {
  if (!storage) return;
  for (const [rawId, ackW] of Object.entries(acknowledged)) {
    const id = rawId.trim();
    if (!id || !Number.isFinite(ackW) || ackW <= 0) continue;
    const key = pendingSeenTaskStorageKey(id);
    try {
      const cur = parseSeenTaskRecord(storage.getItem(key));
      if (cur && cur.w <= ackW) {
        storage.removeItem(key);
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
 * Because it submits the exact stored `localW` (never bumping to current `readyVersion`), genuinely
 * newer unread results (`readyVersion > localW`) remain unread after Hub clamps `MIN(localW, readyVersion)`.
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
  // Refresh insertion order so in-memory eviction (if needed) also respects recency.
  delete next[id];
  next[id] = watermark;
  pruneMemoryMapByInsertionOrder(next, max);
  return next;
}

function pruneMemoryMapByInsertionOrder(map: Record<string, number>, max: number) {
  const keys = Object.keys(map);
  if (keys.length <= max) return;
  for (const k of keys.slice(0, keys.length - max)) {
    delete map[k];
  }
}

/**
 * Evicts the least-recently-read (`r` ascending) `orbit.seen.v2.*` keys when total persisted keys
 * exceed `max`, so newly-read low-watermark tasks are NEVER evicted behind older high-version tasks.
 */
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
 * Per-task lock-free multi-tab-safe persistence for seenTasks:
 * 1. Each task occupies its own `orbit.seen.v2.<taskId>` key (`{ w: watermark, r: touchedAt }`),
 *    eliminating cross-tab whole-table clobbering when tabs mark different tasks concurrently.
 * 2. Before writing a task's key, reads that task's latest persisted `w` and writes ONLY when
 *    `Math.max(storedW, memW, candidateW) > storedW` (monotonic & strictly idempotent).
 * 3. When total persisted keys exceed `max`, evicts strictly by oldest `r` (LRU), never by `w`.
 */
export function persistMergedSeenTasks(
  storage: StorageLike | null | undefined,
  currentMem: Readonly<Record<string, number>>,
  entries: ReadonlyArray<SeenTaskEntry>,
  opts?: { max?: number; nowMs?: number },
): { nextMem: Record<string, number> | null; wroteStorage: boolean; evictedTaskIds: string[] } {
  const max = opts?.max ?? SEEN_TASKS_MAX;
  if (!entries || entries.length === 0) {
    return { nextMem: null, wroteStorage: false, evictedTaskIds: [] };
  }

  const delta = new Map<string, number>();
  for (const entry of entries) {
    const id = entry.taskId?.trim();
    if (!id || !Number.isFinite(entry.watermark) || entry.watermark <= 0) continue;
    const prev = delta.get(id) ?? 0;
    if (entry.watermark > prev) {
      delta.set(id, entry.watermark);
    }
  }
  if (delta.size === 0) {
    return { nextMem: null, wroteStorage: false, evictedTaskIds: [] };
  }

  const touchBase = typeof opts?.nowMs === 'number' && Number.isFinite(opts.nowMs) ? opts.nowMs : Date.now();
  let nextMem: Record<string, number> | null = null;
  let wroteStorage = false;
  const protectedIds = new Set<string>(delta.keys());

  for (const [id, candidateW] of delta) {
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
    const finalW = Math.max(storedW, memW, candidateW);

    if (storage && finalW > storedW) {
      const nextTouch = Math.max(touchBase, (storedRec?.r ?? 0) + 1);
      try {
        storage.setItem(key, JSON.stringify({ w: finalW, r: nextTouch } satisfies SeenTaskRecord));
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
  }

  let evictedTaskIds: string[] = [];
  if (wroteStorage && storage) {
    evictedTaskIds = evictOverflowSeenTasksInStorage(storage, max, protectedIds);
    if (evictedTaskIds.length > 0 && nextMem) {
      for (const evictedId of evictedTaskIds) {
        delete nextMem[evictedId];
      }
    }
  }

  if (nextMem) {
    pruneMemoryMapByInsertionOrder(nextMem, max);
  }

  return { nextMem, wroteStorage, evictedTaskIds };
}

/** Extracts monotonic SeenTaskEntry items from a live BootstrapResponse (`seenTasks`, `activeTasks`, `openInboxItems`). */
export function extractBootstrapSeenEntries(boot: {
  seenTasks?: Readonly<Record<string, number>> | null;
  activeTasks?: ReadonlyArray<{ taskId: string; seenReadyVersion?: number | null }>;
  openInboxItems?: ReadonlyArray<{ taskId?: string; seenReadyVersion?: number | null }>;
}): SeenTaskEntry[] {
  const byId = new Map<string, number>();
  const add = (taskId: string | undefined, w: number | null | undefined) => {
    const id = taskId?.trim();
    if (!id || typeof w !== 'number' || !Number.isFinite(w) || w <= 0) return;
    if (w > (byId.get(id) ?? 0)) byId.set(id, w);
  };
  if (boot.seenTasks) {
    for (const [id, w] of Object.entries(boot.seenTasks)) {
      add(id, w);
    }
  }
  for (const t of boot.activeTasks ?? []) {
    add(t.taskId, t.seenReadyVersion);
  }
  for (const it of boot.openInboxItems ?? []) {
    add(it.taskId, it.seenReadyVersion);
  }
  return [...byId.entries()].map(([taskId, watermark]) => ({ taskId, watermark }));
}

export interface SeenFlushOptions {
  keepalive?: boolean;
}

export interface SeenSyncClient {
  getSeenTasks(): Record<string, number>;
  markLocalSeen(entries: ReadonlyArray<SeenTaskEntry>, nowMs?: number): Record<string, number>;
  ingestStorageObservation(taskId: string, watermark: number): Record<string, number>;
  ingestRemoteSeen(entries: ReadonlyArray<SeenTaskEntry> | Readonly<Record<string, number>>, nowMs?: number): Record<string, number>;
  reconcileBootstrap(
    workspaceScope: string,
    boot: {
      seenTasks?: Readonly<Record<string, number>> | null;
      activeTasks?: ReadonlyArray<{ taskId: string; seenReadyVersion?: number | null }>;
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

/**
 * Creates a standalone cross-device seen-watermark sync client backed by an isolated `StorageLike`
 * and an async `sendToHub` transport (used both by the live workbench store and multi-device tests).
 */
export function createSeenSyncClient(opts: {
  getStorage: () => StorageLike | null | undefined;
  sendToHub?: (entries: SeenSyncWireEntry[], flushOpts?: SeenFlushOptions) => Promise<Record<string, number>>;
  onChange?: (nextSeen: Record<string, number>) => void;
}): SeenSyncClient {
  let baseSeenTasks: Record<string, number> = readSeenTasksFromStorage(opts.getStorage());
  const pendingMem = new Map<string, number>();
  const confirmedRemote: Record<string, number> = {};
  let inFlight: Promise<boolean> | null = null;
  let reflushRequested = false;
  let reflushOnSuccessOnly = false;

  const hydratePendingFromStorage = (storage: StorageLike | null | undefined) => {
    for (const [id, w] of Object.entries(readPendingSeenTasksFromStorage(storage))) {
      if (w > (confirmedRemote[id] ?? 0) && w > (pendingMem.get(id) ?? 0)) {
        pendingMem.set(id, w);
      }
    }
  };
  hydratePendingFromStorage(opts.getStorage());

  const buildVisibleSeenTasks = (base: Readonly<Record<string, number>>): Record<string, number> => {
    const merged: Record<string, number> = { ...base };
    for (const [id, remoteW] of Object.entries(confirmedRemote)) {
      if (remoteW > (merged[id] ?? 0)) {
        merged[id] = remoteW;
      }
    }
    for (const [id, pendingW] of pendingMem) {
      if (pendingW > (merged[id] ?? 0)) {
        merged[id] = pendingW;
      }
    }
    return merged;
  };

  let visibleSeenTasks: Record<string, number> = buildVisibleSeenTasks(baseSeenTasks);

  const commitMem = (nextBase: Record<string, number> | null, forceRecompute = false) => {
    if (nextBase) {
      baseSeenTasks = nextBase;
    }
    if (!nextBase && !forceRecompute) {
      return visibleSeenTasks;
    }
    const candidate = buildVisibleSeenTasks(baseSeenTasks);
    if (!shallowEqualSeenMaps(visibleSeenTasks, candidate)) {
      visibleSeenTasks = candidate;
      opts.onChange?.(visibleSeenTasks);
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
    if (entries.length === 0) return commitMem(null, true);
    const ackMap: Record<string, number> = {};
    let stateChanged = false;
    for (const e of entries) {
      const id = e.taskId?.trim();
      if (!id || !Number.isFinite(e.watermark) || e.watermark <= 0) continue;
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
    ackPendingSeenTasks(storage, ackMap);
    const { nextMem } = persistMergedSeenTasks(storage, baseSeenTasks, entries, { nowMs });
    return commitMem(nextMem, stateChanged || pendingMem.size > 0);
  };

  const runSingleFlushPass = async (flushOpts?: SeenFlushOptions): Promise<boolean> => {
    const storage = opts.getStorage();
    hydratePendingFromStorage(storage);
    const batch: SeenSyncWireEntry[] = [];
    for (const [taskId, w] of pendingMem) {
      if (w > (confirmedRemote[taskId] ?? 0)) {
        batch.push({ taskId, readyVersion: w });
      } else {
        pendingMem.delete(taskId);
        ackPendingSeenTasks(storage, { [taskId]: w });
      }
    }
    if (batch.length === 0) return true;

    const sentBatch = batch.slice(0, SEEN_TASKS_MAX);
    const hasMorePages = batch.length > sentBatch.length;
    try {
      const remoteSeen = await opts.sendToHub!(sentBatch, flushOpts);
      const ackMap: Record<string, number> = {};
      let pendingChanged = false;
      for (const sent of sentBatch) {
        const srvW = remoteSeen?.[sent.taskId] ?? 0;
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
      ackPendingSeenTasks(opts.getStorage(), ackMap);
      if (remoteSeen && Object.keys(remoteSeen).length > 0) {
        ingestRemoteSeen(remoteSeen);
      } else if (pendingChanged) {
        commitMem(null, true);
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
        // On pagehide / visibilitychange(hidden), fire a best-effort keepalive pass immediately without blocking.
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
      if (!id || !Number.isFinite(e.watermark) || e.watermark <= 0) continue;
      if (e.watermark <= (confirmedRemote[id] ?? 0)) continue;
      if (e.watermark > (pendingMem.get(id) ?? 0)) {
        pendingMem.set(id, e.watermark);
        addedPending = true;
      }
    }
    if (enqueuePendingSeenTasks(storage, entries, { confirmedRemote, nowMs })) {
      addedPending = true;
    }

    const { nextMem } = persistMergedSeenTasks(storage, baseSeenTasks, entries, { nowMs });
    commitMem(nextMem, addedPending);

    if (addedPending) {
      void startFlush(true);
    }
    return visibleSeenTasks;
  };

  const reconcileBootstrap = async (
    workspaceScope: string,
    boot: {
      seenTasks?: Readonly<Record<string, number>> | null;
      activeTasks?: ReadonlyArray<{ taskId: string; seenReadyVersion?: number | null }>;
      openInboxItems?: ReadonlyArray<{ taskId?: string; seenReadyVersion?: number | null }>;
    },
    nowMs?: number,
  ): Promise<Record<string, number>> => {
    // Re-hydrate any keys that exist in storage (both v2 confirmed cache and pending offline queue)
    const storage = opts.getStorage();
    hydratePendingFromStorage(storage);
    const fromStorage = Object.entries(readSeenTasksFromStorage(storage)).map(([taskId, watermark]) => ({
      taskId,
      watermark,
    }));
    if (fromStorage.length > 0) {
      const { nextMem } = persistMergedSeenTasks(storage, baseSeenTasks, fromStorage, { nowMs });
      commitMem(nextMem, true);
    } else if (pendingMem.size > 0) {
      commitMem(null, true);
    }

    const remoteEntries = extractBootstrapSeenEntries(boot);
    const serverMap: Record<string, number> = {};
    for (const e of remoteEntries) {
      serverMap[e.taskId] = e.watermark;
    }

    const migrated = enqueueUpgradeSeenMigration(storage, workspaceScope, serverMap, nowMs);
    for (const m of migrated) {
      if (m.watermark > (confirmedRemote[m.taskId] ?? 0) && m.watermark > (pendingMem.get(m.taskId) ?? 0)) {
        pendingMem.set(m.taskId, m.watermark);
      }
    }
    ingestRemoteSeen(remoteEntries, nowMs);
    await startFlush(migrated.length > 0 || pendingMem.size > 0);
    return visibleSeenTasks;
  };

  const ingestStorageObservation = (taskId: string, watermark: number): Record<string, number> => {
    const id = taskId.trim();
    if (!id || !Number.isFinite(watermark) || watermark <= 0) return visibleSeenTasks;
    const storage = opts.getStorage();
    hydratePendingFromStorage(storage);
    const merged = mergeSeenTaskWatermark(baseSeenTasks, id, watermark);
    return commitMem(merged, true);
  };

  return {
    getSeenTasks: () => visibleSeenTasks,
    markLocalSeen,
    ingestStorageObservation,
    ingestRemoteSeen,
    reconcileBootstrap,
    flushPending,
  };
}
