import type { CSSProperties } from 'react';
import { Copy } from 'lucide-react';
import type { CreateTaskSourceInput } from '../generated/protocol';
import { copyTextToClipboard } from '../lib/clipboard';
import { useImeGuard } from '../lib/ime';
import { sourceKinds, sourcePlaceholder, validTaskSource, type WritableSourceKind } from '../lib/taskSources';
import { toast } from '../store/useWorkbenchStore';
import { ChoiceMenu } from './ChoiceMenu';

export function SourceKindMenu({ kind, onChange }: { kind: WritableSourceKind; onChange: (kind: WritableSourceKind) => void }) {
  return <ChoiceMenu label="来源类型" value={kind} options={sourceKinds} onChange={onChange} />;
}

export function SourceCopy({ source }: { source: CreateTaskSourceInput }) {
  return (
    <button
      type="button"
      className="ib"
      title="复制完整引用"
      aria-label={'复制完整引用 ' + source.label}
      onClick={async () => {
        if (await copyTextToClipboard(source.uriOrRef)) toast('已复制引用');
        else toast('无法复制引用', 'err');
      }}
    >
      <Copy size={11.5} strokeWidth={1.6} />
    </button>
  );
}

/** Shared IME-safe reference source editor used by both NewThreadPage and RightCard. */
export function TaskSourceForm({
  kind,
  onKindChange,
  uri,
  onUriChange,
  label,
  onLabelChange,
  onSubmit,
  onCancel,
  submitLabel = '添加',
  disabled = false,
  header,
  labelFirst = false,
  className,
  style,
  actionsClassName,
}: {
  kind: WritableSourceKind;
  onKindChange: (kind: WritableSourceKind) => void;
  uri: string;
  onUriChange: (value: string) => void;
  label: string;
  onLabelChange: (value: string) => void;
  onSubmit: () => void;
  onCancel: () => void;
  submitLabel?: string;
  disabled?: boolean;
  header?: string;
  labelFirst?: boolean;
  className?: string;
  style?: CSSProperties;
  actionsClassName?: string;
}) {
  const ime = useImeGuard();
  const canSubmit = !disabled && validTaskSource(kind, uri);

  const handleKeyDown = (e: React.KeyboardEvent<HTMLInputElement>) => {
    const blocked = ime.isImeEnter(e);
    if (e.key === 'Enter' && blocked) {
      e.preventDefault();
    }
  };

  const uriInput = (
    <input
      className="field"
      aria-label="来源引用"
      placeholder={sourcePlaceholder(kind)}
      value={uri}
      onChange={(e) => onUriChange(e.target.value)}
      {...ime.compositionProps}
      onKeyDown={handleKeyDown}
      autoFocus
    />
  );

  const labelInput = (
    <input
      className="field"
      placeholder="标题（可选）"
      value={label}
      onChange={(e) => onLabelChange(e.target.value)}
      {...ime.compositionProps}
      onKeyDown={handleKeyDown}
    />
  );

  return (
    <form
      className={className}
      style={style}
      onSubmit={(e) => {
        e.preventDefault();
        if (canSubmit) onSubmit();
      }}
    >
      {header && <div className="nt-pop-hd">{header}</div>}
      <SourceKindMenu kind={kind} onChange={onKindChange} />
      {labelFirst ? (
        <>
          {labelInput}
          {uriInput}
        </>
      ) : (
        <>
          {uriInput}
          {labelInput}
        </>
      )}
      <div className={actionsClassName} style={actionsClassName ? undefined : { display: 'flex', justifyContent: 'flex-end', gap: 6 }}>
        <button type="button" className="btn ghost sm" onClick={onCancel}>
          取消
        </button>
        <button type="submit" className="btn pri sm" disabled={!canSubmit}>
          {submitLabel}
        </button>
      </div>
    </form>
  );
}
