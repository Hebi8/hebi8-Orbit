// @vitest-environment happy-dom
import { act, createElement } from 'react';
import { createRoot } from 'react-dom/client';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { describe, expect, it, vi } from 'vitest';
import { nextModeOverrideAfterSend, resolveModeSelection } from '../src/lib/agentCaps';
import { api } from '../src/lib/api';
import { Composer } from '../src/session/Composer';
import { matchingSlashCommands, SlashCommandMenu } from '../src/session/SlashCommandMenu';

const acp = [
  { name: 'compact', description: 'Compress context', source: 'acp' },
  { name: 'rollback', source: 'acp' },
  { name: 'rollover', description: 'Provider duplicate', source: 'acp' },
];

const baseTask = {
  taskId: 'tsk_composer_test',
  projectId: '_scratch',
  title: 'Test Task',
  goal: 'goal',
  requiredCapability: 'primary-dev',
  preferredAdapter: 'agy',
  state: 'in_review',
  openAnnotationCount: 0,
  deliveryCount: 0,
  queuedInputCount: 0,
  workerCount: 0,
  version: 1,
  readyVersion: 1,
  createdBy: 'human',
  createdAt: 1000,
  updatedAt: 1000,
};

const agyMachine = {
  machineId: 'hub-node',
  transportMode: 'local_ws',
  status: 'online',
  adapters: ['agy', 'claude'],
  agents: [
    {
      adapter: 'agy',
      state: 'ready',
      enabled: true,
      defaultMode: 'default',
      modes: [
        { id: 'default', name: 'Default' },
        { id: 'yolo', name: 'YOLO' },
      ],
      commands: Array.from({ length: 9 }, (_, i) => ({ name: `cmd${i + 1}`, description: `Cmd ${i + 1}`, source: 'acp' })),
    },
  ],
};

describe('slash command matching', () => {
  it('shows ACP and Orbit commands, deduplicating Orbit-owned names', () => {
    const commands = matchingSlashCommands('/', acp);
    expect(commands.map((command) => command.name)).toEqual(['compact', 'ref', 'rollback', 'rollover']);
    expect(commands.find((command) => command.name === 'rollover')?.source).toBe('orbit');
    expect(commands.find((command) => command.name === 'ref')?.source).toBe('orbit');
    expect(matchingSlashCommands('/', acp, { hideRef: true }).map((c) => c.name)).toEqual([
      'compact',
      'rollback',
      'rollover',
    ]);
  });
  it('filters prefix before substring and stops after arguments', () => {
    expect(matchingSlashCommands('/ro', acp).map((command) => command.name)).toEqual(['rollback', 'rollover']);
    expect(matchingSlashCommands('/re', acp).map((command) => command.name)).toEqual(['ref']);
    expect(matchingSlashCommands('/pa', acp).map((command) => command.name)).toEqual(['compact']);
    expect(matchingSlashCommands('/compact ', acp)).toEqual([]);
    expect(matchingSlashCommands('hello /', acp)).toEqual([]);
  });
});

describe('SlashCommandMenu scrolling', () => {
  it('scrolls the selected item into view with block=nearest when >7 commands exist', async () => {
    const commands = Array.from({ length: 10 }, (_, i) => ({ name: `cmd${i + 1}`, source: 'acp' }));
    const scrollSpy = vi.fn();
    const origScroll = HTMLElement.prototype.scrollIntoView;
    HTMLElement.prototype.scrollIntoView = scrollSpy;
    const host = document.createElement('div');
    const root = createRoot(host);
    try {
      await act(async () =>
        root.render(createElement(SlashCommandMenu, { commands, selected: 8, adapter: 'agy', onSelect: () => {} })),
      );
      expect(scrollSpy).toHaveBeenCalledWith({ block: 'nearest' });
    } finally {
      await act(async () => root.unmount());
      HTMLElement.prototype.scrollIntoView = origScroll;
    }
  });
});

describe('Composer slash suppression, clamping, and persisted agy YOLO exit', () => {
  it('resolves 默认 (Default) selection out of persisted agy YOLO cleanly', () => {
    expect(resolveModeSelection('', 'yolo', { defaultMode: 'default' }, 'agy')).toBe('default');
    expect(resolveModeSelection('', ' YOLO ', undefined, 'agy')).toBe('default');
    expect(resolveModeSelection('', '', { defaultMode: 'default' }, 'agy')).toBe('');
    expect(nextModeOverrideAfterSend(' YOLO ', 'agy')).toBe('yolo');
    expect(nextModeOverrideAfterSend('yolo', 'claude')).toBe('');
  });

  it('suppresses slash menu in Swarm @worker board-chat mode', async () => {
    const qc = new QueryClient();
    const host = document.createElement('div');
    document.body.appendChild(host);
    const root = createRoot(host);
    try {
      await act(async () =>
        root.render(
          createElement(
            QueryClientProvider,
            { client: qc },
            createElement(Composer, {
              task: { ...baseTask, taskId: 'tsk_worker_slash' },
              worker: 'worker-1',
              members: [],
              editing: null,
              onEditDone: () => {},
              machines: [agyMachine],
              machineId: 'hub-node',
            }),
          ),
        ),
      );
      const ta = host.querySelector('textarea');
      await act(async () => {
        const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set;
        setter.call(ta, '/');
        ta.dispatchEvent(new Event('input', { bubbles: true }));
      });
      expect(host.querySelector('.slash-command-menu')).toBeNull();
    } finally {
      await act(async () => root.unmount());
      host.remove();
    }
  });

  it('clamps slashSelected when commands shrink asynchronously and exits persisted agy YOLO via 默认 (Default)', async () => {
    const qc = new QueryClient();
    const host = document.createElement('div');
    document.body.appendChild(host);
    const root = createRoot(host);
    const many = Array.from({ length: 8 }, (_, i) => ({ name: `alpha${i}`, source: 'acp' }));
    const few = [
      { name: 'alpha0', source: 'acp' },
      { name: 'alpha1', source: 'acp' },
    ];
    const renderComposer = (commands) =>
      createElement(
        QueryClientProvider,
        { client: qc },
        createElement(Composer, {
          task: { ...baseTask, taskId: 'tsk_yolo_exit' },
          members: [],
          editing: null,
          onEditDone: () => {},
          runtimeConfig: { mode: 'yolo' },
          commands,
          commandsAdapter: 'agy',
          machines: [agyMachine],
          machineId: 'hub-node',
        }),
      );
    try {
      await act(async () => root.render(renderComposer(many)));

      // 1. Persisted agy YOLO icon starts active; clicking top 默认 (Default) clears it immediately.
      const permBtn = host.querySelector('.perm-icon-btn');
      expect(permBtn.classList.contains('is-yolo')).toBe(true);
      await act(async () => permBtn.click());
      const menuItems = document.body.querySelectorAll('.perm-pop-item');
      expect(menuItems.length).toBeGreaterThan(0);
      await act(async () => menuItems[0].click());
      expect(host.querySelector('.perm-icon-btn').classList.contains('is-yolo')).toBe(false);

      // 2. Open slash menu with 8 commands, arrow down 5 times, then shrink list asynchronously to 2 (+2 orbit builtins ref & rollover = 4).
      const ta = host.querySelector('textarea');
      await act(async () => {
        const setter = Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set;
        setter.call(ta, '/');
        ta.dispatchEvent(new Event('input', { bubbles: true }));
      });
      for (let i = 0; i < 5; i++) {
        await act(async () => {
          ta.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true, cancelable: true }));
        });
      }
      await act(async () => root.render(renderComposer(few)));
      // Clamped to last item (index 3 out of 4: alpha0, alpha1, ref, rollover); pressing ArrowUp must move to index 2 (NOT no-op!).
      await act(async () => {
        ta.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowUp', bubbles: true, cancelable: true }));
      });
      const options = [...host.querySelectorAll('.slash-command-item')];
      expect(options.length).toBe(4);
      expect(options[2].classList.contains('is-selected')).toBe(true);
    } finally {
      await act(async () => root.unmount());
      host.remove();
    }
  });
});

it('loads only the selected machine catalog on slash when the timeline has no commands', async () => {
  const machine = { ...agyMachine, agents: agyMachine.agents.map((a) => ({ ...a, commands: undefined })) };
  const catalog = vi.spyOn(api, 'listMachines').mockResolvedValue([
    { ...machine, machineId: 'aux-node', agents: [{ ...machine.agents[0], commands: [{ name: 'wrong-machine' }] }] },
    agyMachine,
  ]);
  const qc = new QueryClient();
  const host = document.createElement('div');
  const root = createRoot(host);
  const render = (commands) => act(async () => root.render(createElement(QueryClientProvider, { client: qc },
    createElement(Composer, {
      task: { ...baseTask, taskId: 'catalog-test' }, members: [], editing: null, onEditDone: () => {},
      machineId: 'hub-node', machines: [machine], commands,
    }))));
  const input = (text) => act(async () => {
    const textarea = host.querySelector('textarea');
    Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, 'value').set.call(textarea, text);
    textarea.dispatchEvent(new Event('input', { bubbles: true }));
  });
  try {
    await render(undefined);
    await input('ordinary text');
    expect(catalog).not.toHaveBeenCalled();
    await input('/');
    await vi.waitFor(() => expect(host.textContent).toContain('/cmd1'));
    expect(host.textContent).not.toContain('/wrong-machine');
    await input('text');
    await input('/');
    expect(catalog).toHaveBeenCalledTimes(1);
    await render([{ name: 'timeline-command' }]);
    expect(host.textContent).toContain('/timeline-command');
    expect(host.textContent).not.toContain('/cmd1');
  } finally {
    await act(async () => root.unmount());
    qc.clear();
    catalog.mockRestore();
  }
});
