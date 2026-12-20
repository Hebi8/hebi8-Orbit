// @vitest-environment happy-dom
import { act, createElement } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { describe, expect, it } from 'vitest';
import { Composer } from '../src/session/Composer';
import {
  dedupeSessionRolloverEvents,
  formatRolloverLabel,
  isSilentSessionRollover,
  RolloverDivider,
} from '../src/session/RolloverDivider';
import { matchingSlashCommands } from '../src/session/SlashCommandMenu';
import { makeTask } from './support/sessionFixtures.ts';
import { forbidNetwork } from './support/noNetwork.mjs';

forbidNetwork();

const makeEvent = (seq, createdAt, payload) => ({
  seq,
  eventId: `ev_${seq}`,
  streamId: 'task:tsk_1',
  projectId: '_scratch',
  taskId: 'tsk_1',
  actorKind: 'system',
  actorId: 'rollover',
  kind: 'session.rollover',
  visibility: 'timeline',
  payload,
  createdAt,
});

describe('RolloverDivider deduplication and formatting', () => {
  it('deduplicates events by runId keeping latest status, merged tokens, and earliest anchor', () => {
    const events = [
      makeEvent(1, 1000, { runId: 'rov_1', trigger: 'manual', status: 'sealing', generation: 2, usedBefore: 320000 }),
      makeEvent(2, 1100, { runId: 'rov_1', trigger: 'manual', status: 'sealed', generation: 2, usedBefore: 320000 }),
      makeEvent(3, 1500, { runId: 'rov_1', trigger: 'manual', status: 'switching', generation: 2 }),
      makeEvent(4, 1600, { runId: 'rov_1', trigger: 'manual', status: 'done', generation: 2, usedAfter: 18000 }),
      // Silent interrupted auto and recovery runs must be hidden
      makeEvent(5, 2000, { runId: 'rov_auto_int', trigger: 'auto', status: 'sealing', generation: 3 }),
      makeEvent(6, 2050, { runId: 'rov_auto_int', trigger: 'auto', status: 'interrupted', generation: 3 }),
      makeEvent(7, 2100, { runId: 'rov_rec_int', trigger: 'recovery', status: 'interrupted', generation: 3 }),
    ];

    const deduped = dedupeSessionRolloverEvents(events);
    expect(deduped).toHaveLength(1);
    expect(deduped[0]).toMatchObject({
      runId: 'rov_1',
      status: 'done',
      generation: 2,
      usedBefore: 320000,
      usedAfter: 18000,
      anchorCreatedAt: 1000,
    });
    expect(isSilentSessionRollover('auto', 'interrupted')).toBe(true);
    expect(isSilentSessionRollover('recovery', 'interrupted')).toBe(true);
    expect(isSilentSessionRollover('manual', 'interrupted')).toBe(false);
  });

  it('renders exact status labels for sealing, sealed, switching, done, and failed', async () => {
    const cases = [
      {
        item: { runId: 'r1', trigger: 'manual', status: 'sealing', generation: 2, anchorCreatedAt: 1, updatedAt: 1, lastSeq: 1 },
        expectedText: '正在整理会话交接上下文…',
      },
      {
        item: { runId: 'r2', trigger: 'manual', status: 'sealed', generation: 2, usedBefore: 320000, anchorCreatedAt: 2, updatedAt: 2, lastSeq: 2 },
        expectedText: '已准备好新会话节点（下条消息自动切换）',
        expectedMeta: '320K',
      },
      {
        item: { runId: 'r3', trigger: 'manual', status: 'switching', generation: 2, anchorCreatedAt: 3, updatedAt: 3, lastSeq: 3 },
        expectedText: '正在切换至第 2 代会话节点…',
      },
      {
        item: { runId: 'r4', trigger: 'manual', status: 'done', generation: 2, usedBefore: 320000, usedAfter: 18000, anchorCreatedAt: 4, updatedAt: 4, lastSeq: 4 },
        expectedText: '已切换新会话节点 · 第 2 代',
        expectedMeta: '320K → 18K',
      },
      {
        item: { runId: 'r5', trigger: 'manual', status: 'failed', generation: 2, anchorCreatedAt: 5, updatedAt: 5, lastSeq: 5 },
        expectedText: '会话节点切换失败（已回退）',
      },
    ];

    const host = document.createElement('div');
    document.body.appendChild(host);
    const root = createRoot(host);
    try {
      for (const tc of cases) {
        const formatted = formatRolloverLabel(tc.item);
        expect(formatted.text).toBe(tc.expectedText);
        if (tc.expectedMeta) {
          expect(formatted.meta).toBe(tc.expectedMeta);
        }
        await act(async () => root.render(createElement(RolloverDivider, { item: tc.item })));
        expect(host.textContent).toContain(tc.expectedText);
        if (tc.expectedMeta) {
          expect(host.textContent).toContain(tc.expectedMeta);
        }
      }
    } finally {
      await act(async () => root.unmount());
      host.remove();
    }
  });
});

describe('PA/Hebi8 hides /rollover slash command while ordinary sessions keep it', () => {
  const baseTask = makeTask({ taskId: 'tsk_pa_test', projectId: '_pa', title: 'Hebi8', goal: '' });

  it('filters /rollover out of matchingSlashCommands when hideRollover is true', () => {
    const acp = [{ name: 'compact', source: 'acp' }];
    expect(matchingSlashCommands('/', acp, { hideRollover: false }).map((c) => c.name)).toContain('rollover');
    expect(matchingSlashCommands('/', acp, { hideRollover: true }).map((c) => c.name)).not.toContain('rollover');
  });

  it('hides /rollover in Composer menu for _pa sessions and shows it for ordinary sessions', async () => {
    const qc = new QueryClient();
    const host = document.createElement('div');
    document.body.appendChild(host);
    const root = createRoot(host);
    const renderFor = (projectId) =>
      createElement(
        QueryClientProvider,
        { client: qc },
        createElement(Composer, {
          task: { ...baseTask, taskId: `tsk_${projectId}`, projectId },
          members: [],
          editing: null,
          onEditDone: () => {},
          commands: [{ name: 'compact', description: 'Compact', source: 'acp' }],
          commandsAdapter: 'agy',
        }),
      );
    try {
      // PA/Hebi8 session -> /rollover hidden
      await act(async () => root.render(renderFor('_pa')));
      let ta = host.querySelector('textarea');
      await act(async () => {
        const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set;
        setter.call(ta, '/');
        ta.dispatchEvent(new Event('input', { bubbles: true }));
      });
      let names = [...host.querySelectorAll('.slash-command-name')].map((el) => el.textContent);
      expect(names).toContain('/compact');
      expect(names).not.toContain('/rollover');

      // Ordinary session -> /rollover shown
      await act(async () => root.render(renderFor('_scratch')));
      ta = host.querySelector('textarea');
      await act(async () => {
        const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set;
        setter.call(ta, '/');
        ta.dispatchEvent(new Event('input', { bubbles: true }));
      });
      names = [...host.querySelectorAll('.slash-command-name')].map((el) => el.textContent);
      expect(names).toContain('/rollover');

      // ssh_deploy session -> /rollover hidden
      await act(async () =>
        root.render(
          createElement(
            QueryClientProvider,
            { client: qc },
            createElement(Composer, {
              task: { ...baseTask, taskId: 'tsk_deploy', projectId: 'demo', preferredAdapter: 'ssh_deploy' },
              members: [],
              editing: null,
              onEditDone: () => {},
              commands: [{ name: 'compact', description: 'Compact', source: 'acp' }],
              commandsAdapter: 'ssh_deploy',
            }),
          ),
        ),
      );
      ta = host.querySelector('textarea');
      await act(async () => {
        const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set;
        setter.call(ta, '/');
        ta.dispatchEvent(new Event('input', { bubbles: true }));
      });
      names = [...host.querySelectorAll('.slash-command-name')].map((el) => el.textContent);
      expect(names).not.toContain('/rollover');

      // Standalone New Thread composer -> /rollover hidden
      await act(async () =>
        root.render(
          createElement(
            QueryClientProvider,
            { client: qc },
            createElement(Composer, {
              standalone: true,
              value: '/',
              onChange: () => {},
              onSubmit: () => {},
              canSend: false,
              refIds: [],
              onRefIdsChange: () => {},
              projects: [],
              machines: [],
              availableAdapters: ['agy'],
              effectiveAdapter: 'agy',
              onAdapterChange: () => {},
              activeProbe: {
                adapter: 'agy',
                state: 'ready',
                enabled: true,
                commands: [{ name: 'compact', description: 'Compact', source: 'acp' }],
              },
              effectiveModel: '',
              modelChoices: [],
              onModelChange: () => {},
              effectiveEffort: '',
              effortChoices: [],
              onEffortChange: () => {},
              effectiveMode: 'default',
              modeChoices: [],
              onModeChange: () => {},
              indicatorMode: 'quota',
            }),
          ),
        ),
      );
      names = [...host.querySelectorAll('.slash-command-name')].map((el) => el.textContent);
      expect(names).toContain('/compact');
      expect(names).not.toContain('/rollover');
    } finally {
      await act(async () => root.unmount());
      host.remove();
    }
  });
});

it('expands a rollover summary and shows at most six tags', async () => {
  const item = {
    runId: 'manual-fold', trigger: 'manual', status: 'done', generation: 2,
    title: '完成协议与存储换代', tags: ['Orbit', 'orbit', 'ADE', 'Writing', 'T5', 'T6', 'T7', 'T8'],
    summary: '保留活跃目标并切换到第 2 代实例。', usedBefore: 160_000, usedAfter: 12_000,
    anchorCreatedAt: 1000, updatedAt: 2000, lastSeq: 5,
  };
  const host = document.createElement('div');
  const root = createRoot(host);
  try {
    await act(async () => root.render(createElement(RolloverDivider, { item })));
    const divider = host.querySelector('.rollover-label.is-clickable');
    expect(divider).toBeTruthy();
    await act(async () => divider.click());
    expect(host.textContent).toContain(item.summary);
    expect(host.querySelectorAll('.rollover-detail .h8-tag')).toHaveLength(6);
  } finally {
    await act(async () => root.unmount());
  }
});
