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
