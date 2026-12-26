import { useEffect, useMemo, useRef } from 'react';
import { Check } from 'lucide-react';
import type { ProjectView, TaskSummary } from '../generated/protocol';
import { projectLabelForTask } from '../components/TaskRefPicker';
import { relTime, taskTitle } from '../lib/format';
import { normalizeMCPNames } from '../lib/mcp';

export type InlineRefOption =
  | { kind: 'mcp'; key: string; mcpName: string; attached: boolean }
  | { kind: 'task'; key: string; task: TaskSummary; projectLabel: string; checked: boolean; disabled: boolean };

export function buildInlineRefOptions({
  query,
  triggerKind = 'at',
  availableMcps,
  attachedMcps,
  tasks,
  selectedIds,
  currentTaskId,
  projects,
  hideTasks = false,
  hideMcps = false,
}: {
  query: string;
  triggerKind?: 'at' | 'slash-ref';
  availableMcps?: readonly string[];
  attachedMcps?: readonly string[];
  tasks?: readonly TaskSummary[];
  selectedIds: readonly string[];
  currentTaskId?: string;
  projects?: readonly ProjectView[];
  hideTasks?: boolean;
  hideMcps?: boolean;
}): InlineRefOption[] {
  if (hideTasks && hideMcps) return [];
  const q = query.trim().toLowerCase();
  const out: InlineRefOption[] = [];
  const normAvailableMcps = hideMcps ? [] : normalizeMCPNames(availableMcps);
  const attachedSet = new Set(normalizeMCPNames(attachedMcps));

  if (triggerKind === 'at' && q.startsWith('mcp:')) {
    const suffix = q.slice(4).trim();
    for (const mcpName of normAvailableMcps) {
      if (suffix && !mcpName.toLowerCase().includes(suffix)) continue;
      out.push({
        kind: 'mcp',
        key: `mcp:${mcpName}`,
        mcpName,
        attached: attachedSet.has(mcpName),
      });
    }
    return out;
  }

  if (triggerKind === 'at' && normAvailableMcps.length > 0) {
    for (const mcpName of normAvailableMcps) {
      if (q && !mcpName.toLowerCase().includes(q)) continue;
      out.push({
        kind: 'mcp',
        key: `mcp:${mcpName}`,
        mcpName,
        attached: attachedSet.has(mcpName),
      });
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
  availableMcpCount = 0,
  onSelect,
}: {
  options: readonly InlineRefOption[];
  selected: number;
  selectedCount: number;
  loading?: boolean;
  query: string;
  availableMcpCount?: number;
  onSelect: (option: InlineRefOption) => void;
}) {
  const itemRefs = useRef<(HTMLButtonElement | null)[]>([]);
  const clampedSelected = options.length > 0 ? Math.min(Math.max(selected, 0), options.length - 1) : 0;

  useEffect(() => {
    itemRefs.current[clampedSelected]?.scrollIntoView?.({ block: 'nearest' });
  }, [clampedSelected, options.length]);

  const firstMcpIdx = useMemo(() => options.findIndex((o) => o.kind === 'mcp'), [options]);
  const firstTaskIdx = useMemo(() => options.findIndex((o) => o.kind === 'task'), [options]);
  const isMcpQuery = query.trim().toLowerCase().startsWith('mcp:');

  return (
    <div className="slash-command-menu inline-ref-menu" role="listbox" aria-label="引用对话上下文或挂载 MCP">
      {loading && !isMcpQuery && options.length === 0 && (
        <div className="inline-ref-empty">载入对话列表…</div>
      )}
      {(!loading || isMcpQuery) && options.length === 0 && (
        <div className="inline-ref-empty">
          {isMcpQuery
            ? availableMcpCount === 0
              ? '当前节点未配置可选 MCP（~/.config/hebi8-orbit/mcp.json）'
              : '没有匹配的 MCP'
            : query.trim()
              ? '没有匹配的对话或 MCP'
              : '没有可引用的对话'}
        </div>
      )}
      {options.map((opt, index) => {
        const isSelected = index === clampedSelected;
        return (
          <div key={opt.key}>
            {index === firstMcpIdx && (
              <div className="inline-ref-sec">注入 MCP</div>
            )}
            {index === firstTaskIdx && (
              <div className="inline-ref-sec">
                <span>引用对话上下文</span>
                <span className="faint mono">{selectedCount}/6</span>
              </div>
            )}
            {opt.kind === 'mcp' ? (
              <button
                ref={(el) => {
                  itemRefs.current[index] = el;
                }}
                type="button"
                role="option"
                aria-selected={isSelected}
                data-inline-ref-kind="mcp"
                data-mcp-name={opt.mcpName}
                className={`slash-command-item inline-ref-item ${isSelected ? 'is-selected' : ''} ${opt.attached ? 'is-checked' : ''}`}
                onMouseDown={(e) => e.preventDefault()}
                onClick={() => onSelect(opt)}
              >
                <span className="slash-command-line">
                  <span className="slash-command-name mono">@mcp:{opt.mcpName}</span>
                  <span className="slash-command-source inline-ref-trail">
                    <span>{opt.attached ? '已挂载' : 'MCP'}</span>
                    {opt.attached && <Check size={12} strokeWidth={2.2} className="ok-t" />}
                  </span>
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
                data-inline-ref-kind="task"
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
