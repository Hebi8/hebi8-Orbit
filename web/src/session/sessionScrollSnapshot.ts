import { workspaceKey } from '../preview/mode';

export interface SessionScrollSnapshot {
  atBottom: boolean;
  anchorId?: string;
  anchorKind?: 'read' | 'turn';
  anchorOffset: number;
  turnAnchorId?: string;
  turnAnchorOffset?: number;
  scrollTop: number;
  lastSeenSeq: number;
  lastSeenEventSeq?: number;
}

export interface VisibleReadAnchor {
  seq: number;
  eventId: string;
}

export const AT_BOTTOM_THRESHOLD_PX = 100;
export const MAX_SCROLL_MEMORY_ENTRIES = 10;
const STORAGE_KEY_BASE = 'orbit.sessionScrollMemory.v1';
const SUBPIXEL_EPSILON = 0.005;

/**
 * Computes the non-negative top compensation in [0, 1) CSS px needed to lift a
 * fractional border-box height or scroll target onto an exact integer CSS pixel boundary.
 */
export function computeSubpixelTopCompensation(value: number): number {
  if (!Number.isFinite(value) || value <= 0) return 0;
  const frac = value - Math.floor(value);
  if (frac < SUBPIXEL_EPSILON || frac > 1 - SUBPIXEL_EPSILON) return 0;
  return Math.round((1 - frac) * 1e6) / 1e6;
}

function measureBorderBoxHeight(inner: HTMLElement): number {
  const rectH = inner.getBoundingClientRect().height;
  return Number.isFinite(rectH) && rectH > 0 ? rectH : 0;
}

function readAppliedTopCompensation(inner: HTMLElement | null | undefined): number {
  if (!inner || !inner.style.marginTop) return 0;
  const parsed = Number.parseFloat(inner.style.marginTop);
  return Number.isFinite(parsed) && parsed > 0 && parsed < 1 ? parsed : 0;
}

function setTopCompensationPx(inner: HTMLElement | null | undefined, comp: number): void {
  if (!inner) return;
  const next = comp > 0 ? `${comp}px` : '';
  if (inner.style.marginTop !== next) {
    inner.style.marginTop = next;
  }
}

/** Clears any inline subpixel top compensation applied to the timeline container. */
export function clearSubpixelTopCompensation(inner: HTMLElement | null | undefined): void {
  setTopCompensationPx(inner, 0);
}

/**
 * Absorbs `.tl`'s fractional border-box height into a non-negative `margin-top` in [0, 1)px
 * while `stage` overflows and sticks to bottom, preventing ~0.95px tail jitter when integer
 * `scrollTop = scrollHeight` clamping meets progressive fractional-line-height hydration.
 */
export function applySubpixelBottomCompensation(
  stage: HTMLElement,
  inner: HTMLElement | null | undefined,
): number {
  if (!inner) return 0;
  const height = measureBorderBoxHeight(inner);
  const stageHeight = stage.clientHeight;
  if (height <= 0 || stageHeight <= 0 || (height <= stageHeight && stage.scrollHeight <= stageHeight)) {
    setTopCompensationPx(inner, 0);
    return 0;
  }
  const comp = computeSubpixelTopCompensation(height);
  setTopCompensationPx(inner, comp);
  return comp;
}

export type StorageLike = Pick<Storage, 'getItem' | 'setItem' | 'removeItem'>;

function defaultStorage(): StorageLike | null {
  try {
    return typeof localStorage !== 'undefined' ? localStorage : null;
  } catch {
    return null;
  }
}

export function sessionScrollMemoryKey(taskId: string, worker?: string): string {
  return `${taskId}:${worker ?? ''}`;
}

export function createSessionScrollStore(
  getStorage: () => StorageLike | null = defaultStorage,
  storageKey: string = workspaceKey(STORAGE_KEY_BASE),
  maxEntries = MAX_SCROLL_MEMORY_ENTRIES,
) {
  let hydrated = false;
  let cache = new Map<string, SessionScrollSnapshot>();

  const normalize = (rec: Partial<SessionScrollSnapshot>): SessionScrollSnapshot => {
    const lastSeenEventSeq =
      typeof rec.lastSeenEventSeq === 'number' && Number.isFinite(rec.lastSeenEventSeq) && rec.lastSeenEventSeq > 0
        ? Math.trunc(rec.lastSeenEventSeq)
        : undefined;
    const anchorKind = rec.anchorKind === 'read' ? 'read' : undefined;
    const turnAnchorId =
      typeof rec.turnAnchorId === 'string' && rec.turnAnchorId ? rec.turnAnchorId : undefined;
    const turnAnchorOffset =
      turnAnchorId && typeof rec.turnAnchorOffset === 'number' && Number.isFinite(rec.turnAnchorOffset)
        ? Math.round(rec.turnAnchorOffset * 100) / 100
        : undefined;
    return {
      atBottom: Boolean(rec.atBottom),
      anchorId: typeof rec.anchorId === 'string' && rec.anchorId ? rec.anchorId : undefined,
      ...(anchorKind ? { anchorKind } : {}),
      anchorOffset:
        typeof rec.anchorOffset === 'number' && Number.isFinite(rec.anchorOffset)
          ? Math.round(rec.anchorOffset * 100) / 100
          : 0,
      ...(turnAnchorId ? { turnAnchorId } : {}),
      ...(turnAnchorOffset !== undefined ? { turnAnchorOffset } : {}),
      scrollTop:
        typeof rec.scrollTop === 'number' && Number.isFinite(rec.scrollTop) ? Math.max(0, Math.round(rec.scrollTop)) : 0,
      lastSeenSeq:
        typeof rec.lastSeenSeq === 'number' && Number.isFinite(rec.lastSeenSeq) && rec.lastSeenSeq > 0
          ? Math.trunc(rec.lastSeenSeq)
          : 0,
      ...(lastSeenEventSeq ? { lastSeenEventSeq } : {}),
    };
  };

  const hydrate = () => {
    if (hydrated) return;
    hydrated = true;
    cache = new Map();
    const st = getStorage();
    if (!st) return;
    try {
      const raw = st.getItem(storageKey);
      if (!raw) return;
      const parsed = JSON.parse(raw) as unknown;
      if (!Array.isArray(parsed)) return;
      for (const entry of parsed) {
        if (!Array.isArray(entry) || entry.length !== 2) continue;
        const [k, v] = entry as [unknown, unknown];
        if (typeof k !== 'string' || !k || !v || typeof v !== 'object') continue;
        cache.set(k, normalize(v as Partial<SessionScrollSnapshot>));
      }
      while (cache.size > maxEntries) {
        const oldest = cache.keys().next().value;
        if (oldest === undefined) break;
        cache.delete(oldest);
      }
    } catch {
      // ignore corrupted storage
    }
  };

  const persist = () => {
    const st = getStorage();
    if (!st) return;
    try {
      st.setItem(storageKey, JSON.stringify([...cache.entries()]));
    } catch {
      // ignore storage quota errors
    }
  };

  const get = (key: string): SessionScrollSnapshot | undefined => {
    if (!key) return undefined;
    hydrate();
    const found = cache.get(key);
    return found ? { ...found } : undefined;
  };

  const set = (key: string, snap: SessionScrollSnapshot) => {
    if (!key) return;
    hydrate();
    const normalized = normalize(snap);
    cache.delete(key);
    cache.set(key, normalized);
    while (cache.size > maxEntries) {
      const oldest = cache.keys().next().value;
      if (oldest === undefined) break;
      cache.delete(oldest);
    }
    persist();
  };

  const reset = (clearStorage = false) => {
    hydrated = false;
    cache = new Map();
    if (clearStorage) {
      try {
        getStorage()?.removeItem(storageKey);
      } catch {
        // ignore
      }
    }
  };

  const size = () => {
    hydrate();
    return cache.size;
  };

  return { get, set, reset, size };
}

const sharedScrollStore = createSessionScrollStore();

export function loadSessionScrollSnapshot(key: string): SessionScrollSnapshot | undefined {
  return sharedScrollStore.get(key);
}

export function saveSessionScrollSnapshot(key: string, snap: SessionScrollSnapshot): void {
  sharedScrollStore.set(key, snap);
}

export function resetSessionScrollMemory(clearStorage = false): void {
  sharedScrollStore.reset(clearStorage);
}

function hasMeasuredRect(el: HTMLElement): boolean {
  const r = el.getBoundingClientRect();
  return r.height > 0 || r.width > 0;
}

function parsePositiveSeq(raw: string | null): number {
  if (!raw) return 0;
  const n = Number(raw);
  return Number.isFinite(n) && n > 0 ? Math.trunc(n) : 0;
}

/** Finds the highest `data-read-seq` element currently visible within `stage`'s viewport. */
export function findHighestVisibleReadAnchor(stage: HTMLElement): VisibleReadAnchor | null {
  const stageRect = stage.getBoundingClientRect();
  if (stageRect.height <= 0 && stage.clientHeight <= 0) return null;
  const viewTop = stageRect.top;
  const viewBottom = stageRect.height > 0 ? stageRect.bottom : stageRect.top + stage.clientHeight;
  const nodes = stage.querySelectorAll<HTMLElement>('[data-read-seq]');
  let best: VisibleReadAnchor | null = null;
  for (const node of nodes) {
    const seq = parsePositiveSeq(node.getAttribute('data-read-seq'));
    if (seq <= 0) continue;
    const rect = node.getBoundingClientRect();
    if (rect.height <= 0 && rect.width <= 0) continue;
    if (rect.bottom <= viewTop || rect.top >= viewBottom) continue;
    const eventId = (
      node.getAttribute('data-read-event-id') ||
      node.getAttribute('data-read-anchor') ||
      node.getAttribute('data-event-id') ||
      ''
    ).trim();
    if (!best || seq > best.seq || (seq === best.seq && !best.eventId && eventId)) {
      best = { seq, eventId };
    }
  }
  return best;
}

/** Finds the highest `data-read-seq` element mounted anywhere inside `stage` (regardless of scroll). */
export function findLatestReadAnchorInStage(stage: HTMLElement): VisibleReadAnchor | null {
  const nodes = stage.querySelectorAll<HTMLElement>('[data-read-seq]');
  let best: VisibleReadAnchor | null = null;
  for (const node of nodes) {
    const seq = parsePositiveSeq(node.getAttribute('data-read-seq'));
    if (seq <= 0) continue;
    const eventId = (
      node.getAttribute('data-read-event-id') ||
      node.getAttribute('data-read-anchor') ||
      node.getAttribute('data-event-id') ||
      ''
    ).trim();
    if (!best || seq > best.seq || (seq === best.seq && !best.eventId && eventId)) {
      best = { seq, eventId };
    }
  }
  return best;
}

/**
 * Locates a read anchor element matching `eventId` via `[data-read-anchor]` or `[data-event-id]`.
 */
export function findReadAnchorElement(stage: HTMLElement, anchorId: string): HTMLElement | null {
  const clean = anchorId.trim();
  if (!clean) return null;
  for (const node of stage.querySelectorAll<HTMLElement>('[data-read-anchor]')) {
    if (node.getAttribute('data-read-anchor') === clean) return node;
  }
  for (const node of stage.querySelectorAll<HTMLElement>('[data-event-id]')) {
    if (node.getAttribute('data-event-id') === clean) return node;
  }
  for (const node of stage.querySelectorAll<HTMLElement>('[data-event-ids]')) {
    const ids = (node.getAttribute('data-event-ids') ?? '').split(/\s+/);
    if (ids.includes(clean)) return node;
  }
  return null;
}

function findReadAnchorByMaxSeq(stage: HTMLElement, targetSeq: number): HTMLElement | null {
  if (targetSeq <= 0) return null;
  let bestEl: HTMLElement | null = null;
  let bestSeq = 0;
  for (const node of stage.querySelectorAll<HTMLElement>('[data-read-seq]')) {
    const seq = parsePositiveSeq(node.getAttribute('data-read-seq'));
    if (seq > 0 && seq <= targetSeq && seq >= bestSeq) {
      bestSeq = seq;
      bestEl = node;
    }
  }
  return bestEl;
}

function findTurnAnchorElement(stage: HTMLElement, anchorId: string): HTMLElement | null {
  if (!anchorId) return null;
  const nodes = stage.querySelectorAll<HTMLElement>('[data-turn-anchor]');
  for (const node of nodes) {
    if (node.getAttribute('data-turn-anchor') === anchorId) {
      return node;
    }
  }
  return null;
}

function pickAnchorNode(nodes: HTMLElement[], stageTop: number): HTMLElement | null {
  let bestNode: HTMLElement | null = null;
  let bestAbsDist = Number.POSITIVE_INFINITY;

  // Prefer an anchor straddling the top edge of the stage (actively being read).
  for (const node of nodes) {
    const rect = node.getBoundingClientRect();
    if (rect.top <= stageTop + 8 && rect.bottom > stageTop) {
      return node;
    }
  }
  for (const node of nodes) {
    const rect = node.getBoundingClientRect();
    if (rect.bottom > stageTop) {
      return node;
    }
  }
  for (const node of nodes) {
    const rect = node.getBoundingClientRect();
    const absDist = Math.abs(rect.top - stageTop);
    if (absDist < bestAbsDist) {
      bestAbsDist = absDist;
      bestNode = node;
    }
  }
  return bestNode;
}

/**
 * Finds the `[data-read-anchor]` (falling back to `[data-turn-anchor]`) node closest to the viewport
 * top edge of `stage` and returns a full fine-grained reading-position snapshot.
 */
export function captureStageScrollSnapshot(
  stage: HTMLElement,
  prevLastSeenSeq: number,
  currentNotifySeq: number,
  prevLastSeenEventSeq = 0,
): SessionScrollSnapshot {
  const distFromBottom = stage.scrollHeight - stage.scrollTop - stage.clientHeight;
  const atBottom = distFromBottom < AT_BOTTOM_THRESHOLD_PX;
  const stageTop = stage.getBoundingClientRect().top;

  const measuredReadNodes = [...stage.querySelectorAll<HTMLElement>('[data-read-anchor]')].filter(hasMeasuredRect);
  const useReadAnchor = measuredReadNodes.length > 0;
  const candidateNodes = useReadAnchor
    ? measuredReadNodes
    : [...stage.querySelectorAll<HTMLElement>('[data-turn-anchor]')];

  const bestNode = pickAnchorNode(candidateNodes, stageTop);
  const anchorId = bestNode
    ? (useReadAnchor ? bestNode.getAttribute('data-read-anchor') : bestNode.getAttribute('data-turn-anchor')) || undefined
    : undefined;
  const anchorOffset = bestNode ? Math.round((bestNode.getBoundingClientRect().top - stageTop) * 100) / 100 : 0;
  const enclosingTurn = useReadAnchor && bestNode ? bestNode.closest<HTMLElement>('[data-turn-anchor]') : null;
  const turnAnchorId = enclosingTurn?.getAttribute('data-turn-anchor') || undefined;
  const turnAnchorOffset =
    enclosingTurn && turnAnchorId && hasMeasuredRect(enclosingTurn)
      ? Math.round((enclosingTurn.getBoundingClientRect().top - stageTop) * 100) / 100
      : undefined;
  const lastSeenSeq = atBottom ? Math.max(prevLastSeenSeq, currentNotifySeq) : prevLastSeenSeq;

  const visibleRead = findHighestVisibleReadAnchor(stage);
  const latestRead = atBottom ? findLatestReadAnchorInStage(stage) : null;
  const lastSeenEventSeq = Math.max(prevLastSeenEventSeq, visibleRead?.seq ?? 0, latestRead?.seq ?? 0);

  return {
    atBottom,
    anchorId,
    ...(useReadAnchor && anchorId ? { anchorKind: 'read' as const } : {}),
    anchorOffset,
    ...(turnAnchorId ? { turnAnchorId } : {}),
    ...(turnAnchorOffset !== undefined ? { turnAnchorOffset } : {}),
    scrollTop: Math.max(0, Math.round(stage.scrollTop)),
    lastSeenSeq,
    ...(lastSeenEventSeq > 0 ? { lastSeenEventSeq } : {}),
  };
}

/**
 * Restores `stage.scrollTop` preferentially by matching `[data-read-anchor]` / `[data-event-id]`
 * or `[data-turn-anchor]` relative pixel offset, absorbing fractional scroll offsets into
 * non-negative top compensation on `inner` when provided, and falling back to `saved.scrollTop`.
 */
export function restoreStageScrollSnapshot(
  stage: HTMLElement,
  saved: SessionScrollSnapshot,
  inner?: HTMLElement | null,
): boolean {
  let anchorEl: HTMLElement | null = null;
  let savedOffset = saved.anchorOffset;
  if (saved.anchorId) {
    if (saved.anchorKind === 'read') {
      anchorEl = findReadAnchorElement(stage, saved.anchorId) ?? findTurnAnchorElement(stage, saved.anchorId);
    } else {
      anchorEl = findTurnAnchorElement(stage, saved.anchorId) ?? findReadAnchorElement(stage, saved.anchorId);
    }
  }
  if (!anchorEl && saved.turnAnchorId) {
    const turnEl = findTurnAnchorElement(stage, saved.turnAnchorId);
    if (turnEl && hasMeasuredRect(turnEl) && saved.turnAnchorOffset !== undefined) {
      anchorEl = turnEl;
      savedOffset = saved.turnAnchorOffset;
    }
  }
  if (
    !anchorEl &&
    saved.anchorKind === 'read' &&
    !saved.turnAnchorId &&
    saved.scrollTop <= 0 &&
    saved.lastSeenEventSeq &&
    saved.lastSeenEventSeq > 0
  ) {
    anchorEl = findReadAnchorByMaxSeq(stage, saved.lastSeenEventSeq);
  }
  if (anchorEl) {
    const curOffset = anchorEl.getBoundingClientRect().top - stage.getBoundingClientRect().top;
    const ownInner = inner && inner.contains(anchorEl) ? inner : null;
    const prevComp = readAppliedTopCompensation(ownInner);
    const rawTargetTop = stage.scrollTop + (curOffset - savedOffset) - prevComp;
    if (rawTargetTop <= 0) {
      clearSubpixelTopCompensation(inner);
      stage.scrollTop = 0;
      return true;
    }
    if (ownInner) {
      const innerHeight = measureBorderBoxHeight(ownInner);
      const stageHeight = stage.clientHeight;
      const clampedAtBottom =
        innerHeight > 0 && stageHeight > 0 && innerHeight > stageHeight && rawTargetTop >= innerHeight - stageHeight;
      const comp = clampedAtBottom
        ? computeSubpixelTopCompensation(innerHeight)
        : computeSubpixelTopCompensation(rawTargetTop);
      setTopCompensationPx(ownInner, comp);
      stage.scrollTop = Math.round(rawTargetTop + comp);
    } else {
      stage.scrollTop = Math.round(rawTargetTop);
    }
    return true;
  }
  clearSubpixelTopCompensation(inner);
  stage.scrollTop = Math.max(0, saved.scrollTop);
  return false;
}
