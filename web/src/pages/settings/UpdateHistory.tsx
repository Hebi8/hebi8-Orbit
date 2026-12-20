import { useState } from 'react';
import { Check, CircleAlert } from 'lucide-react';
import { StatusMark } from '../../components/StatusMark';
import type { FleetUpdateJobStatus, FleetUpdateStatusResponse } from '../../generated/protocol';
import { formatUpdateStateLabel, formatVersionTag, isUpdateStateActive } from './settingsHelpers';

const labels = { all: '全网更新', failed: '失败节点重试', machine: '节点更新', hub: '主控 Hub 更新' };

export function UpdateHistory({ fleet, canRetry, retry }: {
  fleet: FleetUpdateStatusResponse;
  canRetry: boolean;
  retry: (jobId: string) => void;
}) {
  const [armed, setArmed] = useState('');
  const job = fleet.fleetJob;
  if (!job) return null;
  const active = isUpdateStateActive(job.state);
  const errors = job.state === 'failed' || job.state === 'partial';
  const describe = (item: FleetUpdateJobStatus) => (
    <span className="upd-job-title">
      {labels[item.target]} <span className="mono">{formatVersionTag(item.version)}</span>
      {' · '}{formatUpdateStateLabel(item.state)}
    </span>
  );
  const failures = (item: FleetUpdateJobStatus) => (
    Object.entries(item.failures ?? {}).map(([id, detail]) => {
      const node = fleet.nodes.find((n) => n.machineId === id);
      return <div key={id} className="upd-job-detail">
        {node?.displayName || id} · {detail}
        {item === job && node?.online && (node.state === 'up_to_date' || node.state === 'succeeded') &&
          job.version === fleet.latest?.tag && !node.updateAvailable && ' · 当前已恢复'}
      </div>;
    })
  );
  return (
    <div className={`upd-job-strip ${active ? 'is-active' : errors ? 'is-fail' : 'is-ok'}`}>
      <div className="upd-job-left" role="status">
        {active ? <StatusMark mark="running" /> : errors ?
          <CircleAlert size={13} className="bad-t" /> : <Check size={13} className="ok-t" />}
        {describe(job)}
        {active && job.target === 'all' && <span className="faint">非主控节点分别更新，主控最后重启</span>}
        {canRetry && <button className="btn ghost sm" type="button" onClick={() => {
          if (armed !== job.id) setArmed(job.id);
          else { setArmed(''); retry(job.id); }
        }}>{armed === job.id ? '确认重试' : '仅重试失败节点'}</button>}
        {canRetry && armed === job.id && <button className="btn ghost sm" type="button"
          onClick={() => setArmed('')}>取消</button>}
      </div>
      {job.detail && <div className="upd-job-detail">{job.detail}</div>}
      {failures(job)}
      {!!fleet.history?.length && <details className="upd-history">
        <summary>之前的更新 · {fleet.history.length}</summary>
        {fleet.history.map((item) => <div key={item.id}>
          <time>{new Date(item.startedAt).toLocaleString('zh-CN')}</time> · {describe(item)}
          {item.detail && <div className="upd-job-detail">{item.detail}</div>}
          {failures(item)}
        </div>)}
      </details>}
    </div>
  );
}
