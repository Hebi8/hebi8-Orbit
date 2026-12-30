import { useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Bell, BellOff } from 'lucide-react';
import type { TaskSummary } from '../generated/protocol';
import { api, errMsg, hasDesktopBridge } from '../lib/api';
import { humanNotifications } from '../lib/humanNotifications';
import { patchHumanNotifyAcrossCaches } from '../lib/realtimeInvalidations';
import { toast } from '../store/useWorkbenchStore';

export function TaskSubscriptionBell({
  task,
  disabled = false,
  className = 'ib',
  size = 14.5,
}: {
  task: Pick<
    TaskSummary,
    'taskId' | 'projectId' | 'humanSubscribed' | 'humanUnread' | 'humanNotifySeq' | 'humanNotifyKind' | 'humanNotifySummary'
  >;
  disabled?: boolean;
  className?: string;
  size?: number;
}) {
  const qc = useQueryClient();
  const [busy, setBusy] = useState(false);
  const subscribed = Boolean(task.humanSubscribed);

  const toggle = async () => {
    if (busy || disabled) return;
    const next = !subscribed;
    if (next) {
      if (hasDesktopBridge()) {
        void api.getDesktopNotificationSupport().then((res) => {
          if (!res.supported && typeof Notification !== 'undefined' && Notification.permission === 'default') {
            void Notification.requestPermission().catch(() => {});
          }
        });
      } else if (typeof Notification !== 'undefined' && Notification.permission === 'default') {
        void Notification.requestPermission().catch(() => {});
      }
    }
    setBusy(true);
    try {
      const res = await api.updateTaskSubscription(task.taskId, next);
      patchHumanNotifyAcrossCaches(qc, res);
      void qc.invalidateQueries({ queryKey: ['hebi8-inbox'] });
      void qc.invalidateQueries({ queryKey: ['hebi8-main'] });
      if (res.humanAckSeq > 0) {
        humanNotifications.markNotified(task.taskId, res.humanAckSeq);
      }
      toast(res.humanSubscribed ? '已开启该会话通知' : '已静音该会话通知');
    } catch (e) {
      toast(errMsg(e), 'err');
    } finally {
      setBusy(false);
    }
  };

  const label = subscribed ? '已订阅会话通知 · 点击静音' : '已静音 · 点击订阅会话通知';

  return (
    <button
      type="button"
      className={`${className} sub-bell-btn ${subscribed ? 'is-sub' : 'is-muted'}`}
      title={label}
      aria-label={label}
      aria-pressed={subscribed}
      disabled={disabled || busy}
      onClick={() => void toggle()}
    >
      {subscribed ? <Bell size={size} strokeWidth={1.7} /> : <BellOff size={size} strokeWidth={1.7} />}
    </button>
  );
}
