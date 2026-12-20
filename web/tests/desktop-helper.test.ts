import assert from 'node:assert/strict';
import test from 'node:test';
import { buildDesktopHelperEndpoint, parseDesktopHelperPort, parseLocalCoreHelperResponse } from '../src/lib/v41.ts';

test('desktop helper strict port validation, endpoint builder, and local core response parser', () => {
  assert.equal(parseDesktopHelperPort('49123'), 49123);
  assert.equal(parseDesktopHelperPort('1'), 1);
  assert.equal(parseDesktopHelperPort('65535'), 65535);
  // Reject trailing garbage, signs, whitespace, zero, and >65535
  assert.equal(parseDesktopHelperPort('4310abc'), null);
  assert.equal(parseDesktopHelperPort('+4310'), null);
  assert.equal(parseDesktopHelperPort(' 4310'), null);
  assert.equal(parseDesktopHelperPort('0'), null);
  assert.equal(parseDesktopHelperPort('65536'), null);
  assert.equal(parseDesktopHelperPort(''), null);
  assert.equal(parseDesktopHelperPort(null), null);

  assert.equal(buildDesktopHelperEndpoint(49123, '/api/local-core'), 'http://127.0.0.1:49123/api/local-core');
  assert.equal(buildDesktopHelperEndpoint(49123, '/api/local-core/stop'), 'http://127.0.0.1:49123/api/local-core/stop');
  assert.equal(buildDesktopHelperEndpoint(49123, '/api/install-cli'), 'http://127.0.0.1:49123/api/install-cli');
  assert.equal(buildDesktopHelperEndpoint(0, '/api/local-core'), null);
  assert.equal(buildDesktopHelperEndpoint(70000, '/api/local-core'), null);

  const parsed = parseLocalCoreHelperResponse({
    running: true,
    hubRunning: true,
    runnerRunning: false,
    cliInstalled: true,
    cliPath: '/home/orbit/.local/bin/h8o',
    cliVersion: '0.3.1',
  });
  assert.deepEqual(parsed, {
    running: true,
    hubRunning: true,
    runnerRunning: false,
    cliInstalled: true,
    cliPath: '/home/orbit/.local/bin/h8o',
    cliVersion: '0.3.1',
  });
});
