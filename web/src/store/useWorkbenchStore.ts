import { create } from 'zustand';
import type { DesktopUpdatePendingState, SettingsSectionId } from '../pages/settings/settingsHelpers';
import type {
  AgentAuthSessionView,
  BootstrapResponse,
  CompanionSettingsView,
  IDEScheme,
  ReleaseInfo,
  VoiceSettingsView,
} from '../generated/protocol';
import {
  createSeenSyncClient,
  parsePendingSeenTaskKey,
  parseSeenTaskKey,
  parseSeenTaskRecord,
  type SeenEventCursor,
  type SeenFlushOptions,
  type SeenSyncHubResponse,
  type SeenSyncWireEntry,
  type SeenTaskEntry,
} from '../lib/seenStorage';
import { recordObservedHubSeq } from '../lib/freshness';
import { agentAuthSessionKey, mergeAgentAuthSession } from '../lib/v41';
import { defaultCurfew, isCurfewActive, isLoopbackHubOrigin, orbitPhase, type CurfewCutoff, type OrbitPhase } from '../lib/orbit';
import { isValidIDEScheme } from '../lib/ide';
import { isPreview, workspaceKey } from '../preview/mode';

export type ThemeMode = 'dark' | 'light';
export type LocalMachineIdSource = '' | 'auto' | 'explicit';
export type OrbitLocale = 'zh-CN' | 'ja-JP' | 'en-US';
export const ORBIT_LOCALES: readonly OrbitLocale[] = ['zh-CN', 'ja-JP', 'en-US'];
export const ORBIT_LOCALE_KEY = 'orbit.locale.v1';
export const ORBIT_DESKTOP_NOTIFICATIONS_KEY = 'orbit.desktopNotifications.v1';
export type WSConnectionStatus = 'connecting' | 'live' | 'reconnecting' | 'offline';
export type ReviewTab = 'code' | 'art';
export type ReviewCodeScope = 'step' | 'total';

export interface ReviewState {
  taskId: string;
  deliveryId?: string;
  tab: ReviewTab;
  /** Optional specific artifact locator/id (e.g. 'ryugi:<bindingId>' or 'blob:<sha>:<path>') when tab === 'art'. */
  artifactId?: string;
  codeScope?: ReviewCodeScope;
}

export interface SettingsModalState {
  open: boolean;
  section?: SettingsSectionId;
  machineId?: string;
  check?: boolean;
}

export interface FilePreviewState {
  path: string;
  line?: number;
  endLine?: number;
  column?: number;
  taskId?: string;
  attemptId?: string;
  machineId?: string;
  workspaceRoot?: string;
  projectRoots?: string[];
  ideScheme?: IDEScheme;
  recommendedSshHost?: string;
}

export interface ToastAction {
  label: string;
  onClick: () => void;
}

export interface ToastState {
  id: number;
  text: string;
  tone: 'info' | 'err';
  action?: ToastAction;
}

export interface HubMigrationNotice {
  handoverId: string;
  targetMachineId: string;
  newHubUrl: string;
  receivedAt: number;
}

function storageKey(key: string) {
  return key === 'orbit.theme' || key === ORBIT_LOCALE_KEY || key === ORBIT_DESKTOP_NOTIFICATIONS_KEY
    ? key
    : workspaceKey(key);
}

function readLS(key: string, fallback: string): string {
  try {
    return localStorage.getItem(storageKey(key)) ?? fallback;
  } catch {
    return fallback;
  }
}

function writeLS(key: string, val: string) {
  try {
    localStorage.setItem(storageKey(key), val);
  } catch {
    // storage may be unavailable (private mode); UI state simply won't persist
  }
}

function readJSON<T>(key: string, fallback: T): T {
  try {
    const raw = localStorage.getItem(workspaceKey(key));
    return raw ? (JSON.parse(raw) as T) : fallback;
  } catch {
    return fallback;
  }
}

const PROMPT_CACHE_KEY = 'orbit.promptCache';
const PROMPT_CACHE_MAX = 400;
const FOLDER_CHANGES_COLLAPSED_KEY = 'orbit.folderChangesCollapsed';
const FOLDER_CHANGES_COLLAPSED_MAX = 200;
const PINNED_PROJECTS_KEY = 'orbit.pinnedProjects';
const PINNED_TASKS_KEY = 'orbit.pinnedTasks';
const LAST_NEW_ENV_KEY = 'orbit.lastNewEnv';
const UNBOUND_NEW_ENV_SENTINEL = '__unbound__';
const REVIEW_RATIO_MIN = 36;
const REVIEW_RATIO_MAX = 78;

function readInitialLastNewEnv(): string | null {
  const raw = readLS(LAST_NEW_ENV_KEY, '').trim();
  if (!raw) return null;
  return raw === UNBOUND_NEW_ENV_SENTINEL ? '' : raw;
}

function getBrowserLocalStorage(): Storage | null {
  try {
    return !isPreview && typeof localStorage !== 'undefined' ? localStorage : null;
  } catch {
    return null;
  }
}

function readRatio(key: string, fallback: number): number {
  const n = Number(readLS(key, String(fallback)));
  return Number.isFinite(n) ? Math.min(REVIEW_RATIO_MAX, Math.max(REVIEW_RATIO_MIN, n)) : fallback;
}

export function parseOrbitLocale(raw: string | null | undefined): OrbitLocale {
  return raw === 'ja-JP' || raw === 'en-US' ? raw : 'zh-CN';
}

export function applyThemeToDocument(mode: ThemeMode) {
  document.documentElement.setAttribute('data-mode', mode);
  if (typeof document !== 'undefined') {
    const meta = document.querySelector('meta[name="theme-color"]');
    if (meta) {
      meta.setAttribute('content', mode === 'light' ? '#f5f7fa' : '#10141c');
    }
  }
}

export function applyLocaleToDocument(locale: OrbitLocale) {
  if (typeof document !== 'undefined') {
    document.documentElement.lang = locale;
  }
}

const initialTheme: ThemeMode = readLS('orbit.theme', 'dark') === 'light' ? 'light' : 'dark';
const initialLocale: OrbitLocale = parseOrbitLocale(readLS(ORBIT_LOCALE_KEY, 'zh-CN'));
const initialDesktopNotifications = readLS(ORBIT_DESKTOP_NOTIFICATIONS_KEY, '1') !== '0';
const initialCutoff = readJSON<CurfewCutoff>('orbit.curfewCutoff', defaultCurfew);

export interface PendingDesktopRollout {
  jobId: string;
  version: string;
  release: ReleaseInfo;
  runnerIds: string[];
}

interface WorkbenchState {
  pendingAutoDesktopUpdate: PendingDesktopRollout | null;
  desktopUpdatePending: DesktopUpdatePendingState | null;
  theme: ThemeMode;
  orbitLocale: OrbitLocale;
  voiceSettings: VoiceSettingsView | null;
  companionSettings: CompanionSettingsView | null;
  desktopNotificationsEnabled: boolean;
  curfewCutoff: CurfewCutoff;
  curfewActive: boolean;
  hubLatency: number | null | undefined;
  previewPhase: OrbitPhase | null;
  sidebarCollapsed: boolean;
  rightCardOpen: boolean;
  mobileDockOpen: boolean;
  mobileNavOpen: boolean;
  cmdkOpen: boolean;
  machinesOpen: boolean;
  settingsModal: SettingsModalState;
  review: ReviewState | null;
  filePreview: FilePreviewState | null;
  reviewRatios: Record<ReviewTab, number>;
  reviewSessionHidden: boolean;
  wsStatus: WSConnectionStatus;
  wsReplaying: boolean;
  wsWakeVerifying: boolean;
  reconcilePendingCount: number;
  headHubSeq: number;
  wsReconnectSeq: number;
  lastSeq: number;
  stoppingTaskIds: Record<string, boolean>;
  stoppingAttemptByTask: Record<string, string>;
  agentAuthSessionsById: Record<string, AgentAuthSessionView>;
  hubMigration: HubMigrationNotice | null;
  localMachineId: string;
  localMachineIdSource: LocalMachineIdSource;
  preferredIDE: IDEScheme;
  sshAliasRev: number;
  workspaceNameOverride: string;
  expandedProjects: Record<string, boolean>;
  pinnedProjects: Record<string, boolean>;
  pinnedTasks: Record<string, boolean>;
  lastNewEnv: string | null;
  expandedParents: Record<string, boolean>;
  folderChangesCollapsed: Record<string, boolean>;
  failoverBannerDismissedKey: string | null;
  promptCache: Record<string, string>;
  seenTasks: Record<string, number>;
  seenEvents: Record<string, SeenEventCursor>;
  deselectedAnnotations: Record<string, string[]>;
  toast: ToastState | null;

  toggleTheme: () => void;
  setOrbitLocale: (locale: OrbitLocale) => void;
  setVoiceSettings: (settings: VoiceSettingsView | null) => void;
  setCompanionSettings: (settings: CompanionSettingsView | null) => void;
  setDesktopNotificationsEnabled: (enabled: boolean) => void;
  setCurfewCutoff: (cutoff: CurfewCutoff) => void;
  toggleSidebar: () => void;
  setRightCardOpen: (open: boolean) => void;
  setMobileDockOpen: (open: boolean) => void;
  setMobileNavOpen: (open: boolean) => void;
  setCmdkOpen: (open: boolean) => void;
  setMachinesOpen: (open: boolean) => void;
  openSettings: (opts?: { section?: SettingsSectionId; machineId?: string; check?: boolean }) => void;
  closeSettings: () => void;
  openReview: (
    tab: ReviewTab,
    taskId: string,
    deliveryId?: string,
    artifactId?: string,
    codeScope?: ReviewCodeScope,
  ) => void;
  closeReview: () => void;
  openFilePreview: (preview: FilePreviewState) => void;
  closeFilePreview: () => void;
  setReviewTab: (tab: ReviewTab, artifactId?: string) => void;
  setReviewCodeScope: (codeScope: ReviewCodeScope) => void;
  setReviewRatio: (tab: ReviewTab, ratio: number) => void;
  setReviewSessionHidden: (hidden: boolean) => void;
  setWSStatus: (status: WSConnectionStatus) => void;
  setWSReplaying: (replaying: boolean) => void;
  setWSWakeVerifying: (verifying: boolean) => void;
  adjustReconcilePending: (delta: number) => void;
  recordHeadHubSeq: (seq: number) => void;
  setTaskStopping: (taskId: string, stopping: boolean, targetAttemptId?: string | null) => void;
  bumpWSReconnectSeq: () => void;
  setLastSeq: (seq: number) => void;
  applyAgentAuthSession: (session: AgentAuthSessionView) => void;
  clearAgentAuthSession: (machineId: string, adapter: string, sessionId: string) => void;
  setHubMigration: (notice: HubMigrationNotice | null) => void;
  setLocalMachineId: (machineId: string, source?: 'auto' | 'explicit') => void;
  setPreferredIDE: (scheme: IDEScheme) => void;
  bumpSshAliasRev: () => void;
  setWorkspaceNameOverride: (name: string) => void;
  setProjectExpanded: (projectId: string, open: boolean) => void;
  setProjectPinned: (projectId: string, pinned: boolean) => void;
  toggleProjectPinned: (projectId: string) => void;
  setTaskPinned: (taskId: string, pinned: boolean) => void;
  toggleTaskPinned: (taskId: string) => void;
  setLastNewEnv: (projectId: string) => void;
  setParentExpanded: (parentTaskId: string, open: boolean) => void;
  toggleParentExpanded: (parentTaskId: string) => void;
  ensureParentExpanded: (parentTaskId: string) => void;
  setFolderChangesCollapsed: (taskId: string, collapsed: boolean) => void;
  dismissFailoverBanner: (key: string) => void;
  rememberPrompt: (key: string, body: string) => void;
  markTaskSeen: (taskId: string, watermark: number) => void;
  markTasksSeen: (entries: ReadonlyArray<SeenTaskEntry>) => void;
  markTaskSeenEvent: (taskId: string, seq: number, eventId?: string) => void;
  ingestRemoteSeenTasks: (entries: ReadonlyArray<SeenTaskEntry> | Readonly<Record<string, number>>) => void;
  ingestRemoteSeenEvents: (
    entries: ReadonlyArray<{ taskId: string; seq: number; eventId?: string }> | Readonly<Record<string, SeenEventCursor>>,
  ) => void;
  reconcileConfirmedBootstrapSeen: (
    boot: Pick<BootstrapResponse, 'workspaceName' | 'setup' | 'seenTasks' | 'seenEvents' | 'activeTasks' | 'openInboxItems'>,
  ) => Promise<void>;
  flushPendingSeenSync: (opts?: SeenFlushOptions) => Promise<boolean>;
  syncSeenTaskFromStorage: (taskId: string, watermark: number, seenEventSeq?: number, seenEventId?: string) => void;
  toggleAnnotationSelected: (taskId: string, annotationId: string, selected: boolean) => void;
  clearDeselectedAnnotations: (taskId: string) => void;
  showToast: (text: string, tone?: 'info' | 'err', action?: ToastAction) => void;
  clearToast: (id: number) => void;
}

let toastSeq = 0;
let seenSyncTransport:
  | ((entries: SeenSyncWireEntry[], flushOpts?: SeenFlushOptions) => Promise<Record<string, number> | SeenSyncHubResponse>)
  | undefined;

export function registerSeenSyncTransport(
  fn: (entries: SeenSyncWireEntry[], flushOpts?: SeenFlushOptions) => Promise<Record<string, number> | SeenSyncHubResponse>,
) {
  seenSyncTransport = fn;
}

const seenSyncClient = createSeenSyncClient({
  getStorage: getBrowserLocalStorage,
  sendToHub: async (entries, flushOpts) => {
    if (!seenSyncTransport) throw new Error('seen sync transport not ready');
    return seenSyncTransport(entries, flushOpts);
  },
  onChange: (nextSeen, nextSeenEvents) => {
    useWorkbenchStore.setState({ seenTasks: nextSeen, seenEvents: nextSeenEvents });
  },
});

export const useWorkbenchStore = create<WorkbenchState>((set, get) => ({
  pendingAutoDesktopUpdate: null,
  desktopUpdatePending: null,
  theme: initialTheme,
  orbitLocale: initialLocale,
  voiceSettings: null,
  companionSettings: null,
  desktopNotificationsEnabled: initialDesktopNotifications,
  curfewCutoff: initialCutoff,
  curfewActive: isCurfewActive(initialCutoff),
  hubLatency: undefined,
  previewPhase: null,
  sidebarCollapsed: readLS('orbit.sidebarCollapsed', '0') === '1',
  rightCardOpen: readLS('orbit.rightCard', '1') !== '0',
  mobileDockOpen: false,
  mobileNavOpen: false,
  cmdkOpen: false,
  machinesOpen: false,
  settingsModal: { open: false },
  review: null,
  filePreview: null,
  reviewRatios: {
    code: readRatio('orbit.reviewRatio.code', 72),
    art: readRatio('orbit.reviewRatio.art', 60),
  },
  reviewSessionHidden: false,
  wsStatus: 'connecting',
  wsReplaying: false,
  wsWakeVerifying: false,
  reconcilePendingCount: 0,
  headHubSeq: 0,
  wsReconnectSeq: 0,
  lastSeq: 0,
  stoppingTaskIds: {},
  stoppingAttemptByTask: {},
  agentAuthSessionsById: {},
  hubMigration: null,
  localMachineId: readLS('orbit.localMachineId', ''),
  localMachineIdSource: (() => {
    const raw = readLS('orbit.localMachineIdSource', '');
    return raw === 'explicit' || raw === 'auto' ? raw : '';
  })(),
  preferredIDE: (() => {
    const raw = readLS('orbit.preferredIDE', '');
    return isValidIDEScheme(raw) ? raw : 'vscode';
  })(),
  sshAliasRev: 0,
  workspaceNameOverride: readLS('orbit.workspaceName', ''),
  expandedProjects: readJSON<Record<string, boolean>>('orbit.expandedProjects', {}),
  pinnedProjects: readJSON<Record<string, boolean>>(PINNED_PROJECTS_KEY, {}),
  pinnedTasks: readJSON<Record<string, boolean>>(PINNED_TASKS_KEY, {}),
  lastNewEnv: readInitialLastNewEnv(),
  expandedParents: readJSON<Record<string, boolean>>('orbit.expandedParents', {}),
  folderChangesCollapsed: readJSON<Record<string, boolean>>(FOLDER_CHANGES_COLLAPSED_KEY, {}),
  failoverBannerDismissedKey: null,
  promptCache: readJSON<Record<string, string>>(PROMPT_CACHE_KEY, {}),
  seenTasks: seenSyncClient.getSeenTasks(),
  seenEvents: seenSyncClient.getSeenEvents(),
  deselectedAnnotations: {},
  toast: null,

  toggleTheme: () => {
    const next: ThemeMode = get().theme === 'dark' ? 'light' : 'dark';
    writeLS('orbit.theme', next);
    applyThemeToDocument(next);
    set({ theme: next });
  },
  setOrbitLocale: (locale) => {
    const next = parseOrbitLocale(locale);
    writeLS(ORBIT_LOCALE_KEY, next);
    applyLocaleToDocument(next);
    set({ orbitLocale: next });
  },
  setVoiceSettings: (voiceSettings) => set({ voiceSettings }),
  setCompanionSettings: (companionSettings) => set({ companionSettings }),
  setDesktopNotificationsEnabled: (enabled) => {
    writeLS(ORBIT_DESKTOP_NOTIFICATIONS_KEY, enabled ? '1' : '0');
    set({ desktopNotificationsEnabled: enabled });
  },
  setCurfewCutoff: (curfewCutoff) => {
    writeLS('orbit.curfewCutoff', JSON.stringify(curfewCutoff));
    set({ curfewCutoff, curfewActive: isCurfewActive(curfewCutoff) });
  },
  toggleSidebar: () => {
    const next = !get().sidebarCollapsed;
    writeLS('orbit.sidebarCollapsed', next ? '1' : '0');
    set({ sidebarCollapsed: next });
  },
  setRightCardOpen: (open) => {
    writeLS('orbit.rightCard', open ? '1' : '0');
    set({ rightCardOpen: open });
  },
  setMobileDockOpen: (open) => set({ mobileDockOpen: open, ...(open ? { mobileNavOpen: false } : {}) }),
  setMobileNavOpen: (open) => set({ mobileNavOpen: open, ...(open ? { mobileDockOpen: false } : {}) }),
  setCmdkOpen: (open) => {
    if (open && typeof window !== 'undefined') {
      window.dispatchEvent(new CustomEvent('orbit:dismiss-popovers'));
    }
    set({ cmdkOpen: open, machinesOpen: false, ...(open ? { mobileNavOpen: false } : {}) });
  },
  setMachinesOpen: (open) => set({ machinesOpen: open }),
  openSettings: (opts) =>
    set({
      settingsModal: {
        open: true,
        ...(opts?.section ? { section: opts.section } : {}),
        ...(opts?.machineId ? { machineId: opts.machineId } : {}),
        ...(opts?.check ? { check: true } : {}),
      },
      cmdkOpen: false,
      machinesOpen: false,
      mobileNavOpen: false,
    }),
  closeSettings: () => set({ settingsModal: { open: false } }),
  openReview: (tab, taskId, deliveryId, artifactId, codeScope) =>
    set({
      review: {
        taskId,
        tab,
        ...(deliveryId ? { deliveryId } : {}),
        ...(artifactId ? { artifactId } : {}),
        ...(codeScope ? { codeScope } : {}),
      },
      cmdkOpen: false,
      machinesOpen: false,
      mobileNavOpen: false,
    }),
  closeReview: () => set({ review: null, reviewSessionHidden: false }),
  openFilePreview: (filePreview) => set({ filePreview, cmdkOpen: false, machinesOpen: false, mobileNavOpen: false }),
  closeFilePreview: () => set({ filePreview: null }),
  setReviewTab: (tab, artifactId) =>
    set((s) => (s.review ? { review: { ...s.review, tab, artifactId } } : s)),
  setReviewCodeScope: (codeScope) =>
    set((s) => (s.review ? { review: { ...s.review, codeScope } } : s)),
  setReviewRatio: (tab, ratio) => {
    const clamped = Math.min(REVIEW_RATIO_MAX, Math.max(REVIEW_RATIO_MIN, Math.round(ratio)));
    writeLS(`orbit.reviewRatio.${tab}`, String(clamped));
    set((s) => ({ reviewRatios: { ...s.reviewRatios, [tab]: clamped } }));
  },
  setReviewSessionHidden: (hidden) => set({ reviewSessionHidden: hidden }),
  setWSStatus: (wsStatus) => {
    set({ wsStatus });
    if (wsStatus === 'live') {
      void seenSyncClient.flushPending();
    }
  },
  setWSReplaying: (wsReplaying) => set((s) => (s.wsReplaying === wsReplaying ? s : { wsReplaying })),
  setWSWakeVerifying: (wsWakeVerifying) => set((s) => (s.wsWakeVerifying === wsWakeVerifying ? s : { wsWakeVerifying })),
  adjustReconcilePending: (delta) =>
    set((s) => {
      const next = Math.max(0, s.reconcilePendingCount + delta);
      return next === s.reconcilePendingCount ? s : { reconcilePendingCount: next };
    }),
  recordHeadHubSeq: (seq) => {
    if (typeof seq !== 'number' || !Number.isFinite(seq) || seq < 0) return;
    recordObservedHubSeq(seq);
    set((s) => (seq > s.headHubSeq ? { headHubSeq: seq } : s));
  },
  setTaskStopping: (taskId, stopping, targetAttemptId) =>
    set((s) => {
      if (!taskId) return s;
      const cur = Boolean(s.stoppingTaskIds[taskId]);
      const pinned = s.stoppingAttemptByTask[taskId];
      if (!stopping && targetAttemptId && pinned && pinned !== targetAttemptId) {
        return s;
      }
      const nextAttempt = stopping ? (targetAttemptId ?? undefined) : undefined;
      if (cur === stopping && pinned === nextAttempt) return s;
      const next = { ...s.stoppingTaskIds };
      const nextAttempts = { ...s.stoppingAttemptByTask };
      if (stopping) {
        next[taskId] = true;
        if (targetAttemptId) nextAttempts[taskId] = targetAttemptId;
        else delete nextAttempts[taskId];
      } else {
        delete next[taskId];
        delete nextAttempts[taskId];
      }
      return { stoppingTaskIds: next, stoppingAttemptByTask: nextAttempts };
    }),
  bumpWSReconnectSeq: () => set((s) => ({ wsReconnectSeq: s.wsReconnectSeq + 1 })),
  setLastSeq: (lastSeq) => {
    recordObservedHubSeq(lastSeq);
    set({ lastSeq });
  },
  applyAgentAuthSession: (session) =>
    set((s) => {
      if (!session.sessionId) return s;
      const k = agentAuthSessionKey(session.machineId, session.adapter, session.sessionId);
      const prev = s.agentAuthSessionsById[k];
      const merged = mergeAgentAuthSession(prev, session);
      if (merged === prev) return s;
      const next = { ...s.agentAuthSessionsById, [k]: merged };
      // Bound ephemeral in-memory map to recent sessions.
      const keys = Object.keys(next);
      if (keys.length > 64) {
        keys
          .filter((key) => key !== k)
          .sort((a, b) => (next[a]?.updatedAt ?? 0) - (next[b]?.updatedAt ?? 0))
          .slice(0, keys.length - 64)
          .forEach((oldKey) => {
            delete next[oldKey];
          });
      }
      return { agentAuthSessionsById: next };
    }),
  clearAgentAuthSession: (machineId, adapter, sessionId) =>
    set((s) => {
      if (!sessionId) return s;
      const k = agentAuthSessionKey(machineId, adapter, sessionId);
      if (!s.agentAuthSessionsById[k]) return s;
      const next = { ...s.agentAuthSessionsById };
      delete next[k];
      return { agentAuthSessionsById: next };
    }),
  setHubMigration: (hubMigration) => set({ hubMigration }),
  setLocalMachineId: (machineId, source = 'explicit') => {
    const trimmed = machineId.trim();
    const cur = get();
    if (source === 'auto' && cur.localMachineIdSource === 'explicit' && cur.localMachineId) {
      return;
    }
    const nextSource: LocalMachineIdSource = trimmed ? source : '';
    writeLS('orbit.localMachineId', trimmed);
    writeLS('orbit.localMachineIdSource', nextSource);
    set({ localMachineId: trimmed, localMachineIdSource: nextSource });
  },
  setPreferredIDE: (scheme) => {
    writeLS('orbit.preferredIDE', scheme);
    set({ preferredIDE: scheme });
  },
  bumpSshAliasRev: () => set((s) => ({ sshAliasRev: s.sshAliasRev + 1 })),
  setWorkspaceNameOverride: (name) => {
    const trimmed = name.trim();
    writeLS('orbit.workspaceName', trimmed);
    set({ workspaceNameOverride: trimmed });
  },
  setProjectExpanded: (projectId, open) => {
    const next = { ...get().expandedProjects, [projectId]: open };
    writeLS('orbit.expandedProjects', JSON.stringify(next));
    set({ expandedProjects: next });
  },
  setProjectPinned: (projectId, pinned) => {
    if (!projectId) return;
    const cur = get().pinnedProjects;
    if (Boolean(cur[projectId]) === pinned) return;
    const next = { ...cur };
    if (pinned) next[projectId] = true;
    else delete next[projectId];
    writeLS(PINNED_PROJECTS_KEY, JSON.stringify(next));
    set({ pinnedProjects: next });
  },
  toggleProjectPinned: (projectId) => {
    if (!projectId) return;
    get().setProjectPinned(projectId, !get().pinnedProjects[projectId]);
  },
  setTaskPinned: (taskId, pinned) => {
    if (!taskId) return;
    const cur = get().pinnedTasks;
    if (Boolean(cur[taskId]) === pinned) return;
    const next = { ...cur };
    if (pinned) next[taskId] = true;
    else delete next[taskId];
    writeLS(PINNED_TASKS_KEY, JSON.stringify(next));
    set({ pinnedTasks: next });
  },
  toggleTaskPinned: (taskId) => {
    if (!taskId) return;
    get().setTaskPinned(taskId, !get().pinnedTasks[taskId]);
  },
  setLastNewEnv: (projectId) => {
    const normalized = projectId.trim();
    if (get().lastNewEnv === normalized) return;
    writeLS(LAST_NEW_ENV_KEY, normalized || UNBOUND_NEW_ENV_SENTINEL);
    set({ lastNewEnv: normalized });
  },
  setParentExpanded: (parentTaskId, open) => {
    if (!parentTaskId) return;
    const cur = get().expandedParents;
    if (Boolean(cur[parentTaskId]) === open) return;
    const next = { ...cur };
    if (open) next[parentTaskId] = true;
    else delete next[parentTaskId];
    writeLS('orbit.expandedParents', JSON.stringify(next));
    set({ expandedParents: next });
  },
  toggleParentExpanded: (parentTaskId) => {
    if (!parentTaskId) return;
    const open = !get().expandedParents[parentTaskId];
    get().setParentExpanded(parentTaskId, open);
  },
  ensureParentExpanded: (parentTaskId) => {
    if (!parentTaskId || get().expandedParents[parentTaskId]) return;
    get().setParentExpanded(parentTaskId, true);
  },
  setFolderChangesCollapsed: (taskId, collapsed) => {
    if (!taskId) return;
    const cur = get().folderChangesCollapsed;
    if (Boolean(cur[taskId]) === collapsed) return;
    const next: Record<string, boolean> = { ...cur };
    if (collapsed) {
      delete next[taskId];
      next[taskId] = true;
      const keys = Object.keys(next);
      if (keys.length > FOLDER_CHANGES_COLLAPSED_MAX) {
        for (const k of keys.slice(0, keys.length - FOLDER_CHANGES_COLLAPSED_MAX)) {
          delete next[k];
        }
      }
    } else {
      delete next[taskId];
    }
    writeLS(FOLDER_CHANGES_COLLAPSED_KEY, JSON.stringify(next));
    set({ folderChangesCollapsed: next });
  },
  dismissFailoverBanner: (key) => set({ failoverBannerDismissedKey: key }),
  rememberPrompt: (key, body) => {
    if (!key || !body) return;
    const cur = get().promptCache;
    if (cur[key] === body) return;
    const next: Record<string, string> = { ...cur, [key]: body };
    const keys = Object.keys(next);
    if (keys.length > PROMPT_CACHE_MAX) {
      for (const k of keys.slice(0, keys.length - PROMPT_CACHE_MAX)) delete next[k];
    }
    writeLS(PROMPT_CACHE_KEY, JSON.stringify(next));
    set({ promptCache: next });
  },
  markTaskSeen: (taskId, watermark) => {
    if (!taskId || !Number.isFinite(watermark) || watermark <= 0) return;
    get().markTasksSeen([{ taskId, watermark }]);
  },
  markTasksSeen: (entries) => {
    if (!entries || entries.length === 0) return;
    const next = seenSyncClient.markLocalSeen(entries);
    const nextEvents = seenSyncClient.getSeenEvents();
    if (next !== get().seenTasks || nextEvents !== get().seenEvents) {
      set({ seenTasks: next, seenEvents: nextEvents });
    }
  },
  markTaskSeenEvent: (taskId, seq, eventId) => {
    if (!taskId || !Number.isFinite(seq) || seq <= 0) return;
    const nextEvents = seenSyncClient.markLocalSeenEvent(taskId, seq, eventId);
    if (nextEvents !== get().seenEvents) {
      set({ seenEvents: nextEvents });
    }
  },
  ingestRemoteSeenTasks: (entries) => {
    const next = seenSyncClient.ingestRemoteSeen(entries);
    const nextEvents = seenSyncClient.getSeenEvents();
    if (next !== get().seenTasks || nextEvents !== get().seenEvents) {
      set({ seenTasks: next, seenEvents: nextEvents });
    }
  },
  ingestRemoteSeenEvents: (entries) => {
    const nextEvents = seenSyncClient.ingestRemoteSeenEvents(entries);
    if (nextEvents !== get().seenEvents) {
      set({ seenEvents: nextEvents });
    }
  },
  reconcileConfirmedBootstrapSeen: async (boot) => {
    const scope = boot.setup?.discoveryId || boot.workspaceName || 'default';
    const next = await seenSyncClient.reconcileBootstrap(scope, boot);
    const nextEvents = seenSyncClient.getSeenEvents();
    if (next !== get().seenTasks || nextEvents !== get().seenEvents) {
      set({ seenTasks: next, seenEvents: nextEvents });
    }
  },
  flushPendingSeenSync: (opts) => seenSyncClient.flushPending(opts),
  syncSeenTaskFromStorage: (taskId, watermark, seenEventSeq, seenEventId) => {
    const next = seenSyncClient.ingestStorageObservation(taskId, watermark, seenEventSeq, seenEventId);
    const nextEvents = seenSyncClient.getSeenEvents();
    if (next !== get().seenTasks || nextEvents !== get().seenEvents) {
      set({ seenTasks: next, seenEvents: nextEvents });
    }
  },
  toggleAnnotationSelected: (taskId, annotationId, selected) =>
    set((s) => {
      const prev = new Set(s.deselectedAnnotations[taskId] ?? []);
      if (selected) prev.delete(annotationId);
      else prev.add(annotationId);
      return { deselectedAnnotations: { ...s.deselectedAnnotations, [taskId]: [...prev] } };
    }),
  clearDeselectedAnnotations: (taskId) =>
    set((s) => {
      if (!s.deselectedAnnotations[taskId]) return s;
      const next = { ...s.deselectedAnnotations };
      delete next[taskId];
      return { deselectedAnnotations: next };
    }),
  showToast: (text, tone = 'info', action) => {
    toastSeq += 1;
    const id = toastSeq;
    set({ toast: { id, text, tone, action } });
    const ms = action ? 5500 : tone === 'err' ? 4200 : 2400;
    window.setTimeout(() => get().clearToast(id), ms);
  },
  clearToast: (id) => set((s) => (s.toast?.id === id ? { toast: null } : s)),
}));

export function toast(text: string, tone: 'info' | 'err' = 'info', action?: ToastAction) {
  useWorkbenchStore.getState().showToast(text, tone, action);
}

export function selectOrbitPhase(s: WorkbenchState): OrbitPhase {
  const rest = s.curfewActive || s.previewPhase === 'umbra';
  const reconnecting = s.wsStatus === 'reconnecting' || s.wsStatus === 'offline' || s.previewPhase === 'coasting';
  const localLive =
    !rest &&
    !reconnecting &&
    typeof s.hubLatency === 'number' &&
    s.hubLatency > 800 &&
    s.wsStatus === 'live' &&
    isLoopbackHubOrigin();
  return orbitPhase(rest, reconnecting, s.hubLatency, localLive);
}

export function useResting() {
  return useWorkbenchStore((s) => selectOrbitPhase(s) === 'umbra');
}

if (typeof window !== 'undefined' && typeof window.addEventListener === 'function') {
  window.addEventListener('online', () => {
    void useWorkbenchStore.getState().flushPendingSeenSync();
  });
  if (!isPreview) {
    const flushKeepalive = () => {
      void useWorkbenchStore.getState().flushPendingSeenSync({ keepalive: true });
    };
    window.addEventListener('pagehide', flushKeepalive);
    if (typeof document !== 'undefined' && typeof document.addEventListener === 'function') {
      document.addEventListener('visibilitychange', () => {
        if (document.visibilityState === 'hidden') {
          flushKeepalive();
        }
      });
    }
  }
  window.addEventListener('storage', (e: StorageEvent) => {
    if (e.key === ORBIT_LOCALE_KEY) {
      const orbitLocale = parseOrbitLocale(e.newValue);
      applyLocaleToDocument(orbitLocale);
      useWorkbenchStore.setState({ orbitLocale });
      return;
    }
    if (e.key === ORBIT_DESKTOP_NOTIFICATIONS_KEY) {
      useWorkbenchStore.setState({ desktopNotificationsEnabled: e.newValue !== '0' });
      return;
    }
    if (e.key === workspaceKey('orbit.curfewCutoff')) {
      const curfewCutoff = readJSON<CurfewCutoff>('orbit.curfewCutoff', defaultCurfew);
      useWorkbenchStore.setState({ curfewCutoff, curfewActive: isCurfewActive(curfewCutoff) });
      return;
    }
    if (isPreview) return;
    const taskId = parseSeenTaskKey(e.key) ?? parsePendingSeenTaskKey(e.key);
    if (!taskId || e.newValue === null) return;
    const rec = parseSeenTaskRecord(e.newValue);
    if (rec) {
      useWorkbenchStore.getState().syncSeenTaskFromStorage(taskId, rec.w, rec.es, rec.ei);
    }
  });
}
