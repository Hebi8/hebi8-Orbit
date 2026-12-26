import type { PromptAttachment } from '../generated/protocol';
import { api, errMsg } from './api';

export const MAX_PROMPT_ATTACHMENTS = 8;
export const MAX_PROMPT_ATTACHMENT_BYTES = 32 * 1024 * 1024; // 32 MiB

const SHA256_RE = /^[0-9a-f]{64}$/;

const EXT_TO_MIME: Record<string, string> = {
  png: 'image/png',
  jpg: 'image/jpeg',
  jpeg: 'image/jpeg',
  webp: 'image/webp',
  gif: 'image/gif',
  svg: 'image/svg+xml',
  avif: 'image/avif',
  bmp: 'image/bmp',
  pdf: 'application/pdf',
  mp3: 'audio/mpeg',
  wav: 'audio/wav',
  m4a: 'audio/mp4',
  ogg: 'audio/ogg',
  mp4: 'video/mp4',
  webm: 'video/webm',
  mov: 'video/quicktime',
  txt: 'text/plain',
  md: 'text/markdown',
  json: 'application/json',
  csv: 'text/csv',
  zip: 'application/zip',
};

const PREVIEWABLE_IMAGE_MIMES = new Set([
  'image/png',
  'image/jpeg',
  'image/webp',
  'image/gif',
  'image/svg+xml',
  'image/avif',
  'image/bmp',
]);

// Temporary pure-TypeScript FIPS 180-4 SHA-256 fallback retained for plain-HTTP IP origins
// (e.g. http://198.51.100.10:port) where Web Crypto (`crypto.subtle`) is unavailable.
// Safe to delete once all non-loopback Web access uses HTTPS domains exclusively.
const SHA256_K = new Uint32Array([
  0x428a2f98, 0x71374491, 0xb5c0fbcf, 0xe9b5dba5, 0x3956c25b, 0x59f111f1, 0x923f82a4, 0xab1c5ed5,
  0xd807aa98, 0x12835b01, 0x243185be, 0x550c7dc3, 0x72be5d74, 0x80deb1fe, 0x9bdc06a7, 0xc19bf174,
  0xe49b69c1, 0xefbe4786, 0x0fc19dc6, 0x240ca1cc, 0x2de92c6f, 0x4a7484aa, 0x5cb0a9dc, 0x76f988da,
  0x983e5152, 0xa831c66d, 0xb00327c8, 0xbf597fc7, 0xc6e00bf3, 0xd5a79147, 0x06ca6351, 0x14292967,
  0x27b70a85, 0x2e1b2138, 0x4d2c6dfc, 0x53380d13, 0x650a7354, 0x766a0abb, 0x81c2c92e, 0x92722c85,
  0xa2bfe8a1, 0xa81a664b, 0xc24b8b70, 0xc76c51a3, 0xd192e819, 0xd6990624, 0xf40e3585, 0x106aa070,
  0x19a4c116, 0x1e376c08, 0x2748774c, 0x34b0bcb5, 0x391c0cb3, 0x4ed8aa4a, 0x5b9cca4f, 0x682e6ff3,
  0x748f82ee, 0x78a5636f, 0x84c87814, 0x8cc70208, 0x90befffa, 0xa4506ceb, 0xbef9a3f7, 0xc67178f2,
]);

export function sha256FallbackHex(bytes: Uint8Array): string {
  const len = bytes.length;
  const bitLenHi = Math.floor((len * 8) / 0x100000000);
  const bitLenLo = (len * 8) >>> 0;
  const paddedLen = ((len + 9 + 63) >> 6) << 6;
  const buf = new Uint8Array(paddedLen);
  buf.set(bytes);
  buf[len] = 0x80;
  const view = new DataView(buf.buffer);
  view.setUint32(paddedLen - 8, bitLenHi, false);
  view.setUint32(paddedLen - 4, bitLenLo, false);

  let h0 = 0x6a09e667;
  let h1 = 0xbb67ae85;
  let h2 = 0x3c6ef372;
  let h3 = 0xa54ff53a;
  let h4 = 0x510e527f;
  let h5 = 0x9b05688c;
  let h6 = 0x1f83d9ab;
  let h7 = 0x5be0cd19;

  const w = new Uint32Array(64);
  for (let offset = 0; offset < paddedLen; offset += 64) {
    for (let i = 0; i < 16; i++) {
      w[i] = view.getUint32(offset + i * 4, false);
    }
    for (let i = 16; i < 64; i++) {
      const s0 = ((w[i - 15] >>> 7) | (w[i - 15] << 25)) ^ ((w[i - 15] >>> 18) | (w[i - 15] << 14)) ^ (w[i - 15] >>> 3);
      const s1 = ((w[i - 2] >>> 17) | (w[i - 2] << 15)) ^ ((w[i - 2] >>> 19) | (w[i - 2] << 13)) ^ (w[i - 2] >>> 10);
      w[i] = (w[i - 16] + s0 + w[i - 7] + s1) >>> 0;
    }

    let a = h0;
    let b = h1;
    let c = h2;
    let d = h3;
    let e = h4;
    let f = h5;
    let g = h6;
    let h = h7;

    for (let i = 0; i < 64; i++) {
      const S1 = ((e >>> 6) | (e << 26)) ^ ((e >>> 11) | (e << 21)) ^ ((e >>> 25) | (e << 7));
      const ch = (e & f) ^ (~e & g);
      const temp1 = (h + S1 + ch + SHA256_K[i] + w[i]) >>> 0;
      const S0 = ((a >>> 2) | (a << 30)) ^ ((a >>> 13) | (a << 19)) ^ ((a >>> 22) | (a << 10));
      const maj = (a & b) ^ (a & c) ^ (b & c);
      const temp2 = (S0 + maj) >>> 0;

      h = g;
      g = f;
      f = e;
      e = (d + temp1) >>> 0;
      d = c;
      c = b;
      b = a;
      a = (temp1 + temp2) >>> 0;
    }

    h0 = (h0 + a) >>> 0;
    h1 = (h1 + b) >>> 0;
    h2 = (h2 + c) >>> 0;
    h3 = (h3 + d) >>> 0;
    h4 = (h4 + e) >>> 0;
    h5 = (h5 + f) >>> 0;
    h6 = (h6 + g) >>> 0;
    h7 = (h7 + h) >>> 0;
  }

  return [h0, h1, h2, h3, h4, h5, h6, h7]
    .map((n) => n.toString(16).padStart(8, '0'))
    .join('');
}

export async function sha256Hex(blobOrBytes: Blob | Uint8Array): Promise<string> {
  const bytes = blobOrBytes instanceof Uint8Array
    ? blobOrBytes
    : new Uint8Array(await blobOrBytes.arrayBuffer());
  const subtle = globalThis.crypto?.subtle;
  if (subtle && typeof subtle.digest === 'function') {
    try {
      const copy = new Uint8Array(bytes.byteLength);
      copy.set(bytes);
      const digest = await subtle.digest('SHA-256', copy.buffer);
      return Array.from(new Uint8Array(digest), (b) => b.toString(16).padStart(2, '0')).join('');
    } catch {
      // Fall back to pure-TS implementation in restricted or non-secure contexts.
    }
  }
  return sha256FallbackHex(bytes);
}

export function sanitizeAttachmentName(raw: string): string {
  const normalized = (raw || '').replace(/\\/g, '/').replace(/[\u0000-\u001f\u007f]/g, '').trim();
  const base = normalized.split('/').pop()?.trim() || '';
  if (!base || base === '.' || base === '..') return 'attachment';
  return base.slice(0, 180);
}

export function normalizeAttachmentMime(mime: string, name?: string): string {
  const cleaned = (mime || '').split(';')[0]?.trim().toLowerCase() ?? '';
  if (cleaned === 'image/jpg') return 'image/jpeg';
  if (cleaned && cleaned.includes('/')) return cleaned;
  const ext = (name || '').split('.').pop()?.trim().toLowerCase() ?? '';
  if (ext && EXT_TO_MIME[ext]) return EXT_TO_MIME[ext];
  return 'application/octet-stream';
}

export function isImageAttachment(att: Pick<PromptAttachment, 'mimeType' | 'name'>): boolean {
  const mime = normalizeAttachmentMime(att.mimeType, att.name);
  return PREVIEWABLE_IMAGE_MIMES.has(mime);
}

export function formatAttachmentBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 0) return '';
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)} KB`;
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}

export function isValidPromptAttachment(value: unknown): value is PromptAttachment {
  if (!value || typeof value !== 'object') return false;
  const v = value as Record<string, unknown>;
  return (
    typeof v.sha256 === 'string' &&
    SHA256_RE.test(v.sha256.toLowerCase()) &&
    typeof v.name === 'string' &&
    typeof v.mimeType === 'string' &&
    typeof v.sizeBytes === 'number' &&
    Number.isFinite(v.sizeBytes) &&
    v.sizeBytes >= 0
  );
}

export function extractPromptAttachments(payload?: Record<string, unknown> | null): PromptAttachment[] {
  const raw = payload?.attachments;
  if (!Array.isArray(raw) || raw.length === 0) return [];
  const out: PromptAttachment[] = [];
  for (const item of raw) {
    if (!isValidPromptAttachment(item)) continue;
    out.push({
      sha256: item.sha256.toLowerCase(),
      name: sanitizeAttachmentName(item.name),
      mimeType: normalizeAttachmentMime(item.mimeType, item.name),
      sizeBytes: item.sizeBytes,
    });
  }
  return out;
}

export function extractTransferFiles(dt: DataTransfer | null | undefined): File[] {
  if (!dt) return [];
  if (dt.files && dt.files.length > 0) {
    return Array.from(dt.files);
  }
  const files: File[] = [];
  if (dt.items) {
    for (const item of Array.from(dt.items)) {
      if (item.kind === 'file') {
        const f = item.getAsFile();
        if (f) files.push(f);
      }
    }
  }
  return files;
}

export function defaultClipboardFileName(file: File): string {
  if (file.name && file.name.trim()) return sanitizeAttachmentName(file.name);
  const mime = normalizeAttachmentMime(file.type);
  const ext = mime.split('/')[1]?.replace('jpeg', 'jpg').replace('svg+xml', 'svg') || 'bin';
  return `pasted-media.${ext}`;
}

export async function uploadPromptFiles(
  files: readonly File[],
  existing: readonly PromptAttachment[],
): Promise<{ added: PromptAttachment[]; errors: string[] }> {
  const added: PromptAttachment[] = [];
  const errors: string[] = [];
  const seenShas = new Set(existing.map((a) => a.sha256.toLowerCase()));
  let remaining = MAX_PROMPT_ATTACHMENTS - existing.length;

  for (const file of files) {
    const name = defaultClipboardFileName(file);
    if (remaining <= 0) {
      errors.push(`单条消息最多附加 ${MAX_PROMPT_ATTACHMENTS} 个文件`);
      break;
    }
    if (file.size > MAX_PROMPT_ATTACHMENT_BYTES) {
      errors.push(`${name} 超过 32 MiB 大小限制`);
      continue;
    }
    try {
      const sha256 = await sha256Hex(file);
      if (seenShas.has(sha256)) {
        continue;
      }
      await api.uploadBlob(sha256, file);
      seenShas.add(sha256);
      added.push({
        sha256,
        name,
        mimeType: normalizeAttachmentMime(file.type, name),
        sizeBytes: file.size,
      });
      remaining -= 1;
    } catch (err) {
      errors.push(`${name} 上传失败：${errMsg(err)}`);
    }
  }
  return { added, errors };
}

/**
 * Deduplicates and merges newly uploaded attachments into the latest draft state while strictly
 * enforcing MAX_PROMPT_ATTACHMENTS even when multiple drop/paste batches resolve concurrently.
 */
export function mergePromptAttachments(
  current: readonly PromptAttachment[],
  added: readonly PromptAttachment[],
  max: number = MAX_PROMPT_ATTACHMENTS,
): { merged: PromptAttachment[]; overflowed: number } {
  const seen = new Set(current.map((a) => a.sha256.toLowerCase()));
  const merged = [...current];
  let overflowed = 0;
  for (const item of added) {
    const key = item.sha256.toLowerCase();
    if (seen.has(key)) continue;
    if (merged.length >= max) {
      overflowed += 1;
      continue;
    }
    seen.add(key);
    merged.push(item);
  }
  return { merged, overflowed };
}
