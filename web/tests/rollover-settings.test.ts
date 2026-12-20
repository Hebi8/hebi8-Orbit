import assert from 'node:assert/strict';
import test from 'node:test';
import {
  DEFAULT_ROLLOVER_CONFIG,
  formatRatioPct,
  formatTokensK,
  isRolloverConfigEqual,
  isRolloverDefault,
  parseAndValidateRolloverDraft,
  rolloverConfigToDraft,
} from '../src/pages/settings/settingsHelpers.ts';

test('rollover defaults retain their display units and parse without changes', () => {
  assert.deepEqual(DEFAULT_ROLLOVER_CONFIG, {
    enabled: true,
    minTokens: 300_000,
    maxTokens: 350_000,
    windowRatio: 0.4,
    maxWindowRatio: 0.75,
    minDeltaTokens: 80_000,
  });

  assert.equal(formatTokensK(300_000), '300K');
  assert.equal(formatTokensK(350_000), '350K');
  assert.equal(formatTokensK(80_000), '80K');
  assert.equal(formatRatioPct(0.4), '40%');
  assert.equal(formatRatioPct(0.75), '75%');

  const draft = rolloverConfigToDraft(DEFAULT_ROLLOVER_CONFIG);
  assert.deepEqual(draft, {
    enabled: true,
    minTokensK: '300',
    maxTokensK: '350',
    windowRatioPct: '40',
    maxWindowRatioPct: '75',
    minDeltaTokensK: '80',
  });

  const parsed = parseAndValidateRolloverDraft(draft);
  assert.equal(parsed.ok, true);
  if (parsed.ok) {
    assert.equal(isRolloverConfigEqual(parsed.value, DEFAULT_ROLLOVER_CONFIG), true);
    assert.equal(isRolloverDefault(parsed.value), true);
  }
});

test('toggling rollover keeps the exact server thresholds', () => {
  const highPrecisionServer = {
    enabled: false,
    minTokens: 300_049,
    maxTokens: 451_237,
    windowRatio: 0.4012,
    maxWindowRatio: 0.75345,
    minDeltaTokens: 81_234,
  };
  const exactDraft = rolloverConfigToDraft(highPrecisionServer);
  assert.deepEqual(exactDraft, {
    enabled: false,
    minTokensK: '300.049',
    maxTokensK: '451.237',
    windowRatioPct: '40.12',
    maxWindowRatioPct: '75.345',
    minDeltaTokensK: '81.234',
  });

  const exactRoundTrip = parseAndValidateRolloverDraft(exactDraft);
  assert.equal(exactRoundTrip.ok, true);
  if (exactRoundTrip.ok) {
    assert.deepEqual(exactRoundTrip.value, highPrecisionServer);
    assert.equal(isRolloverConfigEqual(exactRoundTrip.value, highPrecisionServer), true);
  }

  // Toggling only `enabled` preserves every threshold bit-for-bit.
  const toggledOnly = parseAndValidateRolloverDraft({ ...exactDraft, enabled: true });
  assert.equal(toggledOnly.ok, true);
  if (toggledOnly.ok) {
    assert.deepEqual(toggledOnly.value, { ...highPrecisionServer, enabled: true });
  }
});

test('rollover accepts inclusive token and percentage limits', () => {
  // minTokens/maxTokens/minDeltaTokens in [0, 5000K], windowRatio in [5%, 95%], maxWindowRatio in [windowRatio, 98%].
  const lowerBound = parseAndValidateRolloverDraft({
    enabled: true,
    minTokensK: '0',
    maxTokensK: '0',
    windowRatioPct: '5',
    maxWindowRatioPct: '5',
    minDeltaTokensK: '0',
  });
  assert.equal(lowerBound.ok, true);
  if (lowerBound.ok) {
    assert.deepEqual(lowerBound.value, {
      enabled: true,
      minTokens: 0,
      maxTokens: 0,
      windowRatio: 0.05,
      maxWindowRatio: 0.05,
      minDeltaTokens: 0,
    });
  }
  const upperBound = parseAndValidateRolloverDraft({
    enabled: true,
    minTokensK: '5000',
    maxTokensK: '5000',
    windowRatioPct: '95',
    maxWindowRatioPct: '98',
    minDeltaTokensK: '5000',
  });
  assert.equal(upperBound.ok, true);
  if (upperBound.ok) {
    assert.deepEqual(upperBound.value, {
      enabled: true,
      minTokens: 5_000_000,
      maxTokens: 5_000_000,
      windowRatio: 0.95,
      maxWindowRatio: 0.98,
      minDeltaTokens: 5_000_000,
    });
  }
});

test('rollover rejects empty and out-of-range values', () => {
  const draft = rolloverConfigToDraft(DEFAULT_ROLLOVER_CONFIG);
  assert.equal(parseAndValidateRolloverDraft({ ...draft, maxTokensK: '250' }).ok, false);
  assert.equal(parseAndValidateRolloverDraft({ ...draft, maxWindowRatioPct: '30' }).ok, false);
  assert.equal(parseAndValidateRolloverDraft({ ...draft, minTokensK: '-1' }).ok, false);
  assert.equal(parseAndValidateRolloverDraft({ ...draft, maxTokensK: '5001' }).ok, false);
  assert.equal(parseAndValidateRolloverDraft({ ...draft, windowRatioPct: '4' }).ok, false);
  assert.equal(parseAndValidateRolloverDraft({ ...draft, windowRatioPct: '96', maxWindowRatioPct: '98' }).ok, false);
  assert.equal(parseAndValidateRolloverDraft({ ...draft, maxWindowRatioPct: '99' }).ok, false);
  assert.equal(parseAndValidateRolloverDraft({ ...draft, minDeltaTokensK: '-1' }).ok, false);
  assert.equal(parseAndValidateRolloverDraft({ ...draft, minDeltaTokensK: '5001' }).ok, false);
  assert.equal(parseAndValidateRolloverDraft({ ...draft, minTokensK: '' }).ok, false);
});
