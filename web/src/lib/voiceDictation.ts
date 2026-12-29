import type { AudioPolishResponse, AudioTranscribeResponse, VoiceProviderMode, VoiceSettingsView } from '../generated/protocol';
import { isPreview } from '../preview/mode';
import { toast, useWorkbenchStore, type OrbitLocale } from '../store/useWorkbenchStore';
import { api, isIosShell } from './api';
import {
  hasAudioRecorderSupport,
  startAudioRecorder,
  type AudioRecorderCallbacks,
  type AudioRecorderHandle,
  type AudioRecorderOptions,
} from './audioRecorder';
import {
  canProbeDesktopNativeSpeech,
  probeDesktopSpeechStatus,
  startDesktopNativeSpeech,
  type DesktopSpeechSessionHandle,
  type DesktopSpeechStartOptions,
  type DesktopSpeechStatus,
} from './desktopSpeech';
import { buildDictationContext, localeToIso639, type DictationContextInput } from './dictationContext';
import { composerDrafts } from './drafts';
import { shouldRunVoicePolish } from './voice/speechText';

export type VoiceDictationPhase =
  | 'idle'
  | 'starting'
  | 'listening'
  | 'stopping'
  | 'transcribing'
  | 'polishing';

export type VoiceDictationEngine =
  | 'desktop_native'
  | 'webkit'
  | 'hub_native_wav'
  | 'external_wav'
  | 'preview';

export interface SpeechRecognitionAlternativeLike {
  transcript: string;
}

export interface SpeechRecognitionResultLike {
  isFinal: boolean;
  length: number;
  [index: number]: SpeechRecognitionAlternativeLike | undefined;
}

export interface SpeechRecognitionEventLike {
  resultIndex?: number;
  results: ArrayLike<SpeechRecognitionResultLike>;
}

export interface SpeechRecognitionErrorEventLike {
  error?: string;
}

export interface SpeechRecognitionLike {
  continuous: boolean;
  interimResults: boolean;
  lang: string;
  onresult: ((ev: SpeechRecognitionEventLike) => void) | null;
  onerror: ((ev: SpeechRecognitionErrorEventLike) => void) | null;
  onend: (() => void) | null;
  start: () => void;
  stop: () => void;
  abort: () => void;
}

export type SpeechRecognitionCtor = new () => SpeechRecognitionLike;

export interface VoiceDictationSnapshot {
  phase: VoiceDictationPhase;
  scopeKey: string | null;
  persistentDraftKey: string | null;
  inDrawer: boolean;
  engine: VoiceDictationEngine | null;
  level: number;
  locale: OrbitLocale;
  usedBareFallback: boolean;
  desktopAvailable: boolean;
}

export interface VoiceTargetBinding {
  scopeKey: string;
  persistentDraftKey?: string;
  inDrawer?: boolean;
  disabled?: boolean;
  getValue: () => string;
  setValue: (nextValue: string) => void;
  getSelection: () => { start: number; end: number };
  focusCursor: (cursor: number) => void;
  isFocused?: () => boolean;
  getContextInput?: () => DictationContextInput;
  recognitionFactory?: () => SpeechRecognitionLike | null;
}

export interface VoiceDictationTestHooks {
  previewMode?: boolean | null;
  previewDelayMs?: number;
  hasRecorderSupport?: (() => boolean) | null;
  audioRecorderFactory?: ((cb: AudioRecorderCallbacks, opts: AudioRecorderOptions) => Promise<AudioRecorderHandle>) | null;
  desktopSpeechProbe?: (() => Promise<DesktopSpeechStatus>) | null;
  desktopSpeechStarter?: ((opts: DesktopSpeechStartOptions) => Promise<DesktopSpeechSessionHandle>) | null;
  transcribeAudio?: ((blob: Blob, opts: { language?: string; prompt?: string; provider?: VoiceProviderMode }) => Promise<AudioTranscribeResponse>) | null;
  polishAudioText?: ((req: { text: string; context?: string }) => Promise<AudioPolishResponse>) | null;
}

const ASCII_WORD_RE = /[A-Za-z0-9]/;

export function getSpeechRecognitionCtor(): SpeechRecognitionCtor | null {
  if (typeof window === 'undefined') return null;
  const w = window as unknown as {
    SpeechRecognition?: SpeechRecognitionCtor;
    webkitSpeechRecognition?: SpeechRecognitionCtor;
  };
  return w.SpeechRecognition ?? w.webkitSpeechRecognition ?? null;
}

/**
 * Inserts recognized speech into a draft at the current selection range without auto-sending.
 * Adds a single space only at ASCII word boundaries so mixed Chinese/English dictation reads cleanly.
 */
export function insertTranscriptAtSelection(
  currentValue: string,
  transcript: string,
  selectionStart?: number | null,
  selectionEnd?: number | null,
): { value: string; cursor: number } {
  const clean = transcript.trim();
  const len = currentValue.length;
  const start =
    typeof selectionStart === 'number' && Number.isFinite(selectionStart)
      ? Math.max(0, Math.min(len, selectionStart))
      : len;
  const end =
    typeof selectionEnd === 'number' && Number.isFinite(selectionEnd)
      ? Math.max(start, Math.min(len, selectionEnd))
      : start;

  if (!clean) return { value: currentValue, cursor: end };

  const before = currentValue.slice(0, start);
  const after = currentValue.slice(end);
  const needSpaceBefore =
    before.length > 0 && ASCII_WORD_RE.test(before[before.length - 1]) && ASCII_WORD_RE.test(clean[0]);
  const needSpaceAfter =
    after.length > 0 && ASCII_WORD_RE.test(clean[clean.length - 1]) && ASCII_WORD_RE.test(after[0]);
  const inserted = `${needSpaceBefore ? ' ' : ''}${clean}${needSpaceAfter ? ' ' : ''}`;
  const cursor = before.length + (needSpaceBefore ? 1 : 0) + clean.length;
  return { value: before + inserted + after, cursor };
}

export function joinTranscriptParts(left: string, right: string): string {
  const a = left.trim();
  const b = right.trim();
  if (!a) return b;
  if (!b) return a;
  const needSpace = ASCII_WORD_RE.test(a[a.length - 1]) && ASCII_WORD_RE.test(b[0]);
  return needSpace ? `${a} ${b}` : `${a}${b}`;
}

const SPEECH_NORM_STRIP_RE = /[\s,.;:!?，。；：！？、"'“”‘’（）()【】\[\]—…-]+/g;

export interface WebkitSegmentState {
  text: string;
  isFinal: boolean;
}

function normalizeSpeechCompareText(s: string): string {
  return s.replace(SPEECH_NORM_STRIP_RE, '').toLowerCase();
}

function consumeNormalizedPrefix(rem: string, seg: string): { matched: boolean; rest: string } {
  const cleanSeg = normalizeSpeechCompareText(seg);
  if (!cleanSeg) return { matched: true, rest: rem };
  if (rem.length < cleanSeg.length) return { matched: false, rest: rem };
  if (rem.startsWith(cleanSeg)) {
    return { matched: true, rest: rem.slice(cleanSeg.length) };
  }
  return { matched: false, rest: rem };
}

/**
 * Merges incoming WebKit SpeechRecognitionResultList segments with previously seen segments
 * sequentially in order, normalizing inline punctuation and whitespace before alignment so
 * partial finalization on stop neither swallows repeated trailing words nor duplicates merged segments.
 */
export function mergeWebkitResultSegments(
  prevSegments: ReadonlyArray<WebkitSegmentState>,
  incomingResults: ArrayLike<SpeechRecognitionResultLike>,
): WebkitSegmentState[] {
  const nextSegs: WebkitSegmentState[] = [];
  for (let i = 0; i < incomingResults.length; i++) {
    const res = incomingResults[i];
    const piece = (res?.[0]?.transcript ?? '').trim();
    const isFinal = Boolean(res?.isFinal);
    if (piece) {
      nextSegs.push({ text: piece, isFinal });
    } else if (prevSegments[i]) {
      nextSegs.push({ text: prevSegments[i].text, isFinal: isFinal || prevSegments[i].isFinal });
    } else {
      nextSegs.push({ text: '', isFinal });
    }
  }

  if (incomingResults.length >= prevSegments.length) {
    return nextSegs;
  }

  // Align prevSegments sequentially against nextSegs[0..N-1] using punctuation-normalized text
  // to determine which trailing segments in prevSegments remain genuinely uncovered.
  let pIdx = 0;
  for (let rIdx = 0; rIdx < nextSegs.length && pIdx < prevSegments.length; rIdx++) {
    const rNorm = normalizeSpeechCompareText(nextSegs[rIdx].text);
    const firstMatch = consumeNormalizedPrefix(rNorm, prevSegments[pIdx].text);
    if (firstMatch.matched) {
      pIdx += 1;
      let rem = firstMatch.rest;
      while (pIdx < prevSegments.length && rem.length > 0) {
        const nextMatch = consumeNormalizedPrefix(rem, prevSegments[pIdx].text);
        if (!nextMatch.matched) break;
        pIdx += 1;
        rem = nextMatch.rest;
      }
      continue;
    }

    // Incoming segment revised wording inside prevSegments[pIdx]; advance past prevSegments[pIdx]
    // and only consume subsequent segments against characters strictly beyond prevSegments[pIdx]'s span.
    const prevNorm = normalizeSpeechCompareText(prevSegments[pIdx].text);
    let added = rNorm.slice(prevNorm.length);
    pIdx += 1;
    while (pIdx < prevSegments.length && added.length > 0) {
      const nextMatch = consumeNormalizedPrefix(added, prevSegments[pIdx].text);
      if (!nextMatch.matched) break;
      pIdx += 1;
      added = nextMatch.rest;
    }
  }

  for (let i = pIdx; i < prevSegments.length; i++) {
    if (prevSegments[i]?.text.trim()) {
      nextSegs.push(prevSegments[i]);
    }
  }
  return nextSegs;
}

function joinWebkitSegments(segments: ReadonlyArray<WebkitSegmentState | undefined>): string {
  let out = '';
  for (const seg of segments) {
    const piece = (seg?.text ?? '').trim();
    if (!piece) continue;
    out = joinTranscriptParts(out, piece);
  }
  return out;
}

export function speechErrorMessage(code: string, customMessage?: string): string {
  switch (code) {
    case 'not-allowed':
    case 'service-not-allowed':
      return '麦克风或语音识别权限未开启，也可使用系统听写';
    case 'audio-capture':
      return customMessage?.trim() || '未检测到可用麦克风';
    case 'network':
      return '系统语音识别暂不可用，请重试或使用系统听写';
    case 'not-configured':
      return customMessage?.trim() || '请先在设置中配置外置语音转写服务地址';
    default:
      return customMessage?.trim() || '语音识别中断，请重试或使用系统听写';
  }
}

interface DictationAnchor {
  baseValue: string;
  cancelCursor: number;
  baseDraft: string;
  start: number;
  lastWritten: string;
  lastCursor: number;
  hasOutput: boolean;
  /** Span anchor for post-dictation polish (preserved across mid-dictation locale restarts). */
  polishBaseDraft: string;
  polishStart: number;
  committedText: string;
  currentLegText: string;
}

const PREVIEW_SAMPLE_TRANSCRIPT: Record<OrbitLocale, string> = {
  'zh-CN': '检查 hebi8-Orbit 的 worktree 语音听写流程',
  'ja-JP': 'hebi8-Orbit の worktree 音声入力を確認する',
  'en-US': 'Check hebi8-Orbit worktree voice dictation flow',
};

class VoiceDictationController {
  private listeners = new Set<() => void>();
  private beforeStartHooks = new Set<() => Promise<void> | void>();
  private targets = new Map<string, VoiceTargetBinding>();
  private targetOrder: string[] = [];

  private hooks: VoiceDictationTestHooks = {};
  private desktopStatus: DesktopSpeechStatus = { available: false };
  private desktopProbeAttempted = false;

  private gen = 0;
  private snapshot: VoiceDictationSnapshot = {
    phase: 'idle',
    scopeKey: null,
    persistentDraftKey: null,
    inDrawer: false,
    engine: null,
    level: 0,
    locale: 'zh-CN',
    usedBareFallback: false,
    desktopAvailable: false,
  };

  private anchor: DictationAnchor | null = null;
  private activeScopeKey: string | null = null;
  private activePersistentDraftKey: string | null = null;
  private activeContextPrompt = '';
  private activeContextualStrings: string[] = [];
  private activeRecognitionFactory: (() => SpeechRecognitionLike | null) | undefined;

  private startAbort: AbortController | null = null;
  private activeRec: SpeechRecognitionLike | null = null;
  private webkitSegments: Array<{ text: string; isFinal: boolean }> = [];
  private webkitStopping = false;
  private webkitStopTimer: ReturnType<typeof setTimeout> | null = null;
  private webkitEndResolver: (() => void) | null = null;

  private activeDesktopHandle: DesktopSpeechSessionHandle | null = null;
  private desktopStopping = false;
  private desktopEndResolver: (() => void) | null = null;

  private activeRecorder: AudioRecorderHandle | null = null;
  private previewTimer: ReturnType<typeof setTimeout> | null = null;

  private globalKeysBound = false;
  private storeUnsub: (() => void) | null = null;

  private isPreviewMode(): boolean {
    if (typeof this.hooks.previewMode === 'boolean') return this.hooks.previewMode;
    return isPreview;
  }

  private recorderAvailable(): boolean {
    if (this.hooks.hasRecorderSupport) return this.hooks.hasRecorderSupport();
    if (this.hooks.audioRecorderFactory) return true;
    return hasAudioRecorderSupport();
  }

  private emit(): void {
    for (const listener of this.listeners) {
      listener();
    }
  }

  private setSnapshot(patch: Partial<VoiceDictationSnapshot>): void {
    this.snapshot = { ...this.snapshot, ...patch };
    this.emit();
  }

  subscribe = (listener: () => void): (() => void) => {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  };

  registerBeforeStartHook(hook: () => Promise<void> | void): () => void {
    this.beforeStartHooks.add(hook);
    return () => {
      this.beforeStartHooks.delete(hook);
    };
  }

  getSnapshot = (): VoiceDictationSnapshot => this.snapshot;

  getDesktopSpeechStatus = (): DesktopSpeechStatus => this.desktopStatus;

  ensureDesktopSpeechProbed(): void {
    if (this.desktopProbeAttempted) return;
    if (!this.hooks.desktopSpeechProbe && !canProbeDesktopNativeSpeech()) return;
    this.desktopProbeAttempted = true;
    const probeFn = this.hooks.desktopSpeechProbe ?? (() => probeDesktopSpeechStatus());
    void probeFn().then((status) => {
      const changed =
        this.desktopStatus.available !== status.available ||
        this.desktopStatus.engine !== status.engine;
      this.desktopStatus = status;
      if (changed) {
        this.setSnapshot({ desktopAvailable: status.available });
      }
    });
  }

  canDictate(opts: { recognitionFactory?: () => SpeechRecognitionLike | null; voiceSettings?: VoiceSettingsView | null }): boolean {
    if (this.isPreviewMode()) return true;
    if (opts.recognitionFactory) return true;
    const vs = opts.voiceSettings ?? useWorkbenchStore.getState().voiceSettings;
    if (vs?.provider === 'external') {
      return this.recorderAvailable();
    }
    if (this.desktopStatus.available) return true;
    if (getSpeechRecognitionCtor() !== null) return true;
    if (vs?.hubNativeAvailable && this.recorderAvailable()) return true;
    return false;
  }

  registerTarget(binding: VoiceTargetBinding): () => void {
    this.ensureGlobalSubscriptions();
    this.ensureDesktopSpeechProbed();
    this.targets.set(binding.scopeKey, binding);
    this.targetOrder = [...this.targetOrder.filter((k) => k !== binding.scopeKey), binding.scopeKey];
    return () => {
      if (this.targets.get(binding.scopeKey) === binding) {
        this.targets.delete(binding.scopeKey);
        this.targetOrder = this.targetOrder.filter((k) => k !== binding.scopeKey);
        // Never abort cross-session dictation when a target with a persistentDraftKey unmounts.
        // Only abort if the active dictation belongs to an ephemeral scope (no persistentDraftKey).
        if (
          this.snapshot.phase !== 'idle' &&
          this.activeScopeKey === binding.scopeKey &&
          !this.activePersistentDraftKey
        ) {
          void this.cancel();
        }
      }
      if (this.targets.size === 0 && this.snapshot.phase === 'idle') {
        this.teardownGlobalSubscriptions();
      }
    };
  }

  private ensureGlobalSubscriptions(): void {
    if (!this.globalKeysBound && typeof window !== 'undefined') {
      window.addEventListener('keydown', this.handleWindowKeyDown, true);
      this.globalKeysBound = true;
    }
    if (!this.storeUnsub) {
      let prevLocale = useWorkbenchStore.getState().orbitLocale;
      this.storeUnsub = useWorkbenchStore.subscribe((state) => {
        if (state.orbitLocale !== prevLocale) {
          prevLocale = state.orbitLocale;
          this.handleLocaleChanged(state.orbitLocale);
        }
      });
    }
  }

  private teardownGlobalSubscriptions(): void {
    if (this.globalKeysBound && typeof window !== 'undefined') {
      window.removeEventListener('keydown', this.handleWindowKeyDown, true);
      this.globalKeysBound = false;
    }
    if (this.storeUnsub) {
      this.storeUnsub();
      this.storeUnsub = null;
    }
  }

  private handleWindowKeyDown = (e: KeyboardEvent): void => {
    if (e.isComposing) return;

    // Escape cancels starting or listening dictation immediately.
    if (e.key === 'Escape' && (this.snapshot.phase === 'starting' || this.snapshot.phase === 'listening')) {
      e.preventDefault();
      e.stopPropagation();
      void this.cancel();
      return;
    }

    // Cmd/Ctrl+Shift+V toggles dictation on the focused or most recently active Composer.
    if (
      (e.metaKey || e.ctrlKey) &&
      e.shiftKey &&
      !e.altKey &&
      e.key.toLowerCase() === 'v'
    ) {
      if (this.snapshot.phase === 'starting') {
        e.preventDefault();
        e.stopPropagation();
        void this.cancel();
        return;
      }
      if (this.snapshot.phase === 'listening') {
        e.preventDefault();
        e.stopPropagation();
        void this.finish();
        return;
      }
      if (this.snapshot.phase === 'idle') {
        const target = this.pickShortcutTarget();
        if (target && !target.disabled && this.canDictate({ recognitionFactory: target.recognitionFactory })) {
          e.preventDefault();
          e.stopPropagation();
          void this.start(target.scopeKey);
        }
      }
    }
  };

  private pickShortcutTarget(): VoiceTargetBinding | null {
    for (let i = this.targetOrder.length - 1; i >= 0; i--) {
      const t = this.targets.get(this.targetOrder[i]);
      if (t && !t.disabled && t.isFocused?.()) return t;
    }
    for (let i = this.targetOrder.length - 1; i >= 0; i--) {
      const t = this.targets.get(this.targetOrder[i]);
      if (t && !t.disabled && !t.inDrawer) return t;
    }
    for (let i = this.targetOrder.length - 1; i >= 0; i--) {
      const t = this.targets.get(this.targetOrder[i]);
      if (t && !t.disabled) return t;
    }
    return null;
  }

  private readActiveDraftValue(): string {
    if (this.activeScopeKey) {
      const live = this.targets.get(this.activeScopeKey);
      if (live) return live.getValue();
    }
    if (this.activePersistentDraftKey) {
      return composerDrafts.get(this.activePersistentDraftKey).text;
    }
    return this.anchor?.lastWritten ?? '';
  }

  private writeActiveDraftValue(nextValue: string): void {
    const live = this.activeScopeKey ? this.targets.get(this.activeScopeKey) : undefined;
    if (live) {
      live.setValue(nextValue);
      return;
    }
    if (this.activePersistentDraftKey) {
      const stored = composerDrafts.get(this.activePersistentDraftKey);
      composerDrafts.set(this.activePersistentDraftKey, { ...stored, text: nextValue });
    }
  }

  private applyLiveTranscript(transcript: string): boolean {
    const anchor = this.anchor;
    if (!anchor) return false;
    const cur = this.readActiveDraftValue();
    if (cur !== anchor.lastWritten) {
      // User manually edited the draft while dictating — never clobber their edit.
      return false;
    }
    const clean = transcript.trim();
    if (!clean) return true;
    const next = insertTranscriptAtSelection(anchor.baseDraft, clean, anchor.start, anchor.start);
    anchor.lastWritten = next.value;
    anchor.lastCursor = next.cursor;
    anchor.hasOutput = true;
    anchor.currentLegText = clean;
    this.writeActiveDraftValue(next.value);
    return true;
  }

  /**
   * Inserts an asynchronous WAV transcription result without ever losing text when the user
   * manually edited the draft while waiting for `/api/audio/transcribe`.
   */
  private applyCompletedWavTranscript(transcript: string): void {
    const anchor = this.anchor;
    const clean = transcript.trim();
    if (!anchor || !clean) return;
    if (this.applyLiveTranscript(clean)) {
      return;
    }

    // Draft was edited while transcribing: preserve the manual edit and insert at a safe anchor.
    const cur = this.readActiveDraftValue();
    let insertAt = cur.length;
    if (!cur.startsWith(anchor.baseDraft)) {
      const live = this.activeScopeKey ? this.targets.get(this.activeScopeKey) : undefined;
      if (live) {
        const sel = live.getSelection();
        insertAt = Math.max(0, Math.min(cur.length, sel.end));
      }
    }
    const next = insertTranscriptAtSelection(cur, clean, insertAt, insertAt);
    anchor.baseDraft = cur;
    anchor.start = insertAt;
    anchor.polishBaseDraft = cur;
    anchor.polishStart = insertAt;
    anchor.committedText = '';
    anchor.currentLegText = clean;
    anchor.lastWritten = next.value;
    anchor.lastCursor = next.cursor;
    anchor.hasOutput = true;
    this.writeActiveDraftValue(next.value);
  }

  private clearWebkitStopTimer(): void {
    if (this.webkitStopTimer !== null) {
      clearTimeout(this.webkitStopTimer);
      this.webkitStopTimer = null;
    }
  }

  private detachWebkit(mode: 'stop' | 'abort'): void {
    this.clearWebkitStopTimer();
    this.webkitStopping = false;
    const rec = this.activeRec;
    this.activeRec = null;
    const resolver = this.webkitEndResolver;
    this.webkitEndResolver = null;
    if (rec) {
      rec.onresult = null;
      rec.onerror = null;
      rec.onend = null;
      try {
        if (mode === 'stop') rec.stop();
        else rec.abort();
      } catch {
        // ignore already-stopped errors
      }
    }
    resolver?.();
  }

  private cleanupRuntimeHandles(mode: 'abort' | 'reset'): void {
    if (this.previewTimer !== null) {
      clearTimeout(this.previewTimer);
      this.previewTimer = null;
    }
    if (this.startAbort) {
      this.startAbort.abort();
      this.startAbort = null;
    }
    this.detachWebkit('abort');
    if (this.activeDesktopHandle) {
      const h = this.activeDesktopHandle;
      this.activeDesktopHandle = null;
      this.desktopStopping = false;
      const resolver = this.desktopEndResolver;
      this.desktopEndResolver = null;
      if (mode === 'abort') {
        void h.cancel();
      }
      resolver?.();
    }
    if (this.activeRecorder) {
      const rec = this.activeRecorder;
      this.activeRecorder = null;
      rec.cancel();
    }
  }

  private resetToIdle(focusCursor?: number): void {
    const scope = this.activeScopeKey;
    const live = scope ? this.targets.get(scope) : undefined;
    this.cleanupRuntimeHandles('reset');
    this.anchor = null;
    this.activeScopeKey = null;
    this.activePersistentDraftKey = null;
    this.activeContextPrompt = '';
    this.activeContextualStrings = [];
    this.activeRecognitionFactory = undefined;
    this.webkitSegments = [];
    this.setSnapshot({
      phase: 'idle',
      scopeKey: null,
      persistentDraftKey: null,
      inDrawer: false,
      engine: null,
      level: 0,
      usedBareFallback: false,
    });
    if (typeof focusCursor === 'number' && live) {
      live.focusCursor(focusCursor);
    }
    if (this.targets.size === 0) {
      this.teardownGlobalSubscriptions();
    }
  }

  async start(scopeKey: string): Promise<void> {
    const target = this.targets.get(scopeKey);
    if (!target || target.disabled) return;

    // Coordinate microphone ownership with peer voice controllers (e.g. Pure Voice Mode).
    for (const hook of [...this.beforeStartHooks]) {
      try {
        await hook();
      } catch {
        // ignore peer teardown errors
      }
    }

    // Never preempt or roll back a completed recording that is finalizing, transcribing, or polishing.
    const initialPhase = this.snapshot.phase;
    if (
      initialPhase === 'stopping' ||
      initialPhase === 'transcribing' ||
      initialPhase === 'polishing'
    ) {
      toast('上一条听写正在完成写入，请稍候');
      return;
    }

    // If another session is actively listening, finish and preserve it rather than rolling back its text.
    if (initialPhase === 'listening') {
      await this.finish();
      if (this.snapshot.phase !== 'idle') return;
    } else if (initialPhase === 'starting') {
      await this.cancel();
      if (this.snapshot.phase !== 'idle') return;
    }

    const activeTarget = this.targets.get(scopeKey);
    if (!activeTarget || activeTarget.disabled) return;

    const myGen = ++this.gen;
    const locale = useWorkbenchStore.getState().orbitLocale ?? 'zh-CN';
    const vs = useWorkbenchStore.getState().voiceSettings;
    const ctxInput = activeTarget.getContextInput?.() ?? {};
    const dictCtx = buildDictationContext({
      ...ctxInput,
      customVocabulary: ctxInput.customVocabulary ?? vs?.customVocabulary,
    });

    const cur = activeTarget.getValue();
    const sel = activeTarget.getSelection();
    const startIdx = Math.max(0, Math.min(cur.length, sel.start));
    const endIdx = Math.max(startIdx, Math.min(cur.length, sel.end));
    const baseDraft = cur.slice(0, startIdx) + cur.slice(endIdx);

    this.activeScopeKey = scopeKey;
    this.activePersistentDraftKey = activeTarget.persistentDraftKey ?? null;
    this.activeContextPrompt = dictCtx.prompt;
    this.activeContextualStrings = dictCtx.terms;
    this.activeRecognitionFactory = activeTarget.recognitionFactory;
    this.anchor = {
      baseValue: cur,
      cancelCursor: startIdx,
      baseDraft,
      start: startIdx,
      lastWritten: cur,
      lastCursor: endIdx,
      hasOutput: false,
      polishBaseDraft: baseDraft,
      polishStart: startIdx,
      committedText: '',
      currentLegText: '',
    };
    this.webkitSegments = [];
    this.startAbort = new AbortController();

    this.setSnapshot({
      phase: 'starting',
      scopeKey,
      persistentDraftKey: this.activePersistentDraftKey,
      inDrawer: Boolean(target.inDrawer),
      engine: null,
      level: 0,
      locale,
      usedBareFallback: false,
    });

    // 1. Preview mode (?preview=1): 100% in-memory simulation with zero mic / SpeechRecognition / network calls.
    if (this.isPreviewMode()) {
      const delay = this.hooks.previewDelayMs ?? 30;
      await new Promise<void>((resolve) => {
        this.previewTimer = setTimeout(() => {
          this.previewTimer = null;
          resolve();
        }, delay);
      });
      if (this.gen !== myGen) return;
      this.setSnapshot({ phase: 'listening', engine: 'preview', level: 0.42 });
      this.applyLiveTranscript(PREVIEW_SAMPLE_TRANSCRIPT[locale] ?? PREVIEW_SAMPLE_TRANSCRIPT['zh-CN']);
      return;
    }

    // 2. External OpenAI-compatible ASR mode -> 16 kHz WAV recorder -> POST /api/audio/transcribe.
    if (vs?.provider === 'external') {
      if (!vs.endpointUrl?.trim()) {
        toast(speechErrorMessage('not-configured'), 'err');
        this.resetToIdle();
        return;
      }
      await this.startRecorderEngine(myGen, 'external_wav');
      return;
    }

    // 3. Native mode priority:
    //    (a) Desktop shell in-process Apple Speech streaming
    //    (b) Browser WebKit SpeechRecognition
    //    (c) Network-wide Hub native WAV fallback (when hubNativeAvailable && recorder available)
    if (!target.recognitionFactory && this.desktopStatus.available) {
      await this.startDesktopNativeEngine(myGen, locale);
      return;
    }

    if (!target.recognitionFactory && isIosShell() && vs?.hubNativeAvailable && this.recorderAvailable()) {
      await this.startRecorderEngine(myGen, 'hub_native_wav');
      return;
    }

    if (target.recognitionFactory || getSpeechRecognitionCtor()) {
      this.startWebkitEngine(myGen, locale);
      return;
    }

    if (vs?.hubNativeAvailable && this.recorderAvailable()) {
      await this.startRecorderEngine(myGen, 'hub_native_wav');
      return;
    }

    toast('当前浏览器不支持语音听写', 'err');
    this.resetToIdle();
  }

  private async startRecorderEngine(myGen: number, engine: 'external_wav' | 'hub_native_wav'): Promise<void> {
    const abortSignal = this.startAbort?.signal;
    const factory = this.hooks.audioRecorderFactory ?? startAudioRecorder;
    try {
      const handle = await factory(
        {
          onLevel: (level) => {
            if (this.gen !== myGen || this.snapshot.phase !== 'listening') return;
            this.setSnapshot({ level });
          },
          onBareFallback: () => {
            if (this.gen !== myGen) return;
            this.setSnapshot({ usedBareFallback: true });
          },
          onError: (code, msg) => {
            if (this.gen !== myGen) return;
            toast(speechErrorMessage(code, msg), 'err');
            this.resetToIdle();
          },
        },
        { signal: abortSignal },
      );
      if (this.gen !== myGen || abortSignal?.aborted) {
        handle.cancel();
        return;
      }
      this.activeRecorder = handle;
      this.setSnapshot({ phase: 'listening', engine });
    } catch (err) {
      if (this.gen !== myGen) return;
      const msg = err instanceof Error ? err.message : '';
      const name = err instanceof Error ? err.name : '';
      const code =
        name === 'NotAllowedError' || name === 'PermissionDeniedError'
          ? 'not-allowed'
          : name === 'NotFoundError'
            ? 'audio-capture'
            : 'audio-capture';
      toast(speechErrorMessage(code, code === 'not-allowed' ? undefined : msg), 'err');
      this.resetToIdle();
    }
  }

  private async startDesktopNativeEngine(myGen: number, locale: OrbitLocale): Promise<void> {
    const starter = this.hooks.desktopSpeechStarter ?? startDesktopNativeSpeech;
    const abortSignal = this.startAbort?.signal;
    this.desktopStopping = false;

    try {
      const handle = await starter({
        locale,
        contextualStrings: this.activeContextualStrings,
        signal: abortSignal,
        onEvent: (ev) => {
          if (this.gen !== myGen) return;
          switch (ev.type) {
            case 'listening':
              if (this.snapshot.phase === 'starting') {
                this.setSnapshot({ phase: 'listening', engine: 'desktop_native' });
              }
              break;
            case 'level':
              if (this.snapshot.phase === 'listening') {
                this.setSnapshot({ level: ev.rms });
              }
              break;
            case 'fallback':
              this.setSnapshot({ usedBareFallback: true });
              break;
            case 'transcript': {
              const ok = this.applyLiveTranscript(ev.text);
              if (!ok) {
                void this.cancelDueToManualEdit(myGen);
              }
              break;
            }
            case 'error':
              toast(speechErrorMessage(ev.code, ev.message), 'err');
              this.resetToIdle();
              break;
            case 'ended': {
              const resolver = this.desktopEndResolver;
              this.desktopEndResolver = null;
              if (this.desktopStopping) {
                resolver?.();
                return;
              }
              // Stream ended unexpectedly without finish() — preserve draft and return to idle.
              const cursor = this.anchor?.lastCursor;
              this.resetToIdle(cursor);
              break;
            }
          }
        },
      });
      if (this.gen !== myGen || abortSignal?.aborted) {
        void handle.cancel();
        return;
      }
      this.activeDesktopHandle = handle;
    } catch (err) {
      if (this.gen !== myGen) return;
      // If desktop native start fails with transport/not-available, surface error cleanly.
      const msg = err instanceof Error ? err.message : undefined;
      toast(speechErrorMessage('native-error', msg), 'err');
      this.resetToIdle();
    }
  }

  private startWebkitEngine(myGen: number, locale: OrbitLocale): void {
    const ctor = this.activeRecognitionFactory ? null : getSpeechRecognitionCtor();
    const rec = this.activeRecognitionFactory ? this.activeRecognitionFactory() : ctor ? new ctor() : null;
    if (!rec) {
      toast('当前浏览器不支持语音听写', 'err');
      this.resetToIdle();
      return;
    }

    this.webkitSegments = [];
    this.webkitStopping = false;
    rec.continuous = true;
    rec.interimResults = true;
    rec.lang = locale;

    rec.onresult = (ev) => {
      if (this.gen !== myGen || this.activeRec !== rec || !this.anchor) return;
      const cur = this.readActiveDraftValue();
      if (cur !== this.anchor.lastWritten) {
        this.detachWebkit('stop');
        this.resetToIdle();
        return;
      }
      this.webkitSegments = mergeWebkitResultSegments(this.webkitSegments, ev.results);
      const transcript = joinWebkitSegments(this.webkitSegments);
      if (!transcript) return;
      this.applyLiveTranscript(transcript);
    };

    rec.onerror = (ev) => {
      if (this.gen !== myGen || this.activeRec !== rec) return;
      const code = (ev.error ?? '').trim();
      if (code === 'aborted' || code === 'no-speech') return;
      this.detachWebkit('abort');
      toast(speechErrorMessage(code), 'err');
      this.resetToIdle();
    };

    rec.onend = () => {
      if (this.gen !== myGen || this.activeRec !== rec) return;
      this.clearWebkitStopTimer();
      const wasStopping = this.webkitStopping;
      this.webkitStopping = false;
      this.activeRec = null;
      const resolver = this.webkitEndResolver;
      this.webkitEndResolver = null;
      if (wasStopping) {
        resolver?.();
        return;
      }
      // Natural end from browser -> keep transcript and run polish if enabled.
      void this.finalizeAndMaybePolish(myGen);
    };

    this.activeRec = rec;
    try {
      rec.start();
      this.setSnapshot({ phase: 'listening', engine: 'webkit', locale });
    } catch {
      this.detachWebkit('abort');
      toast(speechErrorMessage('not-allowed'), 'err');
      this.resetToIdle();
    }
  }

  private async cancelDueToManualEdit(myGen: number): Promise<void> {
    if (this.gen !== myGen) return;
    this.gen += 1;
    this.cleanupRuntimeHandles('abort');
    this.resetToIdle();
  }

  private handleLocaleChanged(nextLocale: OrbitLocale): void {
    if (this.snapshot.phase !== 'listening') return;
    if (this.snapshot.locale === nextLocale) return;

    const myGen = this.gen;
    const engine = this.snapshot.engine;

    // For WAV recorders, simply update the target language for upload.
    if (engine === 'external_wav' || engine === 'hub_native_wav' || engine === 'preview') {
      this.setSnapshot({ locale: nextLocale });
      return;
    }

    // Rebase or advance anchor for streaming engines (webkit / desktop_native) without dropping draft text.
    const prev = this.anchor;
    const cur = this.readActiveDraftValue();
    if (prev && cur === prev.lastWritten) {
      if (prev.hasOutput) {
        const insertAt = Math.max(0, Math.min(cur.length, prev.lastCursor));
        prev.committedText = joinTranscriptParts(prev.committedText, prev.currentLegText);
        prev.currentLegText = '';
        prev.baseDraft = cur;
        prev.start = insertAt;
        prev.lastWritten = cur;
        prev.lastCursor = insertAt;
        prev.hasOutput = false;
      }
      // If !prev.hasOutput, keep prev untouched so any unconsumed selection range is preserved!
    } else {
      // User edited manually before switching locale: rebase baseline so Cancel restores manual edit.
      const live = this.activeScopeKey ? this.targets.get(this.activeScopeKey) : undefined;
      const sel = live?.getSelection() ?? { start: cur.length, end: cur.length };
      const startIdx = Math.max(0, Math.min(cur.length, sel.start));
      const endIdx = Math.max(startIdx, Math.min(cur.length, sel.end));
      const baseDraft = cur.slice(0, startIdx) + cur.slice(endIdx);
      this.anchor = {
        baseValue: cur,
        cancelCursor: startIdx,
        baseDraft,
        start: startIdx,
        lastWritten: cur,
        lastCursor: endIdx,
        hasOutput: false,
        polishBaseDraft: baseDraft,
        polishStart: startIdx,
        committedText: '',
        currentLegText: '',
      };
    }

    if (engine === 'webkit') {
      this.detachWebkit('abort');
      this.startWebkitEngine(myGen, nextLocale);
      return;
    }

    if (engine === 'desktop_native') {
      if (this.activeDesktopHandle) {
        const oldHandle = this.activeDesktopHandle;
        this.activeDesktopHandle = null;
        this.desktopStopping = true;
        void oldHandle.cancel();
      }
      this.setSnapshot({ phase: 'starting', locale: nextLocale });
      void this.startDesktopNativeEngine(myGen, nextLocale);
    }
  }

  async finish(): Promise<void> {
    if (this.snapshot.phase === 'idle' || this.snapshot.phase === 'stopping' || this.snapshot.phase === 'transcribing' || this.snapshot.phase === 'polishing') {
      return;
    }
    if (this.snapshot.phase === 'starting') {
      await this.cancel();
      return;
    }

    const myGen = this.gen;
    const engine = this.snapshot.engine;

    if (engine === 'preview') {
      await this.finalizeAndMaybePolish(myGen);
      return;
    }

    if (engine === 'webkit') {
      const rec = this.activeRec;
      if (!rec) {
        await this.finalizeAndMaybePolish(myGen);
        return;
      }
      this.setSnapshot({ phase: 'stopping' });
      this.webkitStopping = true;
      await new Promise<void>((resolve) => {
        this.webkitEndResolver = resolve;
        this.clearWebkitStopTimer();
        this.webkitStopTimer = setTimeout(() => {
          if (this.gen !== myGen) {
            resolve();
            return;
          }
          this.detachWebkit('abort');
          resolve();
        }, 600);
        try {
          rec.stop();
        } catch {
          this.detachWebkit('abort');
          resolve();
        }
      });
      if (this.gen !== myGen) return;
      await this.finalizeAndMaybePolish(myGen);
      return;
    }

    if (engine === 'desktop_native') {
      const handle = this.activeDesktopHandle;
      if (!handle) {
        await this.finalizeAndMaybePolish(myGen);
        return;
      }
      this.setSnapshot({ phase: 'stopping' });
      this.desktopStopping = true;
      const endedPromise = new Promise<void>((resolve) => {
        this.desktopEndResolver = resolve;
      });
      await handle.stop();
      await Promise.race([
        endedPromise,
        new Promise<void>((resolve) => setTimeout(resolve, 100)),
      ]);
      this.activeDesktopHandle = null;
      this.desktopStopping = false;
      this.desktopEndResolver = null;
      if (this.gen !== myGen) return;
      await this.finalizeAndMaybePolish(myGen);
      return;
    }

    if (engine === 'external_wav' || engine === 'hub_native_wav') {
      const recorder = this.activeRecorder;
      this.activeRecorder = null;
      if (!recorder) {
        this.resetToIdle();
        return;
      }
      this.setSnapshot({ phase: 'transcribing', level: 0 });
      let clip;
      try {
        clip = await recorder.stop();
      } catch (err) {
        if (this.gen !== myGen) return;
        toast(speechErrorMessage('audio-capture', err instanceof Error ? err.message : undefined), 'err');
        this.resetToIdle();
        return;
      }
      if (this.gen !== myGen) return;
      if (!clip || clip.sampleCount === 0) {
        this.resetToIdle(this.anchor?.cancelCursor);
        return;
      }

      const transcribeFn =
        this.hooks.transcribeAudio ??
        ((blob, opts) => api.transcribeAudio(blob, opts));
      try {
        const res = await transcribeFn(clip.blob, {
          language: localeToIso639(this.snapshot.locale),
          prompt: this.activeContextPrompt,
          provider: engine === 'external_wav' ? 'external' : 'native',
        });
        if (this.gen !== myGen) return;
        const text = (res.text ?? '').trim();
        if (text) {
          this.applyCompletedWavTranscript(text);
        }
      } catch (err) {
        if (this.gen !== myGen) return;
        toast(err instanceof Error ? err.message : '语音转写失败', 'err');
        this.resetToIdle(this.anchor?.cancelCursor);
        return;
      }

      await this.finalizeAndMaybePolish(myGen);
    }
  }

  private async finalizeAndMaybePolish(myGen: number): Promise<void> {
    if (this.gen !== myGen) return;
    const anchor = this.anchor;
    if (!anchor) {
      this.resetToIdle();
      return;
    }

    const rawSpan = joinTranscriptParts(anchor.committedText, anchor.currentLegText);
    const vs = useWorkbenchStore.getState().voiceSettings;
    if (rawSpan && shouldRunVoicePolish(vs, this.isPreviewMode())) {
      this.setSnapshot({ phase: 'polishing', level: 0 });
      const polishFn = this.hooks.polishAudioText ?? ((req) => api.polishAudioText(req));
      try {
        const res = await polishFn({
          text: rawSpan,
          context: this.activeContextPrompt,
        });
        if (this.gen !== myGen) return;
        const cleaned = (res.text ?? '').trim();
        if (cleaned) {
          if (this.readActiveDraftValue() === anchor.lastWritten) {
            const next = insertTranscriptAtSelection(
              anchor.polishBaseDraft,
              cleaned,
              anchor.polishStart,
              anchor.polishStart,
            );
            anchor.lastWritten = next.value;
            anchor.lastCursor = next.cursor;
            this.writeActiveDraftValue(next.value);
          } else if (cleaned !== rawSpan) {
            toast('检测到草稿已手动修改，已保留当前内容', 'info', {
              label: '复制纠偏文本',
              onClick: () => {
                void navigator.clipboard?.writeText?.(cleaned);
              },
            });
          }
        }
      } catch {
        if (this.gen !== myGen) return;
        toast('听写纠偏失败，已保留原文', 'err');
      }
    }

    if (this.gen !== myGen) return;
    const cursor = anchor.lastCursor;
    this.resetToIdle(cursor);
  }

  async cancel(): Promise<void> {
    if (this.snapshot.phase === 'idle') return;
    const isFinalizing =
      this.snapshot.phase === 'stopping' ||
      this.snapshot.phase === 'transcribing' ||
      this.snapshot.phase === 'polishing';
    const anchor = this.anchor;
    const cur = this.readActiveDraftValue();
    const shouldRestore = Boolean(
      !isFinalizing && anchor && cur === anchor.lastWritten && cur !== anchor.baseValue,
    );
    const restoreVal = anchor?.baseValue ?? '';
    const restoreCursor = anchor?.cancelCursor;

    this.gen += 1;
    this.cleanupRuntimeHandles('abort');

    if (shouldRestore) {
      this.writeActiveDraftValue(restoreVal);
    }
    this.resetToIdle(restoreCursor);
  }

  setTestHooks(next: VoiceDictationTestHooks): void {
    this.hooks = { ...this.hooks, ...next };
  }

  resetForTests(): void {
    this.gen += 1;
    this.cleanupRuntimeHandles('abort');
    this.teardownGlobalSubscriptions();
    this.targets.clear();
    this.targetOrder = [];
    this.hooks = {};
    this.desktopStatus = { available: false };
    this.desktopProbeAttempted = false;
    this.anchor = null;
    this.activeScopeKey = null;
    this.activePersistentDraftKey = null;
    this.activeContextPrompt = '';
    this.activeContextualStrings = [];
    this.activeRecognitionFactory = undefined;
    this.webkitSegments = [];
    this.snapshot = {
      phase: 'idle',
      scopeKey: null,
      persistentDraftKey: null,
      inDrawer: false,
      engine: null,
      level: 0,
      locale: 'zh-CN',
      usedBareFallback: false,
      desktopAvailable: false,
    };
    this.emit();
  }
}

export const voiceDictationController = new VoiceDictationController();
