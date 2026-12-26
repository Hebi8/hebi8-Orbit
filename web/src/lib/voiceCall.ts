import type {
  AudioPolishResponse,
  AudioSpeechRequest,
  AudioTranscribeResponse,
  VoiceProviderMode,
  VoiceSettingsView,
} from '../generated/protocol';
import { isPreview } from '../preview/mode';
import { toast, useWorkbenchStore, type OrbitLocale } from '../store/useWorkbenchStore';
import { api, ApiError } from './api';
import { hasAudioRecorderSupport } from './audioRecorder';
import { buildDictationContext, localeToIso639, type DictationContextInput } from './dictationContext';
import { voiceDictationController } from './voiceDictation';
import {
  createVoiceDspProcessor,
  encodeWav16kMonoBlob,
  resampleTo16kHz,
  type VoiceDspProcessor,
} from './voiceDsp';

export type VoiceCallPhase =
  | 'idle'
  | 'starting'
  | 'listening'
  | 'transcribing'
  | 'thinking'
  | 'speaking';

export type VoiceCallInputMode = 'vad' | 'ptt';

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
  getContextInput?: () => DictationContextInput;
  onSubmitUtterance: (text: string, callGen: number) => Promise<VoiceCallSubmitResult> | VoiceCallSubmitResult;
}

export interface VoiceReplyCandidate {
  eventId: string;
  seq: number;
  text: string;
  spoken?: string;
  late?: boolean;
}

export interface VoiceUtteranceClassification {
  action: 'ignore' | 'stop_tts' | 'send';
  text: string;
}

export interface VoiceCallTestHooks {
  previewMode?: boolean | null;
  previewSpeakMs?: number;
  hasMicSupport?: (() => boolean) | null;
  getUserMedia?: ((constraints: MediaStreamConstraints) => Promise<MediaStream>) | null;
  createAudioContext?: (() => AudioContext) | null;
  transcribeAudio?: ((blob: Blob, opts: { language?: string; prompt?: string; provider?: VoiceProviderMode }) => Promise<AudioTranscribeResponse>) | null;
  polishAudioText?: ((req: { text: string; context?: string }) => Promise<AudioPolishResponse>) | null;
  synthesizeSpeech?: ((req: AudioSpeechRequest, signal?: AbortSignal) => Promise<Blob>) | null;
  playAudioBlob?: ((blob: Blob, signal: AbortSignal) => Promise<void>) | null;
  speakBrowser?: ((text: string, lang: string, signal: AbortSignal) => Promise<void>) | null;
}

const TARGET_SAMPLE_RATE = 16000;
const PRE_ROLL_MS = 240;
const VAD_ONSET_MS = 120;
const VAD_BARGE_IN_MS = 240;
const VAD_SILENCE_COMMIT_MS = 820;
const MAX_UTTERANCE_MS = 30_000;
const MIN_UTTERANCE_SAMPLES = Math.round(TARGET_SAMPLE_RATE * 0.16);
const PRE_ROLL_SAMPLES = Math.round((TARGET_SAMPLE_RATE * PRE_ROLL_MS) / 1000);
const MAX_UTTERANCE_SAMPLES = Math.round((TARGET_SAMPLE_RATE * MAX_UTTERANCE_MS) / 1000);

const STOP_TTS_EXACT = new Set([
  '停',
  '停一下',
  '停止',
  '别说了',
  '先别说了',
  '先停一下',
  '暂停',
  '住嘴',
  'stop',
  'pause',
  'quiet',
  'be quiet',
  'hold on',
  'shut up',
  '止めて',
  'とめて',
  'ストップ',
  'ちょっと待って',
]);

const CJK_KANA_RE = /[\u3040-\u30ff\u3400-\u9fff\uf900-\ufaff]/g;
const LATIN_WORD_RE = /[A-Za-z0-9_]+/g;
const JAPANESE_KANA_RE = /[\u3040-\u30ff]/;
const CJK_IDEOGRAPH_RE = /[\u3400-\u9fff]/;

/** Strips fenced code blocks, Markdown tables, URLs, and syntax markers before TTS playback. */
export function stripSpeakableMarkdown(raw: string): string {
  if (!raw) return '';
  let text = raw
    .replace(/```[\s\S]*?```/g, ' ')
    .replace(/~~~[\s\S]*?~~~/g, ' ')
    .replace(/^\s*\|.*\|\s*$/gm, ' ')
    .replace(/!\[([^\]]*)\]\([^)]*\)/g, '$1')
    .replace(/\[([^\]]+)\]\([^)]*\)/g, '$1')
    .replace(/https?:\/\/\S+/g, ' ')
    .replace(/`([^`]+)`/g, '$1')
    .replace(/^[#>*\-\s]+/gm, '')
    .replace(/[*_~]+/g, '')
    .replace(/\r/g, '');
  text = text.replace(/[ \t]+/g, ' ').replace(/\n{2,}/g, '\n').trim();
  return text;
}

/** Splits clean spoken text into natural TTS chunks for low-latency sentence prefetching. */
export function splitSpokenSentences(raw: string, maxChunkLen = 220): string[] {
  const cleaned = stripSpeakableMarkdown(raw);
  if (!cleaned) return [];

  const rawPieces: string[] = [];
  for (const para of cleaned.split('\n')) {
    const line = para.trim();
    if (!line) continue;
    let start = 0;
    for (let i = 0; i < line.length; i++) {
      const ch = line[i];
      const next = line[i + 1];
      const isCjkEnd = ch === '。' || ch === '！' || ch === '？' || ch === '；';
      const isAsciiEnd =
        (ch === '.' || ch === '!' || ch === '?' || ch === ';') &&
        (next === undefined || /\s/.test(next));
      if (isCjkEnd || isAsciiEnd) {
        const seg = line.slice(start, i + 1).trim();
        if (seg) rawPieces.push(seg);
        start = i + 1;
      }
    }
    const tail = line.slice(start).trim();
    if (tail) rawPieces.push(tail);
  }

  const splitLong = (piece: string): string[] => {
    if (piece.length <= maxChunkLen) return [piece];
    const parts: string[] = [];
    let rest = piece;
    while (rest.length > maxChunkLen) {
      let cut = -1;
      for (let i = maxChunkLen; i >= Math.floor(maxChunkLen * 0.45); i--) {
        if ('，、,：: '.includes(rest[i])) {
          cut = i + 1;
          break;
        }
      }
      if (cut <= 0) cut = maxChunkLen;
      parts.push(rest.slice(0, cut).trim());
      rest = rest.slice(cut).trim();
    }
    if (rest) parts.push(rest);
    return parts.filter(Boolean);
  };

  const expanded = rawPieces.flatMap(splitLong);
  const merged: string[] = [];
  for (const piece of expanded) {
    if (merged.length > 0 && piece.length < 4 && merged[merged.length - 1].length + piece.length <= maxChunkLen) {
      merged[merged.length - 1] = `${merged[merged.length - 1]}${piece}`;
    } else {
      merged.push(piece);
    }
  }
  return merged;
}

/**
 * Classifies transcribed voice input in Voice Mode:
 * - Control phrases ("停", "别说了", "stop", etc.) stop active TTS without dispatching a turn.
 * - In hands-free VAD mode, short coughs / single-syllable misfires (< 4 CJK chars AND < 3 English words)
 *   are silently dropped so ambient noise does not trigger accidental turns.
 * - In PTT mode (explicit Spacebar hold), any non-control non-empty utterance is sent.
 */
export function classifyVoiceUtterance(raw: string, mode: VoiceCallInputMode): VoiceUtteranceClassification {
  const text = raw.trim();
  if (!text) return { action: 'ignore', text: '' };

  const normControl = text
    .toLowerCase()
    .replace(/^[.,!?;:~，。！？；：、\s]+|[.,!?;:~，。！？；：、\s]+$/g, '')
    .replace(/\s+/g, ' ');
  if (STOP_TTS_EXACT.has(normControl)) {
    return { action: 'stop_tts', text };
  }

  if (mode === 'vad') {
    const cjkCount = (text.match(CJK_KANA_RE) ?? []).length;
    const enWords = (text.match(LATIN_WORD_RE) ?? []).length;
    if (cjkCount < 4 && enWords < 3) {
      return { action: 'ignore', text: '' };
    }
  }

  return { action: 'send', text };
}

/** Reports whether Hub /api/audio/speech has an active external TTS endpoint (explicit or external same-origin). */
export function canUseExternalTts(vs: VoiceSettingsView | null | undefined): boolean {
  if (!vs || !vs.ttsEnabled) return false;
  if (vs.ttsEndpointUrl?.trim()) return true;
  return vs.provider === 'external' && Boolean(vs.endpointUrl?.trim());
}

/** Selects the speech synthesis locale for browser speechSynthesis fallback. */
export function detectSpeechLang(
  text: string,
  fallbackLocale: OrbitLocale = 'zh-CN',
  configuredSpokenLang?: string,
): string {
  if (configuredSpokenLang?.trim()) return configuredSpokenLang.trim();
  if (JAPANESE_KANA_RE.test(text)) return 'ja-JP';
  if (CJK_IDEOGRAPH_RE.test(text)) return 'zh-CN';
  if (/[A-Za-z]/.test(text) && !CJK_IDEOGRAPH_RE.test(text)) return 'en-US';
  return fallbackLocale;
}

function shouldRunVoiceCallPolish(vs: VoiceSettingsView | null | undefined, previewMode: boolean): boolean {
  if (!vs?.polishEnabled) return false;
  if (previewMode) return true;
  return Boolean(vs.polishEndpointUrl?.trim() || vs.endpointUrl?.trim());
}

function concatFloat32(chunks: readonly Float32Array[]): Float32Array {
  let total = 0;
  for (const c of chunks) total += c.length;
  const out = new Float32Array(total);
  let offset = 0;
  for (const c of chunks) {
    out.set(c, offset);
    offset += c.length;
  }
  return out;
}

export interface VoiceVadFrameInput {
  samples16k: Float32Array;
  isSpeaking: boolean;
  mode: VoiceCallInputMode;
  pttPressed: boolean;
  muted?: boolean;
}

export interface VoiceVadFrameOutput {
  level: number;
  speechActive: boolean;
  bargeIn: boolean;
  utterance: Float32Array | null;
}

/**
 * Pure local 16 kHz VAD + 240 ms pre-roll ring buffer + >=240 ms barge-in + ~820 ms silence endpointing.
 * Reuses VoiceDspProcessor for HPF / dynamic noise floor / AGC metering.
 */
export class VoiceVadEngine {
  private readonly dsp: VoiceDspProcessor;
  private readonly preRoll = new Float32Array(PRE_ROLL_SAMPLES);
  private preRollLen = 0;
  private preRollPos = 0;

  private noiseFloorDb = -56;
  private speechCandidateMs = 0;
  private bargeInMs = 0;
  private silenceMs = 0;
  private inSpeech = false;
  private pttWasPressed = false;
  private utteranceChunks: Float32Array[] = [];
  private utteranceSamples = 0;

  constructor() {
    this.dsp = createVoiceDspProcessor(TARGET_SAMPLE_RATE);
  }

  reset(): void {
    this.dsp.reset();
    this.preRoll.fill(0);
    this.preRollLen = 0;
    this.preRollPos = 0;
    this.noiseFloorDb = -56;
    this.speechCandidateMs = 0;
    this.bargeInMs = 0;
    this.silenceMs = 0;
    this.inSpeech = false;
    this.pttWasPressed = false;
    this.utteranceChunks = [];
    this.utteranceSamples = 0;
  }

  private pushPreRoll(samples: Float32Array): void {
    for (let i = 0; i < samples.length; i++) {
      this.preRoll[this.preRollPos] = samples[i];
      this.preRollPos = (this.preRollPos + 1) % PRE_ROLL_SAMPLES;
      if (this.preRollLen < PRE_ROLL_SAMPLES) this.preRollLen += 1;
    }
  }

  private readPreRoll(): Float32Array {
    if (this.preRollLen === 0) return new Float32Array(0);
    const out = new Float32Array(this.preRollLen);
    const start = (this.preRollPos - this.preRollLen + PRE_ROLL_SAMPLES) % PRE_ROLL_SAMPLES;
    const firstPart = Math.min(this.preRollLen, PRE_ROLL_SAMPLES - start);
    out.set(this.preRoll.subarray(start, start + firstPart), 0);
    if (firstPart < this.preRollLen) {
      out.set(this.preRoll.subarray(0, this.preRollLen - firstPart), firstPart);
    }
    return out;
  }

  private flushUtterance(): Float32Array | null {
    const merged = concatFloat32(this.utteranceChunks);
    this.utteranceChunks = [];
    this.utteranceSamples = 0;
    this.inSpeech = false;
    this.speechCandidateMs = 0;
    this.silenceMs = 0;
    if (merged.length < MIN_UTTERANCE_SAMPLES) return null;
    return merged;
  }

  pushFrame(input: VoiceVadFrameInput): VoiceVadFrameOutput {
    const { samples16k, isSpeaking, mode, pttPressed, muted = false } = input;
    if (samples16k.length === 0) {
      return { level: 0, speechActive: this.inSpeech, bargeIn: false, utterance: null };
    }
    if (muted) {
      this.inSpeech = false;
      this.speechCandidateMs = 0;
      this.bargeInMs = 0;
      this.silenceMs = 0;
      this.utteranceChunks = [];
      this.utteranceSamples = 0;
      this.pttWasPressed = false;
      return { level: 0, speechActive: false, bargeIn: false, utterance: null };
    }

    const frameMs = (samples16k.length / TARGET_SAMPLE_RATE) * 1000;
    const dspRes = this.dsp.process(samples16k);
    const frameCopy = new Float32Array(samples16k.length);
    frameCopy.set(samples16k);

    if (mode === 'ptt') {
      if (pttPressed) {
        if (!this.pttWasPressed) {
          this.pttWasPressed = true;
          this.inSpeech = true;
          this.utteranceChunks = [];
          this.utteranceSamples = 0;
          const pre = this.readPreRoll();
          if (pre.length > 0) {
            this.utteranceChunks.push(pre);
            this.utteranceSamples += pre.length;
          }
        }
        if (this.utteranceSamples < MAX_UTTERANCE_SAMPLES) {
          this.utteranceChunks.push(frameCopy);
          this.utteranceSamples += frameCopy.length;
        }
        return {
          level: dspRes.level,
          speechActive: true,
          bargeIn: isSpeaking,
          utterance: null,
        };
      }
      this.pushPreRoll(frameCopy);
      if (this.pttWasPressed) {
        this.pttWasPressed = false;
        const utterance = this.flushUtterance();
        return { level: dspRes.level, speechActive: false, bargeIn: false, utterance };
      }
      return { level: dspRes.level, speechActive: false, bargeIn: false, utterance: null };
    }

    // Hands-free VAD mode
    this.pttWasPressed = false;
    const frameSec = frameMs / 1000;
    if (!this.inSpeech && !isSpeaking) {
      const alphaDown = Math.min(1, frameSec / 0.25);
      const alphaUp = Math.min(1, frameSec / 3.5);
      if (dspRes.rmsDb < this.noiseFloorDb) {
        this.noiseFloorDb += (dspRes.rmsDb - this.noiseFloorDb) * alphaDown;
      } else if (dspRes.rmsDb < this.noiseFloorDb + 5) {
        this.noiseFloorDb += (dspRes.rmsDb - this.noiseFloorDb) * alphaUp;
      }
      this.noiseFloorDb = Math.max(-72, Math.min(-34, this.noiseFloorDb));
    }

    const speechThresholdDb = isSpeaking
      ? Math.max(-34, this.noiseFloorDb + 14)
      : Math.max(-42, this.noiseFloorDb + 10);
    const voiced = dspRes.rmsDb >= speechThresholdDb;

    let bargeIn = false;
    if (isSpeaking) {
      this.pushPreRoll(frameCopy);
      if (voiced) {
        this.bargeInMs += frameMs;
        if (this.bargeInMs >= VAD_BARGE_IN_MS) {
          bargeIn = true;
          this.bargeInMs = 0;
          this.inSpeech = true;
          this.silenceMs = 0;
          this.utteranceChunks = [];
          this.utteranceSamples = 0;
          const pre = this.readPreRoll();
          if (pre.length > 0) {
            this.utteranceChunks.push(pre);
            this.utteranceSamples += pre.length;
          }
        }
      } else {
        this.bargeInMs = Math.max(0, this.bargeInMs - frameMs * 0.5);
      }
      return {
        level: dspRes.level,
        speechActive: this.inSpeech,
        bargeIn,
        utterance: null,
      };
    }

    this.bargeInMs = 0;

    if (!this.inSpeech) {
      this.pushPreRoll(frameCopy);
      if (voiced) {
        this.speechCandidateMs += frameMs;
        if (this.speechCandidateMs >= VAD_ONSET_MS) {
          this.inSpeech = true;
          this.silenceMs = 0;
          this.utteranceChunks = [];
          this.utteranceSamples = 0;
          const pre = this.readPreRoll();
          if (pre.length > 0) {
            this.utteranceChunks.push(pre);
            this.utteranceSamples += pre.length;
          }
        }
      } else {
        this.speechCandidateMs = 0;
      }
      return { level: dspRes.level, speechActive: this.inSpeech, bargeIn: false, utterance: null };
    }

    // Active speech buffering
    this.utteranceChunks.push(frameCopy);
    this.utteranceSamples += frameCopy.length;
    if (voiced) {
      this.silenceMs = 0;
    } else {
      this.silenceMs += frameMs;
    }

    if (this.silenceMs >= VAD_SILENCE_COMMIT_MS || this.utteranceSamples >= MAX_UTTERANCE_SAMPLES) {
      const utterance = this.flushUtterance();
      return { level: dspRes.level, speechActive: false, bargeIn: false, utterance };
    }

    return { level: dspRes.level, speechActive: true, bargeIn: false, utterance: null };
  }
}

interface QueuedSpeechItem {
  eventId: string;
  text: string;
  lang?: string;
}

const CALL_WORKLET_PROCESSOR_SOURCE = `
class OrbitVoiceCallCaptureProcessor extends AudioWorkletProcessor {
  process(inputs) {
    const input = inputs && inputs[0];
    if (input && input[0] && input[0].length > 0) {
      const copy = new Float32Array(input[0].length);
      copy.set(input[0]);
      this.port.postMessage(copy, [copy.buffer]);
    }
    return true;
  }
}
registerProcessor('orbit-voice-call-capture', OrbitVoiceCallCaptureProcessor);
`;

function isEditableKeyboardTarget(target: EventTarget | null): boolean {
  if (!target || typeof HTMLElement === 'undefined' || !(target instanceof HTMLElement)) {
    return false;
  }
  const tag = target.tagName;
  if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT') return true;
  return Boolean(target.isContentEditable);
}

function stopStreamTracks(stream: MediaStream | null): void {
  if (!stream) return;
  for (const t of stream.getTracks()) {
    try {
      t.stop();
    } catch {
      // ignore
    }
  }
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

  // Audio capture resources
  private stream: MediaStream | null = null;
  private audioCtx: AudioContext | null = null;
  private sourceNode: MediaStreamAudioSourceNode | null = null;
  private workletNode: AudioWorkletNode | null = null;
  private scriptNode: ScriptProcessorNode | null = null;
  private muteGain: GainNode | null = null;
  private workletUrl: string | null = null;
  private captureSampleRate = TARGET_SAMPLE_RATE;

  // Speech playback resources
  private speechQueue: QueuedSpeechItem[] = [];
  private speechRunning = false;
  private playbackAbort: AbortController | null = null;
  private activeAudio: HTMLAudioElement | null = null;
  private activeAudioUrl: string | null = null;
  private previewSpeakTimer: ReturnType<typeof setTimeout> | null = null;

  // Bus reply deduplication for active Voice Call session
  private seenReplyIds = new Set<string>();
  private baselineReplySeq = 0;
  private utteranceQueue: Float32Array[] = [];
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
            // Brief grace window while router switches from /new -> /t/<taskId> or /hebi8.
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
            this.stop();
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
    this.setSnapshot({ inputMode: mode, pttPressed: false });
  }

  toggleMute(): void {
    if (!this.snapshot.active) return;
    const nextMuted = !this.snapshot.muted;
    if (nextMuted) {
      this.vad.reset();
    }
    this.setSnapshot({ muted: nextMuted, level: nextMuted ? 0 : this.snapshot.level, pttPressed: false });
  }

  setPttPressed(pressed: boolean): void {
    if (!this.snapshot.active || this.snapshot.inputMode !== 'ptt' || this.snapshot.muted) return;
    if (this.snapshot.pttPressed === pressed) return;
    if (pressed && this.snapshot.speakingEventId !== null) {
      // <100ms immediate barge-in when PTT is pressed during TTS playback.
      this.stopPlayback();
    }
    this.setSnapshot({ pttPressed: pressed });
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
   * Only newly arriving non-late bubbles in the ACTIVE Voice Mode session are auto-spoken.
   * Long Response cards, fenced code blocks, and background sessions are never spoken.
   */
  observeBusReplies(taskId: string, replies: readonly VoiceReplyCandidate[]): void {
    if (!this.snapshot.active || !taskId || this.snapshot.taskId !== taskId) return;
    const vs = useWorkbenchStore.getState().voiceSettings;
    const locale = useWorkbenchStore.getState().orbitLocale ?? 'zh-CN';

    const fresh = [...replies]
      .filter((r) => !r.late && r.eventId && !this.seenReplyIds.has(r.eventId) && r.seq > this.baselineReplySeq)
      .sort((a, b) => a.seq - b.seq);

    for (const r of fresh) {
      this.seenReplyIds.add(r.eventId);
      if (r.seq > this.baselineReplySeq) this.baselineReplySeq = r.seq;
      const script = (r.spoken?.trim() || r.text.trim());
      if (!stripSpeakableMarkdown(script)) continue;
      const lang = r.spoken?.trim()
        ? detectSpeechLang(r.spoken, locale, vs?.ttsSpokenLang)
        : detectSpeechLang(r.text, locale);
      this.enqueueSpeech({ eventId: r.eventId, text: script, lang });
    }
  }

  async start(scopeKey: string, initialReplies: readonly VoiceReplyCandidate[] = [], baselineSeq = 0): Promise<void> {
    const target = this.targets.get(scopeKey);
    if (!target || target.disabled) return;

    if (this.snapshot.active && this.snapshot.scopeKey === scopeKey) {
      return;
    }

    // Mutual exclusion with manual dictation: reject if busy, otherwise claim generation before awaiting teardown.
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

    // Re-validate generation, target binding, and dictation state after awaiting manual dictation cleanup.
    if (this.callGen !== myGen) return;
    const latestTarget = this.targets.get(scopeKey);
    if (!latestTarget || latestTarget !== target || latestTarget.disabled) return;
    if (voiceDictationController.getSnapshot().phase !== 'idle') return;

    this.vad.reset();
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

    try {
      await this.openMicPipeline(myGen);
      if (this.callGen !== myGen) return;
      this.setSnapshot({ phase: 'listening' });
    } catch (err) {
      if (this.callGen !== myGen) return;
      const msg = err instanceof Error ? err.message : '无法开启麦克风';
      toast(msg, 'err');
      this.stop();
    }
  }

  stop(): void {
    this.callGen += 1;
    if (this.handoffTimer !== null) {
      clearTimeout(this.handoffTimer);
      this.handoffTimer = null;
    }
    this.handoffTaskId = null;
    this.handoffBaselineSeq = 0;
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
  }

  /** Plays or stops a single Say bubble on demand (usable both inside and outside Voice Mode). */
  toggleSpeakMessage(item: { eventId: string; text: string; lang?: string }): void {
    if (!item.eventId) return;
    if (this.snapshot.speakingEventId === item.eventId) {
      this.stopPlayback();
      return;
    }
    this.stopPlayback();
    const cleaned = stripSpeakableMarkdown(item.text);
    if (!cleaned) return;
    this.enqueueSpeech({ eventId: item.eventId, text: item.text, lang: item.lang });
  }

  /** Immediately interrupts active TTS audio, aborts prefetches, and clears queued speech (<100ms). */
  stopPlayback(): void {
    this.playbackGen += 1;
    this.speechQueue = [];
    this.speechRunning = false;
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

  /** Feeds a synthetic 16 kHz PCM frame into the active Voice Call VAD pipeline (for tests or preview). */
  feedTestPcmFrame(samples16k: Float32Array): void {
    if (!this.snapshot.active) return;
    this.handleResampled16kFrame(this.callGen, samples16k);
  }

  private async openMicPipeline(myGen: number): Promise<void> {
    const gum =
      this.hooks.getUserMedia ??
      ((c: MediaStreamConstraints) => {
        if (typeof navigator === 'undefined' || !navigator.mediaDevices?.getUserMedia) {
          return Promise.reject(new Error('当前环境不支持麦克风录音'));
        }
        return navigator.mediaDevices.getUserMedia(c);
      });

    const stream = await gum({
      audio: {
        channelCount: 1,
        echoCancellation: true,
        noiseSuppression: true,
        autoGainControl: true,
      },
    });
    if (this.callGen !== myGen) {
      stopStreamTracks(stream);
      return;
    }

    let ctx: AudioContext | null = null;
    let source: MediaStreamAudioSourceNode | null = null;
    let mute: GainNode | null = null;
    let localWorkletUrl: string | null = null;

    // Releases ONLY the local resources allocated by this openMicPipeline invocation so stale
    // async continuations never tear down a newer session's active microphone pipeline.
    const cleanupLocal = () => {
      if (localWorkletUrl) {
        if (this.workletUrl === localWorkletUrl) this.workletUrl = null;
        try {
          URL.revokeObjectURL(localWorkletUrl);
        } catch {
          // ignore
        }
        localWorkletUrl = null;
      }
      if (source) {
        if (this.sourceNode === source) this.sourceNode = null;
        try {
          source.disconnect();
        } catch {
          // ignore
        }
        source = null;
      }
      if (mute) {
        if (this.muteGain === mute) this.muteGain = null;
        try {
          mute.disconnect();
        } catch {
          // ignore
        }
        mute = null;
      }
      if (this.stream === stream) this.stream = null;
      stopStreamTracks(stream);
      if (ctx) {
        const localCtx = ctx;
        ctx = null;
        if (this.audioCtx === localCtx) this.audioCtx = null;
        try {
          void localCtx.close();
        } catch {
          // ignore
        }
      }
    };

    this.stream = stream;

    const createCtx =
      this.hooks.createAudioContext ??
      (() => {
        const w = window as unknown as { AudioContext?: typeof AudioContext; webkitAudioContext?: typeof AudioContext };
        const Ctor = w.AudioContext ?? w.webkitAudioContext;
        if (!Ctor) throw new Error('当前浏览器不支持 AudioContext');
        return new Ctor();
      });

    try {
      ctx = createCtx();
      this.audioCtx = ctx;
      if (ctx.state === 'suspended' && typeof ctx.resume === 'function') {
        await ctx.resume().catch(() => {});
      }
      if (this.callGen !== myGen) {
        cleanupLocal();
        return;
      }

      this.captureSampleRate = ctx.sampleRate || TARGET_SAMPLE_RATE;
      source = ctx.createMediaStreamSource(stream);
      mute = ctx.createGain();
      mute.gain.value = 0;
      mute.connect(ctx.destination);
      this.sourceNode = source;
      this.muteGain = mute;

      const onRaw = (raw: Float32Array) => {
        if (this.callGen !== myGen || !this.snapshot.active) return;
        const resampled = resampleTo16kHz(raw, this.captureSampleRate);
        this.handleResampled16kFrame(myGen, resampled);
      };

      let attached = false;
      if (
        typeof AudioWorkletNode !== 'undefined' &&
        ctx.audioWorklet &&
        typeof ctx.audioWorklet.addModule === 'function' &&
        typeof URL !== 'undefined' &&
        typeof URL.createObjectURL === 'function'
      ) {
        try {
          localWorkletUrl = URL.createObjectURL(
            new Blob([CALL_WORKLET_PROCESSOR_SOURCE], { type: 'application/javascript' }),
          );
          this.workletUrl = localWorkletUrl;
          await ctx.audioWorklet.addModule(localWorkletUrl);
          if (this.callGen !== myGen) {
            cleanupLocal();
            return;
          }
          const node = new AudioWorkletNode(ctx, 'orbit-voice-call-capture', {
            numberOfInputs: 1,
            numberOfOutputs: 1,
            channelCount: 1,
          });
          node.port.onmessage = (ev: MessageEvent) => {
            if (ev.data instanceof Float32Array) onRaw(ev.data);
          };
          source.connect(node);
          node.connect(mute);
          this.workletNode = node;
          attached = true;
        } catch {
          if (localWorkletUrl) {
            if (this.workletUrl === localWorkletUrl) this.workletUrl = null;
            try {
              URL.revokeObjectURL(localWorkletUrl);
            } catch {
              // ignore
            }
            localWorkletUrl = null;
          }
          if (this.callGen !== myGen) {
            cleanupLocal();
            return;
          }
        }
      }

      if (!attached) {
        if (this.callGen !== myGen) {
          cleanupLocal();
          return;
        }
        if (typeof ctx.createScriptProcessor !== 'function') {
          throw new Error('当前浏览器不支持音频采集节点');
        }
        const sp = ctx.createScriptProcessor(2048, 1, 1);
        sp.onaudioprocess = (ev: AudioProcessingEvent) => {
          const ch = ev.inputBuffer?.getChannelData?.(0);
          if (ch) onRaw(ch);
        };
        source.connect(sp);
        sp.connect(mute);
        this.scriptNode = sp;
      }
    } catch (err) {
      cleanupLocal();
      throw err;
    }
  }

  private teardownMicPipeline(): void {
    if (this.workletNode) {
      try {
        this.workletNode.port.onmessage = null;
        this.workletNode.disconnect();
      } catch {
        // ignore
      }
      this.workletNode = null;
    }
    if (this.scriptNode) {
      try {
        this.scriptNode.onaudioprocess = null;
        this.scriptNode.disconnect();
      } catch {
        // ignore
      }
      this.scriptNode = null;
    }
    if (this.sourceNode) {
      try {
        this.sourceNode.disconnect();
      } catch {
        // ignore
      }
      this.sourceNode = null;
    }
    if (this.muteGain) {
      try {
        this.muteGain.disconnect();
      } catch {
        // ignore
      }
      this.muteGain = null;
    }
    if (this.stream) {
      stopStreamTracks(this.stream);
      this.stream = null;
    }
    if (this.audioCtx) {
      const ctx = this.audioCtx;
      this.audioCtx = null;
      try {
        void ctx.close();
      } catch {
        // ignore
      }
    }
    if (this.workletUrl) {
      try {
        URL.revokeObjectURL(this.workletUrl);
      } catch {
        // ignore
      }
      this.workletUrl = null;
    }
  }

  private handleResampled16kFrame(myGen: number, samples16k: Float32Array): void {
    if (this.callGen !== myGen || !this.snapshot.active) return;
    const isSpeaking = this.snapshot.speakingEventId !== null;
    const res = this.vad.pushFrame({
      samples16k,
      isSpeaking,
      mode: this.snapshot.inputMode,
      pttPressed: this.snapshot.pttPressed,
      muted: this.snapshot.muted,
    });

    if (res.bargeIn) {
      this.stopPlayback();
    }

    if (Math.abs(res.level - this.snapshot.level) >= 0.025) {
      this.setSnapshot({ level: res.level });
    }

    if (res.utterance && res.utterance.length >= MIN_UTTERANCE_SAMPLES) {
      this.utteranceQueue.push(res.utterance);
      void this.drainUtteranceQueue(myGen);
    }
  }

  private async drainUtteranceQueue(myGen: number): Promise<void> {
    if (this.processingUtterance) return;
    this.processingUtterance = true;
    try {
      while (this.utteranceQueue.length > 0 && this.callGen === myGen && this.snapshot.active) {
        const pcm = this.utteranceQueue.shift()!;
        await this.processCommittedUtterance(myGen, pcm);
      }
    } finally {
      if (this.callGen === myGen) {
        this.processingUtterance = false;
      }
    }
  }

  private async processCommittedUtterance(myGen: number, pcm16k: Float32Array): Promise<void> {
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

    this.setSnapshot({ phase: 'transcribing', level: 0 });

    const blob = encodeWav16kMonoBlob(pcm16k);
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

    if (transcript && shouldRunVoiceCallPolish(vs, this.isPreviewMode())) {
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

    const classified = classifyVoiceUtterance(transcript, this.snapshot.inputMode);
    if (classified.action === 'stop_tts') {
      this.stopPlayback();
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
    if (!activeTarget || activeTarget !== target || activeTarget.disabled) return;

    this.setSnapshot({ phase: 'thinking' });
    try {
      const submitRes = await activeTarget.onSubmitUtterance(classified.text, myGen);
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
      if (this.callGen !== myGen) return;
      toast(err instanceof Error ? err.message : '语音发送失败', 'err');
    }

    if (this.callGen === myGen && this.snapshot.active && !this.snapshot.speakingEventId) {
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
        this.setSnapshot({
          speakingEventId: null,
          phase: this.snapshot.active ? 'listening' : 'idle',
        });
      }
    }
  }

  private async playOneMessage(myPlayGen: number, item: QueuedSpeechItem): Promise<void> {
    const sentences = splitSpokenSentences(item.text);
    if (sentences.length === 0) return;

    const abortCtrl = new AbortController();
    this.playbackAbort = abortCtrl;
    this.setSnapshot({
      speakingEventId: item.eventId,
      ...(this.snapshot.active ? { phase: 'speaking' } : {}),
    });

    // ?preview=1: 100% pure in-memory simulation (zero network, zero speechSynthesis).
    if (this.isPreviewMode()) {
      const ms = this.hooks.previewSpeakMs ?? 900;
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
      return;
    }

    const vs = useWorkbenchStore.getState().voiceSettings;
    const locale = useWorkbenchStore.getState().orbitLocale ?? 'zh-CN';
    const lang = item.lang || detectSpeechLang(item.text, locale, vs?.ttsSpokenLang);
    let useHubSpeech = canUseExternalTts(vs);
    const synthFn =
      this.hooks.synthesizeSpeech ?? ((req, sig) => api.synthesizeSpeech(req, sig));

    const fetchSentence = (sentence: string): Promise<Blob | null> => {
      if (!useHubSpeech) return Promise.resolve(null);
      return synthFn(
        {
          input: sentence,
          model: vs?.ttsModel || undefined,
          voice: vs?.ttsVoice || undefined,
        },
        abortCtrl.signal,
      ).catch((err) => {
        if (abortCtrl.signal.aborted) return null;
        if (err instanceof ApiError && err.code === 'ERR_TTS_NOT_CONFIGURED') {
          useHubSpeech = false;
          return null;
        }
        useHubSpeech = false;
        return null;
      });
    };

    let prefetched: Promise<Blob | null> | null = useHubSpeech ? fetchSentence(sentences[0]) : null;

    for (let i = 0; i < sentences.length; i++) {
      if (this.playbackGen !== myPlayGen || abortCtrl.signal.aborted) return;
      const sentence = sentences[i];
      let blob: Blob | null = null;
      if (prefetched) {
        blob = await prefetched;
      }
      if (this.playbackGen !== myPlayGen || abortCtrl.signal.aborted) return;

      // Prefetch next sentence while playing current sentence.
      if (useHubSpeech && i + 1 < sentences.length) {
        prefetched = fetchSentence(sentences[i + 1]);
      } else {
        prefetched = null;
      }

      if (blob && blob.size > 0) {
        await this.playAudioBlob(blob, abortCtrl.signal);
      } else {
        await this.speakWithBrowserSynthesis(sentence, lang, abortCtrl.signal);
      }
    }
  }

  private async playAudioBlob(blob: Blob, signal: AbortSignal): Promise<void> {
    if (signal.aborted) return;
    if (this.hooks.playAudioBlob) {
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
      const cleanup = () => {
        signal.removeEventListener('abort', onAbort);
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
      audio.onended = () => {
        cleanup();
        resolve();
      };
      audio.onerror = () => {
        cleanup();
        resolve();
      };
      const p = audio.play();
      if (p && typeof p.catch === 'function') {
        p.catch(() => {
          cleanup();
          resolve();
        });
      }
    });
  }

  private async speakWithBrowserSynthesis(text: string, lang: string, signal: AbortSignal): Promise<void> {
    if (signal.aborted || this.isPreviewMode()) return;
    if (this.hooks.speakBrowser) {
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
    this.stop();
    this.targets.clear();
    this.hooks = {};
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
