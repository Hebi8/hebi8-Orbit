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
  const { text, meta } = formatRolloverLabel(item);
  const fullLabel = meta ? `${text} · ${meta}` : text;
  const isPending = item.status === 'sealing' || item.status === 'switching';
  return (
    <div
      className={`rollover-divider is-${item.status}`}
      role="separator"
      aria-label={fullLabel}
      data-rollover-run-id={item.runId}
      data-rollover-status={item.status}
    >
      <span className="rollover-line" aria-hidden="true" />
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
      <span className="rollover-line" aria-hidden="true" />
    </div>
  );
}
