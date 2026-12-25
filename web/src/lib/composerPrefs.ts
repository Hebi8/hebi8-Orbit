import { SessionAdapterValues, type AgentProbe, type SessionAdapter } from '../generated/protocol.ts';
import { isPreview, workspaceKey } from '../preview/mode.ts';

export interface AdapterRuntimePref {
  model?: string;
  effort?: string;
  mode?: string;
}

export interface ComposerPrefs {
  lastAdapter?: SessionAdapter;
  byAdapter: Partial<Record<SessionAdapter, AdapterRuntimePref>>;
}

const KEY = 'orbit.composerPrefs.v1';
const isAdapter = (v: unknown): v is SessionAdapter =>
  typeof v === 'string' && (SessionAdapterValues as readonly string[]).includes(v);

export function loadComposerPrefs(): ComposerPrefs {
  if (isPreview || typeof localStorage === 'undefined') return { byAdapter: {} };
  try {
    const parsed = JSON.parse(localStorage.getItem(workspaceKey(KEY)) || 'null') as Partial<ComposerPrefs> | null;
    const byAdapter: Partial<Record<SessionAdapter, AdapterRuntimePref>> = {};
    for (const adp of SessionAdapterValues) {
      const e = parsed?.byAdapter?.[adp];
      if (!e || typeof e !== 'object') continue;
      byAdapter[adp] = {
        ...(typeof e.model === 'string' && e.model.trim() ? { model: e.model.trim() } : {}),
        ...(typeof e.effort === 'string' && e.effort.trim() ? { effort: e.effort.trim() } : {}),
        ...(typeof e.mode === 'string' && e.mode.trim() ? { mode: e.mode.trim() } : {}),
      };
    }
    return { ...(isAdapter(parsed?.lastAdapter) ? { lastAdapter: parsed.lastAdapter } : {}), byAdapter };
  } catch {
    return { byAdapter: {} };
  }
}

export function updateComposerPrefs(
  prev: ComposerPrefs,
  adapter: SessionAdapter | '',
  patch?: Partial<AdapterRuntimePref>,
): ComposerPrefs {
  if (!isAdapter(adapter)) return prev;
  const cur = { ...(prev.byAdapter[adapter] ?? {}) };
  if (patch?.model !== undefined) cur.model = patch.model.trim() || undefined;
  if (patch?.effort !== undefined) cur.effort = patch.effort.trim() || undefined;
  if (patch?.mode !== undefined) cur.mode = patch.mode.trim() || undefined;
  const next: ComposerPrefs = { lastAdapter: adapter, byAdapter: { ...prev.byAdapter, [adapter]: cur } };
  if (!isPreview && typeof localStorage !== 'undefined') {
    try { localStorage.setItem(workspaceKey(KEY), JSON.stringify(next)); } catch { /* ignore */ }
  }
  return next;
}

export function pickRememberedAdapter(
  prefs: ComposerPrefs,
  available: readonly SessionAdapter[],
  explicit?: string,
  fallback?: string,
): SessionAdapter | '' {
  const ok = (v?: string): v is SessionAdapter => !!v && (available as readonly string[]).includes(v);
  return ok(explicit) ? explicit : ok(prefs.lastAdapter) ? prefs.lastAdapter : ok(fallback) ? fallback : (available[0] ?? '');
}

export function pickRememberedRuntime(prefs: ComposerPrefs, adapter: string, probe?: AgentProbe) {
  const saved = isAdapter(adapter) ? prefs.byAdapter[adapter] : undefined;
  const keep = (val: string | undefined, list: readonly string[] | undefined) =>
    val && (!list?.length || list.includes(val)) ? val : '';
  return {
    model: keep(saved?.model, probe?.models),
    effort: keep(saved?.effort, probe?.efforts),
    mode: keep(saved?.mode, probe?.modes?.map((m) => m.id)),
  };
}
