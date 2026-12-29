// @vitest-environment happy-dom
import { QueryClient } from '@tanstack/react-query';
import { afterEach, expect, test, vi } from 'vitest';
import {
  readBootSnapshot, saveBootSnapshot, readHebi8Main, saveHebi8Main, readProjectTasks, saveProjectTasks,
  readTimeline, saveTimeline, setStoredClientToken, setStoredDevToken,
} from '../src/lib/viewCache';

const mode = vi.hoisted(() => ({ isPreview: false, workspaceKey: (key) => key }));
vi.mock('../src/preview/mode', () => mode);
const boot = { setup: { discoveryId: 'ws-1' }, activeTasks: [], machines: [], projects: [], openInboxItems: [] };
const task = (id) => ({ taskId: 't-' + id, projectId: 'p', goal: 'Sample', updatedAt: id });
const timeline = (id) => ({
  task: task(id), attempts: [], pendingInputs: [], deliveries: [], annotations: [], approvals: [], sources: [],
  events: Array.from({ length: 75 }, (_, seq) => ({ seq })),
});
const save = () => {
  saveBootSnapshot(boot);
  saveHebi8Main({ task: task(1) });
  saveTimeline(timeline(1));
  saveProjectTasks('p', Array.from({ length: 22 }, (_, i) => task(i)));
};

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  localStorage.clear();
  mode.isPreview = false;
});

test('preview and missing credentials disable all snapshots, logout and workspace changes clear them', () => {
  save();
  expect(localStorage.length).toBe(0);
  setStoredDevToken('dev-test');
  save();
  expect(readBootSnapshot()).toEqual(boot);
  expect(readHebi8Main().task.taskId).toBe('t-1');
  expect(readProjectTasks().p.map((t) => t.updatedAt)).toEqual(Array.from({ length: 16 }, (_, i) => 21 - i));
  mode.isPreview = true;
  saveHebi8Main({ task: task(2) });
  expect(readHebi8Main()).toBeUndefined();
  expect(readTimeline('t-1')).toBeUndefined();
  expect(readProjectTasks()).toEqual({});
  mode.isPreview = false;
  expect(readHebi8Main().task.taskId).toBe('t-1');
  saveBootSnapshot({ ...boot, setup: { discoveryId: 'ws-2' } });
  expect(readTimeline('t-1')).toBeUndefined();
  expect(readHebi8Main()).toBeUndefined();
  expect(readProjectTasks()).toEqual({});
  setStoredDevToken('');
  expect(localStorage.length).toBe(0);
  setStoredClientToken('client-test');
  save();
  setStoredClientToken('');
  expect(localStorage.length).toBe(0);
});

test('keeps eight recently viewed timelines with 60 events each and bounds the UTF-8 byte budget', () => {
  setStoredClientToken('client-test');
  for (let i = 0; i < 8; i++) saveTimeline(timeline(i));
  saveTimeline(timeline(0));
  saveTimeline(timeline(8));
  expect(readTimeline('t-0').events.map((e) => e.seq)).toEqual(timeline(0).events.slice(-60).map((e) => e.seq));
  expect(readTimeline('t-1')).toBeUndefined();
  for (let i = 2; i < 10; i++) {
    saveTimeline({ ...timeline(i), task: { ...task(i), goal: '月'.repeat(30_000) } });
  }
  expect(readTimeline('t-9')).toBeDefined();
  expect(readTimeline('t-2')).toBeUndefined();
  saveTimeline({ ...timeline(10), task: { ...task(10), goal: 'a'.repeat(300_000) } });
  expect(readTimeline('t-10')).toBeUndefined();
  expect(readTimeline('t-9')).toBeDefined();
  const raw = localStorage.getItem('orbit.task-timeline.v1');
  expect(new TextEncoder().encode(raw).byteLength).toBeLessThanOrEqual(250 * 1024);
});

test('persists display prose only and ignores temporary optimistic entries', () => {
  setStoredClientToken('client-test');
  const qc = new QueryClient();
  const tl = { ...timeline(0), attempts: [{ attemptId: 'turn' }] };
  qc.setQueryData(['attempt-raw', 'turn'], [
    { seq: 76, kind: 'acp.thought_batch', payload: { text: 'thought' } },
    { seq: 77, kind: 'acp.tool_call', payload: { text: 'tool' } },
    { seq: 78, attemptId: 'turn', kind: 'acp.message_batch', payload: { text: 'reply', other: 'omitted' } },
  ]);
  saveTimeline(tl, qc);
  saveTimeline({ ...tl, pendingInputs: [{ inputId: 'optimistic-1' }] });
  saveTimeline({ ...tl, approvals: [{ state: 'decided' }] });
  expect(readTimeline('t-0').events.slice(-2)).toEqual([{ seq: 74 }, { seq: 78, attemptId: 'turn', kind: 'acp.message_batch', payload: { text: 'reply' } }]);
  expect(readTimeline('t-0').events).toHaveLength(60);
  qc.removeQueries({ queryKey: ['attempt-raw', 'turn'] });
  saveTimeline(tl, qc);
  expect(readTimeline('t-0').events.at(-1).payload.text).toBe('reply');
  qc.setQueryData(['attempt-raw', 'turn'], []);
  saveTimeline(tl, qc);
  expect(readTimeline('t-0').events.at(-1).seq).toBe(74);
  qc.clear();
});

test('timeline snapshot preserves detail (including explicit empty clear), omitted detail key, editedByAttemptId, and interrupted', () => {
  setStoredClientToken('client-test');
  const qc = new QueryClient();
  const tl = { ...timeline(5), events: [], attempts: [{ attemptId: 'att-bus' }] };
  qc.setQueryData(['attempt-raw', 'att-bus'], [
    { seq: 1, attemptId: 'att-bus', kind: 'acp.message_batch', payload: { source: 'bus_say', text: 'initial', detail: '| A | B |', extra: 'drop' } },
    { seq: 2, attemptId: 'att-bus', kind: 'acp.message_batch', payload: { source: 'bus_say', editOf: 'e1', text: 'body only', editedByAttemptId: 'att-2' } },
    { seq: 3, attemptId: 'att-bus', kind: 'acp.message_batch', payload: { source: 'bus_say', editOf: 'e1', text: 'clear detail', detail: '' } },
    { seq: 4, attemptId: 'att-bus', kind: 'acp.message_batch', payload: { source: 'bus_say', editOf: 'e1', text: 'cut…', interrupted: true } },
  ]);
  saveTimeline(tl, qc);
  const cached = readTimeline('t-5').events;
  expect(cached.map((e) => e.payload)).toEqual([
    { source: 'bus_say', text: 'initial', detail: '| A | B |' },
    { source: 'bus_say', editOf: 'e1', text: 'body only', editedByAttemptId: 'att-2' },
    { source: 'bus_say', editOf: 'e1', text: 'clear detail', detail: '' },
    { source: 'bus_say', editOf: 'e1', text: 'cut…', interrupted: true },
  ]);
  expect(Object.prototype.hasOwnProperty.call(cached[1].payload, 'detail')).toBe(false);
  expect(Object.prototype.hasOwnProperty.call(cached[2].payload, 'detail')).toBe(true);
  qc.clear();
});

test('corrupt entries and blocked storage never prevent a live read', () => {
  setStoredDevToken('dev-test');
  localStorage.setItem('orbit.hebi8-main.v1', '{');
  localStorage.setItem('orbit.project-tasks.v1', '{"p":42}');
  localStorage.setItem('orbit.task-timeline.v1', '{"t-1":{"task":{"taskId":"t-1"}}}');
  expect(readHebi8Main()).toBeUndefined();
  expect(readProjectTasks()).toEqual({});
  expect(readTimeline('t-1')).toBeUndefined();
  const unavailable = vi.fn(() => { throw Error('quota'); });
  vi.stubGlobal('localStorage', { getItem: (key) => key === 'orbit.devToken' ? 'dev-test' : null, setItem: unavailable });
  expect(save).not.toThrow();
  expect(unavailable).toHaveBeenCalled();
  vi.stubGlobal('localStorage', { getItem: unavailable });
  expect(readTimeline('t-1')).toBeUndefined();
  expect(save).not.toThrow();
});
