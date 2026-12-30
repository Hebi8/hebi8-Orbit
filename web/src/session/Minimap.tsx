import { useCallback, useEffect, useId, useMemo, useRef, useState, type PointerEvent as ReactPointerEvent, type RefObject } from 'react';
import type { TaskTimelineResponse } from '../generated/protocol';
import { hhmm } from '../lib/format';

const RING_WIDTH = 38;
const RING_HEIGHT = 224;
const CENTER_Y = RING_HEIGHT / 2;
const RADIUS_Y = 92;
const BASE_X = 6;
const ARC_BOW_X = 15;
const VISIBLE_HALF_SPAN = 4;
const MAX_ANGLE = Math.PI * 0.42;
const MAX_DAMPED_OVERSHOOT = 0.42;
const DRAG_PX_PER_TURN = 24;
const WHEEL_SETTLE_MS = 160;
const READOUT_LINGER_MS = 900;

/**
 * Clamps a virtual turn index with soft rubber-band resistance past Turn 1 (0) and Turn N (count - 1).
 * Strictly non-wrapping (`damped_arc` boundary).
 */
export function clampDampedVirtualIndex(raw: number, count: number): number {
  const maxIdx = Math.max(0, count - 1);
  if (raw < 0) {
    const excess = -raw;
    return -(excess / (1 + excess / MAX_DAMPED_OVERSHOOT));
  }
  if (raw > maxIdx) {
    const excess = raw - maxIdx;
    return maxIdx + excess / (1 + excess / MAX_DAMPED_OVERSHOOT);
  }
  return raw;
}

export interface OrbitalNodeProjection {
  x: number;
  y: number;
  scale: number;
  opacity: number;
  angle: number;
}

/** Projects a turn index relative to `virtualIndex` onto the 3D vertical orbital arc. */
export function projectOrbitalNode(index: number, virtualIndex: number): OrbitalNodeProjection {
  const delta = index - virtualIndex;
  const clampedNorm = Math.max(-1.15, Math.min(1.15, delta / VISIBLE_HALF_SPAN));
  const angle = clampedNorm * MAX_ANGLE;
  const cosT = Math.max(0, Math.cos(angle));
  const y = CENTER_Y + Math.sin(angle) * RADIUS_Y;
  const x = BASE_X + cosT * ARC_BOW_X;
  const scale = 0.62 + 0.38 * cosT;
  const opacity = Math.max(0.18, Math.pow(cosT, 1.35));
  return { x, y, scale, opacity, angle };
}

/**
 * Left-side Orbital Turn Ring (`damped_arc` boundary):
 * Projects turns onto a subtle vertical 3D orbital arc centered in the stage corridor,
 * supporting wheel spin, vertical pointer drag, and direct node click with damped stops at 0 and n - 1.
 */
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
  const n = attempts.length;
  const gradId = useId();
  const ringRef = useRef<HTMLDivElement | null>(null);
  const [cur, setCur] = useState<string>('');
  const [virtualIndex, setVirtualIndex] = useState<number>(0);
  const virtualIndexRef = useRef<number>(0);
  virtualIndexRef.current = virtualIndex;

  const [hoveredIdx, setHoveredIdx] = useState<number | null>(null);
  const [ringHovered, setRingHovered] = useState(false);
  const [spinning, setSpinning] = useState(false);
  const [dragging, setDragging] = useState(false);
  const [edgeBump, setEdgeBump] = useState<'start' | 'end' | null>(null);

  const settleTimerRef = useRef<number | undefined>(undefined);
  const lingerTimerRef = useRef<number | undefined>(undefined);
  const interactingRef = useRef(false);
  const suppressNextClickRef = useRef(false);
  const suppressClickTimerRef = useRef<number | undefined>(undefined);
  const dragRef = useRef<{
    pointerId: number;
    startY: number;
    startIdx: number;
    moved: boolean;
    captured: boolean;
  } | null>(null);

  const activeIndex = useMemo(() => {
    if (n === 0) return 0;
    if (cur) {
      const idx = attempts.findIndex((a) => {
        const id = `turn-${a.attemptId}`;
        const groupId = patrolGroupByAttemptId?.get(a.attemptId);
        return cur === id || (Boolean(groupId) && cur === groupId);
      });
      if (idx >= 0) return idx;
    }
    return n - 1;
  }, [attempts, cur, n, patrolGroupByAttemptId]);

  const jumpToIndex = useCallback(
    (rawIdx: number) => {
      if (n === 0) return;
      const idx = Math.max(0, Math.min(n - 1, Math.round(rawIdx)));
      const target = attempts[idx];
      if (!target) return;
      const id = `turn-${target.attemptId}`;
      setCur(id);
      setVirtualIndex(idx);
      virtualIndexRef.current = idx;
      if (onJumpToAttempt) onJumpToAttempt(target.attemptId);
      else document.getElementById(id)?.scrollIntoView({ behavior: 'smooth', block: 'start' });
    },
    [attempts, n, onJumpToAttempt],
  );

  // Keep virtualIndex bounded when attempts length changes.
  useEffect(() => {
    if (n < 2) return;
    setVirtualIndex((prev) => Math.max(0, Math.min(n - 1, prev)));
  }, [n]);

  // Smoothly track the scrolled active turn when user isn't directly interacting with the dial.
  useEffect(() => {
    if (n < 2 || interactingRef.current) return;
    setVirtualIndex(activeIndex);
  }, [activeIndex, n]);

  // Track active scrolled turn via IntersectionObserver on stageRef.
  useEffect(() => {
    const root = stageRef.current;
    if (!root || attempts.length < 2) return;
    const io = new IntersectionObserver(
      (entries) => {
        const visible = entries
          .filter((e) => e.isIntersecting)
          .sort((a, b) => a.boundingClientRect.top - b.boundingClientRect.top);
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

  const scheduleWheelSettle = useCallback(() => {
    if (settleTimerRef.current !== undefined) window.clearTimeout(settleTimerRef.current);
    settleTimerRef.current = window.setTimeout(() => {
      settleTimerRef.current = undefined;
      interactingRef.current = false;
      const snapped = Math.max(0, Math.min(Math.max(0, n - 1), Math.round(virtualIndexRef.current)));
      setVirtualIndex(snapped);
      virtualIndexRef.current = snapped;
      setEdgeBump(null);
    }, WHEEL_SETTLE_MS);

    if (lingerTimerRef.current !== undefined) window.clearTimeout(lingerTimerRef.current);
    lingerTimerRef.current = window.setTimeout(() => {
      lingerTimerRef.current = undefined;
      setSpinning(false);
    }, READOUT_LINGER_MS);
  }, [n]);

  // Non-passive native wheel listener so hovering & spinning the ring never leaks scroll to .stage.
  useEffect(() => {
    const el = ringRef.current;
    if (!el || n < 2) return;
    const onWheel = (e: WheelEvent) => {
      if (e.deltaY === 0) return;
      e.preventDefault();
      e.stopPropagation();
      interactingRef.current = true;
      setSpinning(true);
      const step = Math.sign(e.deltaY) * Math.min(4, Math.max(0.55, Math.abs(e.deltaY) / 48));
      const rawNext = virtualIndexRef.current + step;
      const damped = clampDampedVirtualIndex(rawNext, n);
      virtualIndexRef.current = damped;
      setVirtualIndex(damped);
      if (rawNext < 0) setEdgeBump('start');
      else if (rawNext > n - 1) setEdgeBump('end');
      else setEdgeBump(null);
      scheduleWheelSettle();
    };
    el.addEventListener('wheel', onWheel, { passive: false });
    return () => {
      el.removeEventListener('wheel', onWheel);
    };
  }, [n, scheduleWheelSettle]);

  useEffect(() => {
    return () => {
      if (settleTimerRef.current !== undefined) window.clearTimeout(settleTimerRef.current);
      if (lingerTimerRef.current !== undefined) window.clearTimeout(lingerTimerRef.current);
      if (suppressClickTimerRef.current !== undefined) window.clearTimeout(suppressClickTimerRef.current);
    };
  }, []);

  const handlePointerDown = (e: ReactPointerEvent<HTMLDivElement>) => {
    if (e.button !== 0 || n < 2) return;
    dragRef.current = {
      pointerId: e.pointerId,
      startY: e.clientY,
      startIdx: virtualIndexRef.current,
      moved: false,
      captured: false,
    };
  };

  const handlePointerMove = (e: ReactPointerEvent<HTMLDivElement>) => {
    const st = dragRef.current;
    if (!st || st.pointerId !== e.pointerId) return;
    if (e.pointerType === 'mouse' && (e.buttons & 1) === 0) {
      finishDrag(e, true);
      return;
    }
    const dy = e.clientY - st.startY;
    if (!st.moved && Math.abs(dy) < 4) return;
    st.moved = true;
    if (!st.captured) {
      try {
        e.currentTarget.setPointerCapture(e.pointerId);
        st.captured = true;
      } catch {
        // synthetic events in tests may not support pointer capture
      }
    }
    interactingRef.current = true;
    setDragging(true);
    setSpinning(true);
    const rawNext = st.startIdx + dy / DRAG_PX_PER_TURN;
    const damped = clampDampedVirtualIndex(rawNext, n);
    virtualIndexRef.current = damped;
    setVirtualIndex(damped);
    if (rawNext < 0) setEdgeBump('start');
    else if (rawNext > n - 1) setEdgeBump('end');
    else setEdgeBump(null);
  };

  const finishDrag = (e: ReactPointerEvent<HTMLDivElement>, cancelled = false) => {
    const st = dragRef.current;
    if (!st || st.pointerId !== e.pointerId) return;
    dragRef.current = null;
    if (st.captured) {
      try {
        if (e.currentTarget.hasPointerCapture?.(e.pointerId)) {
          e.currentTarget.releasePointerCapture(e.pointerId);
        }
      } catch {
        // ignore
      }
    }
    const wasDrag = st.moved;
    setDragging(false);
    setEdgeBump(null);
    if (wasDrag) {
      suppressNextClickRef.current = true;
      if (suppressClickTimerRef.current !== undefined) window.clearTimeout(suppressClickTimerRef.current);
      suppressClickTimerRef.current = window.setTimeout(() => {
        suppressClickTimerRef.current = undefined;
        suppressNextClickRef.current = false;
      }, 0);
      const snapped = Math.max(0, Math.min(n - 1, Math.round(virtualIndexRef.current)));
      interactingRef.current = false;
      if (!cancelled) {
        jumpToIndex(snapped);
      } else {
        setVirtualIndex(snapped);
        virtualIndexRef.current = snapped;
      }
      if (lingerTimerRef.current !== undefined) window.clearTimeout(lingerTimerRef.current);
      lingerTimerRef.current = window.setTimeout(() => {
        lingerTimerRef.current = undefined;
        setSpinning(false);
      }, READOUT_LINGER_MS);
    }
  };

  const pendingApprovalAttemptIds = useMemo(() => {
    const set = new Set<string>();
    for (const ap of tl.approvals) {
      if (ap.state === 'pending' && ap.attemptId) set.add(ap.attemptId);
    }
    return set;
  }, [tl.approvals]);

  if (n < 2) return null;

  const startIdx = n <= VISIBLE_HALF_SPAN * 2 + 1 ? 0 : Math.max(0, Math.floor(virtualIndex) - VISIBLE_HALF_SPAN);
  const endIdx = n <= VISIBLE_HALF_SPAN * 2 + 1 ? n - 1 : Math.min(n - 1, Math.ceil(virtualIndex) + VISIBLE_HALF_SPAN);

  const focalIdx = Math.max(0, Math.min(n - 1, Math.round(virtualIndex)));
  const readoutIdx = hoveredIdx !== null ? hoveredIdx : focalIdx;
  const readoutAttempt = attempts[readoutIdx];
  const showReadout = Boolean(readoutAttempt && (ringHovered || hoveredIdx !== null || spinning || dragging));

  const topTipX = BASE_X + Math.cos(-MAX_ANGLE) * ARC_BOW_X;
  const topTipY = CENTER_Y + Math.sin(-MAX_ANGLE) * RADIUS_Y;
  const botTipX = BASE_X + Math.cos(MAX_ANGLE) * ARC_BOW_X;
  const botTipY = CENTER_Y + Math.sin(MAX_ANGLE) * RADIUS_Y;
  const ctrlX = BASE_X + ARC_BOW_X * 1.38;
  const arcPath = `M ${topTipX.toFixed(2)} ${topTipY.toFixed(2)} Q ${ctrlX.toFixed(2)} ${CENTER_Y.toFixed(2)} ${botTipX.toFixed(2)} ${botTipY.toFixed(2)}`;

  const visibleIndices: number[] = [];
  for (let i = startIdx; i <= endIdx; i++) visibleIndices.push(i);

  return (
    <div
      className="minimap orbital-minimap no-mobile"
      aria-label="轮次拨轮"
      data-boundary="damped_arc"
      data-turn-count={n}
      data-focal-index={focalIdx}
      data-edge-bump={edgeBump ?? undefined}
    >
      <div
        ref={ringRef}
        className={`orbital-ring${dragging ? ' is-dragging' : ''}${spinning ? ' is-spinning' : ''}${edgeBump ? ` is-bump-${edgeBump}` : ''}`}
        onPointerEnter={() => setRingHovered(true)}
        onPointerLeave={() => {
          if (dragRef.current && !dragRef.current.captured) {
            dragRef.current = null;
          }
          setRingHovered(false);
          setHoveredIdx(null);
        }}
        onPointerDown={handlePointerDown}
        onPointerMove={handlePointerMove}
        onPointerUp={(e) => finishDrag(e, false)}
        onPointerCancel={(e) => finishDrag(e, true)}
      >
        <svg
          className="orbital-arc"
          width={RING_WIDTH}
          height={RING_HEIGHT}
          viewBox={`0 0 ${RING_WIDTH} ${RING_HEIGHT}`}
          fill="none"
          aria-hidden="true"
        >
          <defs>
            <linearGradient id={gradId} x1="0" y1="0" x2="0" y2="1">
              <stop offset="0%" stopColor="currentColor" stopOpacity="0" />
              <stop offset="20%" stopColor="currentColor" stopOpacity="0.45" />
              <stop offset="50%" stopColor="currentColor" stopOpacity="0.85" />
              <stop offset="80%" stopColor="currentColor" stopOpacity="0.45" />
              <stop offset="100%" stopColor="currentColor" stopOpacity="0" />
            </linearGradient>
          </defs>
          <path d={arcPath} stroke={`url(#${gradId})`} strokeWidth="1.35" strokeLinecap="round" />
          <line
            x1={BASE_X + ARC_BOW_X + 6}
            y1={CENTER_Y}
            x2={BASE_X + ARC_BOW_X + 11}
            y2={CENTER_Y}
            stroke="currentColor"
            strokeOpacity="0.5"
            strokeWidth="1.35"
            strokeLinecap="round"
          />
        </svg>

        {visibleIndices.map((i) => {
          const a = attempts[i];
          const proj = projectOrbitalNode(i, virtualIndex);
          const pendingAp = pendingApprovalAttemptIds.has(a.attemptId);
          const warn = a.state === 'needs_verification' || a.state === 'failed' || a.state === 'expired';
          const id = `turn-${a.attemptId}`;
          const groupId = patrolGroupByAttemptId?.get(a.attemptId);
          const isCurrent = cur === id || (Boolean(groupId) && cur === groupId) || (!cur && i === n - 1);
          const isFocal = i === focalIdx;
          const cls = [
            'tick',
            'orbital-node',
            isCurrent ? 'cur' : '',
            isFocal ? 'is-focal' : '',
            pendingAp ? 'ap' : warn ? 'warn' : '',
          ]
            .filter(Boolean)
            .join(' ');
          return (
            <button
              type="button"
              key={a.attemptId}
              className={cls}
              data-turn-index={i}
              data-minimap-attempt-id={a.attemptId}
              style={{
                left: `${proj.x.toFixed(2)}px`,
                top: `${proj.y.toFixed(2)}px`,
                opacity: proj.opacity.toFixed(3),
                transform: `translate(-50%, -50%) scale(${proj.scale.toFixed(3)})`,
              }}
              title={`第 ${a.attemptNo} 轮`}
              aria-label={`第 ${a.attemptNo} 轮`}
              tabIndex={-1}
              onPointerEnter={() => setHoveredIdx(i)}
              onPointerLeave={() => setHoveredIdx((prev) => (prev === i ? null : prev))}
              onClick={(e) => {
                e.stopPropagation();
                if (suppressNextClickRef.current) {
                  suppressNextClickRef.current = false;
                  return;
                }
                jumpToIndex(i);
              }}
            />
          );
        })}

        {showReadout && readoutAttempt && (
          <div className="orbital-readout mono" role="status" aria-live="off">
            <span>#{readoutAttempt.attemptNo}</span>
            {readoutAttempt.startedAt > 0 && (
              <>
                <span className="orbital-readout-sep" aria-hidden="true">·</span>
                <span>{hhmm(readoutAttempt.startedAt)}</span>
              </>
            )}
          </div>
        )}
      </div>
    </div>
  );
}
