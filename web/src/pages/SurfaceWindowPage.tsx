import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Code2, CornerDownLeft, Eye, PanelRight } from 'lucide-react';
import type { AttemptView, BootstrapResponse, EventRecord, TaskTimelineResponse } from '../generated/protocol';
import { HtmlSurfaceFrame, type SurfaceViewMode } from '../components/HtmlSurface';
import {
  getAttemptRawSyncController,
  hydrateAttemptRawUntilEvent,
  useAttemptRaw,
  useTimeline,
} from '../hooks/queries';
import { PA_PROJECT_ID, isAttemptLive } from '../lib/format';
import {
  compareSurfaceOrder,
  htmlSurfaceStore,
  makeSurfaceKey,
  parseSurfaceRef,
  scanOrbitHtmlFences,
  useHtmlSurfaceSnapshot,
  type SurfaceMessageOrder,
} from '../lib/htmlSurface';
import { navigate, paths, replaceHash } from '../lib/router';
import { buildSegments, mergeTurnSegmentEvents, projectTurnMessages, selectTurnReply } from '../lib/segments';
import { isNonHumanWakeupAttempt } from '../lib/wakeup';

type ProjectedSurfaceMatch =
  | {
      status: 'ready';
      code: string;
      title: string;
      explicitId?: string;
      preferredSlot: 'top' | 'right';
      height?: number;
      order: SurfaceMessageOrder;
    }
  | { status: 'streaming'; title: string }
  | { status: 'hydrating'; title?: string }
  | { status: 'not_found' };

function parseMessageSeq(key: string): number | undefined {
  const m = /^m(\d+)$/.exec(key);
  return m ? Number(m[1]) : undefined;
}

const DETAIL_SCOPE_SUFFIX = '~detail';

function stripDetailScope(rootMessageId: string): string {
  return rootMessageId.endsWith(DETAIL_SCOPE_SUFFIX)
    ? rootMessageId.slice(0, -DETAIL_SCOPE_SUFFIX.length)
    : rootMessageId;
}

function attemptMentionsEvent(
  tl: TaskTimelineResponse,
  attemptId: string,
  rootMessageId: string,
  cachedRaw: readonly EventRecord[] | undefined,
): boolean {
  const baseRootId = stripDetailScope(rootMessageId);
  if (tl.replyEventIds?.[attemptId] === baseRootId) return true;
  if (cachedRaw?.some((e) => e.eventId === baseRootId)) return true;
  if (tl.recentAttemptRaw?.[attemptId]?.some((e) => e.eventId === baseRootId)) return true;
  return tl.events.some((e) => e.attemptId === attemptId && e.eventId === baseRootId);
}

function extractProjectedSurfaceFromAttempt(
  tl: TaskTimelineResponse,
  attempt: AttemptView,
  rootMessageId: string,
  blockId: string,
  rawEvents: readonly EventRecord[],
  rawComplete: boolean,
): ProjectedSurfaceMatch {
  const live = isAttemptLive(attempt.state);
  const isPA = tl.task.projectId === PA_PROJECT_ID;
  const promptText = attempt.promptText?.trim() || (attempt.attemptNo === 1 ? tl.task.goal : '');
  const isNonHumanWakeup = isNonHumanWakeupAttempt(attempt, promptText);
  const isSubscribedWakeup = attempt.turnPresenceMode === 'subscribed_wakeup';
  const replyEventId = tl.replyEventIds?.[attempt.attemptId];

  const segs = buildSegments(
    mergeTurnSegmentEvents(rawEvents, tl.events, attempt.attemptId),
    tl.inTurnInputs?.filter((inp) => inp.attemptId === attempt.attemptId),
  );
  const reply = selectTurnReply(segs, live, replyEventId);
  const projected = projectTurnMessages(segs, reply, live, {
    isPA,
    isNonHumanWakeup,
    isSubscribedWakeup,
  });

  const isDetailScope = rootMessageId.endsWith(DETAIL_SCOPE_SUFFIX);
  const baseRootId = isDetailScope ? rootMessageId.slice(0, -DETAIL_SCOPE_SUFFIX.length) : rootMessageId;

  for (const seg of projected) {
    if (seg.kind !== 'msg' && seg.kind !== 'busReply') continue;
    const msgId = seg.kind === 'busReply' ? seg.eventId : seg.targetId || seg.messageId || seg.key;
    const matchesRoot =
      msgId === baseRootId ||
      (seg.kind === 'msg' && Boolean(seg.eventIds?.includes(baseRootId)));
    if (!matchesRoot) continue;
    const primaryText = isDetailScope && seg.kind === 'busReply' ? (seg.detail ?? '') : seg.text;
    let fences = scanOrbitHtmlFences(primaryText);
    let match = fences.find((f) => f.meta.blockId === blockId);
    if (!match && !isDetailScope && seg.kind === 'busReply' && seg.detail) {
      fences = scanOrbitHtmlFences(seg.detail);
      match = fences.find((f) => f.meta.blockId === blockId);
    }
    if (!match) {
      return rawComplete ? { status: 'not_found' } : { status: 'hydrating' };
    }
    if (!rawComplete) {
      // Never finalize or short-circuit while earlier/later raw pages are still draining.
      return { status: 'hydrating', title: match.meta.title };
    }
    if (live && !match.closed) {
      return { status: 'streaming', title: match.meta.title };
    }
    const seq = seg.kind === 'busReply' ? seg.seq : parseMessageSeq(seg.key);
    return {
      status: 'ready',
      code: match.code,
      title: match.meta.title,
      explicitId: match.meta.explicitId,
      preferredSlot: match.meta.slot,
      height: match.meta.height,
      order: {
        seq,
        createdAt: seg.createdAt,
        ordinal: match.ordinal,
      },
    };
  }
  return rawComplete ? { status: 'not_found' } : { status: 'hydrating' };
}

/**
 * Standalone pop-out window route (`#/surface/<taskId>/<encodedSurfaceRef>`).
 * Reuses `useTimeline`, `useAttemptRaw` (pagination catchup, `attemptWatchRegistry` WS watch,
 * and reconnect polling), and `selectTurnReply` / `projectTurnMessages`.
 */
export function SurfaceWindowPage({
  boot,
  taskId,
  surfaceRef,
}: {
  boot: BootstrapResponse;
  taskId: string;
  surfaceRef: string;
}) {
  const qc = useQueryClient();
  const parsed = useMemo(() => parseSurfaceRef(surfaceRef), [surfaceRef]);
  const initialSurfaceKey = useMemo(
    () => (parsed ? makeSurfaceKey(taskId, parsed.rootMessageId, parsed.blockId) : ''),
    [taskId, parsed],
  );
  const [activeSurfaceKey, setActiveSurfaceKey] = useState(initialSurfaceKey);
  const [viewMode, setViewMode] = useState<SurfaceViewMode>('preview');
  const [locatedAttemptId, setLocatedAttemptId] = useState<string | null>(null);
  const [probingAttempts, setProbingAttempts] = useState(false);

  useEffect(() => {
    setActiveSurfaceKey(initialSurfaceKey);
    setLocatedAttemptId(null);
  }, [initialSurfaceKey]);

  const snap = useHtmlSurfaceSnapshot();
  const record = activeSurfaceKey ? snap.records[activeSurfaceKey] : undefined;
  const tlq = useTimeline(record ? undefined : taskId, false);
  const tl = tlq.data;
  const returnHash =
    tl?.task.projectId === PA_PROJECT_ID || (boot.hebi8MainTaskId && taskId === boot.hebi8MainTaskId)
      ? paths.hebi8()
      : paths.session(taskId);
  const activeKeyRef = useRef(activeSurfaceKey);
  activeKeyRef.current = activeSurfaceKey;

  // Ask opener / sibling tabs for latest snapshot immediately on mount.
  useEffect(() => {
    if (!activeSurfaceKey || !parsed) return;
    if (!htmlSurfaceStore.getRecord(activeSurfaceKey)) {
      const explicitHint = parsed.blockId.startsWith('blk-') ? undefined : parsed.blockId;
      htmlSurfaceStore.requestSnapshot(taskId, activeSurfaceKey, explicitHint);
    }
  }, [taskId, activeSurfaceKey, parsed]);

  // Identify the matched attempt synchronously when referenced in timeline/cache, or fall back to active live attempt.
  const matchedAttemptId = useMemo(() => {
    if (!tl || !parsed) return null;
    for (let i = tl.attempts.length - 1; i >= 0; i--) {
      const att = tl.attempts[i];
      const cachedRaw = qc.getQueryData<EventRecord[]>(['attempt-raw', att.attemptId]);
      if (attemptMentionsEvent(tl, att.attemptId, parsed.rootMessageId, cachedRaw)) {
        return att.attemptId;
      }
    }
    return locatedAttemptId;
  }, [tl, parsed, qc, locatedAttemptId]);

  const liveFallbackAttemptId = useMemo(() => {
    if (!tl) return null;
    for (let i = tl.attempts.length - 1; i >= 0; i--) {
      if (isAttemptLive(tl.attempts[i].state)) return tl.attempts[i].attemptId;
    }
    return null;
  }, [tl]);

  const targetAttemptId = matchedAttemptId ?? liveFallbackAttemptId;
  const targetAttempt = useMemo(
    () => (tl && targetAttemptId ? tl.attempts.find((a) => a.attemptId === targetAttemptId) ?? null : null),
    [tl, targetAttemptId],
  );
  const targetLive = Boolean(targetAttempt && isAttemptLive(targetAttempt.state));

  // Locate older un-inlined attempts lazily when no cached attempt mentions `rootMessageId` yet.
  useEffect(() => {
    if (record || !parsed || !tl || matchedAttemptId) return;
    let cancelled = false;
    setProbingAttempts(true);
    const baseRootId = stripDetailScope(parsed.rootMessageId);
    void (async () => {
      for (let i = tl.attempts.length - 1; i >= 0; i--) {
        if (cancelled) return;
        const att = tl.attempts[i];
        try {
          const hit = await hydrateAttemptRawUntilEvent(qc, att.attemptId, baseRootId, {
            live: isAttemptLive(att.state),
          });
          if (cancelled) return;
          if (hit) {
            setLocatedAttemptId(att.attemptId);
            return;
          }
        } catch {
          // continue checking older attempts
        }
      }
    })().finally(() => {
      if (!cancelled) setProbingAttempts(false);
    });
    return () => {
      cancelled = true;
    };
  }, [record, parsed, tl, matchedAttemptId, qc]);

  // Mount existing `useAttemptRaw` to drain paginated raw frames (>500 events), subscribe `watch_attempts`
  // over WS for standalone live windows, and poll on reconnect.
  const rawQ = useAttemptRaw(targetAttempt?.attemptId, {
    enabled: !record && Boolean(targetAttempt),
    live: targetLive,
    immutable: !targetLive,
  });

  const sync = getAttemptRawSyncController(qc);
  const targetRawComplete = Boolean(
    targetAttempt &&
      (sync.hasState(targetAttempt.attemptId)
        ? sync.isCaughtUp(targetAttempt.attemptId)
        : tl?.attemptRawComplete?.[targetAttempt.attemptId] === true),
  );
  const targetRawEvents = useMemo(
    () => rawQ.data ?? (targetAttempt ? tl?.recentAttemptRaw?.[targetAttempt.attemptId] : undefined) ?? [],
    [rawQ.data, targetAttempt, tl],
  );

  const projectedMatch = useMemo<ProjectedSurfaceMatch>(() => {
    if (record || !parsed || !tl || !targetAttempt) return { status: 'not_found' };
    return extractProjectedSurfaceFromAttempt(
      tl,
      targetAttempt,
      parsed.rootMessageId,
      parsed.blockId,
      targetRawEvents,
      targetRawComplete,
    );
  }, [record, parsed, tl, targetAttempt, targetRawEvents, targetRawComplete]);

  useEffect(() => {
    if (record || !parsed || projectedMatch.status !== 'ready') return;
    htmlSurfaceStore.registerSurface({
      taskId,
      rootMessageId: parsed.rootMessageId,
      blockId: parsed.blockId,
      explicitId: projectedMatch.explicitId,
      title: projectedMatch.title,
      preferredSlot: projectedMatch.preferredSlot,
      height: projectedMatch.height,
      code: projectedMatch.code,
      order: projectedMatch.order,
    });
  }, [record, parsed, projectedMatch, taskId]);

  // Announce pop-out lifecycle so the main window renders a single compact anchor pill and reclaims cleanly on close.
  useEffect(() => {
    if (!activeSurfaceKey) return;
    const openedKey = activeSurfaceKey;
    htmlSurfaceStore.markWindowOpened(taskId, openedKey, true);
    const notifyClose = () => {
      htmlSurfaceStore.markWindowClosed(taskId, openedKey, true);
    };
    window.addEventListener('beforeunload', notifyClose);
    window.addEventListener('pagehide', notifyClose);
    return () => {
      window.removeEventListener('beforeunload', notifyClose);
      window.removeEventListener('pagehide', notifyClose);
      notifyClose();
    };
  }, [taskId, activeSurfaceKey]);

  // Follow newer named `id="..."` revision advances smoothly while preserving state and ignoring older backfills.
  useEffect(() => {
    return htmlSurfaceStore.subscribeRevisionAdvance((pkt) => {
      if (pkt.taskId !== taskId) return;
      const cur = htmlSurfaceStore.getRecord(activeKeyRef.current);
      const curExplicitId = cur?.explicitId ?? (parsed && !parsed.blockId.startsWith('blk-') ? parsed.blockId : undefined);
      if (
        curExplicitId &&
        curExplicitId === pkt.explicitId &&
        pkt.record.surfaceKey !== activeKeyRef.current &&
        compareSurfaceOrder(pkt.record.order, cur?.order) >= 0
      ) {
        const prevKey = activeKeyRef.current;
        htmlSurfaceStore.markWindowClosed(taskId, prevKey, true);
        setActiveSurfaceKey(pkt.record.surfaceKey);
        replaceHash(paths.surface(taskId, `${pkt.record.rootMessageId}:${pkt.record.blockId}`));
      }
    });
  }, [taskId, parsed]);

  // Close pop-out window cleanly when main window reclaims this surface back to top or right.
  useEffect(() => {
    return htmlSurfaceStore.subscribeSlotTransfer((pkt) => {
      if (pkt.surfaceKey !== activeKeyRef.current) return;
      if (pkt.targetSlot === 'top' || pkt.targetSlot === 'right') {
        window.close();
      }
    });
  }, []);

  const handleDockToRight = useCallback(() => {
    if (!activeSurfaceKey) return;
    htmlSurfaceStore.transferFromWindowToRight(taskId, activeSurfaceKey);
    window.close();
    // If opened directly as a standalone tab (no window.opener), navigate back to the session route.
    if (!window.opener) {
      htmlSurfaceStore.openInRightStage(taskId, activeSurfaceKey, { manual: true });
      navigate(returnHash);
    }
  }, [taskId, activeSurfaceKey, returnHash]);

  const streamingTitle =
    projectedMatch.status === 'streaming'
      ? projectedMatch.title
      : projectedMatch.status === 'hydrating' && targetLive && projectedMatch.title
        ? projectedMatch.title
        : null;
  const title = record?.title || streamingTitle || parsed?.blockId || 'HTML 画布';
  const isHydrating =
    !record &&
    (tlq.isLoading ||
      probingAttempts ||
      rawQ.isFetching ||
      targetLive ||
      projectedMatch.status === 'hydrating' ||
      projectedMatch.status === 'ready');

  useEffect(() => {
    document.title = `${title} · hebi8/orbit`;
  }, [title]);

  return (
    <div className="surface-win-shell">
      <header className="surface-win-hd window-drag">
        <div className="surface-win-title-wrap">
          <span className="html-surface-anchor-ico" aria-hidden="true">
            <PanelRight size={14} strokeWidth={1.65} />
          </span>
          <span className="surface-win-title ell" title={title}>
            {title}
          </span>
          {record?.explicitId && record.explicitId !== title && (
            <span className="html-surface-id mono faint">{record.explicitId}</span>
          )}
        </div>
        <div className="surface-win-acts">
          <div className="html-surface-seg" role="group" aria-label="画布视图切换">
            <button
              type="button"
              className={viewMode === 'preview' ? 'on' : ''}
              aria-pressed={viewMode === 'preview'}
              onClick={() => setViewMode('preview')}
            >
              <Eye size={11.5} strokeWidth={1.7} />
              <span>预览</span>
            </button>
            <button
              type="button"
              className={viewMode === 'source' ? 'on' : ''}
              aria-pressed={viewMode === 'source'}
              onClick={() => setViewMode('source')}
            >
              <Code2 size={11.5} strokeWidth={1.7} />
              <span>源码</span>
            </button>
          </div>
          <button type="button" className="html-surface-btn is-primary" onClick={handleDockToRight}>
            <CornerDownLeft size={12} strokeWidth={1.75} />
            <span>收回右侧分栏</span>
          </button>
        </div>
      </header>

      <main className="surface-win-body">
        {!parsed ? (
          <div className="empty">无效的交互画布地址。</div>
        ) : record ? (
          <HtmlSurfaceFrame
            taskId={record.taskId}
            surfaceKey={record.surfaceKey}
            title={record.title}
            code={record.code}
            layoutMode="stage"
            viewMode={viewMode}
          />
        ) : streamingTitle ? (
          <div className="empty">
            <div className="html-surface-placeholder" data-surface-state="streaming" role="status">
              <span className="spin" aria-hidden="true" />
              <span className="ell">正在生成交互画布 · {streamingTitle}…</span>
            </div>
          </div>
        ) : isHydrating ? (
          <div className="empty">载入交互画布…</div>
        ) : (
          <div className="empty">
            <p style={{ margin: '0 0 10px' }}>未在当前会话中找到对应交互画布。</p>
            <button type="button" className="btn ghost" onClick={() => navigate(returnHash)}>
              返回所属会话
            </button>
          </div>
        )}
      </main>
    </div>
  );
}
