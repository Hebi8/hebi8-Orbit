export function previewEnabled(search: string): boolean {
  return new URLSearchParams(search).get('preview') === '1';
}

export const isPreview = typeof window !== 'undefined' && previewEnabled(window.location.search);

/** Preview navigation, drafts and mock identities must never touch a real workspace. */
export function workspaceKey(key: string) {
  return isPreview ? `preview.${key}` : key;
}
