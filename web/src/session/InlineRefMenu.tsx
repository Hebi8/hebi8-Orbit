import { useEffect, useRef } from 'react';
import { Check } from 'lucide-react';
import type { ProjectView, TaskSummary } from '../generated/protocol';
import { projectLabelForTask } from '../components/TaskRefPicker';
import { relTime, taskTitle } from '../lib/format';

export type InlineRefOption = {
  kind: 'task';
  key: string;
  task: TaskSummary;
  projectLabel: string;
  checked: boolean;
  disabled: boolean;
};

export function buildInlineRefOptions({
  query,
  tasks,
  selectedIds,
  currentTaskId,
  projects,
  hideTasks = false,
}: {
  query: string;
  tasks?: readonly TaskSummary[];
  selectedIds: readonly string[];
  currentTaskId?: string;
  projects?: readonly ProjectView[];
  hideTasks?: boolean;
}): InlineRefOption[] {
  if (hideTasks) return [];
  const q = query.trim().toLowerCase();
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
  return matchedTasks.map((task) => {
    const checked = selectedIds.includes(task.taskId);
    return {
      kind: 'task',
      key: `task:${task.taskId}`,
      task,
      projectLabel: projectLabelForTask(task, projects),
      checked,
      disabled: !checked && selectedIds.length >= 6,
    };
  });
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

  return (
    <div className="slash-command-menu inline-ref-menu" role="listbox" aria-label="引用对话上下文">
      {loading && options.length === 0 && (
        <div className="inline-ref-empty">载入对话列表…</div>
      )}
      {!loading && options.length === 0 && (
        <div className="inline-ref-empty">{query.trim() ? '没有匹配的对话' : '没有可引用的对话'}</div>
      )}
      {options.length > 0 && (
        <div className="inline-ref-sec">
          <span>引用对话上下文</span>
          <span className="faint mono">{selectedCount}/6</span>
        </div>
      )}
      {options.map((opt, index) => {
        const isSelected = index === clampedSelected;
        return (
          <button
            key={opt.key}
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
        );
      })}
    </div>
  );
}
