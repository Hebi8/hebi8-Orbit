import { useEffect, useMemo, useRef, useState } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { ChevronDown, ChevronRight, Compass, Plus } from 'lucide-react';
import type {
  GoalState,
  GoalTrailView,
  Hebi8LineNode,
  UpdateTaskGoalRequest,
} from '../generated/protocol';
import { useTaskGoals, useWorkReadOnly } from '../hooks/queries';
import { api, errMsg } from '../lib/api';
import { useImeGuard } from '../lib/ime';
import { correlateSegmentsForGoal } from '../session/milestonePreset';
import { toast } from '../store/useWorkbenchStore';

export { correlateSegmentsForGoal };

const GOAL_STATE_LABELS: Record<GoalState, string> = {
  active: '进行中',
  parked: '已暂存',
  done: '已完成',
  pivoted: '已转向',
};

export function GoalTrailPanel({
  taskId,
  lineNodes,
  displayOnly = false,
  defaultOpen = false,
}: {
  taskId: string | undefined;
  lineNodes?: readonly Hebi8LineNode[];
  displayOnly?: boolean;
  defaultOpen?: boolean;
}) {
  const qc = useQueryClient();
  const resting = useWorkReadOnly(displayOnly);
  const ime = useImeGuard();
  const inputRef = useRef<HTMLInputElement>(null);
  const [open, setOpen] = useState(defaultOpen);
  const [mode, setMode] = useState<'none' | 'start' | 'pivot'>('none');
  const [pivotGoalId, setPivotGoalId] = useState<string | null>(null);
  const [draftTitle, setDraftTitle] = useState('');

  const goalsQ = useTaskGoals(taskId, Boolean(taskId));
  const trail = goalsQ.data?.goalTrail ?? [];
  const activeGoalId = goalsQ.data?.activeGoalId;
  const pendingProposal = goalsQ.data?.pendingProposal ?? null;
  const activeGoal = useMemo(
    () => trail.find((g) => g.id === activeGoalId && g.state === 'active') ?? trail.find((g) => g.state === 'active'),
    [trail, activeGoalId],
  );
  const byId = useMemo(() => new Map(trail.map((g) => [g.id, g])), [trail]);

  useEffect(() => {
    if (open && mode !== 'none') {
      inputRef.current?.focus();
    }
  }, [open, mode, pivotGoalId]);

  const mut = useMutation({
    networkMode: 'always',
    retry: false,
    mutationFn: (req: UpdateTaskGoalRequest) => {
      if (!taskId) throw new Error('会话尚未就绪');
      return api.updateTaskGoals(taskId, req);
    },
    onSuccess: (next: GoalTrailView) => {
      if (taskId) {
        qc.setQueryData(['task-goals', taskId], next);
      }
      setMode('none');
      setPivotGoalId(null);
      setDraftTitle('');
    },
    onError: (e) => toast(errMsg(e), 'err'),
  });

  if (!taskId) return null;

  const openStartForm = () => {
    if (open && mode === 'start') {
      setMode('none');
      setPivotGoalId(null);
      setDraftTitle('');
      return;
    }
    setOpen(true);
    setPivotGoalId(null);
    setMode('start');
    setDraftTitle('');
  };

  const openPivotForm = (goalId: string) => {
    if (open && mode === 'pivot' && pivotGoalId === goalId) {
      setMode('none');
      setPivotGoalId(null);
      setDraftTitle('');
      return;
    }
    setOpen(true);
    setPivotGoalId(goalId);
    setMode('pivot');
    setDraftTitle('');
  };

  const submitForm = (e: React.FormEvent) => {
    e.preventDefault();
    if (resting || mut.isPending) return;
    const title = draftTitle.trim();
    if (!title) return;
    if (mode === 'pivot') {
      if (!pivotGoalId || !activeGoal || activeGoal.id !== pivotGoalId) {
        toast('当前活跃目标已变化，请确认最新状态后再转向', 'err');
        setMode('none');
        setPivotGoalId(null);
        setDraftTitle('');
        return;
      }
      mut.mutate({ action: 'pivot', goalId: pivotGoalId, title });
      return;
    }
    mut.mutate({ action: 'start', title });
  };

  return (
    <section className="goal-trail-panel" aria-label="会话目标链">
      <div className="goal-trail-hd">
        <button
          type="button"
          className="goal-trail-toggle"
          aria-expanded={open}
          onClick={() => setOpen((v) => !v)}
        >
          {open ? <ChevronDown size={13} strokeWidth={1.75} /> : <ChevronRight size={13} strokeWidth={1.75} />}
          <Compass size={13} strokeWidth={1.7} />
          <span className="goal-trail-lbl">目标链</span>
          <span className="goal-trail-cur ell">
            {activeGoal ? activeGoal.title : trail.length > 0 ? '当前无活跃意图' : '尚未记录显式目标'}
          </span>
          {trail.length > 0 && <span className="goal-trail-cnt mono">{trail.length}</span>}
        </button>
        <div className="goal-trail-hd-acts">
          {activeGoal && (
            <button
              type="button"
              className="btn ghost sm goal-trail-hd-btn"
              disabled={resting || mut.isPending}
              title={resting ? '休眠期间只读' : '基于当前目标转向为新目标'}
              onClick={() => openPivotForm(activeGoal.id)}
            >
              转向
            </button>
          )}
          <button
            type="button"
            className="btn ghost sm goal-trail-hd-btn"
            disabled={resting || mut.isPending}
            title={resting ? '休眠期间只读' : '开启新目标（若有进行中目标将自动暂存）'}
            onClick={openStartForm}
          >
            <Plus size={12} strokeWidth={1.8} aria-hidden="true" />
            <span>新目标</span>
          </button>
        </div>
      </div>

      {pendingProposal && (
        <div className="goal-trail-proposal" role="status" aria-label="待确认目标建议">
          <div className="goal-trail-proposal-main">
            <span className="goal-trail-proposal-tag">
              {pendingProposal.action === 'pivot' ? '建议转向' : '建议新目标'}
            </span>
            <span className="goal-trail-proposal-title">{pendingProposal.title}</span>
          </div>
          <div className="goal-trail-proposal-acts">
            <button
              type="button"
              className="btn sm"
              disabled={resting || mut.isPending}
              title={resting ? '休眠期间只读' : '确认应用该目标变更'}
              onClick={() =>
                mut.mutate({
                  action: pendingProposal.action,
                  ...(pendingProposal.targetGoalId ? { goalId: pendingProposal.targetGoalId } : {}),
                  title: pendingProposal.title,
                })
              }
            >
              确认
            </button>
            <button
              type="button"
              className="btn ghost sm"
              disabled={resting || mut.isPending}
              title={resting ? '休眠期间只读' : '忽略该建议'}
              onClick={() => mut.mutate({ action: 'dismiss_proposal' })}
            >
              忽略
            </button>
          </div>
        </div>
      )}

      {open && (
        <div className="goal-trail-body">
          {mode !== 'none' && (
            <form
              className="goal-trail-form"
              {...ime.compositionProps}
              onKeyDownCapture={(e) => {
                if (!ime.isImeEnter(e)) return;
                if (e.key === 'Enter' && !e.nativeEvent.isComposing) e.preventDefault();
                e.stopPropagation();
              }}
              onSubmit={submitForm}
            >
              <input
                ref={inputRef}
                type="text"
                autoFocus
                aria-label={mode === 'pivot' ? '转向后的新目标标题' : '新目标标题'}
                placeholder={mode === 'pivot' ? '输入转向后的新目标…' : '输入当前阶段目标…'}
                value={draftTitle}
                disabled={resting || mut.isPending}
                onChange={(e) => setDraftTitle(e.target.value)}
              />
              <div className="goal-trail-form-acts">
                <button
                  type="submit"
                  className="btn sm"
                  disabled={resting || mut.isPending || !draftTitle.trim()}
                >
                  {mode === 'pivot' ? '确认转向' : '设为活跃'}
                </button>
                <button
                  type="button"
                  className="btn ghost sm"
                  onClick={() => {
                    setMode('none');
                    setPivotGoalId(null);
                    setDraftTitle('');
                  }}
                >
                  取消
                </button>
              </div>
            </form>
          )}

          {goalsQ.isLoading ? (
            <div className="faint" style={{ fontSize: 12, padding: '4px 0' }}>载入目标链…</div>
          ) : trail.length === 0 ? (
            <div className="faint" style={{ fontSize: 12, padding: '4px 0' }}>
              暂无目标记录 · 点击右上「新目标」登记当前意图（折叠换代不会自动完结目标）
            </div>
          ) : (
            <ul className="goal-trail-list">
              {trail.map((g) => {
                const prev = g.previousGoalId ? byId.get(g.previousGoalId) : undefined;
                const segRefs = correlateSegmentsForGoal(g, lineNodes);
                const shownRefs = segRefs.length > 6 ? [...segRefs.slice(0, 6), `+${segRefs.length - 6}`] : segRefs;
                const isAct = g.state === 'active';
                return (
                  <li key={g.id} className={`goal-trail-item is-${g.state}`} data-goal-id={g.id}>
                    <div className="goal-trail-row">
                      <span className={`goal-trail-state is-${g.state}`}>{GOAL_STATE_LABELS[g.state]}</span>
                      <span className="goal-trail-title">{g.title}</span>
                    </div>
                    {(prev || g.inputId || shownRefs.length > 0) && (
                      <div className="goal-trail-meta mono">
                        {prev && <span>承接自「{prev.title}」</span>}
                        {g.inputId && <span>输入 {g.inputId}</span>}
                        {shownRefs.length > 0 && <span>关联段 {shownRefs.join(', ')}</span>}
                      </div>
                    )}
                    <div className="goal-trail-acts">
                      {isAct && (
                        <>
                          <button
                            type="button"
                            className="btn ghost sm"
                            disabled={resting || mut.isPending}
                            onClick={() => openPivotForm(g.id)}
                          >
                            转向
                          </button>
                          <button
                            type="button"
                            className="btn ghost sm"
                            disabled={resting || mut.isPending}
                            onClick={() => mut.mutate({ action: 'park', goalId: g.id })}
                          >
                            暂存
                          </button>
                          <button
                            type="button"
                            className="btn ghost sm"
                            disabled={resting || mut.isPending}
                            onClick={() => mut.mutate({ action: 'finish', goalId: g.id })}
                          >
                            完成
                          </button>
                        </>
                      )}
                      {g.state === 'parked' && (
                        <button
                          type="button"
                          className="btn ghost sm"
                          disabled={resting || mut.isPending}
                          onClick={() => mut.mutate({ action: 'resume', goalId: g.id })}
                        >
                          恢复
                        </button>
                      )}
                    </div>
                  </li>
                );
              })}
            </ul>
          )}
        </div>
      )}
    </section>
  );
}
