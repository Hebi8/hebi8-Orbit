import type { BusBackplaneResponse, ChildTaskView } from '../generated/protocol';
import { StatusMark } from '../components/StatusMark';
import { useMessagePeek } from '../hooks/useMessagePeek';
import { formatTokenUsage, mergeSessionMarks, taskTitle, type SessionMark } from '../lib/format';
import { paths } from '../lib/router';
import { useWorkbenchStore } from '../store/useWorkbenchStore';

function ChildPeek({ mailboxId, label, msgId, summary }: {
  mailboxId: string; label: string; msgId?: string; summary?: string;
}) {
  const { open, toggle, rows, error, load, more, busy } = useMessagePeek(mailboxId, msgId);
  return <div>
    <button className="child-peek-toggle" type="button" aria-expanded={open} disabled={busy} onClick={toggle}>
      {label} · {open ? '收起' : '查看'}
    </button>
    {open && <section className="child-peek" aria-label="只读消息">
      {summary && <p>{summary}</p>}
      {rows.map((row) => <article key={row.msgId}>
        <span className="faint">{row.fromMailboxId} · {row.state === 'unread' ? '未读' : '已读'}{row.noWake && ' · 静默'}</span>
        <p>{row.body}</p>
      </article>)}
      {busy && <p>读取中…</p>}
      {!busy && !rows.length && !error && <p>暂无消息</p>}
      {error && <p role="alert">{error}</p>}
      {!busy && (more || error) && <button className="lk" type="button" onClick={() => void load()}>{error ? '重试' : '下一页'}</button>}
    </section>}
  </div>;
}

const REVIEW_GATE_STATE_LABELS: Record<string, string> = {
  approved: '已通过',
  escalated: '已移交终验',
  in_review: '审查中',
  revising: '修订中',
  arbitrating: '仲裁中',
  active: '待审查',
};

function reviewGateStateLabel(state: string): string {
  return REVIEW_GATE_STATE_LABELS[state] ?? state;
}

export function ChildSessionRow({ child, siblings, sample, mark, projectLabel, onOpen }: {
  child: ChildTaskView;
  siblings: ChildTaskView[];
  sample?: BusBackplaneResponse;
  mark: SessionMark;
  projectLabel?: string;
  onOpen: () => void;
}) {
  const openReview = useWorkbenchStore((s) => s.openReview);
  const { taskId, parentTaskId, afterTaskId, settlePolicy, barrierGroup } = child;
  const hasCodeDiff =
    (child.filesChanged ?? 0) > 0 || (child.insertions ?? 0) > 0 || (child.deletions ?? 0) > 0;
  const title = (id: string) => {
    const sibling = siblings.find((s) => s.taskId === id);
    return sibling ? taskTitle(sibling) : sample?.mailboxes.find((m) => m.mailboxId === 'task:' + id)?.title || id;
  };
  const predecessor = afterTaskId || sample?.wakeupEdges.find((e) => e.toTaskId === taskId && e.kind === 'pipeline')?.fromTaskId;
  const gate = sample?.reviewGates.find((g) => g.workerTaskId === taskId);
  const reviewing = sample?.reviewGates.filter((g) => g.reviewerTaskId === taskId);
  const barrier = sample?.barriers.find((b) => b.parentTaskId === parentTaskId &&
    ((settlePolicy === 'barrier' && b.barrierGroup === barrierGroup) || b.inFlightTaskIds.includes(taskId)));
  const mailboxId = 'task:' + taskId;
  const unread = sample?.mailboxes.find((m) => m.mailboxId === mailboxId)?.unreadDirect;
  const alerts = sample?.recentAlerts.filter((a) => a.taskId === taskId && a.open && a.reason === 'hop_ttl_circuit_breaker');
  const attention = Boolean(alerts?.length);
  const review = gate && `审查 R${gate.currentRound}/${gate.maxRounds} · ${reviewGateStateLabel(gate.state)}`;
  const childUsage = formatTokenUsage(child.tokenUsage);
  const coldResets = child.coldResetCount ?? 0;
  const childTokenTitle =
    coldResets > 0 && childUsage
      ? `冷恢复 ${coldResets} 次 · ${childUsage.title}`
      : coldResets > 0
        ? `冷恢复 ${coldResets} 次`
        : childUsage?.title ?? undefined;
  const baseButtonTitle = child.goal || taskTitle(child);
  const buttonTitle = childTokenTitle ? `${baseButtonTitle}\n${childTokenTitle}` : baseButtonTitle;
  return <div className="child-row">
    <button type="button" className="frow" onClick={onOpen} title={buttonTitle}>
      <span className="ell grow">{taskTitle(child)}</span>
      <StatusMark mark={mergeSessionMarks(mark, attention ? 'needs-you' : null)} reserveSlot />
    </button>
    <div className="child-relations">
      {projectLabel && <span className="child-rel-proj">{projectLabel}</span>}
      {hasCodeDiff && (
        <button
          type="button"
          className="lk mono"
          data-child-code-diff={child.taskId}
          title={
            (child.filesChanged ?? 0) > 0
              ? `查看子会话净改动（${child.filesChanged} 个文件）`
              : '查看子会话净改动'
          }
          onClick={() => openReview('code', child.taskId, undefined, undefined, 'total')}
        >
          <span className="add">+{child.insertions ?? 0}</span>{' '}
          <span className="del">−{child.deletions ?? 0}</span>
        </button>
      )}
      {barrier && <details>
        <summary>Barrier {barrier.totalCount - barrier.inFlightCount}/{barrier.totalCount}{barrier.shortCircuit && ' · 短路'}</summary>
        <div>批次 · {barrier.barrierGroup}</div>
        {barrier.inFlightTaskIds.map((id) => <a key={id} href={paths.session(id)}>等待 · {title(id)}</a>)}
      </details>}
      {gate && (gate.reviewerTaskId
        ? <a href={paths.session(gate.reviewerTaskId)} title={title(gate.reviewerTaskId)}>{review}</a>
        : <span>{review}</span>)}
      {reviewing?.map((g) => <a key={g.workerTaskId} href={paths.session(g.workerTaskId)}>审查 → {title(g.workerTaskId)}</a>)}
      {predecessor && <a href={paths.session(predecessor)}>after → {title(predecessor)}</a>}
      {!!unread && <ChildPeek mailboxId={mailboxId} label={'未读直达 ' + unread} />}
      {alerts?.map((alert) => (alert.msgIds.length ? alert.msgIds : [undefined]).map((id, i) => (
        <ChildPeek key={alert.alertKey + '/' + id} mailboxId={mailboxId} msgId={id}
          label={'Hop-TTL 熔断' + (alert.msgIds.length > 1 ? ' ' + (i + 1) : '')} summary={alert.summary} />
      )))}
    </div>
  </div>;
}
