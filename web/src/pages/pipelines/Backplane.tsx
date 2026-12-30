import { paths } from '../../lib/router';
import { CopyValue, Section, Timestamp, matches, usePipeline } from './shared';
import { Unavailable, type ProjectionProps } from './projection';
import { Mailboxes } from './Mailboxes';

const countLabels = { pending: '等待投递', leased: '投递中', failed: '投递失败', armed: '等待条件' };

type Props = ProjectionProps & { openRuns: (state: string) => void };

function Pulse({ sample, filter, openRuns }: Props) {
  const { boot } = usePipeline();
  const { busStatus: status, counts, runnerSpools } = sample;
  const nodes = runnerSpools.map((row) => {
    const m = boot.machines.find((machine) => machine.machineId === row.machineId);
    return { row, name: m?.displayAlias || m?.displayName || row.machineId };
  }).filter(({ name, row }) => matches(filter, name, row.machineId));
  return <Section title="总线与执行节点" actions={<span className="pipe-note">采样 <Timestamp ms={sample.sampledAt} /></span>}>
    <div className="pipe-pulse">
      <strong className="mono">h8o-busd</strong>
      <span>{status.enabled ? '已启用' : '未启用'}</span>
      <span>{status.healthy ? '健康' : status.enabled ? '暂不可达' : '—'}</span>
      <span>{status.managed ? '托管' : '外接'}</span>
      <span className="mono">{status.mode ?? '—'}</span>
      <span className="mono">PID {status.pid ?? '—'}</span>
      {status.instanceId && <CopyValue label="复制实例 ID" value={status.instanceId} />}
      {status.fenced === true && <span>只读围栏</span>}
      {status.enabled && status.healthy && status.fenced == null && <span>围栏状态未知</span>}
      {status.error && <span>{status.error}</span>}
    </div>
    <div className="pipe-counts">
      {(['pending', 'leased', 'failed', 'armed'] as const).map((id) =>
        <button type="button" className="mono" key={id}
          onClick={() => openRuns(countLabels[id])}>
          {countLabels[id]} <strong>{counts[id] ?? (status.enabled ? '未知' : '未启用')}</strong>
        </button>)}
    </div>
    <Unavailable sample={sample} part="rss" />
    <h3>Runner 同步</h3>
    {nodes.map(({ row, name }) => (
        <a key={row.machineId} className="pipe-spool" href={paths.settings(row.machineId)}>
          <span className="ell">{name}</span>
          <span>Outbox <span className="mono">{row.outboxPending ?? '未上报'}</span></span>
          <span>总线待补传 <span className="mono">{status.enabled ? row.busSpoolPending ?? '未上报' : '未启用'}</span></span>
          <span>{!row.connected && <>离线 · <Timestamp ms={row.sampledAt} empty="未采样" /></>}</span>
          {row.uncertainApprovalCount > 0 && <span className="pipe-uncertain">审批结果未知，需核对 · {row.uncertainApprovalCount}</span>}
        </a>
    ))}
    {!nodes.length && <p className="pipe-note">暂无匹配的节点</p>}
  </Section>;
}

export function Backplane(props: Props) {
  return <>
    <Pulse {...props} />
    <Mailboxes {...props} />
  </>;
}
