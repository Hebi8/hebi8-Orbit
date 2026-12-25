import { useMutation, useQueryClient } from '@tanstack/react-query';
import type { ApprovalView, ElicitationDecision } from '../generated/protocol';
import { api, errMsg } from '../lib/api';
import {
  applyAuthoritativeApproval,
  isApprovalAwaitingOutcome,
  isApprovalTerminal,
  prepareApprovalSubmit,
} from '../lib/approvalCache';
import { STAGE2_LABELS } from '../lib/commandReceipts';
import { approvalPreview } from '../lib/format';
import { useResting, toast } from '../store/useWorkbenchStore';

function isAllowKind(kind: string, label: string): boolean {
  const s = `${kind} ${label}`.toLowerCase();
  return /(allow|approve|accept|yes|批准|允许)/.test(s) && !/(reject|deny|拒绝)/.test(s);
}

export function useDecideApproval() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (v: { approval: ApprovalView; optionId: string; elicitation?: ElicitationDecision }) =>
      api.decideApproval(v.approval.approvalId, {
        optionId: v.optionId,
        expectedAttemptId: v.approval.attemptId,
        expectedPayloadSha256: v.approval.payloadSha256,
        elicitation: v.elicitation,
      }),
    onMutate: (v) => prepareApprovalSubmit(qc, v.approval),
    onSuccess: (res, v) => {
      const merged = applyAuthoritativeApproval(qc, res.approval);
      const opt = v.approval.options.find((o) => o.id === v.optionId);
      const label = opt?.label ?? v.optionId;
      // Inspect the post-merge state so a late HTTP response never toasts "等待送达"
      // if WS has already moved the approval to consumed_* / expired.
      if (isApprovalTerminal(merged.state)) {
        if (merged.state === 'expired') {
          toast(`审批已过期：${label}`);
        } else {
          toast(`已生效：${label}`);
        }
      } else if (merged.state === 'uncertain') {
        toast(`${STAGE2_LABELS.approvalUncertain}`);
      } else {
        toast(`${STAGE2_LABELS.approvalPendingDelivery}`);
      }
      void qc.invalidateQueries({ queryKey: ['approvals'] });
      void qc.invalidateQueries({ queryKey: ['task-timeline', v.approval.taskId] });
      void qc.invalidateQueries({ queryKey: ['task-children'] });
      void qc.invalidateQueries({ queryKey: ['project-tasks', v.approval.projectId] });
      void qc.invalidateQueries({ queryKey: ['all-tasks'] });
      void qc.invalidateQueries({ queryKey: ['bootstrap'] });
    },
    onError: (err, _v, rollback) => {
      rollback?.();
      toast(errMsg(err), 'err');
    },
  });
}

/** The approval option buttons, honoring the human-only decide contract (expected attempt + payload sha). */
export function ApprovalButtons({
  approval,
  big,
  onPendingChange,
}: {
  approval: ApprovalView;
  big?: boolean;
  onPendingChange?: (pending: boolean) => void;
}) {
  const resting = useResting();
  const decide = useDecideApproval();
  const opts = approval.options.length
    ? approval.options
    : [
        { id: 'allow', label: '允许一次', kind: 'allow_once' },
        { id: 'reject', label: '拒绝', kind: 'reject_once' },
      ];
  return (
    <>
      {opts.map((o) => {
        const allow = isAllowKind(o.kind, o.label);
        return (
          <button
            key={o.id}
            type="button"
            className={`btn ${allow ? 'pri' : ''} ${big ? 'big' : ''}`}
            disabled={resting || decide.isPending}
            onClick={() => {
              onPendingChange?.(true);
              decide.mutate(
                { approval, optionId: o.id },
                { onSettled: () => onPendingChange?.(false) },
              );
            }}
          >
            {decide.isPending ? STAGE2_LABELS.approvalSubmitting : o.label}
          </button>
        );
      })}
    </>
  );
}

/** Left-2px-rule approval notice used inline in the Session timeline. */
export function ApprovalNotice({ approval }: { approval: ApprovalView }) {
  if (isApprovalTerminal(approval.state)) return null;
  const awaitingOutcome = isApprovalAwaitingOutcome(approval.state);
  const cmd = approvalPreview(approval.payload);
  const stage2Text =
    approval.state === 'uncertain'
      ? STAGE2_LABELS.approvalUncertain
      : STAGE2_LABELS.approvalPendingDelivery;

  return (
    <div className={`nt ap ${awaitingOutcome ? 'is-pending-delivery' : ''}`}>
      <div className="nt-h">
        <span className="lbl">{approval.state === 'uncertain' ? '待核验' : awaitingOutcome ? '处理中' : '需确认'}</span>
        <span className="ell">{approval.actionName}</span>
        {approval.targetEnv && <span className="where mono">{approval.targetEnv}</span>}
      </div>
      {cmd && <code className="nt-cmd mono">{cmd}</code>}
      {approval.state === 'pending' ? (
        <div className="nt-a">
          <ApprovalButtons approval={approval} />
        </div>
      ) : (
        <div className="receipt-stage2" role="status">
          {stage2Text}
        </div>
      )}
    </div>
  );
}
