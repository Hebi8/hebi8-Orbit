import { concatFloat32 } from '../audioRecorder';
import { createVoiceDspProcessor, type VoiceDspProcessor } from '../voiceDsp';
import type { VoiceCallInputMode } from './speechText';

export const TARGET_SAMPLE_RATE = 16000;
const PRE_ROLL_MS = 240;
const VAD_ONSET_MS = 120;
const VAD_BARGE_IN_MS = 240;
const VAD_SILENCE_COMMIT_MS = 820;
const MAX_UTTERANCE_MS = 30_000;
export const MIN_UTTERANCE_SAMPLES = Math.round(TARGET_SAMPLE_RATE * 0.16);
const PRE_ROLL_SAMPLES = Math.round((TARGET_SAMPLE_RATE * PRE_ROLL_MS) / 1000);
const MAX_UTTERANCE_SAMPLES = Math.round((TARGET_SAMPLE_RATE * MAX_UTTERANCE_MS) / 1000);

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
