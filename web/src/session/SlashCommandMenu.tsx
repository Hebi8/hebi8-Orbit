import { useEffect, useRef } from 'react';
import type { AgentSlashCommand } from '../generated/protocol';

export const ORBIT_SLASH_COMMANDS: AgentSlashCommand[] = [
  { name: 'ref', description: '引用历史对话或项目线程上下文', inputHint: '[关键词]', source: 'orbit' },
  { name: 'rollover', description: '切换新底层会话并无损交接上下文', inputHint: '[交接重点]', source: 'orbit' },
];

export function matchingSlashCommands(
  value: string,
  available: readonly AgentSlashCommand[],
  options?: { hideRollover?: boolean; hideRef?: boolean },
): AgentSlashCommand[] {
  if (!value.startsWith('/') || /\s/.test(value.slice(1))) return [];
  const query = value.slice(1).toLowerCase();
  const hideRollover = Boolean(options?.hideRollover);
  const hideRef = Boolean(options?.hideRef);
  const byName = new Map<string, AgentSlashCommand>();
  const builtins = ORBIT_SLASH_COMMANDS.filter((cmd) => {
    const lower = cmd.name.toLowerCase();
    if (hideRollover && lower === 'rollover') return false;
    if (hideRef && lower === 'ref') return false;
    return true;
  });
  for (const command of [...builtins, ...available]) {
    const name = command.name.replace(/^\//, '').trim();
    if (!name) continue;
    const lower = name.toLowerCase();
    if (hideRollover && lower === 'rollover') continue;
    if (hideRef && lower === 'ref') continue;
    if (!byName.has(lower)) byName.set(lower, { ...command, name });
  }
  return [...byName.values()]
    .filter((command) => command.name.toLowerCase().includes(query))
    .sort((a, b) => {
      const ap = a.name.toLowerCase().startsWith(query) ? 0 : 1;
      const bp = b.name.toLowerCase().startsWith(query) ? 0 : 1;
      return ap - bp || a.name.localeCompare(b.name);
    });
}

export function SlashCommandMenu({ commands, selected, adapter, onSelect }: {
  commands: readonly AgentSlashCommand[];
  selected: number;
  adapter: string;
  onSelect: (command: AgentSlashCommand) => void;
}) {
  const itemRefs = useRef<(HTMLButtonElement | null)[]>([]);
  const clampedSelected = commands.length > 0 ? Math.min(Math.max(selected, 0), commands.length - 1) : 0;

  useEffect(() => {
    itemRefs.current[clampedSelected]?.scrollIntoView?.({ block: 'nearest' });
  }, [clampedSelected, commands.length]);

  if (!commands.length) return null;
  return (
    <div className="slash-command-menu" role="listbox" aria-label="斜杠命令">
      {commands.map((command, index) => (
        <button
          key={command.name}
          ref={(el) => {
            itemRefs.current[index] = el;
          }}
          type="button"
          role="option"
          aria-selected={index === clampedSelected}
          className={`slash-command-item ${index === clampedSelected ? 'is-selected' : ''}`}
          onMouseDown={(event) => event.preventDefault()}
          onClick={() => onSelect(command)}
        >
          <span className="slash-command-line"><span className="slash-command-name">/{command.name}</span>
            {command.inputHint && <span className="slash-command-hint">{command.inputHint}</span>}
            <span className="slash-command-source">{command.source === 'orbit' ? 'Orbit' : adapter || 'ACP'}</span>
          </span>
          {command.description && <span className="slash-command-description">{command.description}</span>}
        </button>
      ))}
    </div>
  );
}
