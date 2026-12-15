import { createContext, useContext, useId, useState } from 'react';
import type { UseQueryResult } from '@tanstack/react-query';
import { ChoiceMenu } from '../../components/ChoiceMenu';
import { api } from '../../lib/api';
import type { Subscription } from '../../lib/bus';
import { Confirm, Disclosure, Editor, ErrorLine, Field, QueryNote, matches, useAction, usePipeline } from './shared';
import { WakeTarget, targetDraft, targetId } from './WakeTarget';

export function useTopicEditor() {
  return useState<{ id: string; value: Subscription | 'new' }>();
}

export const TopicContext = createContext<{
  subscriptions: UseQueryResult<{ subscriptions: Subscription[] }>;
  silent: Set<string>;
  editor: ReturnType<typeof useTopicEditor>;
} | null>(null);

const modes = [
  { id: 'never', label: 'never · 只积攒' },
  { id: 'always', label: 'always · 每条唤醒' },
  { id: 'match', label: 'match · 条件唤醒' },
] as const;

function SubscriptionForm({ topic, existing, silent, close }: {
  topic: string; existing?: Subscription; silent: boolean; close: () => void;
}) {
  const [target, setTarget] = useState(() => targetDraft(existing?.mailbox_id));
  const [mode, setMode] = useState<Subscription['wake_mode']>(silent ? 'never' : existing?.wake_mode ?? 'never');
  const [filter, setFilter] = useState(existing?.wake_filter ?? '');
  const action = useAction();
  const submit = () => {
    const mailbox_id = targetId(target);
    if (!mailbox_id) return action.setError('请选择订阅目标');
    if (!silent && mode === 'match' && !filter.trim()) return action.setError('请输入过滤条件');
    void action.run(() => api.subscribeBusTopic({ mailbox_id, topic_id: topic, wake_mode: silent ? 'never' : mode,
      wake_filter: !silent && mode === 'match' ? filter.trim() : '' }), close);
  };
  return <Editor title={existing ? '修改订阅' : '新增订阅'} action={action} onSubmit={submit} onCancel={close}>
    {existing ? <span className="mono pipe-wide">{existing.mailbox_id}</span>
      : <WakeTarget value={target} onChange={setTarget} subscription />}
    {!silent && <Field label="唤醒模式" wide>
      <ChoiceMenu label="唤醒模式" value={mode} options={modes} onChange={(v) => { setMode(v); setFilter(''); }} />
    </Field>}
    {!silent && mode === 'match' && <Field label="过滤条件" wide>
      <input aria-label="过滤条件" value={filter} placeholder="severity:urgent|important,release|outage"
        onChange={(e) => setFilter(e.target.value)} />
      <span className="pipe-note">逗号分隔，任一条件命中即可。按严重度或不区分大小写的子串匹配。</span>
    </Field>}
  </Editor>;
}

function SubscriptionLine({ row, onEdit, readOnly }: { row: Subscription; onEdit: () => void; readOnly: boolean }) {
  const action = useAction();
  return <>
    <div className="pipe-inline">
      <span className="mono">{row.mailbox_id}</span>
      <span className="pipe-sub grow">{row.wake_mode} {row.wake_filter} · 未读 {row.unread ?? 0}</span>
      {!readOnly && <>
        <button type="button" className="btn" disabled={action.disabled} onClick={onEdit}>修改</button>
        <Confirm label="退订" confirm="确认退订" disabled={action.disabled}
          onConfirm={() => void action.run(() => api.unsubscribeBusTopic(row))} />
      </>}
    </div>
    <ErrorLine error={action.error} />
  </>;
}

export function TopicSubscriptions({ topic }: { topic: string }) {
  const { locked } = usePipeline();
  const { subscriptions, silent, editor: [current, setCurrent] } = useContext(TopicContext)!;
  const id = useId();
  const edit = current?.id === id ? current.value : undefined;
  const setEdit = (value: Subscription | 'new') => setCurrent({ id, value });
  const system = topic === 'hebi8:inbox' || topic === 'workspace:presence';
  const muted = silent.has(topic);
  const rows = subscriptions.data?.subscriptions.filter((s) => s.topic_id === topic);
  return (
    <section className="pipe-topic" aria-label={`主题订阅 ${topic}`}>
      <div className="pipe-inline">
        <h3 className="grow">主题订阅 · <span className="mono">{topic}</span></h3>
        {system ? <span className="pipe-note">系统维护 · 只读</span> :
          <button type="button" className="btn" disabled={locked} onClick={() => setEdit('new')}>新增订阅</button>}
      </div>
      {muted && <p className="pipe-note">Webhook 收件箱只提供静默订阅，入站事件始终 suppress_wake。</p>}
      <QueryNote query={subscriptions} label="订阅" />
      {rows?.map((row) => <SubscriptionLine key={row.mailbox_id} row={row} onEdit={() => setEdit(row)} readOnly={system} />)}
      {!rows?.length && rows && !edit && <p className="pipe-note">暂无订阅</p>}
      {edit && !system && <SubscriptionForm key={edit === 'new' ? 'new' : edit.mailbox_id}
        topic={topic} existing={edit === 'new' ? undefined : edit} silent={muted}
        close={() => setCurrent((prev) => prev?.id === id ? undefined : prev)} />}
    </section>
  );
}

export function AllSubscriptions({ filter, open, onToggle }: { filter: string; open: boolean; onToggle: (open: boolean) => void }) {
  const { subscriptions } = useContext(TopicContext)!;
  const topics = new Set(subscriptions.data?.subscriptions
    .filter((s) => matches(filter, s.topic_id, s.mailbox_id, s.wake_filter)).map((s) => s.topic_id));
  return <Disclosure label="全部主题订阅" title="全部主题订阅" open={open} onToggle={onToggle}
    value={subscriptions.data && `${topics.size} 个主题`}>
    <QueryNote query={subscriptions} label="订阅" />
    {[...topics].sort().map((topic) => <TopicSubscriptions key={topic} topic={topic} />)}
  </Disclosure>;
}
