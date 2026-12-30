import { useEffect, useMemo, useRef, useState, type ReactNode, type RefObject } from 'react';
import { createPortal } from 'react-dom';
import { ChevronDown, RefreshCw, SlidersHorizontal, X } from 'lucide-react';
import type {
  AgentModeOption,
  AgentProbe,
  AgentSlashCommand,
  ChildTaskView,
  ContextUsage,
  MachineView,
  ProjectView,
  PromptAttachment,
  SessionAdapter,
  TaskSummary,
  TaskTokenUsageSummary,
  VoiceInterruptNote,
  VoiceStreamNote,
} from '../generated/protocol';
import { useAllTasks, useMachines } from '../hooks/queries';
import { MediaAttachButton, MediaDraftChips } from '../components/MediaAttachments';
import { TaskRefButton, TaskRefChips } from '../components/TaskRefPicker';
import {
  ADAPTER_LABELS,
  classifyPermissionMode,
  defaultModeDisplayLabel,
  effortLabel,
  findAgentProbe,
  modeLabel,
} from '../lib/agentCaps';
import { detectInlineRefTrigger, stripInlineRefToken } from '../lib/inlineRefTrigger';
import { extractTransferFiles } from '../lib/mediaUpload';
import { navigate } from '../lib/router';
import type { VoiceCallSubmitResult, VoiceReplyCandidate } from '../lib/voiceCall';
import { useResting, toast } from '../store/useWorkbenchStore';
import {
  ContextUsageMeter,
  LodyTelemetryControl,
  PermissionGlyph,
  PermissionModeControl,
  QuotaMeterRow,
  useComposerAutoGrow,
  useCustomModelEditor,
  useMachineQuotaRefresh,
  type ComposerIndicatorMode,
} from './ComposerControls';
import {
  CUSTOM_MODEL_OPTION_VALUE,
  SETUP_ADAPTER_PREFIX,
  buildMachineModelOptions,
  settingsAgentDeepLink,
  type ComposerAdapterOption,
} from './composerMachineScope';
import { buildInlineRefOptions, InlineRefMenu, type InlineRefOption } from './InlineRefMenu';
import { matchingSlashCommands, SlashCommandMenu } from './SlashCommandMenu';
import { VoiceCallBar, VoiceCallButton } from './VoiceCallControls';
import { VoiceInputButton } from './VoiceInputButton';

export interface ComposerViewProps {
  standalone?: boolean;
  inDrawer?: boolean;
  compact?: boolean;
  editing?: boolean;
  editingScopeKey?: string;
  topSlot?: ReactNode;
  banners?: ReactNode;
  attachRow?: ReactNode;
  chipsRow?: ReactNode;
  value: string;
  placeholder: string;
  autoFocus?: boolean;
  textareaRef: RefObject<HTMLTextAreaElement | null>;
  onChange: (value: string) => void;
  onKeyDown: (e: React.KeyboardEvent<HTMLTextAreaElement>) => void;
  isImeKeyEvent: (e: React.KeyboardEvent<HTMLTextAreaElement>) => boolean;
  onKeyUp?: () => void;
  onInput?: (e: React.FormEvent<HTMLTextAreaElement>) => void;
  onCompositionStart?: () => void;
  onCompositionEnd?: () => void;
  availableMcps?: readonly string[];
  attachedMcps?: readonly string[];
  onToggleMcp?: (name: string) => void;
  hideRef?: boolean;
  hideMcps?: boolean;
  hideMedia?: boolean;
  refIds: string[];
  onRefIdsChange: (ids: string[]) => void;
  attachments?: readonly PromptAttachment[];
  uploadingNames?: readonly string[];
  onUploadFiles?: (files: File[]) => void;
  onRemoveAttachment?: (sha256: string) => void;
  projects?: readonly ProjectView[];
  machines?: readonly MachineView[];
  machineId?: string;
  currentTaskId?: string;
  refProminent?: boolean;
  controlsDisabled?: boolean;
  availableAdapters: readonly SessionAdapter[];
  adapterOptions?: readonly ComposerAdapterOption[];
  effectiveAdapter: SessionAdapter | '';
  onAdapterChange: (adapter: SessionAdapter) => void;
  activeProbe?: AgentProbe;
  commands?: AgentSlashCommand[];
  effectiveModel: string;
  modelChoices: readonly string[];
  onModelChange: (model: string) => void;
  effectiveEffort: string;
  effortChoices: readonly string[];
  onEffortChange: (effort: string) => void;
  effectiveMode: string;
  modeChoices: readonly AgentModeOption[];
  onModeChange: (mode: string) => void;
  indicatorMode: ComposerIndicatorMode;
  contextUsage?: ContextUsage | null;
  tokenUsage?: TaskTokenUsageSummary | null;
  actionSlot: ReactNode;
  voiceScopeKey?: string;
  voiceDraftKey?: string;
  voiceProject?: ProjectView | null;
  voiceTask?: Pick<TaskSummary, 'projectId' | 'title'> | Pick<ChildTaskView, 'projectId' | 'title'> | null;
  voiceChangedPaths?: readonly string[];
  voiceCallTaskId?: string | null;
  voiceCallBusy?: boolean;
  getInitialVoiceReplies?: () => VoiceReplyCandidate[];
  getVoiceBaselineSeq?: () => number;
  onVoiceInterrupted?: () => void;
  onVoiceCompactContext?: () => void;
  onVoiceSubmit?: (
    text: string,
    callGen: number,
    voiceInterrupt?: VoiceInterruptNote,
    voiceStream?: VoiceStreamNote,
    attachments?: PromptAttachment[],
  ) => Promise<VoiceCallSubmitResult> | VoiceCallSubmitResult;
}

/**
 * Shared visual shell for all Composer instances across the app (New Thread, Main Session,
 * Split Child Drawer, Full Child Page, Hebi8, ReviewOverlay, and Mobile).
 * Guarantees strict left-to-right control order and equal dock height across split views.
 */
export function ComposerView({
  standalone = false,
  inDrawer = false,
  compact = false,
  editing = false,
  editingScopeKey,
  topSlot,
  banners,
  attachRow,
  chipsRow,
  value,
  placeholder,
  autoFocus = false,
  textareaRef,
  onChange,
  onKeyDown,
  isImeKeyEvent,
  onKeyUp,
  onInput,
  onCompositionStart,
  onCompositionEnd,
  availableMcps = [],
  attachedMcps = [],
  onToggleMcp,
  hideRef = false,
  hideMcps = false,
  hideMedia = false,
  refIds,
  onRefIdsChange,
  attachments = [],
  uploadingNames = [],
  onUploadFiles,
  onRemoveAttachment,
  projects,
  machines,
  machineId,
  currentTaskId,
  refProminent = false,
  controlsDisabled = false,
  availableAdapters,
  adapterOptions,
  effectiveAdapter,
  onAdapterChange,
  activeProbe,
  commands,
  effectiveModel,
  modelChoices,
  onModelChange,
  effectiveEffort,
  effortChoices,
  onEffortChange,
  effectiveMode,
  modeChoices,
  onModeChange,
  indicatorMode,
  contextUsage,
  tokenUsage,
  actionSlot,
  voiceScopeKey,
  voiceDraftKey,
  voiceProject,
  voiceTask,
  voiceChangedPaths,
  voiceCallTaskId,
  voiceCallBusy,
  getInitialVoiceReplies,
  getVoiceBaselineSeq,
  onVoiceInterrupted,
  onVoiceCompactContext,
  onVoiceSubmit,
}: ComposerViewProps) {
  const resting = useResting();
  const [mobileSheetOpen, setMobileSheetOpen] = useState(false);
  const [slashSelected, setSlashSelected] = useState(0);
  const [slashDismissed, setSlashDismissed] = useState<string | null>(null);
  const [caret, setCaret] = useState<number>(value.length);
  const [refSelected, setRefSelected] = useState(0);
  const [refDismissedKey, setRefDismissedKey] = useState<string | null>(null);
  const [debouncedRefQuery, setDebouncedRefQuery] = useState('');
  const [dragOver, setDragOver] = useState(false);
  const dragDepthRef = useRef(0);
  const desktopModelSelectRef = useRef<HTMLSelectElement | null>(null);
  const mobileModelSelectRef = useRef<HTMLSelectElement | null>(null);

  const resolvedAdapterOptions = useMemo<readonly ComposerAdapterOption[]>(() => {
    if (adapterOptions) return adapterOptions;
    return availableAdapters.map((adapter) => ({ adapter, ready: true, state: 'ready' as const }));
  }, [adapterOptions, availableAdapters]);

  const modelOptions = useMemo(
    () => buildMachineModelOptions(activeProbe, effectiveAdapter || 'agy', effectiveModel, modelChoices),
    [activeProbe, effectiveAdapter, effectiveModel, modelChoices],
  );
  const activeModelOption = useMemo(
    () => (effectiveModel ? modelOptions.find((o) => o.id === effectiveModel) : undefined),
    [effectiveModel, modelOptions],
  );

  const customModel = useCustomModelEditor({
    activeProbe,
    effectiveModel,
    effectiveAdapter: effectiveAdapter || '',
    machineId,
    isCurrentCustom: Boolean(activeModelOption?.isCustom),
    onModelChange,
  });

  useEffect(() => {
    if (standalone || !currentTaskId) return;
    const onFocusModel = (ev: Event) => {
      const detail = (ev as CustomEvent<{ taskId?: string }>).detail;
      if (detail?.taskId && detail.taskId !== currentTaskId) return;
      const isMobile =
        typeof window !== 'undefined' &&
        typeof window.matchMedia === 'function' &&
        window.matchMedia('(max-width: 767px)').matches;
      if (isMobile) {
        setMobileSheetOpen(true);
        requestAnimationFrame(() => mobileModelSelectRef.current?.focus());
        return;
      }
      if (customModel.editing) {
        customModel.inputRef.current?.focus();
        return;
      }
      const sel = desktopModelSelectRef.current;
      if (sel && !sel.disabled) {
        sel.focus();
      }
    };
    window.addEventListener('orbit:composer-focus-model', onFocusModel);
    return () => window.removeEventListener('orbit:composer-focus-model', onFocusModel);
  }, [standalone, currentTaskId, customModel.editing, customModel.inputRef]);
  const catalog = useMachines(
    !commands && !activeProbe?.commands?.length && (standalone || value.startsWith('/')),
  );
  const probeCommands = activeProbe?.commands?.length
    ? activeProbe.commands
    : findAgentProbe(catalog.data, machineId, effectiveAdapter)?.commands;
  const slashMatches = matchingSlashCommands(value, commands ?? probeCommands ?? [], {
    hideRef,
  });
  const showSlash = slashDismissed !== value && slashMatches.length > 0;
  const clampedSlashSelected = slashMatches.length > 0 ? Math.min(slashSelected, slashMatches.length - 1) : 0;

  const effectiveCaret = Math.min(caret, value.length);
  const rawInlineRefTrigger = !showSlash
    ? detectInlineRefTrigger(value, effectiveCaret)
    : null;
  const rawAtQuery = rawInlineRefTrigger?.kind === 'at' ? rawInlineRefTrigger.query.trim().toLowerCase() : '';
  const isMcpOnlyQuery = !hideMcps && rawInlineRefTrigger?.kind === 'at' && rawAtQuery.startsWith('mcp:');
  const canTriggerAtMenu =
    rawInlineRefTrigger?.kind === 'at' &&
    (!hideRef || (!hideMcps && (availableMcps.length > 0 || isMcpOnlyQuery)));
  const inlineRefTrigger =
    rawInlineRefTrigger && (canTriggerAtMenu || (!hideRef && rawInlineRefTrigger.kind === 'slash-ref'))
      ? rawInlineRefTrigger
      : null;
  const inlineRefTriggerKey = inlineRefTrigger
    ? `${inlineRefTrigger.kind}:${inlineRefTrigger.start}:${inlineRefTrigger.end}:${inlineRefTrigger.query}`
    : null;
  const showInlineRef = Boolean(inlineRefTrigger && inlineRefTriggerKey !== refDismissedKey);

  useEffect(() => {
    if (!showInlineRef || !inlineRefTrigger || isMcpOnlyQuery) {
      setDebouncedRefQuery('');
      return;
    }
    const q = inlineRefTrigger.query.trim();
    if (!q) {
      setDebouncedRefQuery('');
      return;
    }
    const timer = window.setTimeout(() => setDebouncedRefQuery(q), 140);
    return () => window.clearTimeout(timer);
  }, [showInlineRef, inlineRefTrigger?.query, isMcpOnlyQuery]);

  const refTasksQ = useAllTasks({
    limit: 80,
    q: debouncedRefQuery || undefined,
    enabled: showInlineRef && !hideRef && !isMcpOnlyQuery,
  });

  const inlineRefOptions = useMemo(() => {
    if (!showInlineRef || !inlineRefTrigger) return [];
    return buildInlineRefOptions({
      query: inlineRefTrigger.query,
      triggerKind: inlineRefTrigger.kind,
      availableMcps,
      attachedMcps,
      tasks: refTasksQ.data,
      selectedIds: refIds,
      currentTaskId,
      projects,
      hideTasks: hideRef,
      hideMcps,
    });
  }, [
    showInlineRef,
    inlineRefTrigger,
    availableMcps,
    attachedMcps,
    refTasksQ.data,
    refIds,
    currentTaskId,
    projects,
    hideRef,
    hideMcps,
  ]);

  const clampedRefSelected =
    inlineRefOptions.length > 0 ? Math.min(refSelected, inlineRefOptions.length - 1) : 0;

  const { quota: mobileQuota, refreshing: refreshingMobileQuota, refresh: refreshMobileQuota } =
    useMachineQuotaRefresh({
      machines,
      machineId,
      adapter: effectiveAdapter,
      model: effectiveModel || activeProbe?.defaultModel || '',
    });

  useEffect(() => {
    setSlashSelected((current) =>
      slashMatches.length === 0 ? 0 : Math.min(current, slashMatches.length - 1),
    );
  }, [slashMatches.length]);
  useEffect(() => {
    setRefSelected((current) =>
      inlineRefOptions.length === 0 ? 0 : Math.min(current, inlineRefOptions.length - 1),
    );
  }, [inlineRefOptions.length]);
  useEffect(() => {
    setCaret((prev) => Math.min(prev, value.length));
  }, [value.length]);
  useEffect(() => {
    if (resting && mobileSheetOpen) {
      setMobileSheetOpen(false);
    }
  }, [resting, mobileSheetOpen]);
  useEffect(() => {
    if (!mobileSheetOpen) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && !e.isComposing && !e.defaultPrevented) {
        e.preventDefault();
        setMobileSheetOpen(false);
      }
    };
    window.addEventListener('keydown', onKey);
    return () => window.removeEventListener('keydown', onKey);
  }, [mobileSheetOpen]);
  useComposerAutoGrow(
    textareaRef,
    value,
    standalone ? 96 : 30,
    standalone ? 220 : 140,
    resting,
  );
  if (resting) {
    return (
      <div className={standalone ? 'composer-standalone-wrap is-resting' : 'cwrap is-resting'}>
        {!standalone && topSlot}
        <div className="composer rest-rail" role="status">已转入夜间背阳静默 · 明日自动接续</div>
      </div>
    );
  }
  const focusAtCaret = (nextCaret: number) => {
    setCaret(nextCaret);
    requestAnimationFrame(() => {
      const el = textareaRef.current;
      if (!el) return;
      try {
        el.setSelectionRange(nextCaret, nextCaret);
      } catch {
        // ignore selection errors on detached inputs
      }
      el.focus();
      try {
        el.setSelectionRange(nextCaret, nextCaret);
      } catch {
        // ignore selection errors on detached inputs
      }
      setCaret(nextCaret);
    });
  };
  const selectSlash = (command: AgentSlashCommand) => {
    const next = `/${command.name} `;
    onChange(next);
    setSlashDismissed(next);
    setSlashSelected(0);
    setRefDismissedKey(null);
    setRefSelected(0);
    focusAtCaret(next.length);
  };
  const selectInlineRefOption = (option: InlineRefOption) => {
    if (!inlineRefTrigger) return;
    if (option.kind === 'mcp') {
      const { text: nextText, caret: nextCaret } = stripInlineRefToken(
        value,
        inlineRefTrigger.start,
        inlineRefTrigger.end,
      );
      onChange(nextText);
      setRefSelected(0);
      setRefDismissedKey(null);
      onToggleMcp?.(option.mcpName);
      focusAtCaret(nextCaret);
      return;
    }
    if (option.disabled) {
      toast('最多同时引用 6 个对话', 'err');
      return;
    }
    if (option.checked) {
      onRefIdsChange(refIds.filter((id) => id !== option.task.taskId));
    } else if (refIds.length < 6) {
      onRefIdsChange([...refIds, option.task.taskId]);
    }
    const { text: nextText, caret: nextCaret } = stripInlineRefToken(
      value,
      inlineRefTrigger.start,
      inlineRefTrigger.end,
    );
    onChange(nextText);
    setRefSelected(0);
    setRefDismissedKey(null);
    focusAtCaret(nextCaret);
  };
  const syncCaretFromTarget = (el: HTMLTextAreaElement) => {
    const pos = typeof el.selectionStart === 'number' ? el.selectionStart : el.value.length;
    setCaret(pos);
  };
  const handleKeyDown = (e: React.KeyboardEvent<HTMLTextAreaElement>) => {
    if (isImeKeyEvent(e)) return;
    if (showSlash) {
      if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
        e.preventDefault();
        setSlashSelected((current) => {
          const base = Math.min(current, slashMatches.length - 1);
          return (base + (e.key === 'ArrowDown' ? 1 : -1) + slashMatches.length) % slashMatches.length;
        });
        return;
      }
      if (e.key === 'Escape') { e.preventDefault(); setSlashDismissed(value); return; }
      if (e.key === 'Tab' || (e.key === 'Enter' && !e.metaKey && !e.ctrlKey && !e.shiftKey)) {
        e.preventDefault();
        selectSlash(slashMatches[clampedSlashSelected]);
        return;
      }
    }
    if (showInlineRef) {
      if (e.key === 'Escape') {
        e.preventDefault();
        setRefDismissedKey(inlineRefTriggerKey);
        return;
      }
      if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
        if (inlineRefOptions.length > 0) {
          e.preventDefault();
          setRefSelected((current) => {
            const base = Math.min(current, inlineRefOptions.length - 1);
            return (base + (e.key === 'ArrowDown' ? 1 : -1) + inlineRefOptions.length) % inlineRefOptions.length;
          });
        }
        return;
      }
      if (e.key === 'Tab' || (e.key === 'Enter' && !e.metaKey && !e.ctrlKey && !e.shiftKey)) {
        e.preventDefault();
        if (inlineRefOptions.length > 0) {
          selectInlineRefOption(inlineRefOptions[clampedRefSelected]);
        }
        return;
      }
    }
    onKeyDown(e);
  };
  const handlePaste = (e: React.ClipboardEvent<HTMLTextAreaElement>) => {
    if (hideMedia || !onUploadFiles || controlsDisabled) return;
    const files = extractTransferFiles(e.clipboardData);
    if (files.length === 0) return;
    const plain = e.clipboardData?.getData('text/plain') ?? '';
    const trimmedPlain = plain.trim();
    const plainIsJustFilename = !trimmedPlain || files.some((f) => f.name && f.name === trimmedPlain);
    if (plainIsJustFilename) {
      e.preventDefault();
    }
    onUploadFiles(files);
  };
  const canDropFiles = !hideMedia && !controlsDisabled && Boolean(onUploadFiles);
  const handleDragEnter = (e: React.DragEvent<HTMLDivElement>) => {
    if (!canDropFiles) return;
    const types = Array.from(e.dataTransfer?.types ?? []);
    if (!types.includes('Files')) return;
    e.preventDefault();
    dragDepthRef.current += 1;
    setDragOver(true);
  };
  const handleDragOver = (e: React.DragEvent<HTMLDivElement>) => {
    if (!canDropFiles) return;
    const types = Array.from(e.dataTransfer?.types ?? []);
    if (!types.includes('Files')) return;
    e.preventDefault();
    e.dataTransfer.dropEffect = 'copy';
  };
  const handleDragLeave = (e: React.DragEvent<HTMLDivElement>) => {
    if (!canDropFiles || dragDepthRef.current <= 0) return;
    e.preventDefault();
    dragDepthRef.current = Math.max(0, dragDepthRef.current - 1);
    if (dragDepthRef.current === 0) setDragOver(false);
  };
  const handleDrop = (e: React.DragEvent<HTMLDivElement>) => {
    if (!canDropFiles) return;
    const files = extractTransferFiles(e.dataTransfer);
    dragDepthRef.current = 0;
    setDragOver(false);
    if (files.length === 0) return;
    e.preventDefault();
    onUploadFiles?.(files);
  };
  const agentDisplay = effectiveAdapter ? ADAPTER_LABELS[effectiveAdapter] ?? effectiveAdapter : '无可用 Agent';
  const modelDisplay = effectiveModel || activeProbe?.defaultModel || '默认模型';
  const modelTitle = activeModelOption?.unavailableReason
    ? `模型：${modelDisplay}（${activeModelOption.unavailableReason}）`
    : `模型：${modelDisplay}`;
  const defaultModelOptionLabel = activeProbe?.defaultModel
    ? `默认 (${activeProbe.defaultModel})`
    : '跟随 Agent 默认值';
  const handleAdapterSelectChange = (rawValue: string) => {
    if (rawValue.startsWith(SETUP_ADAPTER_PREFIX)) {
      const target = rawValue.slice(SETUP_ADAPTER_PREFIX.length);
      const opt = resolvedAdapterOptions.find((o) => o.adapter === target);
      navigate(opt?.settingsUrl ?? settingsAgentDeepLink(machineId, target));
      return;
    }
    if (rawValue) onAdapterChange(rawValue as SessionAdapter);
  };
  const handleModelSelectChange = (rawValue: string) => {
    if (rawValue === CUSTOM_MODEL_OPTION_VALUE) {
      customModel.open();
      return;
    }
    if (customModel.editing) customModel.cancel();
    onModelChange(rawValue);
  };
  const effortDisplay = effectiveEffort ? effortLabel(effectiveEffort) : '默认';
  const resolvedPermModeId = effectiveMode || activeProbe?.defaultMode || '';
  const permIconKind = classifyPermissionMode(resolvedPermModeId);
  const activePermOpt = effectiveMode ? modeChoices.find((o) => o.id === effectiveMode) : undefined;
  const defaultPermLabel = defaultModeDisplayLabel(activeProbe, modeChoices);
  const currentPermLabel = activePermOpt ? modeLabel(activePermOpt) : effectiveMode || defaultPermLabel;

  const hasContext = !!contextUsage && contextUsage.size > 0;
  const ctxPct = hasContext
    ? Math.min(100, Math.max(0, Math.round((contextUsage.used / contextUsage.size) * 100)))
    : null;
  const ctxIsWarn = indicatorMode !== 'quota' && ctxPct !== null && ctxPct >= 80;
  const hasMobileBadge = permIconKind === 'yolo' || refIds.length > 0 || attachments.length > 0 || ctxIsWarn;
  const mobileQuotaOffline = !mobileQuota.machineOnline && Boolean(mobileQuota.machineId);

  const effectiveVoiceScopeKey =
    voiceScopeKey ??
    `${currentTaskId ?? 'standalone'}:${editingScopeKey ?? 'draft'}`;
  const effectiveVoiceCallScopeKey =
    !editing && onVoiceSubmit ? `call:${effectiveVoiceScopeKey}` : undefined;

  const box = (
    <div
      className={`composer ${standalone ? 'is-standalone' : ''} ${editing ? 'editing' : ''} ${inDrawer ? 'in-drawer' : ''} ${compact ? 'is-compact' : ''} ${dragOver ? 'is-drag-over' : ''}`}
      onDragEnter={handleDragEnter}
      onDragOver={handleDragOver}
      onDragLeave={handleDragLeave}
      onDrop={handleDrop}
    >
      <VoiceCallBar
        scopeKey={effectiveVoiceCallScopeKey}
        contextUsedTokens={contextUsage?.used}
        compactBusy={Boolean(voiceCallBusy)}
        onCompactContext={onVoiceCompactContext}
      />
      {banners}
      {attachRow}
      {!hideMedia && (attachments.length > 0 || uploadingNames.length > 0) && onRemoveAttachment && (
        <MediaDraftChips
          attachments={attachments}
          uploadingNames={uploadingNames}
          onRemove={onRemoveAttachment}
        />
      )}
      {chipsRow}

      {showSlash && <SlashCommandMenu commands={slashMatches} selected={clampedSlashSelected} adapter={effectiveAdapter} onSelect={selectSlash} />}
      {showInlineRef && inlineRefTrigger && (
        <InlineRefMenu
          options={inlineRefOptions}
          selected={clampedRefSelected}
          selectedCount={refIds.length}
          loading={refTasksQ.isLoading}
          query={inlineRefTrigger.query}
          availableMcpCount={hideMcps ? 0 : availableMcps.length}
          onSelect={selectInlineRefOption}
        />
      )}

      <button
        type="button"
        className={`composer-mobile-tune only-mobile ${permIconKind === 'yolo' ? 'is-yolo' : ''} ${mobileSheetOpen ? 'open' : ''}`}
        title={`${agentDisplay} · ${modelDisplay} · ${effortDisplay} · ${currentPermLabel}`}
        aria-label="会话运行配置"
        aria-haspopup="dialog"
        aria-expanded={mobileSheetOpen}
        onClick={() => setMobileSheetOpen(true)}
      >
        {permIconKind === 'yolo' ? (
          <PermissionGlyph kind="yolo" size={15} />
        ) : (
          <SlidersHorizontal size={15} strokeWidth={1.75} />
        )}
        {hasMobileBadge && permIconKind !== 'yolo' && (
          <span className={`composer-tune-dot ${ctxIsWarn ? 'is-warn' : ''}`} aria-hidden="true" />
        )}
      </button>

      <textarea
        ref={textareaRef}
        className={standalone ? 'composer-ta-standalone' : 'composer-ta-dock'}
        value={value}
        rows={1}
        autoFocus={autoFocus}
        placeholder={placeholder}
        onChange={(e) => {
          setSlashSelected(0);
          setSlashDismissed(null);
          setRefSelected(0);
          setRefDismissedKey(null);
          syncCaretFromTarget(e.target);
          onChange(e.target.value);
        }}
        onClick={(e) => syncCaretFromTarget(e.currentTarget)}
        onSelect={(e) => syncCaretFromTarget(e.currentTarget)}
        onPaste={handlePaste}
        onInput={onInput}
        onCompositionStart={onCompositionStart}
        onCompositionEnd={onCompositionEnd}
        onKeyDown={handleKeyDown}
        onKeyUp={(e) => {
          syncCaretFromTarget(e.currentTarget);
          onKeyUp?.();
        }}
        aria-label="输入"
      />

      <div className="composer-meta-bar">
        <div className="runtime-controls" aria-label="会话运行配置">
          {!hideMedia && onUploadFiles && (
            <>
              <MediaAttachButton
                count={attachments.length}
                uploading={uploadingNames.length > 0}
                disabled={controlsDisabled}
                onSelectFiles={onUploadFiles}
              />
              <span className="rt-sep">·</span>
            </>
          )}

          <div className="rt-scroll">
            <label className={`rt-pill rt-pill-agent ${controlsDisabled ? 'is-disabled' : ''}`} title={`Agent：${agentDisplay}`}>
              <span className="rt-pill-val">{agentDisplay}</span>
              <ChevronDown size={10} strokeWidth={1.8} className="rt-pill-chev" aria-hidden="true" />
              <select
                value={effectiveAdapter}
                disabled={controlsDisabled || resolvedAdapterOptions.length === 0}
                onChange={(e) => handleAdapterSelectChange(e.target.value)}
                aria-label="Agent"
              >
                {resolvedAdapterOptions.length === 0 ? (
                  <option value="">无可用 Agent</option>
                ) : (
                  <>
                    {effectiveAdapter &&
                      !resolvedAdapterOptions.some((o) => o.ready && o.adapter === effectiveAdapter) && (
                        <option value={effectiveAdapter} disabled hidden>
                          {ADAPTER_LABELS[effectiveAdapter] ?? effectiveAdapter}
                        </option>
                      )}
                    {resolvedAdapterOptions.map((opt) => {
                      const label = ADAPTER_LABELS[opt.adapter] ?? opt.adapter;
                      if (opt.ready) {
                        return (
                          <option key={opt.adapter} value={opt.adapter}>
                            {label}
                          </option>
                        );
                      }
                      return (
                        <option
                          key={opt.adapter}
                          value={`${SETUP_ADAPTER_PREFIX}${opt.adapter}`}
                          data-adapter-state={opt.state}
                        >
                          {`${label} (${opt.statusHint ?? '去设置'})`}
                        </option>
                      );
                    })}
                  </>
                )}
              </select>
            </label>

            <span className="rt-sep">·</span>

            {customModel.editing && !mobileSheetOpen ? (
              <span
                className="rt-pill rt-pill-model"
                style={{ maxWidth: 168, padding: '0 4px', gap: 2, cursor: 'text' }}
              >
                <input
                  ref={customModel.inputRef}
                  type="text"
                  value={customModel.draft}
                  disabled={controlsDisabled}
                  placeholder={effectiveModel || '如 MiniMax-M2.7'}
                  aria-label="自定义模型 ID"
                  style={{
                    width: '100%',
                    minWidth: 84,
                    height: 21,
                    fontSize: 11,
                    background: 'transparent',
                    border: 0,
                    outline: 'none',
                    color: 'var(--fg)',
                    padding: 0,
                  }}
                  onChange={(e) => customModel.setDraft(e.target.value)}
                  onCompositionStart={customModel.onCompositionStart}
                  onCompositionEnd={customModel.onCompositionEnd}
                  onKeyDown={customModel.onKeyDown}
                  onBlur={(e) => customModel.commit(e.currentTarget.value)}
                />
              </span>
            ) : (
              <label className={`rt-pill rt-pill-model ${controlsDisabled ? 'is-disabled' : ''}`} title={modelTitle}>
                <span className="rt-pill-val">{modelDisplay}</span>
                <ChevronDown size={10} strokeWidth={1.8} className="rt-pill-chev" aria-hidden="true" />
                <select
                  ref={desktopModelSelectRef}
                  value={effectiveModel}
                  disabled={controlsDisabled}
                  onChange={(e) => handleModelSelectChange(e.target.value)}
                  aria-label="模型"
                >
                  <option value="">{defaultModelOptionLabel}</option>
                  {modelOptions.map((opt) => (
                    <option
                      key={opt.id}
                      value={opt.id}
                      disabled={opt.disabled}
                      title={opt.unavailableReason}
                    >
                      {opt.label}
                    </option>
                  ))}
                  <option value={CUSTOM_MODEL_OPTION_VALUE}>自定义模型…</option>
                </select>
              </label>
            )}

            {effortChoices.length > 0 && (
              <>
                <span className="rt-sep">·</span>
                <label className={`rt-pill rt-pill-effort ${controlsDisabled ? 'is-disabled' : ''}`} title={`思考强度：${effortDisplay}`}>
                  <span className="rt-pill-val">{effortDisplay}</span>
                  <ChevronDown size={10} strokeWidth={1.8} className="rt-pill-chev" aria-hidden="true" />
                  <select
                    value={effectiveEffort}
                    disabled={controlsDisabled}
                    onChange={(e) => onEffortChange(e.target.value)}
                    aria-label="思考强度"
                  >
                    <option value="">跟随 Agent 默认值</option>
                    {effortChoices.map((eff) => (
                      <option key={eff} value={eff}>
                        {effortLabel(eff)}
                      </option>
                    ))}
                  </select>
                </label>
              </>
            )}
          </div>

          <span className="rt-sep">·</span>

          <PermissionModeControl
            effectiveMode={effectiveMode}
            activeProbe={activeProbe}
            modeChoices={modeChoices}
            disabled={controlsDisabled}
            onChange={onModeChange}
          />
        </div>

        <div className="cfoot-acts">
          {!editing && (
            <LodyTelemetryControl
              indicatorMode={indicatorMode}
              contextUsage={contextUsage}
              tokenUsage={tokenUsage}
              agentLabel={effectiveAdapter ? ADAPTER_LABELS[effectiveAdapter] ?? effectiveAdapter : ''}
              adapter={effectiveAdapter}
              model={effectiveModel || activeProbe?.defaultModel || ''}
              machines={machines}
              machineId={machineId}
            />
          )}
          <VoiceInputButton
            scopeKey={effectiveVoiceScopeKey}
            persistentDraftKey={voiceDraftKey}
            inDrawer={inDrawer}
            project={voiceProject}
            task={voiceTask}
            changedPaths={voiceChangedPaths}
            value={value}
            onChange={onChange}
            textareaRef={textareaRef}
            disabled={controlsDisabled}
          />
          {effectiveVoiceCallScopeKey && onVoiceSubmit && (
            <VoiceCallButton
              scopeKey={effectiveVoiceCallScopeKey}
              taskId={voiceCallTaskId ?? null}
              inDrawer={inDrawer}
              ready={!controlsDisabled}
              disabled={controlsDisabled || resting}
              busy={Boolean(voiceCallBusy)}
              project={voiceProject}
              task={voiceTask}
              changedPaths={voiceChangedPaths}
              getInitialReplies={getInitialVoiceReplies}
              getBaselineSeq={getVoiceBaselineSeq}
              onVoiceInterrupted={onVoiceInterrupted}
              onSubmitUtterance={onVoiceSubmit}
            />
          )}
          <span className="cfoot-send-slot">{actionSlot}</span>
        </div>
      </div>

      {mobileSheetOpen &&
        typeof document !== 'undefined' &&
        createPortal(
          <div
            className="mobile-sheet-scrim"
            onClick={(e) => {
              if (e.target === e.currentTarget) setMobileSheetOpen(false);
            }}
          >
            <div className="mobile-sheet" role="dialog" aria-modal="true" aria-label="会话运行配置">
              <div className="mobile-sheet-grabber" aria-hidden="true" />
              <div className="mobile-sheet-hd">
                <span className="mobile-sheet-title">运行与上下文</span>
                <button
                  type="button"
                  className="ib"
                  aria-label="关闭会话配置"
                  onClick={() => setMobileSheetOpen(false)}
                >
                  <X size={16} strokeWidth={1.8} />
                </button>
              </div>

              <div className="mobile-sheet-body">
                {!hideMedia && onUploadFiles && (
                  <div className="mobile-sheet-sec">
                    <div className="mobile-sheet-row">
                      <span className="mobile-sheet-lbl">媒体与文件</span>
                      <MediaAttachButton
                        count={attachments.length}
                        uploading={uploadingNames.length > 0}
                        disabled={controlsDisabled}
                        prominent
                        onSelectFiles={(files) => {
                          onUploadFiles(files);
                          setMobileSheetOpen(false);
                        }}
                      />
                    </div>
                  </div>
                )}

                {!hideRef && (
                  <div className="mobile-sheet-sec">
                    <div className="mobile-sheet-row">
                      <span className="mobile-sheet-lbl">上下文引用</span>
                      <TaskRefButton
                        selectedIds={refIds}
                        onChange={onRefIdsChange}
                        projects={projects}
                        currentTaskId={currentTaskId}
                        prominent={refProminent || true}
                        placement="down"
                        disabled={controlsDisabled}
                      />
                    </div>
                    {refIds.length > 0 && (
                      <TaskRefChips
                        selectedIds={refIds}
                        onRemove={(id) => onRefIdsChange(refIds.filter((x) => x !== id))}
                        projects={projects}
                      />
                    )}
                  </div>
                )}

                <div className="mobile-sheet-sec">
                  <span className="mobile-sheet-lbl">Agent</span>
                  <div className="mobile-sheet-pills">
                    {resolvedAdapterOptions.length === 0 ? (
                      <span className="faint" style={{ fontSize: 12 }}>无可用 Agent</span>
                    ) : (
                      resolvedAdapterOptions.map((opt) => {
                        const label = ADAPTER_LABELS[opt.adapter] ?? opt.adapter;
                        if (opt.ready) {
                          return (
                            <button
                              key={opt.adapter}
                              type="button"
                              disabled={controlsDisabled}
                              className={`mobile-sheet-pill ${effectiveAdapter === opt.adapter ? 'on' : ''}`}
                              onClick={() => onAdapterChange(opt.adapter)}
                            >
                              {label}
                            </button>
                          );
                        }
                        return (
                          <button
                            key={opt.adapter}
                            type="button"
                            disabled={controlsDisabled}
                            className="mobile-sheet-pill"
                            data-adapter-state={opt.state}
                            style={{ opacity: 0.72 }}
                            onClick={() => {
                              setMobileSheetOpen(false);
                              navigate(opt.settingsUrl ?? settingsAgentDeepLink(machineId, opt.adapter));
                            }}
                          >
                            {`${label} · ${opt.statusHint ?? '去设置'}`}
                          </button>
                        );
                      })
                    )}
                  </div>
                </div>

                <div className="mobile-sheet-sec">
                  <label style={{ display: 'flex', flexDirection: 'column', gap: 6 }}>
                    <span className="mobile-sheet-lbl">模型</span>
                    <select
                      ref={mobileModelSelectRef}
                      className="field mobile-sheet-select"
                      value={customModel.editing ? CUSTOM_MODEL_OPTION_VALUE : effectiveModel}
                      disabled={controlsDisabled}
                      aria-label="模型"
                      onChange={(e) => handleModelSelectChange(e.target.value)}
                    >
                      <option value="">{defaultModelOptionLabel}</option>
                      {modelOptions.map((opt) => (
                        <option
                          key={opt.id}
                          value={opt.id}
                          disabled={opt.disabled}
                          title={opt.unavailableReason}
                        >
                          {opt.label}
                        </option>
                      ))}
                      <option value={CUSTOM_MODEL_OPTION_VALUE}>自定义模型…</option>
                    </select>
                  </label>
                  {customModel.editing && (
                    <input
                      ref={customModel.inputRef}
                      type="text"
                      className="field"
                      style={{ marginTop: 6 }}
                      value={customModel.draft}
                      disabled={controlsDisabled}
                      placeholder={effectiveModel || '输入自定义模型 ID，如 MiniMax-M2.7'}
                      aria-label="自定义模型 ID"
                      onChange={(e) => customModel.setDraft(e.target.value)}
                      onCompositionStart={customModel.onCompositionStart}
                      onCompositionEnd={customModel.onCompositionEnd}
                      onKeyDown={customModel.onKeyDown}
                      onBlur={(e) => customModel.commit(e.currentTarget.value)}
                    />
                  )}
                </div>

                {effortChoices.length > 0 && (
                  <div className="mobile-sheet-sec">
                    <span className="mobile-sheet-lbl">思考强度</span>
                    <div className="mobile-sheet-pills">
                      <button
                        type="button"
                        disabled={controlsDisabled}
                        className={`mobile-sheet-pill ${!effectiveEffort ? 'on' : ''}`}
                        onClick={() => onEffortChange('')}
                      >
                        默认
                      </button>
                      {effortChoices.map((eff) => (
                        <button
                          key={eff}
                          type="button"
                          disabled={controlsDisabled}
                          className={`mobile-sheet-pill ${effectiveEffort === eff ? 'on' : ''}`}
                          onClick={() => onEffortChange(eff)}
                        >
                          {effortLabel(eff)}
                        </button>
                      ))}
                    </div>
                  </div>
                )}

                <div className="mobile-sheet-sec">
                  <span className="mobile-sheet-lbl">权限模式</span>
                  <div className="mobile-sheet-pills">
                    <button
                      type="button"
                      disabled={controlsDisabled}
                      className={`mobile-sheet-pill ${!effectiveMode ? 'on' : ''} ${classifyPermissionMode(activeProbe?.defaultMode) === 'yolo' ? 'is-yolo' : ''}`}
                      onClick={() => onModeChange('')}
                    >
                      <PermissionGlyph kind={classifyPermissionMode(activeProbe?.defaultMode)} size={13} />
                      <span>{defaultPermLabel}</span>
                    </button>
                    {modeChoices.map((opt) => {
                      const k = classifyPermissionMode(opt.id);
                      return (
                        <button
                          key={opt.id}
                          type="button"
                          disabled={controlsDisabled}
                          className={`mobile-sheet-pill ${effectiveMode === opt.id ? 'on' : ''} ${k === 'yolo' ? 'is-yolo' : ''}`}
                          onClick={() => onModeChange(opt.id)}
                        >
                          <PermissionGlyph kind={k} size={13} />
                          <span>{modeLabel(opt)}</span>
                        </button>
                      );
                    })}
                  </div>
                </div>

                {!editing && (
                  <div className="mobile-sheet-sec mobile-sheet-telemetry">
                    <ContextUsageMeter indicatorMode={indicatorMode} contextUsage={contextUsage} />
                    <div className="tel-pop-hd" style={{ marginTop: 8 }}>
                      <span>Agent 额度 ({agentDisplay})</span>
                      {mobileQuota.machineId && (
                        <button
                          type="button"
                          className="tel-refresh-btn"
                          disabled={!mobileQuota.machineOnline || !mobileQuota.canRefresh || refreshingMobileQuota}
                          aria-label="刷新 Agent 额度"
                          onClick={() => void refreshMobileQuota(false)}
                        >
                          <RefreshCw size={12} strokeWidth={1.8} className={refreshingMobileQuota ? 'spin-ico' : ''} />
                        </button>
                      )}
                    </div>
                    <QuotaMeterRow title="5 小时额度" win={mobileQuota.win5h} offline={mobileQuotaOffline} />
                    <QuotaMeterRow title="7 天额度" win={mobileQuota.win7d} offline={mobileQuotaOffline} />
                  </div>
                )}
              </div>
            </div>
          </div>,
          document.body,
        )}
    </div>
  );

  if (standalone) {
    return (
      <div className="composer-standalone-wrap">
        {topSlot}
        {box}
      </div>
    );
  }

  return (
    <div className={`cwrap ${inDrawer ? 'in-drawer' : ''} ${compact ? 'is-compact' : ''}`}>
      {topSlot}
      {box}
    </div>
  );
}
