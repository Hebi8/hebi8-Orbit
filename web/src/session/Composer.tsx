import { useCallback, useEffect, useMemo, useRef, useState, useSyncExternalStore, type ReactNode, type RefObject } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Check, Pencil } from 'lucide-react';
import type {
  AgentModeOption,
  AgentProbe,
  AgentSlashCommand,
  AnnotationView,
  ChildTaskView,
  ContextUsage,
  FollowupMode,
  MachineView,
  PendingInput,
  ProjectView,
  PromptAttachment,
  SessionAdapter,
  TaskSummary,
  TaskTimelineResponse,
  TaskTokenUsageSummary,
  VoiceInterruptNote,
  VoiceStreamNote,
} from '../generated/protocol';
import { SessionAdapterValues } from '../generated/protocol';
import { updateTaskMCPsSerialized, useTaskMCPsPending } from '../hooks/queries';
import { STAGE2_LABELS, shouldArmStoppingForAttempt } from '../lib/commandReceipts';
import { composerDrafts } from '../lib/drafts';
import { SendUpIcon, StopSquareIcon } from '../components/Icons';
import { useCompanionIdentity } from '../components/CompanionIdentity';
import { TaskRefChips } from '../components/TaskRefPicker';
import {
  defaultModeFor,
  findAgentProbe,
  isFullBypassMode,
  nextModeOverrideAfterSend,
  probeEfforts,
  probeModels,
  probeModes,
  resolveModeSelection,
} from '../lib/agentCaps';
import { api, errMsg } from '../lib/api';
import { loadComposerPrefs, pickRememberedRuntime, updateComposerPrefs } from '../lib/composerPrefs';
import { PA_PROJECT_ID, isTaskBusy } from '../lib/format';
import { useImeGuard } from '../lib/ime';
import {
  formatMCPNamesCSV,
  parseMCPNamesCSV,
  resolveMachineAvailableMCPs,
  toggleMCPName,
} from '../lib/mcp';
import {
  composeHumanPromptWithBlocks,
  reviewPointsStore,
  useStagedReviewPoints,
  type StagedReviewPoint,
} from '../lib/humanPromptBlocks';
import {
  orbitUiStore,
  useStagedOrbitUiAdjustments,
  type StagedOrbitUiAdjustment,
} from '../lib/orbitUi';
import type { VoiceCallSubmitResult, VoiceReplyCandidate } from '../lib/voiceCall';
import { useResting, toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import {
  useComposerAutoGrow,
  usePromptAttachmentUploader,
  type ComposerIndicatorMode,
} from './ComposerControls';
import { ComposerView } from './ComposerView';
import {
  RunningActionControls,
  resolveRunningFollowupMode,
  runningComposerPlaceholder,
  type RunningSendMode,
} from './RunningActionControls';
import { ComposerAttachChips } from './TimelineContextBars';

export { useComposerAutoGrow, type ComposerIndicatorMode };

export interface SessionComposerProps {
  standalone?: false;
  task: TaskSummary | ChildTaskView;
  waitingForTimeline?: boolean;
  busEnabled?: boolean;
  editing: PendingInput | null;
  needsVerifyAttemptId?: string;
  onEditDone: () => void;
  openAnnotations?: AnnotationView[];
  runtimeConfig?: Record<string, string>;
  contextUsage?: ContextUsage | null;
  tokenUsage?: TaskTokenUsageSummary | null;
  commands?: AgentSlashCommand[];
  commandsAdapter?: string;
  indicatorMode?: ComposerIndicatorMode;
  machines?: MachineView[];
  projects?: ProjectView[];
  machineId?: string;
  availableMcps?: readonly string[];
  runningAttemptMcps?: readonly string[];
  compact?: boolean;
  inDrawer?: boolean;
  placeholder?: string;
  topSlot?: (appendDraft?: (text: string) => void) => ReactNode;
  onOpenReview?: () => void;
  changedPaths?: readonly string[];
  getInitialVoiceReplies?: () => VoiceReplyCandidate[];
  getVoiceBaselineSeq?: () => number;
}

export interface StandaloneComposerProps {
  standalone: true;
  value: string;
  onChange: (value: string) => void;
  onSubmit: () => void;
  placeholder?: string;
  autoFocus?: boolean;
  textareaRef?: RefObject<HTMLTextAreaElement | null>;
  canSend: boolean;
  submitting?: boolean;
  controlsDisabled?: boolean;
  indicatorMode?: ComposerIndicatorMode;
  contextUsage?: ContextUsage | null;
  availableAdapters: readonly SessionAdapter[];
  effectiveAdapter: SessionAdapter | '';
  onAdapterChange: (adapter: SessionAdapter) => void;
  activeProbe?: AgentProbe;
  effectiveModel: string;
  modelChoices: readonly string[];
  onModelChange: (model: string) => void;
  effectiveEffort: string;
  effortChoices: readonly string[];
  onEffortChange: (effort: string) => void;
  effectiveMode: string;
  modeChoices: readonly AgentModeOption[];
  onModeChange: (mode: string) => void;
  refIds: string[];
  onRefIdsChange: (ids: string[]) => void;
  attachments?: PromptAttachment[];
  onAttachmentsChange?: (attachments: PromptAttachment[]) => void;
  onUploadingChange?: (uploading: boolean) => void;
  projects?: readonly ProjectView[];
  machines?: readonly MachineView[];
  machineId?: string;
  availableMcps?: readonly string[];
  selectedMcps?: readonly string[];
  onToggleMcp?: (name: string) => void;
  refProminent?: boolean;
  chipsSlot?: ReactNode;
  topSlot?: ReactNode;
  voiceScopeKey?: string;
  voiceDraftKey?: string;
  voiceProject?: ProjectView | null;
  onVoiceSubmit?: (
    text: string,
    callGen: number,
    voiceInterrupt?: VoiceInterruptNote,
    voiceStream?: VoiceStreamNote,
    attachments?: PromptAttachment[],
  ) => Promise<VoiceCallSubmitResult> | VoiceCallSubmitResult;
}

export type ComposerProps = SessionComposerProps | StandaloneComposerProps;

function StandaloneComposer(props: StandaloneComposerProps) {
  const internalRef = useRef<HTMLTextAreaElement | null>(null);
  const taRef = props.textareaRef ?? internalRef;
  const ime = useImeGuard();
  const attachments = props.attachments ?? [];
  const attachmentsRef = useRef(attachments);
  attachmentsRef.current = attachments;
  const onAttachmentsChange = props.onAttachmentsChange;
  const { uploadingNames, handleUploadFiles, handleRemoveAttachment } = usePromptAttachmentUploader({
    enabled: Boolean(onAttachmentsChange),
    getAttachments: () => attachmentsRef.current,
    setAttachments: (next) => {
      attachmentsRef.current = next;
      onAttachmentsChange?.(next);
    },
    onUploadingChange: props.onUploadingChange,
  });

  const canSend = props.canSend && uploadingNames.length === 0;
  const actionSlot = (
    <button
      type="button"
      className={`send-icon-btn ${canSend ? 'is-ready' : 'is-idle'}`}
      disabled={!canSend}
      title="发送 (Enter)"
      aria-label="发送"
      onClick={props.onSubmit}
    >
      {props.submitting ? <span className="spin" /> : <SendUpIcon size={14} />}
    </button>
  );

  return (
    <ComposerView
      standalone
      topSlot={props.topSlot}
      chipsRow={
        <>
          {props.refIds.length > 0 && (
            <TaskRefChips
              selectedIds={props.refIds}
              onRemove={(id) => props.onRefIdsChange(props.refIds.filter((x) => x !== id))}
              projects={props.projects}
            />
          )}
          {props.chipsSlot}
        </>
      }
      value={props.value}
      placeholder={props.placeholder ?? ''}
      autoFocus={props.autoFocus}
      textareaRef={taRef}
      onChange={props.onChange}
      onInput={ime.onInput}
      onCompositionStart={ime.onCompositionStart}
      onCompositionEnd={ime.onCompositionEnd}
      onKeyUp={ime.onKeyUp}
      isImeKeyEvent={ime.isImeEnter}
      onKeyDown={(e) => {
        if (ime.isImeEnter(e)) return;
        if (e.key === 'Enter' && !e.shiftKey) {
          e.preventDefault();
          if (canSend) props.onSubmit();
        }
      }}
      refIds={props.refIds}
      onRefIdsChange={props.onRefIdsChange}
      availableMcps={props.availableMcps ?? resolveMachineAvailableMCPs(props.machines, props.machineId)}
      attachedMcps={props.selectedMcps ?? []}
      hideMcps={!props.onToggleMcp}
      onToggleMcp={props.onToggleMcp}
      attachments={attachments}
      uploadingNames={uploadingNames}
      onUploadFiles={onAttachmentsChange ? handleUploadFiles : undefined}
      onRemoveAttachment={onAttachmentsChange ? handleRemoveAttachment : undefined}
      hideMedia={!onAttachmentsChange}
      projects={props.projects}
      machines={props.machines}
      machineId={props.machineId}
      refProminent={props.refProminent}
      controlsDisabled={props.controlsDisabled}
      availableAdapters={props.availableAdapters}
      effectiveAdapter={props.effectiveAdapter}
      onAdapterChange={props.onAdapterChange}
      activeProbe={props.activeProbe}
      effectiveModel={props.effectiveModel}
      modelChoices={props.modelChoices}
      onModelChange={props.onModelChange}
      effectiveEffort={props.effectiveEffort}
      effortChoices={props.effortChoices}
      onEffortChange={props.onEffortChange}
      effectiveMode={props.effectiveMode}
      modeChoices={props.modeChoices}
      onModeChange={props.onModeChange}
      indicatorMode={props.indicatorMode ?? 'quota'}
      contextUsage={props.contextUsage}
      actionSlot={actionSlot}
      voiceScopeKey={props.voiceScopeKey}
      voiceDraftKey={props.voiceDraftKey}
      voiceProject={props.voiceProject}
      voiceCallTaskId={null}
      voiceCallBusy={Boolean(props.submitting)}
      onVoiceSubmit={props.onVoiceSubmit}
    />
  );
}

function SessionComposer({
  task,
  waitingForTimeline = false,
  editing,
  needsVerifyAttemptId,
  onEditDone,
  openAnnotations = [],
  runtimeConfig,
  contextUsage,
  tokenUsage,
  commands,
  commandsAdapter,
  indicatorMode = 'context',
  machines = [],
  projects = [],
  machineId,
  availableMcps: availableMcpsProp,
  runningAttemptMcps,
  compact = false,
  inDrawer = false,
  placeholder: placeholderProp,
  topSlot,
  onOpenReview,
  changedPaths,
  getInitialVoiceReplies,
  getVoiceBaselineSeq,
}: SessionComposerProps) {
  const qc = useQueryClient();
  const ime = useImeGuard();
  const resting = useResting();
  const remember = useWorkbenchStore((s) => s.rememberPrompt);
  const clearDeselected = useWorkbenchStore((s) => s.clearDeselectedAnnotations);
  const draftKey = task.taskId;
  // A failed send can restore the draft after this task was closed and reopened.
  const draft = useSyncExternalStore(
    useCallback((notify) => composerDrafts.subscribe(draftKey, notify), [draftKey]),
    () => composerDrafts.get(draftKey),
  );
  const stagedUi = useStagedOrbitUiAdjustments(task.taskId);
  const stagedReviewPoints = useStagedReviewPoints(task.taskId);
  const [editText, setEditText] = useState('');
  const text = editing ? editText : draft.text;
  const refIds = draft.refIds;
  const mediaAttachments = useMemo(() => draft.attachments ?? [], [draft.attachments]);
  const [adapterOverride, setAdapterOverride] = useState<string>('');
  const [modelOverride, setModelOverride] = useState<string>('');
  const [effortOverride, setEffortOverride] = useState<string>('');
  const [modeOverride, setModeOverride] = useState<string>('');
  const [runningSendMode, setRunningSendMode] = useState<RunningSendMode>('inject');
  const saveText = (value: string) => {
    composerDrafts.set(draftKey, { ...composerDrafts.get(draftKey), text: value });
  };
  const setRefIds = (value: string[]) => {
    composerDrafts.set(draftKey, { ...composerDrafts.get(draftKey), refIds: value });
  };
  const taRef = useRef<HTMLTextAreaElement | null>(null);
  const activeTaskIdRef = useRef(task.taskId);
  activeTaskIdRef.current = task.taskId;
  const activeDraftKeyRef = useRef(draftKey);
  activeDraftKeyRef.current = draftKey;
  const editingRef = useRef(Boolean(editing));
  editingRef.current = Boolean(editing);
  const { uploadingNames, handleUploadFiles, handleRemoveAttachment } = usePromptAttachmentUploader({
    getAttachments: () => composerDrafts.get(activeDraftKeyRef.current).attachments ?? [],
    setAttachments: (next) => {
      const k = activeDraftKeyRef.current;
      composerDrafts.set(k, { ...composerDrafts.get(k), attachments: next });
    },
  });

  useEffect(() => {
    const flushDomDraft = () => {
      if (editingRef.current) return;
      const domVal = taRef.current?.value;
      if (!domVal) return;
      const key = activeDraftKeyRef.current;
      const stored = composerDrafts.get(key);
      if (domVal !== stored.text) {
        composerDrafts.set(key, { ...stored, text: domVal });
      }
    };
    window.addEventListener('pagehide', flushDomDraft);
    window.addEventListener('beforeunload', flushDomDraft);
    return () => {
      window.removeEventListener('pagehide', flushDomDraft);
      window.removeEventListener('beforeunload', flushDomDraft);
    };
  }, []);
  const busy = isTaskBusy(task);
  const isPA = task.projectId === PA_PROJECT_ID;

  const taskAdapter = (task.preferredAdapter || 'agy') as SessionAdapter;
  const availableAdapters = useMemo(() => {
    const list: SessionAdapter[] = [];
    const seen = new Set<string>();
    for (const mach of machines) {
      if (mach.transportMode === 'ssh_outbound') continue;
      for (const ag of mach.agents ?? []) {
        if (
          ag.state === 'ready' &&
          ag.enabled &&
          (SessionAdapterValues as readonly string[]).includes(ag.adapter) &&
          !seen.has(ag.adapter)
        ) {
          seen.add(ag.adapter);
          list.push(ag.adapter as SessionAdapter);
        }
      }
      for (const adp of mach.adapters ?? []) {
        if ((SessionAdapterValues as readonly string[]).includes(adp) && !seen.has(adp)) {
          seen.add(adp);
          list.push(adp as SessionAdapter);
        }
      }
    }
    if ((SessionAdapterValues as readonly string[]).includes(taskAdapter) && !seen.has(taskAdapter)) {
      list.unshift(taskAdapter);
    }
    if (list.length === 0) list.push('agy');
    return list;
  }, [machines, taskAdapter]);

  const effectiveAdapter = (adapterOverride || taskAdapter) as SessionAdapter;
  const activeProbe = useMemo(
    () => findAgentProbe(machines, machineId, effectiveAdapter),
    [machines, machineId, effectiveAdapter],
  );

  const persistedSameAdapter = effectiveAdapter === taskAdapter;
  const persistedModel = persistedSameAdapter ? (runtimeConfig?.model ?? '') : '';
  const persistedEffort = persistedSameAdapter
    ? (runtimeConfig?.thought_level || runtimeConfig?.effort || runtimeConfig?.reasoning_effort || '')
    : '';
  const persistedMode =
    persistedSameAdapter && !(effectiveAdapter !== 'agy' && isFullBypassMode(runtimeConfig?.mode))
      ? (runtimeConfig?.mode ?? '')
      : '';
  const effectiveModel = modelOverride || persistedModel || activeProbe?.defaultModel || '';
  const effectiveEffort = effortOverride || persistedEffort || activeProbe?.defaultEffort || '';
  const effectiveMode =
    modeOverride ||
    persistedMode ||
    defaultModeFor(activeProbe, effectiveAdapter, isPA);

  const effectiveAvailableMcps = useMemo(
    () => (availableMcpsProp !== undefined ? [...availableMcpsProp] : resolveMachineAvailableMCPs(machines, machineId)),
    [availableMcpsProp, machines, machineId],
  );
  const persistedMcps = useMemo(() => parseMCPNamesCSV(runtimeConfig?.mcps), [runtimeConfig?.mcps]);
  const persistedMcpCSV = useMemo(() => formatMCPNamesCSV(persistedMcps), [persistedMcps]);
  const runningMcpCSV = useMemo(
    () => (runningAttemptMcps !== undefined ? formatMCPNamesCSV(runningAttemptMcps) : persistedMcpCSV),
    [runningAttemptMcps, persistedMcpCSV],
  );
  const mcpUpdating = useTaskMCPsPending(task.taskId);
  const hasRunningMcpMismatch = busy && persistedMcpCSV !== runningMcpCSV;

  const hasAdapterChange = Boolean(adapterOverride && adapterOverride !== taskAdapter);
  const hasModelChange = Boolean(modelOverride && modelOverride !== persistedModel);
  const hasEffortChange = Boolean(effortOverride && effortOverride !== persistedEffort);
  const hasModeChange = Boolean(modeOverride && modeOverride !== persistedMode);

  useEffect(() => {
    if (adapterOverride && adapterOverride === taskAdapter) setAdapterOverride('');
  }, [adapterOverride, taskAdapter]);
  useEffect(() => {
    if (modelOverride && persistedModel && modelOverride === persistedModel) setModelOverride('');
  }, [modelOverride, persistedModel]);
  useEffect(() => {
    if (effortOverride && persistedEffort && effortOverride === persistedEffort) setEffortOverride('');
  }, [effortOverride, persistedEffort]);

  const modelChoices = useMemo(
    () => probeModels(activeProbe, effectiveAdapter, effectiveModel),
    [activeProbe, effectiveAdapter, effectiveModel],
  );
  const effortChoices = useMemo(
    () => probeEfforts(activeProbe, effectiveEffort),
    [activeProbe, effectiveEffort],
  );
  const modeChoices = useMemo(
    () => probeModes(activeProbe, effectiveAdapter, effectiveMode),
    [activeProbe, effectiveAdapter, effectiveMode],
  );

  useEffect(() => {
    setAdapterOverride('');
    setModelOverride('');
    setEffortOverride('');
    setModeOverride('');
    setRunningSendMode('inject');
  }, [task.taskId, needsVerifyAttemptId]);

  function appendDraft(prompt: string) {
    const current = composerDrafts.get(draftKey).text;
    if (current !== prompt && !current.endsWith('\n' + prompt)) {
      saveText(current + (current && !current.endsWith('\n') ? '\n' : '') + prompt);
    }
    taRef.current?.focus();
  }

  useEffect(() => {
    if (editing) {
      setEditText(editing.body);
      requestAnimationFrame(() => taRef.current?.focus());
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [editing?.inputId]);

  const setDraft = (v: string) => {
    if (editing) setEditText(v);
    else saveText(v);
  };

  const refresh = (
    targetTaskId = task.taskId,
    targetParentId = task.parentTaskId,
    targetProjectId = task.projectId,
  ) => {
    void qc.invalidateQueries({ queryKey: ['task-timeline', targetTaskId] });
    void qc.invalidateQueries({ queryKey: ['task-review', targetTaskId] });
    void qc.invalidateQueries({ queryKey: ['task-review-diff', targetTaskId] });
    if (targetParentId) {
      void qc.invalidateQueries({ queryKey: ['task-timeline', targetParentId] });
      void qc.invalidateQueries({ queryKey: ['task-children', targetParentId] });
    }
    void qc.invalidateQueries({ queryKey: ['task-children', targetTaskId] });
    void qc.invalidateQueries({ queryKey: ['project-tasks', targetProjectId] });
    void qc.invalidateQueries({ queryKey: ['all-tasks'] });
    void qc.invalidateQueries({ queryKey: ['delivery'] });
    void qc.invalidateQueries({ queryKey: ['global-artifacts'] });
    if (targetProjectId === PA_PROJECT_ID) {
      void qc.invalidateQueries({ queryKey: ['hebi8-main'] });
      void qc.invalidateQueries({ queryKey: ['hebi8-inbox'] });
    }
    void qc.invalidateQueries({ queryKey: ['bootstrap'] });
  };

  const finishEdit = () => {
    setEditText('');
    onEditDone();
  };

  const buildRuntimePayload = () => {
    const cfg: Record<string, string> = {};
    if (hasModelChange) cfg.model = modelOverride;
    if (hasEffortChange) cfg.thought_level = effortOverride;
    if (hasModeChange) cfg.mode = modeOverride;
    const explicitFullPermission = hasModeChange && isFullBypassMode(modeOverride) ? true : undefined;
    return {
      adapter: hasAdapterChange ? (adapterOverride as SessionAdapter) : undefined,
      config: Object.keys(cfg).length > 0 ? cfg : undefined,
      explicitFullPermission,
    };
  };

  const handleToggleMcp = (mcpName: string) => {
    if (resting || waitingForTimeline || editing || isPA) return;
    void updateTaskMCPsSerialized(
      qc,
      task.taskId,
      (cur) => toggleMCPName(cur, mcpName),
      persistedMcps,
    );
  };

  const saveEdit = useMutation({
    mutationFn: (v: {
      submittedTaskId: string;
      submittedParentId?: string;
      submittedProjectId: string;
      inputId: string;
      body: string;
    }) => api.updateQueueInput(v.submittedTaskId, v.inputId, v.body),
    onSuccess: (pi, v) => {
      remember(`inp:${pi.inputId}`, pi.body);
      toast('已更新');
      refresh(v.submittedTaskId, v.submittedParentId, v.submittedProjectId);
      if (activeTaskIdRef.current === v.submittedTaskId) {
        finishEdit();
      }
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });

  const followup = useMutation({
    mutationFn: (v: {
      submittedTaskId: string;
      submittedParentId?: string;
      submittedProjectId: string;
      message: string;
      mode: FollowupMode;
      deferToNextTurn?: boolean;
      voiceMode?: boolean;
      voiceInterrupt?: VoiceInterruptNote;
      voiceStream?: VoiceStreamNote;
      runtime: ReturnType<typeof buildRuntimePayload>;
      attachments?: PromptAttachment[];
      referencedTaskIds?: string[];
      verifiedSite?: boolean;
      verifiedAttemptId?: string;
      stagedUiSnapshot?: readonly StagedOrbitUiAdjustment[];
      stagedReviewSnapshot?: readonly StagedReviewPoint[];
    }) => {
      return api.followup(v.submittedTaskId, {
        message: v.message,
        mode: v.mode,
        deferToNextTurn: v.deferToNextTurn,
        voiceMode: v.voiceMode,
        voiceInterrupt: v.voiceInterrupt,
        voiceStream: v.voiceStream,
        ...v.runtime,
        attachments: v.attachments && v.attachments.length > 0 ? v.attachments : undefined,
        referencedTaskIds: v.referencedTaskIds && v.referencedTaskIds.length > 0 ? v.referencedTaskIds : undefined,
        verifiedSite: v.verifiedSite,
        verifiedAttemptId: v.verifiedAttemptId,
      });
    },
    onMutate: (v) => {
      const submitted = v.voiceMode ? null : composerDrafts.get(v.submittedTaskId);
      if (!v.voiceMode) {
        composerDrafts.clear(v.submittedTaskId);
        if (v.stagedUiSnapshot && v.stagedUiSnapshot.length > 0) {
          orbitUiStore.clearStaged(v.submittedTaskId);
        }
        if (v.stagedReviewSnapshot && v.stagedReviewSnapshot.length > 0) {
          reviewPointsStore.clear(v.submittedTaskId);
        }
      }
      if (activeTaskIdRef.current === v.submittedTaskId) {
        setModeOverride((cur) => nextModeOverrideAfterSend(cur, effectiveAdapter));
      }
      const now = Date.now();
      const skipOptimistic = v.voiceStream?.stage === 'commit' && !v.message.trim();
      const inputId = skipOptimistic ? '' : 'optimistic-' + now;
      const key = ['task-timeline', v.submittedTaskId];
      void qc.cancelQueries({ queryKey: key, exact: true });
      if (!skipOptimistic) {
        qc.setQueryData<TaskTimelineResponse>(key, (tl) => {
          if (!tl) return;
          const payload: Record<string, unknown> = { mode: v.mode };
          if (v.voiceMode) payload.voiceMode = true;
          if (v.attachments && v.attachments.length > 0) payload.attachments = v.attachments;
          const input: PendingInput = {
            inputId, taskId: v.submittedTaskId, projectId: v.submittedProjectId, kind: 'followup',
            source: 'human', body: v.message, payload, state: 'queued',
            position: (tl.pendingInputs.at(-1)?.position ?? 0) + 1, createdAt: now, updatedAt: now,
          };
          return { ...tl, pendingInputs: [...tl.pendingInputs, input] };
        });
      }
      return {
        submitted,
        stagedUiSnapshot: v.stagedUiSnapshot,
        stagedReviewSnapshot: v.stagedReviewSnapshot,
        inputId,
        key,
      };
    },
    onSuccess: (res, v, optimistic) => {
      if (res.attempt) remember(`att:${res.attempt.attemptId}`, v.message);
      if (res.pendingInput) remember(`inp:${res.pendingInput.inputId}`, v.message);
      qc.setQueryData<TaskTimelineResponse>(optimistic.key, (tl) => {
        if (!tl || !tl.pendingInputs.some((input) => input.inputId === optimistic.inputId)) return;
        const pendingInputs = tl.pendingInputs.filter((input) => input.inputId !== optimistic.inputId);
        const alreadyInjected = Boolean(
          res.pendingInput && tl.inTurnInputs?.some((item) => item.inputId === res.pendingInput?.inputId),
        );
        if (
          res.pendingInput &&
          !alreadyInjected &&
          !pendingInputs.some((input) => input.inputId === res.pendingInput?.inputId)
        ) {
          pendingInputs.push(res.pendingInput);
        }
        const attempts = res.attempt && !tl.attempts.some((a) => a.attemptId === res.attempt?.attemptId)
          ? [...tl.attempts, res.attempt] : tl.attempts;
        return { ...tl, task: res.task, pendingInputs, attempts };
      });
      if (activeTaskIdRef.current === v.submittedTaskId) {
        setRunningSendMode('inject');
      }
      const isPASubmission = v.submittedProjectId === PA_PROJECT_ID;
      if (res.dispatched === false && !res.pendingInput && v.voiceStream?.stage !== 'commit') {
        toast(STAGE2_LABELS.queuedUndispatched);
      } else if (res.pendingInput && v.mode === 'queue' && !isPASubmission) {
        toast('已留到下轮，本轮结束后发出');
      } else if (v.mode === 'steer') {
        toast(STAGE2_LABELS.steerQueued);
      }
      refresh(v.submittedTaskId, v.submittedParentId, v.submittedProjectId);
    },
    onError: (e, v, optimistic) => {
      if (optimistic) {
        qc.setQueryData<TaskTimelineResponse>(optimistic.key, (tl) => tl && ({
          ...tl, pendingInputs: tl.pendingInputs.filter((input) => input.inputId !== optimistic.inputId),
        }));
        const draft = composerDrafts.get(v.submittedTaskId);
        if (optimistic.submitted && !draft.text && !draft.refIds.length && !(draft.attachments?.length)) {
          composerDrafts.set(v.submittedTaskId, optimistic.submitted);
        }
        if (optimistic.stagedUiSnapshot && optimistic.stagedUiSnapshot.length > 0) {
          orbitUiStore.restoreStaged(v.submittedTaskId, optimistic.stagedUiSnapshot);
        }
        if (optimistic.stagedReviewSnapshot && optimistic.stagedReviewSnapshot.length > 0) {
          reviewPointsStore.restore(v.submittedTaskId, optimistic.stagedReviewSnapshot);
        }
      }
      if (v.voiceStream?.stage !== 'prefix') {
        toast(errMsg(e), 'err');
      }
    },
  });

  const dispatchAnns = useMutation({
    mutationFn: (v: {
      submittedTaskId: string;
      submittedParentId?: string;
      submittedProjectId: string;
      ids: string[];
      message: string;
      mode: FollowupMode;
      verifiedSite?: boolean;
      verifiedAttemptId?: string;
      stagedUiSnapshot?: readonly StagedOrbitUiAdjustment[];
      stagedReviewSnapshot?: readonly StagedReviewPoint[];
    }) =>
      api.dispatchAnnotations(v.submittedTaskId, {
        annotationIds: v.ids,
        message: v.message || undefined,
        mode: v.mode,
        verifiedSite: v.verifiedSite,
        verifiedAttemptId: v.verifiedAttemptId,
      }),
    onMutate: (v) => {
      const submitted = composerDrafts.get(v.submittedTaskId);
      if (v.stagedUiSnapshot && v.stagedUiSnapshot.length > 0) {
        orbitUiStore.clearStaged(v.submittedTaskId);
      }
      if (v.stagedReviewSnapshot && v.stagedReviewSnapshot.length > 0) {
        reviewPointsStore.clear(v.submittedTaskId);
      }
      return { submitted, stagedUiSnapshot: v.stagedUiSnapshot, stagedReviewSnapshot: v.stagedReviewSnapshot };
    },
    onSuccess: (res, v, ctx) => {
      clearDeselected(v.submittedTaskId);
      if (ctx) {
        composerDrafts.clearSubmitted(v.submittedTaskId, ctx.submitted);
      }
      if (res.pendingInput) toast(`已入队 · ${v.ids.length} 条批注`);
      else if (res.dispatched === false) toast(STAGE2_LABELS.queuedUndispatched);
      else if (res.attempt) toast(`已连同 ${v.ids.length} 条批注发出`);
      refresh(v.submittedTaskId, v.submittedParentId, v.submittedProjectId);
    },
    onError: (e, v, ctx) => {
      if (ctx?.stagedUiSnapshot && ctx.stagedUiSnapshot.length > 0) {
        orbitUiStore.restoreStaged(v.submittedTaskId, ctx.stagedUiSnapshot);
      }
      if (ctx?.stagedReviewSnapshot && ctx.stagedReviewSnapshot.length > 0) {
        reviewPointsStore.restore(v.submittedTaskId, ctx.stagedReviewSnapshot);
      }
      toast(errMsg(e), 'err');
    },
  });

  const activeAttemptId = task.activeAttemptId ?? null;
  const isStopping = useWorkbenchStore((s) => {
    if (!s.stoppingTaskIds[task.taskId]) return false;
    const pinned = s.stoppingAttemptByTask[task.taskId];
    if (pinned && activeAttemptId && pinned !== activeAttemptId) return false;
    return true;
  });
  const cancel = useMutation({
    mutationFn: async () => {
      const targetAttemptId = activeAttemptId;
      const res = await api.cancelTask(task.taskId, 'stopped from composer');
      return { res, targetAttemptId };
    },
    onSuccess: ({ res, targetAttemptId }) => {
      const immediate = (res as { immediateState?: string } | undefined)?.immediateState;
      const cached = qc.getQueryData<TaskTimelineResponse>(['task-timeline', task.taskId]);
      const curTaskState = immediate ?? cached?.task?.state ?? task.state;
      const curAttemptId = cached?.task?.activeAttemptId ?? task.activeAttemptId ?? null;
      const shouldArm = shouldArmStoppingForAttempt({
        targetAttemptId,
        currentAttemptId: curAttemptId,
        taskState: curTaskState,
        attempts: cached?.attempts,
      });
      if (!shouldArm) {
        useWorkbenchStore.getState().setTaskStopping(task.taskId, false, targetAttemptId);
        toast('已停止');
      } else {
        useWorkbenchStore.getState().setTaskStopping(task.taskId, true, targetAttemptId);
        toast(STAGE2_LABELS.stopping);
      }
      refresh();
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });

  const pending = followup.isPending || dispatchAnns.isPending || saveEdit.isPending || mcpUpdating;
  const uploading = uploadingNames.length > 0;
  const needsVerifyGate = !editing && !busy && !!needsVerifyAttemptId;
  const hasAnnotations = !editing && openAnnotations.length > 0;
  const hasMediaAttachments = !editing && mediaAttachments.length > 0;
  const hasStagedUi = !editing && stagedUi.length > 0;
  const hasReviewPoints = !editing && stagedReviewPoints.length > 0;
  const hasPayload = !uploading && (!!text.trim() || hasAnnotations || hasMediaAttachments || hasStagedUi || hasReviewPoints);
  const canInjectInTurn = !hasAnnotations && !hasMediaAttachments && !refIds.length &&
    !hasAdapterChange && !hasModelChange && !hasEffortChange && !hasModeChange &&
    !mcpUpdating && !hasRunningMcpMismatch;

  const submit = (explicitMode?: FollowupMode) => {
    const msg = text.trim();
    if (resting || pending || uploading || waitingForTimeline) return;
    const submittedTaskId = task.taskId;
    const submittedParentId = task.parentTaskId;
    const submittedProjectId = task.projectId;
    if (editing) {
      if (!msg) return;
      saveEdit.mutate({
        submittedTaskId,
        submittedParentId,
        submittedProjectId,
        inputId: editing.inputId,
        body: msg,
      });
      return;
    }
    if (!hasPayload) return;
    if (hasAnnotations && hasMediaAttachments) {
      toast('Review 批注暂不支持与媒体附件一起发送，请先移除附件或先发出批注', 'err');
      return;
    }
    const stagedUiSnapshot = orbitUiStore.getStaged(submittedTaskId);
    const stagedReviewSnapshot = reviewPointsStore.getStaged(submittedTaskId);
    const composedMessage = composeHumanPromptWithBlocks(msg, stagedUiSnapshot, stagedReviewSnapshot);
    const mode: FollowupMode = busy
      ? (explicitMode ?? (isPA ? (canInjectInTurn ? 'inject' : 'queue') : resolveRunningFollowupMode(runningSendMode, canInjectInTurn)))
      : 'queue';
    const submission = {
      submittedTaskId,
      submittedParentId,
      submittedProjectId,
      message: composedMessage,
      mode,
      deferToNextTurn: busy && mode === 'queue' ? true : undefined,
      verifiedSite: needsVerifyGate ? true : undefined,
      verifiedAttemptId: needsVerifyGate ? needsVerifyAttemptId : undefined,
      stagedUiSnapshot: stagedUiSnapshot.length > 0 ? stagedUiSnapshot : undefined,
      stagedReviewSnapshot: stagedReviewSnapshot.length > 0 ? stagedReviewSnapshot : undefined,
    };
    if (hasAnnotations) {
      dispatchAnns.mutate({ ...submission, ids: openAnnotations.map((a) => a.annotationId) });
      return;
    }
    const runtime = buildRuntimePayload();
    if (hasAdapterChange || hasModelChange || hasEffortChange || hasModeChange) {
      updateComposerPrefs(loadComposerPrefs(), effectiveAdapter, {
        ...(hasModelChange ? { model: modelOverride } : {}),
        ...(hasEffortChange ? { effort: effortOverride } : {}),
        ...(hasModeChange ? { mode: modeOverride } : {}),
      });
    }
    followup.mutate({
      ...submission,
      runtime,
      attachments: mediaAttachments.length > 0 ? mediaAttachments : undefined,
      referencedTaskIds: refIds.length > 0 ? refIds : undefined,
    });
  };

  const submitVoiceUtterance = useCallback(
    (utterance: string, _callGen?: number, voiceInterrupt?: VoiceInterruptNote, voiceStream?: VoiceStreamNote, voiceAttachments?: PromptAttachment[]) => {
      const msg = utterance.trim();
      const allowEmptyCommit = voiceStream?.stage === 'commit';
      if ((!msg && !allowEmptyCommit) || resting || waitingForTimeline || editing) return;
      if (needsVerifyGate) {
        toast('上一轮中途断了，请先手动查看工作区后再继续发送', 'err');
        return;
      }
      const hasVoiceAttachments = Boolean(voiceAttachments && voiceAttachments.length > 0);
      const mode: FollowupMode = hasVoiceAttachments
        ? (busy && !canInjectInTurn ? 'steer' : 'queue')
        : (canInjectInTurn ? 'inject' : (busy ? 'steer' : 'queue'));
      const runtime = buildRuntimePayload();
      return followup.mutateAsync({
        submittedTaskId: task.taskId,
        submittedParentId: task.parentTaskId,
        submittedProjectId: task.projectId,
        message: msg,
        mode,
        voiceMode: true,
        voiceInterrupt,
        voiceStream,
        attachments: hasVoiceAttachments ? voiceAttachments : undefined,
        runtime,
      }).then(() => undefined);
    },
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [
      resting,
      waitingForTimeline,
      editing,
      busy,
      canInjectInTurn,
      task.taskId,
      task.parentTaskId,
      task.projectId,
      needsVerifyGate,
      hasAdapterChange,
      hasModelChange,
      hasEffortChange,
      hasModeChange,
      adapterOverride,
      modelOverride,
      effortOverride,
      modeOverride,
    ],
  );

  const handleVoiceInterrupted = useCallback(() => {
    void qc.invalidateQueries({ queryKey: ['attempt-raw'] });
    refresh(task.taskId, task.parentTaskId, task.projectId);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [qc, task.taskId, task.parentTaskId, task.projectId]);

  const [compactingVoice, setCompactingVoice] = useState(false);
  const handleVoiceCompactContext = useCallback(async () => {
    if (
      resting ||
      waitingForTimeline ||
      editing ||
      busy ||
      pending ||
      compactingVoice ||
      needsVerifyGate
    ) {
      return;
    }
    setCompactingVoice(true);
    try {
      await api.followup(task.taskId, {
        message: '/compact',
        mode: 'queue',
      });
      toast('已触发 /compact 压缩上下文，完成后语音首响将恢复轻快');
      refresh(task.taskId, task.parentTaskId, task.projectId);
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setCompactingVoice(false);
    }
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [
    resting,
    waitingForTimeline,
    editing,
    busy,
    pending,
    compactingVoice,
    needsVerifyGate,
    task.taskId,
    task.parentTaskId,
    task.projectId,
  ]);

  const companion = useCompanionIdentity();
  let placeholder = placeholderProp ?? '发消息继续对话…';
  if (editing) placeholder = '编辑这条…';
  else if (busy && isPA) placeholder = `发消息给 ${companion.displayName}…`;
  else if (busy) placeholder = runningComposerPlaceholder(runningSendMode, canInjectInTurn);
  else if (isPA && !placeholderProp) placeholder = `问问 ${companion.displayName}，或输入 @ / /ref 引用对话上下文…`;

  const renderActionSlot = () => {
    if (waitingForTimeline) {
      return <button type="button" className="send-icon-btn is-idle" disabled aria-label="发送"><SendUpIcon size={14} /></button>;
    }
    if (editing) {
      return (
        <>
          <button type="button" className="btn ghost sm" onClick={finishEdit}>
            取消
          </button>
          <button
            type="button"
            className={`send-icon-btn ${text.trim() && !pending ? 'is-ready' : 'is-idle'}`}
            disabled={!text.trim() || pending}
            title="保存 (Enter)"
            aria-label="保存"
            onClick={() => submit()}
          >
            {saveEdit.isPending ? <span className="spin" /> : <Check size={14} strokeWidth={2} />}
          </button>
        </>
      );
    }

    if (busy) {
      if (isPA) {
        if (hasPayload) {
          const directMode: FollowupMode = canInjectInTurn ? 'inject' : 'queue';
          const canSend = !pending && !uploading;
          return (
            <button
              type="button"
              className={`send-icon-btn ${canSend ? 'is-ready' : 'is-idle'}`}
              disabled={!canSend}
              title="发送 (Enter)"
              aria-label="发送"
              onClick={() => submit(directMode)}
            >
              {pending ? <span className="spin" /> : <SendUpIcon size={14} />}
            </button>
          );
        }
        return (
          <>
            {isStopping && (
              <span className="receipt-stage2" role="status">
                {STAGE2_LABELS.stopping}
              </span>
            )}
            <button
              type="button"
              className="send-icon-btn is-stop"
              disabled={cancel.isPending || isStopping}
              title={isStopping ? STAGE2_LABELS.stopping : '停止当前轮'}
              aria-label={isStopping ? STAGE2_LABELS.stopping : '停止当前轮'}
              onClick={() => cancel.mutate()}
            >
              {cancel.isPending || isStopping ? <span className="spin" /> : <StopSquareIcon size={12} />}
            </button>
          </>
        );
      }
      return (
        <RunningActionControls
          hasPayload={hasPayload}
          canInjectInTurn={canInjectInTurn}
          selectedMode={runningSendMode}
          onSelectMode={setRunningSendMode}
          isStopping={isStopping}
          cancelPending={cancel.isPending}
          sendPending={pending}
          onCancel={() => cancel.mutate()}
          onSend={(mode) => submit(mode)}
        />
      );
    }

    const canSend = hasPayload && !pending && !uploading;
    return (
      <button
        type="button"
        className={`send-icon-btn ${canSend ? 'is-ready' : 'is-idle'}`}
        disabled={!canSend}
        title={
          hasAnnotations
            ? '连同 Review 批注一起发送 (Enter)'
            : hasReviewPoints
              ? '连同引用要点一起发送 (Enter)'
              : hasStagedUi
                ? '连同界面调整一起发送 (Enter)'
                : '发送 (Enter)'
        }
        aria-label="发送"
        onClick={() => submit()}
      >
        {pending ? <span className="spin" /> : <SendUpIcon size={14} />}
      </button>
    );
  };

  return (
    <ComposerView
      inDrawer={inDrawer}
      compact={compact}
      controlsDisabled={waitingForTimeline}
      editing={!!editing}
      editingScopeKey={editing ? `edit:${editing.inputId}` : undefined}
      topSlot={topSlot?.(editing ? undefined : appendDraft)}
      banners={
        <>
          {editing && (
            <div className="cbanner">
              <Pencil size={12} strokeWidth={1.6} /> 编辑中
              <span className="r">Esc 取消</span>
            </div>
          )}
          {needsVerifyGate && (
            <div className="cbanner">
              <span>上一轮中途断了，先看一眼工作区</span>
            </div>
          )}
        </>
      }
      attachRow={
        hasAnnotations || hasStagedUi || hasReviewPoints ? (
          <ComposerAttachChips
            taskId={task.taskId}
            openAnnotations={hasAnnotations ? openAnnotations : []}
            stagedUi={hasStagedUi ? stagedUi : []}
            stagedReviewPoints={hasReviewPoints ? stagedReviewPoints : []}
            onOpenReview={onOpenReview}
          />
        ) : undefined
      }
      chipsRow={
        !editing && refIds.length > 0 ? (
          <TaskRefChips
            selectedIds={refIds}
            onRemove={(id) => setRefIds(refIds.filter((x) => x !== id))}
            projects={projects}
          />
        ) : undefined
      }
      value={text}
      placeholder={placeholder}
      textareaRef={taRef}
      onChange={setDraft}
      onInput={ime.onInput}
      onCompositionStart={ime.onCompositionStart}
      onCompositionEnd={ime.onCompositionEnd}
      onKeyUp={ime.onKeyUp}
      isImeKeyEvent={ime.isImeEnter}
      onKeyDown={(e) => {
        if (ime.isImeEnter(e)) return;
        if (e.key === 'Escape' && editing) {
          e.preventDefault();
          e.stopPropagation();
          finishEdit();
          return;
        }
        if (e.key === 'Enter' && (e.metaKey || e.ctrlKey || (e.altKey && !e.shiftKey))) {
          e.preventDefault();
          submit('steer');
          return;
        }
        if (e.key === 'Enter' && !e.shiftKey) {
          e.preventDefault();
          submit();
        }
      }}
      availableMcps={effectiveAvailableMcps}
      attachedMcps={persistedMcps}
      onToggleMcp={handleToggleMcp}
      hideRef={!!editing}
      hideMcps={!!editing || isPA}
      hideMedia={!!editing}
      refIds={refIds}
      onRefIdsChange={setRefIds}
      attachments={mediaAttachments}
      uploadingNames={uploadingNames}
      onUploadFiles={handleUploadFiles}
      onRemoveAttachment={handleRemoveAttachment}
      projects={projects}
      machines={machines}
      machineId={machineId}
      currentTaskId={task.taskId}
      voiceScopeKey={
        editing
          ? `${task.taskId}:edit:${editing.inputId}`
          : `${task.taskId}:draft`
      }
      voiceDraftKey={!editing ? draftKey : undefined}
      voiceProject={projects.find((p) => p.projectId === task.projectId) ?? null}
      voiceTask={task}
      voiceChangedPaths={changedPaths}
      voiceCallTaskId={task.taskId}
      voiceCallBusy={busy || compactingVoice}
      getInitialVoiceReplies={getInitialVoiceReplies}
      getVoiceBaselineSeq={getVoiceBaselineSeq}
      onVoiceInterrupted={!editing ? handleVoiceInterrupted : undefined}
      onVoiceCompactContext={!editing ? handleVoiceCompactContext : undefined}
      onVoiceSubmit={!editing ? submitVoiceUtterance : undefined}
      refProminent={isPA}
      availableAdapters={availableAdapters}
      effectiveAdapter={effectiveAdapter}
      onAdapterChange={(next) => {
        if (next === taskAdapter) {
          setAdapterOverride('');
          setModelOverride('');
          setEffortOverride('');
          setModeOverride('');
          return;
        }
        setAdapterOverride(next);
        const remembered = pickRememberedRuntime(
          loadComposerPrefs(),
          next,
          findAgentProbe(machines, machineId, next),
        );
        setModelOverride(remembered.model);
        setEffortOverride(remembered.effort);
        setModeOverride(remembered.mode);
      }}
      activeProbe={activeProbe}
      commands={effectiveAdapter === (commandsAdapter || taskAdapter) ? commands : undefined}
      effectiveModel={effectiveModel}
      modelChoices={modelChoices}
      onModelChange={setModelOverride}
      effectiveEffort={effectiveEffort}
      effortChoices={effortChoices}
      onEffortChange={setEffortOverride}
      effectiveMode={effectiveMode}
      modeChoices={modeChoices}
      onModeChange={(next) =>
        setModeOverride(resolveModeSelection(next, persistedMode, activeProbe, effectiveAdapter))
      }
      indicatorMode={indicatorMode}
      contextUsage={contextUsage}
      tokenUsage={tokenUsage}
      actionSlot={renderActionSlot()}
    />
  );
}

export function Composer(props: ComposerProps) {
  if (props.standalone) {
    return <StandaloneComposer {...props} />;
  }
  return <SessionComposer {...props} />;
}
