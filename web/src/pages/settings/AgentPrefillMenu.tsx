import { useEffect, useId, useLayoutEffect, useRef, useState } from 'react';
import { ChevronDown, CopyPlus, SlidersHorizontal } from 'lucide-react';
import type { GlobalAgentDefaultView, MachineView, SessionAdapter } from '../../generated/protocol';
import { effortLabel } from '../../lib/agentCaps';
import { cleanMachineName } from '../../lib/format';
import { GLOBAL_AGENT_SCOPE } from './settingsHelpers';

export function isCrossOsMachinePair(sourceOs?: string, targetOs?: string): boolean {
  const a = (sourceOs ?? '').trim().toLowerCase();
  const b = (targetOs ?? '').trim().toLowerCase();
  return Boolean(a && b && a !== b);
}

export interface PrefillSourceCandidate {
  scopeId: string;
  label: string;
  isGlobal: boolean;
  os?: string;
  defaultModel?: string;
  defaultEffort?: string;
  systemPrompt?: string;
  maxLiveWorkers?: number;
  bin?: string;
  mainCliBin?: string;
  readableEnv: Record<string, string>;
  secretEnvKeys: string[];
  crossOsBinSkipped: boolean;
  summary: string;
}

function summarizePrefillCandidate(c: {
  defaultModel?: string;
  defaultEffort?: string;
  systemPrompt?: string;
  maxLiveWorkers?: number;
  readableCount: number;
  secretCount: number;
  hasBin: boolean;
}): string {
  const parts: string[] = [];
  if (c.defaultModel) parts.push(c.defaultModel);
  if (c.defaultEffort) parts.push(effortLabel(c.defaultEffort));
  if (c.systemPrompt) parts.push('提示词');
  if (c.maxLiveWorkers && c.maxLiveWorkers > 0) parts.push(`并发 ${c.maxLiveWorkers}`);
  if (c.readableCount > 0) parts.push(`${c.readableCount} 项地址`);
  if (c.secretCount > 0) parts.push(`${c.secretCount} 项密钥`);
  if (c.hasBin) parts.push('路径');
  return parts.join(' · ');
}

export function buildPrefillSources(params: {
  targetScope: string;
  targetOs?: string;
  adapter: SessionAdapter;
  globalDefaults: Record<string, GlobalAgentDefaultView>;
  machines: readonly MachineView[];
}): PrefillSourceCandidate[] {
  const { targetScope, targetOs, adapter, globalDefaults, machines } = params;
  const sources: PrefillSourceCandidate[] = [];

  if (targetScope !== GLOBAL_AGENT_SCOPE) {
    const def = globalDefaults[adapter];
    if (def) {
      const readableEnv = { ...(def.readableEnv ?? {}) };
      const envKeys = def.envKeys ?? [];
      const secretEnvKeys = envKeys.filter((k) => !Object.prototype.hasOwnProperty.call(readableEnv, k));
      const hasAny = Boolean(
        def.defaultModel ||
          def.defaultEffort ||
          def.systemPrompt ||
          (def.maxLiveWorkers && def.maxLiveWorkers > 0) ||
          envKeys.length > 0,
      );
      if (hasAny) {
        sources.push({
          scopeId: GLOBAL_AGENT_SCOPE,
          label: '通用默认',
          isGlobal: true,
          defaultModel: def.defaultModel || undefined,
          defaultEffort: def.defaultEffort || undefined,
          systemPrompt: def.systemPrompt || undefined,
          maxLiveWorkers: def.maxLiveWorkers && def.maxLiveWorkers > 0 ? def.maxLiveWorkers : undefined,
          readableEnv,
          secretEnvKeys,
          crossOsBinSkipped: false,
          summary: summarizePrefillCandidate({
            defaultModel: def.defaultModel,
            defaultEffort: def.defaultEffort,
            systemPrompt: def.systemPrompt,
            maxLiveWorkers: def.maxLiveWorkers,
            readableCount: Object.keys(readableEnv).length,
            secretCount: secretEnvKeys.length,
            hasBin: false,
          }),
        });
      }
    }
  }

  for (const m of machines) {
    if (m.transportMode === 'ssh_outbound' || m.machineId === targetScope) continue;
    const probe = m.agents?.find((a) => a.adapter === adapter);
    if (!probe) continue;

    const overridden = new Set(probe.overriddenFields ?? []);
    const readableEnv = { ...(probe.readableEnv ?? {}) };
    const envKeys = probe.envKeys ?? [];
    const secretEnvKeys = envKeys.filter((k) => !Object.prototype.hasOwnProperty.call(readableEnv, k));

    const explicitBin = overridden.has('bin') ? (probe.bridgeBin || undefined) : undefined;
    const explicitMainCli = overridden.has('mainCliBin') ? (probe.mainCli || undefined) : undefined;
    const hasExplicitBin = Boolean(explicitBin || explicitMainCli);
    const crossOs = targetScope !== GLOBAL_AGENT_SCOPE && isCrossOsMachinePair(m.os, targetOs);
    const allowBin = targetScope !== GLOBAL_AGENT_SCOPE && !crossOs;

    const bin = allowBin ? explicitBin : undefined;
    const mainCliBin = allowBin ? explicitMainCli : undefined;
    const crossOsBinSkipped = Boolean(hasExplicitBin && crossOs);

    const hasAny = Boolean(
      probe.defaultModel ||
        probe.defaultEffort ||
        probe.systemPrompt ||
        (probe.maxLiveWorkers && probe.maxLiveWorkers > 0) ||
        envKeys.length > 0 ||
        bin ||
        mainCliBin,
    );
    if (!hasAny) continue;

    sources.push({
      scopeId: m.machineId,
      label: m.displayAlias || cleanMachineName(m),
      isGlobal: false,
      os: m.os,
      defaultModel: probe.defaultModel || undefined,
      defaultEffort: probe.defaultEffort || undefined,
      systemPrompt: probe.systemPrompt || undefined,
      maxLiveWorkers: probe.maxLiveWorkers && probe.maxLiveWorkers > 0 ? probe.maxLiveWorkers : undefined,
      bin,
      mainCliBin,
      readableEnv,
      secretEnvKeys,
      crossOsBinSkipped,
      summary: summarizePrefillCandidate({
        defaultModel: probe.defaultModel,
        defaultEffort: probe.defaultEffort,
        systemPrompt: probe.systemPrompt,
        maxLiveWorkers: probe.maxLiveWorkers,
        readableCount: Object.keys(readableEnv).length,
        secretCount: secretEnvKeys.length,
        hasBin: Boolean(bin || mainCliBin),
      }),
    });
  }

  return sources;
}

export interface AgentPrefillMenuProps {
  targetScope: string;
  sources: readonly PrefillSourceCandidate[];
  disabled?: boolean;
  onSelectSource: (source: PrefillSourceCandidate) => void;
}

export function AgentPrefillMenu({
  targetScope,
  sources,
  disabled = false,
  onSelectSource,
}: AgentPrefillMenuProps) {
  const [open, setOpen] = useState(false);
  const [alignLeft, setAlignLeft] = useState(false);
  const wrapRef = useRef<HTMLDivElement>(null);
  const triggerRef = useRef<HTMLButtonElement>(null);
  const menuRef = useRef<HTMLDivElement>(null);
  const menuId = useId();

  const isGlobalTarget = targetScope === GLOBAL_AGENT_SCOPE;
  const triggerLabel = isGlobalTarget ? '从现有机器提取预填' : '从其他配置预填';
  const isDisabled = disabled || sources.length === 0;

  useLayoutEffect(() => {
    if (!open || !menuRef.current || !wrapRef.current) return;
    const container = wrapRef.current.closest('.ag-detail');
    if (container) {
      const cRect = container.getBoundingClientRect();
      const wRect = wrapRef.current.getBoundingClientRect();
      const menuWidth = Math.max(menuRef.current.offsetWidth, 248);
      const wouldClipLeft = wRect.right - menuWidth < cRect.left + 8;
      const fitsRight = wRect.left + menuWidth <= cRect.right - 8;
      setAlignLeft(wouldClipLeft && fitsRight);
    } else {
      setAlignLeft(false);
    }
    menuRef.current.querySelector<HTMLButtonElement>('button')?.focus();
  }, [open, targetScope, sources.length]);

  useEffect(() => {
    if (!open) return;
    const close = () => setOpen(false);
    const onOutside = (e: MouseEvent) => {
      if (!wrapRef.current?.contains(e.target as Node)) close();
    };
    document.addEventListener('mousedown', onOutside);
    window.addEventListener('orbit:dismiss-popovers', close);
    return () => {
      document.removeEventListener('mousedown', onOutside);
      window.removeEventListener('orbit:dismiss-popovers', close);
    };
  }, [open]);

  const dismiss = () => {
    setOpen(false);
    triggerRef.current?.focus();
  };

  if (sources.length === 0) return null;

  return (
    <div
      ref={wrapRef}
      className="ag-prefill-wrap"
      onBlur={(e) => {
        if (e.relatedTarget && !e.currentTarget.contains(e.relatedTarget)) setOpen(false);
      }}
      onKeyDown={(e) => {
        if (e.nativeEvent.isComposing || e.keyCode === 229) return;
        if (open && e.key === 'Escape') {
          e.preventDefault();
          e.stopPropagation();
          dismiss();
          return;
        }
        if (!open || !['ArrowDown', 'ArrowUp', 'Home', 'End'].includes(e.key)) return;
        e.preventDefault();
        e.stopPropagation();
        const items = Array.from(menuRef.current?.querySelectorAll<HTMLButtonElement>('button') ?? []);
        if (items.length === 0) return;
        const cur = items.indexOf(document.activeElement as HTMLButtonElement);
        const next =
          e.key === 'Home'
            ? 0
            : e.key === 'End'
              ? items.length - 1
              : (cur + (e.key === 'ArrowDown' ? 1 : -1) + items.length) % items.length;
        items[next]?.focus();
      }}
    >
      <button
        ref={triggerRef}
        type="button"
        className="btn ghost sm"
        disabled={isDisabled}
        aria-haspopup="menu"
        aria-expanded={open}
        aria-controls={open ? menuId : undefined}
        title={sources.length === 0 ? '暂无可预填的其他配置' : triggerLabel}
        onClick={() => setOpen((v) => !v)}
      >
        <CopyPlus size={12} strokeWidth={1.7} />
        <span>{triggerLabel}</span>
        <ChevronDown size={11.5} strokeWidth={1.7} className="muted" />
      </button>

      {open && (
        <div
          ref={menuRef}
          id={menuId}
          role="menu"
          aria-label={triggerLabel}
          className={`ag-prefill-menu ${alignLeft ? 'is-left' : ''}`}
        >
          {sources.map((src) => (
            <button
              key={src.scopeId}
              type="button"
              role="menuitem"
              tabIndex={-1}
              className="ag-prefill-item"
              onClick={() => {
                onSelectSource(src);
                setOpen(false);
              }}
            >
              <div className="ag-prefill-item-top">
                <span className="ag-prefill-item-name">
                  {src.isGlobal && <SlidersHorizontal size={11.5} strokeWidth={1.7} className="muted" />}
                  <span>{src.label}</span>
                </span>
                {src.os && <span className="faint mono ag-prefill-os">{src.os}</span>}
              </div>
              <div className="ag-prefill-item-sub ell">
                {src.summary}
                {src.crossOsBinSkipped ? ' · 跨系统跳过路径' : ''}
              </div>
            </button>
          ))}
        </div>
      )}
    </div>
  );
}
