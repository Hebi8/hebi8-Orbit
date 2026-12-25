import type { ProjectView } from '../generated/protocol';

export type FilePreviewKind = 'markdown' | 'image' | 'code' | 'text';

const MARKDOWN_EXTS = new Set(['.md', '.mdx', '.markdown']);
const IMAGE_EXTS = new Set(['.png', '.jpg', '.jpeg', '.gif', '.webp', '.svg', '.avif', '.bmp']);
const CODE_EXTS = new Set([
  '.ts', '.tsx', '.js', '.jsx', '.mjs', '.cjs', '.mts', '.cts',
  '.go', '.py', '.rs', '.java', '.kt', '.kts', '.swift', '.m', '.mm',
  '.c', '.cc', '.cpp', '.cxx', '.h', '.hh', '.hpp', '.cs', '.rb', '.php', '.lua', '.zig',
  '.css', '.scss', '.less', '.html', '.htm', '.xml', '.vue', '.svelte',
  '.json', '.jsonc', '.yaml', '.yml', '.toml', '.ini', '.conf', '.env',
  '.sh', '.bash', '.zsh', '.fish', '.ps1', '.sql', '.graphql', '.gql', '.proto',
  '.diff', '.patch', '.tf', '.nix', '.dockerfile',
]);
const CODE_BASENAMES = new Set([
  'dockerfile', 'makefile', 'gnumakefile', 'cmakelists.txt', 'justfile', 'rakefile', 'gemfile', 'podfile',
]);

export function fileBaseName(rawPath: string): string {
  const clean = (rawPath ?? '').replace(/\/+$/, '');
  const idx = clean.lastIndexOf('/');
  return idx >= 0 ? clean.slice(idx + 1) || clean : clean;
}

export function fileExtension(rawPath: string): string {
  const base = fileBaseName(rawPath).toLowerCase();
  const dot = base.lastIndexOf('.');
  return dot <= 0 ? '' : base.slice(dot);
}

export function classifyFilePreviewKind(filePath: string): FilePreviewKind {
  const ext = fileExtension(filePath);
  if (MARKDOWN_EXTS.has(ext)) return 'markdown';
  if (IMAGE_EXTS.has(ext)) return 'image';
  if (CODE_EXTS.has(ext) || CODE_BASENAMES.has(fileBaseName(filePath).toLowerCase())) return 'code';
  return 'text';
}

export function shouldDefaultPreviewInOrbit(filePath: string): boolean {
  const kind = classifyFilePreviewKind(filePath);
  return kind === 'markdown' || kind === 'image';
}

export function normalizePosixDir(rawPath?: string | null): string {
  const trimmed = (rawPath ?? '').trim();
  if (!trimmed || trimmed === '/' || trimmed === '~') return trimmed;
  return trimmed.replace(/\/+$/, '');
}

export function isPathWithinRoot(filePath: string, rootDir: string): boolean {
  const f = normalizePosixDir(filePath);
  const r = normalizePosixDir(rootDir);
  if (!f || !r) return false;
  if (f === r) return true;
  return f.startsWith(r === '/' ? '/' : `${r}/`);
}

export function dirnamePosix(filePath: string): string {
  const clean = normalizePosixDir(filePath);
  if (!clean || clean === '/' || clean === '~') return clean;
  const idx = clean.lastIndexOf('/');
  return idx < 0 ? '' : idx === 0 ? '/' : clean.slice(0, idx);
}

export function formatLineSuffix(line?: number, endLine?: number, column?: number): string {
  if (!line) return '';
  if (column) return `:${line}:${column}`;
  if (endLine && endLine !== line) return `:${line}-${endLine}`;
  return `:${line}`;
}

export function collectProjectMachineRoots(project?: ProjectView, machineId?: string): string[] {
  if (!project) return [];
  const roots: string[] = [];
  const seen = new Set<string>();
  const add = (raw?: string) => {
    const norm = normalizePosixDir(raw);
    if (!norm || (!norm.startsWith('/') && !norm.startsWith('~/')) || seen.has(norm)) return;
    seen.add(norm);
    roots.push(norm);
  };
  for (const part of project.parts ?? []) {
    const locs = part.locations ?? [];
    for (const loc of locs) if (loc.isDefault && (!machineId || loc.machineId === machineId)) add(loc.absPath);
    for (const loc of locs) if (!machineId || loc.machineId === machineId) add(loc.absPath);
  }
  const defAnc = project.anchors?.[project.defaultCapability];
  if (defAnc && (!machineId || defAnc.machine === machineId)) add(defAnc.repoPath);
  for (const anc of Object.values(project.anchors ?? {})) {
    if (!machineId || anc.machine === machineId) add(anc.repoPath);
  }
  return roots;
}

export function resolveWorkspaceRootForFile(params: {
  filePath: string;
  worktreePath?: string | null;
  workspaceRoot?: string | null;
  projectRoots?: readonly string[];
}): string | undefined {
  const filePath = normalizePosixDir(params.filePath);
  const worktree = normalizePosixDir(params.worktreePath);
  const explicitRoot = normalizePosixDir(params.workspaceRoot);
  const projectRoots = (params.projectRoots ?? []).map(normalizePosixDir).filter(Boolean);
  if (filePath) {
    if (worktree && isPathWithinRoot(filePath, worktree)) return worktree;
    if (explicitRoot && isPathWithinRoot(filePath, explicitRoot)) return explicitRoot;
    let longest = '';
    for (const root of projectRoots) {
      if (isPathWithinRoot(filePath, root) && root.length > longest.length) longest = root;
    }
    if (longest) return longest;
  }
  return worktree || explicitRoot || projectRoots[0] || undefined;
}
