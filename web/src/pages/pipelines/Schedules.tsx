import { useState } from 'react';
import { type UseQueryResult } from '@tanstack/react-query';
import { ChoiceMenu } from '../../components/ChoiceMenu';
import { api, errMsg } from '../../lib/api';
import type { Schedule, ScheduleInput } from '../../lib/bus';
import { toast } from '../../store/useWorkbenchStore';
import { AddButton, Confirm, CopyValue, Disclosure, Editor, ErrorLine, Field, QueryNote, Section,
  SpawnInfo, Timestamp, matches, priorities, useAction, usePipeline } from './shared';
import { TopicSubscriptions } from './Subscriptions';
import { WakeTarget, targetId, targetDraft, spawnOptions } from './WakeTarget';
import { targetName } from './projection';
import { scheduleRule } from './scheduleRules';

const rules = [{ id: 'once', label: '单次' }, { id: 'interval', label: '固定间隔' }, { id: 'cron', label: 'Cron' }] as const;
const states = { active: '活跃', completed: '已完成', cancelled: '已取消' };

function ScheduleForm({ source, close, saved }: { source?: Schedule; close: () => void; saved: () => void }) {
  const action = useAction();
  const [title, setTitle] = useState(source?.title ?? '');
  const [body, setBody] = useState(source?.body ?? '');
  const [kind, setKind] = useState(source?.rule_kind ?? 'once');
  const [absolute, setAbsolute] = useState(!!source?.run_at_ms);
  const [delay, setDelay] = useState('0');
  const [runAt, setRunAt] = useState(source?.run_at_ms ? new Date(source.run_at_ms).toISOString() : '');
  const [interval, setInterval] = useState(String(source?.interval_sec ?? 3600));
  const [cron, setCron] = useState(source?.cron_expr ?? '0 9 * * 1-5');
  const [zone, setZone] = useState(source?.timezone || 'UTC');
  const [max, setMax] = useState(String(source?.max_runs ?? 0));
  const [priority, setPriority] = useState(source?.priority ?? 'normal');
  const [owner, setOwner] = useState(source?.owner_mailbox_id ?? '');
  const [target, setTarget] = useState(() => targetDraft(source?.target_id, source?.meta?.spawn, source?.target_kind === 'topic'));
  const submit = () => {
    if (!title.trim() && !body.trim()) return action.setError('请填写标题或正文');
    let rule;
    try {
      rule = scheduleRule({ kind, absolute, runAt, delay, interval, cron, zone, max });
    } catch (e) {
      return action.setError(errMsg(e));
    }
    const target_id = targetId(target);
    if (!target_id) return action.setError('请选择唤醒目标或输入主题 ID');
    const spawn = spawnOptions(target);
    const input: ScheduleInput = {
      ...rule, title: title.trim(), body: body.trim() || title.trim(), priority, owner_mailbox_id: owner.trim() || undefined,
      target_kind: target.kind === 'topic' ? 'topic' : 'direct', target_id, ...(spawn && { meta: { spawn } }),
    };
    void action.run(() => api.createBusSchedule(input), saved);
  };
  return <Editor title="新建调度" action={action} onSubmit={submit} onCancel={close} save="创建调度">
    <Field label="标题" wide><input aria-label="调度标题" value={title} onChange={(e) => setTitle(e.target.value)} /></Field>
    <Field label="正文" wide>
      <textarea aria-label="调度正文" rows={2} placeholder="留空使用标题" value={body} onChange={(e) => setBody(e.target.value)} />
    </Field>
    <Field label="调度规则"><ChoiceMenu label="调度规则" value={kind} options={rules} onChange={setKind} /></Field>
    {kind === 'once' && <>
      <Field label="执行时间">
        <ChoiceMenu label="执行时间" value={absolute ? 'time' : 'delay'} options={[
          { id: 'delay', label: '延迟秒数' }, { id: 'time', label: '指定时刻' },
        ]} onChange={(id) => setAbsolute(id === 'time')} />
      </Field>
      {absolute ? <Field label="指定时刻 · RFC3339" wide>
        <input aria-label="指定时刻" value={runAt} placeholder="2027-01-02T09:00:00+09:00" onChange={(e) => setRunAt(e.target.value)} />
      </Field> : <Field label="延迟秒数">
        <input aria-label="延迟秒数" inputMode="numeric" value={delay} onChange={(e) => setDelay(e.target.value)} />
        {delay.trim() && Number(delay) === 0 && <span className="pipe-note">0 秒 · 立即到期</span>}
      </Field>}
    </>}
    {kind === 'interval' && <Field label="间隔秒数">
      <input aria-label="间隔秒数" inputMode="numeric" value={interval} onChange={(e) => setInterval(e.target.value)} />
      <span className="pipe-note">创建后一个间隔首次执行</span>
    </Field>}
    {kind === 'cron' && <>
      <Field label="Cron 表达式"><input aria-label="Cron 表达式" value={cron} onChange={(e) => setCron(e.target.value)} /></Field>
      <Field label="IANA 时区"><input aria-label="IANA 时区" value={zone} onChange={(e) => setZone(e.target.value)} /></Field>
    </>}
    {kind !== 'once' && <Field label="最大次数 · 0 表示不限">
      <input aria-label="最大次数" inputMode="numeric" value={max} onChange={(e) => setMax(e.target.value)} />
    </Field>}
    <Field label="优先级"><ChoiceMenu label="优先级" value={priority} options={priorities} onChange={setPriority} /></Field>
    <WakeTarget value={target} onChange={setTarget} schedule />
    <Field label="归属信箱 ID（可选）" wide>
      <input aria-label="归属信箱 ID" placeholder="task:…" value={owner} onChange={(e) => setOwner(e.target.value)} />
      <span className="pipe-note">归属会话或直达目标被取消、归档时，活跃调度会一并取消。</span>
    </Field>
  </Editor>;
}

function scheduleLabel(row: Schedule) {
  if (row.rule_kind === 'once') return '单次';
  if (row.rule_kind === 'interval') {
    const seconds = row.interval_sec!;
    if (seconds % 3600 === 0) return seconds === 3600 ? '每小时' : `每 ${seconds / 3600} 小时`;
    return seconds % 60 === 0 ? `每 ${seconds / 60} 分钟` : `每 ${seconds} 秒`;
  }
  const time = /^(\d+) (\d+) \* \* (\*|1-5)$/.exec(row.cron_expr ?? '');
  return time ? `${time[3] === '*' ? '每天' : '周一至周五'} ${time[2].padStart(2, '0')}:${time[1].padStart(2, '0')}` : row.cron_expr;
}

function ScheduleRow({ row, copy, editing }: { row: Schedule; copy: () => void; editing: boolean }) {
  const action = useAction();
  const active = row.state === 'active';
  const name = row.title || row.body.split('\n')[0];
  const { boot, sample } = usePipeline();
  const destination = row.target_kind === 'topic' ? '发布到 ' + row.target_id : targetName(boot, row.target_id, sample);
  return <>
    <Disclosure label={name} title={name} sub={`${scheduleLabel(row)}${row.rule_kind === 'cron' ? ' · ' + row.timezone : ''} → ${destination}`}
      value={active ? <>下次 <Timestamp ms={row.next_run_at} /></> : states[row.state]}
      actions={active && <Confirm label="取消" confirm="确认取消" disabled={action.disabled} onConfirm={() => {
        void action.run(() => api.cancelBusSchedule(row.schedule_id, row.owner_mailbox_id), ({ schedule }) => {
          toast(schedule.state === 'cancelled' ? '调度已取消' : '调度已完成');
        });
      }} />}>
      <CopyValue label="复制调度 ID" value={row.schedule_id} />
      <p className="pipe-prose">{row.body}</p>
      {row.cron_expr && <span className="mono">{row.cron_expr} · {row.timezone}</span>}
      <div className="pipe-sub">{row.priority} · 归属 {row.owner_mailbox_id || '—'} · {row.target_kind} → {row.target_id}</div>
      <div className="pipe-sub">上次 <Timestamp ms={row.last_run_at} /> · 下次 <Timestamp ms={row.next_run_at} /> · 次数 {row.run_count}/{row.max_runs || '不限'}</div>
      {row.meta?.spawn && <SpawnInfo config={row.meta.spawn} />}
      <button type="button" className="btn" disabled={action.disabled || editing}
        title={editing ? '请先保存或取消当前调度草稿' : undefined} onClick={copy}>复制为新草稿</button>
      {active && !editing && row.target_kind === 'topic' &&
        <TopicSubscriptions topic={row.target_id} origin={'schedule:' + row.schedule_id} />}
    </Disclosure>
    <ErrorLine error={action.error} phase={action.phase} />
  </>;
}

export function Schedules({ query, history, setHistory, filter }: {
  query: UseQueryResult<{ schedules: Schedule[] }>; history: boolean; setHistory: (value: boolean) => void; filter: string;
}) {
  const { locked, boot, sample } = usePipeline();
  const [draft, setDraft] = useState<Schedule | 'new'>();
  const schedules = query.data?.schedules.filter((row) => (!history || row.state === 'completed' || row.state === 'cancelled')
    && matches(filter, row.title, row.body, row.target_id, row.schedule_id, row.rule_kind, row.owner_mailbox_id, scheduleLabel(row), targetName(boot, row.target_id, sample)));
  if (history) schedules?.sort((a, b) => b.updated_at - a.updated_at);
  return (
    <Section title="定时任务" actions={<>
      <ChoiceMenu label="调度状态" value={history ? 'history' : 'active'} align="right" options={[
        { id: 'active', label: '活跃' }, { id: 'history', label: '已完成与已取消' },
      ]} onChange={(id) => setHistory(id === 'history')} />
      <AddButton label="新建调度" open={!!draft} onClick={() => setDraft(draft ? undefined : 'new')} />
    </>}>
      {draft && <ScheduleForm key={draft === 'new' ? draft : draft.schedule_id} source={draft === 'new' ? undefined : draft}
        close={() => setDraft(undefined)} saved={() => { setDraft(undefined); setHistory(false); }} />}
      <QueryNote query={query} label="调度" />
      {schedules?.length === 0 && <p className="pipe-note">暂无匹配的调度</p>}
      {schedules?.map((row) => <ScheduleRow key={row.schedule_id} row={row} editing={!!draft} copy={() => { if (!locked) setDraft(row); }} />)}
    </Section>
  );
}
