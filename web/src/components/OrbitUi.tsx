import { useCallback, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { Check, CornerDownLeft, Minus, Plus } from 'lucide-react';
import { useImeGuard } from '../lib/ime';
import { OrbitUiInfo } from './OrbitUiInfo';
import {
  ORBIT_UI_ACTION_COALESCE_MS,
  ORBIT_UI_CONTINUOUS_DEBOUNCE_MS,
  ORBIT_UI_DISCRETE_DEBOUNCE_MS,
  clampStepNumber,
  evaluateOrbitUiExpr,
  formatOrbitUiValue,
  makeOrbitUiDeliveryScopeKey,
  orbitUiStore,
  useOrbitUiSnapshot,
  type OrbitUiDeliveryChannel,
  type OrbitUiDeliveryStatus,
  type OrbitUiFlowItem,
  type OrbitUiInlineSpec,
  type OrbitUiMessageOrder,
  type OrbitUiMode,
  type OrbitUiValue,
} from '../lib/orbitUi';

function DeliveryMicroStatus({
  taskId,
  rootMessageId,
  status,
  inline = false,
}: {
  taskId: string;
  rootMessageId: string;
  status?: OrbitUiDeliveryStatus;
  inline?: boolean;
}) {
  if (!status) return null;
  return (
    <span
      className={`orbit-ui-status ${inline ? 'is-inline' : ''} is-${status.phase}`}
      role="status"
      data-orbit-ui-status={status.phase}
    >
      <span>{status.text}</span>
      {status.phase === 'armed' && (
        <button
          type="button"
          className="orbit-ui-flush-btn"
          title="立即发送"
          aria-label="立即发送"
          onClick={() => orbitUiStore.flushNow(taskId, rootMessageId, status.channel)}
        >
          <CornerDownLeft size={10.5} strokeWidth={2} aria-hidden="true" />
        </button>
      )}
    </span>
  );
}

/**
 * Sentence-inline micro-control (`{{ui:seg|toggle|num|action ...}}`) woven directly on
 * surrounding prose baseline with zero card box chrome.
 */
export function OrbitUiInline({
  taskId,
  rootMessageId,
  spec,
  order,
}: {
  taskId: string;
  rootMessageId: string;
  spec: OrbitUiInlineSpec;
  order?: OrbitUiMessageOrder;
}) {
  const snap = useOrbitUiSnapshot();

  useLayoutEffect(() => {
    if (spec.kind === 'action') return;
    orbitUiStore.registerDefaults(taskId, rootMessageId, { [spec.id]: spec.defaultValue });
  }, [taskId, rootMessageId, spec]);

  const statusKey =
    spec.mode !== 'async'
      ? makeOrbitUiDeliveryScopeKey(taskId, rootMessageId, spec.mode)
      : '';
  const status = statusKey ? snap.statusByScope[statusKey] : undefined;

  if (spec.kind === 'seg') {
    const value = orbitUiStore.resolveControlValue({
      taskId,
      rootMessageId,
      controlId: spec.id,
      defaultValue: spec.defaultValue,
      constraint: { options: spec.options },
    });
    const label = spec.label || spec.id;
    return (
      <span
        className="orbit-ui-inline is-seg"
        data-orbit-ui-kind="seg"
        data-orbit-ui-id={spec.id}
        data-orbit-ui-mode={spec.mode}
      >
        {spec.label && <span className="orbit-ui-inl-lbl">{spec.label}</span>}
        <span className="orbit-ui-inl-seg" role="group" aria-label={label}>
          {spec.options.map((opt) => {
            const active = value === opt.value;
            return (
              <button
                key={opt.value}
                type="button"
                className={`orbit-ui-inl-opt ${active ? 'is-on' : ''}`}
                aria-pressed={active}
                onClick={() => {
                  if (active) return;
                  orbitUiStore.setControlValue({
                    taskId,
                    rootMessageId,
                    controlId: spec.id,
                    label,
                    value: opt.value,
                    displayValue: opt.label,
                    mode: spec.mode,
                    order,
                    debounceMs: ORBIT_UI_DISCRETE_DEBOUNCE_MS,
                  });
                }}
              >
                {opt.label}
              </button>
            );
          })}
        </span>
        {spec.info && <OrbitUiInfo info={spec.info} label={label} />}
        {spec.mode !== 'async' && (
          <DeliveryMicroStatus taskId={taskId} rootMessageId={rootMessageId} status={status} inline />
        )}
      </span>
    );
  }

  if (spec.kind === 'toggle') {
    const checked = orbitUiStore.resolveControlValue({
      taskId,
      rootMessageId,
      controlId: spec.id,
      defaultValue: spec.defaultValue,
    });
    return (
      <span
        className="orbit-ui-inline is-toggle"
        data-orbit-ui-kind="toggle"
        data-orbit-ui-id={spec.id}
        data-orbit-ui-mode={spec.mode}
      >
        <button
          type="button"
          role="switch"
          aria-checked={checked}
          className={`orbit-ui-inl-toggle ${checked ? 'is-on' : ''}`}
          onClick={() => {
            const next = !checked;
            orbitUiStore.setControlValue({
              taskId,
              rootMessageId,
              controlId: spec.id,
              label: spec.label,
              value: next,
              displayValue: formatOrbitUiValue(next),
              mode: spec.mode,
              order,
              debounceMs: ORBIT_UI_DISCRETE_DEBOUNCE_MS,
            });
          }}
        >
          <span className="orbit-ui-inl-dot" aria-hidden="true" />
          <span>{spec.label}</span>
        </button>
        {spec.info && <OrbitUiInfo info={spec.info} label={spec.label} />}
        {spec.mode !== 'async' && (
          <DeliveryMicroStatus taskId={taskId} rootMessageId={rootMessageId} status={status} inline />
        )}
      </span>
    );
  }

  if (spec.kind === 'num') {
    const val = orbitUiStore.resolveControlValue({
      taskId,
      rootMessageId,
      controlId: spec.id,
      defaultValue: spec.defaultValue,
      constraint: { min: spec.min, max: spec.max, step: spec.step },
    });
    const label = spec.label || spec.id;
    const atMin = spec.min !== undefined && val <= spec.min;
    const atMax = spec.max !== undefined && val >= spec.max;
    const stepBy = (delta: number) => {
      const next = clampStepNumber(val + delta, spec.min, spec.max, spec.step);
      if (next === val) return;
      orbitUiStore.setControlValue({
        taskId,
        rootMessageId,
        controlId: spec.id,
        label,
        value: next,
        displayValue: formatOrbitUiValue(next, { unit: spec.unit }),
        mode: spec.mode,
        order,
        debounceMs: ORBIT_UI_DISCRETE_DEBOUNCE_MS,
      });
    };
    return (
      <span
        className="orbit-ui-inline is-num"
        data-orbit-ui-kind="num"
        data-orbit-ui-id={spec.id}
        data-orbit-ui-mode={spec.mode}
      >
        {spec.label && <span className="orbit-ui-inl-lbl">{spec.label}</span>}
        <span className="orbit-ui-inl-num" role="group" aria-label={label}>
          <button
            type="button"
            className="orbit-ui-inl-step"
            disabled={atMin}
            aria-label={`减少 ${label}`}
            onClick={() => stepBy(-spec.step)}
          >
            <Minus size={10} strokeWidth={2} aria-hidden="true" />
          </button>
          <span className="orbit-ui-inl-num-val mono">
            {val}
            {spec.unit ? ` ${spec.unit}` : ''}
          </span>
          <button
            type="button"
            className="orbit-ui-inl-step"
            disabled={atMax}
            aria-label={`增加 ${label}`}
            onClick={() => stepBy(spec.step)}
          >
            <Plus size={10} strokeWidth={2} aria-hidden="true" />
          </button>
        </span>
        {spec.info && <OrbitUiInfo info={spec.info} label={label} />}
        {spec.mode !== 'async' && (
          <DeliveryMicroStatus taskId={taskId} rootMessageId={rootMessageId} status={status} inline />
        )}
      </span>
    );
  }

  return (
    <span
      className="orbit-ui-inline is-action"
      data-orbit-ui-kind="action"
      data-orbit-ui-id={spec.id}
      data-orbit-ui-mode={spec.mode}
    >
      <button
        type="button"
        className="orbit-ui-inl-action"
        onClick={() => {
          orbitUiStore.triggerAction({
            taskId,
            rootMessageId,
            controlId: spec.id,
            label: spec.label,
            payload: spec.payload,
            mode: spec.mode,
          });
        }}
      >
        <span>{spec.label}</span>
        <span className="orbit-ui-act-ret" aria-hidden="true">
          ↵
        </span>
      </button>
      {spec.info && <OrbitUiInfo info={spec.info} label={spec.label} />}
      {spec.mode !== 'async' && (
        <DeliveryMicroStatus taskId={taskId} rootMessageId={rootMessageId} status={status} inline />
      )}
    </span>
  );
}

function OrbitUiSliderRow({
  taskId,
  rootMessageId,
  item,
  value,
  groupId,
  order,
}: {
  taskId: string;
  rootMessageId: string;
  item: Extract<OrbitUiFlowItem, { type: 'slider' }>;
  value: number;
  groupId?: string;
  order?: OrbitUiMessageOrder;
}) {
  const draggingRef = useRef(false);
  const dirtyDuringDragRef = useRef(false);
  const latestValRef = useRef(value);
  latestValRef.current = value;

  const commitRelease = useCallback(() => {
    if (!draggingRef.current) return;
    const wasDirty = dirtyDuringDragRef.current;
    draggingRef.current = false;
    dirtyDuringDragRef.current = false;
    if (!wasDirty || item.mode === 'async') return;
    const cur = latestValRef.current;
    orbitUiStore.queueControlDelivery({
      taskId,
      rootMessageId,
      controlId: item.id,
      label: item.label,
      displayValue: formatOrbitUiValue(cur, { unit: item.unit }),
      channel: item.mode,
      debounceMs: ORBIT_UI_CONTINUOUS_DEBOUNCE_MS,
    });
  }, [taskId, rootMessageId, item.id, item.label, item.unit, item.mode]);

  return (
    <div
      className="orbit-ui-row is-slider"
      data-orbit-ui-type="slider"
      data-orbit-ui-id={item.id}
      data-orbit-ui-mode={item.mode}
    >
      <div className="orbit-ui-row-head">
        <span className="orbit-ui-lbl-row">
          <label className="orbit-ui-lbl" htmlFor={`oui-${rootMessageId}-${item.id}`}>
            {item.label}
          </label>
          {item.info && <OrbitUiInfo info={item.info} label={item.label} />}
        </span>
        <span className="orbit-ui-val mono">
          {value}
          {item.unit ? ` ${item.unit}` : ''}
        </span>
      </div>
      <input
        id={`oui-${rootMessageId}-${item.id}`}
        type="range"
        className="orbit-ui-range"
        min={item.min}
        max={item.max}
        step={item.step}
        value={value}
        aria-label={item.label}
        onPointerDown={() => {
          draggingRef.current = true;
          dirtyDuringDragRef.current = false;
        }}
        onPointerUp={commitRelease}
        onPointerCancel={commitRelease}
        onBlur={commitRelease}
        onChange={(e) => {
          const next = clampStepNumber(Number(e.target.value), item.min, item.max, item.step);
          if (next === latestValRef.current) return;
          latestValRef.current = next;
          if (draggingRef.current) dirtyDuringDragRef.current = true;
          orbitUiStore.setControlValue({
            taskId,
            rootMessageId,
            controlId: item.id,
            label: item.label,
            value: next,
            displayValue: formatOrbitUiValue(next, { unit: item.unit }),
            mode: item.mode,
            groupId,
            order,
            debounceMs: ORBIT_UI_CONTINUOUS_DEBOUNCE_MS,
            deferDelivery: draggingRef.current,
          });
        }}
      />
    </div>
  );
}

function OrbitUiInputRow({
  taskId,
  rootMessageId,
  item,
  value,
  groupId,
  order,
}: {
  taskId: string;
  rootMessageId: string;
  item: Extract<OrbitUiFlowItem, { type: 'input' }>;
  value: string;
  groupId?: string;
  order?: OrbitUiMessageOrder;
}) {
  const ime = useImeGuard();
  const composingRef = useRef(false);
  const [composingValue, setComposingValue] = useState<string | null>(null);
  const displayValue = composingValue !== null ? composingValue : value;

  const commitText = useCallback(
    (next: string) => {
      orbitUiStore.setControlValue({
        taskId,
        rootMessageId,
        controlId: item.id,
        label: item.label,
        value: next,
        displayValue: next || '（空）',
        mode: item.mode,
        groupId,
        order,
        debounceMs: ORBIT_UI_CONTINUOUS_DEBOUNCE_MS,
      });
    },
    [taskId, rootMessageId, item.id, item.label, item.mode, groupId, order],
  );

  return (
    <div
      className="orbit-ui-row is-input"
      data-orbit-ui-type="input"
      data-orbit-ui-id={item.id}
      data-orbit-ui-mode={item.mode}
    >
      <span className="orbit-ui-lbl-row">
        <label className="orbit-ui-lbl" htmlFor={`oui-${rootMessageId}-${item.id}`}>
          {item.label}
        </label>
        {item.info && <OrbitUiInfo info={item.info} label={item.label} />}
      </span>
      <input
        id={`oui-${rootMessageId}-${item.id}`}
        type="text"
        className="orbit-ui-input"
        value={displayValue}
        placeholder={item.placeholder}
        onCompositionStart={() => {
          composingRef.current = true;
          ime.onCompositionStart();
          setComposingValue(value);
          if (item.mode !== 'async') {
            orbitUiStore.pauseDelivery(taskId, rootMessageId, item.mode);
          }
        }}
        onCompositionEnd={(e) => {
          composingRef.current = false;
          ime.onCompositionEnd();
          const committed = e.currentTarget.value;
          setComposingValue(null);
          if (committed !== value) {
            commitText(committed);
          } else if (item.mode !== 'async') {
            orbitUiStore.resumeDelivery(taskId, rootMessageId, item.mode, ORBIT_UI_CONTINUOUS_DEBOUNCE_MS);
          }
        }}
        onInput={ime.onInput}
        onKeyUp={ime.onKeyUp}
        onChange={(e) => {
          const next = e.target.value;
          const nativeComposing = Boolean((e.nativeEvent as { isComposing?: boolean } | null)?.isComposing);
          if (composingRef.current || nativeComposing) {
            setComposingValue(next);
            return;
          }
          commitText(next);
        }}
        onKeyDown={(e) => {
          if (ime.isImeEnter(e) || composingRef.current) return;
          if (e.key === 'Enter' && item.mode !== 'async') {
            e.preventDefault();
            orbitUiStore.flushNow(taskId, rootMessageId, item.mode);
          }
        }}
        onBlur={() => {
          if (composingRef.current) return;
          if (item.mode !== 'async') {
            // Shorten armed timer rather than flushing synchronously so an immediate Action click coalesces cleanly.
            orbitUiStore.accelerateDelivery(taskId, rootMessageId, item.mode, ORBIT_UI_ACTION_COALESCE_MS);
          }
        }}
      />
    </div>
  );
}

/**
 * Frameless between-paragraph streaming control flow (` ```orbit-ui `).
 * Zero outer card border, zero elevated box, zero widget header/toolbar, zero iframe.
 */
export function OrbitUiFlow({
  taskId,
  rootMessageId,
  blockId,
  groupId,
  defaultMode,
  items,
  streaming,
  hasPendingTail,
  rawBody,
  order,
}: {
  taskId: string;
  rootMessageId: string;
  blockId: string;
  groupId?: string;
  defaultMode: OrbitUiMode;
  items: readonly OrbitUiFlowItem[];
  streaming: boolean;
  hasPendingTail: boolean;
  rawBody?: string;
  order?: OrbitUiMessageOrder;
}) {
  const snap = useOrbitUiSnapshot();

  // Resolve every flow item ONCE against its active constraints so display, metrics, and actions share one truth.
  const resolvedValues = useMemo(() => {
    void snap.version;
    const map: Record<string, OrbitUiValue> = {};
    for (const item of items) {
      switch (item.type) {
        case 'seg':
          map[item.id] = orbitUiStore.resolveControlValue({
            taskId,
            rootMessageId,
            controlId: item.id,
            defaultValue: item.defaultValue,
            groupId,
            constraint: { options: item.options },
          });
          break;
        case 'switch':
          map[item.id] = orbitUiStore.resolveControlValue({
            taskId,
            rootMessageId,
            controlId: item.id,
            defaultValue: item.defaultValue,
            groupId,
          });
          break;
        case 'checks':
          map[item.id] = orbitUiStore.resolveControlValue({
            taskId,
            rootMessageId,
            controlId: item.id,
            defaultValue: item.defaultValue,
            groupId,
            constraint: { options: item.options },
          });
          break;
        case 'slider':
          map[item.id] = orbitUiStore.resolveControlValue({
            taskId,
            rootMessageId,
            controlId: item.id,
            defaultValue: item.defaultValue,
            groupId,
            constraint: { min: item.min, max: item.max, step: item.step },
          });
          break;
        case 'input':
          map[item.id] = orbitUiStore.resolveControlValue({
            taskId,
            rootMessageId,
            controlId: item.id,
            defaultValue: item.defaultValue,
            groupId,
          });
          break;
      }
    }
    return map;
  }, [snap.version, items, taskId, rootMessageId, groupId]);

  const declaredDefaults = useMemo(() => {
    const map: Record<string, OrbitUiValue> = {};
    for (const item of items) {
      if (item.type === 'seg' || item.type === 'switch' || item.type === 'checks' || item.type === 'slider' || item.type === 'input') {
        map[item.id] = item.defaultValue;
      }
    }
    return map;
  }, [items]);

  useLayoutEffect(() => {
    if (Object.keys(declaredDefaults).length === 0) return;
    orbitUiStore.registerDefaults(taskId, rootMessageId, declaredDefaults);
  }, [taskId, rootMessageId, declaredDefaults]);

  const activeChannels = useMemo<OrbitUiDeliveryChannel[]>(() => {
    const set = new Set<OrbitUiDeliveryChannel>();
    for (const item of items) {
      if (item.mode === 'sync' || item.mode === 'inbox') set.add(item.mode);
    }
    if (defaultMode === 'sync' || defaultMode === 'inbox') set.add(defaultMode);
    return [...set];
  }, [items, defaultMode]);

  const activeStatus = useMemo<OrbitUiDeliveryStatus | undefined>(() => {
    let latest: OrbitUiDeliveryStatus | undefined;
    for (const ch of activeChannels) {
      const st = snap.statusByScope[makeOrbitUiDeliveryScopeKey(taskId, rootMessageId, ch)];
      if (st && (!latest || st.updatedAt >= latest.updatedAt)) {
        latest = st;
      }
    }
    return latest;
  }, [activeChannels, snap.statusByScope, taskId, rootMessageId]);

  const collectGroupContextEntries = useCallback(() => {
    const out: Array<{ controlId: string; label: string; displayValue: string; rawValue: OrbitUiValue; updatedAt: number }> = [];
    const now = Date.now();
    for (const item of items) {
      if (item.type === 'metric' || item.type === 'action') continue;
      const val = resolvedValues[item.id] ?? item.defaultValue;
      const displayValue = formatOrbitUiValue(val, {
        unit: item.type === 'slider' ? item.unit : undefined,
        options: item.type === 'seg' || item.type === 'checks' ? item.options : undefined,
      });
      out.push({ controlId: item.id, label: item.label, displayValue, rawValue: val, updatedAt: now });
    }
    return out;
  }, [items, resolvedValues]);

  if (items.length === 0) {
    if (streaming) {
      return (
        <div
          className="orbit-ui-flow is-streaming-empty"
          data-orbit-ui-flow={blockId}
          data-orbit-ui-streaming="true"
          role="status"
        >
          <span className="spin" aria-hidden="true" />
        </div>
      );
    }
    if (rawBody && rawBody.trim().length > 0) {
      return (
        <pre className="orbit-ui-fallback" data-orbit-ui-fallback={blockId}>
          <code>{rawBody}</code>
        </pre>
      );
    }
    return null;
  }

  return (
    <div
      className="orbit-ui-flow"
      data-orbit-ui-flow={blockId}
      data-orbit-ui-group={groupId || undefined}
      data-orbit-ui-mode={defaultMode}
      data-orbit-ui-streaming={streaming && hasPendingTail ? 'true' : undefined}
    >
      {items.map((item) => {
        switch (item.type) {
          case 'seg': {
            const value = (resolvedValues[item.id] as string | undefined) ?? item.defaultValue;
            const selectOpt = (optValue: string, optLabel: string) => {
              if (optValue === value) return;
              orbitUiStore.setControlValue({
                taskId,
                rootMessageId,
                controlId: item.id,
                label: item.label,
                value: optValue,
                displayValue: optLabel,
                mode: item.mode,
                groupId,
                order,
                debounceMs: ORBIT_UI_DISCRETE_DEBOUNCE_MS,
              });
            };
            if (item.variant === 'rows') {
              return (
                <div
                  key={item.id}
                  className="orbit-ui-row is-choice-rows"
                  data-orbit-ui-type="seg"
                  data-orbit-ui-id={item.id}
                  data-orbit-ui-mode={item.mode}
                >
                  <div className="orbit-ui-lbl-row">
                    <div className="orbit-ui-lbl">{item.label}</div>
                    {item.info && <OrbitUiInfo info={item.info} label={item.label} />}
                  </div>
                  <div className="orbit-ui-choices" role="radiogroup" aria-label={item.label}>
                    {item.options.map((opt) => {
                      const active = value === opt.value;
                      if (!opt.info) {
                        return (
                          <button
                            key={opt.value}
                            type="button"
                            role="radio"
                            aria-checked={active}
                            className={`orbit-ui-choice-item ${active ? 'is-on' : ''}`}
                            onClick={() => selectOpt(opt.value, opt.label)}
                          >
                            <span className="orbit-ui-choice-main">{opt.label}</span>
                            {opt.sub && <span className="orbit-ui-choice-sub">{opt.sub}</span>}
                          </button>
                        );
                      }
                      return (
                        <div key={opt.value} className={`orbit-ui-choice-row ${active ? 'is-on' : ''}`}>
                          <button
                            type="button"
                            role="radio"
                            aria-checked={active}
                            className={`orbit-ui-choice-item is-in-row ${active ? 'is-on' : ''}`}
                            onClick={() => selectOpt(opt.value, opt.label)}
                          >
                            <span className="orbit-ui-choice-main">{opt.label}</span>
                            {opt.sub && <span className="orbit-ui-choice-sub">{opt.sub}</span>}
                          </button>
                          <OrbitUiInfo info={opt.info} label={opt.label} className="is-choice-trailing" />
                        </div>
                      );
                    })}
                  </div>
                </div>
              );
            }
            return (
              <div
                key={item.id}
                className="orbit-ui-row is-inline-row"
                data-orbit-ui-type="seg"
                data-orbit-ui-id={item.id}
                data-orbit-ui-mode={item.mode}
              >
                <span className="orbit-ui-lbl-row">
                  <span className="orbit-ui-lbl">{item.label}</span>
                  {item.info && <OrbitUiInfo info={item.info} label={item.label} />}
                </span>
                <div className="orbit-ui-pills" role="group" aria-label={item.label}>
                  {item.options.map((opt) => {
                    const active = value === opt.value;
                    if (!opt.info) {
                      return (
                        <button
                          key={opt.value}
                          type="button"
                          className={`orbit-ui-pill ${active ? 'is-on' : ''}`}
                          aria-pressed={active}
                          onClick={() => selectOpt(opt.value, opt.label)}
                        >
                          {opt.label}
                        </button>
                      );
                    }
                    return (
                      <span key={opt.value} className={`orbit-ui-pill-group ${active ? 'is-on' : ''}`}>
                        <button
                          type="button"
                          className={`orbit-ui-pill is-in-group ${active ? 'is-on' : ''}`}
                          aria-pressed={active}
                          onClick={() => selectOpt(opt.value, opt.label)}
                        >
                          {opt.label}
                        </button>
                        <OrbitUiInfo info={opt.info} label={opt.label} className="is-pill-trailing" />
                      </span>
                    );
                  })}
                </div>
              </div>
            );
          }

          case 'switch': {
            const checked = (resolvedValues[item.id] as boolean | undefined) ?? item.defaultValue;
            return (
              <div
                key={item.id}
                className="orbit-ui-row is-inline-row"
                data-orbit-ui-type="switch"
                data-orbit-ui-id={item.id}
                data-orbit-ui-mode={item.mode}
              >
                <div className="orbit-ui-lbl-stack">
                  <span className="orbit-ui-lbl-row">
                    <span className="orbit-ui-lbl">{item.label}</span>
                    {item.info && <OrbitUiInfo info={item.info} label={item.label} />}
                  </span>
                  {item.sub && <span className="orbit-ui-sub">{item.sub}</span>}
                </div>
                <button
                  type="button"
                  role="switch"
                  aria-checked={checked}
                  aria-label={item.label}
                  className={`orbit-ui-switch ${checked ? 'is-on' : ''}`}
                  onClick={() => {
                    const next = !checked;
                    orbitUiStore.setControlValue({
                      taskId,
                      rootMessageId,
                      controlId: item.id,
                      label: item.label,
                      value: next,
                      displayValue: formatOrbitUiValue(next),
                      mode: item.mode,
                      groupId,
                      order,
                      debounceMs: ORBIT_UI_DISCRETE_DEBOUNCE_MS,
                    });
                  }}
                >
                  <span className="orbit-ui-switch-thumb" aria-hidden="true" />
                </button>
              </div>
            );
          }

          case 'checks': {
            const selected = (resolvedValues[item.id] as string[] | undefined) ?? item.defaultValue;
            const selectedSet = new Set(selected);
            return (
              <div
                key={item.id}
                className="orbit-ui-row is-inline-row"
                data-orbit-ui-type="checks"
                data-orbit-ui-id={item.id}
                data-orbit-ui-mode={item.mode}
              >
                <span className="orbit-ui-lbl-row">
                  <span className="orbit-ui-lbl">{item.label}</span>
                  {item.info && <OrbitUiInfo info={item.info} label={item.label} />}
                </span>
                <div className="orbit-ui-pills" role="group" aria-label={item.label}>
                  {item.options.map((opt) => {
                    const checked = selectedSet.has(opt.value);
                    const toggleCheck = () => {
                      const next = checked
                        ? selected.filter((v) => v !== opt.value)
                        : [...selected, opt.value];
                      orbitUiStore.setControlValue({
                        taskId,
                        rootMessageId,
                        controlId: item.id,
                        label: item.label,
                        value: next,
                        displayValue: formatOrbitUiValue(next, { options: item.options }),
                        mode: item.mode,
                        groupId,
                        order,
                        debounceMs: ORBIT_UI_DISCRETE_DEBOUNCE_MS,
                      });
                    };
                    if (!opt.info) {
                      return (
                        <button
                          key={opt.value}
                          type="button"
                          role="checkbox"
                          aria-checked={checked}
                          className={`orbit-ui-pill is-check ${checked ? 'is-on' : ''}`}
                          onClick={toggleCheck}
                        >
                          <span className="orbit-ui-chk-ico" aria-hidden="true">
                            {checked && <Check size={10} strokeWidth={2.4} />}
                          </span>
                          <span>{opt.label}</span>
                        </button>
                      );
                    }
                    return (
                      <span key={opt.value} className={`orbit-ui-pill-group ${checked ? 'is-on' : ''}`}>
                        <button
                          type="button"
                          role="checkbox"
                          aria-checked={checked}
                          className={`orbit-ui-pill is-check is-in-group ${checked ? 'is-on' : ''}`}
                          onClick={toggleCheck}
                        >
                          <span className="orbit-ui-chk-ico" aria-hidden="true">
                            {checked && <Check size={10} strokeWidth={2.4} />}
                          </span>
                          <span>{opt.label}</span>
                        </button>
                        <OrbitUiInfo info={opt.info} label={opt.label} className="is-pill-trailing" />
                      </span>
                    );
                  })}
                </div>
              </div>
            );
          }

          case 'slider':
            return (
              <OrbitUiSliderRow
                key={item.id}
                taskId={taskId}
                rootMessageId={rootMessageId}
                item={item}
                value={(resolvedValues[item.id] as number | undefined) ?? item.defaultValue}
                groupId={groupId}
                order={order}
              />
            );

          case 'input':
            return (
              <OrbitUiInputRow
                key={item.id}
                taskId={taskId}
                rootMessageId={rootMessageId}
                item={item}
                value={(resolvedValues[item.id] as string | undefined) ?? item.defaultValue}
                groupId={groupId}
                order={order}
              />
            );

          case 'metric':
            return (
              <div
                key={item.id}
                className="orbit-ui-row is-metric"
                data-orbit-ui-type="metric"
                data-orbit-ui-id={item.id}
              >
                {item.items.map((m, idx) => {
                  const computed = evaluateOrbitUiExpr(m.expr, (controlId) =>
                    orbitUiStore.lookupMetricVar({
                      taskId,
                      rootMessageId,
                      controlId,
                      groupId,
                      resolvedLocalValues: resolvedValues,
                    }),
                  );
                  const display = computed === null ? '—' : m.unit ? `${computed} ${m.unit}` : String(computed);
                  return (
                    <div key={`${m.label}-${idx}`} className="orbit-ui-metric-item" data-orbit-ui-metric={m.label}>
                      <span className="orbit-ui-metric-lbl">{m.label}</span>
                      <span className="orbit-ui-metric-val mono">{display}</span>
                    </div>
                  );
                })}
              </div>
            );

          case 'action':
            return (
              <div
                key={item.id}
                className="orbit-ui-row is-action"
                data-orbit-ui-type="action"
                data-orbit-ui-id={item.id}
                data-orbit-ui-mode={item.mode}
              >
                <button
                  type="button"
                  className="orbit-ui-action-btn"
                  onClick={() => {
                    orbitUiStore.triggerAction({
                      taskId,
                      rootMessageId,
                      controlId: item.id,
                      label: item.label,
                      payload: item.payload,
                      mode: item.mode,
                      contextEntries: collectGroupContextEntries(),
                    });
                  }}
                >
                  <span>{item.label}</span>
                  <span className="orbit-ui-act-ret" aria-hidden="true">
                    ↵
                  </span>
                </button>
                {item.info && <OrbitUiInfo info={item.info} label={item.label} />}
              </div>
            );
        }
      })}
      {activeStatus && (
        <div className="orbit-ui-foot">
          <DeliveryMicroStatus taskId={taskId} rootMessageId={rootMessageId} status={activeStatus} />
        </div>
      )}
    </div>
  );
}
