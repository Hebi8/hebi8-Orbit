// @vitest-environment happy-dom
import { beforeEach, expect, test } from 'vitest';
import {
  loadComposerPrefs,
  pickRememberedAdapter,
  pickRememberedRuntime,
  updateComposerPrefs,
} from './composerPrefs';

beforeEach(() => {
  localStorage.clear();
});

test('composerPrefs persists lastAdapter and per-adapter model/effort/mode across reloads', () => {
  let prefs = loadComposerPrefs();
  expect(prefs).toEqual({ byAdapter: {} });

  prefs = updateComposerPrefs(prefs, 'codex', { model: 'gpt-6.3-astra', effort: 'high', mode: 'full' });
  prefs = updateComposerPrefs(prefs, 'agy', { model: 'gemini-4-neon', effort: 'xhigh', mode: 'yolo' });

  const reloaded = loadComposerPrefs();
  expect(reloaded.lastAdapter).toBe('agy');
  expect(reloaded.byAdapter.codex).toEqual({ model: 'gpt-6.3-astra', effort: 'high', mode: 'full' });
  expect(reloaded.byAdapter.agy).toEqual({ model: 'gemini-4-neon', effort: 'xhigh', mode: 'yolo' });

  // Explicit adapter > remembered lastAdapter > project fallback > first available.
  expect(pickRememberedAdapter(reloaded, ['codex', 'agy'], '', 'codex')).toBe('agy');
  expect(pickRememberedAdapter(reloaded, ['codex', 'agy'], 'codex', 'agy')).toBe('codex');
  expect(pickRememberedAdapter(reloaded, ['codex', 'claude'], '', 'claude')).toBe('claude');

  // Remembered runtime wins over probe defaultModel / defaultMode.
  const codexProbe = {
    adapter: 'codex',
    state: 'ready',
    enabled: true,
    models: ['gpt-6.3-astra', 'gpt-6.0-mini'],
    defaultModel: 'gpt-6.0-mini',
    efforts: ['low', 'high'],
    modes: [{ id: 'auto' }, { id: 'full' }],
    defaultMode: 'auto',
  };
  expect(pickRememberedRuntime(reloaded, 'codex', codexProbe)).toEqual({
    model: 'gpt-6.3-astra',
    effort: 'high',
    mode: 'full',
  });

  // Values not in a non-empty probe list are dropped safely.
  const narrowProbe = { ...codexProbe, models: ['gpt-6.0-mini'], efforts: ['low'] };
  expect(pickRememberedRuntime(reloaded, 'codex', narrowProbe)).toEqual({
    model: '',
    effort: '',
    mode: 'full',
  });
});
