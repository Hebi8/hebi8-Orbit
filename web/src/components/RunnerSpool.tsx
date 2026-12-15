import type { MachineView } from '../generated/protocol';

export function RunnerSpool({ machine }: { machine: MachineView }) {
  if (machine.transportMode === 'ssh_outbound') return null;
  const spool = machine.spool;
  const items: string[] = [];
  if (spool?.outboxPending == null && spool?.busSpoolPending == null) {
    items.push('队列未上报');
  } else {
    if (spool.outboxPending == null) items.push('Outbox 未上报');
    else if (spool.outboxPending > 0) items.push(`Outbox 待确认 ${spool.outboxPending}`);
    if (spool.busSpoolPending == null) items.push('总线未上报');
    else if (spool.busSpoolPending > 0) items.push(`总线待补传 ${spool.busSpoolPending}`);
  }
  if (spool && !spool.connected && spool.sampledAt != null) {
    const when = new Date(spool.sampledAt).toLocaleString('zh-CN', {
      month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit', hour12: false,
    });
    items.push('最后采样 ' + when);
  }
  if (spool && spool.uncertainApprovalCount > 0) {
    items.push('审批结果未知，需核对' + (spool.uncertainApprovalCount > 1 ? `（${spool.uncertainApprovalCount}）` : ''));
  }
  return items.length ? <div className="runner-spool">{items.join(' · ')}</div> : null;
}
