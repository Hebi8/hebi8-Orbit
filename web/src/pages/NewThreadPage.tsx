import { useContext, useEffect, useMemo, useRef, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import {
  ArrowRight,
  Check,
  ChevronDown,
  GitBranch,
  Link2,
  MessageSquare,
  Plus,
  X,
} from 'lucide-react';
import { WorkbenchIcon } from '../components/WorkbenchIcon';
import type {
  BootstrapResponse,
  CreateTaskRequest,
  CreateTaskSourceInput,
  FollowupMode,
  ProjectLocationView,
  ProjectPartView,
  PromptAttachment,
  SessionAdapter,
  TaskTimelineResponse,
  VoiceInterruptNote,
  VoiceStreamNote,
} from '../generated/protocol';
import { DeviceRoleIcon } from '../components/DeviceRoleIcon';
import { GitZshBadge } from '../components/GitZshBadge';
import { PageHeader } from '../components/PageHeader';
import {
  defaultModeFor,
  findAgentProbe,
  isFullBypassMode,
  probeEfforts,
  probeModels,
  probeModes,
} from '../lib/agentCaps';
import {
  loadComposerPrefs,
  pickRememberedAdapter,
  pickRememberedRuntime,
  updateComposerPrefs,
  type ComposerPrefs,
} from '../lib/composerPrefs';
import { api, errMsg } from '../lib/api';
import { WorkspaceReady, cachedHebi8Task } from '../hooks/queries';
import { PA_PROJECT_ID, SCRATCH_PROJECT_ID, cleanMachineName, isTaskBusy, isVirtualProject } from '../lib/format';
import { resolveEffectiveLocalMachineId, resolveStoredOrServerLocalMachineId } from '../lib/ide';
import { formatMCPNamesCSV, normalizeMCPNames, toggleMCPName } from '../lib/mcp';
import { navigate, paths, type NewMode } from '../lib/router';
import { Composer } from '../session/Composer';
import {
  getModelUnavailableReason,
  isModelUnavailable,
  resolveMachineAdapterScope,
} from '../session/composerMachineScope';
import { voiceCallController } from '../lib/voiceCall';
import { composerDrafts, restoreSourceFields } from '../lib/drafts';
import { SourceCopy, TaskSourceForm } from '../components/TaskSources';
import { validTaskSource, type WritableSourceKind } from '../lib/taskSources';
import { workspaceKey } from '../preview/mode';
import { useResting, toast, useWorkbenchStore } from '../store/useWorkbenchStore';

interface SourceDraft extends CreateTaskSourceInput {
  key: number;
}



interface ModeCopy {
  tab: string;
  heading: string;
  hint: string;
  placeholder: string;
  starters: string[];
}

const MODE_COPY: Record<NewMode, ModeCopy> = {
  project: {
    tab: '项目',
    heading: '给项目派一个任务',
    hint: '选择项目目录开始执行；可按需开启 Worktree 隔离，关闭时直接与当前目录文件保持同步。',
    placeholder: '描述你想让 Agent 完成的目标、范围或验收标准…',
    starters: [
      '排查最近的接口超时问题，补齐回归测试并整理改动说明',
      '给核心接口加上边界校验与单元测试，保持向后兼容',
      '梳理当前模块的架构方案文档，并列出分阶段改造清单',
    ],
  },
  pa: {
    tab: 'Hebi8',
    heading: 'Hebi8 主对话',
    hint: '直连工作区唯一的 Hebi8 持续主对话，支持引用任意历史对话与项目线程上下文展开讨论、总结进展或拆解下一步计划。',
    placeholder: '问问今天的优先级、卡住的线程，或引用几个对话让 Hebi8 帮你梳理…',
    starters: [
      '帮我看看现在哪些线程需要我处理，按紧急程度排一下',
      '结合我引用的对话，帮我总结关键结论和待决事项',
      '帮我列一下今天最值得先推进的两件事',
    ],
  },
  chat: {
    tab: '对话',
    heading: '自由对话',
    hint: '直接开聊，不绑定项目目录，支持自由选择 Agent、模型与权限模式。',
    placeholder: '直接开始聊，或贴一段背景材料…',
    starters: [
      '帮我对比一下这两种数据同步方案的利弊和风险',
      '起草一份面向团队的架构评审提纲（Markdown 格式）',
      '把下面这段零散笔记整理成清晰的需求与里程碑清单',
    ],
  },
};

type OpenMenu = null | 'machine' | 'project' | 'source';

export function NewThreadPage({
  boot,
  mode,
  projectId,
  initialMachineId,
  initialAdapter,
  onAddProject,
}: {
  boot: BootstrapResponse;
  mode?: NewMode;
  projectId?: string;
  initialMachineId?: string;
  initialAdapter?: string;
  onAddProject?: () => void;
}) {
  const qc = useQueryClient();
  const resting = useResting();
  const ready = useContext(WorkspaceReady);
  const storedLocalId = useWorkbenchStore((s) => s.localMachineId);
  const lastNewEnv = useWorkbenchStore((s) => s.lastNewEnv);
  const setLastNewEnv = useWorkbenchStore((s) => s.setLastNewEnv);
  const projects = useMemo(
    () => boot.projects.filter((p) => !isVirtualProject(p.projectId) && !p.archived),
    [boot.projects],
  );
  const execMachines = useMemo(
    () => boot.machines.filter((mach) => mach.transportMode !== 'ssh_outbound'),
    [boot.machines],
  );
  const storedLocalSource = useWorkbenchStore((s) => s.localMachineIdSource);
  const effectiveLocalId = resolveEffectiveLocalMachineId(
    boot.machines,
    resolveStoredOrServerLocalMachineId({
      storedLocalId,
      storedLocalSource,
      serverCurrentMachineId: boot.setup?.currentMachineId,
    }),
    boot.setup?.currentMachineId,
  );
  const activeDutyId = boot.setup?.activeDutyMachineId ?? '';

  const [pid, setPid] = useState<string>(() => {
    if (projectId && projects.some((p) => p.projectId === projectId)) return projectId;
    if (mode === 'chat') return '';
    if (lastNewEnv === '') return '';
    if (lastNewEnv && projects.some((p) => p.projectId === lastNewEnv)) return lastNewEnv;
    return projects[0]?.projectId ?? '';
  });
  const [partId, setPartId] = useState<string>('');
  const [initialDraft] = useState(() => composerDrafts.get('new-thread'));
  const [text, setText] = useState(initialDraft.text);
  const [machineId, setMachineId] = useState<string>(initialMachineId ?? '');
  const [prefs, setPrefs] = useState<ComposerPrefs>(() => loadComposerPrefs());
  const [explicitAdapter, setExplicitAdapter] = useState<string>(initialAdapter ?? '');
  const [explicitModel, setExplicitModel] = useState<{ machineId: string; adapter: string; model: string } | null>(null);
  const [useWorktree, setUseWorktree] = useState(false);
  const [refIds, setRefIds] = useState<string[]>(initialDraft.refIds);
  const [mcps, setMcps] = useState<string[]>(() => normalizeMCPNames(initialDraft.mcps));
  const [attachments, setAttachments] = useState<PromptAttachment[]>(initialDraft.attachments ?? []);
  const [uploadingMedia, setUploadingMedia] = useState(false);
  const [initialFields] = useState(() => restoreSourceFields(initialDraft.fields));
  const [sources, setSources] = useState<SourceDraft[]>(() => initialFields.sources.map((source, key) => ({ ...source, key })));
  const [srcKind, setSrcKind] = useState<WritableSourceKind>(initialFields.srcKind);
  const [srcUri, setSrcUri] = useState(initialFields.srcUri);
  const [srcLabel, setSrcLabel] = useState(initialFields.srcLabel);
  const [replacing, setReplacing] = useState<number | null>(null);
  const hasLegacy = sources.some((s) => s.kind === 'nmem');
  useEffect(() => {
    composerDrafts.set('new-thread', {
      text,
      refIds,
      ...(mcps.length > 0 ? { mcps } : {}),
      ...(attachments.length > 0 ? { attachments } : {}),
      fields: { sources, srcKind, srcUri, srcLabel },
    });
  }, [text, refIds, mcps, attachments, sources, srcKind, srcUri, srcLabel]);
  const [openMenu, setOpenMenu] = useState<OpenMenu>(null);
  const taRef = useRef<HTMLTextAreaElement | null>(null);
  const composerWrapRef = useRef<HTMLDivElement | null>(null);

  useEffect(() => {
    const flushDomDraft = () => {
      const domVal = taRef.current?.value;
      if (!domVal) return;
      const stored = composerDrafts.get('new-thread');
      if (domVal !== stored.text) {
        composerDrafts.set('new-thread', { ...stored, text: domVal });
      }
    };
    window.addEventListener('pagehide', flushDomDraft);
    window.addEventListener('beforeunload', flushDomDraft);
    return () => {
      window.removeEventListener('pagehide', flushDomDraft);
      window.removeEventListener('beforeunload', flushDomDraft);
    };
  }, []);

  useEffect(() => {
    if (projectId && projects.some((p) => p.projectId === projectId)) {
      setPid(projectId);
      setLastNewEnv(projectId);
    } else if (mode === 'chat') {
      setPid('');
    }
  }, [projectId, mode, projects, setLastNewEnv]);

  useEffect(() => {
    if (!openMenu) return;
    const onDown = (e: MouseEvent) => {
      if (composerWrapRef.current && !composerWrapRef.current.contains(e.target as Node)) {
        setOpenMenu(null);
      }
    };
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && !e.isComposing && e.keyCode !== 229) {
        if (e.target instanceof Element && e.target.closest('.arch-drop-menu')) return;
        if (useWorkbenchStore.getState().cmdkOpen) return;
        e.preventDefault();
        e.stopImmediatePropagation();
        e.stopPropagation();
        setOpenMenu(null);
      }
    };
    const onDismissAll = () => setOpenMenu(null);
    document.addEventListener('mousedown', onDown);
    window.addEventListener('keydown', onKey, true);
    window.addEventListener('orbit:dismiss-popovers', onDismissAll);
    return () => {
      document.removeEventListener('mousedown', onDown);
      window.removeEventListener('keydown', onKey, true);
      window.removeEventListener('orbit:dismiss-popovers', onDismissAll);
    };
  }, [openMenu]);

  const project = pid ? projects.find((p) => p.projectId === pid) : undefined;
  const m: NewMode = mode === 'pa' ? 'pa' : project ? 'project' : 'chat';
  const parts: ProjectPartView[] = project?.parts ?? [];
  const activePart: ProjectPartView | undefined =
    parts.find((pt) => pt.partId === partId) ?? parts[0];

  useEffect(() => {
    setPartId(project?.parts?.[0]?.partId ?? '');
  }, [pid, project?.parts?.[0]?.partId]);

  useEffect(() => {
    if (initialAdapter) setExplicitAdapter(initialAdapter);
  }, [initialAdapter]);

  // Smart target machine pre-selection (quietly auto-routed behind the scenes).
  useEffect(() => {
    if (initialMachineId && execMachines.some((x) => x.machineId === initialMachineId)) {
      setMachineId(initialMachineId);
      return;
    }
    if (m === 'project' && activePart && activePart.locations.length > 0) {
      const defLoc = activePart.locations.find((l) => l.isDefault) ?? activePart.locations[0];
      if (defLoc && execMachines.some((x) => x.machineId === defLoc.machineId)) {
        setMachineId(defLoc.machineId);
        return;
      }
    }
    if (m === 'project' && project) {
      const anchorMach = project.anchors[project.defaultCapability]?.machine;
      if (anchorMach && execMachines.some((x) => x.machineId === anchorMach)) {
        setMachineId(anchorMach);
        return;
      }
    }
    try {
      const saved = JSON.parse(localStorage.getItem(workspaceKey('orbit.lastPick')) || '{}') as Record<
        string,
        { machineId?: string; adapter?: string }
      >;
      const key = m === 'project' && pid ? pid : m === 'pa' ? PA_PROJECT_ID : SCRATCH_PROJECT_ID;
      const rec = saved[key];
      if (rec?.machineId && execMachines.some((x) => x.machineId === rec.machineId && x.status === 'online')) {
        setMachineId(rec.machineId);
        return;
      }
    } catch {
      // ignore storage errors
    }
    if (effectiveLocalId && execMachines.some((x) => x.machineId === effectiveLocalId && x.status === 'online')) {
      setMachineId(effectiveLocalId);
      return;
    }
    const firstReady = execMachines.find(
      (x) => x.status === 'online' && (x.agents ?? []).some((a) => a.state === 'ready' && a.enabled),
    );
    if (firstReady) {
      setMachineId(firstReady.machineId);
    } else if (execMachines[0]) {
      setMachineId(execMachines[0].machineId);
    }
  }, [m, pid, project, activePart?.partId, execMachines, effectiveLocalId, initialMachineId, initialAdapter]);

  const selectedMachine = execMachines.find((x) => x.machineId === machineId) ?? execMachines[0];

  const matchedLocation: ProjectLocationView | undefined = useMemo(() => {
    if (!activePart || !selectedMachine) return undefined;
    return (
      activePart.locations.find((l) => l.machineId === selectedMachine.machineId) ??
      activePart.locations.find((l) => l.isDefault) ??
      activePart.locations[0]
    );
  }, [activePart, selectedMachine]);

  // Plain folder is determined strictly by repo/folder kind — NEVER by isolation === 'in_place'.
  const isPlainFolder =
    activePart?.kind === 'folder' ||
    !!project?.repoIdentity?.startsWith('folder:') ||
    (matchedLocation?.runtime != null && !matchedLocation.runtime.isGit);

  const projectGitIsolation = useMemo(() => {
    if (matchedLocation && activePart?.kind !== 'folder') {
      return matchedLocation.isolation;
    }
    for (const pt of project?.parts ?? []) {
      if (pt.kind === 'folder') continue;
      const loc = pt.locations.find((l) => l.isDefault) ?? pt.locations[0];
      if (loc) return loc.isolation;
    }
    return undefined;
  }, [matchedLocation, activePart?.kind, project?.parts]);

  useEffect(() => {
    if (isPlainFolder) {
      setUseWorktree(false);
    } else {
      setUseWorktree(projectGitIsolation === 'worktree');
    }
  }, [pid, activePart?.partId, matchedLocation?.locationId, projectGitIsolation, isPlainFolder]);

  const totalReadyAgents = useMemo(() => {
    let n = 0;
    for (const mach of execMachines) {
      if (mach.status !== 'online') continue;
      for (const ag of mach.agents ?? []) {
        if (ag.state === 'ready' && ag.enabled) n++;
      }
    }
    return n;
  }, [execMachines]);

  const machineAdapterScope = useMemo(
    () => resolveMachineAdapterScope(execMachines, selectedMachine?.machineId),
    [execMachines, selectedMachine?.machineId],
  );
  const readyAdaptersOnMachine = machineAdapterScope.readyAdapters;

  const machineHasReadyAgent = readyAdaptersOnMachine.length > 0;

  const activeAdapterId = useMemo(
    () =>
      pickRememberedAdapter(
        prefs,
        readyAdaptersOnMachine,
        explicitAdapter,
        m === 'project' ? project?.defaultAdapter : undefined,
      ),
    [prefs, readyAdaptersOnMachine, explicitAdapter, m, project?.defaultAdapter],
  );
  const activeProbe = useMemo(
    () => findAgentProbe(execMachines, selectedMachine?.machineId, activeAdapterId),
    [execMachines, selectedMachine?.machineId, activeAdapterId],
  );
  const rememberedRuntime = useMemo(
    () => pickRememberedRuntime(prefs, activeAdapterId, activeProbe),
    [prefs, activeAdapterId, activeProbe],
  );
  const selectedMachineKey = selectedMachine?.machineId ?? '';
  const model =
    explicitModel &&
    explicitModel.machineId === selectedMachineKey &&
    explicitModel.adapter === activeAdapterId
      ? explicitModel.model
      : rememberedRuntime.model && !isModelUnavailable(activeProbe, rememberedRuntime.model)
        ? rememberedRuntime.model
        : '';
  const effort = rememberedRuntime.effort;
  const permMode = rememberedRuntime.mode;

  const modelChoices = useMemo(
    () => probeModels(activeProbe, activeAdapterId || 'agy', model),
    [activeProbe, activeAdapterId, model],
  );
  const effortChoices = useMemo(
    () => probeEfforts(activeProbe, effort),
    [activeProbe, effort],
  );
  const modeChoices = useMemo(
    () => probeModes(activeProbe, activeAdapterId || 'agy', permMode),
    [activeProbe, activeAdapterId, permMode],
  );

  const effectivePermMode = permMode || defaultModeFor(activeProbe, activeAdapterId || 'agy', m === 'pa');

  const handleAdapterChange = (next: SessionAdapter) => {
    setExplicitAdapter(next);
    setExplicitModel(null);
    setPrefs((prev) => updateComposerPrefs(prev, next));
  };
  const handleModelChange = (next: string) => {
    const trimmed = next.trim();
    const unavailableReason = getModelUnavailableReason(activeProbe, trimmed);
    if (unavailableReason) {
      toast(`模型 ${trimmed} 不可用：${unavailableReason}`, 'err');
      return;
    }
    setExplicitModel(
      trimmed ? { machineId: selectedMachineKey, adapter: activeAdapterId, model: trimmed } : null,
    );
    setPrefs((prev) => updateComposerPrefs(prev, activeAdapterId, { model: trimmed }));
  };
  const handleEffortChange = (next: string) =>
    setPrefs((prev) => updateComposerPrefs(prev, activeAdapterId, { effort: next }));
  const handleModeChange = (next: string) =>
    setPrefs((prev) => updateComposerPrefs(prev, activeAdapterId, { mode: next }));

  const submit = useMutation({
    onMutate: (vars?: { voiceMessage?: string; voiceMode?: boolean; voiceCallGen?: number; voiceAttachments?: PromptAttachment[] }) =>
      vars?.voiceMode ? null : composerDrafts.get('new-thread'),
    mutationFn: async (vars?: { voiceMessage?: string; voiceMode?: boolean; voiceCallGen?: number; voiceAttachments?: PromptAttachment[] }) => {
      const goal = (vars?.voiceMessage ?? text).trim();
      const isVoice = Boolean(vars?.voiceMode);
      const voiceCallGen = vars?.voiceCallGen;
      const effectiveVoiceAttachments = isVoice ? (vars?.voiceAttachments ?? []) : [];
      const effectiveAttachments = isVoice ? effectiveVoiceAttachments : attachments;
      if (isVoice && !voiceCallController.isCallGenActive(voiceCallGen)) {
        return { kind: 'cancelled' as const };
      }
      if (!machineHasReadyAgent || !activeAdapterId) {
        throw new Error('当前设备没有可用的 Agent，请先到设置或引导页接入本地 Agent');
      }
      const effectiveAdapter = activeAdapterId;
      const req: CreateTaskRequest = { goal };
      if (isVoice) req.voiceMode = true;
      if (selectedMachine?.machineId) req.machineId = selectedMachine.machineId;
      if (effectiveAdapter) req.adapter = effectiveAdapter;
      const cfg: Record<string, string> = {};
      if (model.trim()) cfg.model = model.trim();
      if (effort.trim()) cfg.thought_level = effort.trim();
      if (effectivePermMode) cfg.mode = effectivePermMode;
      if (m !== 'pa') {
        const mcpsCsv = formatMCPNamesCSV(mcps);
        if (mcpsCsv) cfg.mcps = mcpsCsv;
      }
      if (permMode && isFullBypassMode(permMode)) req.explicitFullPermission = true;
      if (Object.keys(cfg).length > 0) req.config = cfg;
      if (effectiveAttachments.length > 0) req.attachments = effectiveAttachments;
      if (refIds.length > 0) req.referencedTaskIds = refIds;

      setPrefs((prev) => updateComposerPrefs(prev, effectiveAdapter, { model, effort, mode: permMode }));
      try {
        const key = m === 'project' && pid ? pid : m === 'pa' ? PA_PROJECT_ID : SCRATCH_PROJECT_ID;
        const prev = JSON.parse(localStorage.getItem(workspaceKey('orbit.lastPick')) || '{}') as Record<string, unknown>;
        prev[key] = { machineId: selectedMachine?.machineId, adapter: effectiveAdapter };
        localStorage.setItem(workspaceKey('orbit.lastPick'), JSON.stringify(prev));
      } catch {
        // ignore
      }

      if (m === 'pa') {
        const taskId = cachedHebi8Task(qc)?.taskId ?? (await api.getHebi8Main()).task.taskId;
        if (isVoice && !voiceCallController.isCallGenActive(voiceCallGen)) {
          return { kind: 'cancelled' as const };
        }
        let preSendBaselineSeq = boot.snapshotSeq ?? 0;
        let paMode: FollowupMode = 'queue';
        let omitUnchangedRuntime = false;
        const cachedTl = qc.getQueryData<TaskTimelineResponse>(['task-timeline', taskId]);
        let freshTl: TaskTimelineResponse | undefined;
        try {
          freshTl = await api.getTaskTimeline(taskId);
        } catch {
          if (isVoice) {
            throw new Error('无法同步当前会话状态，已暂停语音自动发送，请重试');
          }
          freshTl = cachedTl;
        }
        if (isVoice) {
          if (!voiceCallController.isCallGenActive(voiceCallGen)) {
            return { kind: 'cancelled' as const };
          }
          preSendBaselineSeq = Math.max(
            preSendBaselineSeq,
            cachedTl?.snapshotSeq ?? 0,
            freshTl?.snapshotSeq ?? 0,
          );
        }
        if (freshTl && isTaskBusy(freshTl.task)) {
          const activeAtt = freshTl.task.activeAttemptId
            ? freshTl.attempts.find((a) => a.attemptId === freshTl.task.activeAttemptId)
            : freshTl.attempts.at(-1);
          const runningMachine = activeAtt?.machineId ?? '';
          const runningAdapter = activeAtt?.adapter || freshTl.task.preferredAdapter || '';
          const curModel = (freshTl.runtimeConfig?.model ?? '').trim();
          const curEffort = (freshTl.runtimeConfig?.thought_level ?? freshTl.runtimeConfig?.effort ?? '').trim();
          const curMode = (freshTl.runtimeConfig?.mode ?? '').trim();
          const selectedMachineId = selectedMachine?.machineId ?? '';
          const wantModel = model.trim();
          const defaultModel = (activeProbe?.defaultModel ?? '').trim();
          const wantEffort = effort.trim();
          const defaultEffort = (activeProbe?.defaultEffort ?? '').trim();
          const defaultMode = defaultModeFor(activeProbe, effectiveAdapter, true);

          const machineChanged = Boolean(selectedMachineId && runningMachine && selectedMachineId !== runningMachine);
          const adapterChanged = Boolean(effectiveAdapter && runningAdapter && effectiveAdapter !== runningAdapter);
          const modelChanged = wantModel !== '' && wantModel !== curModel && !(curModel === '' && wantModel === defaultModel);
          const effortChanged = wantEffort !== '' && wantEffort !== curEffort && !(curEffort === '' && wantEffort === defaultEffort);
          const modeChanged =
            Boolean(effectivePermMode) &&
            effectivePermMode !== curMode &&
            !(curMode === '' && (!permMode || effectivePermMode === defaultMode));

          const runtimeOrRefChanged =
            refIds.length > 0 ||
            machineChanged ||
            adapterChanged ||
            modelChanged ||
            effortChanged ||
            modeChanged;
          const canInjectPA = !runtimeOrRefChanged && effectiveAttachments.length === 0;
          if (canInjectPA) {
            paMode = 'inject';
            omitUnchangedRuntime = true;
          } else if (isVoice) {
            paMode = runtimeOrRefChanged ? 'steer' : 'queue';
          }
        }
        const res = await api.followup(taskId, {
          message: goal,
          mode: paMode,
          voiceMode: isVoice ? true : undefined,
          machineId: omitUnchangedRuntime ? undefined : selectedMachine?.machineId,
          adapter: omitUnchangedRuntime ? undefined : effectiveAdapter,
          config: omitUnchangedRuntime ? undefined : (Object.keys(cfg).length > 0 ? cfg : undefined),
          explicitFullPermission: omitUnchangedRuntime ? undefined : req.explicitFullPermission,
          attachments: effectiveAttachments.length > 0 ? effectiveAttachments : undefined,
          referencedTaskIds: refIds.length > 0 ? refIds : undefined,
        });
        return {
          kind: 'pa' as const,
          id: taskId,
          pid: PA_PROJECT_ID,
          dispatched: res?.pendingInput ? true : res?.dispatched,
          voiceBaselineSeq: preSendBaselineSeq,
        };
      }

      if (m === 'chat') {
        const res = await api.createTask(SCRATCH_PROJECT_ID, req);
        return {
          kind: 'task' as const,
          id: res.task.taskId,
          pid: SCRATCH_PROJECT_ID,
          dispatched: res.dispatched,
          voiceBaselineSeq: 0,
        };
      }

      if (!pid) throw new Error('请选择项目');
      if (activePart?.partId) req.partId = activePart.partId;
      if (matchedLocation && matchedLocation.machineId === selectedMachine?.machineId) {
        req.locationId = matchedLocation.locationId;
      }
      if (!isPlainFolder) {
        req.useWorktree = useWorktree;
      }
      const srcs = sources.map(({ kind, label, uriOrRef }) => ({
        kind,
        label: label.trim() || uriOrRef.trim(),
        uriOrRef: uriOrRef.trim(),
      }));
      if (srcs.length) req.sources = srcs;
      const res = await api.createTask(pid, req);
      return {
        kind: 'task' as const,
        id: res.task.taskId,
        pid,
        dispatched: res.dispatched,
        voiceBaselineSeq: 0,
      };
    },
    onSuccess: (r, vars, submitted) => {
      if (r.kind === 'cancelled') return;
      if (submitted && composerDrafts.clearSubmitted('new-thread', submitted)) {
        setText('');
        setRefIds([]);
        setMcps([]);
        setAttachments([]);
        setSources([]);
        setSrcKind('link');
        setSrcUri('');
        setSrcLabel('');
      }
      setOpenMenu(null);
      void qc.invalidateQueries({ queryKey: ['bootstrap'] });
      void qc.invalidateQueries({ queryKey: ['all-tasks'] });
      void qc.invalidateQueries({ queryKey: ['project-tasks', r.pid] });
      if (r.kind === 'pa') {
        void qc.invalidateQueries({ queryKey: ['hebi8-main'] });
        void qc.invalidateQueries({ queryKey: ['task-timeline', r.id] });
      }
      if (vars?.voiceMode) {
        if (!voiceCallController.isCallGenActive(vars.voiceCallGen)) {
          return;
        }
        if ('dispatched' in r && r.dispatched === false) {
          toast('Hub 已入账 · 等待送达 Runner…');
        }
        if (r.id) {
          voiceCallController.prepareHandoff(r.id, r.voiceBaselineSeq ?? 0, vars.voiceCallGen);
        }
      } else if ('dispatched' in r && r.dispatched === false) {
        toast('Hub 已入账 · 等待送达 Runner…');
      }
      if (r.kind === 'pa') {
        navigate(paths.hebi8());
      } else {
        navigate(paths.session(r.id));
      }
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });

  const canSend =
    ready && !resting && !hasLegacy && !uploadingMedia &&
    (!!text.trim() || attachments.length > 0) &&
    !submit.isPending &&
    (m !== 'project' || !!pid) &&
    machineHasReadyAgent;
  const send = () => {
    if (canSend) submit.mutate(undefined);
  };
  const sendVoice = async (
    utterance: string,
    callGen: number,
    _voiceInterrupt?: VoiceInterruptNote,
    _voiceStream?: VoiceStreamNote,
    voiceAttachments?: PromptAttachment[],
  ): Promise<void> => {
    const clean = utterance.trim();
    const hasVoiceAttachments = Boolean(voiceAttachments && voiceAttachments.length > 0);
    if ((!clean && !hasVoiceAttachments) || !ready || resting || hasLegacy || submit.isPending || !machineHasReadyAgent || (m === 'project' && !pid)) {
      return;
    }
    if (!voiceCallController.isCallGenActive(callGen)) return;
    await submit.mutateAsync({
      voiceMessage: clean,
      voiceMode: true,
      voiceCallGen: callGen,
      voiceAttachments: hasVoiceAttachments ? voiceAttachments : undefined,
    });
  };
  const copy = MODE_COPY[m];

  const addDraftSource = () => {
    const uri = srcUri.trim();
    if (resting || !validTaskSource(srcKind, uri)) return;
    const source = { kind: srcKind, label: srcLabel.trim() || uri, uriOrRef: uri };
    setSources((xs) => replacing === null
      ? [...xs, { ...source, key: (xs.at(-1)?.key ?? -1) + 1 }]
      : xs.map((s) => s.key === replacing ? { ...source, key: s.key } : s));
    setReplacing(null);
    setSrcUri('');
    setSrcLabel('');
    setOpenMenu(null);
  };

  const boundMachineSet = useMemo(() => {
    const set = new Set<string>();
    if (m === 'project' && activePart) {
      for (const l of activePart.locations) set.add(l.machineId);
    }
    return set;
  }, [m, activePart]);

  const attachSourceControl =
    m === 'project' ? (
      <div className="relpos">
        <button
          type="button"
          className={`nt-ico-btn ${openMenu === 'source' ? 'open' : ''}`}
          title="附加参考（链接 / 文件 / h8s / h8c）"
          aria-label="附加参考"
          aria-expanded={openMenu === 'source'}
          onClick={() => {
            setReplacing(null);
            setOpenMenu(openMenu === 'source' ? null : 'source');
          }}
        >
          <Plus size={13.5} strokeWidth={1.8} />
        </button>
        {openMenu === 'source' && (
          <TaskSourceForm
            className="nt-pop nt-pop-form"
            style={{ right: 0, top: 'calc(100% + 6px)' }}
            header={replacing === null ? '附加参考资料' : '替换旧引用'}
            kind={srcKind}
            onKindChange={setSrcKind}
            uri={srcUri}
            onUriChange={setSrcUri}
            label={srcLabel}
            onLabelChange={setSrcLabel}
            disabled={resting}
            submitLabel={replacing === null ? '添加' : '替换'}
            onSubmit={addDraftSource}
            onCancel={() => setOpenMenu(null)}
          />
        )}
      </div>
    ) : undefined;

  const visibleSources = m === 'project' ? sources : sources.filter((s) => s.kind === 'nmem');
  const sourceChips =
    visibleSources.length > 0 ? (
      <div className="nt-src-chips">
        {visibleSources.map((s) => (
          <span className="nt-src-chip" key={s.key} title={s.uriOrRef}>
            <Link2 size={11} strokeWidth={1.7} />
            <span className="ell">{s.label || s.uriOrRef}</span>
            <SourceCopy source={s} />
            {s.kind === 'nmem' && (
              <>
                <span className="muted" title="移除或重选旧引用后可发送">待处理</span>
                {m === 'project' && (
                  <button
                    type="button"
                    onClick={() => {
                      setReplacing(s.key);
                      setSrcKind('h8s');
                      setSrcLabel(s.label);
                      setSrcUri('');
                      setOpenMenu('source');
                    }}
                  >重选</button>
                )}
              </>
            )}
            <button
              type="button"
              aria-label={`移除 ${s.label}`}
              onClick={() => {
                if (replacing === s.key) {
                  setReplacing(null);
                  setOpenMenu(null);
                }
                setSources((xs) => xs.filter((x) => x.key !== s.key));
              }}
            >
              <X size={11} strokeWidth={1.8} />
            </button>
          </span>
        ))}
      </div>
    ) : undefined;

  return (
    <main className="main">
      <PageHeader>
        <span className="ttl">新建线程</span>
      </PageHeader>
      <div className="page-scroll">
        <div className="nt-wrap">
          <div className="nt-head">
            <h1 className="nt-heading">{copy.heading}</h1>
            <p className="nt-hint">{copy.hint}</p>
          </div>

          {(totalReadyAgents === 0 || !machineHasReadyAgent) && (
            <div className="nt-no-agent">
              <span>{totalReadyAgents === 0 ? '还没有可用的本地 Agent' : '当前设备还没有可用的 Agent'}</span>
              <button
                type="button"
                className="nt-no-agent-link"
                onClick={() => navigate(paths.settingsAgents(selectedMachine?.machineId))}
              >
                去接入 Agent
              </button>
            </div>
          )}

          <div className="nt-lody-stack" ref={composerWrapRef}>
            {/* Fixed-height context strip unifying bound project vs unbound free chat */}
            <div className="nt-ctx-bar" inert={resting}>
              <div className="nt-ctx-left">
                {m !== 'pa' && (
                  <div className="relpos">
                    <button
                      type="button"
                      className={`nt-ctx-btn ${openMenu === 'project' ? 'open' : ''}`}
                      onClick={() => setOpenMenu(openMenu === 'project' ? null : 'project')}
                      aria-label="选择项目与目录"
                    >
                      {project ? (
                        <>
                          {isPlainFolder ? (
                            <WorkbenchIcon name="Folder" size={13} className="muted" />
                          ) : (
                            <GitBranch size={13} strokeWidth={1.7} className="muted" />
                          )}
                          <span className="ell">
                            {project.displayName}
                            {parts.length > 1 && activePart && activePart.name !== project.displayName
                              ? ` · ${activePart.name}`
                              : ''}
                          </span>
                          <GitZshBadge
                            runtime={matchedLocation?.runtime}
                            fallbackBranch={project.defaultBranch}
                            isGit={!isPlainFolder}
                          />
                        </>
                      ) : (
                        <>
                          <MessageSquare size={13} strokeWidth={1.65} className="muted" />
                          <span className="ell">自由对话 · 不绑定项目</span>
                        </>
                      )}
                      <ChevronDown size={11} strokeWidth={1.8} className="muted" />
                    </button>
                    {openMenu === 'project' && (
                      <div className="nt-pop nt-pop-wide" role="menu" style={{ left: 0, top: 'calc(100% + 6px)' }}>
                        <div className="nt-pop-hd">项目与环境</div>
                        <button
                          type="button"
                          role="menuitem"
                          className={`nt-pop-item ${!project ? 'on' : ''}`}
                          onClick={() => {
                            setPid('');
                            setPartId('');
                            setLastNewEnv('');
                            setOpenMenu(null);
                          }}
                        >
                          <MessageSquare size={12.5} strokeWidth={1.65} className="muted" />
                          <span className="ell grow">自由对话 · 不绑定项目</span>
                          {!project && <Check size={12.5} strokeWidth={2.2} className="ok-t" />}
                        </button>
                        {projects.length > 0 && <div className="nt-pop-div" />}
                        {projects.map((p) => {
                          const pParts = p.parts ?? [];
                          if (pParts.length > 1) {
                            return (
                              <div key={p.projectId} className="nt-pop-group">
                                <div className="nt-pop-sub">{p.displayName}</div>
                                {pParts.map((pt) => {
                                  const isSel = pid === p.projectId && activePart?.partId === pt.partId;
                                  return (
                                    <button
                                      key={pt.partId}
                                      type="button"
                                      role="menuitem"
                                      className={`nt-pop-item indent ${isSel ? 'on' : ''}`}
                                      onClick={() => {
                                        setPid(p.projectId);
                                        setPartId(pt.partId);
                                        setLastNewEnv(p.projectId);
                                        const defLoc = pt.locations.find((l) => l.isDefault) ?? pt.locations[0];
                                        if (defLoc) setMachineId(defLoc.machineId);
                                        setOpenMenu(null);
                                      }}
                                    >
                                      {pt.kind === 'folder' ? (
                                        <WorkbenchIcon name="Folder" size={12.5} className="muted" />
                                      ) : (
                                        <GitBranch size={12.5} strokeWidth={1.7} className="muted" />
                                      )}
                                      <span className="ell grow">{pt.name}</span>
                                      {isSel && <Check size={12.5} strokeWidth={2.2} className="ok-t" />}
                                    </button>
                                  );
                                })}
                              </div>
                            );
                          }
                          const singlePart = pParts[0];
                          const singleFolder =
                            singlePart?.kind === 'folder' || !!p.repoIdentity?.startsWith('folder:');
                          const isSel = pid === p.projectId;
                          return (
                            <button
                              key={p.projectId}
                              type="button"
                              role="menuitem"
                              className={`nt-pop-item ${isSel ? 'on' : ''}`}
                              onClick={() => {
                                setPid(p.projectId);
                                setPartId(singlePart?.partId ?? '');
                                setLastNewEnv(p.projectId);
                                const defLoc =
                                  singlePart?.locations.find((l) => l.isDefault) ?? singlePart?.locations[0];
                                if (defLoc) setMachineId(defLoc.machineId);
                                setOpenMenu(null);
                              }}
                            >
                              {singleFolder ? (
                                <WorkbenchIcon name="Folder" size={12.5} className="muted" />
                              ) : (
                                <GitBranch size={12.5} strokeWidth={1.7} className="muted" />
                              )}
                              <span className="ell grow">{p.displayName}</span>
                              {isSel && <Check size={12.5} strokeWidth={2.2} className="ok-t" />}
                            </button>
                          );
                        })}
                        {onAddProject && (
                          <>
                            <div className="nt-pop-div" />
                            <button
                              type="button"
                              role="menuitem"
                              className="nt-pop-item muted"
                              onClick={() => {
                                setOpenMenu(null);
                                onAddProject();
                              }}
                            >
                              <Plus size={12.5} strokeWidth={1.7} className="muted" />
                              <span className="ell grow">添加项目…</span>
                            </button>
                          </>
                        )}
                      </div>
                    )}
                  </div>
                )}

                {m === 'pa' && (
                  <span className="muted ell" style={{ fontSize: 12 }}>Hebi8 主对话 · 支持跨对话引用</span>
                )}

                {execMachines.length > 1 && selectedMachine && (
                  <div className="relpos">
                    <button
                      type="button"
                      className={`nt-ctx-mach ${openMenu === 'machine' ? 'open' : ''}`}
                      onClick={() => setOpenMenu(openMenu === 'machine' ? null : 'machine')}
                      title="切换执行节点"
                      aria-label="选择执行节点"
                    >
                      <DeviceRoleIcon
                        machine={selectedMachine}
                        isActiveDuty={selectedMachine.machineId === activeDutyId}
                        isCurrentDevice={selectedMachine.machineId === effectiveLocalId}
                        size={11.5}
                      />
                      <span className="ell">{selectedMachine.displayAlias || cleanMachineName(selectedMachine)}</span>
                      <ChevronDown size={10} strokeWidth={1.8} />
                    </button>
                    {openMenu === 'machine' && (
                      <div className="nt-pop" role="menu" style={{ left: 0, top: 'calc(100% + 6px)' }}>
                        <div className="nt-pop-hd">执行节点</div>
                        {execMachines.map((mach) => {
                          const disabledByPart =
                            m === 'project' && boundMachineSet.size > 0 && !boundMachineSet.has(mach.machineId);
                          return (
                            <button
                              key={mach.machineId}
                              type="button"
                              role="menuitem"
                              className={`nt-pop-item ${mach.machineId === selectedMachine.machineId ? 'on' : ''}`}
                              disabled={disabledByPart}
                              title={disabledByPart ? '该项目未绑定此设备的目录' : undefined}
                              onClick={() => {
                                setMachineId(mach.machineId);
                                setOpenMenu(null);
                              }}
                            >
                              <DeviceRoleIcon
                                machine={mach}
                                isActiveDuty={mach.machineId === activeDutyId}
                                isCurrentDevice={mach.machineId === effectiveLocalId}
                                size={13}
                              />
                              <span className="ell grow">{mach.displayAlias || cleanMachineName(mach)}</span>
                              {mach.status !== 'online' && <span className="faint" style={{ fontSize: 11 }}>离线</span>}
                              {disabledByPart && <span className="faint" style={{ fontSize: 11 }}>未绑定</span>}
                              {mach.machineId === selectedMachine.machineId && (
                                <Check size={12.5} strokeWidth={2.2} className="ok-t" />
                              )}
                            </button>
                          );
                        })}
                      </div>
                    )}
                  </div>
                )}
              </div>

              {/* Right context controls: optional project source attachment, pending MCP pills + fixed "Worktree" label */}
              <div className="nt-ctx-right">
                {m !== 'pa' && mcps.length > 0 && (
                  <div className="nt-mcp-pills" aria-label="待挂载 MCP">
                    {mcps.map((name) => (
                      <span className="nt-mcp-pill" key={name} title={`创建后挂载 MCP: ${name}`}>
                        <span className="mono ell">@mcp:{name}</span>
                        <button
                          type="button"
                          className="nt-mcp-pill-x"
                          aria-label={`移除 MCP ${name}`}
                          onClick={() => setMcps((cur) => cur.filter((x) => x !== name))}
                        >
                          <X size={10} strokeWidth={2} />
                        </button>
                      </span>
                    ))}
                  </div>
                )}
                {attachSourceControl}
                {m === 'project' && !isPlainFolder && (
                  <label
                    className={`nt-wt-toggle ${useWorktree ? 'on' : ''}`}
                    title={
                      useWorktree
                        ? '已开启 Worktree 隔离；完成后由 Hebi8/Orbit 自动打包交付改动'
                        : '未开启 Worktree；与当前项目目录文件直接保持同步'
                    }
                  >
                    <input
                      type="checkbox"
                      checked={useWorktree}
                      onChange={(e) => setUseWorktree(e.target.checked)}
                    />
                    <span className="nt-wt-track" aria-hidden="true">
                      <span className="nt-wt-thumb" />
                    </span>
                    <span className="nt-wt-lbl">Worktree</span>
                  </label>
                )}
              </div>
            </div>

            {/* Unified site-wide Composer with indicatorMode="quota" */}
            <Composer
              standalone
              indicatorMode="quota"
              voiceScopeKey="new-thread"
              voiceDraftKey="new-thread"
              voiceProject={project ?? null}
              onVoiceSubmit={sendVoice}
              value={text}
              onChange={setText}
              onSubmit={send}
              placeholder={copy.placeholder}
              autoFocus
              textareaRef={taRef}
              canSend={canSend}
              submitting={submit.isPending}
              controlsDisabled={!machineHasReadyAgent}
              availableAdapters={readyAdaptersOnMachine}
              adapterOptions={machineAdapterScope.options}
              effectiveAdapter={activeAdapterId}
              onAdapterChange={handleAdapterChange}
              activeProbe={activeProbe}
              effectiveModel={model}
              modelChoices={modelChoices}
              onModelChange={handleModelChange}
              effectiveEffort={effort}
              effortChoices={effortChoices}
              onEffortChange={handleEffortChange}
              effectiveMode={effectivePermMode}
              modeChoices={modeChoices}
              onModeChange={handleModeChange}
              refIds={refIds}
              onRefIdsChange={setRefIds}
              attachments={attachments}
              onAttachmentsChange={setAttachments}
              onUploadingChange={setUploadingMedia}
              projects={boot.projects}
              machines={boot.machines}
              machineId={selectedMachine?.machineId}
              availableMcps={selectedMachine?.availableMcps ?? []}
              selectedMcps={m === 'pa' ? [] : mcps}
              onToggleMcp={m === 'pa' ? undefined : (name) => setMcps((cur) => toggleMCPName(cur, name))}
              refProminent={m === 'pa'}
              chipsSlot={sourceChips}
            />
          </div>

          <div className="nt-starters" hidden={resting} inert={resting}>
            <div className="nt-starters-lbl">可以这样开场</div>
            <div className="starter-list">
              {copy.starters.map((s) => (
                <button
                  type="button"
                  key={s}
                  className="starter-btn"
                  onClick={() => {
                    setText(s);
                    taRef.current?.focus();
                  }}
                >
                  <span className="ell">{s}</span>
                  <ArrowRight size={13} strokeWidth={1.6} className="arr" />
                </button>
              ))}
            </div>
          </div>
        </div>
      </div>
    </main>
  );
}
