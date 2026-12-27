import { useMemo, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { Pin, Plus, Trash2 } from 'lucide-react';
import type { BootstrapResponse, TaskSummary } from '../generated/protocol';
import { GitZshBadge } from '../components/GitZshBadge';
import { IdeOpenButton } from '../components/IdeOpenButton';
import { PageHeader } from '../components/PageHeader';
import { StatusMark } from '../components/StatusMark';
import { WorkbenchIcon } from '../components/WorkbenchIcon';
import { useProjectTasks } from '../hooks/queries';
import { api, errMsg } from '../lib/api';
import {
  displayMarkRank,
  indexInboxByTask,
  relTime,
  rootSessionMark,
  taskTitle,
  type SessionMark,
} from '../lib/format';
import { navigate, paths, type ProjectTab } from '../lib/router';
import { useResting, toast, useWorkbenchStore } from '../store/useWorkbenchStore';
import { ProjectSettingsTab } from './ProjectSettingsTab';

function ThreadRow({ t, mark }: { t: TaskSummary; mark: SessionMark }) {
  return (
    <button type="button" className="srow" onClick={() => navigate(paths.session(t.taskId))}>
      <span className="t">{taskTitle(t)}</span>
      {mark ? <StatusMark mark={mark} /> : <span className="st">{relTime(t.updatedAt)}</span>}
    </button>
  );
}

export function ProjectPage({ boot, projectId, tab }: { boot: BootstrapResponse; projectId: string; tab: ProjectTab }) {
  const qc = useQueryClient();
  const project = boot.projects.find((p) => p.projectId === projectId);
  const isPinned = useWorkbenchStore((s) => Boolean(s.pinnedProjects[projectId]));
  const toggleProjectPinned = useWorkbenchStore((s) => s.toggleProjectPinned);
  const [threadScope, setThreadScope] = useState<'active' | 'archived'>('active');
  const resting = useResting();
  const [confirmDeleteId, setConfirmDeleteId] = useState<string | null>(null);
  const tasksQ = useProjectTasks(projectId, true, 'active');
  const archivedTasksQ = useProjectTasks(projectId, tab === 'threads' && threadScope === 'archived', 'only');
  const [q, setQ] = useState('');
  const seenTasks = useWorkbenchStore((s) => s.seenTasks);

  const allTasks = useMemo(() => tasksQ.data ?? [], [tasksQ.data]);
  const threads = useMemo(() => allTasks.filter((t) => !t.parentTaskId), [allTasks]);
  const archivedThreads = useMemo(
    () => (archivedTasksQ.data ?? []).filter((t) => !t.parentTaskId),
    [archivedTasksQ.data],
  );
  const inboxByTask = useMemo(() => indexInboxByTask(boot.openInboxItems), [boot.openInboxItems]);

  const ranked = useMemo(() => {
    const k = q.trim().toLowerCase();
    const list = k ? threads.filter((t) => `${t.title} ${t.goal}`.toLowerCase().includes(k)) : threads;
    return list
      .map((t) => ({ t, mark: rootSessionMark(t, allTasks, inboxByTask, seenTasks) }))
      .sort((a, b) => displayMarkRank(a.mark) - displayMarkRank(b.mark) || b.t.updatedAt - a.t.updatedAt);
  }, [threads, allTasks, inboxByTask, seenTasks, q]);

  const filteredArchived = useMemo(() => {
    const k = q.trim().toLowerCase();
    return k
      ? archivedThreads.filter((t) => `${t.title} ${t.goal}`.toLowerCase().includes(k))
      : archivedThreads;
  }, [archivedThreads, q]);

  const invalidateProjectTasks = () => {
    void qc.invalidateQueries({ queryKey: ['project-tasks', projectId] });
    void qc.invalidateQueries({ queryKey: ['all-tasks'] });
    void qc.invalidateQueries({ queryKey: ['archived-tasks'] });
    void qc.invalidateQueries({ queryKey: ['global-artifacts'] });
    void qc.invalidateQueries({ queryKey: ['bootstrap'] });
  };

  const handleRestoreArchived = async (t: TaskSummary) => {
    try {
      await api.unarchiveTask(t.taskId);
      invalidateProjectTasks();
      toast(`已恢复「${taskTitle(t)}」`);
    } catch (e) {
      toast(errMsg(e), 'err');
    }
  };

  const handleDeleteArchived = async (t: TaskSummary) => {
    try {
      await api.deleteTask(t.taskId);
      setConfirmDeleteId(null);
      invalidateProjectTasks();
      toast(`已永久删除「${taskTitle(t)}」`);
    } catch (e) {
      toast(errMsg(e), 'err');
    }
  };

  const markedRows = ranked.filter((r) => r.mark !== null);
  const restingRows = ranked.filter((r) => r.mark === null);

  if (!project) {
    return (
      <main className="main">
        <PageHeader mobileBack={{ label: '返回总览', onClick: () => navigate(paths.home()) }}>
          <span className="ttl">项目</span>
        </PageHeader>
        <div className="empty">项目不存在或已归档</div>
      </main>
    );
  }

  const isPureFolder =
    (project.parts?.length ?? 0) > 0 && project.parts!.every((pt) => pt.kind === 'folder');
  const firstGitLoc = project.parts?.find((pt) => pt.kind === 'git')?.locations?.[0];

  return (
    <main className="main">
      <PageHeader mobileBack={{ label: '返回总览', onClick: () => navigate(paths.home()) }}>
        <div className="crumb">
          <span className="c0">项目</span>
          <span className="sep">/</span>
          <span className="c1">{project.displayName}</span>
        </div>
      </PageHeader>
      <div className="page-scroll">
        <div className="page">
          <div className="phead">
            <div style={{ minWidth: 0 }}>
              <h1>{project.displayName}</h1>
              <div className="meta">
                {!isPureFolder && project.repoIdentity && !project.repoIdentity.startsWith('folder:') && (
                  <span className="mono">{project.repoIdentity}</span>
                )}
                {!isPureFolder && (
                  <GitZshBadge
                    runtime={firstGitLoc?.runtime}
                    fallbackBranch={project.defaultBranch}
                    isGit
                  />
                )}
                {isPureFolder && project.parts?.[0]?.locations?.[0]?.absPath && (
                  <span className="mono">{project.parts[0].locations[0].absPath}</span>
                )}
              </div>
            </div>
            <div className="r">
              <button
                type="button"
                className={`btn ghost ${isPinned ? 'on' : ''}`}
                title={isPinned ? '取消侧栏置顶' : '置顶在侧栏（无会话时也常驻显示）'}
                aria-pressed={isPinned}
                onClick={() => toggleProjectPinned(project.projectId)}
              >
                <Pin size={12.5} strokeWidth={1.6} fill={isPinned ? 'currentColor' : 'none'} />
                {isPinned ? '已置顶' : '置顶'}
              </button>
              <button
                type="button"
                className="btn ghost"
                onClick={() => navigate(paths.newThread('project', project.projectId))}
              >
                <Plus size={13} strokeWidth={1.6} /> 新线程
              </button>
              <IdeOpenButton
                project={project}
                machines={boot.machines}
                hubCurrentMachineId={boot.setup?.currentMachineId}
              />
            </div>
          </div>

          <div className="tabs" role="tablist">
            <button
              type="button"
              role="tab"
              aria-selected={tab === 'threads'}
              className={tab === 'threads' ? 'on' : ''}
              onClick={() => navigate(paths.project(projectId, 'threads'))}
            >
              会话
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={tab === 'settings'}
              className={tab === 'settings' ? 'on' : ''}
              onClick={() => navigate(paths.project(projectId, 'settings'))}
            >
              设置
            </button>
            {tab === 'threads' && threads.length > 10 && (
              <span className="sp">
                <input
                  className="field"
                  placeholder="搜索会话…"
                  value={q}
                  onChange={(e) => setQ(e.target.value)}
                  aria-label="搜索会话"
                />
              </span>
            )}
          </div>

          {tab === 'threads' && (
            <>
              <div className="proj-scope-bar">
                <div className="proj-scope-seg" role="tablist" aria-label="会话状态筛选">
                  <button
                    type="button"
                    role="tab"
                    aria-selected={threadScope === 'active'}
                    className={threadScope === 'active' ? 'on' : ''}
                    onClick={() => setThreadScope('active')}
                  >
                    活跃{threads.length > 0 ? ` (${threads.length})` : ''}
                  </button>
                  <button
                    type="button"
                    role="tab"
                    aria-selected={threadScope === 'archived'}
                    className={threadScope === 'archived' ? 'on' : ''}
                    onClick={() => setThreadScope('archived')}
                  >
                    已归档{archivedThreads.length > 0 ? ` (${archivedThreads.length})` : ''}
                  </button>
                </div>
              </div>

              {threadScope === 'active' ? (
                tasksQ.isLoading ? (
                  <div className="quiet">载入会话…</div>
                ) : ranked.length === 0 ? (
                  <div className="quiet">{q ? '没有匹配的会话' : '这个项目还没有会话'}</div>
                ) : (
                  <>
                    {markedRows.map(({ t, mark }) => (
                      <ThreadRow key={t.taskId} t={t} mark={mark} />
                    ))}
                    {markedRows.length > 0 && restingRows.length > 0 && <div className="home-sep" role="separator" />}
                    {restingRows.map(({ t, mark }) => (
                      <ThreadRow key={t.taskId} t={t} mark={mark} />
                    ))}
                  </>
                )
              ) : archivedTasksQ.isLoading ? (
                <div className="quiet">载入已归档会话…</div>
              ) : filteredArchived.length === 0 ? (
                <div className="quiet">{q ? '没有匹配的已归档会话' : '该项目还没有已归档会话'}</div>
              ) : (
                <div className="arch-list">
                  {filteredArchived.map((t) => {
                    const confirming = confirmDeleteId === t.taskId;
                    return (
                      <div className="arch-row" key={t.taskId}>
                        <button
                          type="button"
                          className="arch-row-main"
                          onClick={() => navigate(paths.session(t.taskId))}
                        >
                          <span className="arch-row-title ell">{taskTitle(t)}</span>
                          <span className="arch-row-time faint">
                            归档于 {relTime(t.archivedAt ?? t.updatedAt)}
                          </span>
                        </button>
                        <div className="arch-row-acts" inert={resting}>
                          <button
                            type="button"
                            className="btn ghost sm"
                            onClick={() => void handleRestoreArchived(t)}
                          >
                            <WorkbenchIcon name="ArchiveRestore" size={12.5} /> 恢复
                          </button>
                          {confirming ? (
                            <>
                              <button
                                type="button"
                                className="btn ghost sm bad-t"
                                onClick={() => void handleDeleteArchived(t)}
                              >
                                确认删除
                              </button>
                              <button
                                type="button"
                                className="btn ghost sm"
                                onClick={() => setConfirmDeleteId(null)}
                              >
                                取消
                              </button>
                            </>
                          ) : (
                            <button
                              type="button"
                              className="ib bad-t"
                              title="永久删除"
                              aria-label="永久删除"
                              onClick={() => setConfirmDeleteId(t.taskId)}
                            >
                              <Trash2 size={13} strokeWidth={1.6} />
                            </button>
                          )}
                        </div>
                      </div>
                    );
                  })}
                </div>
              )}
            </>
          )}

          {tab === 'settings' && <ProjectSettingsTab boot={boot} project={project} />}
        </div>
      </div>
    </main>
  );
}
