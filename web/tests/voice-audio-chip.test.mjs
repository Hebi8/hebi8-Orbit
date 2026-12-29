// @vitest-environment happy-dom
globalThis.IS_REACT_ACT_ENVIRONMENT = true;
import { act, createElement as h } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { PromptAttachmentList } from '../src/components/MediaAttachments';
import { api } from '../src/lib/api';
import { useWorkbenchStore as store } from '../src/store/useWorkbenchStore';
import { forbidNetwork } from './support/noNetwork.mjs';

forbidNetwork();

class FakeAudio {
  constructor(src) {
    this.src = src;
    this.paused = true;
    this.playCalls = 0;
    this.pauseCalls = 0;
    this.listeners = new Map();
    FakeAudio.instances.push(this);
  }

  addEventListener(type, fn) {
    let set = this.listeners.get(type);
    if (!set) {
      set = new Set();
      this.listeners.set(type, set);
    }
    set.add(fn);
  }

  removeEventListener(type, fn) {
    this.listeners.get(type)?.delete(fn);
  }

  emit(type) {
    for (const fn of [...(this.listeners.get(type) ?? [])]) {
      fn(new Event(type));
    }
  }

  play() {
    this.playCalls += 1;
    this.paused = false;
    return Promise.resolve();
  }

  pause() {
    this.pauseCalls += 1;
    this.paused = true;
  }
}
FakeAudio.instances = [];

const liveApi = { ...api };
const originalAudio = globalThis.Audio;
const originalUrl = window.location.href;

let host;
let root;
let qc;
let createdUrls;
let revokedUrls;
let urlSeq;

const flush = async (ms = 20) => {
  await act(async () => {
    await new Promise((r) => setTimeout(r, ms));
  });
};

const renderAttachments = async (attachments) => {
  await act(async () => {
    root.render(
      h(QueryClientProvider, { client: qc }, h(PromptAttachmentList, { attachments })),
    );
  });
  await flush(10);
};

beforeEach(() => {
  FakeAudio.instances = [];
  globalThis.Audio = FakeAudio;
  createdUrls = [];
  revokedUrls = [];
  urlSeq = 0;
  vi.spyOn(URL, 'createObjectURL').mockImplementation((blob) => {
    urlSeq += 1;
    const url = `blob:audio-${urlSeq}:${blob.type}`;
    createdUrls.push({ url, type: blob.type, size: blob.size });
    return url;
  });
  vi.spyOn(URL, 'revokeObjectURL').mockImplementation((url) => {
    revokedUrls.push(url);
  });

  host = document.createElement('div');
  document.body.appendChild(host);
  root = createRoot(host);
  qc = new QueryClient({ defaultOptions: { queries: { retry: false, networkMode: 'always' } } });
  store.setState({ toast: null });
  window.history.replaceState({}, '', '/');
});

afterEach(async () => {
  await act(async () => {
    root.unmount();
  });
  qc.clear();
  host.remove();
  Object.assign(api, liveApi);
  globalThis.Audio = originalAudio;
  window.history.replaceState({}, '', originalUrl);
  vi.restoreAllMocks();
});

describe('PromptAttachmentList playable audio self-replay chip', () => {
  it('renders a replay chip with friendly voice label and adjacent download button for audio attachments', async () => {
    const attachments = [
      { sha256: 'a'.repeat(64), name: 'voice-20261229.wav', mimeType: 'audio/wav', sizeBytes: 24576 },
      { sha256: 'b'.repeat(64), name: 'lesson-clip.mp3', mimeType: 'audio/mpeg', sizeBytes: 4096 },
      { sha256: 'c'.repeat(64), name: 'notes.pdf', mimeType: 'application/pdf', sizeBytes: 1024 },
    ];
    const downloadSpy = vi.spyOn(api, 'downloadBlob').mockResolvedValue();

    await renderAttachments(attachments);

    const audioChips = host.querySelectorAll('[data-audio-attachment="true"]');
    expect(audioChips).toHaveLength(2);

    const replayButtons = host.querySelectorAll('[data-testid="prompt-audio-replay"]');
    expect(replayButtons).toHaveLength(2);
    expect(replayButtons[0].getAttribute('aria-label')).toBe('回放原声 voice-20261229.wav');
    expect(replayButtons[0].getAttribute('aria-pressed')).toBe('false');
    expect(replayButtons[0].textContent).toContain('原声回放');
    expect(replayButtons[0].textContent).toContain('24.0 KB');

    expect(replayButtons[1].getAttribute('aria-label')).toBe('回放原声 lesson-clip.mp3');
    expect(replayButtons[1].textContent).toContain('lesson-clip.mp3');

    const downloadBtn = audioChips[0].querySelector('[aria-label="下载 voice-20261229.wav"]');
    expect(downloadBtn).not.toBeNull();
    await act(async () => {
      downloadBtn.click();
    });
    expect(downloadSpy).toHaveBeenCalledWith('a'.repeat(64), 'voice-20261229.wav');

    // Non-audio attachment keeps the standard download file button.
    expect(host.querySelectorAll('.prompt-media-file')).toHaveLength(3);
  });

  it('plays fetched audio blob, toggles pause on second click, reuses React Query cache, and resets on ended', async () => {
    const sha = '1'.repeat(64);
    const wavBytes = new Uint8Array([82, 73, 70, 70, 36, 0, 0, 0, 87, 65, 86, 69]);
    const fetchSpy = vi
      .spyOn(api, 'fetchBlob')
      .mockResolvedValue(new Blob([wavBytes], { type: 'application/octet-stream' }));

    await renderAttachments([
      { sha256: sha, name: 'utterance-1.wav', mimeType: 'audio/x-wav', sizeBytes: wavBytes.length },
    ]);

    const replayBtn = host.querySelector('[data-testid="prompt-audio-replay"]');
    expect(fetchSpy).not.toHaveBeenCalled();

    // First click fetches blob, slices to canonical audio/wav, and plays.
    await act(async () => {
      replayBtn.click();
    });
    await flush();

    expect(fetchSpy).toHaveBeenCalledTimes(1);
    expect(fetchSpy).toHaveBeenCalledWith(sha);
    expect(createdUrls).toHaveLength(1);
    expect(createdUrls[0].type).toBe('audio/wav');
    expect(FakeAudio.instances).toHaveLength(1);
    expect(FakeAudio.instances[0].playCalls).toBe(1);
    expect(replayBtn.getAttribute('aria-pressed')).toBe('true');
    expect(replayBtn.getAttribute('aria-label')).toBe('暂停回放 utterance-1.wav');

    // Clicking again pauses and revokes the ObjectURL.
    await act(async () => {
      replayBtn.click();
    });
    await flush(5);

    expect(FakeAudio.instances[0].pauseCalls).toBe(1);
    expect(revokedUrls).toEqual([createdUrls[0].url]);
    expect(replayBtn.getAttribute('aria-pressed')).toBe('false');
    expect(replayBtn.getAttribute('aria-label')).toBe('回放原声 utterance-1.wav');

    // Replaying hits the React Query ['blob-raw', sha] cache with zero extra network fetch.
    await act(async () => {
      replayBtn.click();
    });
    await flush(5);

    expect(fetchSpy).toHaveBeenCalledTimes(1);
    expect(FakeAudio.instances).toHaveLength(2);
    expect(replayBtn.getAttribute('aria-pressed')).toBe('true');

    // Natural ended event resets button state and revokes the ObjectURL cleanly.
    await act(async () => {
      FakeAudio.instances[1].emit('ended');
    });
    await flush(5);

    expect(replayBtn.getAttribute('aria-pressed')).toBe('false');
    expect(revokedUrls).toEqual([createdUrls[0].url, createdUrls[1].url]);
  });

  it('pauses the first audio chip when a second audio chip starts playing and cleans up on unmount', async () => {
    const sha1 = '2'.repeat(64);
    const sha2 = '3'.repeat(64);
    vi.spyOn(api, 'fetchBlob').mockImplementation(async (sha) => new Blob([sha], { type: 'audio/wav' }));

    await renderAttachments([
      { sha256: sha1, name: 'voice-first.wav', mimeType: 'audio/wav', sizeBytes: 128 },
      { sha256: sha2, name: 'voice-second.wav', mimeType: 'audio/wav', sizeBytes: 256 },
    ]);

    const [btn1, btn2] = host.querySelectorAll('[data-testid="prompt-audio-replay"]');

    await act(async () => {
      btn1.click();
    });
    await flush();
    expect(btn1.getAttribute('aria-pressed')).toBe('true');
    expect(btn2.getAttribute('aria-pressed')).toBe('false');

    await act(async () => {
      btn2.click();
    });
    await flush();
    expect(FakeAudio.instances).toHaveLength(2);
    expect(FakeAudio.instances[0].pauseCalls).toBe(1);
    expect(btn1.getAttribute('aria-pressed')).toBe('false');
    expect(btn2.getAttribute('aria-pressed')).toBe('true');
    expect(revokedUrls).toContain(createdUrls[0].url);

    // Unmounting stops active playback and revokes its ObjectURL.
    await act(async () => {
      root.unmount();
    });
    expect(FakeAudio.instances[1].pauseCalls).toBe(1);
    expect(revokedUrls).toContain(createdUrls[1].url);
    root = createRoot(host);
  });

  it('simulates a clean 600ms play-to-ended toggle in ?preview=1 mode when preview blob is missing', async () => {
    window.history.replaceState({}, '', '/?preview=1#/');
    vi.spyOn(api, 'fetchBlob').mockRejectedValue(new Error('预览文件不存在'));

    await renderAttachments([
      { sha256: '4'.repeat(64), name: 'voice-preview.wav', mimeType: 'audio/wav', sizeBytes: 512 },
    ]);

    const replayBtn = host.querySelector('[data-testid="prompt-audio-replay"]');
    await act(async () => {
      replayBtn.click();
    });
    await flush(25);

    expect(replayBtn.getAttribute('aria-pressed')).toBe('true');
    expect(store.getState().toast).toBeNull();

    await flush(650);
    expect(replayBtn.getAttribute('aria-pressed')).toBe('false');
    expect(store.getState().toast).toBeNull();
  });

  it('clears loading state without stealing playback when a slower fetch resolves after switching chips', async () => {
    const sha1 = '5'.repeat(64);
    const sha2 = '6'.repeat(64);
    let resolveFirst;
    vi.spyOn(api, 'fetchBlob').mockImplementation((sha) => {
      if (sha === sha1) {
        return new Promise((resolve) => {
          resolveFirst = resolve;
        });
      }
      return Promise.resolve(new Blob(['fast-wav'], { type: 'audio/wav' }));
    });

    await renderAttachments([
      { sha256: sha1, name: 'voice-slow.wav', mimeType: 'audio/wav', sizeBytes: 128 },
      { sha256: sha2, name: 'voice-fast.wav', mimeType: 'audio/wav', sizeBytes: 128 },
    ]);

    const [btn1, btn2] = host.querySelectorAll('[data-testid="prompt-audio-replay"]');

    await act(async () => {
      btn1.click();
    });
    expect(btn1.disabled).toBe(true);

    await act(async () => {
      btn2.click();
    });
    await flush();
    expect(btn2.getAttribute('aria-pressed')).toBe('true');
    expect(FakeAudio.instances).toHaveLength(1);

    await act(async () => {
      resolveFirst(new Blob(['slow-wav'], { type: 'audio/wav' }));
    });
    await flush();

    expect(btn1.disabled).toBe(false);
    expect(btn1.getAttribute('aria-pressed')).toBe('false');
    expect(btn2.getAttribute('aria-pressed')).toBe('true');
    expect(FakeAudio.instances).toHaveLength(1);
  });
});
