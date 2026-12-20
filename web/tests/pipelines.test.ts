import assert from 'node:assert/strict';
import test from 'node:test';
import { parseHash, paths } from '../src/lib/router.ts';
import { pipelineMark } from '../src/lib/bus.ts';
import { parseCron, scheduleRule } from '../src/pages/pipelines/scheduleRules.ts';

test('pipelines hash round-trips all four views and uses only the exact hash query', () => {
  assert.equal(paths.pipelines(), '#/pipelines');
  for (const view of ['attention', 'listeners', 'runs', 'backplane'] as const) {
    assert.deepEqual(parseHash(paths.pipelines(view)), { name: 'pipelines', view });
  }
  assert.equal(paths.pipelines('backplane'), '#/pipelines?view=backplane');
  for (const q of ['', 'view=Backplane', 'view=unknown', 'backplane=1']) {
    assert.deepEqual(parseHash('#/pipelines?' + q), { name: 'pipelines', view: 'attention' });
  }
});

test('navigation marks depend only on full dead-letter, failing RSS and open hop counts', () => {
  const ordinary = { pending: 72, leased: 3, armed: 8, openHopAlerts: 0 };
  assert.equal(pipelineMark(), null);
  assert.equal(pipelineMark(ordinary), null);
  assert.equal(pipelineMark({ ...ordinary, failed: null, rssFailing: null, openHopAlerts: 1 }), 'needs-you');
  assert.equal(pipelineMark({ ...ordinary, failed: 1, openHopAlerts: 1 }), 'failed');
  assert.equal(pipelineMark({ ...ordinary, rssFailing: 1, openHopAlerts: 3 }), 'failed');
});

test('selected schedule rule is exclusive, including zero delay and an offset RFC3339 instant', () => {
  const input = {
    kind: 'once' as const, absolute: false, delay: '0', runAt: '2027-01-02T03:04:05+09:00',
    interval: '1', max: '0', cron: '0 9 * * 1-5', zone: 'UTC',
  };
  assert.deepEqual(scheduleRule(input), { rule_kind: 'once', delay_sec: 0, max_runs: 1 });
  assert.deepEqual(scheduleRule({ ...input, absolute: true }), { rule_kind: 'once', run_at: input.runAt, max_runs: 1 });
  assert.deepEqual(scheduleRule({ ...input, kind: 'interval' }), { rule_kind: 'interval', interval_sec: 1, max_runs: 0 });
  assert.deepEqual(scheduleRule({ ...input, kind: 'cron' }), {
    rule_kind: 'cron', cron_expr: '0 9 * * 1-5', timezone: 'UTC', max_runs: 0,
  });
  for (const runAt of ['2027-01-02T03:04:05', '2027-02-31T02:00:00Z', '']) {
    assert.throws(() => scheduleRule({ ...input, absolute: true, runAt }));
  }
  for (const delay of ['', '-1', '0.5']) assert.throws(() => scheduleRule({ ...input, delay }));
  assert.throws(() => scheduleRule({ ...input, kind: 'interval', interval: '0' }));
  assert.throws(() => scheduleRule({ ...input, kind: 'interval', max: '-1' }));
  assert.throws(() => scheduleRule({ ...input, kind: 'cron', zone: 'Moon/Station' }));
  assert.deepEqual([...parseCron('*/5 1-3 1,5 JAN-MAR SUN,7')[4]], [0]);
  for (const expr of ['0 9 * *', '* 24 * * *', '* * 0 * *', '* * * 8-7 *', '*/0 * * * *', '0 9 * * XYZ']) {
    assert.throws(() => parseCron(expr));
  }
});
