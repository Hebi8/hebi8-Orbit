import { useMemo, useRef, useState } from 'react';
import { Inbox, X } from 'lucide-react';
import type { TaskSummary } from '../generated/protocol';
import { useAckHebi8Inbox, useHebi8Inbox, useResolveBusAlert } from '../hooks/queries';
import { errMsg } from '../lib/api';
import { STAGE2_LABELS } from '../lib/commandReceipts';
import { paths } from '../lib/router';

export interface Hebi8InboxProps {
  readOnly: boolean;
  tasks?: TaskSummary[];
  query: ReturnType<typeof useHebi8Inbox>;
  onClose: () => void;
}

interface PendingAckToken {
  seq: number;
  taskIds?: string[];
}

export function Hebi8Inbox({ readOnly, tasks, query, onClose }: Hebi8InboxProps) {
  const inbox = query.data;

  const [tab, setTab] = useState<'unread' | 'read'>('unread');
  const [ackError, setAckError] = useState('');
  const [resolveError, setResolveError] = useState('');
  const [resolvingKeys, setResolvingKeys] = useState<ReadonlySet<string>>(() => new Set());

  const tokenSeqRef = useRef(0);
  const inFlightAcksRef = useRef(new Map<number, PendingAckToken>());
  const [pendingState, setPendingState] = useState<{ globalMaxSeq: number; byTask: Record<string, number> }>({
    globalMaxSeq: 0,
    byTask: {},
  });
  const ack = useAckHebi8Inbox();
  const resolveAlert = useResolveBusAlert();

  const recomputePending = () => {
    let globalMaxSeq = 0;
    const byTask: Record<string, number> = {};
    for (const entry of inFlightAcksRef.current.values()) {
      if (!entry.taskIds || entry.taskIds.length === 0) {
        if (entry.seq > globalMaxSeq) globalMaxSeq = entry.seq;
      } else {
        for (const tid of entry.taskIds) {
          if (entry.seq > (byTask[tid] ?? 0)) byTask[tid] = entry.seq;
        }
      }
    }
    setPendingState({ globalMaxSeq, byTask });
  };

  const effectiveReadOnly = readOnly || query.isError;

  const triggerAck = async (req: { taskIds?: string[]; upToSeq: number }) => {
    if (effectiveReadOnly) return;
    const token = ++tokenSeqRef.current;
    inFlightAcksRef.current.set(token, { seq: req.upToSeq, taskIds: req.taskIds });
    recomputePending();
    setAckError('');
    try {
      await ack.mutateAsync(req);
    } catch (err) {
      setAckError(errMsg(err));
    } finally {
      inFlightAcksRef.current.delete(token);
      recomputePending();
    }
  };

  const handleResolveAlert = async (alertKey: string) => {
    if (effectiveReadOnly || resolvingKeys.has(alertKey)) return;
    setResolvingKeys((prev) => new Set(prev).add(alertKey));
    setResolveError('');
    try {
      await resolveAlert.mutateAsync({ alertKey });
    } catch (err) {
      setResolveError(errMsg(err));
    } finally {
      setResolvingKeys((prev) => {
        const next = new Set(prev);
        next.delete(alertKey);
        return next;
      });
    }
  };

  const topLevelItems = useMemo(
    () => (inbox?.items ?? []).filter((row) => !row.isChild),
    [inbox?.items],
  );
  const unreadItems = useMemo(
    () => topLevelItems.filter((row) => row.lastEventSeq > row.hebi8AckSeq),
    [topLevelItems],
  );
  const readItems = useMemo(
    () => topLevelItems.filter((row) => row.lastEventSeq <= row.hebi8AckSeq),
    [topLevelItems],
  );
  const openAlerts = useMemo(
    () => (inbox?.alerts ?? []).filter((a) => a.open),
    [inbox?.alerts],
  );
  const taskTitleById = useMemo(() => {
    const map = new Map<string, string>();
    for (const t of tasks ?? []) {
      if (t.taskId && t.title) map.set(t.taskId, t.title);
    }
    for (const row of inbox?.items ?? []) {
      if (row.taskId && row.title && !map.has(row.taskId)) map.set(row.taskId, row.title);
    }
    return map;
  }, [tasks, inbox?.items]);

  const unreadCount = inbox ? (inbox.items.length > 0 ? unreadItems.length : inbox.unreadCount) : 0;
  const maxEventSeq = inbox?.maxEventSeq ?? 0;
  const allAcking = pendingState.globalMaxSeq >= maxEventSeq && maxEventSeq > 0;
  const lockedAll = effectiveReadOnly || unreadCount === 0 || allAcking || maxEventSeq <= 0;
  const visibleRows = tab === 'unread' ? unreadItems : readItems;
  const activeError = ackError || resolveError;

  return (
    <aside className="h8-drawer h8-mailbox-drawer" aria-label="信箱">
      <div className="h8-drawer-hd">
        <div className="h8-drawer-title">
          <Inbox size={13.5} strokeWidth={1.7} />
          <span>信箱</span>
          <span className="h8-drawer-meta mono">{unreadCount} 未读</span>
        </div>
        <div className="h8-drawer-hd-acts">
          <button
            type="button"
            className="btn ghost sm h8-drawer-fold-btn"
            disabled={lockedAll}
            onClick={() => void triggerAck({ upToSeq: maxEventSeq })}
          >
            {allAcking ? STAGE2_LABELS.inboxAcking : '全部已阅'}
          </button>
          <button
            type="button"
            className="ib"
            title="关闭信箱"
            aria-label="关闭信箱"
            onClick={onClose}
          >
            <X size={14} strokeWidth={1.7} />
          </button>
        </div>
      </div>

      <div className="h8-drawer-body">
        <div className="h8-mailbox-scroll">
          {query.isError && (
            <div className="h8-inbox-actions muted">
              <span>信箱暂不可达</span>
              <button type="button" className="btn ghost sm" onClick={() => void query.refetch()}>
                重试
              </button>
            </div>
          )}

          {activeError && (
            <p className="bad-t h8-mailbox-err" role="alert">
              {activeError}
            </p>
          )}

          {openAlerts.length > 0 && (
            <section className="h8-mailbox-alerts" aria-label="总线告警">
              <div className="h8-mailbox-sec-hd">
                <span>总线告警</span>
                <span className="mono">{openAlerts.length}</span>
              </div>
              {openAlerts.map((alert) => {
                const resolving = resolvingKeys.has(alert.alertKey);
                const targetTitle = taskTitleById.get(alert.taskId) || alert.taskId;
                return (
                  <article
                    className={`h8-mailbox-alert ${resolving ? 'is-acking' : ''}`}
                    key={alert.alertKey}
                    style={resolving ? { opacity: 0.65 } : undefined}
                  >
                    <div className="grow">
                      <div className="h8-mailbox-alert-ttl">{alert.title}</div>
                      <a className="h8-inbox-title h8-mailbox-alert-link" href={paths.session(alert.taskId)}>
                        {targetTitle}
                      </a>
                      {alert.summary && <p>{alert.summary}</p>}
                    </div>
                    <button
                      type="button"
                      className="btn ghost sm"
                      disabled={effectiveReadOnly || resolving}
                      title={`消除告警 · ${alert.title}`}
                      onClick={() => void handleResolveAlert(alert.alertKey)}
                    >
                      {resolving ? '消除中…' : '消除'}
                    </button>
                  </article>
                );
              })}
            </section>
          )}

          <div className="h8-mailbox-tabs-bar">
            <div className="h8-mailbox-tabs" role="tablist" aria-label="信箱分类">
              <button
                type="button"
                role="tab"
                aria-selected={tab === 'unread'}
                onClick={() => setTab('unread')}
              >
                未读 <span className="mono">{unreadItems.length}</span>
              </button>
              <button
                type="button"
                role="tab"
                aria-selected={tab === 'read'}
                onClick={() => setTab('read')}
              >
                最近已读 <span className="mono">{readItems.length}</span>
              </button>
            </div>
          </div>

          {query.isLoading && !inbox ? (
            <div className="h8-mailbox-empty">载入信箱…</div>
          ) : visibleRows.length === 0 ? (
            <div className="h8-mailbox-empty">
              {tab === 'unread' ? '暂无未读会话更新' : '暂无最近已读会话'}
            </div>
          ) : (
            <section className="h8-mailbox-list" aria-label={tab === 'unread' ? '未读会话' : '最近已读会话'}>
              {visibleRows.map((row) => {
                const isUnread = row.lastEventSeq > row.hebi8AckSeq;
                const globalCovers = isUnread && pendingState.globalMaxSeq > 0 && row.lastEventSeq <= pendingState.globalMaxSeq;
                const taskSeq = pendingState.byTask[row.taskId] ?? 0;
                const taskCovers = isUnread && taskSeq > 0 && row.lastEventSeq <= taskSeq;
                const ackingRow = globalCovers || taskCovers;
                return (
                  <article
                    className={`h8-inbox-item ${ackingRow ? 'is-acking' : ''}`}
                    key={row.taskId}
                    style={ackingRow ? { opacity: 0.65 } : undefined}
                  >
                    <div className="grow">
                      <a className="h8-inbox-title" href={paths.session(row.taskId)}>
                        {row.title}
                      </a>
                      {row.lastSummary && <p>{row.lastSummary}</p>}
                    </div>
                    {isUnread && (
                      <button
                        type="button"
                        className="btn ghost sm"
                        disabled={effectiveReadOnly || ackingRow}
                        title={'标记已阅 · ' + row.title}
                        onClick={() => void triggerAck({ taskIds: [row.taskId], upToSeq: row.lastEventSeq })}
                      >
                        {ackingRow ? STAGE2_LABELS.inboxAcking : '已阅'}
                      </button>
                    )}
                  </article>
                );
              })}
            </section>
          )}
        </div>
      </div>
    </aside>
  );
}
