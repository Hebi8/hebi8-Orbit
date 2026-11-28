// @vitest-environment happy-dom
import { composerDrafts } from '../src/lib/drafts';

beforeEach(() => localStorage.clear());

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
