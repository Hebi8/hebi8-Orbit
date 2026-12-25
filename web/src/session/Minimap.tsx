import { useEffect, useState, type RefObject } from 'react';
import type { TaskTimelineResponse } from '../generated/protocol';

/** Thin left-edge rail: one tick per turn, tinted for approvals / failures; click to jump. */
export function Minimap({
  tl,
  stageRef,
  patrolGroupByAttemptId,
  onJumpToAttempt,
}: {
  tl: TaskTimelineResponse;
  stageRef: RefObject<HTMLDivElement | null>;
  patrolGroupByAttemptId?: ReadonlyMap<string, string>;
  onJumpToAttempt?: (attemptId: string) => void;
}) {
  const attempts = tl.attempts;
  const [cur, setCur] = useState<string>('');

  useEffect(() => {
    const root = stageRef.current;
    if (!root || attempts.length < 2) return;
    const io = new IntersectionObserver(
      (entries) => {
        const visible = entries.filter((e) => e.isIntersecting).sort((a, b) => a.boundingClientRect.top - b.boundingClientRect.top);
        if (visible[0]) setCur(visible[0].target.id);
      },
      { root, threshold: 0.15 },
    );
    const observed = new Set<HTMLElement>();
    for (const a of attempts) {
      const groupId = patrolGroupByAttemptId?.get(a.attemptId);
      const el = document.getElementById(`turn-${a.attemptId}`) ?? (groupId ? document.getElementById(groupId) : null);
      if (el && !observed.has(el)) {
        observed.add(el);
        io.observe(el);
      }
    }
    return () => io.disconnect();
  }, [attempts, stageRef, patrolGroupByAttemptId]);

  if (attempts.length < 2) return null;
  const n = attempts.length;
  return (
    <div className="minimap no-mobile" aria-hidden="true">
      <span className="rail" />
      {attempts.map((a, i) => {
        const pendingAp = tl.approvals.some((ap) => ap.attemptId === a.attemptId && ap.state === 'pending');
        const warn = a.state === 'needs_verification' || a.state === 'failed' || a.state === 'expired';
        const id = `turn-${a.attemptId}`;
        const groupId = patrolGroupByAttemptId?.get(a.attemptId);
        const isCurrent = cur === id || (Boolean(groupId) && cur === groupId);
        const cls = ['tick', isCurrent ? 'cur' : '', pendingAp ? 'ap' : warn ? 'warn' : ''].filter(Boolean).join(' ');
        return (
          <button
            type="button"
            key={a.attemptId}
            className={cls}
            style={{ top: `${(i / Math.max(1, n - 1)) * 100}%` }}
            title={`第 ${a.attemptNo} 轮`}
            tabIndex={-1}
            onClick={() => {
              if (onJumpToAttempt) onJumpToAttempt(a.attemptId);
              else document.getElementById(id)?.scrollIntoView({ behavior: 'smooth', block: 'start' });
            }}
          />
        );
      })}
    </div>
  );
}
