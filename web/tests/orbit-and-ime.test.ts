import assert from 'node:assert/strict';
import { test } from 'vitest';
import { createImeGuardController, IME_TRAILING_ENTER_WINDOW_MS } from '../src/lib/ime';
import { defaultCurfew, isCurfewActive, orbitPhase } from '../src/lib/orbit';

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
