import { useMemo } from 'react';
import { ArrowRight, GitBranch, Pin, Plus } from 'lucide-react';
import type { BootstrapResponse } from '../generated/protocol';
import { PageHeader } from '../components/PageHeader';
import { StatusMark } from '../components/StatusMark';
import { WorkbenchIcon } from '../components/WorkbenchIcon';
import { useManyProjectTasks } from '../hooks/queries';
import {
  SCRATCH_PROJECT_ID,
  indexInboxByTask,
  isPlainFolderProject,
  isVirtualProject,
  mergeSessionMarks,
  relTime,
  rootSessionMark,
  sessionMark,
  taskTitle,
} from '../lib/format';
import { navigate, paths } from '../lib/router';
import { useWorkbenchStore } from '../store/useWorkbenchStore';

/** Project index (mobile "项目" tab); threads never expand into workers here either. */
export function ProjectsListPage({ boot }: { boot: BootstrapResponse }) {
  const seenTasks = useWorkbenchStore((s) => s.seenTasks);
  const pinnedProjects = useWorkbenchStore((s) => s.pinnedProjects);
  const toggleProjectPinned = useWorkbenchStore((s) => s.toggleProjectPinned);
  const pinnedTasks = useWorkbenchStore((s) => s.pinnedTasks);
  const toggleTaskPinned = useWorkbenchStore((s) => s.toggleTaskPinned);
  const projects = boot.projects.filter((p) => !isVirtualProject(p.projectId) && !p.archived);
  const tasksByProject = useManyProjectTasks(boot.projects);
  const scratch = (tasksByProject[SCRATCH_PROJECT_ID] ?? [])
    .filter((t) => !t.parentTaskId)
    .sort((a, b) => b.updatedAt - a.updatedAt);
  const inboxByTask = useMemo(() => indexInboxByTask(boot.openInboxItems), [boot.openInboxItems]);

  return (
    <main className="main">
      <PageHeader
        mobileBack={{ label: '返回总览', onClick: () => navigate(paths.home()) }}
        right={
          <button type="button" className="hb" onClick={() => navigate(paths.newThread())}>
            <Plus size={14} strokeWidth={1.6} /> 新建
          </button>
        }
      >
        <span className="ttl">项目与会话</span>
      </PageHeader>
      <div className="page-scroll">
        <div className="page">
          {projects.length === 0 && <div className="quiet">还没有注册项目</div>}
          {projects.map((p) => {
            const pTasks = tasksByProject[p.projectId] ?? [];
            const roots = pTasks.filter((t) => !t.parentTaskId);
            const mark = mergeSessionMarks(...roots.map((r) => rootSessionMark(r, pTasks, inboxByTask, seenTasks)));
            const isFolder = isPlainFolderProject(p);
            const isPinned = Boolean(pinnedProjects[p.projectId]);
            return (
              <div key={p.projectId} className="srow" style={{ paddingRight: 6 }}>
                <button
                  type="button"
                  className={`ib ${isPinned ? 'on' : ''}`}
                  title={isPinned ? `取消置顶 ${p.displayName}` : `置顶 ${p.displayName}（在侧栏常驻显示）`}
                  aria-label={isPinned ? `取消置顶 ${p.displayName}` : `置顶 ${p.displayName}`}
                  aria-pressed={isPinned}
                  onClick={() => toggleProjectPinned(p.projectId)}
                >
                  <Pin size={13} strokeWidth={1.6} fill={isPinned ? 'currentColor' : 'none'} />
                </button>
                <button
                  type="button"
                  style={{ display: 'flex', alignItems: 'center', gap: 9, flex: 1, minWidth: 0, height: '100%', textAlign: 'left' }}
                  onClick={() => navigate(paths.project(p.projectId))}
                >
                  {isFolder ? (
                    <WorkbenchIcon name="Folder" size={14} className="muted" />
                  ) : (
                    <GitBranch size={14} strokeWidth={1.6} className="muted" />
                  )}
                  <span className="t">{p.displayName}</span>
                  <StatusMark mark={mark} />
                  <span className="go">
                    <ArrowRight size={12} strokeWidth={1.6} />
                  </span>
                </button>
              </div>
            );
          })}
          {scratch.length > 0 && (
            <div style={{ marginTop: 24 }}>
              {scratch.map((t) => {
                const mark = sessionMark(t, inboxByTask.get(t.taskId), seenTasks);
                const isPinned = Boolean(pinnedTasks[t.taskId]);
                return (
                  <div key={t.taskId} className="srow" style={{ paddingRight: 6 }}>
                    <button
                      type="button"
                      className={`ib ${isPinned ? 'on' : ''}`}
                      title={isPinned ? `取消置顶「${taskTitle(t)}」` : `置顶「${taskTitle(t)}」`}
                      aria-label={isPinned ? `取消置顶 ${taskTitle(t)}` : `置顶 ${taskTitle(t)}`}
                      aria-pressed={isPinned}
                      onClick={() => toggleTaskPinned(t.taskId)}
                    >
                      <Pin size={13} strokeWidth={1.6} fill={isPinned ? 'currentColor' : 'none'} />
                    </button>
                    <button
                      type="button"
                      style={{ display: 'flex', alignItems: 'center', gap: 9, flex: 1, minWidth: 0, height: '100%', textAlign: 'left' }}
                      onClick={() => navigate(paths.session(t.taskId))}
                    >
                      <span className="t">{taskTitle(t)}</span>
                      {mark ? <StatusMark mark={mark} /> : <span className="st">{relTime(t.updatedAt)}</span>}
                    </button>
                  </div>
                );
              })}
            </div>
          )}
        </div>
      </div>
    </main>
  );
}
