// @vitest-environment happy-dom
import { createElement as h, act } from 'react';
import { QueryClientProvider } from '@tanstack/react-query';
import { api } from '../src/lib/api';
import { PAPage } from '../src/pages/PAPage';
import { makeTask } from './support/sessionFixtures.ts';
import { streamView, streamTimeline, streamAttempt, streamMessage } from './support/attemptStream.mjs';

function hebi8Boot(overrides) {
  return {
    projects: [{
      projectId: '_pa', displayName: 'Hebi8', repoIdentity: '_pa', defaultBranch: 'master',
      mirrorBarePath: '', defaultCapability: 'primary-dev', defaultAdapter: 'agy', ideScheme: 'cursor',
      anchors: {}, activeTaskCount: 0, blockedTaskCount: 0, archived: false, updatedAt: 1000,
    }],
    machines: [], openInboxItems: [], activeTasks: [], paThreads: [],
    paState: { paId: 'default', lastReadEventSeq: 0, focusPointers: [], updatedAt: 1000 },
    ...overrides,
  };
}

test('Hebi8 renders the known main task while main-session discovery is pending', async () => {
  const { client, host, root } = streamView();
  const mainDeferred = Promise.withResolvers();

  const getMain = vi.spyOn(api, 'getHebi8Main').mockReturnValue(mainDeferred.promise);
  const getTimeline = vi.spyOn(api, 'getTaskTimeline').mockResolvedValue(streamTimeline({
    snapshotSeq: 50,
    task: makeTask({ taskId: 'tsk-pa-main', projectId: '_pa', title: 'Hebi8', goal: '', updatedAt: 2000 }),
    attempts: [
      streamAttempt({
        attemptId: 'pa-a1', taskId: 'tsk-pa-main', projectId: '_pa', attemptNo: 1,
        triggerKind: 'followup', promptText: '今日待办', startedAt: 1500, finishedAt: 1800,
      }),
    ],
    recentAttemptRaw: {
      'pa-a1': [
        streamMessage({
          seq: 12, eventId: 'ev-pa-1', taskId: 'tsk-pa-main', attemptId: 'pa-a1', projectId: '_pa',
          payload: { text: '首屏直出主对话正文' }, createdAt: 1600,
        }),
      ],
    },
    attemptRawComplete: { 'pa-a1': true },
  }));
  const getRaw = vi.spyOn(api, 'getAttemptRaw').mockResolvedValue({ events: [] });
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([]);

  const boot = hebi8Boot({
    hebi8MainTaskId: 'tsk-pa-main',
    machines: [{
      machineId: 'hub-node', displayName: 'hub-node', transportMode: 'local_ws',
      status: 'online', capabilities: ['primary-dev'], resources: {}, updatedAt: 1000,
    }],
    snapshotSeq: 50,
  });

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(PAPage, { boot })));
    });
    // Both requests fire concurrently; timeline renders full prose even BEFORE getHebi8Main resolves!
    expect(getMain).toHaveBeenCalledTimes(1);
    expect(getTimeline).toHaveBeenCalledWith('tsk-pa-main', { inlineRecentRaw: true });
    await vi.waitFor(() => expect(host.textContent).toContain('首屏直出主对话正文'));
    expect(getRaw).not.toHaveBeenCalled();

    mainDeferred.resolve({
      task: { taskId: 'tsk-pa-main', projectId: '_pa' },
      nodes: [],
      pins: [],
      lineSummary: { totalNodes: 0, segmentCount: 0, foldCount: 0, pinnedCount: 0, maxLevel: 0 },
      pendingTurnsSinceLastFold: 1,
      pendingCharsSinceLastFold: 20,
      updatedTopLevelTaskCount: 0,
    });
    await act(async () => { await mainDeferred.promise; });
  } finally {
    await act(async () => root.unmount());
    client.clear();
  }
});

test('Hebi8 shows a startup error if it cannot resolve the main task', async () => {
  const { client, host, root } = streamView();

  vi.spyOn(api, 'getHebi8Main').mockRejectedValue(new Error('SQLITE_BUSY'));
  const getTimeline = vi.spyOn(api, 'getTaskTimeline');
  vi.spyOn(api, 'listAllTasks').mockResolvedValue([]);

  const freshBoot = hebi8Boot({ snapshotSeq: 1 });

  try {
    await act(async () => {
      root.render(h(QueryClientProvider, { client }, h(PAPage, { boot: freshBoot })));
    });
    await vi.waitFor(() => {
      expect(host.textContent).toContain('载入 Hebi8 主对话失败：');
      expect(host.textContent).toContain('SQLITE_BUSY');
    }, { timeout: 2500 });
    expect(getTimeline).not.toHaveBeenCalled();
  } finally {
    await act(async () => root.unmount());
    client.clear();
  }
});
