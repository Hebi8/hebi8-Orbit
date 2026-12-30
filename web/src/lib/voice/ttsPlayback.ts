import type { AudioSpeechRequest, VoiceInterruptNote } from '../../generated/protocol';
import { toast, useWorkbenchStore } from '../../store/useWorkbenchStore';
import { api, ApiError } from '../api';
import { shouldForceDetailSurface } from '../segments';
import {
  canUseExternalTts,
  computeInterruptedSayPrefix,
  detectSpeechLang,
  estimateChunkDurationMs,
  splitSpokenSentences,
  stripSpeakableMarkdown,
} from './speechText';

export interface QueuedSpeechItem {
  eventId: string;
  taskId?: string | null;
  bodyText: string;
  spokenText?: string;
  text: string;
  phase?: 'commentary' | 'final_answer';
  lang?: string;
  ephemeral?: boolean;
  nonInterruptible?: boolean;
}

export interface ActivePlaybackCursor {
  taskId: string | null;
  eventId: string;
  bodyText: string;
  spokenText?: string;
  phase?: 'commentary' | 'final_answer';
  ephemeral?: boolean;
  nonInterruptible?: boolean;
  sentences: string[];
  currentChunkIndex: number;
  chunkStartedAt: number;
  chunkEstimatedMs: number;
  audioStarted: boolean;
  currentChunkStarted: boolean;
  skipRemainingSentences: boolean;
  abortCtrl: AbortController;
}

export interface CapturedUtteranceInterrupt extends VoiceInterruptNote {
  taskId: string;
}

export interface TtsPlaybackHooks {
  previewSpeakMs?: number;
  synthesizeSpeech?: ((req: AudioSpeechRequest, signal?: AbortSignal) => Promise<Blob>) | null;
  playAudioBlob?: ((blob: Blob, signal: AbortSignal) => Promise<void>) | null;
  speakBrowser?: ((text: string, lang: string, signal: AbortSignal) => Promise<void>) | null;
  getPlaybackProgress?: (() => number) | null;
}

export interface TtsPlaybackHost {
  isCallActive: () => boolean;
  getTaskId: () => string | null;
  getSpeakingEventId: () => string | null;
  getPhase: () => string;
  isPreviewMode: () => boolean;
  isUserCaptureOrTranscribeActive: () => boolean;
  isEventNonInterruptible?: (eventId: string) => boolean;
  getHooks: () => TtsPlaybackHooks;
  clearThinkingPulse: () => void;
  onStateChange: (patch: { speakingEventId: string | null; phase?: 'idle' | 'listening' | 'speaking' }) => void;
}

/**
 * Manages the TTS playback queue, next-chunk prefetching, HTMLAudioElement / Web Speech synthesis
 * lifecycles, progress preemption, and sub-sentence interrupt cursor capture.
 */
export class VoiceTtsPlayback {
  private readonly host: TtsPlaybackHost;

  private playbackGen = 0;
  private speechQueue: QueuedSpeechItem[] = [];
  private deferredReplies: QueuedSpeechItem[] = [];
  private speechRunning = false;
  private playbackAbort: AbortController | null = null;
  private activeAudio: HTMLAudioElement | null = null;
  private activeAudioUrl: string | null = null;
  private previewSpeakTimer: ReturnType<typeof setTimeout> | null = null;
  private activePlayback: ActivePlaybackCursor | null = null;
  private ttsFallbackNotified = false;
  private audioPlayErrorNotified = false;

  constructor(host: TtsPlaybackHost) {
    this.host = host;
  }

  hasActivePlayback(): boolean {
    return this.activePlayback !== null;
  }

  resetErrorNotices(): void {
    this.ttsFallbackNotified = false;
    this.audioPlayErrorNotified = false;
  }

  clearDeferredReplies(): void {
    this.deferredReplies = [];
  }

  /**
   * Marks any active, queued, or deferred playback cursor for `eventId` non-interruptible
   * when an `editOf` revision promotes the root message to a Detail surface; optionally
   * drops unstarted queued/deferred copies when the promoted revision has no speakable `spoken`.
   */
  markReplyNonInterruptible(eventId: string, opts?: { dropUnstarted?: boolean }): void {
    if (!eventId) return;
    if (this.activePlayback && this.activePlayback.eventId === eventId) {
      this.activePlayback.nonInterruptible = true;
    }
    if (opts?.dropUnstarted) {
      this.speechQueue = this.speechQueue.filter((item) => item.eventId !== eventId);
      this.deferredReplies = this.deferredReplies.filter((item) => item.eventId !== eventId);
    } else {
      for (const item of this.speechQueue) {
        if (item.eventId === eventId) item.nonInterruptible = true;
      }
      for (const item of this.deferredReplies) {
        if (item.eventId === eventId) item.nonInterruptible = true;
      }
    }
  }

  enqueueIncomingReply(item: QueuedSpeechItem): void {
    if (this.host.isUserCaptureOrTranscribeActive()) {
      this.deferredReplies = this.deferredReplies.filter((q) => !q.ephemeral && q.phase !== 'commentary');
      this.deferredReplies.push(item);
      return;
    }
    if (this.speechRunning || this.speechQueue.length > 0) {
      this.speechQueue = this.speechQueue.filter((q) => !q.ephemeral && q.phase !== 'commentary');
      if (this.speechRunning && this.activePlayback) {
        if (this.activePlayback.ephemeral) {
          this.activePlayback.skipRemainingSentences = true;
          this.activePlayback.abortCtrl.abort();
        } else if (this.activePlayback.phase === 'commentary') {
          this.activePlayback.skipRemainingSentences = true;
          if (!this.activePlayback.currentChunkStarted) {
            this.activePlayback.abortCtrl.abort();
          }
        }
      }
    }
    this.enqueueSpeech(item);
  }

  /**
   * Plays a short off-timeline spoken backchannel cue without mutating speakingEventId
   * or creating a timeline interrupt target; preempted immediately if a real bus_say arrives.
   */
  enqueueEphemeralSpeech(item: { text: string; lang?: string; taskId?: string | null }): void {
    const clean = item.text.trim();
    if (!clean || !this.host.isCallActive() || this.host.isUserCaptureOrTranscribeActive()) {
      return;
    }
    if (this.speechRunning || this.speechQueue.length > 0 || this.activePlayback !== null) {
      return;
    }
    this.enqueueSpeech({
      eventId: '__ephemeral_backchannel__',
      taskId: item.taskId ?? this.host.getTaskId(),
      bodyText: clean,
      text: clean,
      phase: 'commentary',
      lang: item.lang,
      ephemeral: true,
    });
  }

  flushDeferredReplies(): void {
    if (
      this.deferredReplies.length === 0 ||
      !this.host.isCallActive() ||
      this.host.isUserCaptureOrTranscribeActive()
    ) {
      return;
    }
    const pending = this.deferredReplies;
    this.deferredReplies = [];
    for (const item of pending) {
      this.enqueueIncomingReply(item);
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
    if (this.host.getSpeakingEventId() === item.eventId) {
      this.stopPlayback();
      return;
    }
    this.deferredReplies = [];
    this.resetErrorNotices();
    this.stopPlayback();
    const bodyText = item.text.trim();
    const spokenText = item.spoken?.trim() || undefined;
    const script = spokenText || bodyText;
    if (!stripSpeakableMarkdown(script)) return;
    this.enqueueSpeech({
      eventId: item.eventId,
      taskId: item.taskId ?? this.host.getTaskId(),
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
    if (!this.host.isPreviewMode() && typeof window !== 'undefined' && typeof window.speechSynthesis !== 'undefined') {
      try {
        window.speechSynthesis.cancel();
      } catch {
        // ignore synthesis cancel errors
      }
    }
    if (this.host.getSpeakingEventId() !== null || this.host.getPhase() === 'speaking') {
      this.host.onStateChange({
        speakingEventId: null,
        phase: this.host.isCallActive() ? 'listening' : 'idle',
      });
    }
  }

  currentChunkRatio(): number {
    const ap = this.activePlayback;
    if (!ap || !ap.audioStarted || !ap.currentChunkStarted) {
      return 0;
    }
    const hooks = this.host.getHooks();
    if (hooks.getPlaybackProgress) {
      const v = hooks.getPlaybackProgress();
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
      if (elapsed < 40) return hooks.playAudioBlob ? 0.35 : 0.08;
      return Math.max(0.05, Math.min(0.95, elapsed / Math.max(250, ap.chunkEstimatedMs)));
    }
    return 0;
  }

  captureInterruptSnapshot(): CapturedUtteranceInterrupt | null {
    const ap = this.activePlayback;
    if (!this.host.isCallActive() || !ap || !ap.taskId || !ap.audioStarted || ap.ephemeral) {
      return null;
    }
    if (
      ap.nonInterruptible ||
      this.host.isEventNonInterruptible?.(ap.eventId) ||
      !ap.bodyText ||
      shouldForceDetailSurface(ap.bodyText)
    ) {
      return null;
    }
    const hooks = this.host.getHooks();
    if (
      this.activeAudio &&
      !hooks.getPlaybackProgress &&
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
        if (this.host.getSpeakingEventId() !== null || this.host.getPhase() === 'speaking') {
          this.host.onStateChange({
            speakingEventId: null,
            phase: this.host.isCallActive() ? 'listening' : 'idle',
          });
        }
      }
    }
  }

  private async playOneMessage(myPlayGen: number, item: QueuedSpeechItem): Promise<void> {
    const sentences = splitSpokenSentences(item.text);
    if (sentences.length === 0) return;

    if (this.host.isCallActive() && this.host.isUserCaptureOrTranscribeActive()) {
      if (!item.ephemeral) {
        this.deferredReplies = this.deferredReplies.filter((q) => !q.ephemeral && q.phase !== 'commentary');
        this.deferredReplies.push(item);
      }
      return;
    }

    const hooks = this.host.getHooks();
    const previewMode = this.host.isPreviewMode();
    const abortCtrl = new AbortController();
    this.playbackAbort = abortCtrl;
    const cursor: ActivePlaybackCursor = {
      taskId: item.taskId ?? this.host.getTaskId(),
      eventId: item.eventId,
      bodyText: item.bodyText,
      spokenText: item.spokenText,
      phase: item.phase,
      ephemeral: item.ephemeral,
      nonInterruptible: item.nonInterruptible,
      sentences,
      currentChunkIndex: 0,
      chunkStartedAt: 0,
      chunkEstimatedMs: previewMode
        ? (hooks.previewSpeakMs ?? 900)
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
      if (previewMode) {
        const ms = hooks.previewSpeakMs ?? 900;
        for (let i = 0; i < sentences.length; i++) {
          if (this.playbackGen !== myPlayGen || abortCtrl.signal.aborted) return;
          if (cursor.skipRemainingSentences && (i > 0 || !cursor.audioStarted)) return;
          if (i === 0) {
            if (this.host.isCallActive() && this.host.isUserCaptureOrTranscribeActive()) {
              if (!item.ephemeral) {
                this.deferredReplies = this.deferredReplies.filter((q) => !q.ephemeral && q.phase !== 'commentary');
                this.deferredReplies.push(item);
              }
              return;
            }
            if (!item.ephemeral) {
              this.host.clearThinkingPulse();
              this.host.onStateChange({
                speakingEventId: item.eventId,
                ...(this.host.isCallActive() ? { phase: 'speaking' } : {}),
              });
            }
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
        hooks.synthesizeSpeech ?? ((req, sig) => api.synthesizeSpeech(req, sig));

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
              if (!item.ephemeral && !this.ttsFallbackNotified) {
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

        if (i === 0 && this.host.isCallActive() && this.host.isUserCaptureOrTranscribeActive()) {
          if (!item.ephemeral) {
            this.deferredReplies = this.deferredReplies.filter((q) => !q.ephemeral && q.phase !== 'commentary');
            this.deferredReplies.push(item);
          }
          return;
        }

        if (useHubSpeech && i + 1 < sentences.length && !cursor.skipRemainingSentences) {
          prefetched = fetchSentence(sentences[i + 1]);
        } else {
          prefetched = null;
        }

        if (i === 0 && !item.ephemeral) {
          this.host.clearThinkingPulse();
          this.host.onStateChange({
            speakingEventId: item.eventId,
            ...(this.host.isCallActive() ? { phase: 'speaking' } : {}),
          });
        }
        cursor.chunkEstimatedMs = estimateChunkDurationMs(sentence);
        if (blob && blob.size > 0) {
          await this.playAudioBlob(blob, abortCtrl.signal, markPlaybackStarted);
        } else if (!item.ephemeral || hooks.speakBrowser) {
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
    const hooks = this.host.getHooks();
    if (hooks.playAudioBlob) {
      onStarted?.();
      await hooks.playAudioBlob(blob, signal);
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
    if (signal.aborted || this.host.isPreviewMode()) return;
    const hooks = this.host.getHooks();
    if (hooks.speakBrowser) {
      onStarted?.();
      await hooks.speakBrowser(text, lang, signal);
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
}
