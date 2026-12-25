import { useEffect, useMemo, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import {
  ArrowDownWideNarrow,
  Search,
  Trash2,
  X,
} from 'lucide-react';
import { WorkbenchIcon } from '../components/WorkbenchIcon';
import type { BootstrapResponse, TaskSummary } from '../generated/protocol';
import { ChoiceMenu } from '../components/ChoiceMenu';
import { PageHeader } from '../components/PageHeader';
import { useArchivedTasks } from '../hooks/queries';
import { api, errMsg } from '../lib/api';
import { PA_PROJECT_ID, SCRATCH_PROJECT_ID, cleanMachineName, isVirtualProject, relTime, taskTitle } from '../lib/format';
import { navigate, paths } from '../lib/router';
import { useResting, toast } from '../store/useWorkbenchStore';

type ArchivedSortKey = 'archived_desc' | 'active_desc' | 'title_asc';

const SORT_OPTIONS: { id: ArchivedSortKey; serverSort: 'archived_at' | 'updated_at' | 'title'; label: string }[] = [
  { id: 'archived_desc', serverSort: 'archived_at', label: '最近归档' },
  { id: 'active_desc', serverSort: 'updated_at', label: '最近活跃' },
  { id: 'title_asc', serverSort: 'title', label: '按名称' },
];

export function ArchivedPage({ boot }: { boot: BootstrapResponse }) {
  const qc = useQueryClient();
  const [search, setSearch] = useState('');
  const [debouncedSearch, setDebouncedSearch] = useState('');
  const [projectFilter, setProjectFilter] = useState('');
  const [sortBy, setSortBy] = useState<ArchivedSortKey>('archived_desc');
  const [machineFilter, setMachineFilter] = useState('');
  const resting = useResting();
  const [confirmDeleteId, setConfirmDeleteId] = useState<string | null>(null);

  useEffect(() => {
    const t = window.setTimeout(() => setDebouncedSearch(search.trim()), 150);
    return () => window.clearTimeout(t);
  }, [search]);

  const activeSortOpt = SORT_OPTIONS.find((o) => o.id === sortBy) ?? SORT_OPTIONS[0];

  // Filters apply before LIMIT. The menu counts always cover the full top-level archive.
  const archivedQ = useArchivedTasks({
    projectId: projectFilter || undefined,
    machineId: machineFilter || undefined,
    q: debouncedSearch || undefined,
    sort: activeSortOpt.serverSort,
    limit: 200,
  });

  const projectNames = useMemo(() => {
    const map = new Map<string, string>();
    map.set(SCRATCH_PROJECT_ID, '自由对话');
    map.set(PA_PROJECT_ID, 'Hebi8');
    for (const p of boot.projects) {
      if (p.projectId === SCRATCH_PROJECT_ID) {
        map.set(p.projectId, '自由对话');
      } else if (p.projectId === PA_PROJECT_ID) {
        map.set(p.projectId, 'Hebi8');
      } else {
        map.set(p.projectId, p.displayName);
      }
    }
    return map;
  }, [boot.projects]);

  const tasks = useMemo(
    () => (archivedQ.data?.tasks ?? []).filter((t) => !t.parentTaskId),
    [archivedQ.data?.tasks],
  );
  const serverProjectCounts = archivedQ.data?.projectCounts;
  const totalArchivedCount = archivedQ.data?.totalCount ?? tasks.length;

  const projectOptions = useMemo(() => {
    const counts = new Map<string, number>();
    if (serverProjectCounts) {
      for (const [pid, cnt] of Object.entries(serverProjectCounts)) {
        counts.set(pid, cnt);
      }
    } else {
      for (const t of tasks) {
        counts.set(t.projectId, (counts.get(t.projectId) ?? 0) + 1);
      }
    }
    const opts: { id: string; label: string; count: number }[] = [
      { id: '', label: '全部项目', count: totalArchivedCount },
    ];
    const added = new Set<string>();
    for (const p of boot.projects) {
      if (p.archived || isVirtualProject(p.projectId)) continue;
      added.add(p.projectId);
      opts.push({
        id: p.projectId,
        label: p.displayName,
        count: counts.get(p.projectId) ?? 0,
      });
    }
    if ((counts.get(SCRATCH_PROJECT_ID) ?? 0) > 0) {
      added.add(SCRATCH_PROJECT_ID);
      opts.push({
        id: SCRATCH_PROJECT_ID,
        label: '自由对话',
        count: counts.get(SCRATCH_PROJECT_ID) ?? 0,
      });
    }
    if ((counts.get(PA_PROJECT_ID) ?? 0) > 0) {
      added.add(PA_PROJECT_ID);
      opts.push({
        id: PA_PROJECT_ID,
        label: 'Hebi8',
        count: counts.get(PA_PROJECT_ID) ?? 0,
      });
    }
    for (const [pid, count] of counts.entries()) {
      if (added.has(pid)) continue;
      opts.push({
        id: pid,
        label: projectNames.get(pid) ?? pid,
        count,
      });
    }
    return opts;
  }, [serverProjectCounts, totalArchivedCount, tasks, boot.projects, projectNames]);

  const machineCounts = archivedQ.data?.machineCounts;
  const machineOptions = useMemo(() => {
    const names = new Map(boot.machines.map((m) => [m.machineId, m.displayAlias || cleanMachineName(m)]));
    for (const id of Object.keys(machineCounts ?? {})) {
      if (!names.has(id)) names.set(id, id);
    }
    return [
      { id: '', label: '全部机器', count: totalArchivedCount },
      ...Array.from(names, ([id, label]) => ({ id, label, count: machineCounts?.[id] ?? 0 })),
    ];
  }, [boot.machines, machineCounts, totalArchivedCount]);
  const machineName = machineOptions.find((o) => o.id === machineFilter)?.label ?? machineFilter;

  const invalidateAll = (projectId?: string) => {
    void qc.invalidateQueries({ queryKey: ['archived-tasks'] });
    void qc.invalidateQueries({ queryKey: ['all-tasks'] });
    void qc.invalidateQueries({ queryKey: ['bootstrap'] });
    void qc.invalidateQueries({ queryKey: ['global-artifacts'] });
    if (projectId) {
      void qc.invalidateQueries({ queryKey: ['project-tasks', projectId] });
    } else {
      void qc.invalidateQueries({ queryKey: ['project-tasks'] });
    }
  };

  const restoreMut = useMutation({
    mutationFn: (task: TaskSummary) => api.unarchiveTask(task.taskId).then(() => task),
    onSuccess: (task) => {
      invalidateAll(task.projectId);
      toast(`已恢复「${taskTitle(task)}」`);
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });

  const deleteMut = useMutation({
    mutationFn: (task: TaskSummary) => api.deleteTask(task.taskId).then(() => task),
    onSuccess: (task) => {
      setConfirmDeleteId(null);
      invalidateAll(task.projectId);
      toast(`已永久删除「${taskTitle(task)}」`);
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });

  return (
    <main className="main">
      <PageHeader
        mobileBack={{ label: '返回总览', onClick: () => navigate(paths.home()) }}
        right={
          !archivedQ.isLoading ? (
            <span className="faint no-mobile" style={{ fontSize: 11.5, marginRight: 6 }}>
              共 {totalArchivedCount} 条
            </span>
          ) : undefined
        }
      >
        <span className="ttl">已归档</span>
      </PageHeader>
      <div className="page-scroll">
        <div className="page">
          <div className="arch-toolbar">
            <div className="arch-search-wrap">
              <Search size={13} strokeWidth={1.6} className="faint" />
              <input
                type="text"
                className="arch-search-in"
                placeholder="按标题搜索已归档会话…"
                value={search}
                onChange={(e) => setSearch(e.target.value)}
                aria-label="搜索已归档会话"
              />
            </div>

            <ChoiceMenu
              label="按项目筛选"
              icon={<WorkbenchIcon name="Folder" size={12.5} className="muted" />}
              value={projectFilter}
              options={projectOptions}
              onChange={setProjectFilter}
            />
            <ChoiceMenu
              label="执行机器"
              icon={<WorkbenchIcon name="Laptop" size={12.5} className="muted" />}
              value={machineFilter}
              options={machineOptions}
              onChange={setMachineFilter}
              align="right"
            />
            <ChoiceMenu
              label="排序方式"
              icon={<ArrowDownWideNarrow size={12.5} strokeWidth={1.6} className="muted" />}
              value={sortBy}
              options={SORT_OPTIONS}
              onChange={setSortBy}
              align="right"
            />
          </div>

          {(projectFilter || machineFilter) && (
            <div className="arch-chips">
              {projectFilter && (
                <button type="button" className="btn ghost sm" aria-label="清除项目筛选" onClick={() => setProjectFilter('')}>
                  <span className="ell">{projectNames.get(projectFilter) ?? projectFilter}</span><X size={12} />
                </button>
              )}
              {machineFilter && (
                <button type="button" className="btn ghost sm" aria-label="清除机器筛选" onClick={() => setMachineFilter('')}>
                  <span className="ell">{machineName}</span><X size={12} />
                </button>
              )}
            </div>
          )}

          {archivedQ.isLoading ? (
            <div className="quiet">载入已归档会话…</div>
          ) : archivedQ.isLoadingError ? (
            <div className="empty bad-t">载入失败：{errMsg(archivedQ.error)}</div>
          ) : tasks.length === 0 ? (
            <div className="quiet-alone">
              {search || projectFilter || machineFilter ? '没有匹配的已归档会话' : '还没有已归档的会话'}
            </div>
          ) : (
            <div className="arch-list">
              {tasks.map((t) => {
                const projLabel = projectNames.get(t.projectId) ?? t.projectId;
                const confirming = confirmDeleteId === t.taskId;
                const timeText =
                  sortBy === 'active_desc'
                    ? `活跃于 ${relTime(t.updatedAt)}`
                    : `归档于 ${relTime(t.archivedAt ?? t.updatedAt)}`;
                return (
                  <div className="arch-row" key={t.taskId}>
                    <button
                      type="button"
                      className="arch-row-main"
                      onClick={() => navigate(paths.session(t.taskId))}
                    >
                      <span className="arch-row-title ell">{taskTitle(t)}</span>
                      <span className="arch-row-proj">{projLabel}</span>
                      <span className="arch-row-time faint">{timeText}</span>
                    </button>
                    <div className="arch-row-acts" inert={resting}>
                      <button
                        type="button"
                        className="btn ghost sm"
                        disabled={restoreMut.isPending}
                        onClick={() => restoreMut.mutate(t)}
                      >
                        <WorkbenchIcon name="ArchiveRestore" size={12.5} /> 恢复
                      </button>
                      {confirming ? (
                        <>
                          <button
                            type="button"
                            className="btn ghost sm bad-t"
                            disabled={deleteMut.isPending}
                            onClick={() => deleteMut.mutate(t)}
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
        </div>
      </div>
    </main>
  );
}
