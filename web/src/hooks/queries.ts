import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useSyncExternalStore } from 'react';
import { useQueries, useQuery, useQueryClient, type QueryClient } from '@tanstack/react-query';
import type {
  BootstrapResponse, BusBackplaneResponse, ChildTaskView, Hebi8MainResponse, ListChildrenResponse,
  MachineView, ProjectView, TaskSummary,
} from '../generated/protocol';
import {
  api, ApiError, hasDesktopBridge, getStoredClientToken, getStoredDevToken,
  readBootSnapshot, saveBootSnapshot, setStoredClientToken, setStoredDevToken,
} from '../lib/api';
import { isPreview, workspaceKey } from '../preview/mode';
import {
  readHebi8Main, readProjectTasks, readTimeline, saveHebi8Main, saveProjectTasks, watchTimeline,
} from '../lib/viewCache';
import { pipelineMark } from '../lib/bus';
import {
  attemptWatchRegistry,
  bindAttemptRawSyncToQueryClient,
  type AttemptRawSyncController,
  type BoundAttemptRawSync,
} from '../lib/attemptStream';
import { resolveClientLocalMachineId } from '../lib/ide';
import { useWorkbenchStore } from '../store/useWorkbenchStore';

export const BUS_KEY = workspaceKey('bus');
// A saved bootstrap snapshot can paint the shell but cannot authorize telemetry.
export const BusReady = createContext(true);
export function busScope(boot: BootstrapResponse) {
  return [BUS_KEY, boot.setup?.discoveryId || boot.workspaceName, boot.setup?.hubOrigin] as const;
}

function subscribeVisibility(notify: () => void) {
  document.addEventListener('visibilitychange', notify);
  return () => document.removeEventListener('visibilitychange', notify);
}

export function usePageVisible() {
  return useSyncExternalStore(subscribeVisibility, () => !document.hidden, () => false);
}

// Hidden observers go inactive. Enabling a stale observer reconciles exactly once on return.
export function useBusQuery<T>(key: readonly unknown[], read: () => Promise<T>, active: boolean, interval: number | false = 30_000) {
  const visible = usePageVisible();
  const ready = useContext(BusReady);
  return useQuery({
    queryKey: key, queryFn: read, enabled: ready && active && visible, staleTime: 0, retry: false,
    refetchInterval: ready && active && visible && interval, refetchOnWindowFocus: false, refetchOnReconnect: false,
    networkMode: 'always',
  });
}

export function refreshBus(qc: QueryClient, boot?: BootstrapResponse) {
  return qc.invalidateQueries({
    queryKey: boot ? busScope(boot) : [BUS_KEY],
    refetchType: document.hidden ? 'none' : 'active',
  });
}

export type BackplaneSample = BusBackplaneResponse & { retainedAt?: Record<string, number> };

// Partial daemon failures are HTTP 200. Preserve only previously observed sections and
// their actual sampling times. Counts absent from this sample remain unknown.
export function retainBusSections(next: BusBackplaneResponse, previous?: BackplaneSample): BackplaneSample {
  if (!previous || !next.unavailable.length) return next;
  const retainedAt: Record<string, number> = {};
  const merged: BackplaneSample = { ...next, retainedAt };
  for (const part of ['wakeTickets', 'mailboxes', 'subscriptions', 'recentFeedItems'] as const) {
    if (!next.unavailable.includes(part)) continue;
    const time = previous.unavailable.includes(part) ? previous.retainedAt?.[part] : previous.sampledAt;
    if (time === undefined) continue;
    retainedAt[part] = time;
    Object.assign(merged, { [part]: previous[part] });
  }
  return merged;
}

function backplaneKey(boot: BootstrapResponse, includeSettled: boolean) {
  const options = { includeSettled, feedLimit: 30, ticketLimit: 50 };
  return { key: [...busScope(boot), 'backplane', options], options };
}

export function useBusBackplane(boot: BootstrapResponse, active: boolean, fast: boolean, includeSettled = false) {
  const qc = useQueryClient();
  const ready = useContext(BusReady);
  const { key, options } = backplaneKey(boot, includeSettled);
  const query = useBusQuery(key, async () => {
    const next = await api.getBusBackplane(options);
    const previous = qc.getQueryData<BackplaneSample>(key)
      ?? (includeSettled ? qc.getQueryData<BackplaneSample>(backplaneKey(boot, false).key) : undefined);
    return retainBusSections(next, previous);
  }, active, fast ? 5_000 : 60_000);
  const wasFast = useRef(fast);
  useEffect(() => {
    if (ready && active && fast && !wasFast.current && !document.hidden) {
      void query.refetch({ cancelRefetch: false });
    }
    wasFast.current = fast;
  }, [ready, active, fast, query.refetch]);
  // The settled sample is a superset. Feed the inactive navigation observer without another GET.
  useEffect(() => {
    const sample = query.data;
    if (!includeSettled || !active || !sample) return;
    qc.setQueryData<BackplaneSample>(backplaneKey(boot, false).key, (old) =>
      old && old.sampledAt >= sample.sampledAt ? old : {
        ...sample, wakeTickets: sample.wakeTickets.filter((t) => t.state !== 'acked' && t.state !== 'skipped'),
      });
  }, [active, boot, includeSettled, query.data, qc]);
  return query;
}

export function usePipelineMark(boot: BootstrapResponse, active = false) {
  const query = useBusBackplane(boot, active, false);
  return pipelineMark(query.data?.counts);
}

export function useBootstrap(enabled = true) {
  const attemptedHandoff = useRef(false);
  const restoreDesktopAuth = async () => {
    if (attemptedHandoff.current || !hasDesktopBridge()) return false;
    attemptedHandoff.current = true;
    try {
      const { code } = await api.requestDesktopAuthHandoff();
      const { clientToken, machineId } = await api.claimAuthHandoff(code);
      setStoredClientToken(clientToken);
      setStoredDevToken('');
      if (machineId) useWorkbenchStore.getState().setLocalMachineId(machineId);
      return true;
    } catch {
      // The Hub may allow a direct local connection or require manual pairing.
      return false;
    }
  };
  return useQuery({
    queryKey: ['bootstrap'],
    enabled,
    staleTime: 10_000,
    placeholderData: enabled ? readBootSnapshot : undefined,
    retry: (count, error) => count < 1 && !(error instanceof ApiError && error.status === 401),
    queryFn: async () => {
      if (isPreview) return api.bootstrap();
      if (!getStoredClientToken() && !getStoredDevToken()) await restoreDesktopAuth();
      const boot = await api.bootstrap().catch(async (error) => {
        if (!(error instanceof ApiError && error.status === 401) || !await restoreDesktopAuth()) throw error;
        return api.bootstrap();
      });
      saveBootSnapshot(boot);
      return boot;
    },
  });
}

export function useMachines(enabled = true, refetchInterval: number | false = false) {
  return useQuery({
    queryKey: ['machines'], queryFn: api.listMachines, enabled,
    staleTime: refetchInterval || 60_000, refetchInterval,
  });
}

// Only the mounted machine list and workspace popover poll. Keep the bootstrap view while offline.
export function useVisibleMachines(initial: MachineView[]) {
  return useMachines(true, 15_000).data ?? initial;
}

export function useNetworkSettings(enabled = true) {
  return useQuery({
    queryKey: ['network-settings'],
    queryFn: api.getNetworkSettings,
    enabled,
    staleTime: 15_000,
  });
}

export function useClientDevices(enabled = true) {
  return useQuery({
    queryKey: ['client-devices'],
    queryFn: api.listClients,
    enabled,
    staleTime: 15_000,
  });
}

export function useDesktopLocalCore(enabled = true) {
  return useQuery({
    queryKey: ['desktop-local-core'],
    queryFn: api.getDesktopLocalCoreStatus,
    enabled,
    staleTime: 5_000,
    retry: false,
  });
}

function isActiveUpdatePhase(state?: string | null): boolean {
  return (
    state === 'checking' ||
    state === 'downloading' ||
    state === 'verifying' ||
    state === 'installing' ||
    state === 'restarting'
  );
}

export function useFleetUpdates(enabled = true, forcePoll = false) {
  return useQuery({
    queryKey: ['fleet-updates'],
    queryFn: api.getFleetUpdateStatus,
    enabled,
    refetchIntervalInBackground: forcePoll,
    staleTime: 15_000,
    refetchInterval: (query) => {
      if (forcePoll) return 3_000;
      const data = query.state.data;
      if (!data) return false;
      if (isActiveUpdatePhase(data.fleetJob?.state)) return 3_000;
      if ((data.nodes ?? []).some((n) => isActiveUpdatePhase(n.state))) return 3_000;
      return false;
    },
  });
}

export function useDesktopLocalUpdate(enabled = true, forcePoll = false) {
  return useQuery({
    queryKey: ['desktop-local-update'],
    queryFn: api.getDesktopUpdateStatus,
    enabled,
    staleTime: 5_000,
    retry: false,
    refetchInterval: (query) => {
      if (forcePoll) return 1_000;
      return isActiveUpdatePhase(query.state.data?.state) ? 1_000 : false;
    },
  });
}

export function useRolloverSettings(enabled = true) {
  return useQuery({
    queryKey: ['rollover-settings'],
    queryFn: api.getRolloverSettings,
    enabled,
    staleTime: 15_000,
    retry: false,
  });
}

export function useAllTasks(opts?: {
  limit?: number;
  excludeProject?: string;
  projectId?: string;
  q?: string;
  archived?: 'active' | 'only' | 'all';
  enabled?: boolean;
}) {
  const trimmedQ = opts?.q?.trim() ?? '';
  const archived = opts?.archived ?? 'active';
  return useQuery({
    queryKey: ['all-tasks', opts?.excludeProject ?? '', opts?.projectId ?? '', archived, opts?.limit ?? 80, trimmedQ],
    queryFn: () =>
      api.listAllTasks({
        limit: opts?.limit,
        excludeProject: opts?.excludeProject,
        projectId: opts?.projectId,
        q: trimmedQ || undefined,
        archived,
      }),
    enabled: opts?.enabled ?? true,
    staleTime: 10_000,
  });
}

export function useArchivedTasks(opts?: {
  projectId?: string;
  machineId?: string;
  q?: string;
  sort?: 'archived_at' | 'updated_at' | 'title';
  limit?: number;
  enabled?: boolean;
}) {
  const trimmedQ = opts?.q?.trim() ?? '';
  const sort = opts?.sort ?? 'archived_at';
  return useQuery({
    queryKey: ['archived-tasks', opts?.projectId ?? '', opts?.machineId ?? '', sort, opts?.limit ?? 200, trimmedQ],
    queryFn: () =>
      api.listTasksWithMeta({
        limit: opts?.limit ?? 200,
        projectId: opts?.projectId || undefined,
        machineId: opts?.machineId || undefined,
        q: trimmedQ || undefined,
        archived: 'only',
        sort,
        topLevelOnly: true,
      }),
    enabled: opts?.enabled ?? true,
    staleTime: 10_000,
    placeholderData: (prev) => prev,
  });
}

export function useGlobalArtifacts(enabled = true) {
  return useQuery({
    queryKey: ['global-artifacts'],
    queryFn: api.listGlobalArtifacts,
    enabled,
    staleTime: 10_000,
  });
}

async function loadProjectTasks(projectId: string) {
  const tasks = await api.listProjectTasks(projectId);
  saveProjectTasks(projectId, tasks);
  return tasks;
}

export function useProjectTasks(
  projectId: string | undefined,
  enabled = true,
  archived: 'active' | 'only' | 'all' = 'active',
) {
  const wsStatus = useWorkbenchStore((s) => s.wsStatus);
  return useQuery({
    queryKey: archived === 'active' ? ['project-tasks', projectId] : ['project-tasks', projectId, archived],
    queryFn: () => archived === 'active' ? loadProjectTasks(projectId!) : api.listProjectTasks(projectId!, archived),
    enabled: !!projectId && enabled,
    staleTime: wsStatus === 'live' ? 30_000 : 10_000,
    placeholderData: () => enabled && projectId && archived === 'active' ? readProjectTasks()[projectId] : undefined,
  });
}

export function useMachineSSHCandidates(machine?: MachineView | null, enabled = true) {
  return useQuery({
    queryKey: [
      'ssh-candidates',
      machine?.machineId ?? '',
      machine?.tailscaleHost ?? '',
      machine?.sshAlias ?? '',
      machine?.displayAlias || machine?.displayName || '',
    ],
    queryFn: () => api.getMachineSSHCandidates(machine!),
    enabled: !!machine && enabled,
    staleTime: 60_000,
    retry: false,
  });
}

/**
 * Reuses the exact `useMachineSSHCandidates` cache key and client local-machine detection as `IdeOpenButton`
 * to resolve the recommended `~/.ssh/config` host alias for remote `<Md />` file links without duplicate requests.
 */
export function useMdLinkRecommendedSshHost(
  machineId: string | undefined,
  machines: MachineView[] | undefined,
  enabled = true,
): string | undefined {
  const storedLocalId = useWorkbenchStore((s) => s.localMachineId);
  const list = machines ?? [];
  const effectiveLocalId = resolveClientLocalMachineId({ machines: list, storedLocalId });
  const targetMachine = machineId ? (list.find((m) => m.machineId === machineId) ?? null) : null;
  const isRemote = !!targetMachine && effectiveLocalId !== targetMachine.machineId;
  const sshQ = useMachineSSHCandidates(targetMachine, enabled && isRemote);
  return sshQ.data?.recommended || undefined;
}

export function useRyugiArtifactContent(
  deliveryId: string | undefined,
  bindingId: string | undefined,
  enabled = true,
) {
  return useQuery({
    queryKey: ['ryugi-content', deliveryId, bindingId],
    queryFn: () => api.getRyugiArtifactContent(deliveryId!, bindingId!),
    enabled: !!deliveryId && !!bindingId && enabled,
    staleTime: 60_000,
    retry: false,
  });
}

export function useProjectSuggestions(projectId: string | undefined, enabled = true) {
  return useQuery({
    queryKey: ['project-suggestions', projectId],
    queryFn: () => api.getProjectSuggestions(projectId!),
    enabled: !!projectId && enabled,
    staleTime: 30_000,
  });
}

/** Fetches task lists for many projects at once (sidebar tree, ⌘K search, "全部" session filter). */
export function useManyProjectTasks(projects: ProjectView[], enabled = true) {
  const wsStatus = useWorkbenchStore((s) => s.wsStatus);
  const snapshots = useMemo(() => enabled ? readProjectTasks() : {}, [enabled]);
  const results = useQueries({
    queries: projects.map((p) => ({
      queryKey: ['project-tasks', p.projectId],
      queryFn: () => loadProjectTasks(p.projectId),
      enabled,
      staleTime: wsStatus === 'live' ? 30_000 : 10_000,
      placeholderData: snapshots[p.projectId],
    })),
  });
  const byProject: Record<string, TaskSummary[]> = {};
  projects.forEach((p, i) => {
    byProject[p.projectId] = results[i]?.data ?? [];
  });
  return byProject;
}

export function cachedTaskSummary(qc: QueryClient, taskId: string, boot: BootstrapResponse): TaskSummary | ChildTaskView | undefined {
  for (const prefix of ['project-tasks', 'all-tasks']) {
    for (const [, tasks] of qc.getQueriesData<TaskSummary[]>({ queryKey: [prefix] })) {
      const task = tasks?.find((t) => t.taskId === taskId);
      if (task) return task;
    }
  }
  const active = (qc.getQueryData<BootstrapResponse>(['bootstrap']) ?? boot).activeTasks.find((t) => t.taskId === taskId);
  if (active) return active;
  for (const [, data] of qc.getQueriesData<ListChildrenResponse>({ queryKey: ['task-children'] })) {
    const child = data?.children.find((t) => t.taskId === taskId);
    if (child) return child;
  }
  // Observer placeholders are not in the QueryClient cache.
  return Object.values(readProjectTasks()).flat().find((t) => t.taskId === taskId);
}

export function prefetchTimeline(qc: QueryClient, taskId: string) {
  if (isPreview) return;
  void qc.prefetchQuery({
    queryKey: ['task-timeline', taskId], queryFn: () => api.getTaskTimeline(taskId), staleTime: 15_000,
  });
}

export function useTimeline(taskId: string | undefined, remember = true) {
  const qc = useQueryClient();
  const wsStatus = useWorkbenchStore((s) => s.wsStatus);
  const query = useQuery({
    queryKey: ['task-timeline', taskId],
    queryFn: () => api.getTaskTimeline(taskId!),
    placeholderData: useCallback(() => taskId ? readTimeline(taskId) : undefined, [taskId]),
    staleTime: wsStatus === 'live' ? 30_000 : 0,
    enabled: !!taskId,
  });
  // Only actual views promote an entry in the LRU, never a hover prefetch.
  useEffect(() => {
    if (remember && query.data && !query.isPlaceholderData) return watchTimeline(qc, query.data);
  }, [qc, query.data, query.isPlaceholderData, remember]);
  return query;
}

export function useTaskChildren(taskId: string | undefined, enabled = true, includeArchived = false) {
  const wsStatus = useWorkbenchStore((s) => s.wsStatus);
  return useQuery({
    queryKey: ['task-children', taskId, includeArchived ? 'all' : 'active'],
    queryFn: () => api.listChildren(taskId!, includeArchived),
    enabled: !!taskId && enabled,
    staleTime: 5_000,
    refetchInterval: (query) => {
      const children = query.state.data?.children ?? [];
      const hasLive = children.some(
        (c) =>
          c.state === 'running' ||
          c.state === 'queued' ||
          c.state === 'waiting_approval' ||
          c.state === 'waiting_resource' ||
          c.openApprovalCount > 0,
      );
      return hasLive && wsStatus !== 'live' ? 4_000 : false;
    },
  });
}

export function useBoard(taskId: string | undefined, enabled = true) {
  return useQuery({
    queryKey: ['task-board', taskId],
    queryFn: () => api.getBoard(taskId!),
    enabled: !!taskId && enabled,
  });
}

export function useWorkerStream(taskId: string | undefined, workerName: string | undefined, live: boolean) {
  return useQuery({
    queryKey: ['worker-stream', taskId, workerName],
    queryFn: () => api.getWorkerStream(taskId!, workerName!),
    enabled: !!taskId && !!workerName,
    // Raw ACP frames never travel over the client WS, so a working worker is tailed by light polling.
    refetchInterval: live ? 3000 : false,
  });
}

export function useDelivery(deliveryId: string | undefined) {
  return useQuery({
    queryKey: ['delivery', deliveryId],
    queryFn: () => api.getDelivery(deliveryId!),
    enabled: !!deliveryId,
  });
}

/** Recent approvals (any state) so inbox rows can tell "still pending" from "already decided / expired". */
export function useRecentApprovals(enabled = true) {
  return useQuery({
    queryKey: ['approvals', 'recent'],
    queryFn: () => api.listApprovals(),
    enabled,
  });
}

export function usePAThreads() {
  return useQuery({ queryKey: ['pa-threads'], queryFn: api.listPAThreads });
}

export function usePAThread(threadId: string | undefined) {
  return useQuery({
    queryKey: ['pa-thread', threadId],
    queryFn: () => api.getPAThread(threadId!),
    enabled: !!threadId,
  });
}

async function loadHebi8Main() {
  const main = await api.getHebi8Main();
  saveHebi8Main(main);
  return main;
}

export function cachedHebi8Task(qc: QueryClient) {
  return qc.getQueryData<Hebi8MainResponse>(['hebi8-main'])?.task ?? readHebi8Main()?.task;
}

export function prefetchHebi8(qc: QueryClient) {
  if (isPreview) return;
  const taskId = cachedHebi8Task(qc)?.taskId;
  void qc.prefetchQuery({ queryKey: ['hebi8-main'], queryFn: loadHebi8Main, staleTime: 15_000 });
  if (taskId) prefetchTimeline(qc, taskId);
}

export function useHebi8Main(enabled = true) {
  const wsStatus = useWorkbenchStore((s) => s.wsStatus);
  return useQuery({
    queryKey: ['hebi8-main'],
    queryFn: loadHebi8Main,
    enabled,
    placeholderData: enabled ? readHebi8Main : undefined,
    staleTime: wsStatus === 'live' ? 30_000 : 0,
  });
}

export function useHebi8Line(enabled = true) {
  return useQuery({
    queryKey: ['hebi8-line'],
    queryFn: api.getHebi8Line,
    enabled,
    staleTime: 10_000,
  });
}

export function useHebi8Expand(nodeId: string | undefined, opts?: { offset?: number; limit?: number; enabled?: boolean }) {
  const offset = opts?.offset ?? 0;
  const limit = opts?.limit ?? 20;
  return useQuery({
    queryKey: ['hebi8-expand', nodeId, offset, limit],
    queryFn: () => api.expandHebi8Node(nodeId!, { offset, limit }),
    enabled: !!nodeId && (opts?.enabled ?? true),
    staleTime: 30_000,
  });
}

const rawSyncByClient = new WeakMap<QueryClient, BoundAttemptRawSync>();

function getBoundAttemptRawSync(qc: QueryClient): BoundAttemptRawSync {
  let bound = rawSyncByClient.get(qc);
  if (!bound) {
    bound = bindAttemptRawSyncToQueryClient(qc);
    rawSyncByClient.set(qc, bound);
  }
  return bound;
}

export function getAttemptRawSyncController(qc: QueryClient): AttemptRawSyncController {
  return getBoundAttemptRawSync(qc).controller;
}

/** Marks an attempt as requiring a contiguous HTTP catchup from its independent `httpCursor` and refetches if active. */
export function scheduleAttemptRawCatchup(qc: QueryClient, attemptId: string, targetSeq = 0) {
  if (!attemptId) return;
  getAttemptRawSyncController(qc).markNeedsCatchup(attemptId, targetSeq);
  void qc.invalidateQueries({ queryKey: ['attempt-raw', attemptId], exact: true, refetchType: 'active' }, { cancelRefetch: false });
}

/**
 * Real-time raw ACP stream for one attempt:
 * - Tracks an independent contiguous `httpCursor` per attempt (NEVER advanced by high-seq WS pushes).
 * - Automatically resets `httpCursor = 0` whenever React Query GCs/removes or clears the cache entry.
 * - Multi-page catchup continues cleanly across passes for >10,000-frame attempts until a short page is reached.
 * - While `opts.live` is true, registers `attemptId` in `attemptWatchRegistry` so `/ws/client`
 *   pushes live `raw_acp` chunks directly into `['attempt-raw', attemptId]` in-place (zero 2s polling).
 * - Automatically falls back to 2s HTTP polling only while WS is disconnected/reconnecting.
 */
export function useAttemptRaw(attemptId: string | undefined, opts: { enabled: boolean; live: boolean }) {
  const qc = useQueryClient();
  const wsStatus = useWorkbenchStore((s) => s.wsStatus);
  const watching = !!attemptId && opts.enabled && opts.live;
  const boundSync = getBoundAttemptRawSync(qc);
  const settled = !opts.live && boundSync.controller.isSettled(attemptId);
  const lastLive = useRef<string | undefined>(undefined);

  useEffect(() => {
    if (!attemptId || !opts.enabled) return;
    const release = watching ? attemptWatchRegistry.retain(attemptId) : undefined;
    if (!watching) {
      attemptWatchRegistry.forget(attemptId);
      if (lastLive.current === attemptId) scheduleAttemptRawCatchup(qc, attemptId);
    }
    lastLive.current = watching ? attemptId : undefined;
    return () => {
      release?.();
      if (watching) boundSync.controller.markNeedsCatchup(attemptId);
    };
  }, [attemptId, opts.enabled, watching, boundSync, qc]);

  return useQuery({
    enabled: !!attemptId && opts.enabled,
    refetchInterval: watching && wsStatus !== 'live' ? 2000 : false,
    queryKey: ['attempt-raw', attemptId],
    queryFn: async () => {
      const id = attemptId!;
      const res = await boundSync.fetchAndMergePass(id, (aid, afterSeq, limit) => api.getAttemptRaw(aid, afterSeq, limit));
      if (res.needsMore) {
        window.setTimeout(() => {
          void qc.invalidateQueries({ queryKey: ['attempt-raw', id], exact: true, refetchType: 'active' }, { cancelRefetch: false });
        }, 0);
      }
      return res.merged;
    },
    staleTime: settled ? Infinity : 0,
    refetchOnMount: settled ? false : 'always',
  });
}
