import type {
  AudioPolishResponse,
  AudioSpeechRequest,
  AudioTranscribeResponse,
  VoiceInterruptNote,
  VoiceInterruptRequest,
  VoiceInterruptResponse,
  VoiceProviderMode,
} from '../generated/protocol';
import { isPreview } from '../preview/mode';
import { toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import { api, ApiError } from './api';
import { hasAudioRecorderSupport, startPcmCaptureStream, type PcmCaptureHandle } from './audioRecorder';
import { buildDictationContext, localeToIso639, type DictationContextInput } from './dictationContext';
import { voiceDictationController } from './voiceDictation';
import { encodeWav16kMonoBlob } from './voiceDsp';
import {
  canUseExternalTts,
  classifyVoiceUtterance,
  computeInterruptedSayPrefix,
  detectSpeechLang,
  estimateChunkDurationMs,
  shouldRunVoicePolish,
  splitSpokenSentences,
  stripSpeakableMarkdown,
  type InterruptedSayPrefix,
  type VoiceCallInputMode,
  type VoiceUtteranceClassification,
} from './voice/speechText';
import {
  MIN_UTTERANCE_SAMPLES,
  TARGET_SAMPLE_RATE,
  VoiceVadEngine,
  type VoiceVadFrameInput,
  type VoiceVadFrameOutput,
} from './voice/vadEngine';

export {
  canUseExternalTts,
  classifyVoiceUtterance,
  computeInterruptedSayPrefix,
  detectSpeechLang,
  splitSpokenSentences,
  stripSpeakableMarkdown,
  VoiceVadEngine,
};
export type {
  InterruptedSayPrefix,
  VoiceCallInputMode,
  VoiceUtteranceClassification,
  VoiceVadFrameInput,
  VoiceVadFrameOutput,
};

export type VoiceCallPhase =
  | 'idle'
  | 'starting'
  | 'listening'
  | 'transcribing'
  | 'thinking'
  | 'speaking';

export interface VoiceCallSnapshot {
  active: boolean;
  phase: VoiceCallPhase;
  taskId: string | null;
  scopeKey: string | null;
  inputMode: VoiceCallInputMode;
  pttPressed: boolean;
  muted: boolean;
  level: number;
  speakingEventId: string | null;
}

export type VoiceCallSubmitResult =
  | string
  | { taskId: string; baselineSeq?: number }
  | void;

export interface VoiceCallTargetBinding {
  scopeKey: string;
  taskId: string | null;
  inDrawer?: boolean;
  disabled?: boolean;
  isBusy: () => boolean;
  getBaselineSeq?: () => number;
  getContextInput?: () => DictationContextInput;
  onVoiceInterrupted?: () => void;
  onSubmitUtterance: (
    text: string,
    callGen: number,
    voiceInterrupt?: VoiceInterruptNote,
  ) => Promise<VoiceCallSubmitResult> | VoiceCallSubmitResult;
}

export interface VoiceReplyCandidate {
  eventId: string;
  seq: number;
  text: string;
  spoken?: string;
  phase?: 'commentary' | 'final_answer';
  edited?: boolean;
  interrupted?: boolean;
  late?: boolean;
}

export interface VoiceCallTestHooks {
  previewMode?: boolean | null;
  previewSpeakMs?: number;
  thinkingPulseInitialMs?: number;
  thinkingPulseRepeatMs?: number;
  hasMicSupport?: (() => boolean) | null;
  getUserMedia?: ((constraints: MediaStreamConstraints) => Promise<MediaStream>) | null;
  createAudioContext?: (() => AudioContext) | null;
  transcribeAudio?: ((blob: Blob, opts: { language?: string; prompt?: string; provider?: VoiceProviderMode }) => Promise<AudioTranscribeResponse>) | null;
  polishAudioText?: ((req: { text: string; context?: string }) => Promise<AudioPolishResponse>) | null;
  synthesizeSpeech?: ((req: AudioSpeechRequest, signal?: AbortSignal) => Promise<Blob>) | null;
  playAudioBlob?: ((blob: Blob, signal: AbortSignal) => Promise<void>) | null;
  speakBrowser?: ((text: string, lang: string, signal: AbortSignal) => Promise<void>) | null;
  interruptVoiceSay?: ((taskId: string, req: VoiceInterruptRequest) => Promise<VoiceInterruptResponse | void>) | null;
  playEarcon?: ((kind: 'commit' | 'thinking_pulse') => void) | null;
  getPlaybackProgress?: (() => number) | null;
}

const THINKING_PULSE_INITIAL_MS = 2200;
const THINKING_PULSE_REPEAT_MS = 4000;

interface QueuedSpeechItem {
  eventId: string;
  taskId?: string | null;
  bodyText: string;
  spokenText?: string;
  text: string;
  phase?: 'commentary' | 'final_answer';
  lang?: string;
}

interface ActivePlaybackCursor {
  taskId: string | null;
  eventId: string;
  bodyText: string;
  spokenText?: string;
  phase?: 'commentary' | 'final_answer';
  sentences: string[];
  currentChunkIndex: number;
  chunkStartedAt: number;
  chunkEstimatedMs: number;
  audioStarted: boolean;
  currentChunkStarted: boolean;
  skipRemainingSentences: boolean;
  abortCtrl: AbortController;
}

interface CapturedUtteranceInterrupt extends VoiceInterruptNote {
  taskId: string;
}

interface QueuedUtterance {
  pcm16k: Float32Array;
  inputMode: VoiceCallInputMode;
  interrupt: CapturedUtteranceInterrupt | null;
}

function isEditableKeyboardTarget(target: EventTarget | null): boolean {
  if (!target || typeof HTMLElement === 'undefined' || !(target instanceof HTMLElement)) {
    return false;
  }
  const tag = target.tagName;
  if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT') return true;
  return Boolean(target.isContentEditable);
}

class VoiceCallController {
  private listeners = new Set<() => void>();
  private targets = new Map<string, VoiceCallTargetBinding>();
  private hooks: VoiceCallTestHooks = {};

  private snapshot: VoiceCallSnapshot = {
    active: false,
    phase: 'idle',
    taskId: null,
    scopeKey: null,
    inputMode: 'vad',
    pttPressed: false,
    muted: false,
    level: 0,
    speakingEventId: null,
  };

  private callGen = 0;
  private playbackGen = 0;
  private vad = new VoiceVadEngine();

  // Shared streaming PCM capture handle & abort controller
  private micStream: PcmCaptureHandle | null = null;
  private micAbort: AbortController | null = null;

  // Speech playback resources
  private speechQueue: QueuedSpeechItem[] = [];
  private deferredReplies: QueuedSpeechItem[] = [];
  private speechRunning = false;
  private playbackAbort: AbortController | null = null;
  private activeAudio: HTMLAudioElement | null = null;
  private activeAudioUrl: string | null = null;
  private previewSpeakTimer: ReturnType<typeof setTimeout> | null = null;
  private activePlayback: ActivePlaybackCursor | null = null;
  private userSpeaking = false;
  private activeCaptureInterrupt: CapturedUtteranceInterrupt | null = null;
  private activeCaptureMode: VoiceCallInputMode | null = null;
  private thinkingPulseTimer: ReturnType<typeof setTimeout> | null = null;
  private ttsFallbackNotified = false;
  private audioPlayErrorNotified = false;

  // Bus reply deduplication for active Voice Call session
  private seenReplyIds = new Set<string>();
  private baselineReplySeq = 0;
  private utteranceQueue: QueuedUtterance[] = [];
  private processingUtterance = false;
  private handoffTaskId: string | null = null;
  private handoffBaselineSeq = 0;
  private handoffTimer: ReturnType<typeof setTimeout> | null = null;

  private globalKeysBound = false;

  constructor() {
    voiceDictationController.registerBeforeStartHook(() => {
      if (this.snapshot.active) {
        this.stop();
      }
    });
  }

  private isPreviewMode(): boolean {
    if (typeof this.hooks.previewMode === 'boolean') return this.hooks.previewMode;
    return isPreview;
  }

  canUseVoiceCall(): boolean {
    if (this.isPreviewMode()) return true;
    if (this.hooks.hasMicSupport) return this.hooks.hasMicSupport();
    if (this.hooks.getUserMedia) return true;
    return hasAudioRecorderSupport();
  }

  private emit(): void {
    for (const fn of this.listeners) fn();
  }

  private setSnapshot(patch: Partial<VoiceCallSnapshot>): void {
    this.snapshot = { ...this.snapshot, ...patch };
    this.emit();
  }

  subscribe = (listener: () => void): (() => void) => {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  };

  getSnapshot = (): VoiceCallSnapshot => this.snapshot;

  getCallGen = (): number => this.callGen;

  isCallGenActive(expectedGen?: number): boolean {
    if (!this.snapshot.active) return false;
    if (typeof expectedGen === 'number' && this.callGen !== expectedGen) return false;
    return true;
  }

  /**
   * Arms seamless handoff from a standalone composer (e.g. New Thread) to a destination task
   * before navigation unmounts the source composer, preserving the pre-send event seq watermark
   * so existing tasks (such as Hebi8) never replay historical bus_say bubbles.
   */
  prepareHandoff(taskId: string, baselineSeq = 0, expectedGen?: number): void {
    const nextTaskId = taskId.trim();
    if (!this.isCallGenActive(expectedGen) || !nextTaskId) return;
    if (this.snapshot.taskId && this.snapshot.taskId !== nextTaskId) return;
    if (this.handoffTaskId === nextTaskId || this.snapshot.taskId === nextTaskId) return;

    const nextBaseline = Math.max(0, baselineSeq);
    this.handoffTaskId = nextTaskId;
    this.handoffBaselineSeq = nextBaseline;
    this.seenReplyIds.clear();
    this.baselineReplySeq = nextBaseline;

    for (const binding of this.targets.values()) {
      if (!binding.disabled && binding.taskId === nextTaskId) {
        if (this.handoffTimer !== null) {
          clearTimeout(this.handoffTimer);
          this.handoffTimer = null;
        }
        this.handoffTaskId = null;
        this.handoffBaselineSeq = 0;
        this.setSnapshot({
          scopeKey: binding.scopeKey,
          taskId: nextTaskId,
        });
        return;
      }
    }

    this.setSnapshot({ taskId: nextTaskId });
  }

  registerTarget(binding: VoiceCallTargetBinding): () => void {
    this.targets.set(binding.scopeKey, binding);

    // Complete seamless handoff ONLY into a ready (non-disabled) destination target.
    if (
      this.snapshot.active &&
      this.handoffTaskId &&
      !binding.disabled &&
      binding.taskId &&
      binding.taskId === this.handoffTaskId
    ) {
      if (this.handoffTimer !== null) {
        clearTimeout(this.handoffTimer);
        this.handoffTimer = null;
      }
      this.handoffTaskId = null;
      if (this.handoffBaselineSeq > this.baselineReplySeq) {
        this.baselineReplySeq = this.handoffBaselineSeq;
      }
      this.handoffBaselineSeq = 0;
      this.setSnapshot({
        scopeKey: binding.scopeKey,
        taskId: binding.taskId,
      });
    }

    return () => {
      if (this.targets.get(binding.scopeKey) === binding) {
        this.targets.delete(binding.scopeKey);
        if (this.snapshot.active && this.snapshot.scopeKey === binding.scopeKey) {
          if (this.handoffTaskId) {
            if (this.handoffTimer !== null) clearTimeout(this.handoffTimer);
            this.handoffTimer = setTimeout(() => {
              this.handoffTimer = null;
              if (this.handoffTaskId) {
                this.handoffTaskId = null;
                this.handoffBaselineSeq = 0;
                this.stop();
              }
            }, 5000);
          } else {
            const awaitingOrSpeaking =
              this.snapshot.phase === 'thinking' ||
              this.snapshot.phase === 'speaking' ||
              this.snapshot.phase === 'transcribing' ||
              binding.isBusy();
            this.stop();
            if (!this.isPreviewMode() && typeof window !== 'undefined') {
              toast(
                awaitingOrSpeaking
                  ? '已离开当前会话，实时语音已挂断；新回复将通过系统通知提醒'
                  : '已离开当前会话，实时语音已自动挂断',
              );
            }
          }
        }
      }
    };
  }

  private ensureKeyListeners(): void {
    if (this.globalKeysBound || typeof window === 'undefined') return;
    window.addEventListener('keydown', this.handleWindowKeyDown, true);
    window.addEventListener('keyup', this.handleWindowKeyUp, true);
    this.globalKeysBound = true;
  }

  private removeKeyListeners(): void {
    if (!this.globalKeysBound || typeof window === 'undefined') return;
    window.removeEventListener('keydown', this.handleWindowKeyDown, true);
    window.removeEventListener('keyup', this.handleWindowKeyUp, true);
    this.globalKeysBound = false;
  }

  private handleWindowKeyDown = (e: KeyboardEvent): void => {
    if (!this.snapshot.active || e.isComposing) return;
    if (e.key === 'Escape') {
      e.preventDefault();
      e.stopPropagation();
      this.stop();
      return;
    }
    if (
      this.snapshot.inputMode === 'ptt' &&
      e.code === 'Space' &&
      !e.repeat &&
      !e.metaKey &&
      !e.ctrlKey &&
      !e.altKey &&
      !isEditableKeyboardTarget(e.target)
    ) {
      e.preventDefault();
      this.setPttPressed(true);
    }
  };

  private handleWindowKeyUp = (e: KeyboardEvent): void => {
    if (!this.snapshot.active) return;
    if (this.snapshot.inputMode === 'ptt' && e.code === 'Space' && this.snapshot.pttPressed) {
      e.preventDefault();
      this.setPttPressed(false);
    }
  };

  setInputMode(mode: VoiceCallInputMode): void {
    if (this.snapshot.inputMode === mode) return;
    this.vad.reset();
    this.userSpeaking = false;
    this.activeCaptureInterrupt = null;
    this.activeCaptureMode = null;
    this.setSnapshot({ inputMode: mode, pttPressed: false });
    this.flushDeferredReplies();
  }

  toggleMute(): void {
    if (!this.snapshot.active) return;
    const nextMuted = !this.snapshot.muted;
    if (nextMuted) {
      this.vad.reset();
      this.userSpeaking = false;
      this.activeCaptureInterrupt = null;
      this.activeCaptureMode = null;
    }
    this.setSnapshot({ muted: nextMuted, level: nextMuted ? 0 : this.snapshot.level, pttPressed: false });
    if (nextMuted) {
      this.flushDeferredReplies();
    }
  }

  setPttPressed(pressed: boolean): void {
    if (!this.snapshot.active || this.snapshot.inputMode !== 'ptt' || this.snapshot.muted) return;
    if (this.snapshot.pttPressed === pressed) return;
    if (pressed) {
      this.clearThinkingPulseTimer();
      this.userSpeaking = true;
      this.activeCaptureMode = 'ptt';
      if (this.activePlayback !== null) {
        this.activeCaptureInterrupt = this.captureInterruptSnapshot();
        this.stopPlayback();
      } else {
        this.activeCaptureInterrupt = null;
        if (this.snapshot.phase === 'thinking') {
          this.setSnapshot({ phase: 'listening' });
        }
      }
      this.setSnapshot({ pttPressed: true });
      return;
    }
    this.setSnapshot({ pttPressed: false });
    if (!this.vad.isCapturing()) {
      this.userSpeaking = false;
      this.activeCaptureInterrupt = null;
      this.activeCaptureMode = null;
      this.flushDeferredReplies();
    }
  }

  private isUserCaptureOrTranscribeActive(): boolean {
    return (
      this.userSpeaking ||
      this.snapshot.pttPressed ||
      this.processingUtterance ||
      this.utteranceQueue.length > 0 ||
      this.snapshot.phase === 'transcribing'
    );
  }

  private enqueueIncomingReply(item: QueuedSpeechItem): void {
    if (this.isUserCaptureOrTranscribeActive()) {
      this.deferredReplies = this.deferredReplies.filter((q) => q.phase === 'final_answer');
      this.deferredReplies.push(item);
      return;
    }
    if (this.speechRunning || this.speechQueue.length > 0) {
      this.speechQueue = this.speechQueue.filter((q) => q.phase === 'final_answer');
      if (this.speechRunning && this.activePlayback && this.activePlayback.phase !== 'final_answer') {
        this.activePlayback.skipRemainingSentences = true;
        if (!this.activePlayback.currentChunkStarted) {
          this.activePlayback.abortCtrl.abort();
        }
      }
    }
    this.enqueueSpeech(item);
  }

  private flushDeferredReplies(): void {
    if (
      this.deferredReplies.length === 0 ||
      !this.snapshot.active ||
      this.isUserCaptureOrTranscribeActive()
    ) {
      return;
    }
    const pending = this.deferredReplies;
    this.deferredReplies = [];
    for (const item of pending) {
      this.enqueueIncomingReply(item);
    }
  }

  /** Transitions phase from thinking back to listening when the bound task becomes idle without speaking. */
  notifyTaskIdle(taskId: string): void {
    if (
      !this.snapshot.active ||
      !taskId ||
      this.snapshot.taskId !== taskId ||
      this.snapshot.speakingEventId !== null ||
      this.snapshot.phase !== 'thinking'
    ) {
      return;
    }
    this.clearThinkingPulseTimer();
    this.setSnapshot({ phase: 'listening' });
  }

  /** Seeds already-visible bus_say replies and timeline seq watermark when entering Voice Mode so history is never auto-spoken. */
  seedExistingReplies(replies: readonly VoiceReplyCandidate[], baselineSeq = 0): void {
    this.seenReplyIds.clear();
    let maxSeq = Math.max(0, baselineSeq);
    for (const r of replies) {
      if (r.eventId) this.seenReplyIds.add(r.eventId);
      if (r.seq > maxSeq) maxSeq = r.seq;
    }
    this.baselineReplySeq = maxSeq;
  }

  /**
   * Observes bus_say(to="user") bubbles on a session timeline.
   * Only newly arriving non-late, non-interrupted bubbles in the ACTIVE Voice Mode session are auto-spoken.
   */
  observeBusReplies(taskId: string, replies: readonly VoiceReplyCandidate[]): void {
    if (!this.snapshot.active || !taskId || this.snapshot.taskId !== taskId) return;
    const vs = useWorkbenchStore.getState().voiceSettings;
    const locale = useWorkbenchStore.getState().orbitLocale ?? 'zh-CN';

    const fresh = [...replies]
      .filter(
        (r) =>
          !r.late &&
          !r.interrupted &&
          r.eventId &&
          !this.seenReplyIds.has(r.eventId) &&
          r.seq > this.baselineReplySeq,
      )
      .sort((a, b) => a.seq - b.seq);

    for (const r of fresh) {
      this.seenReplyIds.add(r.eventId);
      if (r.seq > this.baselineReplySeq) this.baselineReplySeq = r.seq;
      const spokenText = r.spoken?.trim() || undefined;
      const bodyText = r.text.trim();
      const script = spokenText || bodyText;
      if (!stripSpeakableMarkdown(script)) continue;
      const lang = spokenText
        ? detectSpeechLang(spokenText, locale, vs?.ttsSpokenLang)
        : detectSpeechLang(bodyText, locale);

      this.enqueueIncomingReply({
        eventId: r.eventId,
        taskId,
        bodyText,
        spokenText,
        text: script,
        phase: r.phase,
        lang,
      });
    }
  }

  async start(scopeKey: string, initialReplies: readonly VoiceReplyCandidate[] = [], baselineSeq = 0): Promise<void> {
    const target = this.targets.get(scopeKey);
    if (!target || target.disabled) return;

    if (this.snapshot.active && this.snapshot.scopeKey === scopeKey) {
      return;
    }

    const dictPhase = voiceDictationController.getSnapshot().phase;
    if (dictPhase !== 'idle' && dictPhase !== 'listening' && dictPhase !== 'starting') {
      toast('请等待当前语音听写完成');
      return;
    }

    if (this.snapshot.active) {
      this.stop();
    }

    const myGen = ++this.callGen;
    if (dictPhase === 'listening') {
      await voiceDictationController.finish();
    } else if (dictPhase === 'starting') {
      await voiceDictationController.cancel();
    }

    if (this.callGen !== myGen) return;
    const latestTarget = this.targets.get(scopeKey);
    if (!latestTarget || latestTarget !== target || latestTarget.disabled) return;
    if (voiceDictationController.getSnapshot().phase !== 'idle') return;

    this.vad.reset();
    this.userSpeaking = false;
    this.activeCaptureInterrupt = null;
    this.activeCaptureMode = null;
    this.ttsFallbackNotified = false;
    this.audioPlayErrorNotified = false;
    this.deferredReplies = [];
    this.utteranceQueue = [];
    this.processingUtterance = false;
    this.seedExistingReplies(initialReplies, baselineSeq);
    this.ensureKeyListeners();

    this.setSnapshot({
      active: true,
      phase: 'starting',
      scopeKey,
      taskId: latestTarget.taskId,
      pttPressed: false,
      muted: false,
      level: 0,
    });

    if (this.isPreviewMode()) {
      this.setSnapshot({ phase: 'listening', level: 0.18 });
      return;
    }

    const abortCtrl = new AbortController();
    this.micAbort = abortCtrl;
    try {
      const handle = await startPcmCaptureStream(
        {
          onFrame: (samples, sampleRate) => {
            if (this.callGen !== myGen || !this.snapshot.active) return;
            this.handleAudioFrame(myGen, samples, sampleRate);
          },
          onReset: () => {
            if (this.callGen === myGen) this.vad.reset();
          },
          onError: (_code, msg) => {
            if (this.callGen !== myGen) return;
            toast(msg, 'err');
            this.stop();
          },
        },
        {
          scriptBufferSize: 2048,
          signal: abortCtrl.signal,
          getUserMedia: this.hooks.getUserMedia ?? undefined,
          createAudioContext: this.hooks.createAudioContext ?? undefined,
        },
      );
      if (this.callGen !== myGen) {
        handle.cancel();
        return;
      }
      this.micStream = handle;
      this.setSnapshot({ phase: 'listening' });
    } catch (err) {
      if (this.callGen !== myGen) return;
      const msg = err instanceof Error ? err.message : '无法开启麦克风';
      toast(msg, 'err');
      this.stop();
    }
  }

  stop(releaseStandby = true): void {
    const prevTaskId = this.snapshot.active ? this.snapshot.taskId : null;
    const wasPreview = this.isPreviewMode();
    const interruptFn = this.hooks.interruptVoiceSay;

    this.callGen += 1;
    if (this.handoffTimer !== null) {
      clearTimeout(this.handoffTimer);
      this.handoffTimer = null;
    }
    this.handoffTaskId = null;
    this.handoffBaselineSeq = 0;
    this.clearThinkingPulseTimer();
    this.userSpeaking = false;
    this.activeCaptureInterrupt = null;
    this.activeCaptureMode = null;
    this.deferredReplies = [];
    this.teardownMicPipeline();
    this.stopPlayback();
    this.removeKeyListeners();
    this.vad.reset();
    this.utteranceQueue = [];
    this.processingUtterance = false;
    this.seenReplyIds.clear();
    this.baselineReplySeq = 0;

    if (this.snapshot.active || this.snapshot.phase !== 'idle') {
      this.setSnapshot({
        active: false,
        phase: 'idle',
        taskId: null,
        scopeKey: null,
        pttPressed: false,
        muted: false,
        level: 0,
        speakingEventId: null,
      });
    }

    if (releaseStandby && prevTaskId && (!wasPreview || interruptFn)) {
      const release = interruptFn ?? ((tid: string, body: VoiceInterruptRequest) => api.interruptVoiceSay(tid, body));
      void Promise.resolve(
        release(prevTaskId, { eventId: '', heardBody: '', releaseStandby: true }),
      ).catch(() => {});
    }
  }

  /** Plays or stops a single Say bubble on demand (usable both inside and outside Voice Mode). */
  toggleSpeakMessage(item: {
    eventId: string;
    text: string;
    spoken?: string;
    taskId?: string | null;
    phase?: 'commentary' | 'final_answer';
    lang?: string;
  }): void {
    if (!item.eventId) return;
    if (this.snapshot.speakingEventId === item.eventId) {
      this.stopPlayback();
      return;
    }
    this.deferredReplies = [];
    this.ttsFallbackNotified = false;
    this.audioPlayErrorNotified = false;
    this.stopPlayback();
    const bodyText = item.text.trim();
    const spokenText = item.spoken?.trim() || undefined;
    const script = spokenText || bodyText;
    if (!stripSpeakableMarkdown(script)) return;
    this.enqueueSpeech({
      eventId: item.eventId,
      taskId: item.taskId ?? this.snapshot.taskId,
      bodyText,
      spokenText,
      text: script,
      phase: item.phase,
      lang: item.lang,
    });
  }

  /** Immediately interrupts active TTS audio, aborts prefetches, and clears queued speech (<100ms). */
  stopPlayback(): void {
    this.playbackGen += 1;
    this.speechQueue = [];
    this.speechRunning = false;
    this.activePlayback = null;
    if (this.previewSpeakTimer !== null) {
      clearTimeout(this.previewSpeakTimer);
      this.previewSpeakTimer = null;
    }
    if (this.playbackAbort) {
      const ctrl = this.playbackAbort;
      this.playbackAbort = null;
      ctrl.abort();
    }
    if (this.activeAudio) {
      const a = this.activeAudio;
      this.activeAudio = null;
      try {
        a.pause();
        a.src = '';
      } catch {
        // ignore audio stop errors
      }
    }
    if (this.activeAudioUrl) {
      const u = this.activeAudioUrl;
      this.activeAudioUrl = null;
      try {
        URL.revokeObjectURL(u);
      } catch {
        // ignore revoke errors
      }
    }
    if (!this.isPreviewMode() && typeof window !== 'undefined' && typeof window.speechSynthesis !== 'undefined') {
      try {
        window.speechSynthesis.cancel();
      } catch {
        // ignore synthesis cancel errors
      }
    }
    if (this.snapshot.speakingEventId !== null || this.snapshot.phase === 'speaking') {
      this.setSnapshot({
        speakingEventId: null,
        phase: this.snapshot.active ? 'listening' : 'idle',
      });
    }
  }

  private currentChunkRatio(): number {
    const ap = this.activePlayback;
    if (!ap || !ap.audioStarted || !ap.currentChunkStarted) {
      return 0;
    }
    if (this.hooks.getPlaybackProgress) {
      const v = this.hooks.getPlaybackProgress();
      return Number.isFinite(v) ? Math.max(0, Math.min(1, v)) : 0;
    }
    if (this.activeAudio) {
      if (Number.isFinite(this.activeAudio.duration) && this.activeAudio.duration > 0) {
        return Math.max(0, Math.min(1, this.activeAudio.currentTime / this.activeAudio.duration));
      }
      if (this.activeAudio.currentTime > 0) {
        return Math.max(
          0,
          Math.min(0.95, (this.activeAudio.currentTime * 1000) / Math.max(250, ap.chunkEstimatedMs)),
        );
      }
      return 0;
    }
    if (ap.chunkStartedAt > 0) {
      const elapsed = Date.now() - ap.chunkStartedAt;
      if (elapsed < 40) return this.hooks.playAudioBlob ? 0.35 : 0.08;
      return Math.max(0.05, Math.min(0.95, elapsed / Math.max(250, ap.chunkEstimatedMs)));
    }
    return 0;
  }

  private captureInterruptSnapshot(): CapturedUtteranceInterrupt | null {
    const ap = this.activePlayback;
    if (!this.snapshot.active || !ap || !ap.taskId || !ap.audioStarted) {
      return null;
    }
    if (
      this.activeAudio &&
      !this.hooks.getPlaybackProgress &&
      ap.currentChunkIndex === 0 &&
      this.activeAudio.currentTime <= 0
    ) {
      return null;
    }
    const ratio = ap.currentChunkStarted ? this.currentChunkRatio() : 0;
    const prefix = computeInterruptedSayPrefix(
      ap.bodyText,
      ap.spokenText,
      ap.sentences,
      ap.currentChunkIndex,
      ratio,
    );
    if (!prefix.wasTruncated || !prefix.heardBody) {
      return null;
    }
    return {
      taskId: ap.taskId,
      eventId: ap.eventId,
      heardBody: prefix.heardBody,
      ...(prefix.heardSpoken ? { heardSpoken: prefix.heardSpoken } : {}),
    };
  }

  private playEarcon(kind: 'commit' | 'thinking_pulse'): void {
    if (this.hooks.playEarcon) {
      try {
        this.hooks.playEarcon(kind);
      } catch {
        // ignore test hook errors
      }
      return;
    }
    if (this.isPreviewMode()) return;
    const ctx = this.micStream?.getAudioContext() ?? null;
    if (!ctx || typeof ctx.createOscillator !== 'function' || typeof ctx.createGain !== 'function') {
      return;
    }
    try {
      const now = ctx.currentTime;
      const osc = ctx.createOscillator();
      const gain = ctx.createGain();
      if (kind === 'commit') {
        osc.type = 'triangle';
        osc.frequency.setValueAtTime(523.25, now);
        osc.frequency.setValueAtTime(659.25, now + 0.036);
        gain.gain.setValueAtTime(0.0001, now);
        gain.gain.exponentialRampToValueAtTime(0.032, now + 0.012);
        gain.gain.exponentialRampToValueAtTime(0.0001, now + 0.075);
      } else {
        osc.type = 'sine';
        osc.frequency.setValueAtTime(240, now);
        gain.gain.setValueAtTime(0.0001, now);
        gain.gain.exponentialRampToValueAtTime(0.018, now + 0.015);
        gain.gain.exponentialRampToValueAtTime(0.0001, now + 0.06);
      }
      osc.connect(gain);
      gain.connect(ctx.destination);
      osc.onended = () => {
        try {
          osc.disconnect();
          gain.disconnect();
        } catch {
          // ignore
        }
      };
      osc.start(now);
      osc.stop(now + (kind === 'commit' ? 0.08 : 0.065));
    } catch {
      // Never disrupt voice flow if AudioContext is closed or mocked.
    }
  }

  private clearThinkingPulseTimer(): void {
    if (this.thinkingPulseTimer !== null) {
      clearTimeout(this.thinkingPulseTimer);
      this.thinkingPulseTimer = null;
    }
  }

  private startThinkingPulseTimer(myGen: number): void {
    this.clearThinkingPulseTimer();
    const initialMs = this.hooks.thinkingPulseInitialMs ?? THINKING_PULSE_INITIAL_MS;
    const repeatMs = this.hooks.thinkingPulseRepeatMs ?? THINKING_PULSE_REPEAT_MS;
    const schedule = (delayMs: number) => {
      this.thinkingPulseTimer = setTimeout(() => {
        this.thinkingPulseTimer = null;
        if (
          this.callGen !== myGen ||
          !this.snapshot.active ||
          this.snapshot.phase !== 'thinking' ||
          this.snapshot.speakingEventId !== null
        ) {
          return;
        }
        this.playEarcon('thinking_pulse');
        schedule(repeatMs);
      }, delayMs);
    };
    schedule(initialMs);
  }

  /** Feeds a synthetic PCM frame into the active Voice Call VAD pipeline (for tests or preview). */
  feedTestPcmFrame(samples: Float32Array, sampleRate = TARGET_SAMPLE_RATE): void {
    if (!this.snapshot.active) return;
    this.handleAudioFrame(this.callGen, samples, sampleRate);
  }

  private teardownMicPipeline(): void {
    if (this.micAbort) {
      const ctrl = this.micAbort;
      this.micAbort = null;
      ctrl.abort();
    }
    if (this.micStream) {
      const stream = this.micStream;
      this.micStream = null;
      stream.cancel();
    }
  }

  private handleAudioFrame(myGen: number, samples: Float32Array, sampleRate: number): void {
    if (this.callGen !== myGen || !this.snapshot.active) return;
    const wasUserSpeaking = this.userSpeaking;
    const priorInterrupt = this.activeCaptureInterrupt;
    const priorMode = this.activeCaptureMode;
    const isSpeaking = this.snapshot.speakingEventId !== null;
    const res = this.vad.pushFrame({
      samples,
      sampleRate,
      isSpeaking,
      mode: this.snapshot.inputMode,
      pttPressed: this.snapshot.pttPressed,
      muted: this.snapshot.muted,
    });

    if (Math.abs(res.level - this.snapshot.level) >= 0.025) {
      this.setSnapshot({ level: res.level });
    }

    if (res.utterance) {
      const interrupt = wasUserSpeaking
        ? (priorInterrupt ?? (!res.speechActive && res.bargeIn ? this.captureInterruptSnapshot() : null))
        : (res.bargeIn || this.activePlayback !== null ? this.captureInterruptSnapshot() : null);
      const inputMode = priorMode ?? this.snapshot.inputMode;
      if (res.speechActive) {
        this.clearThinkingPulseTimer();
        this.userSpeaking = true;
        this.activeCaptureMode = this.snapshot.inputMode;
        if (res.bargeIn || this.activePlayback !== null) {
          this.activeCaptureInterrupt = this.captureInterruptSnapshot();
          this.stopPlayback();
        } else {
          this.activeCaptureInterrupt = null;
          if (this.snapshot.phase === 'thinking' && !this.processingUtterance) {
            this.setSnapshot({ phase: 'listening' });
          }
        }
      } else {
        if (res.bargeIn) this.stopPlayback();
        this.userSpeaking = false;
        this.activeCaptureInterrupt = null;
        this.activeCaptureMode = null;
      }
      if (res.utterance.length >= MIN_UTTERANCE_SAMPLES) {
        this.utteranceQueue.push({ pcm16k: res.utterance, inputMode, interrupt });
        void this.drainUtteranceQueue(myGen);
      } else if (!res.speechActive) {
        this.flushDeferredReplies();
      }
      return;
    }

    if (res.bargeIn) {
      this.clearThinkingPulseTimer();
      this.activeCaptureInterrupt = this.captureInterruptSnapshot();
      this.activeCaptureMode = this.snapshot.inputMode;
      this.userSpeaking = true;
      this.stopPlayback();
    } else if (!wasUserSpeaking && res.speechActive) {
      this.clearThinkingPulseTimer();
      this.activeCaptureMode = this.snapshot.inputMode;
      if (this.activePlayback !== null) {
        this.activeCaptureInterrupt = this.captureInterruptSnapshot();
        this.stopPlayback();
      } else {
        this.activeCaptureInterrupt = null;
        if (this.snapshot.phase === 'thinking') {
          this.setSnapshot({ phase: 'listening' });
        }
      }
      this.userSpeaking = true;
    } else {
      this.userSpeaking = res.speechActive;
    }

    if (wasUserSpeaking && !res.speechActive) {
      this.activeCaptureInterrupt = null;
      this.activeCaptureMode = null;
      this.userSpeaking = false;
      this.flushDeferredReplies();
    }
  }

  private async drainUtteranceQueue(myGen: number): Promise<void> {
    if (this.processingUtterance) return;
    this.processingUtterance = true;
    try {
      while (this.utteranceQueue.length > 0 && this.callGen === myGen && this.snapshot.active) {
        const queued = this.utteranceQueue.shift()!;
        await this.processCommittedUtterance(myGen, queued);
      }
    } finally {
      if (this.callGen === myGen) {
        this.processingUtterance = false;
        this.flushDeferredReplies();
      }
    }
  }

  private async processCommittedUtterance(myGen: number, queued: QueuedUtterance): Promise<void> {
    const scopeKey = this.snapshot.scopeKey;
    const target = scopeKey ? this.targets.get(scopeKey) : undefined;
    if (!target || target.disabled) return;

    const vs = useWorkbenchStore.getState().voiceSettings;
    const locale = useWorkbenchStore.getState().orbitLocale ?? 'zh-CN';
    const ctxInput = target.getContextInput?.() ?? {};
    const dictCtx = buildDictationContext({
      ...ctxInput,
      customVocabulary: ctxInput.customVocabulary ?? vs?.customVocabulary,
    });

    this.clearThinkingPulseTimer();
    this.setSnapshot({ phase: 'transcribing', level: 0 });

    const blob = encodeWav16kMonoBlob(queued.pcm16k);
    const transcribeFn =
      this.hooks.transcribeAudio ?? ((b, opts) => api.transcribeAudio(b, opts));

    let transcript = '';
    try {
      const tr = await transcribeFn(blob, {
        language: localeToIso639(locale),
        prompt: dictCtx.prompt,
        provider: vs?.provider,
      });
      transcript = (tr.text ?? '').trim();
    } catch (err) {
      if (this.callGen !== myGen) return;
      toast(err instanceof Error ? err.message : '语音识别失败', 'err');
      this.setSnapshot({ phase: this.snapshot.speakingEventId ? 'speaking' : 'listening' });
      return;
    }

    if (this.callGen !== myGen || !this.snapshot.active) return;

    if (transcript && shouldRunVoicePolish(vs, this.isPreviewMode())) {
      const polishFn = this.hooks.polishAudioText ?? ((req) => api.polishAudioText(req));
      try {
        const polished = await polishFn({ text: transcript, context: dictCtx.prompt });
        if (this.callGen !== myGen || !this.snapshot.active) return;
        if (polished.text?.trim()) {
          transcript = polished.text.trim();
        }
      } catch {
        // Keep raw transcript if polish fails.
      }
    }

    if (this.callGen !== myGen || !this.snapshot.active) return;

    const classified = classifyVoiceUtterance(transcript, queued.inputMode);
    if (classified.action === 'stop_tts') {
      this.playEarcon('commit');
      const activeTarget = this.snapshot.scopeKey ? this.targets.get(this.snapshot.scopeKey) : undefined;
      const effectiveInterrupt = queued.interrupt ?? this.captureInterruptSnapshot();
      this.deferredReplies = [];
      this.stopPlayback();
      if (activeTarget?.getBaselineSeq) {
        const nextSeq = Math.max(0, activeTarget.getBaselineSeq());
        if (nextSeq > this.baselineReplySeq) this.baselineReplySeq = nextSeq;
      }
      if (effectiveInterrupt && activeTarget?.taskId && effectiveInterrupt.taskId === activeTarget.taskId) {
        const interruptFn =
          this.hooks.interruptVoiceSay ?? ((tid, req) => api.interruptVoiceSay(tid, req));
        try {
          await interruptFn(effectiveInterrupt.taskId, {
            eventId: effectiveInterrupt.eventId,
            heardBody: effectiveInterrupt.heardBody,
            ...(effectiveInterrupt.heardSpoken ? { heardSpoken: effectiveInterrupt.heardSpoken } : {}),
          });
          activeTarget.onVoiceInterrupted?.();
        } catch {
          // Best-effort truncation; local audio is already stopped.
        }
      }
      if (this.callGen === myGen && this.snapshot.active) {
        this.setSnapshot({ phase: 'listening' });
      }
      return;
    }
    if (classified.action === 'ignore') {
      if (this.callGen === myGen && this.snapshot.active) {
        this.setSnapshot({ phase: this.snapshot.speakingEventId ? 'speaking' : 'listening' });
      }
      return;
    }

    const activeTarget = this.snapshot.scopeKey ? this.targets.get(this.snapshot.scopeKey) : undefined;
    if (!activeTarget || activeTarget !== target || activeTarget.disabled) {
      return;
    }

    this.playEarcon('commit');
    const effectiveInterrupt = queued.interrupt ?? this.captureInterruptSnapshot();
    this.deferredReplies = [];
    this.ttsFallbackNotified = false;
    this.audioPlayErrorNotified = false;
    this.stopPlayback();
    if (activeTarget.getBaselineSeq) {
      const nextSeq = Math.max(0, activeTarget.getBaselineSeq());
      if (nextSeq > this.baselineReplySeq) this.baselineReplySeq = nextSeq;
    }
    const voiceInterrupt: VoiceInterruptNote | undefined =
      effectiveInterrupt && activeTarget.taskId && effectiveInterrupt.taskId === activeTarget.taskId
        ? {
            eventId: effectiveInterrupt.eventId,
            heardBody: effectiveInterrupt.heardBody,
            ...(effectiveInterrupt.heardSpoken ? { heardSpoken: effectiveInterrupt.heardSpoken } : {}),
          }
        : undefined;

    this.setSnapshot({ phase: 'thinking' });
    this.startThinkingPulseTimer(myGen);
    let submitFailed = false;
    try {
      const submitRes = await activeTarget.onSubmitUtterance(classified.text, myGen, voiceInterrupt);
      if (this.callGen !== myGen || !this.snapshot.active) return;
      const nextTaskId =
        typeof submitRes === 'string'
          ? submitRes.trim()
          : typeof submitRes === 'object' && submitRes
            ? submitRes.taskId.trim()
            : '';
      const nextBaselineSeq =
        typeof submitRes === 'object' && submitRes ? Math.max(0, submitRes.baselineSeq ?? 0) : 0;
      if (nextTaskId && !activeTarget.taskId) {
        this.prepareHandoff(nextTaskId, nextBaselineSeq, myGen);
      }
    } catch (err) {
      submitFailed = true;
      if (this.callGen !== myGen) return;
      this.clearThinkingPulseTimer();
      toast(err instanceof Error ? err.message : '语音发送失败', 'err');
    }

    if (submitFailed && this.callGen === myGen && this.snapshot.active && !this.snapshot.speakingEventId) {
      this.setSnapshot({ phase: 'listening' });
    }
  }

  private enqueueSpeech(item: QueuedSpeechItem): void {
    this.speechQueue.push(item);
    if (!this.speechRunning) {
      void this.drainSpeechQueue(this.playbackGen);
    }
  }

  private async drainSpeechQueue(myPlayGen: number): Promise<void> {
    if (this.speechRunning) return;
    this.speechRunning = true;
    try {
      while (this.speechQueue.length > 0 && this.playbackGen === myPlayGen) {
        const next = this.speechQueue.shift()!;
        await this.playOneMessage(myPlayGen, next);
      }
    } finally {
      if (this.playbackGen === myPlayGen) {
        this.speechRunning = false;
        if (this.snapshot.speakingEventId !== null || this.snapshot.phase === 'speaking') {
          this.setSnapshot({
            speakingEventId: null,
            phase: this.snapshot.active ? 'listening' : 'idle',
          });
        }
      }
    }
  }

  private async playOneMessage(myPlayGen: number, item: QueuedSpeechItem): Promise<void> {
    const sentences = splitSpokenSentences(item.text);
    if (sentences.length === 0) return;

    if (this.snapshot.active && this.isUserCaptureOrTranscribeActive()) {
      this.deferredReplies = this.deferredReplies.filter((q) => q.phase === 'final_answer');
      this.deferredReplies.push(item);
      return;
    }

    const abortCtrl = new AbortController();
    this.playbackAbort = abortCtrl;
    const cursor: ActivePlaybackCursor = {
      taskId: item.taskId ?? this.snapshot.taskId,
      eventId: item.eventId,
      bodyText: item.bodyText,
      spokenText: item.spokenText,
      phase: item.phase,
      sentences,
      currentChunkIndex: 0,
      chunkStartedAt: 0,
      chunkEstimatedMs: this.isPreviewMode()
        ? (this.hooks.previewSpeakMs ?? 900)
        : estimateChunkDurationMs(sentences[0]),
      audioStarted: false,
      currentChunkStarted: false,
      skipRemainingSentences: false,
      abortCtrl,
    };
    this.activePlayback = cursor;

    const markPlaybackStarted = () => {
      if (this.playbackGen !== myPlayGen || abortCtrl.signal.aborted) return;
      cursor.audioStarted = true;
      cursor.currentChunkStarted = true;
      cursor.chunkStartedAt = Date.now();
    };

    try {
      if (this.isPreviewMode()) {
        const ms = this.hooks.previewSpeakMs ?? 900;
        for (let i = 0; i < sentences.length; i++) {
          if (this.playbackGen !== myPlayGen || abortCtrl.signal.aborted) return;
          if (cursor.skipRemainingSentences && (i > 0 || !cursor.audioStarted)) return;
          if (i === 0) {
            if (this.snapshot.active && this.isUserCaptureOrTranscribeActive()) {
              this.deferredReplies = this.deferredReplies.filter((q) => q.phase === 'final_answer');
              this.deferredReplies.push(item);
              return;
            }
            this.clearThinkingPulseTimer();
            this.setSnapshot({
              speakingEventId: item.eventId,
              ...(this.snapshot.active ? { phase: 'speaking' } : {}),
            });
          }
          cursor.currentChunkIndex = i;
          cursor.chunkEstimatedMs = ms;
          markPlaybackStarted();
          await new Promise<void>((resolve) => {
            const done = () => {
              this.previewSpeakTimer = null;
              abortCtrl.signal.removeEventListener('abort', onAbort);
              resolve();
            };
            const onAbort = () => {
              if (this.previewSpeakTimer !== null) {
                clearTimeout(this.previewSpeakTimer);
                this.previewSpeakTimer = null;
              }
              resolve();
            };
            abortCtrl.signal.addEventListener('abort', onAbort, { once: true });
            this.previewSpeakTimer = setTimeout(done, ms);
          });
        }
        return;
      }

      const vs = useWorkbenchStore.getState().voiceSettings;
      const locale = useWorkbenchStore.getState().orbitLocale ?? 'zh-CN';
      const lang = item.lang || detectSpeechLang(item.text, locale, vs?.ttsSpokenLang);
      let useHubSpeech = canUseExternalTts(vs);
      const synthFn =
        this.hooks.synthesizeSpeech ?? ((req, sig) => api.synthesizeSpeech(req, sig));

      const fetchSentence = (sentence: string): Promise<Blob | null> => {
        if (!useHubSpeech || abortCtrl.signal.aborted) return Promise.resolve(null);
        return new Promise<Blob | null>((resolve) => {
          const onAbort = () => resolve(null);
          abortCtrl.signal.addEventListener('abort', onAbort, { once: true });
          synthFn(
            {
              input: sentence,
              model: vs?.ttsModel || undefined,
              voice: vs?.ttsVoice || undefined,
            },
            abortCtrl.signal,
          )
            .then((blob) => {
              abortCtrl.signal.removeEventListener('abort', onAbort);
              if (!abortCtrl.signal.aborted && blob && blob.size > 0) {
                this.ttsFallbackNotified = false;
              }
              resolve(abortCtrl.signal.aborted ? null : blob);
            })
            .catch((err) => {
              abortCtrl.signal.removeEventListener('abort', onAbort);
              if (abortCtrl.signal.aborted) {
                resolve(null);
                return;
              }
              if (err instanceof ApiError && err.code === 'ERR_TTS_NOT_CONFIGURED') {
                useHubSpeech = false;
                resolve(null);
                return;
              }
              useHubSpeech = false;
              if (!this.ttsFallbackNotified) {
                this.ttsFallbackNotified = true;
                const detail = err instanceof Error && err.message.trim() ? `：${err.message.trim()}` : '';
                toast(`外部 TTS 合成失败，已回退系统语音${detail}`, 'err');
              }
              resolve(null);
            });
        });
      };

      let prefetched: Promise<Blob | null> | null = useHubSpeech ? fetchSentence(sentences[0]) : null;

      for (let i = 0; i < sentences.length; i++) {
        if (this.playbackGen !== myPlayGen || abortCtrl.signal.aborted) return;
        if (cursor.skipRemainingSentences && (i > 0 || !cursor.audioStarted)) return;

        cursor.currentChunkIndex = i;
        cursor.currentChunkStarted = false;
        const sentence = sentences[i];
        let blob: Blob | null = null;
        if (prefetched) {
          blob = await prefetched;
        }
        if (this.playbackGen !== myPlayGen || abortCtrl.signal.aborted) return;
        if (cursor.skipRemainingSentences && (i > 0 || !cursor.audioStarted)) return;

        if (i === 0 && this.snapshot.active && this.isUserCaptureOrTranscribeActive()) {
          this.deferredReplies = this.deferredReplies.filter((q) => q.phase === 'final_answer');
          this.deferredReplies.push(item);
          return;
        }

        if (useHubSpeech && i + 1 < sentences.length && !cursor.skipRemainingSentences) {
          prefetched = fetchSentence(sentences[i + 1]);
        } else {
          prefetched = null;
        }

        if (i === 0) {
          this.clearThinkingPulseTimer();
          this.setSnapshot({
            speakingEventId: item.eventId,
            ...(this.snapshot.active ? { phase: 'speaking' } : {}),
          });
        }
        cursor.chunkEstimatedMs = estimateChunkDurationMs(sentence);
        if (blob && blob.size > 0) {
          await this.playAudioBlob(blob, abortCtrl.signal, markPlaybackStarted);
        } else {
          await this.speakWithBrowserSynthesis(sentence, lang, abortCtrl.signal, markPlaybackStarted);
        }
      }
    } finally {
      abortCtrl.abort();
      if (this.playbackAbort === abortCtrl) {
        this.playbackAbort = null;
      }
      if (this.activePlayback === cursor) {
        this.activePlayback = null;
      }
    }
  }

  private async playAudioBlob(blob: Blob, signal: AbortSignal, onStarted?: () => void): Promise<void> {
    if (signal.aborted) return;
    if (this.hooks.playAudioBlob) {
      onStarted?.();
      await this.hooks.playAudioBlob(blob, signal);
      return;
    }
    if (typeof Audio === 'undefined' || typeof URL === 'undefined' || typeof URL.createObjectURL !== 'function') {
      return;
    }
    const url = URL.createObjectURL(blob);
    this.activeAudioUrl = url;
    const audio = new Audio(url);
    this.activeAudio = audio;

    await new Promise<void>((resolve) => {
      let started = false;
      const fireStarted = () => {
        if (started || signal.aborted) return;
        started = true;
        onStarted?.();
      };
      const cleanup = () => {
        signal.removeEventListener('abort', onAbort);
        audio.onplaying = null;
        audio.onended = null;
        audio.onerror = null;
        if (this.activeAudio === audio) this.activeAudio = null;
        if (this.activeAudioUrl === url) {
          this.activeAudioUrl = null;
          try {
            URL.revokeObjectURL(url);
          } catch {
            // ignore
          }
        }
      };
      const onAbort = () => {
        try {
          audio.pause();
          audio.src = '';
        } catch {
          // ignore
        }
        cleanup();
        resolve();
      };
      signal.addEventListener('abort', onAbort, { once: true });
      audio.onplaying = fireStarted;
      audio.onended = () => {
        cleanup();
        resolve();
      };
      audio.onerror = () => {
        cleanup();
        resolve();
      };
      const p = audio.play();
      if (p && typeof p.then === 'function') {
        p.then(fireStarted, (err) => {
          if (!signal.aborted && !this.audioPlayErrorNotified) {
            this.audioPlayErrorNotified = true;
            const detail = err instanceof Error && err.message.trim() ? `：${err.message.trim()}` : '';
            toast(`语音音频播放被拦截或失败${detail}`, 'err');
          }
          cleanup();
          resolve();
        });
      } else {
        fireStarted();
      }
    });
  }

  private async speakWithBrowserSynthesis(
    text: string,
    lang: string,
    signal: AbortSignal,
    onStarted?: () => void,
  ): Promise<void> {
    if (signal.aborted || this.isPreviewMode()) return;
    if (this.hooks.speakBrowser) {
      onStarted?.();
      await this.hooks.speakBrowser(text, lang, signal);
      return;
    }
    if (
      typeof window === 'undefined' ||
      typeof window.speechSynthesis === 'undefined' ||
      typeof SpeechSynthesisUtterance === 'undefined'
    ) {
      return;
    }
    await new Promise<void>((resolve) => {
      const utter = new SpeechSynthesisUtterance(text);
      utter.lang = lang;
      const done = () => {
        signal.removeEventListener('abort', onAbort);
        utter.onstart = null;
        utter.onend = null;
        utter.onerror = null;
        resolve();
      };
      const onAbort = () => {
        try {
          window.speechSynthesis.cancel();
        } catch {
          // ignore
        }
        done();
      };
      signal.addEventListener('abort', onAbort, { once: true });
      utter.onstart = () => onStarted?.();
      utter.onend = done;
      utter.onerror = done;
      try {
        window.speechSynthesis.speak(utter);
      } catch {
        done();
      }
    });
  }

  setTestHooks(next: VoiceCallTestHooks): void {
    this.hooks = { ...this.hooks, ...next };
  }

  resetForTests(): void {
    this.stop(false);
    this.targets.clear();
    this.hooks = {};
    this.ttsFallbackNotified = false;
    this.audioPlayErrorNotified = false;
    this.snapshot = {
      active: false,
      phase: 'idle',
      taskId: null,
      scopeKey: null,
      inputMode: 'vad',
      pttPressed: false,
      muted: false,
      level: 0,
      speakingEventId: null,
    };
    this.emit();
  }
}

export const voiceCallController = new VoiceCallController();
