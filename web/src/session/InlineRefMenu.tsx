import { useEffect, useMemo, useRef } from 'react';
import { Check } from 'lucide-react';
import type { BoardMemberCursor, ProjectView, TaskSummary } from '../generated/protocol';
import { projectLabelForTask } from '../components/TaskRefPicker';
import { relTime, taskTitle } from '../lib/format';

export type InlineRefOption =
  | { kind: 'member'; key: string; member: BoardMemberCursor }
  | { kind: 'task'; key: string; task: TaskSummary; projectLabel: string; checked: boolean; disabled: boolean };

export function buildInlineRefOptions({
  triggerKind,
  query,
  members,
  tasks,
  selectedIds,
  currentTaskId,
  projects,
  hideTasks = false,
}: {
  triggerKind: 'at' | 'slash-ref';
  query: string;
  members?: readonly BoardMemberCursor[];
  tasks?: readonly TaskSummary[];
  selectedIds: readonly string[];
  currentTaskId?: string;
  projects?: readonly ProjectView[];
  hideTasks?: boolean;
}): InlineRefOption[] {
  const q = query.trim().toLowerCase();
  const out: InlineRefOption[] = [];

  if (triggerKind === 'at' && members && members.length > 0) {
    const seenMembers = new Set<string>();
    for (const member of members) {
      const name = member.memberName.trim();
      const workerId = (member.workerTaskId || '').trim();
      if (!name && !workerId) continue;
      const dedupeKey = workerId ? `task:${workerId}` : `name:${name.toLowerCase()}`;
      if (seenMembers.has(dedupeKey)) continue;
      if (
        q &&
        !name.toLowerCase().includes(q) &&
        !workerId.toLowerCase().includes(q) &&
        !(member.role || '').toLowerCase().includes(q)
      ) {
        continue;
      }
      seenMembers.add(dedupeKey);
      out.push({ kind: 'member', key: `member:${dedupeKey}`, member });
    }
  }

  if (!hideTasks) {
    const matchedTasks = (tasks ?? [])
      .filter((t) => t.taskId !== currentTaskId)
      .filter((t) => {
        if (!q) return true;
        const proj = projectLabelForTask(t, projects).toLowerCase();
        return (
          taskTitle(t).toLowerCase().includes(q) ||
          (t.goal || '').toLowerCase().includes(q) ||
          proj.includes(q) ||
          t.taskId.toLowerCase().includes(q)
        );
      })
      .slice(0, 24);
    for (const task of matchedTasks) {
      const checked = selectedIds.includes(task.taskId);
      out.push({
        kind: 'task',
        key: `task:${task.taskId}`,
        task,
        projectLabel: projectLabelForTask(task, projects),
        checked,
        disabled: !checked && selectedIds.length >= 6,
      });
    }
  }

  return out;
}

export function InlineRefMenu({
  options,
  selected,
  selectedCount,
  loading,
  query,
  onSelect,
}: {
  options: readonly InlineRefOption[];
  selected: number;
  selectedCount: number;
  loading?: boolean;
  query: string;
  onSelect: (option: InlineRefOption) => void;
}) {
  const itemRefs = useRef<(HTMLButtonElement | null)[]>([]);
  const clampedSelected = options.length > 0 ? Math.min(Math.max(selected, 0), options.length - 1) : 0;

  useEffect(() => {
    itemRefs.current[clampedSelected]?.scrollIntoView?.({ block: 'nearest' });
  }, [clampedSelected, options.length]);

  const firstMemberIdx = useMemo(() => options.findIndex((o) => o.kind === 'member'), [options]);
  const firstTaskIdx = useMemo(() => options.findIndex((o) => o.kind === 'task'), [options]);

  return (
    <div className="slash-command-menu inline-ref-menu" role="listbox" aria-label="引用对话或提及成员">
      {loading && options.length === 0 && (
        <div className="inline-ref-empty">载入对话列表…</div>
      )}
      {!loading && options.length === 0 && (
        <div className="inline-ref-empty">{query.trim() ? '没有匹配的对话或成员' : '没有可引用的对话'}</div>
      )}
      {options.map((opt, index) => {
        const isSelected = index === clampedSelected;
        return (
          <div key={opt.key}>
            {index === firstMemberIdx && (
              <div className="inline-ref-sec">协作成员</div>
            )}
            {index === firstTaskIdx && (
              <div className="inline-ref-sec">
                <span>引用对话上下文</span>
                <span className="faint mono">{selectedCount}/6</span>
              </div>
            )}
            {opt.kind === 'member' ? (
              <button
                ref={(el) => {
                  itemRefs.current[index] = el;
                }}
                type="button"
                role="option"
                aria-selected={isSelected}
                className={`slash-command-item inline-ref-item ${isSelected ? 'is-selected' : ''}`}
                onMouseDown={(e) => e.preventDefault()}
                onClick={() => onSelect(opt)}
              >
                <span className="slash-command-line">
                  <span className="slash-command-name">@{opt.member.memberName}</span>
                  {opt.member.role && <span className="slash-command-hint">{opt.member.role}</span>}
                  <span className="slash-command-source">成员</span>
                </span>
              </button>
            ) : (
              <button
                ref={(el) => {
                  itemRefs.current[index] = el;
                }}
                type="button"
                role="option"
                aria-selected={isSelected}
                disabled={opt.disabled}
                className={`slash-command-item inline-ref-item ${isSelected ? 'is-selected' : ''} ${opt.checked ? 'is-checked' : ''}`}
                onMouseDown={(e) => e.preventDefault()}
                onClick={() => !opt.disabled && onSelect(opt)}
              >
                <span className="slash-command-line">
                  <span className="ref-item-proj">{opt.projectLabel}</span>
                  <span className="inline-ref-ttl ell">{taskTitle(opt.task)}</span>
                  <span className="slash-command-source inline-ref-trail">
                    <span>{relTime(opt.task.updatedAt)}</span>
                    {opt.checked && <Check size={12} strokeWidth={2.2} className="ok-t" />}
                  </span>
                </span>
              </button>
            )}
          </div>
        );
      })}
    </div>
  );
}
