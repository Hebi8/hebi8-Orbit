import { useCallback, useContext, useEffect, useLayoutEffect, useRef, useState } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { ChevronDown, Search } from 'lucide-react';
import { PageHeader } from '../components/PageHeader';
import { ChoiceMenu } from '../components/ChoiceMenu';
import type { BootstrapResponse, BusWakeGateView, WorkspacePresence } from '../generated/protocol';
import { WorkspaceReady, busScope, useBusBackplane, useBusQuery } from '../hooks/queries';
import { api, workOffline } from '../lib/api';
import { useImeGuard } from '../lib/ime';
import { navigate, paths, pipelineViews, type PipelineView } from '../lib/router';
import { useResting, useWorkbenchStore } from '../store/useWorkbenchStore';
import { Listeners } from './pipelines/Listeners';
import { Backplane } from './pipelines/Backplane';
import { Attention } from './pipelines/Attention';
import { Runs } from './pipelines/Runs';
import {
  Editor, Field, PipelineContext, QueryNote, presenceLabels, presenceOptions, useAction,
  usePendingWrites, usePipeline,
} from './pipelines/shared';
import './pipelines/pipelines.css';

function Presence({ presence, gates }: { presence: WorkspacePresence; gates: BusWakeGateView[] }) {
  const { boot, locked } = usePipeline();
  const qc = useQueryClient();
  const action = useAction();
  const [open, setOpen] = useState(false);
  const [draft, setDraft] = useState<{ status: WorkspacePresence['status']; note: string }>();
  const wrap = useRef<HTMLDivElement>(null);
  const trigger = useRef<HTMLButtonElement>(null);
  const close = () => {
    setOpen(false);
    setDraft(undefined);
    action.setError('');
  };
  useEffect(() => {
    if (!open) return;
    const dismiss = (e: MouseEvent) => { if (!wrap.current?.contains(e.target as Node)) setOpen(false); };
    const hide = () => setOpen(false);
    document.addEventListener('mousedown', dismiss);
    window.addEventListener('orbit:dismiss-popovers', hide);
    return () => {
      document.removeEventListener('mousedown', dismiss);
      window.removeEventListener('orbit:dismiss-popovers', hide);
    };
  }, [open]);
  const affected = gates.filter((g) => g.state === 'armed' &&
    g.notDuringPresence.includes(presence.status) !== g.notDuringPresence.includes(draft?.status ?? presence.status));
  const ready = affected.filter((g) => g.notDuringPresence.includes(presence.status)
    && g.requiredFacts.every((f) => Object.hasOwn(g.satisfiedFacts, f)));
  return (
    <div ref={wrap} className="pipe-presence" onKeyDown={(e) => {
      if (e.key === 'Escape' && !e.nativeEvent.isComposing && e.keyCode !== 229) {
        close();
        trigger.current?.focus();
      }
    }}>
      <button ref={trigger} className="btn" type="button" aria-expanded={open} aria-haspopup="dialog"
        title={presence.note} aria-label={`工作区状态 · ${presenceLabels[presence.status]}`} disabled={locked}
        onClick={() => {
          setOpen(!open);
          if (!draft) setDraft({ status: presence.status, note: presence.note ?? '' });
        }}>{presenceLabels[presence.status]}<ChevronDown size={12} /></button>
      {open && draft && <div role="dialog" aria-label="工作区状态" className="pipe-pop">
        <Editor title="工作区状态" action={action} onCancel={close} onSubmit={() => {
          if (Array.from(draft.note).length > 400) return action.setError('备注最多 400 字');
          void action.run(() => api.updateBusPresence(draft), (saved) => {
            qc.setQueryData([...busScope(boot), 'presence'], saved);
            close();
          });
        }}>
          <ChoiceMenu label="选择工作区状态" value={draft.status} options={presenceOptions}
            onChange={(status) => setDraft({ ...draft, status })} />
          <Field label="备注" wide>
            <textarea aria-label="状态备注" rows={3} value={draft.note}
              onChange={(e) => setDraft({ ...draft, note: e.target.value })} />
          </Field>
          <div className="pipe-note pipe-wide" aria-live="polite">
            影响 {affected.length} 条待触发规则 · 可能立即放行 {ready.length} 条
          </div>
        </Editor>
      </div>}
    </div>
  );
}

const searchHints: Record<PipelineView, string> = {
  attention: '查找会话、来源或错误', listeners: '查找定时、来源或条件',
  runs: '查找触发原因、目标或结果', backplane: '查找机器、信箱或事件',
};
type PageProps = { boot: BootstrapResponse; view: PipelineView };

export function PipelinesPage(props: PageProps) {
  return <Workbench key={JSON.stringify(busScope(props.boot))} {...props} />;
}

function Workbench({ boot, view }: PageProps) {
  const [settled, setSettled] = useState(true);
  const [filters, setFilters] = useState({ attention: '', listeners: '', runs: '', backplane: '' });
  const [jump, setJump] = useState<{ view: PipelineView; id: string }>();
  const onJumped = useCallback(() => setJump(undefined), []);
  const pending = usePendingWrites();
  const scroll = useRef<HTMLDivElement>(null);
  const offsets = useRef({ attention: 0, listeners: 0, runs: 0, backplane: 0 });
  const tabs = useRef<HTMLDivElement>(null);
  const previous = useRef(view);
  const ime = useImeGuard();
  const rest = useResting();
  const disconnected = useWorkbenchStore(workOffline);
  const offline = !useContext(WorkspaceReady) || disconnected;
  const includeHistory = view === 'runs' && settled;
  const normal = useBusBackplane(boot, !includeHistory, view !== 'listeners');
  const history = useBusBackplane(boot, includeHistory, true, true);
  const query = includeHistory ? history : normal;
  const projection = includeHistory && history.data ? history : normal;
  const sample = projection.data;
  const presenceQuery = useBusQuery([...busScope(boot), 'presence'], api.getBusPresence, view === 'listeners');
  const presence = view !== 'listeners' || (sample && sample.presence.updatedAt > (presenceQuery.data?.updatedAt ?? 0))
    ? sample?.presence : presenceQuery.data ?? sample?.presence;
  const rss = useBusQuery([...busScope(boot), 'rss'], api.listBusRSS,
    view === 'listeners' || (view === 'attention' && !!sample?.counts.rssFailing));
  const github = useBusQuery([...busScope(boot), 'github'], api.listBusGitHub,
    view === 'listeners' || (view === 'attention' && !!sample?.counts.githubFailing));
  const status = sample?.busStatus;
  const reason = rest ? '夜间静默 · 只读' : offline ? '连接中断 · 只读'
    : status?.fenced ? '交接中 · 围栏只读' : status && !status.enabled ? '总线未启用'
    : (status && !status.healthy) || query.isError ? '总线暂不可达' : '';
  const locked = !status || !!reason;

  useLayoutEffect(() => {
    if (previous.current === view) return;
    previous.current = view;
    if (scroll.current) scroll.current.scrollTop = offsets.current[view];
    tabs.current?.querySelector<HTMLButtonElement>('[aria-selected=true]')?.focus({ preventScroll: true });
    window.dispatchEvent(new Event('orbit:dismiss-popovers'));
  }, [view]);
  const reveal = (next: PipelineView, id: string, search = '') => {
    offsets.current[next] = 0;
    setFilters((s) => ({ ...s, [next]: search }));
    setJump(id ? { view: next, id } : undefined);
    navigate(paths.pipelines(next));
  };
  const changeTab = (next: PipelineView) => {
    setJump(undefined);
    navigate(paths.pipelines(next));
  };
  return (
    <PipelineContext.Provider value={{ boot, view, sample, locked, offline, pending, disabled: status?.enabled === false }}>
      <main className="main pipelines">
        <PageHeader
          className="pipelines-header"
          mobileBack={{ label: '返回总览', onClick: () => navigate(paths.home()) }}
          right={<>
          {presence && <Presence presence={presence} gates={sample?.wakeGates ?? []} />}
          <div className="pipe-tabs" ref={tabs} role="tablist" aria-label="管道视角" onKeyDown={(e) => {
            if (ime.isImeEnter(e) || !['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(e.key)) return;
            e.preventDefault();
            const position = pipelineViews.findIndex(([id]) => id === view);
            const count = pipelineViews.length;
            const index = e.key === 'Home' ? 0 : e.key === 'End' ? count - 1
              : (position + (e.key === 'ArrowLeft' ? -1 : 1) + count) % count;
            changeTab(pipelineViews[index][0]);
          }}>
            {pipelineViews.map(([id, label]) => <button key={id} id={`tab-${id}`} type="button" role="tab"
              aria-controls={`panel-${id}`} tabIndex={view === id ? 0 : -1} aria-selected={view === id}
              onClick={() => changeTab(id)}>{label}</button>)}
          </div>
        </>}>
          <span className="ttl">管道与唤醒</span>
        </PageHeader>
        <div className="page-scroll" ref={scroll} onScroll={(e) => { offsets.current[view] = e.currentTarget.scrollTop; }}>
          <div className="page pipe-page">
            <div className="pipe-toolbar">
              <label className="pipe-search"><Search size={14} />
                <input type="search" aria-label="筛选当前视角" placeholder={searchHints[view]}
                  value={filters[view]} onChange={(e) => setFilters({ ...filters, [view]: e.target.value })} />
              </label>
              {reason && <span className="pipe-note" role="status">{reason}</span>}
              <QueryNote query={query} label="运行态" />
              {view === 'listeners' && presenceQuery.isError && <QueryNote query={presenceQuery} label="工作区状态" />}
            </div>
            <div role="tabpanel" id="panel-attention" aria-labelledby="tab-attention" hidden={view !== 'attention'}>
              {sample && <Attention sample={sample} filter={filters.attention} rss={rss} github={github}
                openFeed={(id) => reveal('listeners', id)} openGitHub={(id) => reveal('listeners', 'gh:' + id)}
                openRun={(id) => reveal('runs', 'ticket-' + id)} />}
            </div>
            <div role="tabpanel" id="panel-listeners" aria-labelledby="tab-listeners" hidden={view !== 'listeners'}>
              <Listeners filter={filters.listeners} rss={rss} github={github} jump={jump?.view === 'listeners' ? jump.id : ''}
                onJumped={onJumped} jumpToGate={(id) => reveal('runs', 'gate-' + id)} />
            </div>
            <div role="tabpanel" id="panel-runs" aria-labelledby="tab-runs" hidden={view !== 'runs'}>
              {sample && <Runs sample={sample} receivedAt={projection.dataUpdatedAt} filter={filters.runs}
                settled={settled} hasSettledSample={!!history.data} setSettled={setSettled}
                jump={jump?.view === 'runs' ? jump.id : ''} onJumped={onJumped} />}
            </div>
            <div role="tabpanel" id="panel-backplane" aria-labelledby="tab-backplane" hidden={view !== 'backplane'}>
              {sample && <Backplane sample={sample} filter={filters.backplane} openRuns={(state) => reveal('runs', '', state)} />}
            </div>
          </div>
        </div>
      </main>
    </PipelineContext.Provider>
  );
}
