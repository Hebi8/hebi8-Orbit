import assert from 'node:assert/strict';
import test from 'node:test';
import {
  classifyFilePreviewKind,
  resolveWorkspaceRootForFile,
  shouldDefaultPreviewInOrbit,
} from '../src/lib/fileLinks.ts';
import { buildFileIDEJump } from '../src/lib/ide.ts';
import {
  CODEX_OTHER_OPTION_VALUE,
  buildElicitationContent,
  createInitialElicitationDraft,
  parseElicitationPayload,
  summarizeElicitationAnswer,
  validateElicitationDraft,
} from '../src/lib/elicitation.ts';

test('file links classify preview defaults and attach workspace root + remoteAuthority', () => {
  assert.equal(shouldDefaultPreviewInOrbit('/home/orbit/repo/docs/spec.md'), true);
  assert.equal(shouldDefaultPreviewInOrbit('/home/orbit/repo/shot.png'), true);
  assert.equal(shouldDefaultPreviewInOrbit('/home/orbit/repo/src/main.ts'), false);
  assert.equal(classifyFilePreviewKind('/home/orbit/repo/Makefile'), 'code');

  const root = resolveWorkspaceRootForFile({
    filePath: '/home/orbit/repo/packages/web/App.tsx',
    projectRoots: ['/home/orbit/repo', '/home/orbit/repo/packages/web'],
  });
  assert.equal(root, '/home/orbit/repo/packages/web');

  const sshJump = buildFileIDEJump({
    scheme: 'cursor',
    path: '/home/orbit/repo/src/app.ts',
    line: 12,
    column: 4,
    workspaceRoot: '/home/orbit/repo',
    machineId: 'aux-node',
    localMachineId: 'hub-node',
    machines: [],
    recommendedSshHost: 'aux-node',
  });
  assert.equal(sshJump?.mode, 'ssh');
  assert.equal(sshJump?.remoteAuthority, 'ssh-remote+aux-node');
  assert.equal(sshJump?.workspaceRoot, '/home/orbit/repo');
  assert.equal(sshJump?.column, 4);
});

test('elicitation pairs user_note, validates required/other fields, and summarizes answers', () => {
  const payload = {
    message: 'Codex needs your input to continue.',
    fields: [
      {
        name: 'q1',
        type: 'string',
        title: 'Choose target',
        required: true,
        options: [
          { value: 'opt_a', label: 'Option A' },
          { value: CODEX_OTHER_OPTION_VALUE, label: CODEX_OTHER_OPTION_VALUE },
        ],
      },
      {
        name: 'q1_note',
        type: 'string',
        title: 'Note',
        required: false,
        codexMeta: { role: 'user_note', questionId: 'q1' },
      },
    ],
  };
  const parsed = parseElicitationPayload(payload);
  assert.equal(parsed.questions.length, 1);
  assert.equal(parsed.questions[0].noteField?.name, 'q1_note');

  const draft = createInitialElicitationDraft(parsed.questions);
  assert.equal(validateElicitationDraft(parsed.questions, draft).valid, false);

  draft.values.q1 = CODEX_OTHER_OPTION_VALUE;
  assert.equal(validateElicitationDraft(parsed.questions, draft).valid, false);

  draft.values.q1_note = 'Custom path';
  assert.equal(validateElicitationDraft(parsed.questions, draft).valid, true);
  assert.deepEqual(buildElicitationContent(parsed.questions, draft), {
    q1: CODEX_OTHER_OPTION_VALUE,
    q1_note: 'Custom path',
  });

  const summary = summarizeElicitationAnswer({
    approvalId: 'apr_1',
    projectId: 'p1',
    taskId: 't1',
    attemptId: 'a1',
    kind: 'acp_elicitation',
    actionName: 'Choose target',
    targetEnv: 'hub-node:session',
    inputSha: 'sha',
    payload,
    payloadSha256: 'psha',
    options: [],
    requestedBy: 'agent',
    state: 'consumed_allowed',
    elicitation: { action: 'accept', content: { q1: CODEX_OTHER_OPTION_VALUE, q1_note: 'Custom path' } },
    expiresAt: 1,
    createdAt: 1,
  });
  assert.equal(summary.statusLabel, '已回答');
  assert.equal(summary.summary, 'Custom path');
});
