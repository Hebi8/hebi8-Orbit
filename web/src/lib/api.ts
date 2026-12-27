import { isPreview, workspaceKey } from '../preview/mode';
import { blobPath, cachedBlob, putCachedBlob, saveBlob } from './blobCache';
import { nextHttpRequestStamp, parseHubSeqHeader, recordHttpHubSeq } from './freshness';
import { isCurfewActive } from './orbit';
import { registerSeenSyncTransport, useWorkbenchStore } from '../store/useWorkbenchStore';
import type {
  GateInput, GitHubPollResult, GitHubSource, GitHubSourceInput, RSSInput, RSSPollResult, RSSSource,
  Schedule, ScheduleInput, Subscription, SubscriptionInput, WakeGate, WebhookInput, WebhookSource,
} from './bus';
import type {
  Adapter,
  ArmChallengeRequest,
  ArmChallengeResponse,
  ArmDisarmResponse,
  ArmRequestView,
  ArmSetupLinkResponse,
  ArmStatusResponse,
  ArmVerifyRequest,
  ArmVerifyResponse,
  AudioPolishRequest,
  AudioPolishResponse,
  AudioSpeechRequest,
  AudioTranscribeResponse,
  CreateArmRequestBody,
  CreateArmRequestResponse,
  UpdateVoiceSettingsRequest,
  VoiceInterruptRequest,
  VoiceInterruptResponse,
  VoiceProviderMode,
  VoiceSettingsView,
  BusBackplaneResponse,
  BusMessagePeekResponse,
  WorkspacePresence,
  UpdateWorkspacePresenceRequest,
  AgentAuthSessionResponse,
  FleetUpdateStatusResponse,
  TriggerUpdateRequest,
  TriggerUpdateResponse,
  UpdateConfig,
  DesktopUpdateStatus,
  ApprovalState,
  ApprovalView,
  ArchiveTaskResponse,
  AttemptRawEventsResponse,
  BindScratchTaskResponse,
  BootstrapResponse,
  CancelTaskResponse,
  ClaimAuthHandoffResponse,
  ClientDeviceView,
  CompleteOnboardingRequest,
  CompleteOnboardingResponse,
  ContextDecision,
  CreateAnnotationRequest,
  CreateAnnotationResponse,
  CreateChildTaskRequest,
  CreatePairingCodeRequest,
  CreatePairingCodeResponse,
  CreateProjectLocationRequest,
  CreateProjectPartRequest,
  CreateProjectRequest,
  CreateProjectResponse,
  CreateTaskRequest,
  CreateTaskResponse,
  CreateTaskSourceInput,
  DecideApprovalRequest,
  DecideApprovalResponse,
  DeleteAnnotationResponse,
  DeleteTaskResponse,
  DeliveryDetailResponse,
  DismissSuggestionRequest,
  DispatchAnnotationsRequest,
  DispatchAnnotationsResponse,
  FollowupTaskRequest,
  FollowupTaskResponse,
  GlobalArtifactView,
  GoalTrailView,
  MarkTasksSeenRequest,
  MarkTasksSeenResponse,
  TaskReactionRequest,
  TaskReactionResponse,
  UpdateTaskGoalRequest,
  Hebi8ExpandResponse,
  Hebi8FoldRequest,
  Hebi8FoldResponse,
  Hebi8InboxAckRequest,
  Hebi8InboxAckResponse,
  Hebi8InboxResponse,
  Hebi8LineResponse,
  Hebi8MainResponse,
  Hebi8PinResponse,
  HubHandoverRequest,
  HubHandoverResponse,
  IDEScheme,
  ImportMachineMCPsRequest,
  ListArtifactsResponse,
  ListChildrenResponse,
  ListClientsResponse,
  ListDirsResponse,
  ListMachinesResponse,
  ListTasksResponse,
  LogoutClientResponse,
  MachineAgentActionResponse,
  MachineMCPCatalogResponse,
  MachineQuotasResponse,
  MachineView,
  RefreshMachineQuotasRequest,
  NetworkDiscoverResponse,
  NetworkSettingsView,
  PABriefRequest,
  PABriefResponse,
  PAChatRequest,
  PAChatResponse,
  PAStateView,
  PAThread,
  PAThreadDetailResponse,
  PairClientResponse,
  PairingCodeStatusResponse,
  PendingInput,
  ProjectLocationView,
  ProjectPartView,
  ProjectSuggestionsResponse,
  ProjectView,
  PromoteFolderChangesResponse,
  RecordContextDecisionRequest,
  RetryTaskRequest,
  RetryTaskResponse,
  RevokeClientResponse,
  RyugiArtifactContentResponse,
  RyugiOpenResponse,
  RyugiSyncResponse,
  SSHCandidatesResponse,
  SessionRolloverConfig,
  StartAgentAuthRequest,
  SubmitAgentAuthInputRequest,
  TailscaleDisableResponse,
  TailscaleEnableRequest,
  TailscaleEnableResponse,
  TaskCheckpointResponse,
  TaskCodeDiffResponse,
  TaskCodeReviewResponse,
  TaskContextDecisionsResponse,
  TaskContextInputsResponse,
  TaskHumanNotifyStateResponse,
  TaskSource,
  TaskSummary,
  TaskTimelineResponse,
  TaskTranscriptResponse,
  UpdateMachineAgentRequest,
  UpdateMachineRequest,
  UpdateNetworkSettingsRequest,
  UpdateProjectLocationRequest,
  UpdateProjectPartRequest,
  UpdateProjectSettingsRequest,
  UpdateTaskMCPsRequest,
  UpdateTaskMCPsResponse,
  UpsertMachineMCPRequest,
  WSTicketResponse,
  WorkerStreamResponse,
  WorkingViewResponse,
} from '../generated/protocol';
import {
  buildDesktopHelperEndpoint,
  parseDesktopHelperPort,
  parseLocalCoreHelperResponse,
  type HandoverCallResult,
  type LocalCoreHelperStatus,
} from './v41';

import { getStoredClientToken, getStoredDevToken, saveBootSnapshot } from './viewCache';
export {
  getStoredClientToken, getStoredDevToken, readBootSnapshot, saveBootSnapshot, setStoredClientToken, setStoredDevToken,
} from './viewCache';

const DESKTOP_FLAG_KEY = workspaceKey('orbit.desktopShell');
const DESKTOP_HELPER_PORT_KEY = workspaceKey('orbit.desktopHelperPort');

declare global {
  interface Window {
    mygo?: { call<T>(method: string, ...args: unknown[]): Promise<T> };
  }
}

function nativeDesktop() {
  if (!isPreview && typeof window !== 'undefined' && typeof window.mygo?.call === 'function') {
    return window.mygo;
  }
}

export function hasDesktopBridge(): boolean {
  return !isPreview && (!!nativeDesktop() || getDesktopHelperPort() !== null);
}

export function detectAndRememberDesktopShell(): boolean {
  try {
    const sp = new URLSearchParams(window.location.search);
    let dirty = false;
    const isDesktopParam = sp.get('orbitDesktop') === '1';
    if (isDesktopParam) {
      sessionStorage.setItem(DESKTOP_FLAG_KEY, '1');
      sp.delete('orbitDesktop');
      dirty = true;
    }
    const isDesktopNow = isDesktopParam || isDesktopShell();
    const rawHelperPort = sp.get('desktopHelper');
    if (rawHelperPort !== null) {
      const port = isDesktopNow ? parseDesktopHelperPort(rawHelperPort) : null;
      if (port !== null) {
        sessionStorage.setItem(DESKTOP_HELPER_PORT_KEY, String(port));
      } else {
        sessionStorage.removeItem(DESKTOP_HELPER_PORT_KEY);
      }
      sp.delete('desktopHelper');
      dirty = true;
    }
    if (dirty) {
      // Strip query params cleanly without reloading
      const rest = sp.toString();
      const nextURL = window.location.pathname + (rest ? `?${rest}` : '') + window.location.hash;
      window.history.replaceState(null, '', nextURL);
    }
    return isDesktopNow;
  } catch {
    return !!nativeDesktop();
  }
}

export function getDesktopHelperPort(): number | null {
  try {
    if (isPreview || !isDesktopShell()) return null;
    return parseDesktopHelperPort(sessionStorage.getItem(DESKTOP_HELPER_PORT_KEY));
  } catch {
    return null;
  }
}

export function isDesktopShell(): boolean {
  if (nativeDesktop()) return true;
  try {
    return sessionStorage.getItem(DESKTOP_FLAG_KEY) === '1';
  } catch {
    return false;
  }
}

export function getHubOrigin(): string {
  if (typeof document !== 'undefined') {
    const meta = document.querySelector<HTMLMetaElement>('meta[name="orbit-hub-origin"]');
    const val = meta?.content?.trim();
    if (val) return val.replace(/\/+$/, '');
  }
  return typeof window !== 'undefined' ? window.location.origin : '';
}

/**
 * Returns `'same-origin'` when served through the permanent `127.0.0.1` desktop loopback
 * gateway so WKWebView sends the mandatory `__orbit_desktop_gw` HttpOnly SameSite=Strict cookie.
 * Preserves cookie-less `'omit'` for direct-Hub browser access.
 */
export function apiCredentials(): RequestCredentials {
  if (typeof document !== 'undefined') {
    if (
      document.querySelector('meta[name="orbit-hub-origin"]') ||
      document.querySelector('meta[name="orbit-desktop-loopback"]')
    ) {
      return 'same-origin';
    }
  }
  return 'omit';
}

export function openDesktopSetup(target?: { origin?: string; hostName?: string; discoveryId?: string }) {
  if (isPreview) return;
  const q = new URLSearchParams();
  if (target?.origin) q.set('origin', target.origin);
  if (target?.hostName) q.set('host', target.hostName);
  if (target?.discoveryId) q.set('discoveryId', target.discoveryId);
  const qs = q.toString();
  window.location.href = qs ? `orbit-desktop://setup?${qs}` : 'orbit-desktop://setup';
}

export class ApiError extends Error {
  readonly status: number;
  readonly code: string;
  constructor(status: number, code: string, message: string) {
    super(message);
    this.status = status;
    this.code = code;
  }
}

type FetchOptions = Omit<RequestInit, 'body'> & {
  idempotencyKey?: string;
  json?: unknown;
};

export function workOffline(s: ReturnType<typeof useWorkbenchStore.getState>) {
  return s.wsStatus === 'reconnecting' || s.hubLatency === null || s.previewPhase === 'coasting';
}

export function assertWorkWrite(requireOnline = true) {
  const state = useWorkbenchStore.getState();
  if (state.curfewActive || state.previewPhase === 'umbra' || isCurfewActive(state.curfewCutoff)) {
    throw new ApiError(0, 'CURFEW_ACTIVE', '已转入夜间背阳静默 · 明日自动接续');
  }
  if (requireOnline && (state.previewPhase === 'coasting' || globalThis.navigator?.onLine === false)) {
    throw new ApiError(0, 'OFFLINE', '连接已中断，恢复后请重新提交');
  }
}

export async function apiFetch<T>(path: string, options: FetchOptions = {}): Promise<T> {
  const { idempotencyKey, json, ...init } = options;
  const headers = new Headers(init.headers);
  const method = (init.method ?? 'GET').toUpperCase();
  const isWrite = method === 'POST' || method === 'PUT' || method === 'PATCH' || method === 'DELETE';

  const authorizing = method === 'PATCH' && /^\/api\/machines\/[^/]+$/.test(path)
    && (json as UpdateMachineRequest).allowedRoots !== undefined;
  const liveAction = method === 'POST' && /^\/api\/(tasks\/[^/]+\/(children|context\/(decisions|goals)|reactions)|hebi8\/(decisions|inbox\/ack))$/.test(path);
  const isHumanReadOrNotifyPref =
    path === '/api/tasks/seen' ||
    /^\/api\/tasks\/[^/]+\/(human-ack|subscription)$/.test(path);
  if (isWrite && (path.startsWith('/api/v1/bus/') || authorizing || liveAction)) {
    assertWorkWrite();
  } else if (
    isWrite &&
    !isHumanReadOrNotifyPref &&
    /^\/api\/(tasks|approvals|deliveries|annotations|hebi8|pa\/chat|projects\/[^/]+\/tasks)(\/|$)/.test(path)
  ) {
    assertWorkWrite(false);
  }

  let body: BodyInit | undefined;
  if (json !== undefined) {
    body = JSON.stringify(json);
    headers.set('Content-Type', 'application/json');
  }
  if (isWrite) {
    // CSRF discipline: every state-changing request carries the custom header.
    headers.set('X-Orbit-Request', '1');
  }
  if (idempotencyKey) {
    headers.set('Idempotency-Key', idempotencyKey);
  }
  const clientToken = getStoredClientToken();
  const devToken = getStoredDevToken();
  if (clientToken) {
    headers.set('Authorization', `Bearer ${clientToken}`);
  } else if (devToken) {
    headers.set('X-Orbit-Dev-Token', devToken);
  }

  const requestStamp = nextHttpRequestStamp();
  const resp = await fetch(path, {
    ...init,
    method,
    body,
    headers,
    credentials: init.credentials ?? apiCredentials(), // 'same-origin' on desktop loopback gateway or explicit opt-in, 'omit' on direct Hub
  });

  const hubSeq = parseHubSeqHeader(resp.headers?.get?.('X-Orbit-Hub-Seq'));

  if (!resp.ok) {
    if (resp.status === 401) saveBootSnapshot(null);
    let message = `HTTP ${resp.status}`;
    let code = '';
    try {
      const errBody = (await resp.json()) as { code?: string; message?: string; error?: string };
      code = errBody.code ?? '';
      const detail = errBody.message || errBody.error;
      const secret = (json as WebhookInput | undefined)?.secret_hmac;
      if (detail && !(secret && detail.includes(secret)) && !/sha256=|signature-256|secret_hmac/i.test(detail)) {
        message = code ? `${code}: ${detail}` : detail;
      }
    } catch {
      // ignore non-json error bodies
    }
    throw new ApiError(resp.status, code, message);
  }

  if (hubSeq !== null) {
    recordHttpHubSeq(hubSeq, method, path, requestStamp);
  }

  return (await resp.json()) as T;
}

const enc = encodeURIComponent;

const bus = '/api/v1/bus';
function busQuery(path: string, params: Record<string, string | number | undefined>) {
  const query = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) if (v !== undefined) query.set(k, String(v));
  return `${bus}/${path}${query.size ? '?' + query : ''}`;
}

export function webhookURL(boot: BootstrapResponse, sourceId: string): string {
  const hub = boot.setup?.hubOrigin || boot.setup?.hubHost?.hubOrigin || (!isDesktopShell() && location.origin);
  return hub ? `${new URL(hub).origin}/api/hooks/${enc(sourceId)}` : '';
}

export interface DesktopNotificationSupport {
  supported: boolean;
}

export interface DesktopNotificationRequest {
  id?: string;
  taskId: string;
  projectId?: string;
  title: string;
  body?: string;
}

export async function getDesktopNotificationSupport(): Promise<DesktopNotificationSupport> {
  const bridge = nativeDesktop();
  if (!bridge) return { supported: false };
  try {
    const res = await bridge.call<DesktopNotificationSupport>('OrbitDesktop.GetNotificationSupport');
    return { supported: Boolean(res?.supported) };
  } catch {
    return { supported: false };
  }
}

export async function showDesktopNotification(req: DesktopNotificationRequest): Promise<boolean> {
  const bridge = nativeDesktop();
  if (!bridge) return false;
  try {
    return Boolean(await bridge.call<boolean>('OrbitDesktop.ShowNotification', req));
  } catch {
    return false;
  }
}

// mygo v0.10.0 takes positional arguments after the fully qualified Go method.
// A rejected IPC call is final, including an origin rejection during a network switch.
async function desktopRequest<T>(
  method: string, args: unknown[], path: Parameters<typeof buildDesktopHelperEndpoint>[1], body?: object,
): Promise<T> {
  const bridge = nativeDesktop();
  if (bridge) return bridge.call<T>(`OrbitDesktop.${method}`, ...args);
  const port = getDesktopHelperPort();
  const url = port && buildDesktopHelperEndpoint(port, path);
  if (!url) throw new Error('当前环境不支持桌面端操作');
  const resp = await fetch(url, {
    method: body ? 'POST' : 'GET', credentials: 'omit',
    headers: { 'X-Orbit-Request': '1', ...(body && { 'Content-Type': 'application/json' }) },
    body: JSON.stringify(body),
  });
  const data = await resp.json();
  if (!resp.ok) throw new ApiError(resp.status, '', data.error || `HTTP ${resp.status}`);
  return data;
}

async function readBlob(path: string, headers: Headers): Promise<Blob> {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), 20_000);
  try {
    const resp = await fetch(path, { headers, credentials: apiCredentials(), signal: controller.signal });
    if (!resp.ok) throw new ApiError(resp.status, '', `读取文件失败 (HTTP ${resp.status})`);
    return await resp.blob();
  } catch (error) {
    if (controller.signal.aborted) throw new ApiError(408, 'ERR_BLOB_TIMEOUT', '读取文件超时');
    throw error;
  } finally {
    clearTimeout(timer);
  }
}

export const api = {
  getBusBackplane({ includeSettled = false, feedLimit = 30, ticketLimit = 50 }: {
    includeSettled?: boolean; feedLimit?: number; ticketLimit?: number;
  } = {}): Promise<BusBackplaneResponse> {
    return apiFetch(busQuery('backplane', { includeSettled: Number(includeSettled), feedLimit, ticketLimit }));
  },
  getBusPresence(): Promise<WorkspacePresence> {
    return apiFetch(`${bus}/presence`);
  },
  updateBusPresence({ status, note }: Required<UpdateWorkspacePresenceRequest>): Promise<WorkspacePresence> {
    return apiFetch(`${bus}/presence`, { method: 'PUT', json: { status, note } });
  },
  listBusWebhooks(): Promise<{ webhooks: WebhookSource[] }> {
    return apiFetch(`${bus}/webhooks`);
  },
  upsertBusWebhook(input: WebhookInput): Promise<WebhookSource> {
    return apiFetch(`${bus}/webhooks`, { method: 'POST', json: input });
  },
  deleteBusWebhook(sourceId: string): Promise<{ source_id: string; deleted: boolean }> {
    return apiFetch(`${bus}/webhooks/${enc(sourceId)}`, { method: 'DELETE' });
  },
  listBusRSS(): Promise<{ sources: RSSSource[] }> {
    return apiFetch(`${bus}/rss`);
  },
  upsertBusRSS({ source_id, feed_url, title, poll_interval_sec, enabled }: RSSInput): Promise<{ source: RSSSource; subscription?: Subscription }> {
    return apiFetch(`${bus}/rss`, { method: 'POST', json: { action: 'upsert', source_id, feed_url, title, poll_interval_sec, enabled } });
  },
  async pollBusRSSNow(sourceId: string): Promise<{ results: RSSPollResult[] }> {
    // An empty ID would poll every enabled source.
    if (!sourceId.trim()) throw new ApiError(400, 'ERR_INVALID_INPUT', '请选择来源');
    return apiFetch(`${bus}/rss`, { method: 'POST', json: { action: 'poll_now', source_id: sourceId } });
  },
  deleteBusRSS(sourceId: string): Promise<{ source_id: string; deleted: boolean }> {
    return apiFetch(`${bus}/rss/${enc(sourceId)}`, { method: 'DELETE' });
  },
  listBusGitHub(): Promise<{ sources: GitHubSource[] }> {
    return apiFetch(`${bus}/github`);
  },
  upsertBusGitHub(input: GitHubSourceInput): Promise<{ source: GitHubSource }> {
    return apiFetch(`${bus}/github`, { method: 'POST', json: { action: 'upsert', ...input } });
  },
  async pollBusGitHubNow(sourceId: string): Promise<{ results: GitHubPollResult[]; source?: GitHubSource }> {
    if (!sourceId.trim()) throw new ApiError(400, 'ERR_INVALID_INPUT', '请选择来源');
    return apiFetch(`${bus}/github`, { method: 'POST', json: { action: 'poll_now', source_id: sourceId } });
  },
  deleteBusGitHub(sourceId: string): Promise<{ source_id: string; deleted: boolean }> {
    return apiFetch(`${bus}/github/${enc(sourceId)}`, { method: 'DELETE' });
  },
  listBusSubscriptions({ mailboxId, topicId, includeInactive = false }: {
    mailboxId?: string; topicId?: string; includeInactive?: boolean;
  } = {}): Promise<{ subscriptions: Subscription[] }> {
    return apiFetch(busQuery('subscriptions', { mailbox_id: mailboxId, topic_id: topicId, include_inactive: Number(includeInactive) }));
  },
  subscribeBusTopic({ mailbox_id, topic_id, topic_kind, wake_mode, wake_filter }: SubscriptionInput): Promise<{ subscription: Subscription }> {
    return apiFetch(`${bus}/subscribe`, {
      method: 'POST', json: { action: 'subscribe', mailbox_id, topic_id, topic_kind, wake_mode, wake_filter },
    });
  },
  unsubscribeBusTopic({ mailbox_id, topic_id }: Pick<SubscriptionInput, 'mailbox_id' | 'topic_id'>): Promise<{ ok: boolean }> {
    return apiFetch(`${bus}/subscribe`, { method: 'POST', json: { action: 'unsubscribe', mailbox_id, topic_id } });
  },
  listBusSchedules({ state, ownerMailboxId, targetId }: {
    state?: Schedule['state'] | 'all'; ownerMailboxId?: string; targetId?: string;
  } = {}): Promise<{ schedules: Schedule[] }> {
    return apiFetch(busQuery('schedule', { state, owner_mailbox_id: ownerMailboxId, target_id: targetId }));
  },
  createBusSchedule(input: ScheduleInput): Promise<{ schedule: Schedule }> {
    return apiFetch(`${bus}/schedule`, { method: 'POST', json: { action: 'create', ...input } });
  },
  cancelBusSchedule(scheduleId: string, ownerMailboxId?: string): Promise<{ schedule: Schedule }> {
    return apiFetch(`${bus}/schedule`, { method: 'POST', json: { action: 'cancel', schedule_id: scheduleId, owner_mailbox_id: ownerMailboxId } });
  },
  listBusGates({ state }: { state?: WakeGate['state'] | 'all' } = {}): Promise<{ gates: WakeGate[] }> {
    return apiFetch(busQuery('gates', { state }));
  },
  createBusGate(input: GateInput): Promise<WakeGate> {
    return apiFetch(`${bus}/gates`, { method: 'POST', json: input });
  },
  deleteBusGate(gateId: string): Promise<WakeGate> {
    return apiFetch(`${bus}/gates/${enc(gateId)}`, { method: 'DELETE' });
  },
  async signalBusGate({ fact, evidence }: { fact: string; evidence?: string }): Promise<{
    fact: string; updated: number; triggered: WakeGate[];
  }> {
    if (!fact.trim() || Array.from(evidence ?? '').length > 500) throw new ApiError(400, 'ERR_INVALID_INPUT', '请填写事实，证据最多 500 字');
    return apiFetch(`${bus}/gates/signal`, { method: 'POST', json: { fact: fact.trim(), evidence } });
  },
  peekBusMessages({ mailboxId, afterSeq = 0, limit = 20, msgId }: {
    mailboxId: string; afterSeq?: number; limit?: number; msgId?: string;
  }): Promise<BusMessagePeekResponse> {
    return apiFetch(busQuery('messages/peek', msgId ? { mailboxId, msgId } : { mailboxId, afterSeq, limit }));
  },
  busSay(req: {
    to: string;
    body: string;
    priority?: 'normal' | 'urgent';
    wake?: boolean;
    meta?: Record<string, unknown>;
    idempotency_key?: string;
  }): Promise<{ msg_id?: string; message?: { msg_id?: string }; deduplicated?: boolean }> {
    const idempotency_key = req.idempotency_key || makeIdempotencyKey();
    return apiFetch(`${bus}/say`, {
      method: 'POST',
      json: { ...req, idempotency_key },
      idempotencyKey: idempotency_key,
    });
  },
  requestDesktopAuthHandoff(): Promise<{ code: string }> {
    return desktopRequest('RequestAuthHandoff', [], '/api/local-auth/handoff', {});
  },
  revealDesktopDownload(path: string): Promise<void> {
    return desktopRequest('RevealDownload', [path], '/api/local-downloads/reveal', { path });
  },
  revealDesktopLocalPath(path: string): Promise<void> {
    return desktopRequest('RevealLocalPath', [path], '/api/local-fs/reveal', { path });
  },
  openDesktopInIDE(req: {
    scheme: IDEScheme;
    mode: 'local' | 'ssh';
    targetMachine?: string;
    workspaceRoot?: string;
    filePath?: string;
    line?: number;
    column?: number;
    sshHost?: string;
    remoteAuthority?: string;
    fallbackUri?: string;
  }): Promise<{ ok: boolean; launched: string }> {
    return desktopRequest('OpenInIDE', [req], '/api/local-ide/open', req);
  },
  getDesktopNotificationSupport(): Promise<DesktopNotificationSupport> {
    return getDesktopNotificationSupport();
  },
  showDesktopNotification(req: DesktopNotificationRequest): Promise<boolean> {
    return showDesktopNotification(req);
  },
  getFleetUpdateStatus(): Promise<FleetUpdateStatusResponse> {
    return apiFetch<FleetUpdateStatusResponse>('/api/v1/updates/status');
  },
  checkFleetUpdate(): Promise<FleetUpdateStatusResponse> {
    return apiFetch<FleetUpdateStatusResponse>('/api/v1/updates/check', { method: 'POST', json: {} });
  },
  configureFleetUpdate(config: Partial<Pick<UpdateConfig, 'autoCheck' | 'checkIntervalMinutes' | 'channel'>>): Promise<UpdateConfig> {
    return apiFetch<UpdateConfig>('/api/v1/updates/config', { method: 'PUT', json: config });
  },
  applyFleetUpdate(request: TriggerUpdateRequest): Promise<TriggerUpdateResponse> {
    return apiFetch<TriggerUpdateResponse>('/api/v1/updates/apply', { method: 'POST', json: request });
  },
  getDesktopUpdateStatus(): Promise<DesktopUpdateStatus> {
    return desktopRequest('GetUpdateStatus', [], '/api/local-update/status');
  },
  applyDesktopUpdate(request: { version: string; assetUrl: string; sha256: string; assetName: string }): Promise<DesktopUpdateStatus> {
    return desktopRequest('ApplyUpdate', [request], '/api/local-update/apply', request);
  },

  createWSTicket(): Promise<WSTicketResponse> {
    return apiFetch<WSTicketResponse>('/api/ws-ticket', { method: 'POST', json: {} });
  },

  bootstrap(): Promise<BootstrapResponse> {
    return apiFetch<BootstrapResponse>('/api/bootstrap');
  },

  async listAllTasks(opts?: {
    limit?: number;
    excludeProject?: string;
    projectId?: string;
    machineId?: string;
    q?: string;
    archived?: 'active' | 'only' | 'all';
    sort?: 'archived_at' | 'updated_at' | 'title';
    topLevelOnly?: boolean;
  }): Promise<TaskSummary[]> {
    const res = await api.listTasksWithMeta(opts);
    return res.tasks ?? [];
  },

  async listTasksWithMeta(opts?: {
    limit?: number;
    excludeProject?: string;
    projectId?: string;
    machineId?: string;
    q?: string;
    archived?: 'active' | 'only' | 'all';
    sort?: 'archived_at' | 'updated_at' | 'title';
    topLevelOnly?: boolean;
  }): Promise<ListTasksResponse> {
    const q = new URLSearchParams();
    if (opts?.limit) q.set('limit', String(opts.limit));
    if (opts?.excludeProject) q.set('excludeProject', opts.excludeProject);
    if (opts?.projectId) q.set('projectId', opts.projectId);
    if (opts?.machineId) q.set('machineId', opts.machineId);
    if (opts?.q && opts.q.trim()) q.set('q', opts.q.trim());
    if (opts?.archived && opts.archived !== 'active') q.set('archived', opts.archived);
    if (opts?.sort) q.set('sort', opts.sort);
    if (opts?.topLevelOnly) q.set('topLevelOnly', '1');
    const qs = q.toString();
    return apiFetch<ListTasksResponse>(`/api/tasks${qs ? `?${qs}` : ''}`);
  },

  async listProjectTasks(projectId: string, archived?: 'active' | 'only' | 'all'): Promise<TaskSummary[]> {
    const qs = archived && archived !== 'active' ? `?archived=${enc(archived)}` : '';
    const res = await apiFetch<{ tasks: TaskSummary[] }>(`/api/projects/${enc(projectId)}/tasks${qs}`);
    return res.tasks ?? [];
  },

  archiveTask(taskId: string, cancelActive = false): Promise<ArchiveTaskResponse> {
    return apiFetch<ArchiveTaskResponse>(`/api/tasks/${enc(taskId)}/archive`, {
      method: 'POST',
      json: cancelActive ? { cancelActive: true } : {},
    });
  },

  unarchiveTask(taskId: string): Promise<ArchiveTaskResponse> {
    return apiFetch<ArchiveTaskResponse>(`/api/tasks/${enc(taskId)}/unarchive`, {
      method: 'POST',
      json: {},
    });
  },

  updateTaskSubscription(taskId: string, subscribed: boolean): Promise<TaskHumanNotifyStateResponse> {
    return apiFetch<TaskHumanNotifyStateResponse>(`/api/tasks/${enc(taskId)}/subscription`, {
      method: 'POST',
      json: { subscribed },
    });
  },

  ackTaskHumanNotify(taskId: string, upToSeq?: number): Promise<TaskHumanNotifyStateResponse> {
    return apiFetch<TaskHumanNotifyStateResponse>(`/api/tasks/${enc(taskId)}/human-ack`, {
      method: 'POST',
      json: upToSeq && upToSeq > 0 ? { upToSeq } : {},
    });
  },

  deleteTask(taskId: string): Promise<DeleteTaskResponse> {
    return apiFetch<DeleteTaskResponse>(`/api/tasks/${enc(taskId)}`, {
      method: 'DELETE',
    });
  },

  createTask(projectId: string, req: CreateTaskRequest): Promise<CreateTaskResponse> {
    const key = req.idempotencyKey || makeIdempotencyKey();
    return apiFetch<CreateTaskResponse>(`/api/projects/${enc(projectId)}/tasks`, {
      method: 'POST',
      json: { ...req, idempotencyKey: key },
      idempotencyKey: key,
    });
  },

  bindProject(taskId: string, projectId: string): Promise<BindScratchTaskResponse> {
    return apiFetch<BindScratchTaskResponse>(`/api/tasks/${enc(taskId)}/bind-project`, {
      method: 'POST',
      json: { projectId },
    });
  },

  getTaskTimeline(taskId: string, opts?: { inlineRecentRaw?: boolean }): Promise<TaskTimelineResponse> {
    const qs = opts?.inlineRecentRaw ? '?includeRaw=0&inlineRecentRaw=1' : '?includeRaw=0';
    return apiFetch<TaskTimelineResponse>(`/api/tasks/${enc(taskId)}/timeline${qs}`);
  },

  getTaskContextDecisions(taskId: string): Promise<TaskContextDecisionsResponse> {
    return apiFetch(`/api/tasks/${enc(taskId)}/context/decisions`);
  },

  recordTaskContextDecision(taskId: string, json: RecordContextDecisionRequest): Promise<ContextDecision> {
    return apiFetch(`/api/tasks/${enc(taskId)}/context/decisions`, { method: 'POST', json });
  },

  getTaskContextInputs(taskId: string): Promise<TaskContextInputsResponse> {
    return apiFetch(`/api/tasks/${enc(taskId)}/context/inputs`);
  },

  getTaskWorkingView(taskId: string, adapter: Adapter): Promise<WorkingViewResponse> {
    return apiFetch(`/api/tasks/${enc(taskId)}/context/working-view?adapter=${enc(adapter)}`);
  },

  async getLatestAttemptState(taskId: string) {
    const { turns } = await apiFetch<TaskTranscriptResponse>(`/api/tasks/${enc(taskId)}/transcript?limit=1`);
    return turns.at(0)?.state ?? null;
  },

  listChildren(taskId: string, includeArchived = false): Promise<ListChildrenResponse> {
    const qs = includeArchived ? '?includeArchived=1' : '';
    return apiFetch<ListChildrenResponse>(`/api/tasks/${enc(taskId)}/children${qs}`);
  },

  spawnChild(taskId: string, req: CreateChildTaskRequest): Promise<CreateTaskResponse> {
    const key = req.idempotencyKey || makeIdempotencyKey();
    return apiFetch<CreateTaskResponse>(`/api/tasks/${enc(taskId)}/children`, {
      method: 'POST',
      json: { ...req, idempotencyKey: key },
      idempotencyKey: key,
    });
  },

  followup(taskId: string, req: FollowupTaskRequest): Promise<FollowupTaskResponse> {
    return apiFetch<FollowupTaskResponse>(`/api/tasks/${enc(taskId)}/followup`, {
      method: 'POST',
      json: req,
      idempotencyKey: makeIdempotencyKey(),
    });
  },

  interruptVoiceSay(taskId: string, req: VoiceInterruptRequest): Promise<VoiceInterruptResponse> {
    const key = req.idempotencyKey || makeIdempotencyKey();
    return apiFetch<VoiceInterruptResponse>(`/api/tasks/${enc(taskId)}/voice-interrupt`, {
      method: 'POST',
      json: { ...req, idempotencyKey: key },
      idempotencyKey: key,
    });
  },

  updateTaskMCPs(taskId: string, req: UpdateTaskMCPsRequest): Promise<UpdateTaskMCPsResponse> {
    return apiFetch<UpdateTaskMCPsResponse>(`/api/tasks/${enc(taskId)}/mcps`, {
      method: 'PUT',
      json: req,
    });
  },

  cancelTask(taskId: string, reason?: string): Promise<CancelTaskResponse> {
    return apiFetch<CancelTaskResponse>(`/api/tasks/${enc(taskId)}/cancel`, {
      method: 'POST',
      json: { reason: reason ?? '' },
    });
  },

  retryTask(taskId: string, req: RetryTaskRequest): Promise<RetryTaskResponse> {
    return apiFetch<RetryTaskResponse>(`/api/tasks/${enc(taskId)}/retry`, {
      method: 'POST',
      json: req,
      idempotencyKey: makeIdempotencyKey(),
    });
  },

  updateQueueInput(taskId: string, inputId: string, body: string): Promise<PendingInput> {
    return apiFetch<PendingInput>(`/api/tasks/${enc(taskId)}/queue/${enc(inputId)}`, {
      method: 'PATCH',
      json: { body },
    });
  },

  deleteQueueInput(taskId: string, inputId: string): Promise<{ deleted: boolean; inputId: string }> {
    return apiFetch(`/api/tasks/${enc(taskId)}/queue/${enc(inputId)}`, { method: 'DELETE' });
  },

  steerQueueInput(taskId: string, inputId: string): Promise<PendingInput> {
    return apiFetch<PendingInput>(`/api/tasks/${enc(taskId)}/queue/${enc(inputId)}/steer`, {
      method: 'POST',
    });
  },

  async reorderQueue(taskId: string, inputIds: string[]): Promise<PendingInput[]> {
    const res = await apiFetch<{ items: PendingInput[] }>(`/api/tasks/${enc(taskId)}/queue/reorder`, {
      method: 'POST',
      json: { inputIds },
    });
    return res.items ?? [];
  },

  dispatchAnnotations(taskId: string, req: DispatchAnnotationsRequest): Promise<DispatchAnnotationsResponse> {
    return apiFetch<DispatchAnnotationsResponse>(`/api/tasks/${enc(taskId)}/dispatch-annotations`, {
      method: 'POST',
      json: req,
      idempotencyKey: makeIdempotencyKey(),
    });
  },

  getWorkerStream(taskId: string, workerName: string): Promise<WorkerStreamResponse> {
    return apiFetch<WorkerStreamResponse>(`/api/tasks/${enc(taskId)}/workers/${enc(workerName)}/stream`);
  },

  addSource(taskId: string, input: CreateTaskSourceInput): Promise<TaskSource> {
    return apiFetch<TaskSource>(`/api/tasks/${enc(taskId)}/sources`, {
      method: 'POST',
      json: input,
      idempotencyKey: makeIdempotencyKey(),
    });
  },

  deleteSource(taskId: string, sourceId: string): Promise<{ deleted: boolean }> {
    return apiFetch(`/api/tasks/${enc(taskId)}/sources/${enc(sourceId)}`, { method: 'DELETE' });
  },

  getAttemptRaw(attemptId: string, afterSeq: number, limit = 500): Promise<AttemptRawEventsResponse> {
    return apiFetch<AttemptRawEventsResponse>(
      `/api/attempts/${enc(attemptId)}/raw?afterSeq=${afterSeq}&limit=${limit}`,
    );
  },

  async listApprovals(state?: ApprovalState): Promise<ApprovalView[]> {
    const q = state ? `?state=${enc(state)}` : '';
    const res = await apiFetch<{ approvals: ApprovalView[] }>(`/api/approvals${q}`);
    return res.approvals ?? [];
  },

  decideApproval(approvalId: string, req: DecideApprovalRequest): Promise<DecideApprovalResponse> {
    return apiFetch<DecideApprovalResponse>(`/api/approvals/${enc(approvalId)}/decide`, {
      method: 'POST',
      json: req,
      idempotencyKey: makeIdempotencyKey(),
    });
  },

  paBrief(req: PABriefRequest = {}): Promise<PABriefResponse> {
    return apiFetch<PABriefResponse>('/api/pa/brief', { method: 'POST', json: req });
  },

  listPAThreads(): Promise<{ threads: PAThread[]; paState: PAStateView }> {
    return apiFetch('/api/pa/threads');
  },

  createPAThread(title?: string): Promise<{ thread: PAThread; paState: PAStateView }> {
    return apiFetch('/api/pa/threads', { method: 'POST', json: { title: title ?? '' } });
  },

  resetPASession(): Promise<{ thread: PAThread; paState: PAStateView }> {
    return apiFetch('/api/pa/reset-session', { method: 'POST', json: {} });
  },

  getPAThread(threadId: string): Promise<PAThreadDetailResponse> {
    return apiFetch<PAThreadDetailResponse>(`/api/pa/threads/${enc(threadId)}`);
  },

  paChat(req: PAChatRequest): Promise<PAChatResponse> {
    return apiFetch<PAChatResponse>('/api/pa/chat', {
      method: 'POST',
      json: req,
      idempotencyKey: makeIdempotencyKey(),
    });
  },

  getHebi8Main(): Promise<Hebi8MainResponse> {
    return apiFetch<Hebi8MainResponse>('/api/hebi8/main');
  },

  getHebi8Decisions(): Promise<TaskContextDecisionsResponse> {
    return apiFetch('/api/hebi8/decisions');
  },

  recordHebi8Decision(json: RecordContextDecisionRequest): Promise<ContextDecision> {
    return apiFetch('/api/hebi8/decisions', { method: 'POST', json });
  },

  getHebi8Inbox(): Promise<Hebi8InboxResponse> {
    return apiFetch('/api/hebi8/inbox');
  },

  ackHebi8Inbox(json: Hebi8InboxAckRequest): Promise<Hebi8InboxAckResponse> {
    return apiFetch('/api/hebi8/inbox/ack', { method: 'POST', json });
  },

  foldHebi8(req: Hebi8FoldRequest = {}): Promise<Hebi8FoldResponse> {
    return apiFetch<Hebi8FoldResponse>('/api/hebi8/fold', {
      method: 'POST',
      json: req,
    });
  },

  getHebi8Line(): Promise<Hebi8LineResponse> {
    return apiFetch<Hebi8LineResponse>('/api/hebi8/line');
  },

  expandHebi8Node(nodeId: string, opts?: { offset?: number; limit?: number }): Promise<Hebi8ExpandResponse> {
    const q = new URLSearchParams();
    if (opts?.offset !== undefined) q.set('offset', String(opts.offset));
    if (opts?.limit !== undefined) q.set('limit', String(opts.limit));
    const qs = q.toString();
    return apiFetch<Hebi8ExpandResponse>(`/api/hebi8/line/${enc(nodeId)}/expand${qs ? `?${qs}` : ''}`);
  },

  pinHebi8Node(nodeId: string, pinned: boolean): Promise<Hebi8PinResponse> {
    return apiFetch<Hebi8PinResponse>(`/api/hebi8/line/${enc(nodeId)}/pin`, {
      method: 'POST',
      json: { pinned },
    });
  },

  getDelivery(deliveryId: string): Promise<DeliveryDetailResponse> {
    return apiFetch<DeliveryDetailResponse>(`/api/deliveries/${enc(deliveryId)}`);
  },

  getTaskReview(taskId: string, scope?: 'step' | 'total'): Promise<TaskCodeReviewResponse> {
    const q = scope ? `?scope=${enc(scope)}` : '';
    return apiFetch<TaskCodeReviewResponse>(`/api/tasks/${enc(taskId)}/review${q}`);
  },

  getTaskReviewDiff(taskId: string, file?: string, scope?: 'step' | 'total'): Promise<TaskCodeDiffResponse> {
    const q = new URLSearchParams();
    if (file) q.set('file', file);
    if (scope) q.set('scope', scope);
    const qs = q.toString();
    return apiFetch<TaskCodeDiffResponse>(`/api/tasks/${enc(taskId)}/review/diff${qs ? `?${qs}` : ''}`);
  },

  checkpointTaskReview(taskId: string): Promise<TaskCheckpointResponse> {
    return apiFetch<TaskCheckpointResponse>(`/api/tasks/${enc(taskId)}/review/checkpoint`, {
      method: 'POST',
    });
  },

  uncheckpointTaskReview(taskId: string): Promise<TaskCheckpointResponse> {
    return apiFetch<TaskCheckpointResponse>(`/api/tasks/${enc(taskId)}/review/uncheckpoint`, {
      method: 'POST',
    });
  },

  createTaskReviewAnnotation(
    taskId: string,
    req: CreateAnnotationRequest,
    idempotencyKey: string,
  ): Promise<CreateAnnotationResponse> {
    return apiFetch<CreateAnnotationResponse>(`/api/tasks/${enc(taskId)}/review/annotations`, {
      method: 'POST',
      json: req,
      idempotencyKey,
    });
  },

  createAnnotation(
    deliveryId: string,
    payload: CreateAnnotationRequest,
    idempotencyKey?: string,
  ): Promise<CreateAnnotationResponse> {
    return apiFetch<CreateAnnotationResponse>(`/api/deliveries/${enc(deliveryId)}/annotations`, {
      method: 'POST',
      json: payload,
      idempotencyKey: idempotencyKey ?? makeIdempotencyKey(),
    });
  },

  syncDeliveryRyugi(deliveryId: string): Promise<RyugiSyncResponse> {
    return apiFetch<RyugiSyncResponse>(`/api/deliveries/${enc(deliveryId)}/ryugi/sync`, {
      method: 'POST',
    });
  },

  openDeliveryRyugi(deliveryId: string, bindingId?: string): Promise<RyugiOpenResponse> {
    const q = bindingId ? `?bindingId=${enc(bindingId)}` : '';
    return apiFetch<RyugiOpenResponse>(`/api/deliveries/${enc(deliveryId)}/ryugi/open${q}`, {
      method: 'POST',
      json: {},
    });
  },

  getRyugiArtifactContent(deliveryId: string, bindingId: string): Promise<RyugiArtifactContentResponse> {
    return apiFetch<RyugiArtifactContentResponse>(
      `/api/deliveries/${enc(deliveryId)}/ryugi/${enc(bindingId)}/content`,
    );
  },

  deleteAnnotation(annotationId: string): Promise<DeleteAnnotationResponse> {
    return apiFetch<DeleteAnnotationResponse>(`/api/annotations/${enc(annotationId)}`, {
      method: 'DELETE',
    });
  },

  async listGlobalArtifacts(): Promise<GlobalArtifactView[]> {
    const res = await apiFetch<ListArtifactsResponse>('/api/artifacts');
    return res.artifacts ?? [];
  },

  async uploadBlob(sha256: string, blob: Blob): Promise<{ sha256: string; size: number }> {
    assertWorkWrite();
    const digest = sha256.toLowerCase();
    const headers = new Headers();
    const clientToken = getStoredClientToken();
    const devToken = getStoredDevToken();
    if (clientToken) headers.set('Authorization', `Bearer ${clientToken}`);
    else if (devToken) headers.set('X-Orbit-Dev-Token', devToken);
    const url = `/api/blobs/${enc(digest)}`;
    try {
      const head = await fetch(url, { method: 'HEAD', headers, credentials: apiCredentials() });
      if (head.ok) {
        await putCachedBlob(digest, blob);
        return { sha256: digest, size: blob.size };
      }
    } catch {
      // Proceed to PUT if HEAD fails transiently.
    }
    const putHeaders = new Headers(headers);
    putHeaders.set('X-Orbit-Request', '1');
    putHeaders.set('Content-Type', 'application/octet-stream');
    const res = await fetch(url, { method: 'PUT', headers: putHeaders, credentials: apiCredentials(), body: blob });
    if (!res.ok) {
      let code = 'ERR_UPLOAD_BLOB';
      let message = `上传失败 (HTTP ${res.status})`;
      try {
        const err = (await res.json()) as { code?: string; message?: string };
        if (err.code) code = err.code;
        if (err.message) message = err.message;
      } catch {
        // ignore JSON parse error
      }
      throw new ApiError(res.status, code, message);
    }
    await putCachedBlob(digest, blob);
    return { sha256: digest, size: blob.size };
  },

  fetchBlob(sha256: string): Promise<Blob> {
    return cachedBlob(sha256, async () => {
      const headers = new Headers();
      const clientToken = getStoredClientToken();
      const devToken = getStoredDevToken();
      if (clientToken) headers.set('Authorization', `Bearer ${clientToken}`);
      else if (devToken) headers.set('X-Orbit-Dev-Token', devToken);
      try {
        return await readBlob(blobPath(sha256), headers);
      } catch (error) {
        if (!(error instanceof ApiError && error.status === 404)) throw error;
        return readBlob(`/api/blobs/${enc(sha256)}`, headers);
      }
    });
  },

  async fetchBlobText(sha256: string): Promise<string> {
    const blob = await api.fetchBlob(sha256);
    return blob.text();
  },

  async downloadBlob(sha256: string, filename: string): Promise<void> {
    saveBlob(await api.fetchBlob(sha256), filename || sha256);
  },

  claimAuthHandoff(code: string): Promise<ClaimAuthHandoffResponse> {
    return apiFetch<ClaimAuthHandoffResponse>('/api/auth/handoff/claim', {
      method: 'POST',
      json: { code },
    });
  },

  pairClient(code: string, deviceName?: string): Promise<PairClientResponse> {
    return apiFetch<PairClientResponse>('/api/auth/pair-client', {
      method: 'POST',
      json: { code, deviceName: deviceName?.trim() || undefined },
    });
  },

  async listClients(): Promise<ClientDeviceView[]> {
    const res = await apiFetch<ListClientsResponse>('/api/clients');
    return res.clients ?? [];
  },

  revokeClient(clientId: string): Promise<RevokeClientResponse> {
    return apiFetch<RevokeClientResponse>(`/api/clients/${enc(clientId)}`, {
      method: 'DELETE',
    });
  },

  logoutClient(): Promise<LogoutClientResponse> {
    return apiFetch<LogoutClientResponse>('/api/auth/logout', {
      method: 'POST',
      json: {},
    }).finally(() => saveBootSnapshot(null));
  },

  completeOnboarding(req: CompleteOnboardingRequest = {}): Promise<CompleteOnboardingResponse> {
    return apiFetch<CompleteOnboardingResponse>('/api/onboarding/complete', {
      method: 'POST',
      json: req,
    });
  },

  createPairingCode(req: CreatePairingCodeRequest = {}): Promise<CreatePairingCodeResponse> {
    return apiFetch<CreatePairingCodeResponse>('/api/pairing/codes', {
      method: 'POST',
      json: req,
    });
  },

  getPairingCode(pairingId: string): Promise<PairingCodeStatusResponse> {
    return apiFetch<PairingCodeStatusResponse>(`/api/pairing/codes/${enc(pairingId)}`);
  },

  revokePairingCode(pairingId: string): Promise<PairingCodeStatusResponse> {
    return apiFetch<PairingCodeStatusResponse>(`/api/pairing/codes/${enc(pairingId)}`, {
      method: 'DELETE',
    });
  },

  async listMachines(): Promise<ListMachinesResponse['machines']> {
    const res = await apiFetch<ListMachinesResponse>('/api/machines');
    return res.machines ?? [];
  },

  updateMachine(machineId: string, req: UpdateMachineRequest): Promise<ListMachinesResponse> {
    return apiFetch<ListMachinesResponse>(`/api/machines/${enc(machineId)}`, {
      method: 'PATCH',
      json: req,
    });
  },

  deleteMachine(machineId: string): Promise<{ removed: boolean; machineId: string }> {
    return apiFetch(`/api/machines/${enc(machineId)}`, { method: 'DELETE' });
  },

  probeMachineAgents(machineId: string): Promise<MachineAgentActionResponse> {
    return apiFetch<MachineAgentActionResponse>(`/api/machines/${enc(machineId)}/agents/probe`, {
      method: 'POST',
      json: {},
    });
  },

  refreshMachineQuotas(
    machineId: string,
    body: RefreshMachineQuotasRequest = {},
  ): Promise<MachineQuotasResponse> {
    return apiFetch<MachineQuotasResponse>(`/api/machines/${enc(machineId)}/quotas/refresh`, {
      method: 'POST',
      json: body,
    });
  },

  testMachineAgent(machineId: string, adapter: string): Promise<MachineAgentActionResponse> {
    return apiFetch<MachineAgentActionResponse>(
      `/api/machines/${enc(machineId)}/agents/${enc(adapter)}/test`,
      { method: 'POST', json: {} },
    );
  },

  installMachineAgent(machineId: string, adapter: string): Promise<MachineAgentActionResponse> {
    return apiFetch<MachineAgentActionResponse>(
      `/api/machines/${enc(machineId)}/agents/${enc(adapter)}/install`,
      { method: 'POST', json: {} },
    );
  },

  startAgentAuth(
    machineId: string,
    adapter: string,
    req: StartAgentAuthRequest = {},
  ): Promise<AgentAuthSessionResponse> {
    return apiFetch<AgentAuthSessionResponse>(
      `/api/machines/${enc(machineId)}/agents/${enc(adapter)}/auth/start`,
      { method: 'POST', json: req },
    );
  },

  getAgentAuthStatus(
    machineId: string,
    adapter: string,
    sessionId: string,
  ): Promise<AgentAuthSessionResponse> {
    return apiFetch<AgentAuthSessionResponse>(
      `/api/machines/${enc(machineId)}/agents/${enc(adapter)}/auth/${enc(sessionId)}`,
    );
  },

  submitAgentAuthInput(
    machineId: string,
    adapter: string,
    sessionId: string,
    req: SubmitAgentAuthInputRequest,
  ): Promise<AgentAuthSessionResponse> {
    return apiFetch<AgentAuthSessionResponse>(
      `/api/machines/${enc(machineId)}/agents/${enc(adapter)}/auth/${enc(sessionId)}/input`,
      { method: 'POST', json: req },
    );
  },

  cancelAgentAuth(
    machineId: string,
    adapter: string,
    sessionId: string,
  ): Promise<AgentAuthSessionResponse> {
    return apiFetch<AgentAuthSessionResponse>(
      `/api/machines/${enc(machineId)}/agents/${enc(adapter)}/auth/${enc(sessionId)}/cancel`,
      { method: 'POST', json: {} },
    );
  },

  updateMachineAgent(
    machineId: string,
    adapter: string,
    req: UpdateMachineAgentRequest,
  ): Promise<MachineAgentActionResponse> {
    return apiFetch<MachineAgentActionResponse>(
      `/api/machines/${enc(machineId)}/agents/${enc(adapter)}`,
      { method: 'PATCH', json: req },
    );
  },

  listMachineDirs(machineId: string, path?: string): Promise<ListDirsResponse> {
    const q = path ? `?path=${enc(path)}` : '';
    return apiFetch<ListDirsResponse>(`/api/machines/${enc(machineId)}/dirs${q}`);
  },

  getMachineMCPCatalog(machineId: string): Promise<MachineMCPCatalogResponse> {
    return apiFetch<MachineMCPCatalogResponse>(`/api/machines/${enc(machineId)}/mcps`);
  },

  upsertMachineMCP(
    machineId: string,
    mcpName: string,
    req: UpsertMachineMCPRequest,
  ): Promise<MachineMCPCatalogResponse> {
    return apiFetch<MachineMCPCatalogResponse>(
      `/api/machines/${enc(machineId)}/mcps/${enc(mcpName)}`,
      { method: 'PUT', json: req },
    );
  },

  importMachineMCPs(
    machineId: string,
    req: ImportMachineMCPsRequest,
  ): Promise<MachineMCPCatalogResponse> {
    return apiFetch<MachineMCPCatalogResponse>(
      `/api/machines/${enc(machineId)}/mcps/import`,
      { method: 'POST', json: req },
    );
  },

  deleteMachineMCP(machineId: string, mcpName: string): Promise<MachineMCPCatalogResponse> {
    return apiFetch<MachineMCPCatalogResponse>(
      `/api/machines/${enc(machineId)}/mcps/${enc(mcpName)}`,
      { method: 'DELETE' },
    );
  },

  async getMachineSSHCandidates(
    machine: Pick<MachineView, 'machineId' | 'displayName' | 'displayAlias' | 'tailscaleHost' | 'sshAlias'>,
  ): Promise<SSHCandidatesResponse> {
    const bridge = nativeDesktop();
    if (bridge) {
      return bridge.call<SSHCandidatesResponse>('OrbitDesktop.GetSSHCandidates', machine.tailscaleHost ?? '', {
        machineId: machine.machineId, name: machine.displayAlias || machine.displayName,
        sshAlias: machine.sshAlias,
      });
    }
    const helperPort = getDesktopHelperPort();
    if (helperPort) {
      try {
        const q = new URLSearchParams();
        if (machine.tailscaleHost) q.set('host', machine.tailscaleHost);
        const name = machine.displayAlias || machine.displayName;
        if (name) q.set('name', name);
        if (machine.machineId) q.set('machineId', machine.machineId);
        if (machine.sshAlias) q.set('sshAlias', machine.sshAlias);
        const resp = await fetch(`http://127.0.0.1:${helperPort}/api/local-ssh-candidates?${q.toString()}`, {
          credentials: 'omit',
        });
        if (resp.ok) {
          const data = (await resp.json()) as SSHCandidatesResponse;
          return {
            localConfigAvailable: Boolean(data.localConfigAvailable),
            recommended: data.recommended,
            candidates: data.candidates ?? [],
            allHosts: data.allHosts ?? [],
          };
        }
      } catch {
        // Fall through to Hub endpoint if desktop helper is unreachable.
      }
    }
    const res = await apiFetch<SSHCandidatesResponse>(`/api/machines/${enc(machine.machineId)}/ssh-candidates`);
    return {
      localConfigAvailable: Boolean(res.localConfigAvailable),
      recommended: res.recommended,
      candidates: res.candidates ?? [],
      allHosts: res.allHosts ?? [],
    };
  },

  createProject(req: CreateProjectRequest): Promise<CreateProjectResponse> {
    return apiFetch<CreateProjectResponse>('/api/projects', {
      method: 'POST',
      json: req,
    });
  },

  updateProjectSettings(projectId: string, req: UpdateProjectSettingsRequest): Promise<CreateProjectResponse> {
    return apiFetch<CreateProjectResponse>(`/api/projects/${enc(projectId)}`, {
      method: 'PATCH',
      json: req,
    });
  },

  deleteProject(projectId: string): Promise<{ removed: boolean; projectId: string }> {
    return apiFetch(`/api/projects/${enc(projectId)}`, { method: 'DELETE' });
  },

  createProjectPart(
    projectId: string,
    req: CreateProjectPartRequest,
  ): Promise<{ project: ProjectView; part: ProjectPartView }> {
    return apiFetch(`/api/projects/${enc(projectId)}/parts`, {
      method: 'POST',
      json: req,
    });
  },

  updateProjectPart(
    projectId: string,
    partId: string,
    req: UpdateProjectPartRequest,
  ): Promise<{ project: ProjectView; part: ProjectPartView }> {
    return apiFetch(`/api/projects/${enc(projectId)}/parts/${enc(partId)}`, {
      method: 'PATCH',
      json: req,
    });
  },

  deleteProjectPart(projectId: string, partId: string): Promise<{ project: ProjectView }> {
    return apiFetch(`/api/projects/${enc(projectId)}/parts/${enc(partId)}`, { method: 'DELETE' });
  },

  createProjectLocation(
    projectId: string,
    partId: string,
    req: CreateProjectLocationRequest,
  ): Promise<{ project: ProjectView; location: ProjectLocationView }> {
    return apiFetch(`/api/projects/${enc(projectId)}/parts/${enc(partId)}/locations`, {
      method: 'POST',
      json: req,
    });
  },

  updateProjectLocation(
    projectId: string,
    partId: string,
    locationId: string,
    req: UpdateProjectLocationRequest,
  ): Promise<{ project: ProjectView }> {
    return apiFetch(`/api/projects/${enc(projectId)}/parts/${enc(partId)}/locations/${enc(locationId)}`, {
      method: 'PATCH',
      json: req,
    });
  },

  deleteProjectLocation(projectId: string, partId: string, locationId: string): Promise<{ project: ProjectView }> {
    return apiFetch(`/api/projects/${enc(projectId)}/parts/${enc(partId)}/locations/${enc(locationId)}`, {
      method: 'DELETE',
    });
  },

  refreshProjectLocations(projectId: string): Promise<{ project: ProjectView }> {
    return apiFetch(`/api/projects/${enc(projectId)}/locations/refresh`, {
      method: 'POST',
      json: {},
    });
  },

  getProjectSuggestions(projectId: string): Promise<ProjectSuggestionsResponse> {
    return apiFetch<ProjectSuggestionsResponse>(`/api/projects/${enc(projectId)}/suggestions`);
  },

  dismissProjectSuggestion(projectId: string, partId: string, req: DismissSuggestionRequest): Promise<{ dismissed: boolean }> {
    return apiFetch(`/api/projects/${enc(projectId)}/parts/${enc(partId)}/suggestions/dismiss`, {
      method: 'POST',
      json: req,
    });
  },

  async fetchFileForPreview(params: {
    path: string;
    taskId?: string;
    attemptId?: string;
    machineId?: string;
  }): Promise<{ blob: Blob; contentType: string; filename: string }> {
    const filename = params.path.split('/').filter(Boolean).pop() || 'file';
    if (isPreview) {
      const md = `# ${filename}\n\nPreview fixture for \`${params.path}\`.`;
      return { blob: new Blob([md], { type: 'text/markdown; charset=utf-8' }), contentType: 'text/markdown; charset=utf-8', filename };
    }
    const headers = new Headers();
    const clientToken = getStoredClientToken();
    const devToken = getStoredDevToken();
    if (clientToken) headers.set('Authorization', `Bearer ${clientToken}`);
    else if (devToken) headers.set('X-Orbit-Dev-Token', devToken);

    const q = new URLSearchParams({ path: params.path, inline: '1' });
    let url = '';
    if (params.taskId) {
      if (params.attemptId) q.set('attemptId', params.attemptId);
      if (params.machineId) q.set('machineId', params.machineId);
      url = `/api/tasks/${enc(params.taskId)}/folder-file?${q.toString()}`;
    } else if (params.machineId) {
      url = `/api/machines/${enc(params.machineId)}/file?${q.toString()}`;
    } else {
      throw new ApiError(400, 'ERR_NO_FILE_CONTEXT', '缺少会话或主机上下文，无法读取文件');
    }
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), 20_000);
    try {
      const resp = await fetch(url, { headers, credentials: apiCredentials(), signal: controller.signal });
      if (!resp.ok) {
        let msg = `读取文件失败 (HTTP ${resp.status})`;
        try {
          const j = (await resp.json()) as { error?: { message?: string }; message?: string };
          if (j?.error?.message) msg = j.error.message;
          else if (typeof j?.message === 'string') msg = j.message;
        } catch {
          // ignore non-json error body
        }
        throw new ApiError(resp.status, '', msg);
      }
      const blob = await resp.blob();
      const contentType = resp.headers.get('Content-Type') || blob.type || 'application/octet-stream';
      return { blob, contentType, filename };
    } catch (error) {
      if (controller.signal.aborted) throw new ApiError(408, 'ERR_PREVIEW_TIMEOUT', '读取文件超时');
      throw error;
    } finally {
      clearTimeout(timer);
    }
  },

  async downloadTaskFolderFile(taskId: string, relPath: string, attemptId?: string): Promise<void> {
    const headers = new Headers();
    const clientToken = getStoredClientToken();
    const devToken = getStoredDevToken();
    if (clientToken) {
      headers.set('Authorization', `Bearer ${clientToken}`);
    } else if (devToken) {
      headers.set('X-Orbit-Dev-Token', devToken);
    }
    const q = new URLSearchParams({ path: relPath });
    if (attemptId) q.set('attemptId', attemptId);
    const resp = await fetch(`/api/tasks/${enc(taskId)}/folder-file?${q.toString()}`, {
      headers,
      credentials: apiCredentials(),
    });
    if (!resp.ok) {
      throw new ApiError(resp.status, '', `下载文件失败 (HTTP ${resp.status})`);
    }
    saveBlob(await resp.blob(), relPath.split('/').pop() || relPath);
  },

  promoteFolderChanges(taskId: string, attemptId?: string): Promise<PromoteFolderChangesResponse> {
    return apiFetch<PromoteFolderChangesResponse>(`/api/tasks/${enc(taskId)}/folder-changes/promote`, {
      method: 'POST',
      json: attemptId ? { attemptId } : {},
    });
  },

  getNetworkSettings(): Promise<NetworkSettingsView> {
    return apiFetch<NetworkSettingsView>('/api/network/settings');
  },

  updateNetworkSettings(req: UpdateNetworkSettingsRequest): Promise<NetworkSettingsView> {
    return apiFetch<NetworkSettingsView>('/api/network/settings', {
      method: 'PATCH',
      json: req,
    });
  },

  getVoiceSettings(): Promise<VoiceSettingsView> {
    return apiFetch<VoiceSettingsView>('/api/settings/voice');
  },

  updateVoiceSettings(req: UpdateVoiceSettingsRequest): Promise<VoiceSettingsView> {
    return apiFetch<VoiceSettingsView>('/api/settings/voice', {
      method: 'PATCH',
      json: req,
    });
  },

  async transcribeAudio(
    audioBlob: Blob,
    opts?: { language?: string; prompt?: string; provider?: VoiceProviderMode },
  ): Promise<AudioTranscribeResponse> {
    const form = new FormData();
    form.append('file', audioBlob, 'dictation.wav');
    if (opts?.language?.trim()) form.append('language', opts.language.trim());
    if (opts?.prompt?.trim()) form.append('prompt', opts.prompt.trim());
    if (opts?.provider) form.append('provider', opts.provider);

    const headers = new Headers({ 'X-Orbit-Request': '1' });
    const clientToken = getStoredClientToken();
    const devToken = getStoredDevToken();
    if (clientToken) {
      headers.set('Authorization', `Bearer ${clientToken}`);
    } else if (devToken) {
      headers.set('X-Orbit-Dev-Token', devToken);
    }
    const resp = await fetch('/api/audio/transcribe', {
      method: 'POST',
      headers,
      body: form,
      credentials: apiCredentials(),
    });
    if (!resp.ok) {
      let code = '';
      let message = `语音转写失败 (HTTP ${resp.status})`;
      try {
        const body = (await resp.json()) as { code?: string; message?: string };
        if (body.code) code = body.code;
        if (body.message) message = body.message;
      } catch {
        // ignore non-JSON error body
      }
      throw new ApiError(resp.status, code, message);
    }
    return (await resp.json()) as AudioTranscribeResponse;
  },

  polishAudioText(req: AudioPolishRequest): Promise<AudioPolishResponse> {
    return apiFetch<AudioPolishResponse>('/api/audio/polish', {
      method: 'POST',
      json: req,
    });
  },

  async synthesizeSpeech(req: AudioSpeechRequest, signal?: AbortSignal): Promise<Blob> {
    const headers = new Headers({
      'Content-Type': 'application/json',
      'X-Orbit-Request': '1',
    });
    const clientToken = getStoredClientToken();
    const devToken = getStoredDevToken();
    if (clientToken) {
      headers.set('Authorization', `Bearer ${clientToken}`);
    } else if (devToken) {
      headers.set('X-Orbit-Dev-Token', devToken);
    }
    const resp = await fetch('/api/audio/speech', {
      method: 'POST',
      headers,
      body: JSON.stringify(req),
      credentials: apiCredentials(),
      signal,
    });
    if (!resp.ok) {
      let code = '';
      let message = `语音合成失败 (HTTP ${resp.status})`;
      try {
        const body = (await resp.json()) as { code?: string; message?: string };
        if (body.code) code = body.code;
        if (body.message) message = body.message;
      } catch {
        // ignore non-JSON error body
      }
      throw new ApiError(resp.status, code, message);
    }
    return resp.blob();
  },

  enableTailscaleShare(req: TailscaleEnableRequest = {}): Promise<TailscaleEnableResponse> {
    return apiFetch<TailscaleEnableResponse>('/api/network/tailscale-enable', {
      method: 'POST',
      json: req,
    });
  },

  disableTailscaleShare(): Promise<TailscaleDisableResponse> {
    return apiFetch<TailscaleDisableResponse>('/api/network/tailscale-disable', {
      method: 'POST',
      json: {},
    });
  },

  discoverNetworks(): Promise<NetworkDiscoverResponse> {
    return apiFetch<NetworkDiscoverResponse>('/api/network/discover', {
      method: 'POST',
      json: {},
    });
  },

  async handoverHub(req: HubHandoverRequest): Promise<HandoverCallResult> {
    const headers = new Headers({
      'Content-Type': 'application/json',
      'X-Orbit-Request': '1',
    });
    const clientToken = getStoredClientToken();
    const devToken = getStoredDevToken();
    if (clientToken) {
      headers.set('Authorization', `Bearer ${clientToken}`);
    } else if (devToken) {
      headers.set('X-Orbit-Dev-Token', devToken);
    }
    let resp: Response;
    try {
      resp = await fetch('/api/network/handover', {
        method: 'POST',
        headers,
        body: JSON.stringify(req),
        credentials: apiCredentials(),
      });
    } catch (e) {
      return {
        ok: false,
        status: 0,
        blocked: false,
        networkError: true,
        message: errMsg(e),
      };
    }
    let body: Record<string, unknown> | null = null;
    try {
      body = (await resp.json()) as Record<string, unknown>;
    } catch {
      body = null;
    }
    if (resp.ok && body) {
      return {
        ok: true,
        status: resp.status,
        blocked: false,
        response: body as unknown as HubHandoverResponse,
      };
    }
    const code = typeof body?.code === 'string' ? body.code : undefined;
    const reason = typeof body?.reason === 'string' ? body.reason : undefined;
    const message = typeof body?.message === 'string' ? body.message : undefined;
    const rollback = typeof body?.rollback === 'boolean' ? body.rollback : undefined;
    const rawBlockers = Array.isArray(body?.blockers)
      ? body.blockers
      : Array.isArray(body?.activeTasks)
        ? body.activeTasks
        : undefined;
    const isBlocked =
      (resp.status === 409 &&
        ((rawBlockers && rawBlockers.length > 0) || reason === 'active work')) ||
      code === 'ERR_HANDOVER_ACTIVE_TASKS';
    if (isBlocked && body) {
      const normalizedResp: HubHandoverResponse = {
        ...(body as unknown as HubHandoverResponse),
        blockers: rawBlockers as HubHandoverResponse['blockers'],
      };
      return {
        ok: false,
        status: resp.status,
        blocked: true,
        response: normalizedResp,
        code,
        message: reason || message || '当前存在运行中任务，暂不可切换主控',
      };
    }
    return {
      ok: false,
      status: resp.status,
      blocked: false,
      rollback,
      response: body ? (body as unknown as HubHandoverResponse) : undefined,
      code,
      message: message || reason || `HTTP ${resp.status}`,
    };
  },

  getDesktopLocalCoreStatus(): Promise<LocalCoreHelperStatus> {
    return desktopRequest('GetLocalCore', [], '/api/local-core').then(parseLocalCoreHelperResponse);
  },

  stopDesktopLocalCore(): Promise<LocalCoreHelperStatus> {
    return desktopRequest('ManageLocalCore', ['stop'], '/api/local-core/stop', {}).then(parseLocalCoreHelperResponse);
  },

  startDesktopLocalCore(): Promise<LocalCoreHelperStatus> {
    return desktopRequest('ManageLocalCore', ['start'], '/api/local-core/start', {}).then(parseLocalCoreHelperResponse);
  },

  installDesktopCLI(): Promise<LocalCoreHelperStatus> {
    return desktopRequest('InstallCLI', [], '/api/install-cli', {}).then(parseLocalCoreHelperResponse);
  },

  getRolloverSettings(): Promise<SessionRolloverConfig> {
    return apiFetch<SessionRolloverConfig>('/api/v1/settings/rollover');
  },

  updateRolloverSettings(req: Partial<SessionRolloverConfig>): Promise<SessionRolloverConfig> {
    return apiFetch<SessionRolloverConfig>('/api/v1/settings/rollover', {
      method: 'PUT',
      json: req,
    });
  },

  getTaskGoals(taskId: string): Promise<GoalTrailView> {
    return apiFetch<GoalTrailView>(`/api/tasks/${enc(taskId)}/context/goals`);
  },

  updateTaskGoals(taskId: string, req: UpdateTaskGoalRequest): Promise<GoalTrailView> {
    return apiFetch<GoalTrailView>(`/api/tasks/${enc(taskId)}/context/goals`, {
      method: 'POST',
      json: req,
    });
  },

  postTaskReaction(taskId: string, req: TaskReactionRequest): Promise<TaskReactionResponse> {
    return apiFetch<TaskReactionResponse>(`/api/tasks/${enc(taskId)}/reactions`, {
      method: 'POST',
      json: req,
    });
  },

  markTasksSeen(req: MarkTasksSeenRequest, opts?: { keepalive?: boolean }): Promise<MarkTasksSeenResponse> {
    return apiFetch<MarkTasksSeenResponse>('/api/tasks/seen', {
      method: 'POST',
      json: req,
      ...(opts?.keepalive ? { keepalive: true } : {}),
    });
  },

  getArmStatus(): Promise<ArmStatusResponse> {
    return apiFetch<ArmStatusResponse>('/api/v1/arm/status');
  },

  createArmSetupLink(): Promise<ArmSetupLinkResponse> {
    return apiFetch<ArmSetupLinkResponse>('/api/v1/arm/setup-link', {
      method: 'POST',
      json: {},
    });
  },

  createArmRequest(req: CreateArmRequestBody): Promise<CreateArmRequestResponse> {
    return apiFetch<CreateArmRequestResponse>('/api/v1/arm/requests', {
      method: 'POST',
      json: req,
    });
  },

  requestArmChallenge(req: ArmChallengeRequest): Promise<ArmChallengeResponse> {
    return apiFetch<ArmChallengeResponse>('/api/v1/arm/challenge', {
      method: 'POST',
      json: req,
      credentials: 'same-origin',
    });
  },

  verifyArmPasskey(req: ArmVerifyRequest): Promise<ArmVerifyResponse> {
    return apiFetch<ArmVerifyResponse>('/api/v1/arm/verify', {
      method: 'POST',
      json: req,
      credentials: 'same-origin',
    });
  },

  async beginPasskeyCeremony(req: ArmChallengeRequest): Promise<ArmVerifyResponse> {
    if (typeof window === 'undefined' || !window.PublicKeyCredential || !navigator.credentials) {
      throw new Error('当前浏览器或访问地址不支持 WebAuthn Passkey');
    }
    const opt = await api.requestArmChallenge(req);
    if (req.purpose === 'register') {
      const cred = (await navigator.credentials.create({
        publicKey: {
          challenge: base64UrlToBytes(opt.challenge),
          rp: { id: opt.rpId, name: 'hebi8-Orbit' },
          user: { id: new Uint8Array([1]), name: 'owner', displayName: 'Orbit Owner' },
          pubKeyCredParams: [{ type: 'public-key', alg: -7 }],
          authenticatorSelection: { userVerification: 'required', residentKey: 'preferred' },
          attestation: 'none',
        },
      })) as PublicKeyCredential | null;
      if (!cred) throw new Error('Passkey 注册已取消');
      const att = cred.response as AuthenticatorAttestationResponse;
      return api.verifyArmPasskey({
        purpose: 'register',
        setupToken: req.setupToken,
        credential: {
          id: cred.id,
          response: {
            clientDataJSON: bufferToBase64Url(att.clientDataJSON),
            attestationObject: bufferToBase64Url(att.attestationObject),
          },
        },
      });
    }
    const cred = (await navigator.credentials.get({
      publicKey: {
        challenge: base64UrlToBytes(opt.challenge),
        rpId: opt.rpId,
        userVerification: 'required',
        allowCredentials: opt.credId ? [{ type: 'public-key', id: base64UrlToBytes(opt.credId) }] : [],
      },
    })) as PublicKeyCredential | null;
    if (!cred) throw new Error('Passkey 验证已取消');
    const res = cred.response as AuthenticatorAssertionResponse;
    return api.verifyArmPasskey({
      purpose: 'arm',
      requestId: req.requestId,
      machineId: req.machineId,
      ttlSeconds: req.ttlSeconds,
      credential: {
        id: cred.id,
        response: {
          clientDataJSON: bufferToBase64Url(res.clientDataJSON),
          authenticatorData: bufferToBase64Url(res.authenticatorData),
          signature: bufferToBase64Url(res.signature),
        },
      },
    });
  },

  rejectArmRequest(requestId: string): Promise<ArmRequestView> {
    return apiFetch<ArmRequestView>(`/api/v1/arm/requests/${enc(requestId)}/reject`, {
      method: 'POST',
      json: {},
    });
  },

  disarmMachine(machineId: string): Promise<ArmDisarmResponse> {
    return apiFetch<ArmDisarmResponse>('/api/v1/arm/disarm', {
      method: 'POST',
      json: { machineId },
    });
  },
};

function bufferToBase64Url(buf: ArrayBuffer): string {
  const bytes = new Uint8Array(buf);
  let bin = '';
  for (let i = 0; i < bytes.length; i += 1) bin += String.fromCharCode(bytes[i]);
  return btoa(bin).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/g, '');
}

function base64UrlToBytes(raw: string): Uint8Array<ArrayBuffer> {
  const pad = raw.length % 4 ? '='.repeat(4 - (raw.length % 4)) : '';
  const bin = atob((raw + pad).replace(/-/g, '+').replace(/_/g, '/'));
  const bytes = new Uint8Array(new ArrayBuffer(bin.length));
  for (let i = 0; i < bin.length; i += 1) bytes[i] = bin.charCodeAt(i);
  return bytes;
}

registerSeenSyncTransport((entries, flushOpts) =>
  api.markTasksSeen({ entries }, flushOpts).then((r) => r.seenTasks ?? {}),
);

export type { SessionRolloverConfig };

export function makeIdempotencyKey(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID();
  }
  return `k_${Date.now()}_${Math.random().toString(36).slice(2, 10)}`;
}

export function errMsg(err: unknown): string {
  if (err instanceof Error) return err.message;
  return String(err);
}
