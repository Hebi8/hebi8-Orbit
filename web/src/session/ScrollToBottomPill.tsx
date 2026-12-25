import { ArrowDown } from 'lucide-react';

export function ScrollToBottomPill({
  visible,
  hasNewReplies,
  onClick,
}: {
  visible: boolean;
  hasNewReplies: boolean;
  onClick: () => void;
}) {
  if (!visible) return null;
  const label = hasNewReplies ? '有新回复 · 回到最新' : '回到底部';
  return (
    <div className="stage-jump-anchor" aria-live="polite">
      <button
        type="button"
        className={`stage-jump-pill ${hasNewReplies ? 'has-new' : ''}`}
        onClick={onClick}
        aria-label={label}
      >
        <ArrowDown size={12.5} strokeWidth={1.9} aria-hidden="true" />
        <span>{label}</span>
      </button>
    </div>
  );
}
