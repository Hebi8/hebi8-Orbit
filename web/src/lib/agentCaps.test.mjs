import { expect, test } from 'vitest';
import { effortLabel, probeEfforts } from './agentCaps';

test('Codex advertises Persistent without changing its wire ID or adding it to other probes', () => {
  const efforts = probeEfforts({ efforts: ['medium', 'high', 'persistent'] });
  expect(efforts.map(effortLabel)).toEqual(['Medium', 'High', 'Persistent']);
  expect(effortLabel('persistent')).toBe('Persistent');
  expect(efforts.at(-1)).toBe('persistent');
  expect(probeEfforts({ efforts: ['medium'] })).toEqual(['medium']);
});
