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
const VAD_SILENCE_COMMIT_MS = 540;
const SILENCE_COMMIT_HOPS = Math.ceil(VAD_SILENCE_COMMIT_MS / 8); // 68 hops = 544 ms
export const PREWARM_SPEECH_MS = 150;
export const PREWARM_SPEECH_SAMPLES = Math.round((TARGET_SAMPLE_RATE * PREWARM_SPEECH_MS) / 1000); // 2400 samples (19 hops = 2432 samples)
const MAX_UTTERANCE_MS = 30_000;
export const MIN_UTTERANCE_SAMPLES = Math.round(TARGET_SAMPLE_RATE * 0.16);
const PRE_ROLL_SAMPLES = Math.round((TARGET_SAMPLE_RATE * PRE_ROLL_MS) / 1000); // 3840 = 30 * 128
const MAX_UTTERANCE_SAMPLES = Math.round((TARGET_SAMPLE_RATE * MAX_UTTERANCE_MS) / 1000);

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
  utterance: Float32Array | null;
  activeSpeechSamples: number;
}

/**
 * Streaming local VAD + 240 ms pre-roll ring buffer + >=40 ms barge-in + ~544 ms silence endpointing.
 * Backed by zero-allocation multi-rate PersonalPreVadProcessor (orbit-personal-vad-v2, 200 Bytes).
 */
export class VoiceVadEngine {
  private readonly preVad: PersonalPreVadProcessor;
  private readonly preRoll = new Float32Array(PRE_ROLL_SAMPLES);
  private preRollLen = 0;
  private preRollPos = 0;

  private silenceHops = 0;
  private bargeInConfirmHops = 0;
  private continuousVoiceHops = 0;
  private pttHoldHops = 0;
  private lastLevel = 0;
  private inSpeech = false;
  private pttWasPressed = false;
  private utteranceChunks: Float32Array[] = [];
  private utteranceSamples = 0;

  constructor(model: PersonalPreVadModel = UNIVERSAL_PERSONAL_PRE_VAD_MODEL, initialSampleRate = TARGET_SAMPLE_RATE) {
    this.preVad = new PersonalPreVadProcessor(model, initialSampleRate);
  }

  reset(): void {
    this.preVad.reset();
    this.preRoll.fill(0);
    this.preRollLen = 0;
    this.preRollPos = 0;
    this.silenceHops = 0;
    this.bargeInConfirmHops = 0;
    this.continuousVoiceHops = 0;
    this.pttHoldHops = 0;
    this.lastLevel = 0;
    this.inSpeech = false;
    this.pttWasPressed = false;
    this.utteranceChunks = [];
    this.utteranceSamples = 0;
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

  private flushUtterance(): Float32Array | null {
    const merged = concatFloat32(this.utteranceChunks);
    this.utteranceChunks = [];
    this.utteranceSamples = 0;
    this.inSpeech = false;
    this.silenceHops = 0;
    this.bargeInConfirmHops = 0;
    this.continuousVoiceHops = 0;
    this.pttHoldHops = 0;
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
        utterance: null,
        activeSpeechSamples: 0,
      };
    }
    const { isSpeaking, mode, pttPressed, muted = false } = input;
    if (muted) {
      this.inSpeech = false;
      this.silenceHops = 0;
      this.bargeInConfirmHops = 0;
      this.continuousVoiceHops = 0;
      this.pttHoldHops = 0;
      this.utteranceChunks = [];
      this.utteranceSamples = 0;
      this.pttWasPressed = false;
      this.lastLevel = 0;
      this.preVad.externalSpeechHold = false;
      this.preVad.resetSpeechState();
      return { level: 0, speechActive: false, bargeIn: false, utterance: null, activeSpeechSamples: 0 };
    }

    const requestedSr = input.sampleRate ?? TARGET_SAMPLE_RATE;
    if (!Number.isFinite(requestedSr) || requestedSr < 8000 || requestedSr > 192000) {
      return {
        level: this.lastLevel,
        speechActive: this.inSpeech,
        bargeIn: false,
        utterance: null,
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
        preVad.externalSpeechHold = true;
        this.utteranceChunks = [];
        this.utteranceSamples = 0;
        const preTail = preVad.flushPartialHop16k();
        if (preTail.length > 0) this.pushPreRoll(preTail);
        const pre = this.readPreRoll();
        if (pre.length > 0) {
          this.utteranceChunks.push(pre);
          this.utteranceSamples += pre.length;
        }
        this.preRollLen = 0;
        this.preRollPos = 0;
      }

      if (!pttPressed && this.pttWasPressed) {
        this.pttWasPressed = false;
        const tail = preVad.flushPartialHop16k();
        if (tail.length > 0 && this.utteranceSamples < MAX_UTTERANCE_SAMPLES) {
          this.utteranceChunks.push(tail);
          this.utteranceSamples += tail.length;
        }
        const utterance = this.flushUtterance();
        preVad.processAudioBlock(pcm, isSpeaking, (hop16k) => {
          this.lastLevel = this.computeLevel(hop16k);
          this.pushPreRoll(hop16k);
        });
        return { level: this.lastLevel, speechActive: false, bargeIn: false, utterance, activeSpeechSamples: 0 };
      }

      preVad.processAudioBlock(pcm, isSpeaking, (hop16k) => {
        this.lastLevel = this.computeLevel(hop16k);
        if (pttPressed) {
          this.pttHoldHops += 1;
          if (this.utteranceSamples < MAX_UTTERANCE_SAMPLES) {
            this.utteranceChunks.push(new Float32Array(hop16k));
            this.utteranceSamples += hop16k.length;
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
        utterance: null,
        activeSpeechSamples: pttPressed ? this.pttHoldHops * HOP_SAMPLES : 0,
      };
    }

    // Hands-free VAD mode
    this.pttWasPressed = false;
    this.pttHoldHops = 0;
    let bargeIn = false;
    let committed: Float32Array | null = null;
    let peakActiveHops = 0;

    preVad.processAudioBlock(pcm, isSpeaking, (hop16k, triggered, voiceActive, qualifying) => {
      this.lastLevel = this.computeLevel(hop16k);

      if (voiceActive) {
        this.continuousVoiceHops += 1;
      } else {
        this.continuousVoiceHops = 0;
      }

      if (!isSpeaking) {
        this.bargeInConfirmHops = 0;
      } else if (qualifying) {
        this.bargeInConfirmHops = Math.min(5, this.bargeInConfirmHops + 1);
      } else {
        this.bargeInConfirmHops = Math.max(0, this.bargeInConfirmHops - 2);
      }

      if (!this.inSpeech) {
        this.pushPreRoll(hop16k);
        if (triggered) {
          this.inSpeech = true;
          preVad.externalSpeechHold = true;
          this.silenceHops = 0;
          this.utteranceChunks = [];
          this.utteranceSamples = 0;
          const pre = this.readPreRoll();
          if (pre.length > 0) {
            this.utteranceChunks.push(pre);
            this.utteranceSamples += pre.length;
          }
          this.preRollLen = 0;
          this.preRollPos = 0;
          if (this.continuousVoiceHops > peakActiveHops) {
            peakActiveHops = this.continuousVoiceHops;
          }
          if (isSpeaking && this.bargeInConfirmHops >= 5) {
            bargeIn = true;
          }
        }
        return;
      }

      this.utteranceChunks.push(new Float32Array(hop16k));
      this.utteranceSamples += hop16k.length || HOP_SAMPLES;
      if (this.continuousVoiceHops > peakActiveHops) {
        peakActiveHops = this.continuousVoiceHops;
      }
      if (isSpeaking && this.bargeInConfirmHops >= 5) {
        bargeIn = true;
      }
      if (voiceActive) {
        this.silenceHops = 0;
      } else {
        this.silenceHops += 1;
      }

      if (this.silenceHops >= SILENCE_COMMIT_HOPS || this.utteranceSamples >= MAX_UTTERANCE_SAMPLES) {
        const utterance = this.flushUtterance();
        if (utterance) {
          committed = utterance;
          peakActiveHops = 0;
        }
      }
    });

    return {
      level: this.lastLevel,
      speechActive: this.inSpeech,
      bargeIn,
      utterance: committed,
      activeSpeechSamples: this.inSpeech ? peakActiveHops * HOP_SAMPLES : 0,
    };
  }
}
