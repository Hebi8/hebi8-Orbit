// @vitest-environment happy-dom
import { act, createElement as h, Fragment } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { api, setStoredClientToken } from '../src/lib/api';
import { composerDrafts } from '../src/lib/drafts';
import { readTimeline, saveHebi8Main, saveProjectTasks, saveTimeline } from '../src/lib/viewCache';
import { createPreviewApi } from '../src/preview/api';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';
import { Sidebar } from '../src/components/Sidebar';
import { PAPage } from '../src/pages/PAPage';
import { HomePage } from '../src/pages/HomePage';
import { NewThreadPage } from '../src/pages/NewThreadPage';
import { SessionPage } from '../src/session/SessionPage';
import { ChildSessionDrawer } from '../src/session/ChildSessionDrawer';
import { useProjectTasks, useTaskChildren, useTimeline } from '../src/hooks/queries';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;
const realApi = { ...api };
let root, host, qc, boot;
const get = (selector) => host.querySelector(selector);
const tick = (ms = 5) => act(async () => vi.advanceTimersByTimeAsync(ms));
const draw = async (view) => {
  await act(async () => root.render(h(QueryClientProvider, { client: qc }, view)));
  await tick();
};
const click = (node) => act(async () => node.click());
const input = async (text) => act(async () => {
  const textarea = get('textarea');
  Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set.call(textarea, text);
  textarea.dispatchEvent(new Event('input', { bubbles: true }));
});
const submit = () => act(async () => get('textarea').dispatchEvent(
  new KeyboardEvent('keydown', { key: 'Enter', bubbles: true, cancelable: true }),
));
const delay = (method) => {
  const result = Promise.withResolvers();
  return { ...result, spy: vi.spyOn(api, method).mockReturnValue(result.promise) };
};
const timelineKey = (id) => ['task-timeline', id];

beforeEach(async () => {
  vi.useFakeTimers();
  vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible');
  window.history.replaceState(null, '', '/#/');
  localStorage.clear();
  setStoredClientToken('client-test');
  Object.assign(api, createPreviewApi(Date.now(), true));
  boot = await api.bootstrap();
  qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  qc.setQueryData(['bootstrap'], boot);
  store.setState({
    seenTasks: {}, wsStatus: 'live', hubLatency: 12, curfewActive: false, previewPhase: null,
    expandedProjects: { orbit: true, atlas: true }, expandedParents: {}, boardOpen: false, toast: null,
  });
  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
});

afterEach(async () => {
  await act(async () => root.unmount());
  qc.clear();
  host.remove();
  for (const id of ['new-thread', 'context', 'mapping', 'hebi8', 'spacing']) composerDrafts.clear(id);
  localStorage.clear();
  vi.restoreAllMocks();
  Object.assign(api, realApi);
  vi.useRealTimers();
});

test('Hebi8 starts main, timeline and raw in parallel with display-only prose and composer before responses', async () => {
  const main = await api.getHebi8Main();
  const tl = await api.getTaskTimeline('hebi8');
  const raw = await api.getAttemptRaw(tl.attempts[0].attemptId, 0);
  saveHebi8Main(main);
  saveTimeline({ ...tl, events: raw.events });
  const a = delay('getHebi8Main');
  const b = delay('getTaskTimeline');
  const c = delay('getAttemptRaw');
  await draw(h(PAPage, { boot }));
  expect(a.spy).toHaveBeenCalledOnce();
  expect(b.spy).toHaveBeenCalledExactlyOnceWith('hebi8');
  expect(c.spy).toHaveBeenCalledOnce();
  expect(qc.getQueryData(timelineKey('hebi8'))).toBeUndefined();
  expect(host.textContent).toContain(tl.task.goal);
  expect(host.textContent).toContain('两处工作可以接着看');
  expect(store.getState().seenTasks.hebi8).toBeUndefined();
  await input('Next draft');
  expect(get('.send-icon-btn').disabled).toBe(true);
  a.resolve(main);
  b.resolve(tl);
  await tick();
  expect(get('textarea').value).toBe('Next draft');
  expect(get('.send-icon-btn').disabled).toBe(false);
  expect(host.textContent).toContain('两处工作可以接着看');
  expect(store.getState().seenTasks.hebi8).toBeDefined();
  c.resolve(raw);
  await tick(300);
  expect(readTimeline('hebi8').events.some((e) => e.kind === 'acp.message_batch')).toBe(true);
  expect(host.textContent.match(/两处工作可以接着看/g)).toHaveLength(1);
});

test('resting threads render from project placeholders in both Home and Sidebar, without filling archive queries', async () => {
  const tasks = await api.listProjectTasks('orbit');
  saveProjectTasks('orbit', tasks);
  const projects = delay('listProjectTasks');
  const title = tasks.find((t) => t.taskId === 'context').title;
  function ProjectLists() {
    const active = useProjectTasks('orbit');
    const archived = useProjectTasks('orbit', true, 'only');
    return h('div', { id: 'list' }, String(active.isPlaceholderData), '/', String(archived.isPlaceholderData));
  }
  await draw(h(Fragment, null, h(Sidebar, { boot, route: { name: 'home' } }), h(HomePage, { boot }), h(ProjectLists)));
  expect(get('.projects').textContent).toContain(title);
  expect(get('.home-page').textContent).toContain(title);
  expect(get('#list').textContent).toBe('true/false');
  expect(projects.spy.mock.calls.filter(([id, scope]) => id === 'orbit' && !scope)).toHaveLength(1);
  expect(qc.getQueryData(['project-tasks', 'orbit'])).toBeUndefined();
});

test('uncached child page and drawer use cached title, breadcrumb, status and the shared composer', async () => {
  const children = await api.listChildren('lunar');
  const child = children.children.find((c) => c.taskId === 'spacing');
  const parent = boot.activeTasks.find((t) => t.taskId === 'lunar');
  const tl = await api.getTaskTimeline(child.taskId);
  boot.activeTasks = boot.activeTasks.filter((t) => t.taskId !== child.taskId);
  qc.setQueryData(['task-children', 'lunar', 'active'], children);
  const pending = delay('getTaskTimeline');
  await draw(h(SessionPage, { taskId: child.taskId, boot }));
  expect(get('.topbar-crumb-parent').textContent).toBe(parent.title);
  expect(get('.topbar-title').textContent).toBe(child.title);
  expect(get('.thead [data-status-mark]').dataset.statusMark).toBe('running');
  expect(get('.send-icon-btn').disabled).toBe(true);
  await input('Draft while waiting');
  await submit();
  expect(composerDrafts.get(child.taskId).text).toBe('Draft while waiting');
  await draw(h(ChildSessionDrawer, {
    boot, childTaskId: child.taskId, parentTaskId: 'lunar', childrenList: [],
    onSelectChild: vi.fn(), onSelectNativeMember: vi.fn(), onClose: vi.fn(),
  }));
  expect(get('.sub-switcher-ttl').textContent).toBe(child.title);
  expect(get('.sub-drawer .composer textarea').value).toBe('Draft while waiting');
  expect(get('.sub-drawer .send-icon-btn').disabled).toBe(true);
  pending.resolve(tl);
  await tick();
  expect(get('.sub-drawer .composer textarea').value).toBe('Draft while waiting');
  expect(get('.sub-drawer .send-icon-btn.is-queue').disabled).toBe(false);
});

test.each([['all-tasks', 'search'], ['project-tasks', 'orbit']])('resting summary in %s paints before timeline', async (...key) => {
  const tl = await api.getTaskTimeline('context');
  qc.setQueryData(key, [tl.task]);
  delay('getTaskTimeline');
  await draw(h(SessionPage, { taskId: tl.task.taskId, boot }));
  expect(get('.topbar-title').textContent).toBe(tl.task.title);
  expect(get('textarea')).not.toBeNull();
});

test('hover and focus prefetch once per fresh interval for project, child and Hebi8 rows', async () => {
  store.setState({ expandedParents: { lunar: true } });
  saveHebi8Main(await api.getHebi8Main());
  const main = vi.spyOn(api, 'getHebi8Main');
  const read = vi.spyOn(api, 'getTaskTimeline');
  await draw(h(Sidebar, { boot, route: { name: 'home' } }));
  await tick();
  const hover = (el) => act(async () => el.dispatchEvent(new PointerEvent('pointerover', { bubbles: true })));
  const nodes = [get('.projects .th'), get('.th-child'), get('.quick .qi:nth-child(2)')];
  for (const node of nodes) {
    await hover(node);
    await tick();
    await act(async () => node.focus());
  }
  await tick();
  expect(main).toHaveBeenCalledOnce();
  expect(read).toHaveBeenCalledTimes(3);
  expect(read).toHaveBeenCalledWith('hebi8');
  expect(readTimeline('hebi8')).toBeUndefined();
  await tick(15_001);
  await hover(nodes[2]);
  expect(main).toHaveBeenCalledTimes(2);
  expect(read).toHaveBeenCalledTimes(4);
});

test('live WebSocket suppresses child polling and a disconnect resumes the four-second interval', async () => {
  const read = vi.spyOn(api, 'listChildren');
  function Children() { useTaskChildren('lunar'); return null; }
  await draw(h(Children));
  await tick(8100);
  expect(read).toHaveBeenCalledOnce();
  await act(async () => store.setState({ wsStatus: 'reconnecting' }));
  await tick(4000);
  expect(read).toHaveBeenCalledTimes(2);
});

test.each(['memory', 'snapshot', 'none'])('new thread to Hebi8 uses %s task ID when available', async (source) => {
  const main = await api.getHebi8Main();
  if (source === 'memory') qc.setQueryData(['hebi8-main'], main);
  if (source === 'snapshot') saveHebi8Main(main);
  const read = vi.spyOn(api, 'getHebi8Main');
  const send = delay('followup');
  await draw(h(NewThreadPage, { boot, mode: 'pa' }));
  await input('Continue');
  await click(get('.send-icon-btn'));
  expect(read).toHaveBeenCalledTimes(source === 'none' ? 1 : 0);
  expect(send.spy).toHaveBeenCalledWith('hebi8', expect.objectContaining({ message: 'Continue' }));
});

test.each(['success', 'failure', 'consumed'])('approval hides immediately and reconciles %s', async (outcome) => {
  const tl = await api.getTaskTimeline('tides');
  const approval = tl.approvals[0];
  const key = timelineKey('tides');
  const recent = ['approvals', 'recent'];
  qc.setQueryData(key, tl);
  qc.setQueryData(recent, tl.approvals);
  const post = delay('decideApproval');
  await draw(h(SessionPage, { boot, taskId: 'tides' }));
  const read = delay('getTaskTimeline');
  await click(get('.nt.ap button'));
  await tick();
  expect(post.spy).toHaveBeenCalledWith(approval.approvalId, expect.objectContaining({ optionId: 'allow' }));
  expect(get('.nt.ap')).toBeNull();
  expect(qc.getQueryData(key).approvals[0]).toMatchObject({ state: 'decided', selectedOptionId: 'allow' });
  expect(qc.getQueryData(recent)[0].state).toBe('decided');
  expect(qc.getQueryData(['bootstrap']).openInboxItems).toEqual([]);
  expect(readTimeline('tides').approvals[0].state).toBe('pending');
  if (outcome === 'success') {
    post.resolve({ approval: { ...approval, state: 'approved_pending_delivery', selectedOptionId: 'allow' } });
    await tick();
    expect(read.spy).toHaveBeenCalledOnce();
    expect(qc.getQueryData(recent)[0].state).toBe('approved_pending_delivery');
  } else {
    if (outcome === 'consumed') {
      const { patchApproval } = await import('../src/lib/approvalCache');
      patchApproval(qc, 'tides', approval.approvalId, (a) => ({ ...a, state: 'consumed_allowed' }));
    }
    post.reject(new Error('request failed'));
    await tick();
    expect(store.getState().toast.tone).toBe('err');
    if (outcome === 'consumed') {
      expect(qc.getQueryData(key).approvals[0].state).toBe('consumed_allowed');
      expect(qc.getQueryData(['bootstrap']).openInboxItems).toEqual([]);
      expect(get('.nt.ap')).toBeNull();
    } else {
      expect(qc.getQueryData(key)).toEqual(tl);
      expect(qc.getQueryData(recent)).toEqual(tl.approvals);
      expect(qc.getQueryData(['bootstrap'])).toEqual(boot);
      expect(get('.nt.ap')).not.toBeNull();
    }
  }
});

test('archive removes the active row and inbox before HTTP, then restores the original position on error', async () => {
  window.history.replaceState(null, '', '/#/t/tides');
  const project = ['project-tasks', 'atlas'];
  const all = ['all-tasks', 'visible'];
  const tasks = await api.listProjectTasks('atlas');
  const allTasks = await api.listAllTasks();
  qc.setQueryData(project, tasks);
  qc.setQueryData(all, allTasks);
  const post = delay('archiveTask');
  await draw(h(Sidebar, { boot, route: { name: 'session', taskId: 'tides' } }));
  const button = () => get('.th.on')?.parentElement.querySelector('.th-arch-btn');
  await click(button());
  expect(post.spy).not.toHaveBeenCalled();
  await click(button());
  await tick();
  expect(post.spy).toHaveBeenCalledWith('tides');
  expect(location.hash).toBe('#/p/atlas');
  expect(button()).toBeUndefined();
  for (const key of [project, all]) expect(qc.getQueryData(key).some((t) => t.taskId === 'tides')).toBe(false);
  expect(qc.getQueryData(['bootstrap']).activeTasks.some((t) => t.taskId === 'tides')).toBe(false);
  expect(qc.getQueryData(['bootstrap']).openInboxItems).toEqual([]);
  post.reject(new Error('active'));
  await tick();
  expect(location.hash).toBe('#/t/tides');
  expect(qc.getQueryData(project)).toEqual(tasks);
  expect(qc.getQueryData(all)).toEqual(allTasks);
  expect(qc.getQueryData(['bootstrap'])).toEqual(boot);
  expect(button()).toBeDefined();
});

test.each([
  ['mapping', 'queue', true], ['context', 'dispatch', true], ['context', 'error', false], ['mapping', 'error', true],
])('followup for %s reconciles %s and preserves a replacement draft (%s)', async (id, outcome, replacement) => {
  const key = timelineKey(id);
  const tl = await api.getTaskTimeline(id);
  const draft = { text: '  My message  ', refIds: ['cache'] };
  composerDrafts.set(id, draft);
  qc.setQueryData(key, tl);
  const post = delay('followup');
  await draw(h(SessionPage, { boot, taskId: id }));
  delay('getTaskTimeline');
  await submit();
  await tick();
  expect(post.spy).toHaveBeenCalledWith(id, expect.objectContaining({ message: 'My message', referencedTaskIds: ['cache'] }));
  expect(get('textarea').value).toBe('');
  expect(composerDrafts.get(id)).toEqual({ text: '', refIds: [] });
  const queued = qc.getQueryData(key).pendingInputs[0];
  expect(queued).toMatchObject({ inputId: expect.stringMatching(/^optimistic-/), kind: 'followup', body: 'My message' });
  expect(get('.qb .bub').textContent).toBe('My message');
  expect(get('.qb .qacts')).toBeNull();
  expect(readTimeline(id).pendingInputs).toEqual([]);
  if (replacement) await input('Next draft');
  if (outcome === 'error') {
    post.reject(new Error('offline'));
  } else if (outcome === 'queue') {
    const pendingInput = { ...queued, inputId: 'accepted' };
    post.resolve({ task: tl.task, pendingInput });
  } else {
    vi.spyOn(api, 'getAttemptRaw').mockResolvedValue({ events: [] });
    const attempt = { ...tl.attempts[0], attemptId: 'accepted', attemptNo: 2, triggerKind: 'followup', promptText: 'My message' };
    post.resolve({ task: tl.task, attempt });
  }
  await tick();
  const after = qc.getQueryData(key);
  expect(after.pendingInputs.map((p) => p.inputId)).toEqual(outcome === 'queue' ? ['accepted'] : []);
  expect(after.attempts).toHaveLength(tl.attempts.length + (outcome === 'dispatch' ? 1 : 0));
  const expected = replacement ? { text: 'Next draft', refIds: [] } : draft;
  expect(get('textarea').value).toBe(expected.text);
  expect(composerDrafts.get(id)).toEqual(expected);
  if (outcome === 'error') expect(store.getState().toast.tone).toBe('err');
});

test('a late followup receipt does not duplicate a queue item already reconciled by WS', async () => {
  const id = 'mapping';
  const tl = await api.getTaskTimeline(id);
  const key = timelineKey(id);
  qc.setQueryData(key, tl);
  const post = delay('followup');
  await draw(h(SessionPage, { boot, taskId: id }));
  delay('getTaskTimeline');
  await input('Queued');
  await submit();
  await tick();
  const pendingInput = { ...qc.getQueryData(key).pendingInputs[0], inputId: 'accepted' };
  qc.setQueryData(key, { ...tl, pendingInputs: [pendingInput] });
  post.resolve({ task: tl.task, pendingInput });
  await tick();
  expect(qc.getQueryData(key).pendingInputs).toEqual([pendingInput]);
  expect(host.querySelectorAll('.qb')).toHaveLength(1);
});

test('a failed send on an inactive task restores its own draft without changing a different task', async () => {
  const post = delay('followup');
  await draw(h(SessionPage, { boot, taskId: 'context' }));
  await input('Original');
  await submit();
  await draw(h(SessionPage, { boot, taskId: 'mapping' }));
  await input('Different');
  post.reject(new Error('offline'));
  await tick();
  expect(get('textarea').value).toBe('Different');
  expect(composerDrafts.get('context').text).toBe('Original');
});

test('a failed send restores the draft in a reopened composer for the same task', async () => {
  const post = delay('followup');
  const draft = { text: 'Original', refIds: ['cache'] };
  composerDrafts.set('context', draft);
  await draw(h(SessionPage, { boot, taskId: 'context' }));
  await submit();
  await draw(null);
  await draw(h(SessionPage, { boot, taskId: 'context' }));
  expect(get('textarea').value).toBe('');
  post.reject(new Error('offline'));
  await tick();
  expect(composerDrafts.get('context')).toEqual(draft);
  expect(get('textarea').value).toBe(draft.text);
});

test('a live timeline is fresh for 30 seconds, and a disconnected remount always revalidates', async () => {
  const read = vi.spyOn(api, 'getTaskTimeline');
  function Timeline() { useTimeline('context'); return null; }
  await draw(h(Timeline));
  await draw(null);
  await tick(29_000);
  await draw(h(Timeline));
  expect(read).toHaveBeenCalledTimes(1);
  await draw(null);
  await tick(1000);
  await draw(h(Timeline));
  expect(read).toHaveBeenCalledTimes(2);
  await draw(null);
  store.setState({ wsStatus: 'reconnecting' });
  await draw(h(Timeline));
  expect(read).toHaveBeenCalledTimes(3);
});

test('a failed send restores the draft without overwriting an in-progress queue edit', async () => {
  const id = 'mapping';
  const tl = await api.getTaskTimeline(id);
  tl.pendingInputs.push({ inputId: 'earlier', kind: 'followup', source: 'human', body: 'Queued', position: 1 });
  qc.setQueryData(timelineKey(id), tl);
  const post = delay('followup');
  await draw(h(SessionPage, { boot, taskId: id }));
  await input('Unsent');
  await submit();
  await tick();
  await click(get('.qb [title="编辑"]'));
  await input('My queue edit');
  post.reject(new Error('offline'));
  await tick();
  expect(get('textarea').value).toBe('My queue edit');
  await act(async () => get('textarea').dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true })));
  expect(get('textarea').value).toBe('Unsent');
});

test('Hebi8 sends the selected Codex model and persistent effort using the advertised IDs', async () => {
  saveHebi8Main(await api.getHebi8Main());
  const post = delay('followup');
  await draw(h(NewThreadPage, { boot, mode: 'pa', initialMachineId: 'mac-node', initialAdapter: 'codex' }));
  for (const [label, value] of [['模型', 'gpt-6.3-astra'], ['思考强度', 'persistent']]) {
    const select = get('select[aria-label="' + label + '"]');
    await act(async () => {
      select.value = value;
      select.dispatchEvent(new Event('change', { bubbles: true }));
    });
    expect(select.value).toBe(value);
  }
  await input('Continue');
  await click(get('.send-icon-btn'));
  expect(post.spy).toHaveBeenCalledWith('hebi8', expect.objectContaining({
    adapter: 'codex', config: expect.objectContaining({ model: 'gpt-6.3-astra', thought_level: 'persistent' }),
  }));
});
