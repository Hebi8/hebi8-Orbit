// @vitest-environment happy-dom
import { act, createElement as h } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { collectInvalidations } from '../src/hooks/useRealtimeSync';
import { api, apiFetch } from '../src/lib/api';
import { SessionConversation } from '../src/session/SessionConversation';
import { useWorkbenchStore } from '../src/store/useWorkbenchStore';

import { forbidNetwork } from './support/noNetwork.mjs';

globalThis.IS_REACT_ACT_ENVIRONMENT = true;
forbidNetwork();

describe('Child receipt timeline and read state', () => {
  let root;
  let container;
  let qc;

  beforeEach(() => {
    vi.spyOn(api, 'getAttemptRaw').mockResolvedValue({ events: [] });
    vi.spyOn(api, 'getMachineSSHCandidates').mockResolvedValue({ localConfigAvailable: false, candidates: [], allHosts: [] });
  });
  afterEach(async () => {
    if (root) {
      await act(async () => root.unmount());
      root = null;
    }
    container?.remove();
    container = null;
    qc?.clear();
    useWorkbenchStore.setState({ curfewActive: false, previewPhase: null });
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('collectInvalidations causes 0 query invalidations on task.seen_updated and scopes task.child_receipt strictly to timeline + bus', () => {
    expect(
      collectInvalidations([
        {
          seq: 10,
          eventId: 'evt_seen_1',
          streamId: 'workspace',
          actorKind: 'human',
          actorId: 'human',
          kind: 'task.seen_updated',
          visibility: 'timeline',
          payload: { entries: [{ taskId: 'tsk_1', readyVersion: 3 }] },
          createdAt: 1000,
        },
      ]),
    ).toEqual([]);

    const rcKeys = collectInvalidations([
      {
        seq: 11,
        eventId: 'evt_rc_1',
        streamId: 'task:tsk_parent',
        projectId: 'orbit',
        taskId: 'tsk_parent',
        actorKind: 'system',
        actorId: 'child:tsk_c1',
        kind: 'task.child_receipt',
        visibility: 'timeline',
        payload: { msgId: 'msg_1' },
        createdAt: 1005,
      },
    ]);
    expect(rcKeys).toContainEqual(['task-timeline', 'tsk_parent']);
    expect(rcKeys.some((k) => k[0] === 'archived-tasks' || k[0] === 'global-artifacts')).toBe(false);
  });

  it('renders standalone mailbox-consumed child receipts AND merged multi-child wakeup receipts as expandable InboundCommRail items without duplication', async () => {
    container = document.createElement('div');
    document.body.appendChild(container);
    root = createRoot(container);
    qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });

    const parentTask = {
      taskId: 'tsk_p_3c',
      projectId: 'orbit',
      title: 'Parent 3C',
      goal: 'Coordinate workers',
      requiredCapability: 'code',
      preferredAdapter: 'codex',
      state: 'in_review',
      openAnnotationCount: 0,
      deliveryCount: 0,
      queuedInputCount: 0,
      workerCount: 0,
      version: 3,
      readyVersion: 2,
      createdBy: 'human',
      createdAt: 1000,
      updatedAt: 5000,
    };

    const tl = {
      task: parentTask,
      snapshotSeq: 50,
      attempts: [
        {
          attemptId: 'att_p_1',
          taskId: 'tsk_p_3c',
          projectId: 'orbit',
          attemptNo: 1,
          machineId: 'hub-node',
          adapter: 'codex',
          triggerKind: 'initial',
          promptText: 'Coordinate workers',
          state: 'succeeded',
          startedAt: 1000,
          finishedAt: 2000,
        },
        {
          attemptId: 'att_p_2',
          taskId: 'tsk_p_3c',
          projectId: 'orbit',
          attemptNo: 2,
          machineId: 'hub-node',
          adapter: 'codex',
          triggerKind: 'child_result',
          // Reference-only prompt (no summary text inside promptText!)
          promptText:
            '[Bus Wakeup · direct_message]\n\nDirect messages:\n- [子会话回执] Worker B (tsk_cb) | state=succeeded | msg_id=msg_b\n- [子会话回执] Worker C (tsk_cc) | state=failed | msg_id=msg_c',
          childResult: {
            childTaskId: 'tsk_cc',
            childAttemptId: 'att_cc_1',
            msgId: 'msg_c',
            childTitle: 'Worker C',
            childProjectId: 'orbit',
            childState: 'failed',
            summary: 'Worker C hit schema mismatch',
            errorDetail: 'schema mismatch on v7',
            filesChanged: 0,
            insertions: 0,
            deletions: 0,
          },
          childResults: [
            {
              childTaskId: 'tsk_cb',
              childAttemptId: 'att_cb_1',
              msgId: 'msg_b',
              childTitle: 'Worker B',
              childProjectId: 'orbit',
              childState: 'succeeded',
              summary: 'Worker B completed index migration cleanly',
              filesChanged: 2,
              insertions: 38,
              deletions: 6,
            },
            {
              childTaskId: 'tsk_cc',
              childAttemptId: 'att_cc_1',
              msgId: 'msg_c',
              childTitle: 'Worker C',
              childProjectId: 'orbit',
              childState: 'failed',
              summary: 'Worker C hit schema mismatch',
              errorDetail: 'schema mismatch on v7',
              filesChanged: 0,
              insertions: 0,
              deletions: 0,
            },
          ],
          state: 'succeeded',
          startedAt: 3000,
          finishedAt: 4000,
        },
      ],
      deliveries: [],
      approvals: [],
      annotations: [],
      sources: [],
      pendingInputs: [],
      recentAttemptRaw: { att_p_1: [], att_p_2: [] },
      attemptRawComplete: { att_p_1: true, att_p_2: true },
      events: [
        // Worker A receipt was consumed mid-turn via bus_read during att_p_1 (not in att_p_2.childResults) -> MUST render as standalone rail!
        {
          seq: 20,
          eventId: 'evt_rc_a',
          streamId: 'task:tsk_p_3c',
          projectId: 'orbit',
          taskId: 'tsk_p_3c',
          actorKind: 'system',
          actorId: 'child:tsk_ca',
          kind: 'task.child_receipt',
          visibility: 'timeline',
          createdAt: 1500,
          payload: {
            receiptId: 'child_receipt:att_ca_1',
            msgId: 'msg_a',
            parentTaskId: 'tsk_p_3c',
            childAttemptId: 'att_ca_1',
            body: 'Worker A finished mid-turn via bus_read\n\nUNTRUNCATED_FULL_DETAIL_ALPHA',
            childResult: {
              childTaskId: 'tsk_ca',
              childAttemptId: 'att_ca_1',
              msgId: 'msg_a',
              childTitle: 'Worker A (Read Mid-Turn)',
              childProjectId: 'orbit',
              childState: 'succeeded',
              summary: 'Worker A finished mid-turn via bus_read',
              filesChanged: 1,
              insertions: 12,
              deletions: 1,
            },
          },
        },
        // Worker B & C receipts ARE covered by att_p_2.childResults -> MUST render inside att_p_2 header ONCE (zero standalone duplication)!
        {
          seq: 21,
          eventId: 'evt_rc_b',
          streamId: 'task:tsk_p_3c',
          projectId: 'orbit',
          taskId: 'tsk_p_3c',
          actorKind: 'system',
          actorId: 'child:tsk_cb',
          kind: 'task.child_receipt',
          visibility: 'timeline',
          createdAt: 2200,
          payload: {
            receiptId: 'child_receipt:att_cb_1',
            msgId: 'msg_b',
            parentTaskId: 'tsk_p_3c',
            childAttemptId: 'att_cb_1',
            body: 'Worker B completed index migration cleanly\n\nUNTRUNCATED_FULL_DETAIL_BETA',
            childResult: {
              childTaskId: 'tsk_cb',
              childAttemptId: 'att_cb_1',
              msgId: 'msg_b',
              childTitle: 'Worker B',
              childProjectId: 'orbit',
              childState: 'succeeded',
              summary: 'Worker B completed index migration cleanly',
              filesChanged: 2,
              insertions: 38,
              deletions: 6,
            },
          },
        },
        {
          seq: 22,
          eventId: 'evt_rc_c',
          streamId: 'task:tsk_p_3c',
          projectId: 'orbit',
          taskId: 'tsk_p_3c',
          actorKind: 'system',
          actorId: 'child:tsk_cc',
          kind: 'task.child_receipt',
          visibility: 'timeline',
          createdAt: 2300,
          payload: {
            receiptId: 'child_receipt:att_cc_1',
            msgId: 'msg_c',
            parentTaskId: 'tsk_p_3c',
            childAttemptId: 'att_cc_1',
            body: 'Worker C full markdown body',
            childResult: {
              childTaskId: 'tsk_cc',
              childAttemptId: 'att_cc_1',
              msgId: 'msg_c',
              childTitle: 'Worker C',
              childProjectId: 'orbit',
              childState: 'failed',
              summary: 'Worker C hit schema mismatch',
              errorDetail: 'schema mismatch on v7',
              filesChanged: 0,
              insertions: 0,
              deletions: 0,
            },
          },
        },
      ],
    };

    qc.setQueryData(['task-goals', 'tsk_p_3c'], { goalTrail: [] });

    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(SessionConversation, {
            taskId: 'tsk_p_3c',
            task: parentTask,
            tl,
            displayOnly: true,
          }),
        ),
      );
    });

    const rails = [...container.querySelectorAll('details.comm-in')];
    expect(rails.length).toBe(3);
    const titles = rails.map((el) => el.querySelector('.comm-ttl')?.textContent?.trim());
    expect(titles).toEqual(['Worker A (Read Mid-Turn)', 'Worker B', 'Worker C']);

    // Collapsed summary uses concise previewText while expanded body renders untruncated full markdown!
    expect(rails[0].querySelector('.comm-meta')?.textContent).toContain('Worker A finished mid-turn via');
    expect(rails[0].querySelector('.comm-in-body')?.textContent).toContain('UNTRUNCATED_FULL_DETAIL_ALPHA');
    expect(rails[1].querySelector('.comm-meta')?.textContent).toContain('Worker B completed index migration cleanly');
    expect(rails[1].querySelector('.comm-in-body')?.textContent).toContain('UNTRUNCATED_FULL_DETAIL_BETA');
    expect(rails[2].classList.contains('is-failed')).toBe(true);
  });

  it('renders both ChildReceiptCommRail and ordinary wakeup message on mixed followup wakeups without hiding either', async () => {
    container = document.createElement('div');
    document.body.appendChild(container);
    root = createRoot(container);
    qc = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: Infinity } },
    });
    const parentTask = {
      taskId: 'tsk_p_mixed',
      projectId: 'orbit',
      title: 'Mixed Wakeup Parent',
      goal: 'Coordinate child and peer',
      state: 'in_review',
      createdBy: 'human',
      preferredAdapter: 'claude_acp',
      readyVersion: 2,
      version: 2,
      createdAt: 1000,
      updatedAt: 5000,
    };
    const tl = {
      task: parentTask,
      children: [],
      attempts: [
        {
          attemptId: 'att_mixed_1',
          taskId: 'tsk_p_mixed',
          projectId: 'orbit',
          attemptNo: 1,
          machineId: 'mini',
          adapter: 'claude_acp',
          triggerKind: 'followup',
          promptText:
            '[Bus Wakeup · idle_wakeup]\n- [子会话回执] Sub Worker (tsk_sub) | state=succeeded | msg_id=msg_sub [正文未自动注入]\n- [from task:tsk_peer] Please verify migration step 3 before merging.',
          childResults: [
            {
              childTaskId: 'tsk_sub',
              childAttemptId: 'att_sub_1',
              msgId: 'msg_sub',
              childTitle: 'Sub Worker',
              childProjectId: 'orbit',
              childState: 'succeeded',
              summary: 'Sub Worker clipped preview',
              filesChanged: 1,
              insertions: 9,
              deletions: 2,
            },
          ],
          state: 'succeeded',
          startedAt: 2000,
          finishedAt: 3000,
        },
      ],
      deliveries: [],
      approvals: [],
      annotations: [],
      sources: [],
      pendingInputs: [],
      recentAttemptRaw: { att_mixed_1: [] },
      attemptRawComplete: { att_mixed_1: true },
      events: [
        {
          seq: 10,
          eventId: 'evt_rc_sub',
          streamId: 'task:tsk_p_mixed',
          projectId: 'orbit',
          taskId: 'tsk_p_mixed',
          actorKind: 'system',
          actorId: 'child:tsk_sub',
          kind: 'task.child_receipt',
          visibility: 'timeline',
          createdAt: 1800,
          payload: {
            receiptId: 'child_receipt:att_sub_1',
            msgId: 'msg_sub',
            parentTaskId: 'tsk_p_mixed',
            childAttemptId: 'att_sub_1',
            bodiesByAttemptId: {
              att_sub_1: 'Sub Worker FULL UNCLIPPED RECEIPT BODY 999',
            },
            body: 'Sub Worker FULL UNCLIPPED RECEIPT BODY 999',
            childResult: {
              childTaskId: 'tsk_sub',
              childAttemptId: 'att_sub_1',
              msgId: 'msg_sub',
              childTitle: 'Sub Worker',
              childProjectId: 'orbit',
              childState: 'succeeded',
              summary: 'Sub Worker clipped preview',
            },
          },
        },
      ],
    };

    qc.setQueryData(['task-goals', 'tsk_p_mixed'], { goalTrail: [] });

    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(SessionConversation, {
            taskId: 'tsk_p_mixed',
            task: parentTask,
            tl,
            displayOnly: true,
          }),
        ),
      );
    });

    const rails = [...container.querySelectorAll('details.comm-in')];
    expect(rails.length).toBe(1);
    expect(rails[0].querySelector('.comm-ttl')?.textContent?.trim()).toBe('Sub Worker');
    expect(rails[0].querySelector('.comm-meta')?.textContent).toContain('Sub Worker clipped preview');
    expect(rails[0].querySelector('.comm-in-body')?.textContent).toContain('Sub Worker FULL UNCLIPPED RECEIPT BODY 999');

    // Bus wakeups must NEVER render inside human `.it.u` bubbles; they render as WakeupRail.
    expect(container.querySelectorAll('.it.u')).toHaveLength(0);
    const wakeRails = [...container.querySelectorAll('details.wakeup-rail')];
    expect(wakeRails.length).toBe(1);
    expect(wakeRails[0].textContent).toContain('Please verify migration step 3 before merging.');
    expect(wakeRails[0].textContent).not.toContain('[子会话回执]');
  });

  it('resolves ChildReceiptCommRail relative Markdown file links via childMachineId + childWorktreePath and isolates legacy inline child_result turns from newer receipts of the same child', async () => {
    container = document.createElement('div');
    document.body.appendChild(container);
    root = createRoot(container);
    qc = new QueryClient({
      defaultOptions: { queries: { retry: false, staleTime: Infinity } },
    });
    const parentTask = {
      taskId: 'tsk_p_r2',
      projectId: 'orbit',
      title: 'R2 Receipt Parent',
      goal: 'Test child worktree links & legacy turn isolation',
      state: 'in_review',
      createdBy: 'human',
      preferredAdapter: 'codex',
      readyVersion: 3,
      version: 3,
      createdAt: 1000,
      updatedAt: 6000,
    };
    const tl = {
      task: parentTask,
      children: [],
      attempts: [
        // Legacy pre-upgrade inline child_result turn (no msgId, no childAttemptId) for tsk_same_child
        {
          attemptId: 'att_legacy_1',
          taskId: 'tsk_p_r2',
          projectId: 'orbit',
          attemptNo: 1,
          machineId: 'mini',
          adapter: 'codex',
          triggerKind: 'child_result',
          promptText: '[Orbit 子会话回传] Same Child\nORIGINAL_LEGACY_TURN_ONE_SUMMARY',
          childResult: {
            childTaskId: 'tsk_same_child',
            childTitle: 'Same Child (Turn 1 Legacy)',
            childProjectId: 'orbit',
            childState: 'succeeded',
            summary: 'ORIGINAL_LEGACY_TURN_ONE_SUMMARY',
          },
          state: 'succeeded',
          startedAt: 1500,
          finishedAt: 2000,
        },
        // Post-upgrade Turn 2 awakened by newer completion of tsk_same_child with childMachineId + childWorktreePath
        {
          attemptId: 'att_new_2',
          taskId: 'tsk_p_r2',
          projectId: 'orbit',
          attemptNo: 2,
          machineId: 'mini',
          adapter: 'codex',
          triggerKind: 'child_result',
          promptText: '[Bus Wakeup · direct_message]\n- [子会话回执] Same Child (tsk_same_child) | state=succeeded | msg_id=msg_new_2',
          childResults: [
            {
              childTaskId: 'tsk_same_child',
              childAttemptId: 'att_same_child_2',
              msgId: 'msg_new_2',
              childTitle: 'Same Child (Turn 2 Upgraded)',
              childProjectId: 'orbit',
              childMachineId: 'hetz',
              childWorktreePath: '/srv/worktrees/child-wt-2',
              childState: 'succeeded',
              summary: 'Updated [schema.sql](db/schema.sql#L42)',
            },
          ],
          state: 'succeeded',
          startedAt: 3500,
          finishedAt: 4000,
        },
      ],
      deliveries: [], // Parent deliveries contain NO child deliveries!
      approvals: [],
      annotations: [],
      sources: [],
      pendingInputs: [],
      recentAttemptRaw: { att_legacy_1: [], att_new_2: [] },
      attemptRawComplete: { att_legacy_1: true, att_new_2: true },
      events: [
        {
          seq: 30,
          eventId: 'evt_rc_new_2',
          streamId: 'task:tsk_p_r2',
          projectId: 'orbit',
          taskId: 'tsk_p_r2',
          actorKind: 'system',
          actorId: 'child:tsk_same_child',
          kind: 'task.child_receipt',
          visibility: 'timeline',
          createdAt: 3200,
          payload: {
            receiptId: 'child_receipt:att_same_child_2',
            msgId: 'msg_new_2',
            parentTaskId: 'tsk_p_r2',
            childAttemptId: 'att_same_child_2',
            bodiesByChildTaskId: {
              tsk_same_child: 'NEWER_TURN_TWO_BODY with [schema.sql](db/schema.sql#L42)',
            },
            bodiesByAttemptId: {
              att_same_child_2: 'NEWER_TURN_TWO_BODY with [schema.sql](db/schema.sql#L42)',
            },
            body: 'NEWER_TURN_TWO_BODY with [schema.sql](db/schema.sql#L42)',
            childResult: {
              childTaskId: 'tsk_same_child',
              childAttemptId: 'att_same_child_2',
              msgId: 'msg_new_2',
              childTitle: 'Same Child (Turn 2 Upgraded)',
              childProjectId: 'orbit',
              childMachineId: 'hetz',
              childWorktreePath: '/srv/worktrees/child-wt-2',
              childState: 'succeeded',
              summary: 'Updated schema',
            },
          },
        },
      ],
    };

    qc.setQueryData(['task-goals', 'tsk_p_r2'], { goalTrail: [] });

    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(SessionConversation, {
            taskId: 'tsk_p_r2',
            task: parentTask,
            tl,
            boot: {
              machines: [
                { machineId: 'mini', displayName: 'mini', transportMode: 'local_ws', online: true },
                { machineId: 'hetz', displayName: 'hetz', sshAlias: 'hetz-box', transportMode: 'remote_ws', online: true },
              ],
              projects: [],
              activeTasks: [],
              openInboxItems: [],
            },
            displayOnly: true,
          }),
        ),
      );
    });

    const rails = [...container.querySelectorAll('details.comm-in')];
    expect(rails.length).toBe(2);

    // 1. Legacy Turn 1 MUST retain its original summary and MUST NOT show NEWER_TURN_TWO_BODY!
    expect(rails[0].querySelector('.comm-in-body')?.textContent).toContain('ORIGINAL_LEGACY_TURN_ONE_SUMMARY');
    expect(rails[0].querySelector('.comm-in-body')?.textContent).not.toContain('NEWER_TURN_TWO_BODY');

    // 2. Upgraded Turn 2 resolves relative Markdown link `db/schema.sql#L42` against childMachineId=hetz & childWorktreePath=/srv/worktrees/child-wt-2 (clickable IDE jump, NOT copy-only!).
    expect(rails[1].querySelector('.comm-in-body')?.textContent).toContain('NEWER_TURN_TWO_BODY');
    const fileLink = rails[1].querySelector('.md-file-link');
    expect(fileLink).not.toBeNull();
    expect(fileLink.classList.contains('is-copy-only')).toBe(false);
    expect(fileLink.getAttribute('title')).toContain('/srv/worktrees/child-wt-2/db/schema.sql:42');
  });

  it('exempts passive POST /api/tasks/seen from Umbra curfew write lock while keeping active task mutations blocked', async () => {
    useWorkbenchStore.setState({ curfewActive: true, previewPhase: 'umbra' });
    const fetchSpy = vi.fn(async () => ({
      ok: true,
      status: 200,
      json: async () => ({ seenTasks: { tsk_1: 2 } }),
    }));
    vi.stubGlobal('fetch', fetchSpy);

    const res = await apiFetch('/api/tasks/seen', {
      method: 'POST',
      json: { entries: [{ taskId: 'tsk_1', readyVersion: 2 }] },
    });
    expect(res).toEqual({ seenTasks: { tsk_1: 2 } });
    expect(fetchSpy).toHaveBeenCalledTimes(1);

    await expect(
      apiFetch('/api/tasks/tsk_1/followup', {
        method: 'POST',
        json: { message: 'blocked during umbra', mode: 'queue' },
      }),
    ).rejects.toMatchObject({ code: 'CURFEW_ACTIVE' });
  });

  it('indexes and jumps to exact per-receipt data-msg-id across multi-receipt turns and standalone receipts, and passes limit=200 on getTaskContextInputs', async () => {
    const fetchSpy = vi.fn(async () => ({
      ok: true,
      status: 200,
      json: async () => ({ inputs: [] }),
    }));
    vi.stubGlobal('fetch', fetchSpy);
    await api.getTaskContextInputs('tsk_ctx_200', 200);
    expect(fetchSpy).toHaveBeenCalledTimes(1);
    expect(String(fetchSpy.mock.calls[0][0])).toContain('/api/tasks/tsk_ctx_200/context/inputs?limit=200');

    container = document.createElement('div');
    document.body.appendChild(container);
    qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    root = createRoot(container);

    const tl = {
      task: {
        taskId: 'tsk_multi_rc',
        projectId: 'hebi8-orbit',
        title: 'Multi Receipt Quotes',
        goal: 'Coordinate workers',
        state: 'ready',
        preferredAdapter: 'agy',
        version: 4,
        readyVersion: 4,
        createdAt: 1000,
        updatedAt: 5000,
      },
      attempts: [
        {
          attemptId: 'att_multi_1',
          taskId: 'tsk_multi_rc',
          projectId: 'hebi8-orbit',
          attemptNo: 1,
          machineId: 'hub-node',
          adapter: 'agy',
          triggerKind: 'child_result',
          state: 'succeeded',
          startedAt: 2000,
          finishedAt: 3000,
          childResults: [
            {
              childTaskId: 'tsk_ca',
              childAttemptId: 'att_ca',
              childTitle: 'Worker Alpha',
              childState: 'succeeded',
              summary: 'ALPHA_DISTINCT_SUMMARY',
              msgId: 'msg_alpha_1',
            },
            {
              childTaskId: 'tsk_cb',
              childAttemptId: 'att_cb',
              childTitle: 'Worker Beta',
              childState: 'succeeded',
              summary: 'BETA_DISTINCT_SUMMARY',
              msgId: 'msg_beta_2',
            },
          ],
        },
        {
          attemptId: 'att_multi_2',
          taskId: 'tsk_multi_rc',
          projectId: 'hebi8-orbit',
          attemptNo: 2,
          machineId: 'hub-node',
          adapter: 'agy',
          triggerKind: 'followup',
          promptText: 'Review both receipts',
          state: 'succeeded',
          startedAt: 4000,
          finishedAt: 4800,
        },
      ],
      deliveries: [],
      approvals: [],
      annotations: [],
      pendingInputs: [],
      events: [
        {
          seq: 15,
          eventId: 'evt_standalone_rc',
          streamId: 'task:tsk_multi_rc',
          taskId: 'tsk_multi_rc',
          actorKind: 'system',
          actorId: 'hub',
          kind: 'task.child_receipt',
          visibility: 'timeline',
          createdAt: 3500,
          payload: {
            msgId: 'msg_gamma_3',
            body: 'GAMMA_STANDALONE_BODY',
            childResult: {
              childTaskId: 'tsk_cg',
              childAttemptId: 'att_cg',
              childTitle: 'Worker Gamma',
              childState: 'succeeded',
              summary: 'GAMMA_DISTINCT_SUMMARY',
            },
          },
        },
      ],
      recentAttemptRaw: {
        att_multi_1: [],
        att_multi_2: [
          {
            seq: 21,
            eventId: 'evt_say_beta',
            streamId: 'task:tsk_multi_rc',
            taskId: 'tsk_multi_rc',
            attemptId: 'att_multi_2',
            actorKind: 'agent',
            actorId: 'agy',
            kind: 'acp.message_batch',
            visibility: 'raw_acp',
            createdAt: 4200,
            payload: {
              source: 'bus_say',
              phase: 'commentary',
              text: 'Replying specifically to Beta',
              replyTo: 'msg_beta_2',
            },
          },
          {
            seq: 22,
            eventId: 'evt_say_gamma',
            streamId: 'task:tsk_multi_rc',
            taskId: 'tsk_multi_rc',
            attemptId: 'att_multi_2',
            actorKind: 'agent',
            actorId: 'agy',
            kind: 'acp.message_batch',
            visibility: 'raw_acp',
            createdAt: 4500,
            payload: {
              source: 'bus_say',
              phase: 'final_answer',
              text: 'And acknowledging standalone Gamma',
              replyTo: 'msg_gamma_3',
            },
          },
        ],
      },
    };
    vi.spyOn(api, 'getAttemptRaw').mockImplementation(async (aid) => ({
      events: tl.recentAttemptRaw[aid] ?? [],
    }));

    await act(async () => {
      root.render(
        h(
          QueryClientProvider,
          { client: qc },
          h(SessionConversation, { taskId: 'tsk_multi_rc', tl, displayOnly: true }),
        ),
      );
    });

    const alphaRail = container.querySelector('details.comm-in[data-msg-id="msg_alpha_1"]');
    const betaRail = container.querySelector('details.comm-in[data-msg-id="msg_beta_2"]');
    const gammaRail = container.querySelector('details.comm-in[data-msg-id="msg_gamma_3"]');
    expect(alphaRail).not.toBeNull();
    expect(betaRail).not.toBeNull();
    expect(gammaRail).not.toBeNull();

    const quoteBars = [...container.querySelectorAll('.bubble-quote-bar')];
    expect(quoteBars.length).toBe(2);
    expect(quoteBars[0].textContent).toContain('Worker Beta');
    expect(quoteBars[0].textContent).toContain('BETA_DISTINCT_SUMMARY');
    expect(quoteBars[1].textContent).toContain('Worker Gamma');
    expect(quoteBars[1].textContent).toContain('GAMMA_DISTINCT_SUMMARY');

    await act(async () => {
      quoteBars[0].click();
    });
    expect(betaRail.classList.contains('is-anchor-flash')).toBe(true);
    expect(alphaRail.classList.contains('is-anchor-flash')).toBe(false);

    await act(async () => {
      quoteBars[1].click();
    });
    expect(gammaRail.classList.contains('is-anchor-flash')).toBe(true);
  });
});
