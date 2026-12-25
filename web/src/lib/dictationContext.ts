import type { ChildTaskView, ProjectView, TaskSummary } from '../generated/protocol';
import type { OrbitLocale } from '../store/useWorkbenchStore';

export const CORE_DICTATION_TERMS: readonly string[] = [
  'hebi8-Orbit',
  'Hebi8',
  'Ryugi',
  'Spine',
  'h8s',
  'h8c',
  'worktree',
  'ACP',
  'Carbon',
  'Neon',
  'Astra',
  'bus_say',
];

const MAX_DICTATION_TERMS = 60;
const MAX_DICTATION_PROMPT_CHARS = 600;

export interface DictationContextInput {
  project?: ProjectView | null;
  task?: Pick<TaskSummary, 'projectId' | 'title'> | Pick<ChildTaskView, 'projectId' | 'title'> | null;
  changedPaths?: readonly string[];
  customVocabulary?: string;
}

export interface DictationContextResult {
  terms: string[];
  prompt: string;
}

function extractBasename(rawPath: string): string {
  const trimmed = rawPath.trim().replace(/[\\/]+$/, '');
  if (!trimmed) return '';
  const parts = trimmed.split(/[\\/]/);
  const base = (parts[parts.length - 1] ?? '').trim();
  if (!base || base === '.' || base === '..') return '';
  return base;
}

function splitCustomVocabulary(raw: string | undefined): string[] {
  if (!raw) return [];
  return raw
    .split(/[\n\r,，;；]+/)
    .map((item) => item.trim())
    .filter(Boolean);
}

/**
 * Builds a deduplicated, bounded contextual vocabulary list and ASR prompt string
 * from built-in Orbit terms, user custom vocabulary, active project/branch names,
 * and recently changed file basenames.
 */
export function buildDictationContext(opts: DictationContextInput = {}): DictationContextResult {
  const seen = new Set<string>();
  const terms: string[] = [];

  const pushTerm = (raw: string | null | undefined) => {
    if (!raw || terms.length >= MAX_DICTATION_TERMS) return;
    const clean = raw.trim();
    if (!clean) return;
    const key = clean.toLowerCase();
    if (seen.has(key)) return;
    seen.add(key);
    terms.push(clean);
  };

  for (const core of CORE_DICTATION_TERMS) {
    pushTerm(core);
  }
  for (const custom of splitCustomVocabulary(opts.customVocabulary)) {
    pushTerm(custom);
  }

  const project = opts.project;
  if (project) {
    pushTerm(project.displayName);
    pushTerm(project.defaultBranch);
    for (const part of project.parts ?? []) {
      pushTerm(part.name);
      for (const loc of part.locations ?? []) {
        pushTerm(loc.runtime?.branch);
      }
    }
  }

  for (const path of opts.changedPaths ?? []) {
    pushTerm(extractBasename(path));
  }

  let prompt = '';
  for (const term of terms) {
    const candidate = prompt ? `${prompt}, ${term}` : term;
    if (candidate.length > MAX_DICTATION_PROMPT_CHARS) break;
    prompt = candidate;
  }

  return { terms, prompt };
}

export function localeToIso639(locale: OrbitLocale): string {
  switch (locale) {
    case 'ja-JP':
      return 'ja';
    case 'en-US':
      return 'en';
    default:
      return 'zh';
  }
}
