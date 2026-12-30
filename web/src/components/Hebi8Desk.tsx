import { useEffect, useMemo, useRef, useState } from 'react';
import { X } from 'lucide-react';
import type {
  BootstrapResponse,
  BusBackplaneResponse,
  ChildTaskView,
  Hebi8LineNode,
  Hebi8LineSummary,
  InboxItemView,
  TaskSummary,
} from '../generated/protocol';
import type { useHebi8Inbox } from '../hooks/queries';
import {
  PA_PROJECT_ID,
  childSessionMark,
  isChildStateLive,
  mergeSessionMarks,
} from '../lib/format';
import { workspaceKey } from '../preview/mode';
import { ChildSessionRow } from '../session/ChildSessionRow';
import { useWorkbenchStore } from '../store/useWorkbenchStore';
import { ContextSection } from './ContextSection';
import { Hebi8InboxSection } from './Hebi8Inbox';
import { Hebi8LineDetailSheet, Hebi8LineTreeSection } from './Hebi8LineDrawer';
import { CardIcon } from './Icons';
import { TaskWakeBindingsSection } from './TaskWakeBindingsSection';

const DESK_COLLAPSED_STORAGE_KEY = workspaceKey('orbit.hebi8DeskCollapsed');
const MAX_DEFAULT_SETTLED_SUBS = 3;

function readDeskCollapsedMap(): Record<string, boolean> {
  try {
    const raw = localStorage.getItem(DESK_COLLAPSED_STORAGE_KEY);
    return raw ? (JSON.parse(raw) as Record<string, boolean>) : {};
  } catch {
    return {};
  }
}

function writeDeskCollapsedMap(next: Record<string, boolean>) {
  try {
    localStorage.setItem(DESK_COLLAPSED_STORAGE_KEY, JSON.stringify(next));
  } catch {
    // ignore storage errors
  }
}

export interface Hebi8DeskProps {
  boot: BootstrapResponse;
  taskId: string;
  displayOnly?: boolean;
  readOnly: boolean;
  archived?: boolean;
  childrenList: ChildTaskView[];
  inboxByTask: ReadonlyMap<string, InboxItemView[]>;
  mailboxTasks: TaskSummary[];
  inboxQuery: ReturnType<typeof useHebi8Inbox>;
  sample?: BusBackplaneResponse;
  nodes: Hebi8LineNode[];
  summary: Hebi8LineSummary;
  pendingTurns: number;
  busy: boolean;
  folding: boolean;
  selectedNodeId: string | null;
  revealTreeSeq?: number;
  onSelectNode: (nodeId: string | null) => void;
  onFold: () => void;
  onOpenChild: (childTaskId: string) => void;
  onClose: () => void;
}

/**
 * Default-closed vertical-tier right drawer for Hebi8 ("书桌"):
 * 1. 手头委派 (active/attention subs + latest 3 settled subs, clickable into ChildSessionDrawer)
 * 2. 信箱 (open bus alerts + unread/recent-read top-level subscribed sessions)
 * 3. 定时与唤醒 (conditionally shown only when non-system wakeups exist for Hebi8)
 * 4. 脉络与节点树 (GoalTrailPanel + vertical Git-Tree + bottom dismissible detail sheet)
 */
export function Hebi8Desk({
  boot,
  taskId,
  displayOnly = false,
  readOnly,
  archived = false,
  childrenList,
  inboxByTask,
  mailboxTasks,
  inboxQuery,
  sample,
  nodes,
  summary,
  pendingTurns,
  busy,
  folding,
  selectedNodeId,
  revealTreeSeq,
  onSelectNode,
  onFold,
  onOpenChild,
  onClose,
}: Hebi8DeskProps) {
  const seenTasks = useWorkbenchStore((s) => s.seenTasks);
  const [collapsedMap, setCollapsedMap] = useState<Record<string, boolean>>(readDeskCollapsedMap);
  const [showAllSubs, setShowAllSubs] = useState(false);
  const lastRevealSeqRef = useRef(0);

  useEffect(() => {
    setShowAllSubs(false);
  }, [taskId]);

  useEffect(() => {
    if (!revealTreeSeq || revealTreeSeq === lastRevealSeqRef.current) return;
    lastRevealSeqRef.current = revealTreeSeq;
    setCollapsedMap((prev) => {
      if (!prev.tree) return prev;
      const next = { ...prev, tree: false };
      writeDeskCollapsedMap(next);
      return next;
    });
  }, [revealTreeSeq]);

  const toggleSec = (key: string) => {
    setCollapsedMap((prev) => {
      const next = { ...prev, [key]: !prev[key] };
      writeDeskCollapsedMap(next);
      return next;
    });
  };

  const projectNamesById = useMemo(() => {
    const map = new Map<string, string>();
    for (const p of boot.projects) {
      map.set(p.projectId, p.displayName);
    }
    return map;
  }, [boot.projects]);

  const openHopAlertTaskIds = useMemo(() => {
    const ids = new Set<string>();
    for (const a of inboxQuery.data?.alerts ?? []) {
      if (a.open && a.reason === 'hop_ttl_circuit_breaker' && a.taskId) ids.add(a.taskId);
    }
    for (const a of sample?.recentAlerts ?? []) {
      if (a.open && a.reason === 'hop_ttl_circuit_breaker' && a.taskId) ids.add(a.taskId);
    }
    return ids;
  }, [inboxQuery.data?.alerts, sample?.recentAlerts]);

  const { visibleChildren, hiddenSettledCount } = useMemo(() => {
    const entries = childrenList.map((child) => {
      const hasHopAlert = openHopAlertTaskIds.has(child.taskId);
      const mark = mergeSessionMarks(
        childSessionMark(child, inboxByTask.get(child.taskId), seenTasks),
        hasHopAlert ? 'needs-you' : null,
      );
      const pinnedVisible =
        isChildStateLive(child.state) ||
        Boolean(child.activeAttemptId) ||
        mark !== null ||
        hasHopAlert;
      return { child, mark, pinnedVisible };
    });
    const byRecencyDesc = (a: { child: ChildTaskView }, b: { child: ChildTaskView }) =>
      (b.child.updatedAt - a.child.updatedAt) || (b.child.createdAt - a.child.createdAt);
    const pinned = entries.filter((e) => e.pinnedVisible).sort(byRecencyDesc);
    const settled = entries.filter((e) => !e.pinnedVisible).sort(byRecencyDesc);
    return {
      visibleChildren: [
        ...pinned,
        ...(showAllSubs ? settled : settled.slice(0, MAX_DEFAULT_SETTLED_SUBS)),
      ],
      hiddenSettledCount: Math.max(0, settled.length - MAX_DEFAULT_SETTLED_SUBS),
    };
  }, [childrenList, inboxByTask, seenTasks, openHopAlertTaskIds, showAllSubs]);

  return (
    <aside className="h8-drawer h8-desk-drawer" aria-label="书桌">
      <div className="h8-drawer-hd">
        <div className="h8-drawer-title">
          <CardIcon size={13.5} />
          <span>书桌</span>
        </div>
        <div className="h8-drawer-hd-acts">
          <button
            type="button"
            className="ib"
            title="关闭书桌"
            aria-label="关闭书桌"
            onClick={onClose}
          >
            <X size={14} strokeWidth={1.7} />
          </button>
        </div>
      </div>

      <div className="h8-drawer-body">
        <div className="h8-desk-scroll">
          <ContextSection
            secKey="subs"
            title="手头委派"
            count={childrenList.length > 0 ? childrenList.length : undefined}
            collapsed={!!collapsedMap.subs}
            onToggle={toggleSec}
          >
            {childrenList.length === 0 ? (
              <div className="h8-desk-empty">暂无委派分身</div>
            ) : (
              <>
                {visibleChildren.map(({ child, mark }) => {
                  const projectLabel =
                    child.projectId && child.projectId !== PA_PROJECT_ID
                      ? child.projectName?.trim() ||
                        projectNamesById.get(child.projectId) ||
                        child.projectId
                      : undefined;
                  return (
                    <ChildSessionRow
                      key={child.taskId}
                      child={child}
                      siblings={childrenList}
                      sample={sample}
                      mark={mark}
                      projectLabel={projectLabel}
                      onOpen={() => onOpenChild(child.taskId)}
                    />
                  );
                })}
                {hiddenSettledCount > 0 && (
                  <button
                    type="button"
                    className="flink faint"
                    aria-expanded={showAllSubs}
                    onClick={() => setShowAllSubs((v) => !v)}
                  >
                    {showAllSubs ? '收起更早已完成' : `展开更早 ${hiddenSettledCount} 个已完成`}
                  </button>
                )}
              </>
            )}
          </ContextSection>

          <Hebi8InboxSection
            readOnly={readOnly}
            tasks={mailboxTasks}
            query={inboxQuery}
            collapsed={!!collapsedMap.inbox}
            onToggle={toggleSec}
          />

          <TaskWakeBindingsSection
            boot={boot}
            taskId={taskId}
            sample={sample}
            readOnly={readOnly}
            archived={archived}
            excludeSystemTopics
            collapsed={!!collapsedMap.wakeups}
            onToggle={toggleSec}
          />

          <Hebi8LineTreeSection
            taskId={taskId}
            displayOnly={displayOnly}
            nodes={nodes}
            summary={summary}
            pendingTurns={pendingTurns}
            busy={busy}
            folding={folding}
            selectedNodeId={selectedNodeId}
            onSelectNode={onSelectNode}
            onFold={onFold}
            collapsed={!!collapsedMap.tree}
            onToggle={toggleSec}
          />
        </div>

        {!collapsedMap.tree && selectedNodeId && (
          <Hebi8LineDetailSheet
            nodes={nodes}
            pendingTurns={pendingTurns}
            busy={busy}
            folding={folding}
            selectedNodeId={selectedNodeId}
            onSelectNode={onSelectNode}
            onFold={onFold}
          />
        )}
      </div>
    </aside>
  );
}
