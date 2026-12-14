import assert from 'node:assert/strict';
import test from 'node:test';
import { defaultCurfew, isCurfewActive, orbitPhase } from '../src/lib/orbit.ts';

test('local curfew includes the start, crosses midnight and releases at resume', () => {
  const cutoff = { enabled: true, timeHHMM: '23:30' };
  const at = (hours: number, minutes: number) => new Date(2026, 11, 15, hours, minutes);
  assert.equal(isCurfewActive(defaultCurfew, at(0, 0)), false);
  assert.equal(isCurfewActive(cutoff, at(23, 29)), false);
  assert.equal(isCurfewActive(cutoff, at(23, 30)), true);
  assert.equal(isCurfewActive(cutoff, at(0, 0)), true);
  assert.equal(isCurfewActive(cutoff, at(7, 29)), true);
  assert.equal(isCurfewActive(cutoff, at(7, 30)), false);
});

test('same-day and empty windows', () => {
  const cutoff = { enabled: true, timeHHMM: '12:00', resumeHHMM: '13:00' };
  const noon = new Date(2026, 11, 15, 12, 0);
  assert.equal(isCurfewActive(cutoff, noon), true);
  assert.equal(isCurfewActive(cutoff, new Date(2026, 11, 15, 13, 0)), false);
  assert.equal(isCurfewActive({ ...cutoff, resumeHHMM: '12:00' }, noon), false);
});

test('rest takes priority over roaming, which starts above 800ms or on loss of contact', () => {
  assert.equal(orbitPhase(false, false, undefined), 'in-orbit');
  assert.equal(orbitPhase(false, false, 800), 'in-orbit');
  assert.equal(orbitPhase(false, false, 801), 'coasting');
  assert.equal(orbitPhase(false, false, null), 'coasting');
  assert.equal(orbitPhase(false, true, 10), 'coasting');
  assert.equal(orbitPhase(true, true, null), 'umbra');
});
