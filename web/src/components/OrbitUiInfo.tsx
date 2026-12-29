import { Fragment, useCallback, useEffect, useId, useMemo, useRef, useState, type ReactNode } from 'react';
import { createPortal } from 'react-dom';
import { useAnchoredPopover } from '../lib/popover';

const HOVER_CLOSE_DELAY_MS = 140;

let activeInfoCloser: (() => void) | null = null;

function claimActiveInfo(closer: () => void) {
  if (activeInfoCloser && activeInfoCloser !== closer) {
    const prev = activeInfoCloser;
    activeInfoCloser = closer;
    prev();
    return;
  }
  activeInfoCloser = closer;
}

function releaseActiveInfo(closer: () => void) {
  if (activeInfoCloser === closer) {
    activeInfoCloser = null;
  }
}

function findClosingMarker(line: string, from: number, marker: string): number {
  let i = from;
  const n = line.length;
  while (i < n) {
    if (line[i] === '`') {
      const codeClose = line.indexOf('`', i + 1);
      if (codeClose > i + 1) {
        i = codeClose + 1;
        continue;
      }
    }
    if (line.startsWith(marker, i)) {
      return i;
    }
    i += 1;
  }
  return -1;
}

function tokenizeInfoInline(line: string, keyPrefix: string, depth = 0): ReactNode[] {
  const nodes: ReactNode[] = [];
  let textBuf = '';
  let i = 0;
  let tokenIdx = 0;
  const n = line.length;

  const flushText = () => {
    if (textBuf) {
      nodes.push(textBuf);
      textBuf = '';
    }
  };

  while (i < n) {
    if (line[i] === '`') {
      const close = line.indexOf('`', i + 1);
      if (close > i + 1) {
        flushText();
        nodes.push(
          <code key={`${keyPrefix}-c${tokenIdx++}`} className="orbit-ui-info-code">
            {line.slice(i + 1, close)}
          </code>,
        );
        i = close + 1;
        continue;
      }
    }

    if (depth < 2 && line[i] === '~' && line[i + 1] === '~') {
      const close = findClosingMarker(line, i + 2, '~~');
      if (close > i + 2) {
        flushText();
        const inner = line.slice(i + 2, close);
        const curIdx = tokenIdx++;
        nodes.push(
          <del key={`${keyPrefix}-d${curIdx}`} className="orbit-ui-info-del">
            {tokenizeInfoInline(inner, `${keyPrefix}-d${curIdx}`, depth + 1)}
          </del>,
        );
        i = close + 2;
        continue;
      }
    }

    if (depth < 2 && line[i] === '*' && line[i + 1] === '*') {
      const close = findClosingMarker(line, i + 2, '**');
      if (close > i + 2) {
        flushText();
        const inner = line.slice(i + 2, close);
        const curIdx = tokenIdx++;
        nodes.push(
          <strong key={`${keyPrefix}-b${curIdx}`} className="orbit-ui-info-strong">
            {tokenizeInfoInline(inner, `${keyPrefix}-b${curIdx}`, depth + 1)}
          </strong>,
        );
        i = close + 2;
        continue;
      }
    }

    textBuf += line[i];
    i += 1;
  }

  flushText();
  return nodes;
}

/**
 * Pure React node tokenizer for `orbit-ui` `info` details (zero `dangerouslySetInnerHTML`).
 * Renders `\n` line breaks, `` `code` ``, `~~strikethrough~~`, and `**bold**`; all other text is literal.
 */
export function renderOrbitUiInfoRichText(text: string): ReactNode {
  const lines = text.replace(/\r\n?/g, '\n').split('\n');
  if (lines.length === 1) {
    return tokenizeInfoInline(lines[0], 'l0');
  }
  return lines.map((line, idx) => (
    <Fragment key={`l${idx}`}>
      {idx > 0 && <br />}
      {tokenizeInfoInline(line, `l${idx}`)}
    </Fragment>
  ));
}

/**
 * Low-stimulus Lunar Umbra info trigger (`?`) opening a viewport-clamped popover
 * on hover (with hover-bridge), keyboard focus, or click/tap.
 * Must always render as a sibling (never nested inside another `<button>`).
 */
export function OrbitUiInfo({
  info,
  label,
  className,
}: {
  info: string;
  label?: string;
  className?: string;
}) {
  const [hoverOpen, setHoverOpen] = useState(false);
  const [focusOpen, setFocusOpen] = useState(false);
  const [pinned, setPinned] = useState(false);
  const closeTimerRef = useRef<number | null>(null);
  const btnRef = useRef<HTMLButtonElement | null>(null);
  const popRef = useRef<HTMLDivElement | null>(null);
  const popId = useId();

  const clearCloseTimer = useCallback(() => {
    if (closeTimerRef.current !== null) {
      window.clearTimeout(closeTimerRef.current);
      closeTimerRef.current = null;
    }
  }, []);

  const scheduleHoverClose = useCallback(() => {
    clearCloseTimer();
    closeTimerRef.current = window.setTimeout(() => {
      closeTimerRef.current = null;
      setHoverOpen(false);
    }, HOVER_CLOSE_DELAY_MS);
  }, [clearCloseTimer]);

  const closeAll = useCallback(() => {
    clearCloseTimer();
    setPinned(false);
    setHoverOpen(false);
    setFocusOpen(false);
  }, [clearCloseTimer]);

  const open = pinned || hoverOpen || focusOpen;

  useEffect(() => {
    if (!open) releaseActiveInfo(closeAll);
  }, [open, closeAll]);

  useEffect(() => {
    return () => {
      clearCloseTimer();
      releaseActiveInfo(closeAll);
    };
  }, [clearCloseTimer, closeAll]);

  const popStyle = useAnchoredPopover({
    open,
    anchorRef: btnRef,
    popRef,
    width: 272,
    align: 'left',
    placement: 'up',
    gap: 6,
    minSpaceUp: 110,
    onClose: closeAll,
  });

  const rendered = useMemo(() => renderOrbitUiInfoRichText(info), [info]);
  const ariaLabel = label ? `查看「${label}」详情` : '查看详情';

  return (
    <>
      <button
        ref={btnRef}
        type="button"
        className={`orbit-ui-info-btn ${open ? 'is-open' : ''} ${className ?? ''}`.trim()}
        aria-label={ariaLabel}
        aria-expanded={open}
        aria-controls={open ? popId : undefined}
        aria-describedby={open ? popId : undefined}
        data-orbit-ui-info-trigger="true"
        onMouseDown={(e) => {
          e.stopPropagation();
        }}
        onClick={(e) => {
          e.stopPropagation();
          e.preventDefault();
          clearCloseTimer();
          if (pinned) {
            releaseActiveInfo(closeAll);
            closeAll();
          } else {
            window.dispatchEvent(new Event('orbit:dismiss-popovers'));
            claimActiveInfo(closeAll);
            setPinned(true);
          }
        }}
        onMouseEnter={() => {
          clearCloseTimer();
          claimActiveInfo(closeAll);
          setHoverOpen(true);
        }}
        onMouseLeave={scheduleHoverClose}
        onFocus={() => {
          claimActiveInfo(closeAll);
          setFocusOpen(true);
        }}
        onBlur={(e) => {
          const next = e.relatedTarget as Node | null;
          if (next && popRef.current?.contains(next)) return;
          setFocusOpen(false);
        }}
      >
        <span aria-hidden="true">?</span>
      </button>
      {open &&
        popStyle &&
        typeof document !== 'undefined' &&
        createPortal(
          <div
            ref={popRef}
            id={popId}
            role="tooltip"
            className="orbit-ui-info-pop"
            data-orbit-ui-info-popover="true"
            style={popStyle}
            onMouseDown={(e) => e.stopPropagation()}
            onClick={(e) => e.stopPropagation()}
            onMouseEnter={() => {
              clearCloseTimer();
              claimActiveInfo(closeAll);
              setHoverOpen(true);
            }}
            onMouseLeave={scheduleHoverClose}
          >
            <div className="orbit-ui-info-body">{rendered}</div>
          </div>,
          document.body,
        )}
    </>
  );
}
