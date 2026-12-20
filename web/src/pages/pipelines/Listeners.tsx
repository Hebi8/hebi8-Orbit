import { useState } from 'react';
import { busScope, useBusQuery } from '../../hooks/queries';
import { api } from '../../lib/api';
import { ExternalSources, type FeedSourceProps } from './Sources';
import { Schedules } from './Schedules';
import { Gates } from './Gates';
import { TopicContext, useTopicEditor } from './Subscriptions';
import { usePipeline } from './shared';

export function Listeners({ filter, jumpToGate, ...feeds }: FeedSourceProps & {
  filter: string; jumpToGate: (id: string) => void;
}) {
  const { boot, view } = usePipeline();
  const active = view === 'listeners';
  const scope = busScope(boot);
  const hooks = useBusQuery([...scope, 'webhooks'], api.listBusWebhooks, active);
  const subscriptions = useBusQuery([...scope, 'subscriptions'], () => api.listBusSubscriptions(), active);
  const editor = useTopicEditor();
  const [history, setHistory] = useState(false);
  const state = history ? 'all' : 'active';
  const schedules = useBusQuery([...scope, 'schedule', state], () => api.listBusSchedules({ state }), active);
  const gates = useBusQuery([...scope, 'gates'], () => api.listBusGates({ state: 'all' }), active);
  const silent = new Set(hooks.data?.webhooks.filter((w) => w.mode === 'inbox').map((w) => w.topic_id || 'webhook:' + w.source_id));
  return (
    <TopicContext.Provider value={{ subscriptions, silent, editor }}>
      <Schedules query={schedules} history={history} setHistory={setHistory} filter={filter} />
      <ExternalSources hooks={hooks} {...feeds} filter={filter} />
      <Gates query={gates} filter={filter} jumpToGate={jumpToGate} />
    </TopicContext.Provider>
  );
}
