const cacheName = 'orbit-blobs-v1';
const memory = new Map<string, Blob>();
const pending = new Map<string, Promise<Blob>>();

export function blobPath(sha256: string): string {
  return `/api/v1/blobs/${encodeURIComponent(sha256)}`;
}

async function fetchWithRetry(load: () => Promise<Blob>): Promise<Blob> {
  for (let attempt = 1; ; attempt++) {
    try {
      return await load();
    } catch (error) {
      // fetch rejects with TypeError on transport failure. Auth and missing files are final.
      const status = (error as { status?: number }).status;
      const transient = error instanceof TypeError || status === 408 || status === 429 || (status && status >= 500);
      if (!transient || attempt >= 3) throw error;
      await new Promise((resolve) => setTimeout(resolve, attempt * 350));
    }
  }
}

async function resolveBlob(sha256: string, load: () => Promise<Blob>): Promise<Blob> {
  const local = memory.get(sha256);
  if (local) return local;

  // Store only the digest path and bytes. Never persist request credentials or signed URLs.
  const path = blobPath(sha256);
  let cache: Cache | undefined;
  try {
    cache = await globalThis.caches?.open(cacheName);
    const hit = await cache?.match(path);
    if (hit) return await hit.blob();
  } catch {
    // Private WebViews may expose CacheStorage but deny access.
    cache = undefined;
  }
  const blob = await fetchWithRetry(load);
  if (cache) {
    try {
      await cache.put(path, new Response(blob));
      return blob;
    } catch {
      // A full cache must not discard a successful download.
    }
  }
  memory.set(sha256, blob);
  return blob;
}

/** Share one cache read and retry budget across inline media, documents and downloads. */
export function cachedBlob(sha256: string, load: () => Promise<Blob>): Promise<Blob> {
  const current = pending.get(sha256);
  if (current) return current;
  const request = resolveBlob(sha256, load).finally(() => pending.delete(sha256));
  pending.set(sha256, request);
  return request;
}

/** Seed an already-available Blob (e.g. just uploaded from the composer) into the local cache. */
export async function putCachedBlob(sha256: string, blob: Blob): Promise<void> {
  memory.set(sha256, blob);
  try {
    const cache = await globalThis.caches?.open(cacheName);
    await cache?.put(blobPath(sha256), new Response(blob));
  } catch {
    // Ignore CacheStorage quota or private WebView restrictions.
  }
}

export function saveBlob(blob: Blob, filename: string) {
  const link = document.createElement('a');
  const url = URL.createObjectURL(blob);
  link.href = url;
  link.download = filename;
  document.body.appendChild(link);
  link.click();
  link.remove();
  // Give WebKit time to hand the object URL to its download delegate.
  window.setTimeout(() => URL.revokeObjectURL(url), 10_000);
}
