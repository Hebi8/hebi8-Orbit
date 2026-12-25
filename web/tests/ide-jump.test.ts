import assert from 'node:assert/strict';
import test from 'node:test';
import type { ChildTaskView, DeliveryView, MachineView, ProjectView } from '../src/generated/protocol.ts';
import {
  IDE_OPTIONS,
  buildFileIDEJump,
  buildProjectIDEJump,
  orderedIdeOptions,
  resolveBoardMessageFileContext,
  resolveClientLocalMachineId,
  resolveSessionFileContext,
} from '../src/lib/ide.ts';

import { makeChild } from './support/sessionFixtures.ts';

test('buildFileIDEJump generates local and Remote-SSH URIs for Cursor, VS Code, Antigravity, and Zed with exact SSH alias precedence', () => {
  const machines: MachineView[] = [
    {
      machineId: 'mac-node',
      displayName: 'Mac Node',
      transportMode: 'remote_ws',
      status: 'online',
      capabilities: ['primary-dev'],
      resources: {},
      updatedAt: 1000,
    },
    {
      machineId: 'hub-node',
      displayName: 'Hub Node',
      transportMode: 'local_ws',
      sshAlias: 'hub-ssh',
      tailscaleHost: 'hub-node.example.ts.net',
      status: 'online',
      capabilities: ['primary-dev'],
      resources: {},
      updatedAt: 1000,
    },
    {
      machineId: 'aux-node',
      displayName: 'Aux Node',
      transportMode: 'remote_ws',
      sshAlias: 'AuxBox',
      tailscaleHost: 'aux-node.example.ts.net',
      status: 'online',
      capabilities: ['gpu'],
      resources: {},
      updatedAt: 1000,
    },
  ];

  // 1. Local file URIs across all 4 IDEs (including line:col and CJK/space encoding)
  for (const scheme of ['cursor', 'vscode', 'antigravity', 'zed'] as const) {
    const j = buildFileIDEJump({
      scheme,
      path: '/Users/orbit/now.md',
      line: 105,
      machineId: 'mac-node',
      localMachineId: 'mac-node',
      machines,
    });
    assert.ok(j);
    assert.equal(j.mode, 'local');
    assert.equal(j.uri, `${scheme}://file/Users/orbit/now.md:105`);
    assert.equal(j.line, 105);
  }
  const cjkLocal = buildFileIDEJump({
    scheme: 'cursor',
    path: '/Users/orbit/文档/my notes.md',
    line: 8,
    column: 4,
    machineId: 'mac-node',
    localMachineId: 'mac-node',
    machines,
  });
  assert.equal(cjkLocal?.uri, 'cursor://file/Users/orbit/%E6%96%87%E6%A1%A3/my%20notes.md:8:4');

  // 2. Remote SSH URIs across all 4 IDEs (lowercase host vs uppercase host hex-encoding)
  const remoteCursor = buildFileIDEJump({
    scheme: 'cursor',
    path: '/home/orbit/repo/web/src/App.tsx',
    line: 10,
    machineId: 'hub-node',
    localMachineId: 'mac-node',
    machines,
    customSshHost: '',
  });
  assert.equal(remoteCursor?.mode, 'ssh');
  assert.equal(remoteCursor?.sshHost, 'hub-ssh');
  assert.equal(remoteCursor?.sshSource, 'machine');
  assert.equal(remoteCursor?.uri, 'cursor://vscode-remote/ssh-remote+hub-ssh/home/orbit/repo/web/src/App.tsx:10');

  const remoteVscode = buildFileIDEJump({
    scheme: 'vscode',
    path: '/home/orbit/repo/web/src/App.tsx',
    line: 10,
    machineId: 'hub-node',
    localMachineId: 'mac-node',
    machines,
    customSshHost: '',
  });
  assert.equal(remoteVscode?.uri, 'vscode://vscode-remote/ssh-remote+hub-ssh/home/orbit/repo/web/src/App.tsx:10');

  const remoteAgy = buildFileIDEJump({
    scheme: 'antigravity',
    path: '/home/orbit/repo/web/src/App.tsx',
    line: 10,
    machineId: 'hub-node',
    localMachineId: 'mac-node',
    machines,
    customSshHost: '',
  });
  assert.equal(remoteAgy?.uri, 'antigravity://vscode-remote/ssh-remote+hub-ssh/home/orbit/repo/web/src/App.tsx:10');

  const remoteZed = buildFileIDEJump({
    scheme: 'zed',
    path: '/home/orbit/repo/web/src/App.tsx',
    line: 10,
    machineId: 'hub-node',
    localMachineId: 'mac-node',
    machines,
    customSshHost: '',
  });
  assert.equal(remoteZed?.uri, 'zed://ssh/hub-ssh/home/orbit/repo/web/src/App.tsx:10');

  // Uppercase SSH alias (`AuxBox`) MUST hex-encode JSON {"hostName":"AuxBox"} for VS Code-family IDEs, plain for Zed
  const expectedHex = Buffer.from(JSON.stringify({ hostName: 'AuxBox' }), 'utf8').toString('hex');
  const upperCursor = buildFileIDEJump({
    scheme: 'cursor',
    path: '/home/orbit/repo/main.go',
    line: 42,
    machineId: 'aux-node',
    localMachineId: 'mac-node',
    machines,
    customSshHost: '',
  });
  assert.equal(upperCursor?.uri, `cursor://vscode-remote/ssh-remote+${expectedHex}/home/orbit/repo/main.go:42`);

  const upperZed = buildFileIDEJump({
    scheme: 'zed',
    path: '/home/orbit/repo/main.go',
    line: 42,
    machineId: 'aux-node',
    localMachineId: 'mac-node',
    machines,
    customSshHost: '',
  });
  assert.equal(upperZed?.uri, 'zed://ssh/AuxBox/home/orbit/repo/main.go:42');

  // 3. SSH alias priority: customSshHost > recommendedSshHost > machine.sshAlias > tailscaleHost > machineId
  const customWins = buildFileIDEJump({
    scheme: 'cursor',
    path: '/home/orbit/a.go',
    machineId: 'hub-node',
    localMachineId: 'mac-node',
    machines,
    recommendedSshHost: 'from-ssh-config',
    customSshHost: 'my-custom-alias',
  });
  assert.equal(customWins?.sshHost, 'my-custom-alias');
  assert.equal(customWins?.sshSource, 'custom');

  const recWins = buildFileIDEJump({
    scheme: 'cursor',
    path: '/home/orbit/a.go',
    machineId: 'hub-node',
    localMachineId: 'mac-node',
    machines,
    recommendedSshHost: 'from-ssh-config',
    customSshHost: '',
  });
  assert.equal(recWins?.sshHost, 'from-ssh-config');
  assert.equal(recWins?.sshSource, 'ssh_config');

  // 4. Relative and ~/ paths return null (MdFileLink falls back to clipboard copy + toast)
  assert.equal(
    buildFileIDEJump({ scheme: 'cursor', path: 'web/src/App.tsx', machineId: 'hub-node', localMachineId: 'mac-node', machines }),
    null,
  );
  assert.equal(
    buildFileIDEJump({ scheme: 'cursor', path: '~/notes/now.md', machineId: 'mac-node', localMachineId: 'mac-node', machines }),
    null,
  );

  // 5. resolveSessionFileContext respects attempt > delivery > project anchor precedence
  const project: ProjectView = {
    projectId: 'proj-1',
    displayName: 'Demo',
    repoIdentity: 'git:demo',
    defaultBranch: 'main',
    mirrorBarePath: '/home/orbit/mirrors/demo.git',
    defaultCapability: 'primary-dev',
    defaultAdapter: 'agy',
    ideScheme: 'zed',
    anchors: { 'primary-dev': { machine: 'hub-node', repoPath: '/home/orbit/demo' } },
    activeTaskCount: 1,
    blockedTaskCount: 0,
    archived: false,
    updatedAt: 1000,
  };
  const delivery: DeliveryView = {
    deliveryId: 'dlv_1',
    projectId: 'proj-1',
    taskId: 'tsk_1',
    attemptId: 'att_1',
    sourceMachineId: 'aux-node',
    repoIdentity: 'git:demo',
    baseSha: 'aaa',
    headSha: 'bbb',
    gitRef: 'refs/heads/main',
    kind: 'code_diff',
    summary: 'diff',
    manifest: { filesChanged: 1, insertions: 2, deletions: 0, worktreePath: '/home/orbit/wt/dlv' },
    ryugiSyncState: 'none',
    lateArrival: false,
    pinned: false,
    createdAt: 1000,
    openAnnotations: 0,
  };
  assert.deepEqual(
    resolveSessionFileContext({
      attempt: { machineId: 'mac-node', worktreePath: '/Users/orbit/wt/att', outputDeliveryId: 'dlv_1' },
      deliveries: [delivery],
      project,
      machines,
    }),
    { machineId: 'mac-node', worktreePath: '/Users/orbit/wt/att', ideScheme: 'zed' },
  );
  assert.deepEqual(
    resolveSessionFileContext({
      task: { requiredCapability: 'primary-dev', latestDeliveryId: 'dlv_1' },
      deliveries: [delivery],
      project,
      machines,
    }),
    { machineId: 'aux-node', worktreePath: '/home/orbit/wt/dlv', ideScheme: 'zed' },
  );
  assert.deepEqual(
    resolveSessionFileContext({
      task: { requiredCapability: 'primary-dev' },
      deliveries: [],
      project,
      machines,
    }),
    { machineId: 'hub-node', worktreePath: '/home/orbit/demo', ideScheme: 'zed' },
  );
  // Cross-machine guard: an attempt on mac-node without its own worktreePath MUST NOT borrow aux-node's or hub-node's path
  assert.deepEqual(
    resolveSessionFileContext({
      attempt: { machineId: 'mac-node' },
      deliveries: [delivery],
      project,
      machines,
    }),
    { machineId: 'mac-node', worktreePath: undefined, ideScheme: 'zed' },
  );

  // 6. Remote client connecting to Linux Hub MUST NOT let Hub's currentMachineId override client localMachineId
  assert.equal(
    resolveClientLocalMachineId({
      machines,
      storedLocalId: 'mac-node',
      hubCurrentMachineId: 'hub-node',
      hostname: 'orbit.example.ts.net',
    }),
    'mac-node',
  );
  assert.equal(
    resolveClientLocalMachineId({
      machines,
      storedLocalId: '',
      hubCurrentMachineId: 'hub-node',
      hostname: 'orbit.example.ts.net',
    }),
    '',
  );
  assert.equal(
    resolveClientLocalMachineId({
      machines,
      storedLocalId: '',
      hubCurrentMachineId: 'hub-node',
      hostname: '127.0.0.1',
    }),
    'hub-node',
  );
  const macToLinuxHub = buildFileIDEJump({
    scheme: 'cursor',
    path: '/home/orbit/main.go',
    line: 42,
    machineId: 'hub-node',
    localMachineId: 'mac-node',
    hubCurrentMachineId: 'hub-node',
    hostname: 'orbit.example.ts.net',
    machines,
    customSshHost: '',
  });
  assert.equal(macToLinuxHub?.mode, 'ssh');
  assert.equal(macToLinuxHub?.uri, 'cursor://vscode-remote/ssh-remote+hub-ssh/home/orbit/main.go:42');

  // 7. Historical artifact deliveryId resolves its exact delivery & matching attempt (not latest attempt)
  const newerDelivery: DeliveryView = {
    ...delivery,
    deliveryId: 'dlv_2',
    attemptId: 'att_2',
    sourceMachineId: 'hub-node',
    manifest: { filesChanged: 1, insertions: 1, deletions: 0, worktreePath: '/home/orbit/wt/dlv2' },
  };
  assert.deepEqual(
    resolveSessionFileContext({
      task: { requiredCapability: 'primary-dev', latestDeliveryId: 'dlv_2' },
      attempts: [
        { attemptId: 'att_1', machineId: 'aux-node', worktreePath: '/home/orbit/wt/att1', outputDeliveryId: 'dlv_1' },
        { attemptId: 'att_2', machineId: 'hub-node', worktreePath: '/home/orbit/wt/att2', outputDeliveryId: 'dlv_2' },
      ],
      deliveryId: 'dlv_1',
      deliveries: [delivery, newerDelivery],
      project,
      machines,
    }),
    { machineId: 'aux-node', worktreePath: '/home/orbit/wt/att1', ideScheme: 'zed' },
  );
  // Historical delivery without matching attempt row still resolves directly from that delivery (not latest attempt)
  assert.deepEqual(
    resolveSessionFileContext({
      task: { requiredCapability: 'primary-dev', latestDeliveryId: 'dlv_2' },
      attempts: [
        { attemptId: 'att_2', machineId: 'hub-node', worktreePath: '/home/orbit/wt/att2', outputDeliveryId: 'dlv_2' },
      ],
      deliveryId: 'dlv_1',
      deliveries: [delivery, newerDelivery],
      project,
      machines,
    }),
    { machineId: 'aux-node', worktreePath: '/home/orbit/wt/dlv', ideScheme: 'zed' },
  );

  // 8. BoardPanel sender scoping: child senders use their own machineId and NEVER inherit parent worktreePath (even same machine)
  const boardChildren: ChildTaskView[] = [
    makeChild({ taskId: 'tsk_c_remote', parentTaskId: 'tsk_p', title: 'Aux Worker', machineId: 'aux-node' }),
    makeChild({ taskId: 'tsk_c_same', parentTaskId: 'tsk_p', title: 'Same Host Child', machineId: 'hub-node' }),
  ];
  assert.deepEqual(
    resolveBoardMessageFileContext({
      authorName: 'human',
      parentTaskId: 'tsk_p',
      parentTaskTitle: 'Main Task',
      parentMachineId: 'hub-node',
      parentWorktreePath: '/home/orbit/parent-wt',
      childrenList: boardChildren,
    }),
    { machineId: 'hub-node', worktreePath: '/home/orbit/parent-wt' },
  );
  assert.deepEqual(
    resolveBoardMessageFileContext({
      authorName: 'tsk_c_remote',
      parentTaskId: 'tsk_p',
      parentMachineId: 'hub-node',
      parentWorktreePath: '/home/orbit/parent-wt',
      childrenList: boardChildren,
    }),
    { machineId: 'aux-node', worktreePath: undefined },
  );
  assert.deepEqual(
    resolveBoardMessageFileContext({
      authorName: 'Same Host Child',
      parentTaskId: 'tsk_p',
      parentMachineId: 'hub-node',
      parentWorktreePath: '/home/orbit/parent-wt',
      childrenList: boardChildren,
    }),
    { machineId: 'hub-node', worktreePath: undefined },
  );
});

test('IDE_OPTIONS defaults to VS Code first, orderedIdeOptions pins active scheme, and omitted scheme defaults to vscode', () => {
  assert.deepEqual(
    IDE_OPTIONS.map((o) => o.id),
    ['vscode', 'cursor', 'antigravity', 'zed'],
  );
  assert.deepEqual(
    orderedIdeOptions().map((o) => o.id),
    ['vscode', 'cursor', 'antigravity', 'zed'],
  );
  assert.deepEqual(
    orderedIdeOptions('vscode').map((o) => o.id),
    ['vscode', 'cursor', 'antigravity', 'zed'],
  );
  assert.deepEqual(
    orderedIdeOptions('zed').map((o) => o.id),
    ['zed', 'vscode', 'cursor', 'antigravity'],
  );
  assert.deepEqual(
    orderedIdeOptions('cursor').map((o) => o.id),
    ['cursor', 'vscode', 'antigravity', 'zed'],
  );

  const defaultFileJump = buildFileIDEJump({
    path: '/Users/orbit/repo/main.ts',
    machineId: 'mac-node',
    localMachineId: 'mac-node',
    machines: [],
  });
  assert.equal(defaultFileJump?.scheme, 'vscode');
  assert.equal(defaultFileJump?.uri, 'vscode://file/Users/orbit/repo/main.ts');

  const projectWithoutScheme: ProjectView = {
    projectId: 'proj-default',
    displayName: 'Default IDE',
    repoIdentity: 'git:default',
    defaultBranch: 'main',
    mirrorBarePath: '',
    defaultCapability: 'primary-dev',
    defaultAdapter: 'agy',
    ideScheme: '' as ProjectView['ideScheme'],
    anchors: { 'primary-dev': { machine: 'mac-node', repoPath: '/Users/orbit/repo' } },
    activeTaskCount: 0,
    blockedTaskCount: 0,
    archived: false,
    updatedAt: 1000,
  };
  const defaultProjJump = buildProjectIDEJump({
    project: projectWithoutScheme,
    machines: [],
    localMachineId: 'mac-node',
  });
  assert.equal(defaultProjJump?.scheme, 'vscode');
  assert.equal(defaultProjJump?.uri, 'vscode://file/Users/orbit/repo');
});
