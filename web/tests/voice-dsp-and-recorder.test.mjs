// @vitest-environment happy-dom
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import {
  VoiceDspProcessor,
  encodeWav16kMonoBytes,
  resampleTo16kHz,
} from '../src/lib/voiceDsp';
import {
  buildDictationContext,
  localeToIso639,
} from '../src/lib/dictationContext';
import {
  canProbeDesktopNativeSpeech,
  parseNdjsonStream,
  probeDesktopSpeechStatus,
  resetDesktopSpeechStatusCache,
} from '../src/lib/desktopSpeech';
import { startAudioRecorder } from '../src/lib/audioRecorder';

function rmsOf(buf) {
  let sum = 0;
  for (let i = 0; i < buf.length; i++) sum += buf[i] * buf[i];
  return Math.sqrt(sum / Math.max(1, buf.length));
}

function sineWave(freqHz, sampleRate, samples, amp) {
  const out = new Float32Array(samples);
  for (let i = 0; i < samples; i++) {
    out[i] = amp * Math.sin((2 * Math.PI * freqHz * i) / sampleRate);
  }
  return out;
}

beforeEach(() => {
  resetDesktopSpeechStatusCache();
  document.head.innerHTML = '';
});

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

test('VoiceDspProcessor attenuates 30 Hz rumble, expands noise floor, boosts quiet speech cleanly, and soft-limits peaks', () => {
  const sr = 16000;
  const dsp = new VoiceDspProcessor(sr);

  // Stage 1: 80 Hz HPF strongly rejects 30 Hz desk rumble while preserving 1 kHz voice band.
  let rumbleOutRms = 0;
  for (let i = 0; i < 6; i++) {
    const res = dsp.process(sineWave(30, sr, 1600, 0.2));
    rumbleOutRms = rmsOf(res.output);
  }
  const dspVoice = new VoiceDspProcessor(sr);
  let voiceOutRms = 0;
  for (let i = 0; i < 6; i++) {
    const res = dspVoice.process(sineWave(1000, sr, 1600, 0.2));
    voiceOutRms = rmsOf(res.output);
  }
  expect(rumbleOutRms).toBeLessThan(voiceOutRms * 0.25);

  // Stage 2: Downward expander attenuates steady low-level noise below threshold.
  const dspNoise = new VoiceDspProcessor(sr);
  let expGain = 1;
  for (let i = 0; i < 20; i++) {
    const res = dspNoise.process(sineWave(600, sr, 800, 0.002));
    expGain = res.expanderGain;
  }
  expect(expGain).toBeLessThan(0.8);

  // Stage 3: Boost-only AGC raises quiet speech (~-34 dBFS) with bounded slew <= 6 dB/s and soft-limits peaks <= 1.0.
  const dspAgc = new VoiceDspProcessor(sr);
  // Seed quiet background noise floor first.
  for (let i = 0; i < 15; i++) {
    dspAgc.process(sineWave(500, sr, 800, 0.0005));
  }
  let gainDb = 0;
  for (let i = 0; i < 20; i++) {
    const res = dspAgc.process(sineWave(900, sr, 800, 0.02));
    gainDb = res.gainDb;
  }
  expect(gainDb).toBeGreaterThan(2);
  expect(gainDb).toBeLessThanOrEqual(24);

  // Soft limiter guarantees no sample exceeds [-1, 1] even under huge spikes.
  const loud = dspAgc.process(sineWave(900, sr, 800, 3.0));
  let peak = 0;
  for (let i = 0; i < loud.output.length; i++) {
    peak = Math.max(peak, Math.abs(loud.output[i]));
  }
  expect(peak).toBeLessThanOrEqual(1.0);
});

test('resampleTo16kHz and encodeWav16kMonoBytes produce valid 16 kHz 16-bit mono RIFF/WAVE bytes', () => {
  const input48k = sineWave(440, 48000, 4800, 0.5); // 100 ms @ 48 kHz
  const resampled = resampleTo16kHz(input48k, 48000);
  expect(resampled.length).toBe(1600);

  const wav = encodeWav16kMonoBytes(resampled);
  expect(wav.byteLength).toBe(44 + 1600 * 2);
  const view = new DataView(wav.buffer, wav.byteOffset, wav.byteLength);
  const ascii = (off, len) => String.fromCharCode(...wav.slice(off, off + len));
  expect(ascii(0, 4)).toBe('RIFF');
  expect(ascii(8, 4)).toBe('WAVE');
  expect(ascii(12, 4)).toBe('fmt ');
  expect(view.getUint16(20, true)).toBe(1); // PCM
  expect(view.getUint16(22, true)).toBe(1); // mono
  expect(view.getUint32(24, true)).toBe(16000); // sampleRate
  expect(view.getUint16(34, true)).toBe(16); // bitsPerSample
  expect(ascii(36, 4)).toBe('data');
  expect(view.getUint32(40, true)).toBe(3200);
});

test('buildDictationContext deduplicates core, custom, project, branch, and changed path basenames within bounds', () => {
  const extraTerms = Array.from({ length: 80 }, (_, i) => `CustomTerm_${i}`).join(', ');
  const res = buildDictationContext({
    customVocabulary: `hebi8-Orbit, VoiceManager，${extraTerms}`,
    project: {
      projectId: 'p1',
      displayName: 'TidalAtlas',
      defaultBranch: 'master',
      parts: [
        {
          partId: 'part1',
          projectId: 'p1',
          name: 'backend',
          kind: 'git',
          sortOrder: 0,
          locations: [
            {
              locationId: 'loc1',
              partId: 'part1',
              machineId: 'hub-node',
              absPath: '/home/orbit/Projects/TidalAtlas',
              isDefault: true,
              isolation: 'worktree',
              runtime: { exists: true, isGit: true, branch: 'feat/voice-cleanroom' },
              createdAt: 0,
              updatedAt: 0,
            },
          ],
        },
      ],
    },
    changedPaths: ['internal/speech/speech_darwin.go', 'web/src/lib/voiceDictation.ts'],
  });

  expect(res.terms.length).toBeLessThanOrEqual(60);
  expect(res.prompt.length).toBeLessThanOrEqual(600);
  expect(res.terms).toContain('hebi8-Orbit');
  expect(res.terms).toContain('VoiceManager');
  expect(res.terms.filter((t) => t.toLowerCase() === 'hebi8-orbit')).toHaveLength(1);
  expect(localeToIso639('zh-CN')).toBe('zh');
  expect(localeToIso639('ja-JP')).toBe('ja');
  expect(localeToIso639('en-US')).toBe('en');
});

test('desktopSpeech never probes /api/local-speech/status on plain 127.0.0.1 browser without desktop gateway meta', async () => {
  // Even on 127.0.0.1, a regular browser tab has no desktop loopback meta tag.
  const fetchSpy = vi.fn();
  expect(canProbeDesktopNativeSpeech()).toBe(false);
  const status = await probeDesktopSpeechStatus(fetchSpy);
  expect(status).toEqual({ available: false });
  expect(fetchSpy).not.toHaveBeenCalled();

  // Adding desktop loopback gateway meta enables probing.
  const meta = document.createElement('meta');
  meta.setAttribute('name', 'orbit-desktop-loopback');
  meta.setAttribute('content', '1');
  document.head.appendChild(meta);

  expect(canProbeDesktopNativeSpeech()).toBe(true);
  fetchSpy.mockResolvedValueOnce({
    ok: true,
    json: async () => ({
      available: true,
      engine: 'apple_native',
      supportsContextualStrings: true,
      platform: 'darwin',
    }),
  });
  const desktopStatus = await probeDesktopSpeechStatus(fetchSpy);
  expect(fetchSpy).toHaveBeenCalledTimes(1);
  expect(desktopStatus).toEqual({
    available: true,
    engine: 'apple_native',
    supportsContextualStrings: true,
    platform: 'darwin',
  });
});

test('parseNdjsonStream decodes multi-frame and split UTF-8 chunks accurately', async () => {
  const payload = new TextEncoder().encode(
    '{"type":"listening","engine":"apple_native"}\n' +
      '{"type":"transcript","text":"你好世界","isFinal":false}\n' +
      '{"type":"transcript","text":"你好世界完成","isFinal":true}\n' +
      '{"type":"ended"}\n',
  );
  // Split right inside a multi-byte Chinese UTF-8 character.
  const splitAt = payload.indexOf(0xe4) + 1;
  const chunks = [payload.slice(0, splitAt), payload.slice(splitAt)];
  let idx = 0;
  const reader = {
    read: async () => (idx < chunks.length ? { value: chunks[idx++], done: false } : { value: undefined, done: true }),
    releaseLock: vi.fn(),
  };

  const events = [];
  await parseNdjsonStream(reader, (ev) => events.push(ev));
  expect(events).toEqual([
    { type: 'listening', engine: 'apple_native' },
    { type: 'transcript', text: '你好世界', isFinal: false },
    { type: 'transcript', text: '你好世界完成', isFinal: true },
    { type: 'ended' },
  ]);
});

function createFakeAudioEnv() {
  const tracks = [];
  const contexts = [];
  const scriptProcessors = [];

  const getUserMedia = vi.fn(async (constraints) => {
    const track = { stop: vi.fn(), constraints };
    tracks.push(track);
    return {
      getTracks: () => [track],
    };
  });

  const createAudioContext = vi.fn(() => {
    const sp = {
      onaudioprocess: null,
      connect: vi.fn(),
      disconnect: vi.fn(),
    };
    scriptProcessors.push(sp);
    const ctx = {
      state: 'running',
      sampleRate: 16000,
      destination: {},
      resume: vi.fn(async () => {}),
      close: vi.fn(async () => {}),
      createMediaStreamSource: vi.fn(() => ({ connect: vi.fn(), disconnect: vi.fn() })),
      createGain: vi.fn(() => ({ gain: { value: 0 }, connect: vi.fn(), disconnect: vi.fn() })),
      createScriptProcessor: vi.fn(() => sp),
    };
    contexts.push(ctx);
    return ctx;
  });

  return { tracks, contexts, scriptProcessors, getUserMedia, createAudioContext };
}

test('startAudioRecorder 1.5s watchdog switches to bare mic + DSP on zero/silent frames', async () => {
  vi.useFakeTimers();
  const env = createFakeAudioEnv();
  const onBareFallback = vi.fn();
  const onLevel = vi.fn();

  const handle = await startAudioRecorder(
    { onBareFallback, onLevel },
    {
      watchdogMs: 1500,
      getUserMedia: env.getUserMedia,
      createAudioContext: env.createAudioContext,
    },
  );

  expect(env.getUserMedia).toHaveBeenCalledTimes(1);
  expect(env.getUserMedia.mock.calls[0][0]).toEqual({
    audio: {
      channelCount: 1,
      echoCancellation: true,
      noiseSuppression: true,
      autoGainControl: true,
    },
  });

  // Feed an all-zero frame (below 1e-6 threshold) to simulate frozen VoiceProcessingIO.
  env.scriptProcessors[0].onaudioprocess({
    inputBuffer: { getChannelData: () => new Float32Array(1024) },
  });

  await vi.advanceTimersByTimeAsync(1550);

  expect(env.getUserMedia).toHaveBeenCalledTimes(2);
  expect(env.getUserMedia.mock.calls[1][0]).toEqual({
    audio: {
      echoCancellation: false,
      noiseSuppression: false,
      autoGainControl: false,
    },
  });
  expect(env.tracks[0].stop).toHaveBeenCalledTimes(1);
  expect(onBareFallback).toHaveBeenCalledTimes(1);
  expect(handle.isUsedBareFallback()).toBe(true);

  // Feed real voice samples into the bare pipeline and stop cleanly.
  env.scriptProcessors[1].onaudioprocess({
    inputBuffer: { getChannelData: () => sineWave(800, 16000, 1024, 0.25) },
  });
  const clip = await handle.stop();
  expect(clip.usedBareFallback).toBe(true);
  expect(clip.sampleCount).toBe(1024);
  expect(clip.blob.type).toBe('audio/wav');
  expect(env.tracks[1].stop).toHaveBeenCalledTimes(1);
  expect(env.contexts[1].close).toHaveBeenCalledTimes(1);
});

test('startAudioRecorder stops acquired tracks and closes AudioContext when aborted during startup', async () => {
  const abortCtrl = new AbortController();
  const track = { stop: vi.fn() };
  let resolveResume;
  const ctxClose = vi.fn(async () => {});

  const startPromise = startAudioRecorder(
    {},
    {
      signal: abortCtrl.signal,
      getUserMedia: async () => ({ getTracks: () => [track] }),
      createAudioContext: () => ({
        state: 'suspended',
        sampleRate: 16000,
        destination: {},
        resume: () => new Promise((resolve) => { resolveResume = resolve; }),
        close: ctxClose,
        createMediaStreamSource: vi.fn(),
        createGain: vi.fn(),
        createScriptProcessor: vi.fn(),
      }),
    },
  );

  // Wait a microtask until resume() is pending, then abort startup.
  await Promise.resolve();
  await Promise.resolve();
  abortCtrl.abort();
  resolveResume?.();

  const handle = await startPromise;
  expect(track.stop).toHaveBeenCalledTimes(1);
  expect(ctxClose).toHaveBeenCalledTimes(1);
  handle.cancel();
});

test('startAudioRecorder stop() during watchdog reopen cancels reopen immediately without re-opening mic later', async () => {
  vi.useFakeTimers();
  const track1 = { stop: vi.fn() };
  const track2 = { stop: vi.fn() };
  let resolveSecondGum;
  let gumCalls = 0;

  const handle = await startAudioRecorder(
    {},
    {
      watchdogMs: 1500,
      getUserMedia: () => {
        gumCalls += 1;
        if (gumCalls === 1) return Promise.resolve({ getTracks: () => [track1] });
        return new Promise((resolve) => {
          resolveSecondGum = () => resolve({ getTracks: () => [track2] });
        });
      },
      createAudioContext: () => ({
        state: 'running',
        sampleRate: 16000,
        destination: {},
        resume: async () => {},
        close: async () => {},
        createMediaStreamSource: () => ({ connect: () => {}, disconnect: () => {} }),
        createGain: () => ({ gain: { value: 0 }, connect: () => {}, disconnect: () => {} }),
        createScriptProcessor: () => ({ onaudioprocess: null, connect: () => {}, disconnect: () => {} }),
      }),
    },
  );

  // Trigger watchdog -> bare mic getUserMedia is now pending.
  await vi.advanceTimersByTimeAsync(1550);
  expect(gumCalls).toBe(2);

  // Stop immediately while bare mic reopen is still pending.
  const stopPromise = handle.stop();
  resolveSecondGum();
  const clip = await stopPromise;
  expect(clip.sampleCount).toBe(0);
  expect(track1.stop).toHaveBeenCalledTimes(1);
  expect(track2.stop).toHaveBeenCalledTimes(1);
  // Advance well past another watchdog window: must NOT open a third stream.
  await vi.advanceTimersByTimeAsync(3000);
  expect(gumCalls).toBe(2);
});

import {
  PersonalPreVadProcessor,
  UNIVERSAL_PERSONAL_PRE_VAD_MODEL,
  validatePersonalPreVadModel,
} from '../src/lib/voice/personalPreVad';
import { VoiceVadEngine } from '../src/lib/voice/vadEngine';

function voicedWave(sampleRate, samples, amp, f0 = 180) {
  const out = new Float32Array(samples);
  for (let i = 0; i < samples; i++) {
    const t = i / sampleRate;
    const raw =
      0.5 * Math.sin(2 * Math.PI * f0 * t) +
      0.3 * Math.sin(2 * Math.PI * f0 * 3 * t) +
      0.15 * Math.sin(2 * Math.PI * f0 * 6 * t) +
      0.05 * Math.sin(2 * Math.PI * f0 * 10 * t);
    out[i] = raw;
  }
  let sqSum = 0;
  for (let i = 0; i < samples; i++) sqSum += out[i] * out[i];
  const rms = Math.sqrt(sqSum / Math.max(1, samples));
  const scale = rms > 1e-12 ? amp / rms : 0;
  for (let i = 0; i < samples; i++) out[i] *= scale;
  return out;
}

function dbToAmp(db) {
  return Math.pow(10, db / 20);
}

test('validatePersonalPreVadModel accepts universal 200B model and rejects invalid shapes or bounds', () => {
  expect(validatePersonalPreVadModel(UNIVERSAL_PERSONAL_PRE_VAD_MODEL)).not.toBeNull();
  expect(validatePersonalPreVadModel(null)).toBeNull();
  expect(validatePersonalPreVadModel({ ...UNIVERSAL_PERSONAL_PRE_VAD_MODEL, schema: 'bad' })).toBeNull();
  expect(validatePersonalPreVadModel({ ...UNIVERSAL_PERSONAL_PRE_VAD_MODEL, weight_bytes: 199 })).toBeNull();
  expect(validatePersonalPreVadModel({ ...UNIVERSAL_PERSONAL_PRE_VAD_MODEL, w21: [0, 1] })).toBeNull();
  expect(validatePersonalPreVadModel({ ...UNIVERSAL_PERSONAL_PRE_VAD_MODEL, thr_idle: 1.5 })).toBeNull();
  expect(validatePersonalPreVadModel({ ...UNIVERSAL_PERSONAL_PRE_VAD_MODEL, thr_tts: NaN })).toBeNull();
});

test('PersonalPreVadProcessor supports multi-rate 16k output count (16000 ± 1) and 5-block-size trigger parity', () => {
  for (const sr of [8000, 12000, 16000, 44100, 48000]) {
    const vad = new PersonalPreVadProcessor(UNIVERSAL_PERSONAL_PRE_VAD_MODEL, sr);
    const alt = new Float32Array(sr);
    for (let i = 0; i < sr; i++) alt[i] = (i & 1) === 0 ? 1.0 : -1.0;
    vad.processAudioBlock(alt, false);
    const out16k = vad.totalSamples16k + vad.hopFill;
    expect(Math.abs(out16k - 16000)).toBeLessThanOrEqual(1);
  }

  // Build 1.0 s @ 48 kHz: 0.4 s quiet + 0.6 s voiced speech
  const pcm48 = new Float32Array(48000);
  const quiet = voicedWave(48000, 19200, 0.0005);
  const voice = voicedWave(48000, 28800, 0.28);
  pcm48.set(quiet, 0);
  pcm48.set(voice, 19200);

  let refTrigs = null;
  for (const bsz of [43, 128, 256, 1024, 2048]) {
    const vad = new PersonalPreVadProcessor(UNIVERSAL_PERSONAL_PRE_VAD_MODEL, 48000);
    const trigs = [];
    for (let off = 0; off < pcm48.length; off += bsz) {
      vad.processAudioBlock(pcm48.subarray(off, off + bsz), false, (_hop, trig) => {
        if (trig) trigs.push(vad.totalSamples16k);
      });
    }
    expect(trigs.length).toBeGreaterThanOrEqual(1);
    if (refTrigs === null) refTrigs = trigs;
    else expect(trigs).toEqual(refTrigs);
  }
});

test('PersonalPreVadProcessor rejects 48kHz keyboard clicks, 100Hz rumble, and 12.8kHz aliased tone', () => {
  const sr = 48000;
  const vad = new PersonalPreVadProcessor(UNIVERSAL_PERSONAL_PRE_VAD_MODEL, sr);
  const sig = new Float32Array(sr * 2);
  // Seed quiet background first
  for (let i = 0; i < sr * 2; i++) sig[i] = 0.0004 * Math.sin(i * 0.13);
  // Keyboard click bursts every 200 ms + 100 Hz damped desk resonance + 12.8 kHz aliased burst
  for (let start = 14400; start < sig.length - 4800; start += 9600) {
    for (let k = 0; k < 2400; k++) {
      const t = k / sr;
      const click = k < 120 ? 0.85 * Math.exp(-k / 18) * ((k & 1) === 0 ? 1 : -1) : 0;
      const thump = 0.18 * Math.exp(-t / 0.025) * Math.sin(2 * Math.PI * 100 * t);
      const alias = 0.4 * Math.exp(-t / 0.03) * Math.sin(2 * Math.PI * 12800 * t);
      sig[start + k] += click + thump + alias;
    }
  }
  let triggered = false;
  for (let off = 0; off < sig.length; off += 128) {
    vad.processAudioBlock(sig.subarray(off, off + 128), true, (_hop, trig) => {
      if (trig) triggered = true;
    });
  }
  expect(triggered).toBe(false);
});

test('PersonalPreVadProcessor converges floor on stationary multi-tone and triggers on hard-clipped +15dB speech', () => {
  const sr = 48000;
  const vad = new PersonalPreVadProcessor(UNIVERSAL_PERSONAL_PRE_VAD_MODEL, sr);
  const freqs = [125, 625, 1250, 2500, 3750];
  const hum = new Float32Array(sr * 2);
  for (let i = 0; i < hum.length; i++) {
    const t = i / sr;
    let s = 0;
    for (const f of freqs) s += Math.sin(2 * Math.PI * f * t);
    hum[i] = 0.01 * (s / freqs.length);
  }
  let humTrig = false;
  for (let off = 0; off < hum.length; off += 128) {
    vad.processAudioBlock(hum.subarray(off, off + 128), false, (_hop, trig) => {
      if (trig) humTrig = true;
    });
  }
  expect(humTrig).toBe(false);

  // Hard-clipped +15 dB 340 Hz speech burst (pre-clip peak > 1.0)
  const clipVad = new PersonalPreVadProcessor(UNIVERSAL_PERSONAL_PRE_VAD_MODEL, sr);
  const clipBuf = new Float32Array(sr);
  for (let i = 0; i < 19200; i++) clipBuf[i] = 0.0004 * Math.sin(i * 0.21);
  for (let i = 19200; i < sr; i++) {
    const t = (i - 19200) / sr;
    const raw =
      (0.55 * Math.sin(2 * Math.PI * 340 * t) +
        0.3 * Math.sin(2 * Math.PI * 1020 * t) +
        0.15 * Math.sin(2 * Math.PI * 2040 * t)) * 5.6; // +15 dB
    clipBuf[i] = Math.max(-1, Math.min(1, raw));
  }
  let clipTrig = false;
  for (let off = 0; off < clipBuf.length; off += 128) {
    clipVad.processAudioBlock(clipBuf.subarray(off, off + 128), false, (_hop, trig) => {
      if (trig) clipTrig = true;
    });
  }
  expect(clipTrig).toBe(true);
});

test('PersonalPreVadProcessor ignores -35dBFS TTS bleed and barges in on simultaneous -25dBFS user speech', () => {
  const sr = 48000;
  const vad = new PersonalPreVadProcessor(UNIVERSAL_PERSONAL_PRE_VAD_MODEL, sr);
  const bleedAmp = dbToAmp(-35);
  const userAmp = dbToAmp(-25);

  const quiet = voicedWave(sr, sr / 2, 0.0004, 180);
  const bleedOnly = voicedWave(sr, sr, bleedAmp, 260);
  const userAndBleed = new Float32Array(sr);
  const user = voicedWave(sr, sr, 1.0, 165);
  let userSq = 0;
  for (let i = 0; i < sr; i++) {
    user[i] *= 0.65 + 0.35 * Math.sin(2 * Math.PI * 4 * (i / sr));
    userSq += user[i] * user[i];
  }
  const userScale = userAmp / Math.sqrt(userSq / sr);
  for (let i = 0; i < sr; i++) userAndBleed[i] = bleedOnly[i] + user[i] * userScale;

  for (let off = 0; off < quiet.length; off += 128) {
    vad.processAudioBlock(quiet.subarray(off, off + 128), false);
  }
  let bleedTrig = false;
  for (let off = 0; off < bleedOnly.length; off += 128) {
    vad.processAudioBlock(bleedOnly.subarray(off, off + 128), true, (_hop, trig) => {
      if (trig) bleedTrig = true;
    });
  }
  expect(bleedTrig).toBe(false);

  let userTrig = false;
  for (let off = 0; off < userAndBleed.length; off += 128) {
    vad.processAudioBlock(userAndBleed.subarray(off, off + 128), true, (_hop, trig) => {
      if (trig) userTrig = true;
    });
  }
  expect(userTrig).toBe(true);
});

test('VoiceVadEngine handles cold-start speech, same-rate TTS pause & blip rejection, partial-hop rate switch, and 3840-sample PTT pre-roll cap', () => {
  // 1) Cold-start immediate speech at t = 0 ms
  const coldVad = new VoiceVadEngine();
  const coldSpeech = voicedWave(48000, 48000 * 0.5, 0.25, 190);
  let coldActive = false;
  for (let off = 0; off < coldSpeech.length; off += 128) {
    if (coldVad.pushFrame({ samples: coldSpeech.subarray(off, off + 128), sampleRate: 48000, isSpeaking: false, mode: 'vad', pttPressed: false }).speechActive) {
      coldActive = true;
    }
  }
  expect(coldActive).toBe(true);

  // 2) Same-rate 48 kHz throughout: 400 ms quiet -> 200 ms speech (isSpeaking=false) ->
  //    immediate silence with isSpeaking=true (no false barge-in from overlapping FFT window) ->
  //    2-hop (<5-hop) blip with isSpeaking=true (still false) -> >=5-hop speech (bargeIn=true)
  const eng = new VoiceVadEngine();
  const pre48 = new Float32Array(48000 * 0.4);
  for (let i = 0; i < pre48.length; i++) pre48[i] = 0.0003 * Math.sin(i * 0.17);
  for (let off = 0; off < pre48.length; off += 128) {
    eng.pushFrame({ samples: pre48.subarray(off, off + 128), sampleRate: 48000, isSpeaking: false, mode: 'vad', pttPressed: false });
  }
  const seg1 = voicedWave(48000, 9600, 0.3, 190);
  for (let off = 0; off < seg1.length; off += 128) {
    eng.pushFrame({ samples: seg1.subarray(off, off + 128), sampleRate: 48000, isSpeaking: false, mode: 'vad', pttPressed: false });
  }
  expect(eng.isCapturing()).toBe(true);

  const pause48 = new Float32Array(Math.round(48000 * 0.32));
  for (let off = 0; off < pause48.length; off += 128) {
    const r = eng.pushFrame({ samples: pause48.subarray(off, off + 128), sampleRate: 48000, isSpeaking: true, mode: 'vad', pttPressed: false });
    expect(r.bargeIn).toBe(false);
  }
  const blip48 = voicedWave(48000, 768, 0.3, 190); // 16 ms @ 48 kHz (2 hops)
  for (let off = 0; off < blip48.length; off += 128) {
    expect(eng.pushFrame({ samples: blip48.subarray(off, off + 128), sampleRate: 48000, isSpeaking: true, mode: 'vad', pttPressed: false }).bargeIn).toBe(false);
  }
  const seg2 = voicedWave(48000, 9600, 0.3, 190);
  let reBarged = false;
  for (let off = 0; off < seg2.length; off += 128) {
    if (eng.pushFrame({ samples: seg2.subarray(off, off + 128), sampleRate: 48000, isSpeaking: true, mode: 'vad', pttPressed: false }).bargeIn) {
      reBarged = true;
    }
  }
  expect(reBarged).toBe(true);

  // 3) 48 kHz PTT mode preserves partial hops across 48 kHz -> 44.1 kHz switch:
  //    59 pressed 128-sample blocks @ 48 kHz + 1 pressed 128-sample block @ 44.1 kHz -> >= 2560
  const pttSwitch = new VoiceVadEngine();
  const blk48 = voicedWave(48000, 128, 0.25, 200);
  for (let i = 0; i < 59; i++) {
    pttSwitch.pushFrame({ samples: blk48, sampleRate: 48000, isSpeaking: false, mode: 'ptt', pttPressed: true });
  }
  const blk44 = voicedWave(44100, 128, 0.25, 200);
  pttSwitch.pushFrame({ samples: blk44, sampleRate: 44100, isSpeaking: false, mode: 'ptt', pttPressed: true });
  const switched = pttSwitch.pushFrame({ samples: blk44, sampleRate: 44100, isSpeaking: false, mode: 'ptt', pttPressed: false }).utterance;
  expect(switched).not.toBeNull();
  expect(switched.length).toBeGreaterThanOrEqual(2560);

  // 4) Full pre-roll ring + partial-hop tail @ 48 kHz before PTT press caps pre-roll at 3,840 samples
  const pttCap = new VoiceVadEngine();
  const warm48 = voicedWave(48000, 19200, 0.0004, 180);
  for (let off = 0; off < warm48.length; off += 128) {
    pttCap.pushFrame({ samples: warm48.subarray(off, off + 128), sampleRate: 48000, isSpeaking: false, mode: 'ptt', pttPressed: false });
  }
  pttCap.pushFrame({ samples: blk48, sampleRate: 48000, isSpeaking: false, mode: 'ptt', pttPressed: false });
  pttCap.pushFrame({ samples: blk48, sampleRate: 48000, isSpeaking: false, mode: 'ptt', pttPressed: true });
  const capOut = pttCap.pushFrame({ samples: blk48, sampleRate: 48000, isSpeaking: false, mode: 'ptt', pttPressed: false }).utterance;
  expect(capOut).not.toBeNull();
  expect(capOut.length).toBeLessThanOrEqual(3840 + 44);

  // 5) Pre-TTS pending onsetCnt (< 5 hops, !inSpeech) does not falsely barge in on silent playback across rate switch
  const subOnset = new VoiceVadEngine();
  for (let off = 0; off < pre48.length; off += 128) {
    subOnset.pushFrame({ samples: pre48.subarray(off, off + 128), sampleRate: 48000, isSpeaking: false, mode: 'vad', pttPressed: false });
  }
  const short56ms = voicedWave(48000, Math.round(48000 * 0.056), 0.3, 190);
  for (let off = 0; off < short56ms.length; off += 128) {
    subOnset.pushFrame({ samples: short56ms.subarray(off, off + 128), sampleRate: 48000, isSpeaking: false, mode: 'vad', pttPressed: false });
  }
  expect(subOnset.isCapturing()).toBe(false);
  const silent44 = new Float32Array(128);
  for (let i = 0; i < 4; i++) {
    expect(subOnset.pushFrame({ samples: silent44, sampleRate: 44100, isSpeaking: true, mode: 'vad', pttPressed: false }).bargeIn).toBe(false);
  }
  const barge44 = voicedWave(44100, Math.round(44100 * 0.12), 0.3, 190);
  let subOnsetBarged = false;
  for (let off = 0; off < barge44.length; off += 128) {
    if (subOnset.pushFrame({ samples: barge44.subarray(off, off + 128), sampleRate: 44100, isSpeaking: true, mode: 'vad', pttPressed: false }).bargeIn) {
      subOnsetBarged = true;
    }
  }
  expect(subOnsetBarged).toBe(true);
});
