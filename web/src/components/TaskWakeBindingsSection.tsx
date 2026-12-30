import { useEffect, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { Clock, Rss, ShieldCheck, X } from 'lucide-react';
import type { BootstrapResponse, BusBackplaneResponse } from '../generated/protocol';
import { refreshBus } from '../hooks/queries';
import { api, errMsg } from '../lib/api';
import { formatScheduleRuleSummary, getTaskWakeBindings } from '../lib/bus';
import { hhmm } from '../lib/format';
import { navigate, paths } from '../lib/router';
import { toast } from '../store/useWorkbenchStore';
import { ContextSection } from './ContextSection';

const SYSTEM_TOPICS = new Set(['hebi8:inbox', 'workspace:presence']);

export interface TaskWakeBindingsSectionProps {
  boot: BootstrapResponse;
  taskId: string;
  sample?: BusBackplaneResponse;
  readOnly?: boolean;
  archived?: boolean;
  excludeSystemTopics?: boolean;
  collapsed: boolean;
  onToggle: (key: string) => void;
}

/**
 * Shared `定时与唤醒` collapsible section used by RightCard and Hebi8Desk.
 * When `excludeSystemTopics` is set (Hebi8Desk), internal system subscriptions
 * (`hebi8:inbox`, `workspace:presence`) are omitted, and the section renders
 * `null` when zero active schedules, waking subscriptions, or armed gates exist.
 */
export function TaskWakeBindingsSection({
  boot,
  taskId,
  sample,
  readOnly = false,
  archived = false,
  excludeSystemTopics = false,
  collapsed,
  onToggle,
}: TaskWakeBindingsSectionProps) {
  const qc = useQueryClient();
  const [armCancelSchedId, setArmCancelSchedId] = useState<string | null>(null);
  const [armUnsubTopicId, setArmUnsubTopicId] = useState<string | null>(null);
  const [armCancelGateId, setArmCancelGateId] = useState<string | null>(null);

  useEffect(() => {
    setArmCancelSchedId(null);
    setArmUnsubTopicId(null);
    setArmCancelGateId(null);
  }, [taskId]);

  const cancelScheduleMut = useMutation({
    mutationFn: ({ scheduleId, ownerMailboxId }: { scheduleId: string; ownerMailboxId?: string }) =>
      api.cancelBusSchedule(scheduleId, ownerMailboxId),
    onSuccess: ({ schedule }) => {
      setArmCancelSchedId(null);
      toast(schedule.state === 'cancelled' ? '定时已取消' : '定时已完成');
      void refreshBus(qc, boot, { force: true });
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });

  const unsubTopicMut = useMutation({
    mutationFn: ({ mailboxId, topicId }: { mailboxId: string; topicId: string }) =>
      api.unsubscribeBusTopic({ mailbox_id: mailboxId, topic_id: topicId }),
    onSuccess: () => {
      setArmUnsubTopicId(null);
      toast('已取消订阅');
      void refreshBus(qc, boot, { force: true });
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });

  const cancelGateMut = useMutation({
    mutationFn: (gateId: string) => api.deleteBusGate(gateId),
    onSuccess: (gate) => {
      setArmCancelGateId(null);
      toast(gate.state === 'triggered' ? '门闩已触发，无法取消' : '门闩已取消');
      void refreshBus(qc, boot, { force: true });
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });

  const rawBindings = getTaskWakeBindings(sample, taskId);
  const subscriptions = excludeSystemTopics
    ? rawBindings.subscriptions.filter((sub) => !SYSTEM_TOPICS.has(sub.topicId))
    : rawBindings.subscriptions;
  const schedules = rawBindings.schedules;
  const wakeGates = rawBindings.wakeGates;
  const totalWakeups = schedules.length + subscriptions.length + wakeGates.length;

  if (totalWakeups === 0) return null;

  const writable = !readOnly && !archived;

  return (
    <ContextSection
      secKey="wakeups"
      title="定时与唤醒"
      count={totalWakeups}
      collapsed={collapsed}
      onToggle={onToggle}
    >
      {schedules.map((sc) => {
        const name = sc.title || sc.body?.split('\n')[0] || sc.scheduleId;
        const ruleText = formatScheduleRuleSummary(sc);
        const nextText = sc.nextRunAt ? `下次 ${hhmm(sc.nextRunAt)}` : '';
        const armed = armCancelSchedId === sc.scheduleId;
        return (
          <div
            className="frow is-static frow-wake"
            key={`sc:${sc.scheduleId}`}
            title={[name, ruleText, nextText].filter(Boolean).join(' · ')}
          >
            <Clock size={12} strokeWidth={1.7} className="faint" />
            <div className="fdir-meta grow">
              <span className="ell">{name}</span>
              <span className="fdir-lbl mono">
                {[ruleText, nextText].filter(Boolean).join(' · ')}
              </span>
            </div>
            {writable &&
              (armed ? (
                <button
                  type="button"
                  className="btn ghost sm bad-t"
                  aria-label={`确认取消定时 ${name}`}
                  disabled={cancelScheduleMut.isPending}
                  onClick={() =>
                    cancelScheduleMut.mutate({
                      scheduleId: sc.scheduleId,
                      ownerMailboxId: sc.ownerMailboxId,
                    })
                  }
                >
                  确认取消
                </button>
              ) : (
                <button
                  type="button"
                  className="ib hov"
                  title="取消定时"
                  aria-label={`取消定时 ${name}`}
                  disabled={cancelScheduleMut.isPending}
                  onClick={() => {
                    setArmUnsubTopicId(null);
                    setArmCancelGateId(null);
                    setArmCancelSchedId(sc.scheduleId);
                  }}
                >
                  <X size={12} strokeWidth={1.6} />
                </button>
              ))}
          </div>
        );
      })}
      {subscriptions.map((sub) => {
        const isSystemTopic = SYSTEM_TOPICS.has(sub.topicId);
        const armed = armUnsubTopicId === sub.topicId;
        return (
          <div
            className="frow is-static frow-wake"
            key={`sub:${sub.topicId}`}
            title={`${sub.topicId}${sub.wakeFilter ? ` · ${sub.wakeFilter}` : ''}`}
          >
            <Rss size={12} strokeWidth={1.7} className="faint" />
            <div className="fdir-meta grow">
              <span className="ell mono">{sub.topicId}</span>
              <span className="fdir-lbl">
                {sub.wakeMode === 'always' ? '每条唤醒' : `匹配唤醒${sub.wakeFilter ? ` · ${sub.wakeFilter}` : ''}`}
              </span>
            </div>
            {writable &&
              !isSystemTopic &&
              (armed ? (
                <button
                  type="button"
                  className="btn ghost sm bad-t"
                  aria-label={`确认退订 ${sub.topicId}`}
                  disabled={unsubTopicMut.isPending}
                  onClick={() =>
                    unsubTopicMut.mutate({
                      mailboxId: sub.mailboxId || `task:${taskId}`,
                      topicId: sub.topicId,
                    })
                  }
                >
                  确认退订
                </button>
              ) : (
                <button
                  type="button"
                  className="ib hov"
                  title="取消订阅"
                  aria-label={`取消订阅 ${sub.topicId}`}
                  disabled={unsubTopicMut.isPending}
                  onClick={() => {
                    setArmCancelSchedId(null);
                    setArmCancelGateId(null);
                    setArmUnsubTopicId(sub.topicId);
                  }}
                >
                  <X size={12} strokeWidth={1.6} />
                </button>
              ))}
          </div>
        );
      })}
      {wakeGates.map((g) => {
        const done = Object.keys(g.satisfiedFacts ?? {}).length;
        const total = g.requiredFacts?.length ?? 0;
        const gateName = g.title || g.gateId;
        const armed = armCancelGateId === g.gateId;
        return (
          <div className="frow is-static frow-wake" key={`gate:${g.gateId}`} title={gateName}>
            <ShieldCheck size={12} strokeWidth={1.7} className="faint" />
            <div className="fdir-meta grow">
              <span className="ell">{gateName}</span>
              <span className="fdir-lbl mono">
                门闩 · {done}/{total}
              </span>
            </div>
            {writable &&
              g.state === 'armed' &&
              (armed ? (
                <button
                  type="button"
                  className="btn ghost sm bad-t"
                  aria-label={`确认取消门闩 ${gateName}`}
                  disabled={cancelGateMut.isPending}
                  onClick={() => cancelGateMut.mutate(g.gateId)}
                >
                  确认取消
                </button>
              ) : (
                <button
                  type="button"
                  className="ib hov"
                  title="取消门闩"
                  aria-label={`取消门闩 ${gateName}`}
                  disabled={cancelGateMut.isPending}
                  onClick={() => {
                    setArmCancelSchedId(null);
                    setArmUnsubTopicId(null);
                    setArmCancelGateId(g.gateId);
                  }}
                >
                  <X size={12} strokeWidth={1.6} />
                </button>
              ))}
          </div>
        );
      })}
      <button type="button" className="flink" onClick={() => navigate(paths.pipelines('listeners'))}>
        在管道中管理 →
      </button>
    </ContextSection>
  );
}
