// @vitest-environment happy-dom
import { act, createElement } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { composerDrafts } from '../src/lib/drafts';
import { Composer } from '../src/session/Composer';
import { NewThreadPage } from '../src/pages/NewThreadPage';
import { defaultCurfew } from '../src/lib/orbit';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

beforeEach(() => {
  localStorage.clear();
  composerDrafts.clear('unload-task');
  composerDrafts.clear('edit-task');
  composerDrafts.clear('new-thread');
  store.setState({ curfewCutoff: defaultCurfew, curfewActive: false, previewPhase: null, wsStatus: 'live' });
});

test('text, references, source editor and attached sources survive reload, isolated by composer', async () => {
  const shared = { text: 'hello', refIds: ['task-b'] };
  const fields = { sources: [{ kind: 'link', uriOrRef: 'https://example.com', label: 'spec' }], srcKind: 'file', srcUri: '/example', srcLabel: 'notes' };
  for (const key of ['parent', 'child', 'hebi8']) composerDrafts.set(key, { ...shared, text: key });
  composerDrafts.set('new-thread', { ...shared, fields });
  vi.resetModules();
  const { composerDrafts: reloaded } = await import('../src/lib/drafts');
  expect(reloaded.get('new-thread')).toEqual({ ...shared, fields });
  for (const key of ['parent', 'child', 'hebi8']) expect(reloaded.get(key)).toEqual({ ...shared, text: key });
  reloaded.clear('child');
  expect(reloaded.get('child')).toEqual({ text: '', refIds: [] });
  expect(reloaded.get('parent').text).toBe('parent');
});

test('corrupt entries are ignored, quota failures preserve memory, and persisted drafts are bounded', () => {
  localStorage.setItem('orbit.draft.v1.corrupt', '{');
  expect(composerDrafts.get('corrupt')).toEqual({ text: '', refIds: [] });
  for (let i = 0; i < 111; i++) composerDrafts.set(String(i), { text: 'abc', refIds: [] });
  expect(localStorage.length).toBeLessThanOrEqual(100);
  composerDrafts.set('large', { text: 'x'.repeat(180_000), refIds: [] });
  composerDrafts.set('latest', { text: 'y'.repeat(21_000), refIds: [] });
  expect(localStorage.getItem('orbit.draft.v1.large')).toBe(null);
  const blocked = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => { throw Error('quota'); });
  composerDrafts.set('offline', { text: 'keep', refIds: [] });
  expect(composerDrafts.get('offline').text).toBe('keep');
  blocked.mockRestore();
});

test('a late send acknowledgment preserves the next draft', () => {
  const first = { text: 'submitted', refIds: ['child'] };
  composerDrafts.set('editing', first);
  composerDrafts.set('editing', { text: 'next', refIds: [] });
  expect(composerDrafts.clearSubmitted('editing', first)).toBe(false);
  expect(composerDrafts.get('editing').text).toBe('next');
  expect(composerDrafts.clearSubmitted('editing', composerDrafts.get('editing'))).toBe(true);
});

test('Composer flushes uncommitted DOM textarea value on pagehide/beforeunload unless editing history', async () => {
  const host = document.createElement('div');
  document.body.appendChild(host);
  const root = createRoot(host);
  const client = new QueryClient();
  const task = { taskId: 'unload-task', projectId: '_scratch', preferredAdapter: 'agy', state: 'done' };
  composerDrafts.set('unload-task', { text: '已存内容', refIds: ['ref-1'] });

  await act(async () => {
    root.render(
      createElement(
        QueryClientProvider,
        { client },
        createElement(Composer, { task, members: [], editing: null, onEditDone: () => {} }),
      ),
    );
  });

  const ta = host.querySelector('textarea');
  // Simulate an uncommitted IME composition update directly in the DOM before React onChange fires.
  ta.value = '已存内容nihao';
  await act(async () => window.dispatchEvent(new Event('pagehide')));
  expect(composerDrafts.get('unload-task')).toEqual({ text: '已存内容nihao', refIds: ['ref-1'] });

  ta.value = '已存内容你好';
  await act(async () => window.dispatchEvent(new Event('beforeunload')));
  expect(composerDrafts.get('unload-task')).toEqual({ text: '已存内容你好', refIds: ['ref-1'] });

  // While editing a historical queued bubble, unload must NOT overwrite the main draft.
  composerDrafts.set('edit-task', { text: '主草稿', refIds: [] });
  await act(async () => {
    root.render(
      createElement(
        QueryClientProvider,
        { client },
        createElement(Composer, {
          task: { ...task, taskId: 'edit-task' },
          members: [],
          editing: {
            inputId: 'inp-1',
            taskId: 'edit-task',
            projectId: '_scratch',
            kind: 'followup',
            source: 'human',
            body: '历史消息',
            state: 'queued',
            position: 1,
            createdAt: 1,
            updatedAt: 1,
          },
          onEditDone: () => {},
        }),
      ),
    );
  });
  host.querySelector('textarea').value = '编辑中的历史消息';
  await act(async () => window.dispatchEvent(new Event('pagehide')));
  expect(composerDrafts.get('edit-task').text).toBe('主草稿');

  await act(async () => root.unmount());
  client.clear();
  host.remove();
});

test('NewThreadPage flushes uncommitted DOM textarea value on pagehide while preserving refs and sources', async () => {
  const host = document.createElement('div');
  document.body.appendChild(host);
  const root = createRoot(host);
  const client = new QueryClient();
  const initialFields = {
    sources: [{ kind: 'link', label: 'Spec', uriOrRef: 'https://example.com/spec' }],
    srcKind: 'h8s',
    srcUri: 'note://n_1',
    srcLabel: 'Note',
  };
  composerDrafts.set('new-thread', { text: '初始草稿', refIds: ['task-ref-1'], fields: initialFields });

  const boot = {
    workspaceName: 'Orbit',
    projects: [],
    machines: [
      {
        machineId: 'hub-node',
        displayAlias: 'hub-node',
        status: 'online',
        transportMode: 'local_ws',
        agents: [{ adapter: 'agy', state: 'ready', enabled: true }],
      },
    ],
    activeTasks: [],
    openInboxItems: [],
  };

  await act(async () => {
    root.render(
      createElement(
        QueryClientProvider,
        { client },
        createElement(NewThreadPage, { boot, mode: 'chat' }),
      ),
    );
  });

  const ta = host.querySelector('textarea');
  ta.value = '初始草稿nihao';
  await act(async () => window.dispatchEvent(new Event('pagehide')));
  const saved = composerDrafts.get('new-thread');
  expect(saved.text).toBe('初始草稿nihao');
  expect(saved.refIds).toEqual(['task-ref-1']);
  expect(saved.fields.sources.map(({ kind, label, uriOrRef }) => ({ kind, label, uriOrRef }))).toEqual(
    initialFields.sources,
  );
  expect(saved.fields.srcKind).toBe('h8s');
  expect(saved.fields.srcUri).toBe('note://n_1');
  expect(saved.fields.srcLabel).toBe('Note');

  await act(async () => root.unmount());
  client.clear();
  host.remove();
});
