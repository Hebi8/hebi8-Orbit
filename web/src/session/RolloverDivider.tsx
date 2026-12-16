import { useState } from 'react';
import { clampNodeTags } from './milestonePreset';
import {
  dedupeSessionRolloverEvents,
  formatRolloverLabel,
  formatRolloverTokens,
  isSilentSessionRollover,
  parseSessionRolloverEvent,
  resolveSessionRolloverDividers,
  type RolloverDividerItem,
} from './rolloverHelpers';

export {
  dedupeSessionRolloverEvents,
  formatRolloverLabel,
  formatRolloverTokens,
  isSilentSessionRollover,
  parseSessionRolloverEvent,
  resolveSessionRolloverDividers,
  type RolloverDividerItem,
};

export function RolloverDivider({ item }: { item: RolloverDividerItem }) {
  const [open, setOpen] = useState(false);
  const { text, meta } = formatRolloverLabel(item);
  const fullLabel = meta ? `${text} · ${meta}` : text;
  const isPending = item.status === 'sealing' || item.status === 'switching';
  const tags = clampNodeTags(item.tags);
  const hasDetails = item.status === 'done' && Boolean(item.title || item.summary || tags.length > 0);

  return (
    <div className="rollover-divider-wrap" data-rollover-run-id={item.runId} data-rollover-status={item.status}>
      <div
        className={`rollover-divider is-${item.status}`}
        role="separator"
        aria-label={fullLabel}
      >
        <span className="rollover-line" aria-hidden="true" />
        {hasDetails ? (
          <button
            type="button"
            className="rollover-label is-clickable"
            aria-expanded={open}
            title={item.title ? `${item.title} · 点击查看换代摘要` : fullLabel}
            onClick={() => setOpen((v) => !v)}
          >
            <span>{text}</span>
            {item.title && (
              <>
                <span className="rollover-sep" aria-hidden="true">·</span>
                <span className="rollover-title ell">{item.title}</span>
              </>
            )}
            {meta && (
              <>
                <span className="rollover-sep" aria-hidden="true">·</span>
                <span className="rollover-meta mono">{meta}</span>
              </>
            )}
          </button>
        ) : (
          <span className="rollover-label" title={item.reason || fullLabel}>
            {isPending && <span className="spin rollover-spin" aria-hidden="true" />}
            <span>{text}</span>
            {meta && (
              <>
                <span className="rollover-sep" aria-hidden="true">·</span>
                <span className="rollover-meta mono">{meta}</span>
              </>
            )}
          </span>
        )}
        <span className="rollover-line" aria-hidden="true" />
      </div>
      {hasDetails && open && (
        <div className="rollover-detail" role="region" aria-label={`第 ${item.generation} 代节点摘要`}>
          {item.title && <div className="rollover-detail-title">{item.title}</div>}
          {tags.length > 0 && (
            <div className="h8-tags">
              {tags.map((tg) => (
                <span className="h8-tag" key={tg}>#{tg}</span>
              ))}
            </div>
          )}
          {item.summary && <div className="rollover-detail-summary">{item.summary}</div>}
        </div>
      )}
    </div>
  );
}
