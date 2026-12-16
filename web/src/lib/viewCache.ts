import type { QueryClient } from '@tanstack/react-query';
import type { BootstrapResponse, EventRecord, Hebi8MainResponse, TaskSummary, TaskTimelineResponse } from '../generated/protocol';
import { isPreview, workspaceKey } from '../preview/mode';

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

function read<T>(key: string): T | undefined {
  if (!enabled()) return;
  try {
    const raw = localStorage.getItem(key);
    if (raw && fits(key, raw)) return JSON.parse(raw);
  } catch { /* An unreadable display cache must not block startup. */ }
}

function write(key: string, value: unknown) {
  if (!enabled()) return;
  try {
    const raw = JSON.stringify(value);
    if (fits(key, raw)) localStorage.setItem(key, raw);
    else localStorage.removeItem(key);
  } catch { /* Storage may be full or disabled in a WebView. */ }
}

export function readBootSnapshot(): BootstrapResponse | undefined {
  const boot = read<BootstrapResponse>(BOOT_SNAPSHOT_KEY);
  if (boot && Array.isArray(boot.machines) && Array.isArray(boot.projects) &&
      Array.isArray(boot.activeTasks) && Array.isArray(boot.openInboxItems)) return boot;
}

export function saveBootSnapshot(boot: BootstrapResponse | null) {
  if (isPreview) return;
  const previous = readBootSnapshot()?.setup?.discoveryId;
  if (!boot || (previous && previous !== boot.setup?.discoveryId)) {
    generation++;
    try {
      for (const key of Object.keys(limits)) localStorage.removeItem(key);
    } catch { /* Storage is optional. */ }
  }
  if (boot) write(BOOT_SNAPSHOT_KEY, boot);
}

export function readHebi8Main() {
  const main = read<Hebi8MainResponse>(HEBI8);
  if (main?.task?.taskId) return main;
}

export function saveHebi8Main(main: Hebi8MainResponse) {
  if (main.task?.taskId) write(HEBI8, main);
}

// Newest first. Size each entry once to keep trimming linear in the cache size.
function saveRecent<T>(key: string, id: string, value: T, maxEntries: number) {
  if (!enabled()) return;
  const entries = read<Record<string, T>>(key) ?? {};
  const recent: [string, T][] = [];
  let remaining = limits[key] - 2;
  for (const [name, data] of [[id, value] as [string, T], ...Object.entries(entries).filter(([name]) => name !== id)]) {
    const raw = JSON.stringify([name, data]);
    if (raw.length > remaining) continue;
    const bytes = encoder.encode(raw).byteLength;
    if (bytes > remaining) continue;
    remaining -= bytes;
    recent.push([name, data]);
    if (recent.length === maxEntries) break;
  }
  write(key, Object.fromEntries(recent));
}

export function readProjectTasks() {
  const projects = read<Record<string, TaskSummary[]>>(PROJECTS);
  return projects && Object.values(projects).every(Array.isArray) ? projects : {};
}

export function saveProjectTasks(projectId: string, tasks: TaskSummary[]) {
  if (!enabled()) return;
  const recent = [...tasks].sort((a, b) => b.updatedAt - a.updatedAt).slice(0, 16)
    .map((task) => ({ ...task, goal: task.goal?.slice(0, 512) }));
  saveRecent(PROJECTS, projectId, recent, 64);
}

export function readTimeline(taskId: string) {
  const tl = read<Record<string, TaskTimelineResponse>>(TIMELINES)?.[taskId];
  if (tl?.task?.taskId === taskId && [tl.attempts, tl.deliveries, tl.annotations, tl.approvals,
    tl.pendingInputs, tl.sources, tl.events].every(Array.isArray)) return tl;
}

export function saveTimeline(tl: TaskTimelineResponse, qc?: QueryClient) {
  if (!enabled() || !tl.task?.taskId) return;
  if (tl.pendingInputs.some((input) => input.inputId.startsWith('optimistic-')) ||
      tl.approvals.some((approval) => String(approval.state) === 'decided')) return;
  const events = tl.events.slice(-60);
  // includeRaw=0 omits the assistant's prose. Keep only message text for display,
  // never tool inputs, reasoning or a cursor that could skip the real HTTP pass.
  if (qc) {
    let previous: EventRecord[] | undefined;
    for (const { attemptId } of tl.attempts.slice(-60)) {
      let raw = qc.getQueryData<EventRecord[]>(['attempt-raw', attemptId]);
      if (!raw) {
        previous ??= readTimeline(tl.task.taskId)?.events ?? [];
        raw = previous.filter((event) => event.attemptId === attemptId);
      }
      for (const event of raw.slice(-60)) {
        if (event.kind === 'acp.message_batch') events.push({ ...event, payload: { text: event.payload.text } });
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
