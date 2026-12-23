import { useSyncExternalStore } from 'react';
import { isPreview } from '../preview/mode';

export type FreshnessState =
  | { kind: 'verified' }
  | { kind: 'verifying' }
  | { kind: 'snapshot'; savedAt: number | null };

export interface SnapshotQueryStatus {
  mode: 'initial' | 'fallback';
  savedAt: number | null;
}

const listeners = new Set<() => void>();
const snapshotQueries = new Map<string, SnapshotQueryStatus>();

let lastHttpHubSeq = 0;
let lastReadHubSeq = 0;
let lastWriteHubSeq = 0;
let readResponseCounter = 0;
let lastReadResponseSeq: number | null = null;
let writeResponseCounter = 0;
let lastWriteResponseSeq: number | null = null;
let observedHubSeq = 0;
let httpRequestStamp = 0;

export function nextHttpRequestStamp(): number {
  httpRequestStamp += 1;
  return httpRequestStamp;
}
let browserOnlineState: boolean = typeof globalThis.navigator?.onLine === 'boolean' ? globalThis.navigator.onLine : true;

function notify() {
  for (const listener of listeners) listener();
}

export function subscribeFreshness(listener: () => void): () => void {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

/** Parses `X-Orbit-Hub-Seq` header into a non-negative integer, or null if absent/invalid. */
export function parseHubSeqHeader(raw: string | null | undefined): number | null {
  if (!raw) return null;
  const trimmed = raw.trim();
  if (!/^\d+$/.test(trimmed)) return null;
  const parsed = Number(trimmed);
  return Number.isSafeInteger(parsed) && parsed >= 0 ? parsed : null;
}

type ReadHubSeqListener = (seq: number, path?: string, requestStamp?: number) => void;
const readResponseListeners = new Set<ReadHubSeqListener>();

export function subscribeReadResponseHubSeq(listener: ReadHubSeqListener): () => void {
  readResponseListeners.add(listener);
  return () => readResponseListeners.delete(listener);
}

/**
 * Monotonically records a Hub sequence number observed on a `2xx` HTTP response.
 * GET/HEAD responses advance `lastReadHubSeq`; mutating responses advance `lastWriteHubSeq` only,
 * so a write response can never tautologically prove a subsequent read has converged.
 */
export function recordHttpHubSeq(seq: number | null | undefined, method = 'GET', path?: string, requestStamp?: number): void {
  if (typeof seq !== 'number' || !Number.isFinite(seq) || seq < 0) return;
  const upper = method.toUpperCase();
  const isRead = upper === 'GET' || upper === 'HEAD';
  lastHttpHubSeq = seq;
  let changed = false;
  if (isRead) {
    lastReadResponseSeq = seq;
    readResponseCounter += 1;
    const stamp = requestStamp ?? nextHttpRequestStamp();
    for (const listener of readResponseListeners) listener(seq, path, stamp);
    if (seq > lastReadHubSeq) {
      lastReadHubSeq = seq;
      changed = true;
    }
  } else {
    lastWriteResponseSeq = seq;
    writeResponseCounter += 1;
    if (seq > lastWriteHubSeq) {
      lastWriteHubSeq = seq;
      changed = true;
    }
  }
  if (seq > observedHubSeq) {
    observedHubSeq = seq;
    changed = true;
  }
  if (changed) notify();
}

/** Monotonically records a Hub sequence number observed on WS (`pong`, `replay_end`, `event`). */
export function recordObservedHubSeq(seq: number | null | undefined): void {
  if (typeof seq !== 'number' || !Number.isFinite(seq) || seq < 0) return;
  if (seq > observedHubSeq) {
    observedHubSeq = seq;
    notify();
  }
}

export function getLastHttpHubSeq(): number {
  return lastHttpHubSeq;
}

export function getLastReadHubSeq(): number {
  return lastReadHubSeq;
}

export function getLastWriteHubSeq(): number {
  return lastWriteHubSeq;
}

export function getObservedHubSeq(): number {
  return observedHubSeq;
}

export async function withResponseHubSeq<T>(fn: () => Promise<T>): Promise<{ value: T; hubSeq: number | null }> {
  const beforeCount = writeResponseCounter;
  const value = await fn();
  const hubSeq = writeResponseCounter > beforeCount ? lastWriteResponseSeq : null;
  return { value, hubSeq };
}

export interface ReadHubSeqOptions {
  /** Optional predicate restricting which GET/HEAD response paths satisfy this read barrier. */
  matchPath?: (path: string) => boolean;
}

export async function withReadHubSeq<T>(
  fn: () => Promise<T>,
  options?: ReadHubSeqOptions,
): Promise<{ value: T; hubSeq: number | null; count: number }> {
  const matchPath = options?.matchPath;
  if (!matchPath) {
    const beforeCount = readResponseCounter;
    const value = await fn();
    const count = readResponseCounter - beforeCount;
    const hubSeq = count > 0 ? lastReadResponseSeq : null;
    return { value, hubSeq, count };
  }
  const startStamp = httpRequestStamp;
  const observed: number[] = [];
  const unsub = subscribeReadResponseHubSeq((seq, path, stamp) => {
    if ((stamp === undefined || stamp > startStamp) && path !== undefined && matchPath(path)) {
      observed.push(seq);
    }
  });
  try {
    const value = await fn();
    const hubSeq = observed.length > 0 ? Math.min(...observed) : null;
    return { value, hubSeq, count: observed.length };
  } finally {
    unsub();
  }
}

export function setBrowserOnline(online: boolean): void {
  if (browserOnlineState === online) return;
  browserOnlineState = online;
  notify();
}

export function getBrowserOnline(): boolean {
  if (typeof globalThis.navigator?.onLine === 'boolean') {
    return globalThis.navigator.onLine && browserOnlineState;
  }
  return browserOnlineState;
}

function subscribeBrowserOnline(listener: () => void): () => void {
  const unsub = subscribeFreshness(listener);
  if (typeof window === 'undefined') return unsub;
  const onOnline = () => setBrowserOnline(true);
  const onOffline = () => setBrowserOnline(false);
  window.addEventListener('online', onOnline);
  window.addEventListener('offline', onOffline);
  return () => {
    unsub();
    window.removeEventListener('online', onOnline);
    window.removeEventListener('offline', onOffline);
  };
}

export function useBrowserOnline(): boolean {
  return useSyncExternalStore(subscribeBrowserOnline, getBrowserOnline, () => true);
}

export function reportSnapshotQuery(observerId: string, status: SnapshotQueryStatus | null): void {
  if (!observerId) return;
  const prev = snapshotQueries.get(observerId);
  if (!status) {
    if (!prev) return;
    snapshotQueries.delete(observerId);
    reportChanged();
    return;
  }
  if (prev && prev.mode === status.mode && prev.savedAt === status.savedAt) return;
  snapshotQueries.set(observerId, status);
  reportChanged();
}

export function unregisterSnapshot(observerId: string): void {
  reportSnapshotQuery(observerId, null);
}

export interface ActiveSnapshotSummary {
  hasInitialPlaceholder: boolean;
  hasFallbackSnapshot: boolean;
  oldestFallbackSavedAt: number | null;
}

let cachedSummary: ActiveSnapshotSummary = {
  hasInitialPlaceholder: false,
  hasFallbackSnapshot: false,
  oldestFallbackSavedAt: null,
};
let cachedSummaryVersion = -1;
let summaryVersion = 0;

function computeSnapshotSummary(): ActiveSnapshotSummary {
  let hasInitialPlaceholder = false;
  let hasFallbackSnapshot = false;
  let oldestFallbackSavedAt: number | null = null;
  for (const status of snapshotQueries.values()) {
    if (status.mode === 'initial') {
      hasInitialPlaceholder = true;
    } else if (status.mode === 'fallback') {
      hasFallbackSnapshot = true;
      if (status.savedAt !== null && (oldestFallbackSavedAt === null || status.savedAt < oldestFallbackSavedAt)) {
        oldestFallbackSavedAt = status.savedAt;
      }
    }
  }
  return { hasInitialPlaceholder, hasFallbackSnapshot, oldestFallbackSavedAt };
}

export function getSnapshotSummary(): ActiveSnapshotSummary {
  if (cachedSummaryVersion === summaryVersion) return cachedSummary;
  const next = computeSnapshotSummary();
  if (
    next.hasInitialPlaceholder === cachedSummary.hasInitialPlaceholder &&
    next.hasFallbackSnapshot === cachedSummary.hasFallbackSnapshot &&
    next.oldestFallbackSavedAt === cachedSummary.oldestFallbackSavedAt
  ) {
    cachedSummaryVersion = summaryVersion;
    return cachedSummary;
  }
  cachedSummary = next;
  cachedSummaryVersion = summaryVersion;
  return cachedSummary;
}

// Wrap listener notification to bump summaryVersion on every mutation.
function reportChanged() {
  summaryVersion += 1;
  notify();
}

export function setSnapshotQueryStatus(observerId: string, status: SnapshotQueryStatus | null): void {
  reportSnapshotQuery(observerId, status);
}

export function useSnapshotSummary(): ActiveSnapshotSummary {
  return useSyncExternalStore(subscribeFreshness, getSnapshotSummary, getSnapshotSummary);
}

export function deriveFreshnessState(input: {
  isPreview?: boolean;
  browserOnline?: boolean;
  hubLatency?: number | null;
  wsStatus: 'connecting' | 'live' | 'reconnecting' | 'offline';
  wsReplaying: boolean;
  wsWakeVerifying: boolean;
  reconcilePendingCount: number;
  hasInitialPlaceholder: boolean;
  hasFallbackSnapshot: boolean;
  oldestFallbackSavedAt: number | null;
}): FreshnessState {
  if (input.isPreview ?? isPreview) {
    return { kind: 'verified' };
  }
  const online = input.browserOnline ?? getBrowserOnline();
  if (
    !online ||
    input.wsStatus === 'offline' ||
    input.wsStatus === 'reconnecting' ||
    input.hubLatency === null ||
    input.hasFallbackSnapshot
  ) {
    return { kind: 'snapshot', savedAt: input.oldestFallbackSavedAt };
  }
  if (
    input.wsStatus === 'connecting' ||
    input.wsReplaying ||
    input.wsWakeVerifying ||
    input.reconcilePendingCount > 0 ||
    input.hasInitialPlaceholder
  ) {
    return { kind: 'verifying' };
  }
  return { kind: 'verified' };
}

export function formatRelativeAge(savedAt: number, now = Date.now()): string {
  const diffSec = Math.max(0, Math.floor((now - savedAt) / 1000));
  if (diffSec < 60) return '刚刚';
  const diffMin = Math.floor(diffSec / 60);
  if (diffMin < 60) return `${diffMin} 分钟前`;
  const diffHour = Math.floor(diffMin / 60);
  if (diffHour < 24) return `${diffHour} 小时前`;
  const diffDay = Math.floor(diffHour / 24);
  return `${diffDay} 天前`;
}

export function resetFreshnessForTests(): void {
  snapshotQueries.clear();
  lastHttpHubSeq = 0;
  lastReadHubSeq = 0;
  lastWriteHubSeq = 0;
  readResponseCounter = 0;
  lastReadResponseSeq = null;
  writeResponseCounter = 0;
  lastWriteResponseSeq = null;
  observedHubSeq = 0;
  browserOnlineState = true;
  summaryVersion += 1;
  cachedSummaryVersion = -1;
  notify();
}
