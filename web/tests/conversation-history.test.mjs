// @vitest-environment happy-dom
import { createElement as h, act } from 'react';
import { QueryClientProvider } from '@tanstack/react-query';
import { api } from '../src/lib/api';
import {
  useTimeline, getAttemptRawSyncController, hydrateAttemptRawUntilEvent,
  scheduleAttemptRawCatchup, seedTimelineAttemptRaw,
} from '../src/hooks/queries';
import { attemptWatchRegistry, createAttemptRawSyncController } from '../src/lib/attemptStream';
import { SessionConversation } from '../src/session/SessionConversation';
import { Turn } from '../src/session/Turn';
import { makeTask } from './support/sessionFixtures.ts';
import { streamView, streamTimeline, streamAttempt, streamMessage } from './support/attemptStream.mjs';

function History({ taskId }) {
  const { data } = useTimeline(taskId);
  return data ? h(SessionConversation, { taskId, tl: data }) : null;
}

test('history loads two turns at a time, newest first, without hiding earlier answers', async () => {
  const { client, host, root } = streamView();

  const attempts = Array.from({ length: 10 }, (_, idx) => {
    const no = idx + 1;
    return streamAttempt({
      attemptId: `a${no}`, taskId: 'tsk-long', attemptNo: no, promptText: `prompt-${no}`,
      startedAt: no * 1000, finishedAt: no * 1000 + 500,
    });
  });

  const recentAttemptRaw = {};
  const attemptRawComplete = {};
  for (let no = 5; no <= 10; no++) {
    const aid = `a${no}`;
    recentAttemptRaw[aid] = [
      streamMessage({
        seq: no * 10, eventId: `ev-${no}`, taskId: 'tsk-long', attemptId: aid, projectId: 'orbit',
        payload: { text: `reply-${no}` }, createdAt: no * 1000 + 100,
      }),
    ];
    attemptRawComplete[aid] = true;
  }

  let inFlight = 0;
  let maxInFlight = 0;
  const callOrder = [];
  const gates = new Map();

  vi.spyOn(api, 'getAttemptRaw').mockImplementation((aid) => {
    callOrder.push(aid);
    inFlight++;
    if (inFlight > maxInFlight) maxInFlight = inFlight;
    const deferred = Promise.withResolvers();
    gates.set(aid, () => {
      inFlight--;
      const no = Number(aid.slice(1));
      deferred.resolve({
        events: [
          streamMessage({
            seq: no * 10, eventId: `ev-${no}`, taskId: 'tsk-long', attemptId: aid, projectId: 'orbit',
            payload: { text: `reply-${no}` }, createdAt: no * 1000 + 100,
          }),
        ],
      });
    });
    return deferred.promise;
  });

  const tl = streamTimeline({
    snapshotSeq: 200,
    task: makeTask({
      taskId: 'tsk-long', projectId: 'orbit', title: 'Long Session', goal: 'prompt-1',
      requiredCapability: 'code', version: 10, readyVersion: 10, createdAt: 500, updatedAt: 11000,
    }),
    attempts, recentAttemptRaw, attemptRawComplete,
  });

  vi.spyOn(api, 'getTaskTimeline').mockResolvedValue(tl);

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(History, { taskId: 'tsk-long' })));
    });

    // Tail 6 turns (reply-5..reply-10) render immediately; only newest 2 older turns ({a3, a4}) fire initially!
    await vi.waitFor(() => {
      for (let no = 5; no <= 10; no++) {
        expect(host.textContent).toContain(`reply-${no}`);
      }
      expect([...callOrder].sort()).toEqual(['a3', 'a4']);
    });
    expect(maxInFlight).toBeLessThanOrEqual(2);

    // Finish a4 -> a2 fires next (strictly reverse order across batches: {a3,a4} -> a2 -> a1!)
    await act(async () => { gates.get('a4')(); });
    await vi.waitFor(() => expect(callOrder.slice(2)).toEqual(['a2']));
    expect(maxInFlight).toBeLessThanOrEqual(2);

    // Finish a3 -> a1 fires next
    await act(async () => { gates.get('a3')(); });
    await vi.waitFor(() => expect(callOrder.slice(2)).toEqual(['a2', 'a1']));
    expect(maxInFlight).toBeLessThanOrEqual(2);

    await act(async () => {
      gates.get('a2')();
      gates.get('a1')();
    });
    await vi.waitFor(() => {
      for (let no = 1; no <= 10; no++) {
        expect(host.textContent).toContain(`reply-${no}`);
      }
    });
  } finally {
    await act(async () => root.unmount());
    client.clear();
  }
});

test('evicting old cursors cannot stall history loading', async () => {
  const { client, host, root } = streamView();

  const sync = getAttemptRawSyncController(client);
  // Pre-fill the real 10,000-entry cursor tracker to capacity so every hydrated turn triggers LRU eviction past capacity.
  for (let bg = 1; bg <= 10_000; bg++) {
    sync.seedFromTimeline(`bg-evict-${bg}`, [{ seq: bg }], true, 10, true);
  }

  const total = 24;
  const attempts = Array.from({ length: total }, (_, idx) => {
    const no = idx + 1;
    return streamAttempt({
      attemptId: `evict-a${no}`, taskId: 'tsk-evict', attemptNo: no, promptText: `p-${no}`,
      startedAt: no * 100, finishedAt: no * 100 + 50,
    });
  });

  const recentAttemptRaw = {};
  const attemptRawComplete = {};
  for (let no = total - 5; no <= total; no++) {
    const aid = `evict-a${no}`;
    recentAttemptRaw[aid] = [
      streamMessage({
        seq: no * 10, eventId: `ev-evict-${no}`, taskId: 'tsk-evict', attemptId: aid, projectId: 'orbit',
        payload: { text: `prose-${no};` }, createdAt: no * 100 + 10,
      }),
    ];
    attemptRawComplete[aid] = true;
  }

  vi.spyOn(api, 'listAllTasks').mockResolvedValue([]);
  vi.spyOn(api, 'listApprovals').mockResolvedValue([]);

  let inFlight = 0;
  let maxInFlight = 0;
  vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (aid) => {
    inFlight++;
    if (inFlight > maxInFlight) maxInFlight = inFlight;
    // Simulate cursor-map eviction on already-hydrated mounted turns while their React Query data remains cached.
    if (aid === 'evict-a10') {
      sync.reset('evict-a20');
      sync.reset('evict-a19');
      sync.reset('evict-a18');
    }
    await Promise.resolve();
    inFlight--;
    const no = Number(aid.replace('evict-a', ''));
    return {
      events: [
        streamMessage({
          seq: no * 10, eventId: `ev-evict-${no}`, taskId: 'tsk-evict', attemptId: aid, projectId: 'orbit',
          payload: { text: `prose-${no};` }, createdAt: no * 100 + 10,
        }),
      ],
    };
  });

  vi.spyOn(api, 'getTaskTimeline').mockResolvedValue(streamTimeline({
    snapshotSeq: 9000,
    task: makeTask({
      taskId: 'tsk-evict', projectId: 'orbit', title: 'Cursor Eviction', goal: 'p-1',
      requiredCapability: 'code', createdAt: 100, updatedAt: 90000,
    }),
    attempts, recentAttemptRaw, attemptRawComplete,
  }));

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(History, { taskId: 'tsk-evict' })));
    });
    await vi.waitFor(() => {
      expect(host.textContent).toContain('prose-1;');
      expect(host.textContent).toContain('prose-24;');
      expect(host.textContent).not.toContain('载入过程…');
    });
    expect(host.textContent).toContain('prose-20;');
    expect(sync.hasState('bg-evict-1')).toBe(false);
    expect(sync.hasState('evict-a20')).toBe(false);
    expect(maxInFlight).toBeLessThanOrEqual(2);
  } finally {
    await act(async () => root.unmount());
    client.clear();
  }
});

test('refreshing a timeline retains the loaded tail beyond 500 events', async () => {
  const { client, host, root } = streamView();

  const attempts = Array.from({ length: 10 }, (_, idx) => {
    const no = idx + 1;
    return streamAttempt({
      attemptId: `tr-a${no}`, taskId: 'tsk-trunc', attemptNo: no, promptText: `tp-${no}`,
      startedAt: no * 1000, finishedAt: no * 1000 + 500,
    });
  });

  const makePrefix500 = (aid, baseSeq) =>
    Array.from({ length: 500 }, (_, i) => streamMessage({
      seq: baseSeq + i + 1, eventId: `${aid}-e-${i + 1}`, taskId: 'tsk-trunc', attemptId: aid,
      projectId: 'orbit', payload: { text: i === 0 ? `head-${aid} ` : '' },
    }));

  const recentAttemptRaw = {};
  const attemptRawComplete = {};
  for (let no = 5; no <= 8; no++) {
    const aid = `tr-a${no}`;
    recentAttemptRaw[aid] = [
      streamMessage({
        seq: no * 1000, eventId: `${aid}-e1`, taskId: 'tsk-trunc', attemptId: aid, projectId: 'orbit',
        payload: { text: `ok-${aid}` },
      }),
    ];
    attemptRawComplete[aid] = true;
  }
  // Two tail turns (tr-a9, tr-a10) each exceed 500 frames (complete = false)
  recentAttemptRaw['tr-a9'] = makePrefix500('tr-a9', 9000);
  attemptRawComplete['tr-a9'] = false;
  recentAttemptRaw['tr-a10'] = makePrefix500('tr-a10', 10000);
  attemptRawComplete['tr-a10'] = false;

  const tlPayload = streamTimeline({
    snapshotSeq: 20000,
    task: makeTask({
      taskId: 'tsk-trunc', projectId: 'orbit', title: 'Truncated Tail', goal: 'tp-1',
      requiredCapability: 'code', createdAt: 500, updatedAt: 11000,
    }),
    attempts, recentAttemptRaw, attemptRawComplete,
  });

  const getRaw = vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (aid, afterSeq) => {
    if (aid === 'tr-a9' && afterSeq === 9500) {
      return {
        events: [streamMessage({
          seq: 9501, eventId: 'tr-a9-tail', taskId: 'tsk-trunc', attemptId: aid, projectId: 'orbit',
          payload: { text: 'tail-tr-a9' },
        })],
      };
    }
    if (aid === 'tr-a10' && afterSeq === 10500) {
      return {
        events: [streamMessage({
          seq: 10501, eventId: 'tr-a10-tail', taskId: 'tsk-trunc', attemptId: aid, projectId: 'orbit',
          payload: { text: 'tail-tr-a10' },
        })],
      };
    }
    return {
      events: [streamMessage({
        seq: Number(aid.replace('tr-a', '')) * 10, eventId: `${aid}-hist`, taskId: 'tsk-trunc',
        attemptId: aid, projectId: 'orbit', payload: { text: `hist-${aid}` }, createdAt: 100,
      })],
    };
  });

  vi.spyOn(api, 'getTaskTimeline').mockResolvedValue(tlPayload);

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(History, { taskId: 'tsk-trunc' })));
    });
    await vi.waitFor(() => {
      expect(host.textContent).toContain('tail-tr-a9');
      expect(host.textContent).toContain('tail-tr-a10');
      expect(host.textContent).toContain('hist-tr-a1');
    });

    const sync = getAttemptRawSyncController(client);
    expect(sync.isCaughtUp('tr-a9')).toBe(true);
    expect(sync.isCaughtUp('tr-a10')).toBe(true);

    // Simulate timeline refresh re-seeding the truncated 500-frame prefixes: caughtUp MUST remain true!
    getRaw.mockClear();
    await act(async () => {
      seedTimelineAttemptRaw(client, { ...tlPayload, snapshotSeq: 20050 });
    });
    expect(sync.isCaughtUp('tr-a9')).toBe(true);
    expect(sync.isCaughtUp('tr-a10')).toBe(true);
    expect(getRaw).not.toHaveBeenCalled();

    // Unmount and remount -> still zero redundant /raw refetches!
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, null));
    });
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(History, { taskId: 'tsk-trunc' })));
    });
    await vi.waitFor(() => expect(host.textContent).toContain('tail-tr-a10'));
    expect(getRaw).not.toHaveBeenCalled();
  } finally {
    await act(async () => root.unmount());
    client.clear();
  }
});

test('reconnect keeps cached prose visible and limits concurrent history requests', async () => {
  const { client, host, root } = streamView();

  const count = 16;
  const attempts = Array.from({ length: count }, (_, idx) => {
    const no = idx + 1;
    return streamAttempt({
      attemptId: `rc-a${no}`, taskId: 'tsk-rc', attemptNo: no, promptText: `rc-p-${no}`,
      startedAt: no * 100, finishedAt: no * 100 + 50,
    });
  });

  // Pre-seed all 16 turns as previously hydrated in cache, then simulate WS reconnect catchup invalidation.
  const sync = getAttemptRawSyncController(client);
  for (let no = 1; no <= count; no++) {
    const aid = `rc-a${no}`;
    const evs = [
      streamMessage({
        seq: no * 10, eventId: `rc-ev-${no}`, taskId: 'tsk-rc', attemptId: aid, projectId: 'orbit',
        payload: { text: `cached-prose-${no};` }, createdAt: no * 100 + 10,
      }),
    ];
    client.setQueryData(['attempt-raw', aid], evs);
    sync.seedFromTimeline(aid, evs, true, 500, true);
  }
  for (let no = 1; no <= count; no++) {
    scheduleAttemptRawCatchup(client, `rc-a${no}`, 800);
  }

  let inFlight = 0;
  let maxInFlight = 0;
  const gates = [];
  const getRaw = vi.spyOn(api, 'getAttemptRaw').mockImplementation(() => {
    inFlight++;
    if (inFlight > maxInFlight) maxInFlight = inFlight;
    const deferred = Promise.withResolvers();
    gates.push(() => {
      inFlight--;
      deferred.resolve({ events: [] });
    });
    return deferred.promise;
  });

  const tl = streamTimeline({
    snapshotSeq: 500,
    task: makeTask({
      taskId: 'tsk-rc', projectId: 'orbit', title: 'Reconnect Session', goal: 'rc-p-1',
      requiredCapability: 'code', createdAt: 100, updatedAt: 5000,
    }),
    attempts,
  });

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-rc', tl })));
    });

    // Cached prose for all 16 turns stays immediately visible with ZERO loading spinners,
    // while stale background catchup refetches strictly obey HISTORICAL_RAW_CONCURRENCY = 2!
    for (let no = 1; no <= count; no++) {
      expect(host.textContent).toContain(`cached-prose-${no};`);
    }
    expect(host.textContent).not.toContain('载入过程…');
    expect(inFlight).toBe(2);
    expect(maxInFlight).toBe(2);

    while (gates.length > 0) {
      const batch = gates.splice(0, gates.length);
      await act(async () => {
        for (const release of batch) release();
      });
    }
    await vi.waitFor(() => {
      for (let no = 1; no <= count; no++) {
        expect(sync.isCaughtUp(`rc-a${no}`)).toBe(true);
      }
    });
    expect(getRaw).toHaveBeenCalledTimes(count);
    expect(maxInFlight).toBeLessThanOrEqual(2);
  } finally {
    await act(async () => root.unmount());
    client.clear();
  }
});

test('failed history waits for an explicit retry', async () => {
  const { client, host, root } = streamView();
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([]);
  vi.spyOn(api, 'listApprovals').mockResolvedValue([]);

  const attempts = [1, 2, 3].map((no) => streamAttempt({
    attemptId: `err-a${no}`, taskId: 'tsk-err', attemptNo: no, promptText: `ep-${no}`,
    startedAt: no * 100, finishedAt: no * 100 + 50,
  }));

  let failA2 = true;
  const calls = [];
  vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (aid) => {
    calls.push(aid);
    if (aid === 'err-a2' && failA2) {
      throw new Error('transient 502');
    }
    return {
      events: [
        streamMessage({
          seq: Number(aid.replace('err-a', '')) * 10, eventId: `${aid}-ev`, taskId: 'tsk-err',
          attemptId: aid, projectId: 'orbit', payload: { text: `ok-${aid};` }, createdAt: 100,
        }),
      ],
    };
  });

  const tl = streamTimeline({
    snapshotSeq: 100,
    task: makeTask({
      taskId: 'tsk-err', projectId: 'orbit', title: 'Error Settle', goal: 'ep-1',
      requiredCapability: 'code', createdAt: 100, updatedAt: 500,
    }),
    attempts,
  });

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-err', tl })));
    });
    await vi.waitFor(() => {
      expect(host.textContent).toContain('ok-err-a3;');
      expect(host.textContent).toContain('ok-err-a1;');
      expect(host.textContent).not.toContain('载入过程…');
    });
    await act(async () => {
      await new Promise((r) => setTimeout(r, 40));
    });
    // err-a2 failed exactly ONCE (no infinite disable -> markNeedsCatchup retry loop!) and did not block err-a1.
    expect(calls.filter((x) => x === 'err-a2')).toHaveLength(1);

    // Explicit WS reconnect catchup signal retries err-a2 and recovers its prose.
    failA2 = false;
    await act(async () => {
      scheduleAttemptRawCatchup(client, 'err-a2', 120);
    });
    await vi.waitFor(() => expect(host.textContent).toContain('ok-err-a2;'));
    expect(calls.filter((x) => x === 'err-a2')).toHaveLength(2);
  } finally {
    await act(async () => root.unmount());
    client.clear();
  }
});

test('reconnect retries interrupted history and preserves the incomplete tail across remounts', async () => {
  const { client, host, root } = streamView({ retry: 1, retryDelay: 5 });
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([]);
  vi.spyOn(api, 'listApprovals').mockResolvedValue([]);

  const attempts = [1, 2, 3, 4].map((no) => streamAttempt({
    attemptId: `rg-a${no}`, taskId: 'tsk-rg', attemptNo: no, promptText: `rgp-${no}`,
    startedAt: no * 100, finishedAt: no * 100 + 50,
  }));

  const prefix500 = Array.from({ length: 500 }, (_, i) => streamMessage({
    seq: 4000 + i + 1, eventId: `rg4-${i + 1}`, taskId: 'tsk-rg', attemptId: 'rg-a4',
    projectId: 'orbit', payload: { text: i === 0 ? 'PREFIX_500 ' : '' },
  }));

  const tl = streamTimeline({
    snapshotSeq: 5000,
    task: makeTask({
      taskId: 'tsk-rg', projectId: 'orbit', title: 'Retry Gen Race', goal: 'rgp-1',
      requiredCapability: 'code', createdAt: 100, updatedAt: 900,
    }),
    attempts, recentAttemptRaw: { 'rg-a4': prefix500 }, attemptRawComplete: { 'rg-a4': false },
  });

  seedTimelineAttemptRaw(client, tl);

  let allowA3Recovery = false;
  let allowA4Tail = false;
  const a3Gates = [];
  vi.spyOn(api, 'getAttemptRaw').mockImplementation((aid, afterSeq) => {
    if (aid === 'rg-a4' && afterSeq === 4500) {
      if (!allowA4Tail) return Promise.reject(new Error('tail 503'));
      return Promise.resolve({
        events: [streamMessage({
          seq: 4501, eventId: 'rg4-501', taskId: 'tsk-rg', attemptId: aid, projectId: 'orbit',
          payload: { text: 'TAIL_501_OK;' },
        })],
      });
    }
    if (aid === 'rg-a3') {
      if (allowA3Recovery) {
        return Promise.resolve({
          events: [streamMessage({
            seq: 30, eventId: 'rg3-1', taskId: 'tsk-rg', attemptId: aid, projectId: 'orbit',
            payload: { text: 'RECOVERED_A3;' },
          })],
        });
      }
      const d = Promise.withResolvers();
      a3Gates.push(d);
      return d.promise;
    }
    return Promise.resolve({
      events: [streamMessage({
        seq: Number(aid.replace('rg-a', '')) * 10, eventId: `${aid}-1`, taskId: 'tsk-rg', attemptId: aid,
        projectId: 'orbit', payload: { text: `OK_${aid};` }, createdAt: 10,
      })],
    });
  });

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-rg', tl })));
    });

    // Wait for rg-a3 initial attempt and rg-a4's retry failure
    await vi.waitFor(() => {
      expect(a3Gates.length).toBe(1);
      expect(host.textContent).toContain('PREFIX_500');
      expect(host.textContent).toContain('后续内容未完整载入：tail 503');
    });

    // Reject rg-a3 attempt #0 -> wait for retry #1 to start
    await act(async () => {
      a3Gates[0].reject(new Error('a3 fail 1'));
    });
    await vi.waitFor(() => expect(a3Gates.length).toBe(2));

    // Simulate WS reconnect catchup advancing catchupGen WHILE retry #1 is in flight, then reject retry #1!
    allowA3Recovery = true;
    await act(async () => {
      scheduleAttemptRawCatchup(client, 'rg-a3', 5100);
      a3Gates[1].reject(new Error('a3 fail 2'));
    });

    // rg-a3 must run a fresh pass for the new catchupGen (recovering RECOVERED_A3;), and older turns rg-a2 & rg-a1 must NOT stall!
    await vi.waitFor(() => {
      expect(host.textContent).toContain('RECOVERED_A3;');
      expect(host.textContent).toContain('OK_rg-a2;');
      expect(host.textContent).toContain('OK_rg-a1;');
    });

    // Re-seeding the timeline prefix AND unmounting/remounting MUST NOT clear rg-a4's failed continuation state!
    await act(async () => {
      seedTimelineAttemptRaw(client, { ...tl, snapshotSeq: 5050 });
      root.render(h(QueryClientProvider, { client }, null));
    });
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(SessionConversation, { taskId: 'tsk-rg', tl })));
    });
    expect(host.textContent).toContain('后续内容未完整载入：tail 503');

    // Click the inline "重试载入" button on rg-a4 to recover the missing >500-frame tail prose!
    allowA4Tail = true;
    const retryBtn = [...host.querySelectorAll('button')].find((b) => b.textContent.includes('重试载入'));
    expect(retryBtn).toBeDefined();
    await act(async () => {
      retryBtn.click();
    });
    await vi.waitFor(() => {
      expect(host.textContent).toContain('TAIL_501_OK;');
      expect(host.textContent).not.toContain('后续内容未完整载入');
    });
  } finally {
    await act(async () => root.unmount());
    client.clear();
  }
});

test('split views share two history slots while live updates bypass the queue', async () => {
  const { client, host, root } = streamView();
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([]);
  vi.spyOn(api, 'listApprovals').mockResolvedValue([]);

  const buildTl = (prefix, liveTail = false) => {
    const attempts = Array.from({ length: 10 }, (_, idx) => {
      const no = idx + 1;
      const isLive = liveTail && no === 10;
      return streamAttempt({
        attemptId: `${prefix}-a${no}`, taskId: `tsk-${prefix}`, attemptNo: no,
        promptText: `${prefix}-p${no}`, state: isLive ? 'running' : 'succeeded', startedAt: no * 100,
        finishedAt: isLive ? undefined : no * 100 + 50,
      });
    });
    const recentAttemptRaw = {};
    const attemptRawComplete = {};
    for (let no = 5; no <= (liveTail ? 9 : 10); no++) {
      const aid = `${prefix}-a${no}`;
      recentAttemptRaw[aid] = [streamMessage({
        seq: no * 10, eventId: `${aid}-e`, taskId: `tsk-${prefix}`, attemptId: aid, projectId: 'orbit',
        payload: { text: `${aid}-ok;` }, createdAt: 10,
      })];
      attemptRawComplete[aid] = true;
    }
    return streamTimeline({
      snapshotSeq: 900,
      task: makeTask({
        taskId: `tsk-${prefix}`, projectId: 'orbit', title: prefix, goal: 'g', requiredCapability: 'code',
        state: liveTail ? 'running' : 'done', activeAttemptId: liveTail ? `${prefix}-a10` : undefined,
        createdAt: 100, updatedAt: 500,
      }),
      attempts, recentAttemptRaw, attemptRawComplete,
    });
  };

  const parentTl = buildTl('par', false);
  const childTl = buildTl('chi', true);
  const dropTl = buildTl('drp', false);
  seedTimelineAttemptRaw(client, parentTl);
  seedTimelineAttemptRaw(client, childTl);
  seedTimelineAttemptRaw(client, dropTl);

  let inFlightHistorical = 0;
  let maxInFlightHistorical = 0;
  const gates = [];
  const calledIds = [];
  let liveResolved = false;

  vi.spyOn(api, 'getAttemptRaw').mockImplementation((aid) => {
    calledIds.push(aid);
    if (aid === 'chi-a10') {
      liveResolved = true;
      return Promise.resolve({
        events: [streamMessage({
          seq: 910, eventId: 'chi-live', taskId: 'tsk-chi', attemptId: aid, projectId: 'orbit',
          payload: { text: 'LIVE_BYPASS_OK;' },
        })],
      });
    }
    inFlightHistorical++;
    if (inFlightHistorical > maxInFlightHistorical) maxInFlightHistorical = inFlightHistorical;
    const d = Promise.withResolvers();
    gates.push(() => {
      inFlightHistorical--;
      d.resolve({
        events: [streamMessage({
          seq: 1, eventId: `${aid}-e`, taskId: 'tsk-par', attemptId: aid, projectId: 'orbit',
          payload: { text: `${aid}-ok;` },
        })],
      });
    });
    return d.promise;
  });

  try {
    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client },
          h(SessionConversation, { key: 'par', taskId: 'tsk-par', tl: parentTl }),
          h(SessionConversation, { key: 'chi', taskId: 'tsk-chi', tl: childTl, inDrawer: true }),
          h(SessionConversation, { key: 'drp', taskId: 'tsk-drp', tl: dropTl, inDrawer: true }),
        ),
      );
    });

    // Live turn chi-a10 bypassed the historical semaphore immediately while historical concurrency stayed <= 2 across ALL conversations!
    await vi.waitFor(() => {
      expect(liveResolved).toBe(true);
      expect(host.textContent).toContain('LIVE_BYPASS_OK;');
      expect(inFlightHistorical).toBe(2);
    });
    expect(maxInFlightHistorical).toBeLessThanOrEqual(2);

    // Unmount tsk-drp while its historical turns (drp-a4, drp-a3) are waiting in the semaphore queue:
    // none of drp-a* should fire network /raw calls when slots free up!
    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client },
          h(SessionConversation, { key: 'par', taskId: 'tsk-par', tl: parentTl }),
          h(SessionConversation, { key: 'chi', taskId: 'tsk-chi', tl: childTl, inDrawer: true }),
        ),
      );
    });

    while (gates.length > 0) {
      const release = gates.shift();
      await act(async () => {
        release();
      });
      await act(async () => {
        await new Promise((r) => setTimeout(r, 0));
      });
      expect(maxInFlightHistorical).toBeLessThanOrEqual(2);
    }

    await vi.waitFor(() => {
      expect(host.textContent).toContain('par-a1-ok;');
      expect(host.textContent).toContain('chi-a1-ok;');
    });
    expect(calledIds.filter((id) => id.startsWith('drp-'))).toEqual([]);
    expect(maxInFlightHistorical).toBeLessThanOrEqual(2);
  } finally {
    await act(async () => root.unmount());
    client.clear();
    attemptWatchRegistry.forget('chi-a10');
  }
});

test('cursor eviction prefers settled attempts over incomplete attempts', () => {
  const tinySync = createAttemptRawSyncController({ maxTrackedAttempts: 2 });
  tinySync.markNeedsCatchup('incomplete-1', 50);
  tinySync.seedFromTimeline('settled-1', [{ seq: 10 }], true, 50, true);
  tinySync.markNeedsCatchup('incomplete-2', 50);
  expect(tinySync.hasState('incomplete-1')).toBe(true);
  expect(tinySync.hasState('incomplete-2')).toBe(true);
  expect(tinySync.hasState('settled-1')).toBe(false);
});

test('hydrateAttemptRawUntilEvent paginates raw events cleanly while preserving live tail frames', async () => {
  const { client, root } = streamView();
  try {
    client.setQueryData(['attempt-raw', 'att_long'], [
      streamMessage({
        seq: 999,
        eventId: 'evt_ws_live_tail',
        taskId: 'tsk_2',
        attemptId: 'att_long',
        projectId: 'orbit',
        payload: { text: '实时尾帧' },
        createdAt: 999000,
      }),
    ]);

    vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (_aid, afterSeq, limit) => {
      if (afterSeq === 0) {
        const page1 = Array.from({ length: limit }, (_, idx) => ({
          seq: idx + 1,
          eventId: `evt_p1_${idx + 1}`,
          streamId: 'task:tsk_2',
          projectId: 'orbit',
          taskId: 'tsk_2',
          attemptId: 'att_long',
          actorKind: 'agent',
          actorId: 'agy',
          kind: 'acp.thought_batch',
          visibility: 'raw_acp',
          payload: { text: '.' },
          createdAt: 1000 + idx,
        }));
        return { events: page1 };
      }
      return {
        events: [
          streamMessage({
            seq: 501,
            eventId: 'evt_target_501',
            taskId: 'tsk_2',
            attemptId: 'att_long',
            projectId: 'orbit',
            payload: { text: '第 501 帧命中目标锚点' },
            createdAt: 501000,
          }),
        ],
      };
    });

    const hit = await hydrateAttemptRawUntilEvent(client, 'att_long', 'evt_target_501', { live: true });
    expect(hit?.eventId).toBe('evt_target_501');
    const mergedCache = client.getQueryData(['attempt-raw', 'att_long']);
    expect(mergedCache.some((e) => e.eventId === 'evt_ws_live_tail')).toBe(true);
    expect(mergedCache.some((e) => e.eventId === 'evt_target_501')).toBe(true);
  } finally {
    await act(async () => root.unmount());
    client.clear();
  }
});

test('Turn updates savedProse fallback when tl.events arrives after initial running mount or editOf', async () => {
  const { client, host, root } = streamView();
  const baseTask = makeTask({ taskId: 'tsk-prose', projectId: 'orbit', title: 'Prose fallback' });
  const runningAttempt = streamAttempt({
    attemptId: 'att-prose-1',
    taskId: 'tsk-prose',
    attemptNo: 1,
    state: 'running',
    promptText: 'Summarize',
    startedAt: 1000,
  });
  const finishedAttempt = { ...runningAttempt, state: 'succeeded', finishedAt: 2000 };
  const renderTurn = (tl, attempt) =>
    root.render(
      h(
        QueryClientProvider,
        { client },
        h(Turn, { tl, attempt, index: 0, total: 1, rawEnabled: false, displayOnly: true }),
      ),
    );

  try {
    // 1. Mount while running with empty tl.events (old useState froze [] forever).
    await act(async () => {
      renderTurn(
        streamTimeline({ task: baseTask, attempts: [runningAttempt], events: [] }),
        runningAttempt,
      );
    });

    // 2. Attempt finishes and tl.events delivers the saved prose batch (with attempt-raw absent/evicted).
    const firstMsg = streamMessage({
      seq: 10,
      eventId: 'evt-p1',
      taskId: 'tsk-prose',
      attemptId: 'att-prose-1',
      projectId: 'orbit',
      payload: { source: 'bus_say', text: '初始结论' },
      createdAt: 1500,
    });
    await act(async () => {
      renderTurn(
        streamTimeline({ task: baseTask, attempts: [finishedAttempt], events: [firstMsg] }),
        finishedAttempt,
      );
    });
    expect(host.textContent).toContain('初始结论');

    // 3. Subsequent editOf event updates savedProse reactively without flashing blank.
    const editedMsg = streamMessage({
      seq: 11,
      eventId: 'evt-p1-edit',
      taskId: 'tsk-prose',
      attemptId: 'att-prose-1',
      projectId: 'orbit',
      payload: { source: 'bus_say', editOf: 'evt-p1', text: '修订后结论' },
      createdAt: 1800,
    });
    await act(async () => {
      renderTurn(
        streamTimeline({ task: baseTask, attempts: [finishedAttempt], events: [firstMsg, editedMsg] }),
        finishedAttempt,
      );
    });
    expect(host.textContent).toContain('修订后结论');
  } finally {
    await act(async () => root.unmount());
    client.clear();
  }
});
