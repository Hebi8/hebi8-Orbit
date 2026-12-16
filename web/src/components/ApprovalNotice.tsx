import { useMutation, useQueryClient } from '@tanstack/react-query';
import type { ApprovalView } from '../generated/protocol';
import { api, errMsg } from '../lib/api';
import { patchApproval, previewApproval } from '../lib/approvalCache';
import { approvalPreview } from '../lib/format';
import { useResting, toast } from '../store/useWorkbenchStore';

function isAllowKind(kind: string, label: string): boolean {
  const s = `${kind} ${label}`.toLowerCase();
  return /(allow|approve|accept|yes|批准|允许)/.test(s) && !/(reject|deny|拒绝)/.test(s);
}

export function useDecideApproval() {
  const qc = useQueryClient();
  return useMutation({
    mutationFn: (v: { approval: ApprovalView; optionId: string }) =>
      api.decideApproval(v.approval.approvalId, {
        optionId: v.optionId,
        expectedAttemptId: v.approval.attemptId,
        expectedPayloadSha256: v.approval.payloadSha256,
      }),
    onMutate: (v) => previewApproval(qc, v.approval, v.optionId),
    onSuccess: (res, v) => {
      patchApproval(qc, v.approval.taskId, v.approval.approvalId, (a) => a.state === 'decided' ? res.approval : a);
      const opt = v.approval.options.find((o) => o.id === v.optionId);
      toast(`已提交：${opt?.label ?? v.optionId}`);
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
export function ApprovalButtons({ approval, big }: { approval: ApprovalView; big?: boolean }) {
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
            onClick={() => decide.mutate({ approval, optionId: o.id })}
          >
            {o.label}
          </button>
        );
      })}
    </>
  );
}

/** Left-2px-rule approval notice used inline in the Session timeline. */
export function ApprovalNotice({ approval }: { approval: ApprovalView }) {
  if (approval.state !== 'pending') return null;
  const cmd = approvalPreview(approval.payload);
  return (
    <div className="nt ap">
      <div className="nt-h">
        <span className="lbl">需确认</span>
        <span className="ell">{approval.actionName}</span>
        {approval.targetEnv && <span className="where mono">{approval.targetEnv}</span>}
      </div>
      {cmd && <code className="nt-cmd mono">{cmd}</code>}
      <div className="nt-a">
        <ApprovalButtons approval={approval} />
      </div>
    </div>
  );
}
