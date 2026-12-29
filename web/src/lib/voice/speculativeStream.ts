import type {
  AudioPolishResponse,
  AudioTranscribeResponse,
  PromptAttachment,
  VoiceInterruptNote,
  VoiceInterruptRequest,
  VoiceInterruptResponse,
  VoiceProviderMode,
  VoiceSettingsView,
  VoiceStreamNote,
} from '../../generated/protocol';
import { toast, useWorkbenchStore, type OrbitLocale } from '../../store/useWorkbenchStore';
import { api } from '../api';
import { concatFloat32 } from '../audioRecorder';
import { buildDictationContext, localeToIso639, type DictationContextInput } from '../dictationContext';
import { uploadPromptFiles } from '../mediaUpload';
import { encodeWav16kMonoBlob } from '../voiceDsp';
import type { VoiceEarconKind } from './earcons';
import {
  CJK_KANA_RE,
  canUseExternalTts,
  classifyVoiceUtterance,
  shouldRunVoicePolish,
  type VoiceCallInputMode,
} from './speechText';
import type { CapturedUtteranceInterrupt } from './ttsPlayback';

export const SPECULATIVE_PREFIX_MIN_CJK = 12;
export const SPECULATIVE_PREFIX_MIN_WORDS = 5;
export const DEFAULT_BACKCHANNEL_DELAY_MS = 1000;

const LATIN_WORD_RE = /[A-Za-z0-9_]+/g;

const BACKCHANNEL_PHRASES = {
  en: ['Got it, one second.', 'Right, let me check.'],
  ja: ['はい、少し整理しますね。', 'なるほど、確認します。'],
  zh: ['收到，我理一下。', '明白，我看一下。'],
} as const;

export function meetsSpeculativePrefixThreshold(raw: string): boolean {
  const text = raw.trim();
  if (!text) return false;
  const cjkCount = (text.match(CJK_KANA_RE) ?? []).length;
  if (cjkCount >= SPECULATIVE_PREFIX_MIN_CJK) return true;
  const wordCount = (text.match(LATIN_WORD_RE) ?? []).length;
  return wordCount >= SPECULATIVE_PREFIX_MIN_WORDS;
}

export function joinVoiceClauses(clauses: readonly string[]): string {
  let out = '';
  for (const raw of clauses) {
    const piece = raw.trim();
    if (!piece) continue;
    if (!out) {
      out = piece;
      continue;
    }
    const prev = out[out.length - 1];
    const next = piece[0];
    const needsSpace = /[A-Za-z0-9.,!?;:)]/.test(prev) && /[A-Za-z0-9("']/.test(next);
    out += (needsSpace ? ' ' : '') + piece;
  }
  return out;
}

export function pickBackchannelPhrase(
  spokenLang: string | undefined,
  locale: OrbitLocale,
  turnIndex: number,
): { text: string; lang: string } {
  const raw = (spokenLang?.trim() || locale || 'zh-CN').toLowerCase();
  if (raw.startsWith('en')) {
    const list = BACKCHANNEL_PHRASES.en;
    return { text: list[Math.abs(turnIndex) % list.length], lang: spokenLang?.trim() || 'en-US' };
  }
  if (raw.startsWith('ja')) {
    const list = BACKCHANNEL_PHRASES.ja;
    return { text: list[Math.abs(turnIndex) % list.length], lang: spokenLang?.trim() || 'ja-JP' };
  }
  const list = BACKCHANNEL_PHRASES.zh;
  return { text: list[Math.abs(turnIndex) % list.length], lang: spokenLang?.trim() || 'zh-CN' };
}

export interface SpeculativeTargetBinding {
  taskId: string | null;
  disabled?: boolean;
  getBaselineSeq?: () => number;
  getContextInput?: () => DictationContextInput;
  onVoiceInterrupted?: () => void;
  onSubmitUtterance: (
    text: string,
    callGen: number,
    voiceInterrupt?: VoiceInterruptNote,
    voiceStream?: VoiceStreamNote,
    attachments?: PromptAttachment[],
  ) => Promise<string | { taskId: string; baselineSeq?: number } | void> | string | { taskId: string; baselineSeq?: number } | void;
}

export interface SpeculativeStreamHooks {
  backchannelDelayMs?: number;
  transcribeAudio?: ((blob: Blob, opts: { language?: string; prompt?: string; provider?: VoiceProviderMode; signal?: AbortSignal }) => Promise<AudioTranscribeResponse>) | null;
  polishAudioText?: ((req: { text: string; context?: string }) => Promise<AudioPolishResponse>) | null;
  uploadVoiceAudio?: ((wavBlob: Blob, filename: string) => Promise<PromptAttachment>) | null;
  synthesizeSpeech?: unknown;
  playAudioBlob?: unknown;
  speakBrowser?: unknown;
  interruptVoiceSay?: ((taskId: string, req: VoiceInterruptRequest) => Promise<VoiceInterruptResponse | void>) | null;
}

export interface SpeculativeStreamHost {
  isCallGenActive: (expectedGen: number) => boolean;
  isPreviewMode: () => boolean;
  isRawAudioMode: () => boolean;
  getPhase: () => string;
  getSpeakingEventId: () => string | null;
  getActiveTarget: () => SpeculativeTargetBinding | undefined;
  getHooks: () => SpeculativeStreamHooks;
  isUserCaptureOrTranscribeActive: () => boolean;
  hasActivePlayback: () => boolean;
  captureInterruptSnapshot: () => CapturedUtteranceInterrupt | null;
  isEventNonInterruptible?: (eventId: string) => boolean;
  clearDeferredReplies: () => void;
  resetErrorNotices: () => void;
  stopPlayback: () => void;
  flushDeferredReplies: () => void;
  playEarcon: (kind: VoiceEarconKind) => void;
  clearThinkingPulse: () => void;
  startThinkingPulse: (callGen: number) => void;
  playEphemeralBackchannel: (text: string, lang: string) => void;
  cancelSpeculativeGate: () => void;
  advanceBaselineSeq: (nextSeq: number) => void;
  onPrewarmConsumed: () => void;
  prepareHandoff: (taskId: string, baselineSeq: number, callGen: number) => void;
  onStateChange: (patch: {
    phase?: 'listening' | 'transcribing' | 'thinking' | 'speaking';
    level?: number;
    liveTranscript?: string;
  }) => void;
}

async function defaultUploadVoiceAudio(wavBlob: Blob, filename: string): Promise<PromptAttachment> {
  const file = new File([wavBlob], filename, { type: 'audio/wav' });
  const { added, errors } = await uploadPromptFiles([file], []);
  if (errors[0]) throw new Error(errors[0]);
  if (!added[0]) throw new Error('原声上传失败');
  return added[0];
}

interface UtteranceStreamSession {
  utteranceId: string;
  callGen: number;
  target: SpeculativeTargetBinding | undefined;
  inputMode: VoiceCallInputMode;
  rawAudioMode: boolean;
  interrupt: CapturedUtteranceInterrupt | null;
  pendingPcm: Float32Array[];
  rawPcmChunks: Float32Array[];
  clauses: string[];
  pumping: boolean;
  turnEnded: boolean;
  finalized: boolean;
  prefixSent: boolean;
  prefixClauseCount: number;
  prefixPromise: Promise<boolean> | null;
  prefixSucceeded: boolean;
  prefixInterrupt: CapturedUtteranceInterrupt | null;
  asrFailed: boolean;
  aborted: boolean;
}

/**
 * Coordinates 440ms streaming clause ASR, live caption updates, balanced speculative prefix
 * dispatch, 1400ms EOT commit reconciliation, and the 1000ms post-commit ephemeral spoken backchannel.
 */
export class VoiceSpeculativeStream {
  private readonly host: SpeculativeStreamHost;
  private uttSeq = 0;
  private activeCapture: UtteranceStreamSession | null = null;
  private pendingSessions: UtteranceStreamSession[] = [];
  private backchannelTimer: ReturnType<typeof setTimeout> | null = null;
  private backchannelTurnIdx = 0;
  private backchannelEpoch = 0;

  constructor(host: SpeculativeStreamHost) {
    this.host = host;
  }

  hasOpenOrPendingWork(): boolean {
    return this.activeCapture !== null || this.pendingSessions.length > 0;
  }

  hasActiveCapture(): boolean {
    return this.activeCapture !== null;
  }

  reset(): void {
    this.clearBackchannel();
    if (this.activeCapture) {
      this.activeCapture.aborted = true;
      this.activeCapture = null;
    }
    for (const s of this.pendingSessions) {
      s.aborted = true;
    }
    this.pendingSessions = [];
  }

  /** Cancels any pending post-commit backchannel timer (e.g. real bus_say arrived, barge-in, mute, idle). */
  clearBackchannel(): void {
    this.backchannelEpoch += 1;
    if (this.backchannelTimer !== null) {
      clearTimeout(this.backchannelTimer);
      this.backchannelTimer = null;
    }
  }

  beginCapture(
    callGen: number,
    inputMode: VoiceCallInputMode,
    interrupt: CapturedUtteranceInterrupt | null,
  ): void {
    this.clearBackchannel();
    if (this.activeCapture && !this.activeCapture.turnEnded && !this.activeCapture.aborted) {
      if (interrupt && !this.activeCapture.interrupt) {
        this.activeCapture.interrupt = interrupt;
      }
      return;
    }
    this.uttSeq += 1;
    this.activeCapture = {
      utteranceId: `utt_${Date.now().toString(36)}_${this.uttSeq}`,
      callGen,
      target: this.host.getActiveTarget(),
      inputMode,
      rawAudioMode: this.host.isRawAudioMode(),
      interrupt,
      pendingPcm: [],
      rawPcmChunks: [],
      clauses: [],
      pumping: false,
      turnEnded: false,
      finalized: false,
      prefixSent: false,
      prefixClauseCount: 0,
      prefixPromise: null,
      prefixSucceeded: false,
      prefixInterrupt: null,
      asrFailed: false,
      aborted: false,
    };
  }

  attachInterruptIfCapturing(interrupt: CapturedUtteranceInterrupt | null): void {
    if (interrupt && this.activeCapture && !this.activeCapture.interrupt) {
      this.activeCapture.interrupt = interrupt;
    }
  }

  abortActiveCapture(): boolean {
    const cur = this.activeCapture;
    if (!cur) return false;
    const hadPrefix = cur.prefixSent;
    cur.aborted = true;
    this.activeCapture = null;
    this.host.onStateChange({ liveTranscript: '' });
    this.maybeFlushIdle();
    return hadPrefix;
  }

  abortActiveCaptureIfEmpty(): void {
    const cur = this.activeCapture;
    if (!cur || cur.turnEnded) return;
    if (cur.clauses.length === 0 && cur.pendingPcm.length === 0 && !cur.pumping && !cur.prefixSent) {
      cur.aborted = true;
      this.activeCapture = null;
      this.host.onStateChange({ liveTranscript: '' });
      this.maybeFlushIdle();
    }
  }

  pushClause(
    callGen: number,
    pcm16k: Float32Array,
    inputMode: VoiceCallInputMode,
    interrupt: CapturedUtteranceInterrupt | null,
  ): void {
    if (!this.activeCapture || this.activeCapture.turnEnded || this.activeCapture.aborted) {
      this.beginCapture(callGen, inputMode, interrupt);
    } else if (interrupt && !this.activeCapture.interrupt) {
      this.activeCapture.interrupt = interrupt;
    }
    const session = this.activeCapture!;
    session.pendingPcm.push(pcm16k);
    if (session.rawAudioMode) {
      session.rawPcmChunks.push(pcm16k);
    }
    void this.pumpSession(session);
  }

  finishTurn(
    callGen: number,
    finalPcm16k: Float32Array | null,
    inputMode: VoiceCallInputMode,
    interrupt: CapturedUtteranceInterrupt | null,
  ): void {
    let session = this.activeCapture;
    if (!session || session.aborted) {
      if (!finalPcm16k) {
        this.maybeFlushIdle();
        return;
      }
      this.beginCapture(callGen, inputMode, interrupt);
      session = this.activeCapture!;
    } else if (interrupt && !session.interrupt) {
      session.interrupt = interrupt;
    }
    this.activeCapture = null;
    session.turnEnded = true;
    if (finalPcm16k) {
      session.pendingPcm.push(finalPcm16k);
      if (session.rawAudioMode) {
        session.rawPcmChunks.push(finalPcm16k);
      }
    }
    this.pendingSessions.push(session);
    if (session.pumping || session.pendingPcm.length > 0) {
      this.host.clearThinkingPulse();
      this.host.onStateChange({ phase: 'transcribing', level: 0 });
    }
    void this.pumpSession(session);
  }

  private resolveBackchannelDelayMs(vs: VoiceSettingsView | null | undefined): number | null {
    const hooks = this.host.getHooks();
    if (typeof hooks.backchannelDelayMs === 'number') {
      return hooks.backchannelDelayMs > 0 ? hooks.backchannelDelayMs : null;
    }
    if (this.host.isPreviewMode() || !canUseExternalTts(vs)) return null;
    if (hooks.synthesizeSpeech || hooks.playAudioBlob || hooks.speakBrowser) {
      return null;
    }
    return DEFAULT_BACKCHANNEL_DELAY_MS;
  }

  private armBackchannel(callGen: number): void {
    this.clearBackchannel();
    const vs = useWorkbenchStore.getState().voiceSettings;
    const delayMs = this.resolveBackchannelDelayMs(vs);
    if (delayMs === null) return;
    const myEpoch = this.backchannelEpoch;
    this.backchannelTimer = setTimeout(() => {
      this.backchannelTimer = null;
      if (this.backchannelEpoch !== myEpoch) return;
      if (!this.host.isCallGenActive(callGen)) return;
      if (this.host.getPhase() !== 'thinking') return;
      if (this.host.isUserCaptureOrTranscribeActive() || this.host.hasActivePlayback()) return;
      const latestVs = useWorkbenchStore.getState().voiceSettings;
      const locale = useWorkbenchStore.getState().orbitLocale ?? 'zh-CN';
      const phrase = pickBackchannelPhrase(latestVs?.ttsSpokenLang, locale, this.backchannelTurnIdx++);
      this.host.playEphemeralBackchannel(phrase.text, phrase.lang);
    }, delayMs);
  }

  private async pumpSession(session: UtteranceStreamSession): Promise<void> {
    if (session.pumping) return;
    session.pumping = true;
    try {
      while (session.pendingPcm.length > 0 && !session.aborted && this.host.isCallGenActive(session.callGen)) {
        const pcm = session.pendingPcm.shift()!;
        const { text, failed } = await this.transcribeChunk(session, pcm);
        if (session.aborted || !this.host.isCallGenActive(session.callGen)) return;
        if (failed) {
          session.asrFailed = true;
          continue;
        }
        if (text) {
          session.clauses.push(text);
          const joined = joinVoiceClauses(session.clauses);
          if (!session.turnEnded && this.activeCapture === session) {
            this.host.onStateChange({ liveTranscript: joined });
          }
          if (!session.turnEnded && !session.prefixSent) {
            this.maybeSubmitSpeculativePrefix(session, joined);
          }
        }
      }
      if (session.turnEnded && !session.finalized && !session.aborted && this.host.isCallGenActive(session.callGen)) {
        session.finalized = true;
        await this.finalizeSession(session);
      }
    } finally {
      session.pumping = false;
      if (session.turnEnded && (session.finalized || session.aborted || !this.host.isCallGenActive(session.callGen))) {
        const idx = this.pendingSessions.indexOf(session);
        if (idx >= 0) this.pendingSessions.splice(idx, 1);
        this.maybeFlushIdle();
      } else if (session.turnEnded && session.pendingPcm.length > 0 && !session.aborted) {
        void this.pumpSession(session);
      }
    }
  }

  private async transcribeChunk(
    session: UtteranceStreamSession,
    pcm16k: Float32Array,
  ): Promise<{ text: string; failed: boolean }> {
    const target = session.target ?? this.host.getActiveTarget();
    if (!target || target.disabled) return { text: '', failed: false };
    const vs = useWorkbenchStore.getState().voiceSettings;
    const locale = useWorkbenchStore.getState().orbitLocale ?? 'zh-CN';
    const ctxInput = target.getContextInput?.() ?? {};
    const dictCtx = buildDictationContext({
      ...ctxInput,
      customVocabulary: ctxInput.customVocabulary ?? vs?.customVocabulary,
    });
    const blob = encodeWav16kMonoBlob(pcm16k);
    const transcribeFn =
      this.host.getHooks().transcribeAudio ?? ((b, opts) => api.transcribeAudio(b, opts));
    try {
      const tr = await transcribeFn(blob, {
        language: localeToIso639(locale),
        prompt: dictCtx.prompt,
        provider: vs?.provider,
      });
      return { text: (tr.text ?? '').trim(), failed: false };
    } catch (err) {
      if (!session.aborted && this.host.isCallGenActive(session.callGen)) {
        toast(err instanceof Error ? err.message : '语音识别失败', 'err');
      }
      return { text: '', failed: true };
    }
  }

  private filterValidInterrupt(
    intr: CapturedUtteranceInterrupt | null,
  ): CapturedUtteranceInterrupt | null {
    if (!intr || this.host.isEventNonInterruptible?.(intr.eventId)) return null;
    return intr;
  }

  private async maybePolish(session: UtteranceStreamSession, rawText: string): Promise<string> {
    const text = rawText.trim();
    if (!text) return '';
    const vs = useWorkbenchStore.getState().voiceSettings;
    if (!shouldRunVoicePolish(vs, this.host.isPreviewMode())) {
      return text;
    }
    const target = session.target ?? this.host.getActiveTarget();
    const ctxInput = target?.getContextInput?.() ?? {};
    const dictCtx = buildDictationContext({
      ...ctxInput,
      customVocabulary: ctxInput.customVocabulary ?? vs?.customVocabulary,
    });
    const polishFn =
      this.host.getHooks().polishAudioText ?? ((req) => api.polishAudioText(req));
    try {
      const polished = await polishFn({ text, context: dictCtx.prompt });
      if (session.aborted || !this.host.isCallGenActive(session.callGen)) return '';
      if (polished.text?.trim()) return polished.text.trim();
    } catch {
      // Keep raw transcript if polish fails.
    }
    return text;
  }

  private maybeSubmitSpeculativePrefix(session: UtteranceStreamSession, joined: string): void {
    if (session.asrFailed || session.rawAudioMode) return;
    if (session.inputMode !== 'vad') return;
    const activeTarget = this.host.getActiveTarget();
    if (!activeTarget || activeTarget.disabled || !activeTarget.taskId) return;
    if (session.target && activeTarget !== session.target) return;
    const classified = classifyVoiceUtterance(joined, session.inputMode);
    if (classified.action !== 'send') return;
    if (!meetsSpeculativePrefixThreshold(classified.text)) return;

    session.prefixSent = true;
    session.prefixClauseCount = session.clauses.length;

    const consumedInterrupt = this.filterValidInterrupt(session.interrupt);
    session.prefixInterrupt = consumedInterrupt;
    session.interrupt = null;
    this.host.clearDeferredReplies();
    this.host.resetErrorNotices();
    this.host.stopPlayback();
    if (activeTarget.getBaselineSeq) {
      this.host.advanceBaselineSeq(activeTarget.getBaselineSeq());
    }
    const voiceInterrupt: VoiceInterruptNote | undefined =
      consumedInterrupt && activeTarget.taskId && consumedInterrupt.taskId === activeTarget.taskId
        ? {
            eventId: consumedInterrupt.eventId,
            heardBody: consumedInterrupt.heardBody,
            ...(consumedInterrupt.heardSpoken ? { heardSpoken: consumedInterrupt.heardSpoken } : {}),
          }
        : undefined;

    session.prefixPromise = Promise.resolve()
      .then(() =>
        activeTarget.onSubmitUtterance(classified.text, session.callGen, voiceInterrupt, {
          utteranceId: session.utteranceId,
          stage: 'prefix',
        }),
      )
      .then(
        () => {
          session.prefixSucceeded = true;
          return true;
        },
        () => {
          session.prefixSucceeded = false;
          return false;
        },
      );
  }

  private async finalizeSession(session: UtteranceStreamSession): Promise<void> {
    if (!this.activeCapture) {
      this.host.onStateChange({ liveTranscript: '' });
    }
    const target = session.target;
    const activeTarget = this.host.getActiveTarget();
    if (!activeTarget || (target && activeTarget !== target) || activeTarget.disabled) {
      return;
    }

    if (session.prefixSent) {
      const prefixOk = session.prefixPromise ? await session.prefixPromise : session.prefixSucceeded;
      if (session.aborted || !this.host.isCallGenActive(session.callGen)) return;
      if (!prefixOk) {
        // Prefix submission failed before opening a Hub gate -> fall back to full normal submit.
        session.prefixSent = false;
        session.prefixClauseCount = 0;
        if (!session.interrupt && session.prefixInterrupt) {
          session.interrupt = session.prefixInterrupt;
        }
      } else if (session.asrFailed) {
        // ASR failed on any clause after prefix succeeded: cancel the open speculative gate
        // instead of releasing an unverified draft as an empty/trivial commit.
        this.host.cancelSpeculativeGate();
        this.host.clearThinkingPulse();
        this.clearBackchannel();
        this.host.onPrewarmConsumed();
        toast('尾句语音识别失败，已取消推测回复，请再说一遍', 'err');
        if (this.host.isCallGenActive(session.callGen)) {
          this.host.onStateChange({
            phase: this.host.getSpeakingEventId() ? 'speaking' : 'listening',
          });
        }
        return;
      } else {
        let tailText = joinVoiceClauses(session.clauses.slice(session.prefixClauseCount)).trim();
        if (tailText) {
          tailText = await this.maybePolish(session, tailText);
          if (session.aborted || !this.host.isCallGenActive(session.callGen)) return;
        }
        const prefixPart = joinVoiceClauses(session.clauses.slice(0, session.prefixClauseCount)).trim();
        const fullText = joinVoiceClauses([prefixPart, tailText]).trim();

        this.host.playEarcon('commit');
        this.host.clearDeferredReplies();
        this.host.resetErrorNotices();
        this.host.stopPlayback();
        if (activeTarget.getBaselineSeq) {
          this.host.advanceBaselineSeq(activeTarget.getBaselineSeq());
        }
        this.host.onStateChange({ phase: 'thinking' });
        this.host.startThinkingPulse(session.callGen);
        this.armBackchannel(session.callGen);
        try {
          await activeTarget.onSubmitUtterance(tailText, session.callGen, undefined, {
            utteranceId: session.utteranceId,
            stage: 'commit',
            fullText,
          });
          if (!this.host.isCallGenActive(session.callGen)) return;
          this.host.onPrewarmConsumed();
        } catch (err) {
          if (!this.host.isCallGenActive(session.callGen)) return;
          this.host.onPrewarmConsumed();
          this.host.clearThinkingPulse();
          this.clearBackchannel();
          toast(err instanceof Error ? err.message : '语音发送失败', 'err');
          if (!this.host.getSpeakingEventId()) {
            this.host.onStateChange({ phase: 'listening' });
          }
        }
        return;
      }
    }

    if (session.asrFailed) {
      this.host.clearThinkingPulse();
      this.clearBackchannel();
      this.host.onPrewarmConsumed();
      toast('语音识别失败，请再说一遍', 'err');
      if (this.host.isCallGenActive(session.callGen)) {
        this.host.onStateChange({
          phase: this.host.getSpeakingEventId() ? 'speaking' : 'listening',
        });
      }
      return;
    }

    let transcript = joinVoiceClauses(session.clauses).trim();
    if (transcript) {
      transcript = await this.maybePolish(session, transcript);
      if (session.aborted || !this.host.isCallGenActive(session.callGen)) return;
    }

    const classified = classifyVoiceUtterance(transcript, session.inputMode);
    if (classified.action === 'stop_tts') {
      this.host.playEarcon('commit');
      const effectiveInterrupt = this.filterValidInterrupt(
        session.interrupt ?? this.host.captureInterruptSnapshot(),
      );
      this.host.clearDeferredReplies();
      this.host.stopPlayback();
      if (activeTarget.getBaselineSeq) {
        this.host.advanceBaselineSeq(activeTarget.getBaselineSeq());
      }
      if (effectiveInterrupt && activeTarget.taskId && effectiveInterrupt.taskId === activeTarget.taskId) {
        const interruptFn =
          this.host.getHooks().interruptVoiceSay ?? ((tid, req) => api.interruptVoiceSay(tid, req));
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
      if (this.host.isCallGenActive(session.callGen)) {
        this.host.onStateChange({ phase: 'listening' });
      }
      return;
    }

    if (classified.action === 'ignore') {
      if (this.host.isCallGenActive(session.callGen)) {
        this.host.onStateChange({
          phase: this.host.getSpeakingEventId() ? 'speaking' : 'listening',
        });
      }
      return;
    }

    let voiceAttachments: PromptAttachment[] | undefined;
    if (session.rawAudioMode && session.rawPcmChunks.length > 0) {
      this.host.onStateChange({ phase: 'transcribing', level: 0 });
      const mergedPcm = concatFloat32(session.rawPcmChunks);
      const wavBlob = encodeWav16kMonoBlob(mergedPcm);
      const uploadFn = this.host.getHooks().uploadVoiceAudio ?? defaultUploadVoiceAudio;
      try {
        const wavAttachment = await uploadFn(wavBlob, 'voice-utterance.wav');
        if (session.aborted || !this.host.isCallGenActive(session.callGen)) return;
        voiceAttachments = [wavAttachment];
      } catch (err) {
        if (!session.aborted && this.host.isCallGenActive(session.callGen)) {
          this.host.onPrewarmConsumed();
          this.host.clearThinkingPulse();
          this.clearBackchannel();
          toast(err instanceof Error ? err.message : '原声上传失败', 'err');
          this.host.onStateChange({
            phase: this.host.getSpeakingEventId() ? 'speaking' : 'listening',
          });
        }
        return;
      }
    }

    this.host.playEarcon('commit');
    const effectiveInterrupt = this.filterValidInterrupt(
      session.interrupt ?? this.host.captureInterruptSnapshot(),
    );
    this.host.clearDeferredReplies();
    this.host.resetErrorNotices();
    this.host.stopPlayback();
    if (activeTarget.getBaselineSeq) {
      this.host.advanceBaselineSeq(activeTarget.getBaselineSeq());
    }
    const voiceInterrupt: VoiceInterruptNote | undefined =
      effectiveInterrupt && activeTarget.taskId && effectiveInterrupt.taskId === activeTarget.taskId
        ? {
            eventId: effectiveInterrupt.eventId,
            heardBody: effectiveInterrupt.heardBody,
            ...(effectiveInterrupt.heardSpoken ? { heardSpoken: effectiveInterrupt.heardSpoken } : {}),
          }
        : undefined;

    this.host.onStateChange({ phase: 'thinking' });
    this.host.startThinkingPulse(session.callGen);
    this.armBackchannel(session.callGen);
    let submitFailed = false;
    try {
      const submitRes = await activeTarget.onSubmitUtterance(
        classified.text,
        session.callGen,
        voiceInterrupt,
        undefined,
        voiceAttachments,
      );
      if (!this.host.isCallGenActive(session.callGen)) return;
      this.host.onPrewarmConsumed();
      const nextTaskId =
        typeof submitRes === 'string'
          ? submitRes.trim()
          : typeof submitRes === 'object' && submitRes
            ? submitRes.taskId.trim()
            : '';
      const nextBaselineSeq =
        typeof submitRes === 'object' && submitRes ? Math.max(0, submitRes.baselineSeq ?? 0) : 0;
      if (nextTaskId && !activeTarget.taskId) {
        this.host.prepareHandoff(nextTaskId, nextBaselineSeq, session.callGen);
      }
    } catch (err) {
      submitFailed = true;
      if (!this.host.isCallGenActive(session.callGen)) return;
      this.host.onPrewarmConsumed();
      this.host.clearThinkingPulse();
      this.clearBackchannel();
      toast(err instanceof Error ? err.message : '语音发送失败', 'err');
    }

    if (submitFailed && this.host.isCallGenActive(session.callGen) && !this.host.getSpeakingEventId()) {
      this.host.onStateChange({ phase: 'listening' });
    }
  }

  private maybeFlushIdle(): void {
    if (!this.hasOpenOrPendingWork()) {
      this.host.flushDeferredReplies();
    }
  }
}
