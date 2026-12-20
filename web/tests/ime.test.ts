import assert from 'node:assert/strict';
import test from 'node:test';
import { createImeGuardController, IME_TRAILING_ENTER_WINDOW_MS } from '../src/lib/ime.ts';

test('IME guard blocks only synchronous 25ms one-shot trailing Enter and never swallows independent Enter or Arrow/Esc', () => {
  assert.equal(IME_TRAILING_ENTER_WINDOW_MS, 25);
  let now = 1000;
  const ime = createImeGuardController(() => now);

  // 1. Active composition protects Enter, ArrowDown, Escape, Tab, Backspace
  ime.onCompositionStart();
  assert.equal(ime.isImeKeyEvent({ key: 'Enter' }), true);
  assert.equal(ime.isImeKeyEvent({ key: 'ArrowDown' }), true);
  assert.equal(ime.isImeKeyEvent({ key: 'Escape' }), true);
  assert.equal(ime.isImeKeyEvent({ key: 'Tab' }), true);
  assert.equal(ime.isImeKeyEvent({ key: 'Backspace' }), true);

  // 2. WKWebView synchronous trailing Enter after compositionend is blocked (one-shot),
  //    then an immediately following independent Enter sends normally!
  now = 1000;
  ime.onCompositionEnd();
  now = 1008; // 8ms <= 25ms
  assert.equal(ime.isImeKeyEvent({ key: 'Enter' }), true, 'synchronous trailing Enter must be blocked');
  now = 1015; // still within 25ms, but one-shot already consumed!
  assert.equal(ime.isImeKeyEvent({ key: 'Enter' }), false, 'independent Enter immediately after must NOT be swallowed');

  // 3. keyup clears the one-shot flag immediately
  now = 2000;
  ime.onCompositionStart();
  ime.onCompositionEnd();
  now = 2005;
  ime.onKeyUp();
  now = 2012;
  assert.equal(ime.isImeKeyEvent({ key: 'Enter' }), false, 'independent Enter after keyup must send');

  // 4. Subsequent real input event clears the one-shot flag, while composition-commit input preserves it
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

  // 5. ArrowDown / ArrowUp / Escape / Tab / Backspace within 15ms after compositionend MUST NOT be blocked
  for (const navKey of ['ArrowDown', 'ArrowUp', 'Escape', 'Tab', 'Backspace']) {
    now = 4000;
    ime.onCompositionStart();
    ime.onCompositionEnd();
    now = 4015; // 15ms < 25ms
    assert.equal(ime.isImeKeyEvent({ key: navKey }), false, `${navKey} 15ms after compositionend must respond normally`);
    now = 4018;
    assert.equal(ime.isImeKeyEvent({ key: 'Enter' }), false, `Enter after ${navKey} must not be swallowed`);
  }

  // 6. Expired trailing Enter beyond 25ms window is not swallowed
  now = 5000;
  ime.onCompositionStart();
  ime.onCompositionEnd();
  now = 5000 + IME_TRAILING_ENTER_WINDOW_MS + 1;
  assert.equal(ime.isImeKeyEvent({ key: 'Enter' }), false);

  // 7. Native isComposing / keyCode=229 always protected even without compositionstart
  assert.equal(ime.isImeKeyEvent({ key: 'Enter', isComposing: true }), true);
  assert.equal(ime.isImeKeyEvent({ key: 'Escape', keyCode: 229 }), true);
});
