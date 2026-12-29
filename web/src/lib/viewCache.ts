import type { QueryClient } from '@tanstack/react-query';
import type { BootstrapResponse, EventRecord, Hebi8MainResponse, TaskSummary, TaskTimelineResponse } from '../generated/protocol';
import { isPreview, workspaceKey } from '../preview/mode';
import { getObservedHubSeq } from './freshness';

const DEV_TOKEN_KEY = workspaceKey('orbit.devToken');
const CLIENT_TOKEN_KEY = workspaceKey('orbit.clientToken');
const BOOT_SNAPSHOT_KEY = workspaceKey('orbit.bootSnapshot.v1');

export function getStoredDevToken(): string {
  try {
    return localStorage.getItem(DEV_TOKEN_KEY) ?? '';
  } catch {
    return '';
  }
}

export function getStoredClientToken(): string {
  try {
    return localStorage.getItem(CLIENT_TOKEN_KEY) ?? '';
  } catch {
    return '';
  }
}

export function setStoredDevToken(token: string) {
  try {
    const trimmed = token.trim();
    if (trimmed) localStorage.setItem(DEV_TOKEN_KEY, trimmed);
    else {
      localStorage.removeItem(DEV_TOKEN_KEY);
      if (!getStoredClientToken()) saveBootSnapshot(null);
    }
  } catch {
    // ignore storage errors
  }
}

export function setStoredClientToken(token: string) {
  try {
    const trimmed = token.trim();
    if (trimmed) localStorage.setItem(CLIENT_TOKEN_KEY, trimmed);
    else {
      localStorage.removeItem(CLIENT_TOKEN_KEY);
      saveBootSnapshot(null);
    }
  } catch {
    // ignore storage errors
  }
}

// Storage is scoped to the Hub origin. A different workspace on that origin
// invalidates all display entries on its first authenticated bootstrap.
const HEBI8 = workspaceKey('orbit.hebi8-main.v1');
const PROJECTS = workspaceKey('orbit.project-tasks.v1');
const TIMELINES = workspaceKey('orbit.task-timeline.v1');
const limits = {
  [BOOT_SNAPSHOT_KEY]: 1024 * 1024,
  [HEBI8]: 64 * 1024,
  [PROJECTS]: 192 * 1024,
  [TIMELINES]: 250 * 1024,
};
const encoder = new TextEncoder();
const enabled = () => !isPreview && !!(getStoredClientToken() || getStoredDevToken());
let generation = 0;

// A 401 or logout can race an earlier HTTP read or a delayed prose snapshot.
export function snapshotWriter<T>(save: (data: T) => void) {
  const started = generation;
  return (data: T) => {
    if (started === generation) save(data);
    return data;
  };
}

function fits(key: string, value: string) {
  return value.length <= limits[key] && encoder.encode(value).byteLength <= limits[key];
}

export interface SnapshotEnvelopeV2<T> {
  __orbitSnapshotV2: 1;
  data: T;
  savedAt: number;
  hubSeq: number | null;
}

export interface SnapshotMeta<T> {
  data: T;
  savedAt: number | null;
  hubSeq: number | null;
}

function isEnvelopeV2<T>(value: unknown): value is SnapshotEnvelopeV2<T> {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return false;
  const rec = value as Record<string, unknown>;
  return rec.__orbitSnapshotV2 === 1 && 'data' in rec;
}

function readEnvelope<T>(key: string): SnapshotMeta<T> | undefined {
  if (!enabled()) return;
  try {
    const raw = localStorage.getItem(key);
    if (!raw || !fits(key, raw)) return;
    const parsed: unknown = JSON.parse(raw);
    if (isEnvelopeV2<T>(parsed)) {
      const savedAt = typeof parsed.savedAt === 'number' && Number.isFinite(parsed.savedAt) ? parsed.savedAt : null;
      const hubSeq = typeof parsed.hubSeq === 'number' && Number.isFinite(parsed.hubSeq) ? parsed.hubSeq : null;
      return { data: parsed.data, savedAt, hubSeq };
    }
    return { data: parsed as T, savedAt: null, hubSeq: null };
  } catch { /* An unreadable display cache must not block startup. */ }
}

function write(key: string, value: unknown, hubSeq?: number | null) {
  if (!enabled()) return;
  try {
    const resolvedSeq = hubSeq !== undefined ? hubSeq : getObservedHubSeq() || null;
    const envelope: SnapshotEnvelopeV2<unknown> = {
      __orbitSnapshotV2: 1,
      data: value,
      savedAt: Date.now(),
      hubSeq: resolvedSeq,
    };
    const raw = JSON.stringify(envelope);
    if (fits(key, raw)) localStorage.setItem(key, raw);
    else {
      // Fallback if envelope metadata pushed entry slightly over limit.
      const legacy = JSON.stringify(value);
      if (fits(key, legacy)) localStorage.setItem(key, legacy);
      else localStorage.removeItem(key);
    }
  } catch { /* Storage may be full or disabled in a WebView. */ }
}

export function readBootSnapshotMeta(): SnapshotMeta<BootstrapResponse> | undefined {
  const env = readEnvelope<BootstrapResponse>(BOOT_SNAPSHOT_KEY);
  const boot = env?.data;
  if (env && boot && Array.isArray(boot.machines) && Array.isArray(boot.projects) &&
      Array.isArray(boot.activeTasks) && Array.isArray(boot.openInboxItems)) return env;
}

export function readBootSnapshot(): BootstrapResponse | undefined {
  return readBootSnapshotMeta()?.data;
}

export function saveBootSnapshot(boot: BootstrapResponse | null, hubSeq?: number | null) {
  if (isPreview) return;
  const previous = readBootSnapshot()?.setup?.discoveryId;
  if (!boot || (previous && previous !== boot.setup?.discoveryId)) {
    generation++;
    try {
      for (const key of Object.keys(limits)) localStorage.removeItem(key);
    } catch { /* Storage is optional. */ }
  }
  if (boot) write(BOOT_SNAPSHOT_KEY, boot, hubSeq ?? boot.snapshotSeq);
}

export function readHebi8MainMeta(): SnapshotMeta<Hebi8MainResponse> | undefined {
  const env = readEnvelope<Hebi8MainResponse>(HEBI8);
  if (env?.data?.task?.taskId) return env;
}

export function readHebi8Main() {
  return readHebi8MainMeta()?.data;
}

export function saveHebi8Main(main: Hebi8MainResponse) {
  if (main.task?.taskId) write(HEBI8, main);
}

interface LruEntryV2<T> {
  __orbitEntryV2: 1;
  data: T;
  savedAt: number;
  hubSeq: number | null;
}

function isLruEntryV2<T>(value: unknown): value is LruEntryV2<T> {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return false;
  const rec = value as Record<string, unknown>;
  return rec.__orbitEntryV2 === 1 && 'data' in rec;
}

function unwrapLruEntry<T>(raw: unknown, fallbackSavedAt: number | null, fallbackHubSeq: number | null): SnapshotMeta<T> {
  if (isLruEntryV2<T>(raw)) {
    return {
      data: raw.data,
      savedAt: typeof raw.savedAt === 'number' && Number.isFinite(raw.savedAt) ? raw.savedAt : fallbackSavedAt,
      hubSeq: typeof raw.hubSeq === 'number' && Number.isFinite(raw.hubSeq) ? raw.hubSeq : fallbackHubSeq,
    };
  }
  return { data: raw as T, savedAt: fallbackSavedAt, hubSeq: fallbackHubSeq };
}

// Newest first. Size each entry once to keep trimming linear in the cache size.
// Each entry carries its own savedAt/hubSeq so older cached entries never inherit a newer sibling's timestamp.
function saveRecent<T>(key: string, id: string, value: T, maxEntries: number, hubSeq?: number | null) {
  if (!enabled()) return;
  const env = readEnvelope<Record<string, unknown>>(key);
  const existingRaw = env?.data ?? {};
  const entrySeq = hubSeq !== undefined ? hubSeq : getObservedHubSeq() || null;
  const wrapped: LruEntryV2<T> = {
    __orbitEntryV2: 1,
    data: value,
    savedAt: Date.now(),
    hubSeq: entrySeq,
  };
  const recent: [string, unknown][] = [];
  let remaining = limits[key] - 64;
  const candidates: [string, unknown][] = [
    [id, wrapped],
    ...Object.entries(existingRaw)
      .filter(([name]) => name !== id)
      .map(([name, entry]): [string, unknown] => {
        if (isLruEntryV2(entry)) return [name, entry];
        return [name, { __orbitEntryV2: 1, data: entry, savedAt: env?.savedAt ?? 0, hubSeq: env?.hubSeq ?? null }];
      }),
  ];
  for (const [name, data] of candidates) {
    const raw = JSON.stringify([name, data]);
    if (raw.length > remaining) continue;
    const bytes = encoder.encode(raw).byteLength;
    if (bytes > remaining) continue;
    remaining -= bytes;
    recent.push([name, data]);
    if (recent.length === maxEntries) break;
  }
  write(key, Object.fromEntries(recent), entrySeq);
}

export function readProjectTasksMeta(): SnapshotMeta<Record<string, TaskSummary[]>> | undefined {
  const env = readEnvelope<Record<string, unknown>>(PROJECTS);
  if (!env?.data || typeof env.data !== 'object') return;
  const unwrapped: Record<string, TaskSummary[]> = {};
  for (const [pid, rawEntry] of Object.entries(env.data)) {
    const entry = unwrapLruEntry<TaskSummary[]>(rawEntry, env.savedAt, env.hubSeq);
    if (!Array.isArray(entry.data)) return;
    unwrapped[pid] = entry.data;
  }
  return { data: unwrapped, savedAt: env.savedAt, hubSeq: env.hubSeq };
}

export function readProjectTaskEntryMeta(projectId: string): SnapshotMeta<TaskSummary[]> | undefined {
  const env = readEnvelope<Record<string, unknown>>(PROJECTS);
  if (!env?.data || typeof env.data !== 'object' || !(projectId in env.data)) return;
  const entry = unwrapLruEntry<TaskSummary[]>(env.data[projectId], env.savedAt, env.hubSeq);
  if (!Array.isArray(entry.data)) return;
  return {
    data: entry.data,
    savedAt: entry.savedAt && entry.savedAt > 0 ? entry.savedAt : env.savedAt,
    hubSeq: entry.hubSeq,
  };
}

export function readProjectTasks() {
  return readProjectTasksMeta()?.data ?? {};
}

export function saveProjectTasks(projectId: string, tasks: TaskSummary[]) {
  if (!enabled()) return;
  const recent = [...tasks].sort((a, b) => b.updatedAt - a.updatedAt).slice(0, 16)
    .map((task) => ({ ...task, goal: task.goal?.slice(0, 512) }));
  saveRecent(PROJECTS, projectId, recent, 64);
}

export function readTimelineMeta(taskId: string): SnapshotMeta<TaskTimelineResponse> | undefined {
  const env = readEnvelope<Record<string, unknown>>(TIMELINES);
  if (!env?.data || typeof env.data !== 'object' || !(taskId in env.data)) return;
  const entry = unwrapLruEntry<TaskTimelineResponse>(env.data[taskId], env.savedAt, env.hubSeq);
  const tl = entry.data;
  if (tl?.task?.taskId === taskId && [tl.attempts, tl.deliveries, tl.annotations, tl.approvals,
    tl.pendingInputs, tl.sources, tl.events].every(Array.isArray)) {
    return {
      data: tl,
      savedAt: entry.savedAt && entry.savedAt > 0 ? entry.savedAt : env.savedAt,
      hubSeq: entry.hubSeq ?? tl.snapshotSeq ?? null,
    };
  }
}

export function readTimeline(taskId: string) {
  return readTimelineMeta(taskId)?.data;
}

function snapshotMessageBatchPayload(payload: EventRecord['payload']): EventRecord['payload'] {
  const out: Record<string, unknown> = { text: payload.text };
  if (typeof payload.source === 'string' && payload.source) out.source = payload.source;
  if (typeof payload.editOf === 'string' && payload.editOf) out.editOf = payload.editOf;
  if (typeof payload.editedByAttemptId === 'string' && payload.editedByAttemptId) {
    out.editedByAttemptId = payload.editedByAttemptId;
  }
  if (typeof payload.replyTo === 'string' && payload.replyTo) out.replyTo = payload.replyTo;
  if (typeof payload.phase === 'string' && payload.phase) out.phase = payload.phase;
  if (typeof payload.messageId === 'string' && payload.messageId) out.messageId = payload.messageId;
  if (Object.prototype.hasOwnProperty.call(payload, 'detail') && typeof payload.detail === 'string') {
    out.detail = payload.detail;
  }
  if (payload.interrupted === true) out.interrupted = true;
  if (payload.late_arrival === true) out.late_arrival = true;
  if (payload.unsolicited === true) out.unsolicited = true;
  return out;
}

export function saveTimeline(tl: TaskTimelineResponse, qc?: QueryClient) {
  if (!enabled() || !tl.task?.taskId) return;
  if (tl.pendingInputs.some((input) => input.inputId.startsWith('optimistic-')) ||
      tl.approvals.some((approval) => String(approval.state) === 'decided')) return;
  const events = tl.events.slice(-60);
  // includeRaw=0 omits the assistant's prose. Keep only display-essential message fields,
  // never tool inputs, reasoning or a cursor that could skip the real HTTP pass.
  if (qc) {
    const seenSeq = new Set(events.map((event) => event.seq));
    let previous: EventRecord[] | undefined;
    for (const { attemptId } of tl.attempts.slice(-60)) {
      let raw = qc.getQueryData<EventRecord[]>(['attempt-raw', attemptId]);
      if (!raw) {
        previous ??= readTimeline(tl.task.taskId)?.events ?? [];
        raw = previous.filter((event) => event.attemptId === attemptId);
      }
      for (const event of raw.filter((ev) => ev.kind === 'acp.message_batch').slice(-60)) {
        if (seenSeq.has(event.seq)) continue;
        seenSeq.add(event.seq);
        events.push({ ...event, payload: snapshotMessageBatchPayload(event.payload) });
      }
    }
    events.sort((a, b) => a.seq - b.seq);
  }
  const { recentAttemptRaw: _inlineRaw, attemptRawComplete: _inlineComplete, ...persisted } = tl;
  saveRecent(TIMELINES, tl.task.taskId, { ...persisted, events: events.slice(-60) }, 8);
}

export function watchTimeline(qc: QueryClient, tl: TaskTimelineResponse) {
  if (!enabled()) return;
  const save = snapshotWriter((timeline: TaskTimelineResponse) => saveTimeline(timeline, qc));
  save(tl);
  const ids = new Set(tl.attempts.slice(-60).map((a) => a.attemptId));
  let timer: number | undefined;
  const unsubscribe = qc.getQueryCache().subscribe((event) => {
    const [key, id] = event.query.queryKey;
    if (event.type !== 'updated' || event.action.type !== 'success' || key !== 'attempt-raw' ||
        typeof id !== 'string' || !ids.has(id)) return;
    window.clearTimeout(timer);
    timer = window.setTimeout(() => {
      timer = undefined;
      save(tl);
    }, 250);
  });
  return () => {
    unsubscribe();
    window.clearTimeout(timer);
    if (timer !== undefined) save(tl);
  };
}
