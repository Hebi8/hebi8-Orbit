import { useCallback, useRef, useState } from 'react';
import { createPortal } from 'react-dom';
import { Check, ChevronDown, Zap } from 'lucide-react';
import type { FollowupMode } from '../generated/protocol';
import { QueueSendIcon, SendUpIcon, StopSquareIcon } from '../components/Icons';
import { STAGE2_LABELS } from '../lib/commandReceipts';
import { useAnchoredPopover } from '../lib/popover';

export type RunningSendMode = 'inject' | 'steer' | 'queue';

export function resolveRunningFollowupMode(selected: RunningSendMode, canInjectInTurn: boolean): FollowupMode {
  if (selected === 'steer') return 'steer';
  if (selected === 'queue') return 'queue';
  return canInjectInTurn ? 'inject' : 'queue';
}

export function runningComposerPlaceholder(selected: RunningSendMode, canInjectInTurn: boolean): string {
  const effective = resolveRunningFollowupMode(selected, canInjectInTurn);
  if (effective === 'steer') return 'Enter 立即打断并发送';
  if (effective === 'inject') return 'Enter 无损插话 · ⌥↵ 立即打断';
  return 'Enter 留到下轮 · ⌥↵ 立即打断';
}

export interface RunningActionControlsProps {
  hasPayload: boolean;
  canInjectInTurn: boolean;
  selectedMode: RunningSendMode;
  onSelectMode: (mode: RunningSendMode) => void;
  isStopping: boolean;
  cancelPending: boolean;
  sendPending: boolean;
  onCancel: () => void;
  onSend: (mode: FollowupMode) => void;
}

/**
 * Compact 28px running-state composer action group:
 * - Empty input: single Stop button.
 * - With draft: Stop + split Send button (default Enter = lossless in-turn inject,
 *   plus upward popover to switch between In-Turn Inject, Hard Interrupt, and Queue for Next Turn).
 */
export function RunningActionControls({
  hasPayload,
  canInjectInTurn,
  selectedMode,
  onSelectMode,
  isStopping,
  cancelPending,
  sendPending,
  onCancel,
  onSend,
}: RunningActionControlsProps) {
  const [menuOpen, setMenuOpen] = useState(false);
  const toggleRef = useRef<HTMLButtonElement | null>(null);
  const popRef = useRef<HTMLDivElement | null>(null);
  const close = useCallback(() => setMenuOpen(false), []);

  const popStyle = useAnchoredPopover({
    open: menuOpen && hasPayload,
    anchorRef: toggleRef,
    popRef,
    width: 248,
    align: 'right',
    placement: 'up',
    gap: 8,
    minSpaceUp: 168,
    onClose: close,
  });

  const effectiveMode = resolveRunningFollowupMode(selectedMode, canInjectInTurn);

  const primaryTitle =
    effectiveMode === 'inject'
      ? '无损热插话：不中断当前工具，下一步直接并入上下文 (Enter · ⌥↵ 立即打断)'
      : effectiveMode === 'steer'
        ? '立即打断当前轮并发送 (Enter / ⌥↵)'
        : '留到下轮：本轮结束后自动发送 (Enter · ⌥↵ 立即打断)';

  const primaryAria =
    effectiveMode === 'inject'
      ? '无损热插话'
      : effectiveMode === 'steer'
        ? '立即打断并发送'
        : '留到下轮发送';

  const primaryIcon = sendPending ? (
    <span className="spin" />
  ) : effectiveMode === 'steer' ? (
    <Zap size={13} strokeWidth={2} />
  ) : effectiveMode === 'queue' ? (
    <QueueSendIcon size={14} />
  ) : (
    <SendUpIcon size={14} />
  );

  return (
    <>
      {isStopping && (
        <span className="receipt-stage2" role="status">
          {STAGE2_LABELS.stopping}
        </span>
      )}
      <button
        type="button"
        className="send-icon-btn is-stop"
        disabled={cancelPending || isStopping}
        title={isStopping ? STAGE2_LABELS.stopping : '停止当前轮'}
        aria-label={isStopping ? STAGE2_LABELS.stopping : '停止当前轮'}
        onClick={onCancel}
      >
        {cancelPending || isStopping ? <span className="spin" /> : <StopSquareIcon size={12} />}
      </button>

      {hasPayload && (
        <div className={`running-send-group is-${effectiveMode}`}>
          <button
            type="button"
            className={`send-icon-btn running-send-main is-${effectiveMode}`}
            disabled={sendPending}
            data-running-send-mode={effectiveMode}
            title={primaryTitle}
            aria-label={primaryAria}
            onClick={() => onSend(effectiveMode)}
          >
            {primaryIcon}
          </button>
          <button
            ref={toggleRef}
            type="button"
            className={`running-mode-toggle ${menuOpen ? 'open' : ''}`}
            disabled={sendPending}
            title="切换运行期发送方式"
            aria-label="切换运行期发送方式"
            aria-haspopup="menu"
            aria-expanded={menuOpen}
            onClick={() => setMenuOpen((v) => !v)}
          >
            <ChevronDown size={10} strokeWidth={2} aria-hidden="true" />
          </button>
          {menuOpen &&
            popStyle &&
            createPortal(
              <div ref={popRef} className="running-mode-pop" style={popStyle} role="menu" aria-label="运行期发送方式">
                <div className="ov-menu-sec">运行期发送方式</div>
                <button
                  type="button"
                  role="menuitemradio"
                  aria-checked={effectiveMode === 'inject'}
                  disabled={!canInjectInTurn}
                  className={`running-mode-item ${effectiveMode === 'inject' ? 'active' : ''}`}
                  onClick={() => {
                    onSelectMode('inject');
                    close();
                  }}
                >
                  <div className="running-mode-row">
                    <span className="running-mode-ico">
                      <SendUpIcon size={12} />
                    </span>
                    <span className="grow ell">无损热插话</span>
                    <span className="running-mode-kbd">Enter</span>
                    {effectiveMode === 'inject' && <Check size={12} strokeWidth={2.2} className="ok-t" />}
                  </div>
                  <div className="running-mode-desc">
                    {canInjectInTurn ? '不中断当前工具，下一步直接并入上下文' : '带附件、配置切换、引用或批注时将留到下轮'}
                  </div>
                </button>
                <button
                  type="button"
                  role="menuitemradio"
                  aria-checked={effectiveMode === 'steer'}
                  className={`running-mode-item ${effectiveMode === 'steer' ? 'active' : ''}`}
                  onClick={() => {
                    onSelectMode('steer');
                    close();
                  }}
                >
                  <div className="running-mode-row">
                    <span className="running-mode-ico is-steer">
                      <Zap size={12} strokeWidth={2} />
                    </span>
                    <span className="grow ell">立即打断并发送</span>
                    <span className="running-mode-kbd">⌥↵</span>
                    {effectiveMode === 'steer' && <Check size={12} strokeWidth={2.2} className="ok-t" />}
                  </div>
                  <div className="running-mode-desc">停止当前执行，立即重开一轮响应</div>
                </button>
                <button
                  type="button"
                  role="menuitemradio"
                  aria-checked={effectiveMode === 'queue'}
                  className={`running-mode-item ${effectiveMode === 'queue' ? 'active' : ''}`}
                  onClick={() => {
                    onSelectMode('queue');
                    close();
                  }}
                >
                  <div className="running-mode-row">
                    <span className="running-mode-ico">
                      <QueueSendIcon size={12} />
                    </span>
                    <span className="grow ell">留到下轮</span>
                    <span className="running-mode-kbd">Enter</span>
                    {effectiveMode === 'queue' && <Check size={12} strokeWidth={2.2} className="ok-t" />}
                  </div>
                  <div className="running-mode-desc">排队等待当前轮完成后再执行</div>
                </button>
              </div>,
              document.body,
            )}
        </div>
      )}
    </>
  );
}
