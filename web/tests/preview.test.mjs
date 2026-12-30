// @vitest-environment happy-dom
import { createHash } from 'node:crypto';
import { expect, test } from 'vitest';
import { buildSegments } from '../src/lib/segments';
import { parseHash } from '../src/lib/router';
import { api } from '../src/lib/api';
import { previewEnabled } from '../src/preview/mode';
import { createPreviewApi, installPreviewApi } from '../src/preview/api';
import { previewPhase, previewReview, routes } from '../src/preview/routes';
import { media } from '../src/preview/media';
import { mainId } from '../src/preview/timelines';
import { forbidNetwork } from './support/noNetwork.mjs';

forbidNetwork();

const now = Date.UTC(2026, 11, 15, 2, 48);

test('only the exact preview query enables fixtures, with optional phase selection', () => {
  for (const q of ['', '?preview', '?preview=0', '?preview=true', '?mode=preview', '?a=preview=1']) {
    expect(previewEnabled(q)).toBe(false);
  }
  expect(previewEnabled('?preview=1')).toBe(true);
  expect(previewEnabled('?other=x&preview=1')).toBe(true);
  expect(previewPhase('?preview=1&phase=umbra')).toBe('umbra');
  expect(previewPhase('?preview=1&phase=coasting')).toBe('coasting');
  expect(previewPhase('?preview=1')).toBe('in-orbit');
  expect(previewReview('#/t/field?review=code')).toBeNull();
});

test('each preview shortcut resolves through the real router and a populated fixture', async () => {
  const mock = createPreviewApi(now);
  const names = new Set();
  for (const [, hash] of routes) {
    const route = parseHash(hash);
    names.add(route.name);
    if (route.name === 'session') {
      const timeline = await mock.getTaskTimeline(route.taskId);
      expect(timeline.attempts.length).toBeGreaterThan(0);
      if (route.childId) {
        expect(timeline.children.map((c) => c.taskId)).toContain(route.childId);
        const child = await mock.getTaskTimeline(route.childId);
        expect(child.parentSummary.taskId).toBe(mainId);
        expect(child.children).toEqual([]);
      }
    }
    if (route.name === 'project') expect((await mock.bootstrap()).projects.find((p) => p.projectId === route.projectId).parts.length).toBe(2);
  }
  expect([...names].sort()).toEqual(['archived', 'artifacts', 'home', 'new', 'pa', 'pipelines', 'project', 'session', 'settings']);
  const tl = await mock.getTaskTimeline(mainId);
  expect(tl.attempts).toHaveLength(4);
  expect(tl.attempts[0].initiatorActorKind).toBe('human');
  expect(tl.attempts[1].childResult.childTaskId).toBe('cache');
  expect(tl.attempts[2].busWakeReason).toBe('timer');
  expect(tl.attempts[2].initiatorActorKind).toBe('system');
  expect(tl.attempts[3].initiatorActorKind).toBe('human');
  const raw = await mock.getAttemptRaw(tl.attempts[1].attemptId, 0);
  const segments = buildSegments(raw.events);
  expect(segments.map((s) => s.kind)).toEqual(['work', 'msg']);
  expect(segments[0].items.filter((i) => i.kind === 'tool')).toHaveLength(4);
  expect((await mock.getTaskTimeline('field')).attempts[0].folderChanges.files).toHaveLength(2);
  const pa = await mock.getHebi8Main();
  expect(pa.task.projectId).toBe('_pa');
  expect((await mock.listChildren(pa.task.taskId)).children.map((c) => c.taskId)).toEqual(['hebi8-probe']);
  const paTl = await mock.getTaskTimeline(pa.task.taskId, { inlineRecentRaw: true });
  expect(paTl.attempts).toHaveLength(4);
  expect(paTl.attempts[1].busWakeReason).toBe('timer');
  expect(paTl.attempts[2].busWakeReason).toBe('timer');
  expect(paTl.attempts[3].busWakeReason).toBe('feed_alert');
  expect(pa.pendingTurnsSinceLastFold).toBeGreaterThan(0);
  await mock.foldHebi8();
  expect((await mock.getHebi8Main()).pendingTurnsSinceLastFold).toBe(0);
});

test('content digests, inline artwork, both document routes and diff counts agree', async () => {
  const mock = createPreviewApi(now);
  const artifacts = await mock.listGlobalArtifacts();
  expect(artifacts.map((a) => a.title)).toEqual(['lunar-study.html', 'roaming-notes.md', 'palette-notes.md']);
  for (const item of media) {
    const file = await mock.fetchBlob(item.sha256);
    expect(createHash('sha256').update(Buffer.from(await file.arrayBuffer())).digest('hex')).toBe(item.sha256);
  }
  for (const [i, view] of ['html', 'doc'].entries()) {
    expect(previewReview('#/t/lunar?review=' + view).artifactId).toBe(artifacts[i].artifactId);
    expect((await mock.fetchBlob(artifacts[i].blobSha256)).size).toBe(artifacts[i].sizeBytes);
  }
  const code = previewReview('#/t/lunar?review=code');
  expect(code).toEqual({ tab: 'code', taskId: mainId, codeScope: 'step' });
  const review = await mock.getTaskReview(mainId, 'step');
  expect(review.summary).toMatchObject({ available: true, stepInsertions: 42, stepDeletions: 11 });
  expect(review.diffFiles[0]).toMatchObject({ insertions: 42, deletions: 11 });
  const diff = await mock.getTaskReviewDiff(mainId, review.diffFiles[0].path, 'step');
  expect(diff.diffText.match(/^\+(?!\+)/gm)).toHaveLength(42);
  expect(diff.diffText.match(/^-(?!-)/gm)).toHaveLength(11);
});

test('mock writes update later immutable snapshots and stay local to one workspace', async () => {
  const mock = createPreviewApi(now);
  const project = (await mock.bootstrap()).projects[0];
  const part = project.parts[1];
  await mock.deleteProjectLocation(project.projectId, part.partId, part.locations[0].locationId);
  expect((await mock.bootstrap()).projects[0].parts[1].locations).toEqual([]);
  expect((await createPreviewApi(now).bootstrap()).projects[0].parts[1].locations).toHaveLength(1);
  expect(part.locations).toHaveLength(1);
  const home = await mock.listMachineDirs('mac-node', '~');
  expect(home.path).toBe('/home/orbit');
  expect((await mock.listMachineDirs('mac-node', '~/Projects')).entries[0].isGitRepo).toBe(true);
  const cp1 = await mock.checkpointTaskReview(mainId);
  expect(cp1).toMatchObject({ isCheckpointed: true, canUndoCheckpoint: true });
  expect((await mock.getTaskTimeline(mainId)).codeReview).toMatchObject({ isCheckpointed: true, canUndoCheckpoint: true });
  const uncp = await mock.uncheckpointTaskReview(mainId);
  expect(uncp).toMatchObject({ isCheckpointed: false, canUndoCheckpoint: false });
  expect((await mock.getTaskReview(mainId)).summary.isCheckpointed).toBe(false);
  await mock.checkpointTaskReview(mainId);
  await mock.followup(mainId, { message: 'Continue' });
  expect((await mock.getTaskReview(mainId)).summary).toMatchObject({ isCheckpointed: true, canUndoCheckpoint: false });
  await expect(mock.uncheckpointTaskReview(mainId)).rejects.toMatchObject({ status: 409, code: 'ERR_CHECKPOINT_LOCKED' });
  await mock.archiveTask('field');
  expect((await mock.listAllTasks({ archived: 'only' })).map((t) => t.taskId)).toContain('field');
});

test('task review annotations and checkpoint availability stay scoped to tasks with code changes', async () => {
  const mock = createPreviewApi(now);
  await expect(mock.checkpointTaskReview('field')).rejects.toMatchObject({ status: 404 });
  expect((await mock.getTaskReview('field')).summary.available).toBe(false);
  const review = await mock.getTaskReview(mainId, 'step');
  const { annotation } = await mock.createTaskReviewAnnotation(
    mainId,
    {
      source: 'diff_drawer',
      anchor: { path: review.diffFiles[0].path, side: 'new', startLine: 1, baseSha: review.baseSha, headSha: review.headSha },
      body: 'Check the timeout',
    },
    'idem-preview-1',
  );
  expect((await mock.getTaskReview(mainId, 'step')).annotations).toEqual([annotation]);
  expect((await mock.getTaskReview(mainId, 'total')).annotations).toEqual([annotation]);
  expect((await mock.deleteAnnotation(annotation.annotationId)).deleted).toBe(true);
  expect((await mock.getTaskReview(mainId, 'step')).annotations).toEqual([]);
});

test('even unsupported preview methods cannot call a live Hub or desktop helper', async () => {
  const live = { ...api };
  try {
    installPreviewApi();
    const snapshot = await api.bootstrap();
    expect(snapshot.activeTasks.length).toBeGreaterThan(0);
    expect(snapshot.machines[0].agents[0].commands).toBeUndefined();
    expect((await api.listMachines())[0].agents[0].commands).toHaveLength(2);
    await expect(api.requestDesktopAuthHandoff()).rejects.toThrow();
    await expect(api.revealDesktopDownload('/home/orbit/Downloads/notes.md')).rejects.toThrow();
    expect(await api.fetchBlobText(media[2].sha256)).toContain('移动中的工作台');
    await expect(api.createWSTicket()).rejects.toThrow();
    await expect(api.stopDesktopLocalCore()).rejects.toThrow();
  } finally {
    Object.assign(api, live);
  }
});

test('preview host aliases stay consistent across bootstrap, settings and fleet status', async () => {
  for (const pure of [false, true]) {
    const mock = createPreviewApi(now, pure);
    const host = (await mock.bootstrap()).setup.hubHost;
    expect(host.mode).toBe(pure ? 'pure_hub' : 'hub_runner');
    if (pure) await mock.updateNetworkSettings({ hubDisplayAlias: ' Studio ' });
    else await mock.updateMachine(host.machineId, { displayAlias: 'Studio' });
    expect((await mock.bootstrap()).setup.hubHost.displayAlias).toBe('Studio');
    expect((await mock.getNetworkSettings()).hubHost.displayAlias).toBe('Studio');
    const fleet = await mock.getFleetUpdateStatus();
    expect(fleet.nodes.filter((n) => n.isPrimaryHub).map((n) => n.displayName)).toEqual(['Studio']);
    const checked = await mock.checkFleetUpdate();
    await mock.applyFleetUpdate({ target: 'all', version: checked.latest.tag });
    expect((await mock.bootstrap()).setup.hubHost.hubVersion).toBe(checked.latest.tag);
    const next = await mock.checkFleetUpdate();
    expect(next.nodes.filter((n) => n.updateAvailable && n.canSelfUpdate)).toHaveLength(0);
    expect(next.nodes.find((n) => n.machineId === 'mac-node')).toMatchObject({ appBundle: true, updateAvailable: false, canSelfUpdate: true });
  }
});

test('preview grants, source writes and machine samples stay inside one workspace', async () => {
  const mock = createPreviewApi(now);
  const mac = 'mac-node';
  const outside = '/data/repos/demo';
  const boot = await mock.bootstrap();
  const byId = (id) => boot.machines.find((machine) => machine.machineId === id);
  expect(byId('hub-node').spool).toMatchObject({ connected: true, outboxPending: 0, busSpoolPending: 0 });
  expect(byId(mac).spool).toMatchObject({ connected: true, outboxPending: 3, busSpoolPending: 2 });
  expect(byId('aux-node').spool).toMatchObject({ connected: false, uncertainApprovalCount: 1 });
  expect(byId('worker-node').spool).toBeUndefined();
  expect(byId('deploy-vps').spool).toBeUndefined();
  expect((await mock.listMachineDirs('hub-node', '/data')).parentPath).toBeUndefined();
  await expect(mock.listMachineDirs(mac, outside)).rejects.toMatchObject({ code: 'ERR_PATH_OUTSIDE_ROOT' });
  await mock.updateMachine(mac, { allowedRoots: ['~', outside] });
  expect((await mock.listMachineDirs(mac, '/data/repos/other/../demo')).path).toBe(outside);
  expect((await mock.listMachineDirs(mac, outside)).parentPath).toBeUndefined();
  await expect(mock.listMachineDirs(mac, '/data')).rejects.toMatchObject({ code: 'ERR_PATH_OUTSIDE_ROOT' });
  await expect(createPreviewApi(now).listMachineDirs(mac, outside)).rejects.toMatchObject({ code: 'ERR_PATH_OUTSIDE_ROOT' });
  await mock.updateMachine('worker-node', { allowedRoots: ['/data', '~'] });
  await expect(mock.listMachineDirs('worker-node', '~')).rejects.toMatchObject({ code: 'ERR_PATH_OUTSIDE_ROOT' });
  expect((await mock.listMachineDirs('worker-node')).path).toBe('/data');

  const { sources } = await mock.getTaskTimeline(mainId);
  expect(sources.map((source) => source.kind)).toEqual(['h8s', 'h8c', 'nmem']);
  await expect(mock.deleteSource(mainId, 'legacy')).rejects.toMatchObject({ code: 'ERR_SOURCE_READ_ONLY' });
  await expect(mock.addSource(mainId, sources[2])).rejects.toMatchObject({ status: 400 });
  await expect(mock.createTask('orbit', { goal: 'Legacy', sources })).rejects.toMatchObject({ status: 400 });
  expect(await mock.listAllTasks({ q: 'Legacy' })).toHaveLength(0);
  const created = await mock.createTask('orbit', { goal: 'Source', sources: sources.slice(0, 2) });
  expect((await mock.getTaskTimeline(created.task.taskId)).sources.map((s) => s.uriOrRef)).toEqual(sources.slice(0, 2).map((s) => s.uriOrRef));
  expect(await mock.addSource(mainId, { kind: 'h8s', label: '', uriOrRef: ' decision_1 ' })).toMatchObject({ label: 'decision_1', uriOrRef: 'decision_1' });
});

test('preview archived counts precede filters and follow the last execution machine', async () => {
  const mock = createPreviewApi(now);
  const query = { archived: 'only', topLevelOnly: true, limit: 1 };
  const subset = await mock.listTasksWithMeta({ ...query, machineId: 'retired-node', q: 'Field Notes' });
  expect(subset.tasks.map((t) => t.taskId)).toEqual(['daybook']);
  expect(subset.totalCount).toBe(4);
  expect(subset.projectCounts).toEqual({ orbit: 1, atlas: 1, notes: 2 });
  expect(subset.machineCounts).toEqual({ 'hub-node': 1, 'mac-node': 1, 'retired-node': 1 });
  await mock.unarchiveTask('survey');
  expect((await mock.listTasksWithMeta(query)).machineCounts['hub-node']).toBeUndefined();
  await mock.followup('survey', { message: 'Continue', machineId: 'mac-node' });
  await mock.archiveTask('survey');
  expect((await mock.listTasksWithMeta(query)).machineCounts['mac-node']).toBe(2);

  const artifact = (await mock.listGlobalArtifacts()).find((a) => a.projectId === 'notes');
  expect(artifact.locator).toBe('studies/palette-notes.md');
  const { annotation } = await mock.createAnnotation(artifact.deliveryId, { anchor: { artifact: artifact.locator }, body: 'Test' });
  expect((await mock.getDelivery(artifact.deliveryId)).annotations[0].taskId).toBe(artifact.taskId);
  expect((await mock.listGlobalArtifacts()).find((a) => a.artifactId === artifact.artifactId).openAnnotations).toBe(1);
  await mock.deleteAnnotation(annotation.annotationId);
  expect((await mock.getDelivery(artifact.deliveryId)).annotations).toEqual([]);
});

test('keeps goal, file preview and fold previews offline', async () => {
  const live = { ...api };
  try {
    installPreviewApi();
    const goals = await api.getTaskGoals('hebi8');
    expect(goals.activeGoalId).toBeTruthy();
    const pivoted = await api.updateTaskGoals('hebi8', { action: 'pivot', title: '核对折叠圆环与文件预览' });
    expect(pivoted.goalTrail.at(-1)?.title).toBe('核对折叠圆环与文件预览');
    const previewFile = await api.fetchFileForPreview({ path: '/home/orbit/docs/spec.md', taskId: mainId });
    expect(previewFile.filename).toBe('spec.md');
    expect(previewFile.contentType).toContain('text/markdown');
    expect(await previewFile.blob.text()).toContain('Preview fixture for `/home/orbit/docs/spec.md`');
    await api.foldHebi8();
    expect((await api.getTaskTimeline('hebi8')).contextUsage).toBeNull();

    // Global agent defaults, copyEnvFrom, and multi-step URL+Form ACP auth stay strictly offline in preview.
    const defs = await api.getGlobalAgentDefaults();
    expect(defs.agentDefaults.opencode?.readableEnv?.OLLAMA_HOST).toBe('http://127.0.0.1:11434');
    await api.updateGlobalAgentDefault('opencode', {
      systemPrompt: 'Offline preview prompt',
      setEnv: { SECRET_PREVIEW_KEY: 'hidden-val' },
    });
    const afterGlobal = await api.bootstrap();
    expect(afterGlobal.agentDefaults?.opencode?.systemPrompt).toBe('Offline preview prompt');
    expect(afterGlobal.agentDefaults?.opencode?.envKeys).toContain('SECRET_PREVIEW_KEY');
    expect(afterGlobal.agentDefaults?.opencode?.readableEnv?.SECRET_PREVIEW_KEY).toBeUndefined();

    const copied = await api.updateMachineAgent('mac-node', 'opencode', {
      copyEnvFrom: '_global',
      copyEnvKeys: ['SECRET_PREVIEW_KEY'],
    });
    expect(copied.probe?.envKeys).toContain('SECRET_PREVIEW_KEY');
    expect(copied.probe?.readableEnv?.SECRET_PREVIEW_KEY).toBeUndefined();

    // Restricted worker-node projects all 5 uninstalled probes, skips global secrets by default,
    // and persists both local model overrides and explicit copyEnvFrom.
    const workerBefore = afterGlobal.machines.find((m) => m.machineId === 'worker-node');
    expect(workerBefore?.agents?.map((a) => a.adapter)).toEqual(['agy', 'claude', 'codex', 'opencode', 'pi']);
    expect(workerBefore?.agents?.find((a) => a.adapter === 'claude')?.envKeys).toEqual(['ANTHROPIC_BASE_URL']);
    const workerCodex = await api.updateMachineAgent('worker-node', 'codex', { defaultModel: 'gpt-6.3-astra' });
    expect(workerCodex.probe?.defaultModel).toBe('gpt-6.3-astra');
    expect(workerCodex.probe?.overriddenFields).toContain('defaultModel');
    const workerClaude = await api.updateMachineAgent('worker-node', 'claude', {
      copyEnvFrom: 'hub-node',
      copyEnvKeys: ['ANTHROPIC_API_KEY'],
    });
    expect(workerClaude.probe?.envKeys).toContain('ANTHROPIC_API_KEY');
    expect(workerClaude.probe?.readableEnv?.ANTHROPIC_API_KEY).toBeUndefined();
    const afterWorkerBoot = await api.bootstrap();
    expect(afterWorkerBoot.machines.find((m) => m.machineId === 'worker-node')?.agents?.find((a) => a.adapter === 'codex')?.defaultModel).toBe('gpt-6.3-astra');

    const auth1 = await api.startAgentAuth('mac-node', 'pi', {});
    expect(auth1.session.status).toBe('auth_methods');
    const auth2 = await api.submitAgentAuthInput('mac-node', 'pi', auth1.session.sessionId, { methodId: 'oauth' });
    expect(auth2.session.status).toBe('input_required');
    expect(auth2.session.authorizationUrl).toMatch(/^https:\/\//);
    expect(auth2.session.userCode).toBeTruthy();
    expect(auth2.session.form?.fields.length).toBeGreaterThan(0);
    const auth3 = await api.submitAgentAuthInput('mac-node', 'pi', auth1.session.sessionId, {
      content: { code: 'preview-ok', account: 'personal' },
    });
    expect(auth3.session.status).toBe('authenticated');
    const afterAuthBoot = await api.bootstrap();
    expect(afterAuthBoot.machines.find((m) => m.machineId === 'mac-node')?.agents?.find((a) => a.adapter === 'pi')?.state).toBe('ready');
  } finally {
    Object.assign(api, live);
  }
});
