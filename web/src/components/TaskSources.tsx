import { Copy } from 'lucide-react';
import type { CreateTaskSourceInput } from '../generated/protocol';
import { copyTextToClipboard } from '../lib/clipboard';
import { sourceKinds, type WritableSourceKind } from '../lib/taskSources';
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
