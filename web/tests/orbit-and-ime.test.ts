import assert from 'node:assert/strict';
import { test } from 'vitest';
import { ApiError, assertWorkWrite, workOffline } from '../src/lib/api';
import { createImeGuardController, IME_TRAILING_ENTER_WINDOW_MS } from '../src/lib/ime';
import { defaultCurfew, isCurfewActive, isLoopbackHubOrigin, orbitPhase } from '../src/lib/orbit';
import { useWorkbenchStore } from '../src/store/useWorkbenchStore';

test('local curfew includes the start, crosses midnight, releases at resume, and prioritizes rest over roaming', () => {
  const cutoff = { enabled: true, timeHHMM: '23:30' };
  const at = (hours: number, minutes: number) => new Date(2026, 11, 15, hours, minutes);
  assert.equal(isCurfewActive(defaultCurfew, at(0, 0)), false);
  assert.equal(isCurfewActive(cutoff, at(23, 29)), false);
  assert.equal(isCurfewActive(cutoff, at(23, 30)), true);
  assert.equal(isCurfewActive(cutoff, at(0, 0)), true);
  assert.equal(isCurfewActive(cutoff, at(7, 29)), true);
  assert.equal(isCurfewActive(cutoff, at(7, 30)), false);

  const sameDay = { enabled: true, timeHHMM: '12:00', resumeHHMM: '13:00' };
  const noon = new Date(2026, 11, 15, 12, 0);
  assert.equal(isCurfewActive(sameDay, noon), true);
  assert.equal(isCurfewActive(sameDay, new Date(2026, 11, 15, 13, 0)), false);
  assert.equal(isCurfewActive({ ...sameDay, resumeHHMM: '12:00' }, noon), false);

  assert.equal(orbitPhase(false, false, undefined), 'in-orbit');
  assert.equal(orbitPhase(false, false, 800), 'in-orbit');
  assert.equal(orbitPhase(false, false, 801), 'coasting');
  assert.equal(orbitPhase(false, false, null), 'coasting');
  assert.equal(orbitPhase(false, true, 10), 'coasting');
  assert.equal(orbitPhase(true, true, null), 'umbra');

  const phaseCases: Array<{
    rest: boolean;
    reconnecting: boolean;
    latency: number | null | undefined;
    localLive: boolean;
    want: 'in-orbit' | 'coasting' | 'umbra';
  }> = [
    { rest: false, reconnecting: false, latency: 900, localLive: true, want: 'in-orbit' },
    { rest: false, reconnecting: false, latency: 2500, localLive: true, want: 'in-orbit' },
    { rest: false, reconnecting: false, latency: 900, localLive: false, want: 'coasting' },
    { rest: false, reconnecting: false, latency: null, localLive: true, want: 'coasting' },
    { rest: false, reconnecting: true, latency: 12, localLive: true, want: 'coasting' },
    { rest: true, reconnecting: false, latency: 12, localLive: true, want: 'umbra' },
  ];
  for (const tc of phaseCases) {
    assert.equal(orbitPhase(tc.rest, tc.reconnecting, tc.latency, tc.localLive), tc.want);
  }
});

test('isLoopbackHubOrigin distinguishes loopback from remote origins and assertWorkWrite allows high loopback latency', () => {
  const originCases: Array<[string, boolean]> = [
    ['http://127.0.0.1:4310', true],
    ['https://127.0.0.2:4310', true],
    ['http://127.255.255.1', true],
    ['127.0.0.1:4310', true],
    ['http://localhost:5173', true],
    ['http://LOCALHOST.:4310', true],
    ['localhost', true],
    ['http://[::1]:4310', true],
    ['http://[0:0:0:0:0:0:0:1]:4310', true],
    ['::1', true],
    ['[::1]', true],
    ['[::1]:4310', true],
    ['https://orbit.example.ts.net', false],
    ['http://192.0.2.20:4310', false],
    ['http://198.51.100.10:4310', false],
    ['https://localhost.example.com', false],
    ['https://127.0.0.1.nip.io', false],
    ['http://localhost@example.com', false],
    ['file://localhost/tmp', false],
    ['', false],
    ['not a url', false],
  ];
  for (const [origin, want] of originCases) {
    assert.equal(isLoopbackHubOrigin(origin), want, `isLoopbackHubOrigin(${JSON.stringify(origin)})`);
  }

  const prev = useWorkbenchStore.getState();
  try {
    useWorkbenchStore.setState({
      curfewCutoff: defaultCurfew,
      curfewActive: false,
      previewPhase: null,
      wsStatus: 'live',
      hubLatency: 2500,
    });
    assert.doesNotThrow(() => assertWorkWrite(true));
    assert.equal(workOffline(useWorkbenchStore.getState()), false);

    useWorkbenchStore.setState({ wsStatus: 'offline' });
    assert.equal(workOffline(useWorkbenchStore.getState()), true);

    useWorkbenchStore.setState({ wsStatus: 'live', previewPhase: 'coasting' });
    assert.equal(workOffline(useWorkbenchStore.getState()), true);
    assert.throws(
      () => assertWorkWrite(true),
      (err: unknown) => err instanceof ApiError && err.code === 'OFFLINE',
    );
  } finally {
    useWorkbenchStore.setState({
      curfewCutoff: prev.curfewCutoff,
      curfewActive: prev.curfewActive,
      previewPhase: prev.previewPhase,
      wsStatus: prev.wsStatus,
      hubLatency: prev.hubLatency,
    });
  }
});

test('IME guard blocks only synchronous 25ms one-shot trailing Enter and never swallows independent Enter or Arrow/Esc', () => {
  assert.equal(IME_TRAILING_ENTER_WINDOW_MS, 25);
  let now = 1000;
  const ime = createImeGuardController(() => now);

  ime.onCompositionStart();
  for (const key of ['Enter', 'ArrowDown', 'Escape', 'Tab', 'Backspace']) {
    assert.equal(ime.isImeKeyEvent({ key }), true);
  }

  now = 1000;
  ime.onCompositionEnd();
  now = 1008;
  assert.equal(ime.isImeKeyEvent({ key: 'Enter' }), true, 'synchronous trailing Enter must be blocked');
  now = 1015;
  assert.equal(ime.isImeKeyEvent({ key: 'Enter' }), false, 'independent Enter immediately after must NOT be swallowed');

  now = 2000;
  ime.onCompositionStart();
  ime.onCompositionEnd();
  now = 2005;
  ime.onKeyUp();
  now = 2012;
  assert.equal(ime.isImeKeyEvent({ key: 'Enter' }), false, 'independent Enter after keyup must send');

  now = 3000;
  ime.onCompositionStart();
  ime.onCompositionEnd();
  ime.onInput({ inputType: 'insertFromComposition', isComposing: false });
  now = 3005;
  assert.equal(ime.isImeKeyEvent({ key: 'Enter' }), true, 'insertFromComposition must not disarm trailing Enter');

  now = 3100;
  ime.onCompositionStart();
  ime.onCompositionEnd();
  ime.onInput({ inputType: 'insertText', isComposing: false });
  now = 3110;
  assert.equal(ime.isImeKeyEvent({ key: 'Enter' }), false, 'new text input must disarm pending trailing Enter');

  for (const navKey of ['ArrowDown', 'ArrowUp', 'Escape', 'Tab', 'Backspace']) {
    now = 4000;
    ime.onCompositionStart();
    ime.onCompositionEnd();
    now = 4015;
    assert.equal(ime.isImeKeyEvent({ key: navKey }), false, `${navKey} 15ms after compositionend must respond normally`);
    now = 4018;
    assert.equal(ime.isImeKeyEvent({ key: 'Enter' }), false, `Enter after ${navKey} must not be swallowed`);
  }

  now = 5000;
  ime.onCompositionStart();
  ime.onCompositionEnd();
  now = 5000 + IME_TRAILING_ENTER_WINDOW_MS + 1;
  assert.equal(ime.isImeKeyEvent({ key: 'Enter' }), false);

  assert.equal(ime.isImeKeyEvent({ key: 'Enter', isComposing: true }), true);
  assert.equal(ime.isImeKeyEvent({ key: 'Escape', keyCode: 229 }), true);
});
