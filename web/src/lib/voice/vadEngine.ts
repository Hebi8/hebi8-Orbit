import { concatFloat32 } from '../audioRecorder';
import {
  PersonalPreVadProcessor,
  UNIVERSAL_PERSONAL_PRE_VAD_MODEL,
  type PersonalPreVadModel,
} from './personalPreVad';
import type { VoiceCallInputMode } from './speechText';

export const TARGET_SAMPLE_RATE = 16000;
const HOP_SAMPLES = 128;
const PRE_ROLL_MS = 240;
export const CLAUSE_SILENCE_MS = 440;
export const EOT_SILENCE_MS = 1400;
export const PREWARM_SPEECH_MS = 150;
export const PREWARM_SPEECH_SAMPLES = Math.round((TARGET_SAMPLE_RATE * PREWARM_SPEECH_MS) / 1000); // 2400 samples (19 hops = 2432 samples)
const MAX_UTTERANCE_MS = 30_000;
export const MIN_UTTERANCE_SAMPLES = Math.round(TARGET_SAMPLE_RATE * 0.16);
const PRE_ROLL_SAMPLES = Math.round((TARGET_SAMPLE_RATE * PRE_ROLL_MS) / 1000); // 3840 = 30 * 128
const MAX_UTTERANCE_SAMPLES = Math.round((TARGET_SAMPLE_RATE * MAX_UTTERANCE_MS) / 1000);
// Confirm active-playback barge-in at <=32ms (2 qualifying hops or 3 voiced hops ending qualifying)
// while still rejecting 16ms 2-hop blips, -35dBFS TTS bleed, clicks, and low-frequency rumble.
const BARGE_IN_QUAL_HOPS = 2;
const BARGE_IN_VOICED_HOPS = 3;

export interface VoiceVadOptions {
  clauseSilenceMs?: number;
  commitSilenceMs?: number;
}

export interface VoiceVadFrameInput {
  samples: Float32Array;
  sampleRate?: number;
  isSpeaking: boolean;
  mode: VoiceCallInputMode;
  pttPressed: boolean;
  muted?: boolean;
}

export interface VoiceVadFrameOutput {
  level: number;
  speechActive: boolean;
  bargeIn: boolean;
  clause: Float32Array | null;
  utterance: Float32Array | null;
  turnEnd: boolean;
  activeSpeechSamples: number;
}

/**
 * Two-tier streaming local VAD: 240ms pre-roll ring buffer, <35ms confirmed barge-in,
 * 440ms mid-sentence clause slicing, and 1400ms end-of-turn (EOT) silence endpointing.
 * Backed by zero-allocation multi-rate PersonalPreVadProcessor (orbit-personal-vad-v2, 200 Bytes).
 */
export class VoiceVadEngine {
  private readonly preVad: PersonalPreVadProcessor;
  private readonly preRoll = new Float32Array(PRE_ROLL_SAMPLES);
  private readonly clauseSilenceHops: number;
  private readonly commitSilenceHops: number;
  private preRollLen = 0;
  private preRollPos = 0;

  private silenceHops = 0;
  private bargeInVoiceHops = 0;
  private bargeInQualHops = 0;
  private continuousVoiceHops = 0;
  private pttHoldHops = 0;
  private lastLevel = 0;
  private inSpeech = false;
  private pttWasPressed = false;
  private utteranceChunks: Float32Array[] = [];
  private utteranceSamples = 0;
  private totalUtteranceSamples = 0;
  private hasVoicedSinceClause = false;
  private emittedClauseInUtterance = false;

  constructor(
    model: PersonalPreVadModel = UNIVERSAL_PERSONAL_PRE_VAD_MODEL,
    initialSampleRate = TARGET_SAMPLE_RATE,
    opts?: VoiceVadOptions,
  ) {
    this.preVad = new PersonalPreVadProcessor(model, initialSampleRate);
    const clauseMs = opts?.clauseSilenceMs ?? CLAUSE_SILENCE_MS;
    const commitMs = opts?.commitSilenceMs ?? EOT_SILENCE_MS;
    this.clauseSilenceHops = Math.max(1, Math.ceil(clauseMs / 8));
    this.commitSilenceHops = Math.max(this.clauseSilenceHops + 1, Math.ceil(commitMs / 8));
  }

  reset(): void {
    this.preVad.reset();
    this.preRoll.fill(0);
    this.preRollLen = 0;
    this.preRollPos = 0;
    this.silenceHops = 0;
    this.bargeInVoiceHops = 0;
    this.bargeInQualHops = 0;
    this.continuousVoiceHops = 0;
    this.pttHoldHops = 0;
    this.lastLevel = 0;
    this.inSpeech = false;
    this.pttWasPressed = false;
    this.utteranceChunks = [];
    this.utteranceSamples = 0;
    this.totalUtteranceSamples = 0;
    this.hasVoicedSinceClause = false;
    this.emittedClauseInUtterance = false;
  }

  isCapturing(): boolean {
    return this.inSpeech || this.pttWasPressed;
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

  private drainClause(): Float32Array | null {
    if (this.utteranceSamples < MIN_UTTERANCE_SAMPLES) return null;
    const merged = concatFloat32(this.utteranceChunks);
    this.utteranceChunks = [];
    this.utteranceSamples = 0;
    this.hasVoicedSinceClause = false;
    this.emittedClauseInUtterance = true;
    this.preRollLen = 0;
    this.preRollPos = 0;
    if (merged.length < MIN_UTTERANCE_SAMPLES) return null;
    return merged;
  }

  private flushUtterance(requireVoicedIfClauseEmitted: boolean): Float32Array | null {
    const shouldEmit =
      !requireVoicedIfClauseEmitted || !this.emittedClauseInUtterance || this.hasVoicedSinceClause;
    const merged = shouldEmit ? concatFloat32(this.utteranceChunks) : new Float32Array(0);
    this.utteranceChunks = [];
    this.utteranceSamples = 0;
    this.totalUtteranceSamples = 0;
    this.inSpeech = false;
    this.silenceHops = 0;
    this.bargeInVoiceHops = 0;
    this.bargeInQualHops = 0;
    this.continuousVoiceHops = 0;
    this.pttHoldHops = 0;
    this.hasVoicedSinceClause = false;
    this.emittedClauseInUtterance = false;
    this.preVad.externalSpeechHold = false;
    this.preVad.resetSpeechState();
    if (merged.length < MIN_UTTERANCE_SAMPLES) return null;
    return merged;
  }

  private computeLevel(samples: Float32Array): number {
    if (samples.length === 0) return 0;
    let sumSq = 0;
    for (let i = 0; i < samples.length; i++) {
      const v = samples[i];
      sumSq += v * v;
    }
    return Math.min(1, Math.sqrt(sumSq / samples.length) * 9);
  }

  pushFrame(input: VoiceVadFrameInput): VoiceVadFrameOutput {
    const pcm = input.samples;
    if (!pcm || pcm.length === 0) {
      return {
        level: 0,
        speechActive: this.inSpeech,
        bargeIn: false,
        clause: null,
        utterance: null,
        turnEnd: false,
        activeSpeechSamples: 0,
      };
    }
    const { isSpeaking, mode, pttPressed, muted = false } = input;
    if (muted) {
      this.inSpeech = false;
      this.silenceHops = 0;
      this.bargeInVoiceHops = 0;
      this.bargeInQualHops = 0;
      this.continuousVoiceHops = 0;
      this.pttHoldHops = 0;
      this.utteranceChunks = [];
      this.utteranceSamples = 0;
      this.totalUtteranceSamples = 0;
      this.hasVoicedSinceClause = false;
      this.emittedClauseInUtterance = false;
      this.pttWasPressed = false;
      this.lastLevel = 0;
      this.preVad.externalSpeechHold = false;
      this.preVad.resetSpeechState();
      return {
        level: 0,
        speechActive: false,
        bargeIn: false,
        clause: null,
        utterance: null,
        turnEnd: false,
        activeSpeechSamples: 0,
      };
    }

    const requestedSr = input.sampleRate ?? TARGET_SAMPLE_RATE;
    if (!Number.isFinite(requestedSr) || requestedSr < 8000 || requestedSr > 192000) {
      return {
        level: this.lastLevel,
        speechActive: this.inSpeech,
        bargeIn: false,
        clause: null,
        utterance: null,
        turnEnd: false,
        activeSpeechSamples: 0,
      };
    }

    const preVad = this.preVad;
    preVad.setHardwareSampleRate(requestedSr);

    if (mode === 'ptt') {
      this.continuousVoiceHops = 0;
      if (pttPressed && !this.pttWasPressed) {
        this.pttWasPressed = true;
        this.inSpeech = true;
        this.pttHoldHops = 0;
        this.silenceHops = 0;
        this.hasVoicedSinceClause = false;
        this.emittedClauseInUtterance = false;
        preVad.externalSpeechHold = true;
        this.utteranceChunks = [];
        this.utteranceSamples = 0;
        this.totalUtteranceSamples = 0;
        const preTail = preVad.flushPartialHop16k();
        if (preTail.length > 0) this.pushPreRoll(preTail);
        const pre = this.readPreRoll();
        if (pre.length > 0) {
          this.utteranceChunks.push(pre);
          this.utteranceSamples += pre.length;
          this.totalUtteranceSamples += pre.length;
        }
        this.preRollLen = 0;
        this.preRollPos = 0;
      }

      if (!pttPressed && this.pttWasPressed) {
        this.pttWasPressed = false;
        const tail = preVad.flushPartialHop16k();
        if (
          tail.length > 0 &&
          this.totalUtteranceSamples < MAX_UTTERANCE_SAMPLES &&
          (!this.emittedClauseInUtterance || this.hasVoicedSinceClause)
        ) {
          this.utteranceChunks.push(tail);
          this.utteranceSamples += tail.length;
          this.totalUtteranceSamples += tail.length;
        }
        const utterance = this.flushUtterance(true);
        preVad.processAudioBlock(pcm, isSpeaking, (hop16k) => {
          this.lastLevel = this.computeLevel(hop16k);
          this.pushPreRoll(hop16k);
        });
        return {
          level: this.lastLevel,
          speechActive: false,
          bargeIn: false,
          clause: null,
          utterance,
          turnEnd: true,
          activeSpeechSamples: 0,
        };
      }

      let emittedClause: Float32Array | null = null;
      preVad.processAudioBlock(pcm, isSpeaking, (hop16k, _triggered, voiceActive) => {
        this.lastLevel = this.computeLevel(hop16k);
        if (pttPressed) {
          this.pttHoldHops += 1;
          if (voiceActive) {
            if (!this.hasVoicedSinceClause && this.emittedClauseInUtterance) {
              const pre = this.readPreRoll();
              if (pre.length > 0) {
                this.utteranceChunks.push(pre);
                this.utteranceSamples += pre.length;
                this.totalUtteranceSamples += pre.length;
              }
              this.preRollLen = 0;
              this.preRollPos = 0;
            }
            this.hasVoicedSinceClause = true;
            this.silenceHops = 0;
          } else {
            this.silenceHops += 1;
          }
          if (this.totalUtteranceSamples < MAX_UTTERANCE_SAMPLES) {
            if (!this.emittedClauseInUtterance || this.hasVoicedSinceClause) {
              this.utteranceChunks.push(new Float32Array(hop16k));
              this.utteranceSamples += hop16k.length;
              this.totalUtteranceSamples += hop16k.length;
            } else {
              this.pushPreRoll(hop16k);
            }
          }
          if (
            this.silenceHops === this.clauseSilenceHops &&
            this.hasVoicedSinceClause &&
            this.utteranceSamples >= MIN_UTTERANCE_SAMPLES
          ) {
            const drained = this.drainClause();
            if (drained) {
              emittedClause = emittedClause ? concatFloat32([emittedClause, drained]) : drained;
            }
          }
        } else {
          this.pttHoldHops = 0;
          this.pushPreRoll(hop16k);
        }
      });

      return {
        level: this.lastLevel,
        speechActive: pttPressed,
        bargeIn: pttPressed && isSpeaking,
        clause: emittedClause,
        utterance: null,
        turnEnd: false,
        activeSpeechSamples: pttPressed ? this.pttHoldHops * HOP_SAMPLES : 0,
      };
    }

    // Hands-free VAD mode
    this.pttWasPressed = false;
    this.pttHoldHops = 0;
    let bargeIn = false;
    let emittedClause: Float32Array | null = null;
    let committed: Float32Array | null = null;
    let turnEnd = false;
    let peakActiveHops = 0;

    preVad.processAudioBlock(pcm, isSpeaking, (hop16k, triggered, voiceActive, qualifying) => {
      this.lastLevel = this.computeLevel(hop16k);

      if (voiceActive) {
        this.continuousVoiceHops += 1;
      } else {
        this.continuousVoiceHops = 0;
      }

      if (!isSpeaking) {
        this.bargeInVoiceHops = 0;
        this.bargeInQualHops = 0;
      } else {
        this.bargeInVoiceHops = voiceActive ? Math.min(4, this.bargeInVoiceHops + 1) : 0;
        this.bargeInQualHops = qualifying ? Math.min(4, this.bargeInQualHops + 1) : Math.max(0, this.bargeInQualHops - 2);
      }
      const bargeConfirmed =
        isSpeaking &&
        qualifying &&
        (this.bargeInQualHops >= BARGE_IN_QUAL_HOPS || this.bargeInVoiceHops >= BARGE_IN_VOICED_HOPS);

      if (!this.inSpeech) {
        this.pushPreRoll(hop16k);
        if (triggered || bargeConfirmed) {
          this.inSpeech = true;
          preVad.externalSpeechHold = true;
          this.silenceHops = 0;
          this.utteranceChunks = [];
          this.utteranceSamples = 0;
          this.totalUtteranceSamples = 0;
          this.hasVoicedSinceClause = true;
          this.emittedClauseInUtterance = false;
          const pre = this.readPreRoll();
          if (pre.length > 0) {
            this.utteranceChunks.push(pre);
            this.utteranceSamples += pre.length;
            this.totalUtteranceSamples += pre.length;
          }
          this.preRollLen = 0;
          this.preRollPos = 0;
          if (this.continuousVoiceHops > peakActiveHops) {
            peakActiveHops = this.continuousVoiceHops;
          }
          if (bargeConfirmed) {
            bargeIn = true;
          }
        }
        return;
      }

      const hopLen = hop16k.length || HOP_SAMPLES;
      if (this.continuousVoiceHops > peakActiveHops) {
        peakActiveHops = this.continuousVoiceHops;
      }
      if (bargeConfirmed) {
        bargeIn = true;
      }

      if (voiceActive) {
        if (!this.hasVoicedSinceClause) {
          const pre = this.readPreRoll();
          if (pre.length > 0) {
            this.utteranceChunks.push(pre);
            this.utteranceSamples += pre.length;
            this.totalUtteranceSamples += pre.length;
          }
          this.preRollLen = 0;
          this.preRollPos = 0;
          this.hasVoicedSinceClause = true;
        }
        this.silenceHops = 0;
        this.utteranceChunks.push(new Float32Array(hop16k));
        this.utteranceSamples += hopLen;
        this.totalUtteranceSamples += hopLen;
      } else {
        this.silenceHops += 1;
        if (this.hasVoicedSinceClause) {
          this.utteranceChunks.push(new Float32Array(hop16k));
          this.utteranceSamples += hopLen;
          this.totalUtteranceSamples += hopLen;
        } else {
          this.pushPreRoll(hop16k);
        }
      }

      if (
        this.silenceHops === this.clauseSilenceHops &&
        this.hasVoicedSinceClause &&
        this.utteranceSamples >= MIN_UTTERANCE_SAMPLES
      ) {
        const drained = this.drainClause();
        if (drained) {
          emittedClause = emittedClause ? concatFloat32([emittedClause, drained]) : drained;
        }
      }

      if (this.silenceHops >= this.commitSilenceHops || this.totalUtteranceSamples >= MAX_UTTERANCE_SAMPLES) {
        const utterance = this.flushUtterance(true);
        turnEnd = true;
        if (utterance) {
          committed = utterance;
        }
        peakActiveHops = 0;
      }
    });

    return {
      level: this.lastLevel,
      speechActive: this.inSpeech,
      bargeIn,
      clause: emittedClause,
      utterance: committed,
      turnEnd,
      activeSpeechSamples: this.inSpeech ? peakActiveHops * HOP_SAMPLES : 0,
    };
  }
}
