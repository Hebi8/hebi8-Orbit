/** Resolve on the target machine, independently of the browser host. The Runner still resolves symlinks. */
export function absoluteBrowsePath(raw: string, home: string, windows: boolean): string {
  let path = raw.trim();
  if (!path) return '';
  if (windows) path = path.replaceAll('\\', '/');
  if (path === '~' || path.startsWith('~/')) {
    if (!home) return '';
    path = home + path.slice(1);
  } else if (!path.startsWith('/') && !(windows && /^[a-z]:/i.test(path))) {
    if (!home) return '';
    path = home + '/' + path;
  }
  if (windows) path = path.replaceAll('\\', '/');
  const root = windows ? path.match(/^(?:[a-z]:\/|\/\/[^/?]+\/[^/]+(?:\/|$))/i)?.[0] : path.match(/^\//)?.[0];
  if (!root) return '';
  const parts: string[] = [];
  for (const part of path.slice(root.length).split('/')) {
    if (part === '..') parts.pop();
    else if (part && part !== '.') parts.push(part);
  }
  const clean = root + parts.join('/');
  return windows ? clean.replaceAll('/', '\\') : clean;
}

export function candidateBrowseRoot(raw: string, home: string, windows: boolean): string {
  const path = absoluteBrowsePath(raw, home, windows);
  // Never turn a typographical error or a run of ".." into a grant for a volume.
  if (windows ? /^(?:[a-z]:\\|\\\\[^\\]+\\[^\\]+\\?)$/i.test(path) : path === '/') return '';
  return path;
}

function pathKey(path: string, windows: boolean) {
  return windows ? path.toLowerCase() : path;
}

export function browseRoots(allowed: string[] | undefined, home: string, windows: boolean, add?: string) {
  const configured = allowed?.length ? allowed : ['~'];
  const roots = new Map<string, string>();
  for (const raw of add ? [...configured, add] : configured) {
    const path = absoluteBrowsePath(raw, home, windows) || raw.trim();
    const key = pathKey(path, windows);
    if (!roots.has(key)) roots.set(key, raw.trim() === '~' ? '~' : path);
  }
  return [...roots.values()];
}

export function activeBrowseRoot(roots: string[], current: string, home: string, windows: boolean) {
  const path = pathKey(current, windows);
  const separator = windows ? '\\' : '/';
  let active = '';
  let longest = 0;
  for (const root of roots) {
    const key = pathKey(root === '~' ? home : root, windows);
    const prefix = key.endsWith(separator) ? key : key + separator;
    if (key.length > longest && (path === key || path.startsWith(prefix))) {
      longest = key.length;
      active = root;
    }
  }
  return active;
}
