import { createContext, useContext, useState } from 'react';
import type { UseQueryResult } from '@tanstack/react-query';
import { ChoiceMenu } from '../../components/ChoiceMenu';
import { api } from '../../lib/api';
import type { Subscription } from '../../lib/bus';
import { Confirm, Disclosure, Editor, ErrorLine, Field, QueryNote, matches, useAction, usePipeline } from './shared';
import { targetName } from './projection';
import { WakeTarget, targetDraft, targetId, type Target } from './WakeTarget';

type SubscriptionDraft = {
  existing?: Subscription;
  target: Target;
  mode: Subscription['wake_mode'];
  filter: string;
};

export function useTopicEditor() {
  // Source details unmount when a different row opens. Keep unsaved fields
  // with the automation page, scoped to the entry point and topic.
  const [drafts, setDrafts] = useState(new Map<string, SubscriptionDraft>());
  return {
    drafts,
    set(id: string, value?: SubscriptionDraft) {
      setDrafts((old) => {
        const next = new Map(old);
        if (value) next.set(id, value);
        else next.delete(id);
        return next;
      });
    },
  };
}

export const TopicContext = createContext<{
  subscriptions: UseQueryResult<{ subscriptions: Subscription[] }>;
  silent: Set<string>;
  editor: ReturnType<typeof useTopicEditor>;
} | null>(null);

const modeNames = { never: '只收集事件', always: '每条都唤醒', match: '符合条件时唤醒' };
const modes = (['never', 'always', 'match'] as const).map((id) => ({ id, label: modeNames[id] }));

function SubscriptionForm({ topic, draft, change, silent, close }: {
  topic: string; draft: SubscriptionDraft; change: (draft: SubscriptionDraft) => void; silent: boolean; close: () => void;
}) {
  const { existing, target, mode, filter } = draft;
  const action = useAction('subscription:' + topic);
  const submit = () => {
    const mailbox_id = targetId(target);
    if (!mailbox_id) return action.setError('请选择订阅目标');
    if (!silent && mode === 'match' && !filter.trim()) return action.setError('请输入过滤条件');
    void action.run(async () => {
      await api.subscribeBusTopic({ mailbox_id, topic_id: topic, wake_mode: silent ? 'never' : mode,
        wake_filter: !silent && mode === 'match' ? filter.trim() : '' });
      close();
    });
  };
  return <Editor title={existing ? '修改订阅' : '新增订阅'} action={action} onSubmit={submit} onCancel={close}>
    {existing ? <span className="mono pipe-wide">{existing.mailbox_id}</span>
      : <WakeTarget value={target} onChange={(target) => change({ ...draft, target })} subscription />}
    {!silent && <Field label="唤醒模式" wide>
      <ChoiceMenu label="唤醒模式" value={mode} options={modes} onChange={(mode) => change({ ...draft, mode, filter: '' })} />
    </Field>}
    {!silent && mode === 'match' && <Field label="过滤条件" wide>
      <input aria-label="过滤条件" value={filter} placeholder="severity:urgent|important,release|outage"
        onChange={(e) => change({ ...draft, filter: e.target.value })} />
      <span className="pipe-note">逗号分隔，任一条件命中即可。按严重度或不区分大小写的子串匹配。</span>
    </Field>}
  </Editor>;
}

function SubscriptionLine({ row, onEdit, readOnly }: { row: Subscription; onEdit?: () => void; readOnly: boolean }) {
  const { boot, sample } = usePipeline();
  const action = useAction();
  return <>
    <div className="pipe-inline">
      <span title={row.mailbox_id}>{targetName(boot, row.mailbox_id, sample)}</span>
      <span className="pipe-sub grow">{modeNames[row.wake_mode]} {row.wake_filter} · 未读 {row.unread ?? 0}</span>
      {!readOnly && <>
        <button type="button" className="btn" disabled={action.disabled || !onEdit} onClick={onEdit}>修改</button>
        <Confirm label="退订" confirm="确认退订" disabled={action.disabled}
          onConfirm={() => void action.run(() => api.unsubscribeBusTopic(row))} />
      </>}
    </div>
    <ErrorLine error={action.error} phase={action.phase} />
  </>;
}

export function TopicSubscriptions({ topic, origin }: { topic: string; origin: string }) {
  const { locked } = usePipeline();
  const { subscriptions, silent, editor } = useContext(TopicContext)!;
  const id = JSON.stringify([origin, topic]);
  const edit = editor.drafts.get(id);
  const system = topic === 'hebi8:inbox' || topic === 'workspace:presence';
  const muted = silent.has(topic);
  const start = (existing?: Subscription) => editor.set(id, {
    existing, target: targetDraft(existing?.mailbox_id),
    mode: muted ? 'never' : existing?.wake_mode ?? 'never', filter: existing?.wake_filter ?? '',
  });
  const rows = subscriptions.data?.subscriptions.filter((s) => s.topic_id === topic);
  return (
    <section className="pipe-topic" aria-label={`主题订阅 ${topic}`}>
      <div className="pipe-inline">
        <h3 className="grow">主题订阅 · <span className="mono">{topic}</span></h3>
        {system ? <span className="pipe-note">系统维护 · 只读</span> :
          <button type="button" className="btn" disabled={locked || !!edit} onClick={() => start()}>新增订阅</button>}
      </div>
      {muted && <p className="pipe-note">Webhook 收件箱只收集事件，订阅不会唤醒会话。</p>}
      <QueryNote query={subscriptions} label="订阅" />
      {rows?.map((row) => <SubscriptionLine key={row.mailbox_id} row={row}
        onEdit={edit ? undefined : () => start(row)} readOnly={system} />)}
      {!rows?.length && rows && !edit && <p className="pipe-note">暂无订阅</p>}
      {edit && !system && <SubscriptionForm draft={edit} topic={topic} silent={muted}
        change={(draft) => editor.set(id, draft)} close={() => editor.set(id)} />}
    </section>
  );
}

export function AllSubscriptions({ filter, open, onToggle }: { filter: string; open: boolean; onToggle: (open: boolean) => void }) {
  const { boot, sample } = usePipeline();
  const { subscriptions } = useContext(TopicContext)!;
  const topics = new Set(subscriptions.data?.subscriptions
    .filter((s) => matches(filter, s.topic_id, s.mailbox_id, s.wake_filter,
      targetName(boot, s.mailbox_id, sample), modeNames[s.wake_mode])).map((s) => s.topic_id));
  return <Disclosure label="全部主题订阅" title="全部主题订阅" open={open} onToggle={onToggle}
    value={subscriptions.data && `${topics.size} 个主题`}>
    <QueryNote query={subscriptions} label="订阅" />
    {[...topics].sort().map((topic) => <TopicSubscriptions key={topic} topic={topic} origin="all" />)}
  </Disclosure>;
}
