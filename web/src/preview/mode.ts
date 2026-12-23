export function previewEnabled(search: string): boolean {
  return new URLSearchParams(search).get('preview') === '1';
}

export const isPreview = typeof window !== 'undefined' && previewEnabled(window.location.search);

/**
 * Returns a deterministic storage-key prefix derived from `<meta name="orbit-hub-origin">`
 * when running inside the permanent `127.0.0.1` desktop loopback gateway, so switching Hubs
 * never bleeds localStorage state across workspaces. Empty string for direct-Hub mode.
 */
export function getDesktopHubStorageScope(): string {
  if (typeof document === 'undefined') return '';
  const meta = document.querySelector<HTMLMetaElement>('meta[name="orbit-hub-origin"]');
  const raw = meta?.content?.trim();
  if (!raw) return '';
  try {
    const u = new URL(raw);
    return `hub.${encodeURIComponent(u.origin.toLowerCase())}.`;
  } catch {
    return `hub.${encodeURIComponent(raw.toLowerCase())}.`;
  }
}

/** Preview navigation, drafts and mock identities must never touch a real workspace. */
export function workspaceKey(key: string) {
  if (isPreview) return `preview.${key}`;
  const scope = getDesktopHubStorageScope();
  return scope ? `${scope}${key}` : key;
}
