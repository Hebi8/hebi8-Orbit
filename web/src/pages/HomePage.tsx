import { useMemo, useRef } from 'react';
import type { BootstrapResponse, InboxItemView, ProjectView, TaskSummary } from '../generated/protocol';
import { PageHeader } from '../components/PageHeader';
import { StatusMark } from '../components/StatusMark';
import { WorkbenchIcon } from '../components/WorkbenchIcon';
import { useManyProjectTasks, usePipelineMark } from '../hooks/queries';
import {
  PA_PROJECT_ID,
  SCRATCH_PROJECT_ID,
  displayMarkRank,
  inboxItemsMark,
  indexInboxByTask,
  isTaskFailureUnseen,
  relTime,
  rootSessionMark,
  taskTitle,
  type SeenTaskMap,
  type SessionMark,
} from '../lib/format';
import { navigate, paths } from '../lib/router';
import { filterNonHebi8Inbox, filterNonHebi8Tasks, isHebi8Project } from '../lib/v41';
import { useWorkbenchStore } from '../store/useWorkbenchStore';

export function projectName(projects: ProjectView[], pid: string): string {
  if (pid === SCRATCH_PROJECT_ID) return '对话';
  if (pid === PA_PROJECT_ID) return 'Hebi8';
  return projects.find((p) => p.projectId === pid)?.displayName ?? pid;
}

export function useAutoGrow() {
  const ref = useRef<HTMLTextAreaElement | null>(null);
  const grow = () => {
    const el = ref.current;
    if (!el) return;
    el.style.height = 'auto';
    el.style.height = `${Math.min(el.scrollHeight, 200)}px`;
  };
  return { ref, grow };
}

interface HomeRowItem {
  key: string;
  taskId?: string;
  projectId: string;
  title: string;
  mark: SessionMark;
  updatedAt: number;
}

export function buildHomeRows(
  boot: Pick<BootstrapResponse, 'activeTasks' | 'openInboxItems'>,
  tasksByProject: Record<string, TaskSummary[]>,
  seenTasks: SeenTaskMap,
): HomeRowItem[] {
  // #8: Strictly exclude Hebi8 (_pa) tasks and inbox items from global Home overview.
  const nonPAInbox = filterNonHebi8Inbox(boot.openInboxItems);
  const inboxByTask = indexInboxByTask(nonPAInbox);

  // Merge active tasks + loaded per-project tasks so resting "最近" threads also appear cleanly.
  const allById = new Map<string, TaskSummary>();
  for (const t of filterNonHebi8Tasks(boot.activeTasks)) allById.set(t.taskId, t);
  for (const list of Object.values(tasksByProject)) {
    for (const t of filterNonHebi8Tasks(list)) {
      if (!allById.has(t.taskId)) allById.set(t.taskId, t);
    }
  }
  const allTasks = [...allById.values()];
  const seen = new Set<string>();
  const rows: HomeRowItem[] = [];

  for (const t of allTasks) {
    if (t.parentTaskId || isHebi8Project(t.projectId)) continue;
    const inbox = inboxByTask.get(t.taskId) ?? [];
    const mark = rootSessionMark(t, allTasks, inboxByTask, seenTasks);
    seen.add(t.taskId);
    rows.push({
      key: t.taskId,
      taskId: t.taskId,
      projectId: t.projectId,
      title: taskTitle(t),
      mark,
      updatedAt: Math.max(t.updatedAt, ...inbox.map((i) => i.updatedAt)),
    });
  }

  // Include any orphan non-PA inbox item whose task is not in allTasks.
  const orphanByKey = new Map<string, InboxItemView[]>();
  for (const it of nonPAInbox) {
    const k = it.taskId || it.inboxId;
    if (seen.has(k)) continue;
    const taskObj = it.taskId ? allById.get(it.taskId) : undefined;
    if (taskObj?.parentTaskId) {
      if (seen.has(taskObj.parentTaskId)) continue;
      if (
        (taskObj.state === 'failed' ||
          taskObj.activeAttemptState === 'failed' ||
          taskObj.activeAttemptState === 'expired') &&
        !isTaskFailureUnseen(taskObj, inboxByTask.get(taskObj.taskId), seenTasks)
      ) {
        continue;
      }
    }
    const list = orphanByKey.get(k) ?? [];
    list.push(it);
    orphanByKey.set(k, list);
  }
  for (const [key, list] of orphanByKey.entries()) {
    const mark = inboxItemsMark(list, seenTasks);
    if (!mark) continue;
    const primary = list[0];
    if (isHebi8Project(primary.projectId)) continue;
    rows.push({
      key,
      taskId: primary.taskId,
      projectId: primary.projectId,
      title: primary.title,
      mark,
      updatedAt: Math.max(...list.map((i) => i.updatedAt)),
    });
  }

  rows.sort((a, b) => displayMarkRank(a.mark) - displayMarkRank(b.mark) || b.updatedAt - a.updatedAt);
  return rows;
}

function HomeRow({ row, projects }: { row: HomeRowItem; projects: ProjectView[] }) {
  const toneClass =
    row.mark === 'failed'
      ? 'failed'
      : row.mark === 'needs-you'
        ? 'needs'
        : row.mark === null
          ? 'is-resting'
          : '';
  return (
    <button
      type="button"
      className={`t-row ${toneClass}`}
      disabled={!row.taskId}
      onClick={() =>
        row.taskId &&
        navigate(row.projectId === PA_PROJECT_ID ? paths.pa(row.taskId) : paths.session(row.taskId))
      }
    >
      <span className="t-title">{row.title}</span>
      <span className="t-proj">{projectName(projects, row.projectId)}</span>
      <span className="t-right">
        <span className="t-time">{relTime(row.updatedAt)}</span>
        <StatusMark mark={row.mark} reserveSlot />
      </span>
    </button>
  );
}

/**
 * Compact title-only Home overview (v4 final):
 * Minimal clean header (no redundant Hebi8/NewThread buttons), 9px radius rows with flat 2.5px
 * solid left arc for urgent rows (zero blur/glow), and single trailing StatusMark slot.
 */
export function HomePage({ boot }: { boot: BootstrapResponse }) {
  const busMark = usePipelineMark(boot);
  const seenTasks = useWorkbenchStore((s) => s.seenTasks);
  const homeProjects = useMemo(
    () => boot.projects.filter((p) => !isHebi8Project(p.projectId)),
    [boot.projects],
  );
  const tasksByProject = useManyProjectTasks(homeProjects);
  const rows = useMemo(() => buildHomeRows(boot, tasksByProject, seenTasks), [boot, tasksByProject, seenTasks]);

  const urgent = rows.filter((r) => r.mark === 'failed' || r.mark === 'needs-you');
  const ready = rows.filter((r) => r.mark === 'ready');
  const running = rows.filter((r) => r.mark === 'running');
  const recent = rows.filter((r) => r.mark === null).slice(0, 8);

  const sections: { key: string; title: string; items: HomeRowItem[] }[] = [
    { key: 'urgent', title: '等你处理', items: urgent },
    { key: 'ready', title: '刚完成 · 未读结果', items: ready },
    { key: 'running', title: '进行中', items: running },
    { key: 'recent', title: '最近', items: recent },
  ].filter((s) => s.items.length > 0);

  return (
    <main className="main">
      <PageHeader className="home-header" right={
        <button type="button" className="btn only-mobile home-pipelines" onClick={() => navigate(paths.pipelines())}>
          <WorkbenchIcon name="Pipelines" size={17} />管道<StatusMark mark={busMark} />
        </button>
      }>
        <span className="ttl">总览</span>
      </PageHeader>
      <div className="page-scroll">
        <div className="page home-page">
          {sections.length === 0 ? (
            <div className="quiet-alone">都安静着</div>
          ) : (
            sections.map((sec) => (
              <section className="sec" key={sec.key} aria-label={sec.title}>
                <h2 className="sec-hd">{sec.title}</h2>
                <div className="t-list">
                  {sec.items.map((r) => (
                    <HomeRow key={r.key} row={r} projects={boot.projects} />
                  ))}
                </div>
              </section>
            ))
          )}
        </div>
      </div>
    </main>
  );
}
