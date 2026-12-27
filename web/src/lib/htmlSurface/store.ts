import { useSyncExternalStore } from 'react';
import type { EventRecord } from '../../generated/protocol';
import { isPreview, workspaceKey } from '../../preview/mode';
import { useWorkbenchStore } from '../../store/useWorkbenchStore';
import {
  LIVE_EVENT_ID_LIMIT,
  SURFACE_CHANNEL_NAME,
  SURFACE_MAX_ENTRIES,
  SURFACE_MAX_RIGHT_TASKS,
  SURFACE_MAX_WINDOW_KEYS,
  SURFACE_MIN_AUTO_OPEN_WIDTH,
  SURFACE_STORAGE_KEY_BASE,
  SURFACE_TOP_HEIGHT_MAX,
  clampSurfaceTopHeight,
  compareSurfaceOrder,
  lruSet,
  makeNamedSurfaceIndexKey,
  makeSurfaceKey,
  serializeBoundedJson,
  type ChannelPacket,
  type ChannelPacketBody,
  type ForegroundGateSnapshot,
  type NamedSurfaceEntry,
  type PersistedSurfacePayload,
  type SurfaceMessageOrder,
  type SurfacePreferredSlot,
  type SurfaceRecord,
  type SurfaceSelectionCandidate,
  type SurfaceStoreSnapshot,
} from './types';

function createHtmlSurfaceStore() {
  const senderId = `orb-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 8)}`;
  const records = new Map<string, SurfaceRecord>();
  const states = new Map<string, { value: unknown; updatedAt: number }>();
  const namedStates = new Map<string, NamedSurfaceEntry>();

  let rightStageByTask: Record<string, string> = {};
  let activeRightTaskId = '';
  let manualRightOpenSeqByTask: Record<string, number> = {};
  let rightSlotOccupiedByTask: Record<string, boolean> = {};
  let windowOpenKeys: Record<string, boolean> = {};
  let selectionByTask: Record<string, SurfaceSelectionCandidate> = {};
  let latestAttemptByTask: Record<string, string> = {};
  let latestTopKeyByTask: Record<string, string> = {};
  let lastHeightByKey: Record<string, number> = {};
  let reclaimedInlineKeys: Record<string, boolean> = {};

  const liveEventIdsByTask = new Map<string, Set<string>>();
  const autoOpenSettledKeys = new Set<string>();
  const dismissedKeys = new Set<string>();
  const foregroundGates = new Map<string, () => ForegroundGateSnapshot>();
  const externalStateListeners = new Map<string, Set<(state: unknown) => void>>();
  const slotTransferListeners = new Set<(pkt: Extract<ChannelPacket, { kind: 'slot-transfer' }>) => void>();
  const revisionAdvanceListeners = new Set<(pkt: Extract<ChannelPacket, { kind: 'revision-advance' }>) => void>();

  const listeners = new Set<() => void>();
  let version = 0;
  let hydrated = false;
  let channel: BroadcastChannel | null = null;
  let snapshot: SurfaceStoreSnapshot = buildSnapshot();

  function setRightStageForTask(taskId: string, surfaceKey: string) {
    const next: Record<string, string> = {};
    for (const [tid, sk] of Object.entries(rightStageByTask)) {
      if (tid !== taskId) next[tid] = sk;
    }
    next[taskId] = surfaceKey;
    activeRightTaskId = taskId;
    const keys = Object.keys(next);
    if (keys.length > SURFACE_MAX_RIGHT_TASKS) {
      for (const tid of keys) {
        if (Object.keys(next).length <= SURFACE_MAX_RIGHT_TASKS) break;
        if (tid === taskId || foregroundGates.has(tid)) continue;
        delete next[tid];
      }
      for (const tid of Object.keys(next)) {
        if (Object.keys(next).length <= SURFACE_MAX_RIGHT_TASKS) break;
        if (tid === taskId) continue;
        delete next[tid];
      }
    }
    rightStageByTask = next;
  }

  function addWindowOpenKey(surfaceKey: string) {
    const next: Record<string, boolean> = {};
    for (const k of Object.keys(windowOpenKeys)) {
      if (k !== surfaceKey) next[k] = true;
    }
    next[surfaceKey] = true;
    for (const k of Object.keys(next)) {
      if (Object.keys(next).length <= SURFACE_MAX_WINDOW_KEYS) break;
      if (k === surfaceKey) continue;
      delete next[k];
    }
    windowOpenKeys = next;
  }

  function isPinnedSurfaceKey(surfaceKey: string): boolean {
    if (!surfaceKey) return false;
    if (windowOpenKeys[surfaceKey]) return true;
    if (foregroundGates.size > 0) {
      for (const fgTaskId of foregroundGates.keys()) {
        if (rightStageByTask[fgTaskId] === surfaceKey) return true;
      }
      return false;
    }
    return Boolean(activeRightTaskId && rightStageByTask[activeRightTaskId] === surfaceKey);
  }

  function isPinnedNamedEntry(_idxKey: string, entry: NamedSurfaceEntry): boolean {
    return isPinnedSurfaceKey(entry.latestSurfaceKey);
  }

  function currentWorkspaceScope(): string {
    return workspaceKey('surface');
  }

  function buildSnapshot(): SurfaceStoreSnapshot {
    const recObj: Record<string, SurfaceRecord> = {};
    for (const [k, v] of records) recObj[k] = v;
    const stateObj: Record<string, unknown> = {};
    for (const [k, v] of states) stateObj[k] = v.value;
    return {
      version,
      records: recObj,
      states: stateObj,
      rightStageByTask: { ...rightStageByTask },
      manualRightOpenSeqByTask: { ...manualRightOpenSeqByTask },
      rightSlotOccupiedByTask: { ...rightSlotOccupiedByTask },
      windowOpenKeys: { ...windowOpenKeys },
      selectionByTask: { ...selectionByTask },
      latestAttemptByTask: { ...latestAttemptByTask },
      latestTopKeyByTask: { ...latestTopKeyByTask },
      lastHeightByKey: { ...lastHeightByKey },
      reclaimedInlineKeys: { ...reclaimedInlineKeys },
    };
  }

  function emit() {
    version += 1;
    snapshot = buildSnapshot();
    for (const fn of listeners) fn();
  }

  function storageKey(): string {
    return workspaceKey(SURFACE_STORAGE_KEY_BASE);
  }

  function persist() {
    if (isPreview || typeof sessionStorage === 'undefined') return;
    try {
      const payload: PersistedSurfacePayload = {
        records: [...records.entries()],
        states: [...states.entries()],
        namedStates: [...namedStates.entries()],
      };
      sessionStorage.setItem(storageKey(), JSON.stringify(payload));
    } catch {
      // ignore storage quota errors
    }
  }

  function hydrate() {
    if (hydrated) return;
    hydrated = true;
    if (isPreview || typeof sessionStorage === 'undefined') return;
    try {
      const raw = sessionStorage.getItem(storageKey());
      if (!raw) return;
      const parsed = JSON.parse(raw) as Partial<PersistedSurfacePayload>;
      if (Array.isArray(parsed.records)) {
        for (const entry of parsed.records) {
          if (!Array.isArray(entry) || entry.length !== 2) continue;
          const [k, rec] = entry;
          if (typeof k === 'string' && rec && typeof rec === 'object' && typeof rec.code === 'string') {
            lruSet(records, k, rec, SURFACE_MAX_ENTRIES, (sk) => isPinnedSurfaceKey(sk));
          }
        }
      }
      if (Array.isArray(parsed.states)) {
        for (const entry of parsed.states) {
          if (!Array.isArray(entry) || entry.length !== 2) continue;
          const [k, st] = entry;
          if (typeof k === 'string' && st && typeof st === 'object' && serializeBoundedJson(st.value) !== null) {
            lruSet(states, k, { value: st.value, updatedAt: Number(st.updatedAt) || 0 }, SURFACE_MAX_ENTRIES, (sk) => isPinnedSurfaceKey(sk));
          }
        }
      }
      if (Array.isArray(parsed.namedStates)) {
        for (const entry of parsed.namedStates) {
          if (!Array.isArray(entry) || entry.length !== 2) continue;
          const [k, st] = entry;
          if (typeof k === 'string' && st && typeof st === 'object' && serializeBoundedJson(st.value) !== null) {
            lruSet(
              namedStates,
              k,
              {
                value: st.value,
                latestSurfaceKey: typeof st.latestSurfaceKey === 'string' ? st.latestSurfaceKey : '',
                ...(st.latestOrder ? { latestOrder: st.latestOrder } : {}),
                updatedAt: Number(st.updatedAt) || 0,
              },
              SURFACE_MAX_ENTRIES,
              isPinnedNamedEntry,
            );
          }
        }
      }
      snapshot = buildSnapshot();
    } catch {
      // ignore corrupted sessionStorage
    }
  }

  function notifyExternalState(surfaceKey: string, value: unknown) {
    const subs = externalStateListeners.get(surfaceKey);
    if (!subs) return;
    for (const fn of subs) fn(value);
  }

  function ensureChannel(): BroadcastChannel | null {
    if (channel) return channel;
    if (typeof BroadcastChannel === 'undefined') return null;
    try {
      channel = new BroadcastChannel(SURFACE_CHANNEL_NAME);
      channel.onmessage = (ev: MessageEvent) => {
        const pkt = ev.data as ChannelPacket | undefined;
        if (!pkt || typeof pkt !== 'object' || pkt.senderId === senderId) return;
        // Isolate preview, direct-Hub, and desktop-gateway workspaces sharing the same origin.
        if (pkt.workspaceScope !== currentWorkspaceScope()) return;
        handleChannelPacket(pkt);
      };
    } catch {
      channel = null;
    }
    return channel;
  }

  function postChannel(pkt: ChannelPacketBody) {
    const ch = ensureChannel();
    if (!ch) return;
    try {
      const full: ChannelPacket = {
        ...pkt,
        senderId,
        workspaceScope: currentWorkspaceScope(),
      };
      ch.postMessage(full);
    } catch {
      // ignore closed or non-cloneable channel errors
    }
  }

  function applyStateInternal(
    surfaceKey: string,
    taskId: string,
    explicitId: string | undefined,
    nextState: unknown,
    updatedAt: number,
    broadcast: boolean,
    notifyLocal = false,
  ): boolean {
    hydrate();
    const encoded = serializeBoundedJson(nextState);
    if (encoded === null) return false;
    const normalized = JSON.parse(encoded) as unknown;
    lruSet(states, surfaceKey, { value: normalized, updatedAt }, SURFACE_MAX_ENTRIES, (sk) => isPinnedSurfaceKey(sk));
    if (explicitId) {
      const idxKey = makeNamedSurfaceIndexKey(taskId, explicitId);
      const prevNamed = namedStates.get(idxKey);
      const rec = records.get(surfaceKey);
      const isOlderThanNamed = Boolean(
        prevNamed &&
          prevNamed.latestSurfaceKey &&
          prevNamed.latestSurfaceKey !== surfaceKey &&
          compareSurfaceOrder(rec?.order, prevNamed.latestOrder) < 0,
      );
      if (!isOlderThanNamed) {
        lruSet(
          namedStates,
          idxKey,
          {
            value: normalized,
            latestSurfaceKey: prevNamed?.latestSurfaceKey || surfaceKey,
            latestOrder: rec?.order ?? prevNamed?.latestOrder,
            updatedAt,
          },
          SURFACE_MAX_ENTRIES,
          isPinnedNamedEntry,
        );
      }
    }
    persist();
    emit();
    if (notifyLocal) {
      notifyExternalState(surfaceKey, normalized);
    }
    if (broadcast) {
      postChannel({
        kind: 'state-update',
        surfaceKey,
        taskId,
        ...(explicitId ? { explicitId } : {}),
        state: normalized,
        updatedAt,
      });
    }
    return true;
  }

  function handleChannelPacket(pkt: ChannelPacket) {
    hydrate();
    switch (pkt.kind) {
      case 'state-update': {
        applyStateInternal(pkt.surfaceKey, pkt.taskId, pkt.explicitId, pkt.state, pkt.updatedAt, false, true);
        break;
      }
      case 'selection-update': {
        if (pkt.selection) {
          selectionByTask = { ...selectionByTask, [pkt.taskId]: pkt.selection };
        } else if (selectionByTask[pkt.taskId]) {
          const next = { ...selectionByTask };
          delete next[pkt.taskId];
          selectionByTask = next;
        }
        emit();
        break;
      }
      case 'code-update': {
        if (pkt.record?.surfaceKey) {
          lruSet(records, pkt.record.surfaceKey, pkt.record, SURFACE_MAX_ENTRIES, (sk) => isPinnedSurfaceKey(sk));
          persist();
          emit();
        }
        break;
      }
      case 'revision-advance': {
        if (pkt.record?.surfaceKey) {
          const idxKey = makeNamedSurfaceIndexKey(pkt.taskId, pkt.explicitId);
          const prevNamed = namedStates.get(idxKey);
          const isOlder = Boolean(
            prevNamed &&
              prevNamed.latestSurfaceKey !== pkt.record.surfaceKey &&
              compareSurfaceOrder(pkt.record.order, prevNamed.latestOrder) < 0,
          );
          lruSet(records, pkt.record.surfaceKey, pkt.record, SURFACE_MAX_ENTRIES, (sk) => isPinnedSurfaceKey(sk));
          if (!isOlder && pkt.hasState && serializeBoundedJson(pkt.state) !== null) {
            lruSet(states, pkt.record.surfaceKey, { value: pkt.state, updatedAt: pkt.record.updatedAt }, SURFACE_MAX_ENTRIES, (sk) => isPinnedSurfaceKey(sk));
          }
          persist();
          emit();
          if (!isOlder) {
            for (const fn of revisionAdvanceListeners) fn(pkt);
          }
        }
        break;
      }
      case 'window-opened': {
        addWindowOpenKey(pkt.surfaceKey);
        if (rightStageByTask[pkt.taskId] === pkt.surfaceKey) {
          const nextRight = { ...rightStageByTask };
          delete nextRight[pkt.taskId];
          rightStageByTask = nextRight;
        }
        emit();
        break;
      }
      case 'window-closed': {
        if (windowOpenKeys[pkt.surfaceKey]) {
          const nextWin = { ...windowOpenKeys };
          delete nextWin[pkt.surfaceKey];
          windowOpenKeys = nextWin;
          emit();
        }
        break;
      }
      case 'slot-transfer': {
        if (pkt.record?.surfaceKey) {
          lruSet(records, pkt.record.surfaceKey, pkt.record, SURFACE_MAX_ENTRIES, (sk) => isPinnedSurfaceKey(sk));
        }
        if (pkt.hasState && serializeBoundedJson(pkt.state) !== null) {
          lruSet(states, pkt.surfaceKey, { value: pkt.state, updatedAt: Date.now() }, SURFACE_MAX_ENTRIES, (sk) => isPinnedSurfaceKey(sk));
        }
        if (pkt.targetSlot === 'right') {
          const nextWin = { ...windowOpenKeys };
          delete nextWin[pkt.surfaceKey];
          windowOpenKeys = nextWin;
          setRightStageForTask(pkt.taskId, pkt.surfaceKey);
          manualRightOpenSeqByTask = {
            ...manualRightOpenSeqByTask,
            [pkt.taskId]: (manualRightOpenSeqByTask[pkt.taskId] ?? 0) + 1,
          };
          dismissedKeys.delete(pkt.surfaceKey);
          persist();
          emit();
        } else if (pkt.targetSlot === 'top') {
          const nextWin = { ...windowOpenKeys };
          delete nextWin[pkt.surfaceKey];
          windowOpenKeys = nextWin;
          if (rightStageByTask[pkt.taskId] === pkt.surfaceKey) {
            const nextRight = { ...rightStageByTask };
            delete nextRight[pkt.taskId];
            rightStageByTask = nextRight;
          }
          reclaimedInlineKeys = { ...reclaimedInlineKeys, [pkt.surfaceKey]: true };
          persist();
          emit();
        }
        for (const fn of slotTransferListeners) fn(pkt);
        break;
      }
      case 'request-snapshot': {
        let rec = records.get(pkt.surfaceKey);
        if (!rec && pkt.explicitId) {
          const idx = namedStates.get(makeNamedSurfaceIndexKey(pkt.taskId, pkt.explicitId));
          if (idx?.latestSurfaceKey) {
            rec = records.get(idx.latestSurfaceKey);
          }
        }
        if (rec) {
          const st = states.get(rec.surfaceKey);
          postChannel({
            kind: 'snapshot-reply',
            record: rec,
            ...(st ? { state: st.value, hasState: true } : {}),
          });
        }
        break;
      }
      case 'snapshot-reply': {
        if (pkt.record?.surfaceKey) {
          lruSet(records, pkt.record.surfaceKey, pkt.record, SURFACE_MAX_ENTRIES, (sk) => isPinnedSurfaceKey(sk));
          if (pkt.hasState && !states.has(pkt.record.surfaceKey) && serializeBoundedJson(pkt.state) !== null) {
            lruSet(states, pkt.record.surfaceKey, { value: pkt.state, updatedAt: pkt.record.updatedAt }, SURFACE_MAX_ENTRIES, (sk) => isPinnedSurfaceKey(sk));
          }
          persist();
          emit();
        }
        break;
      }
    }
  }

  return {
    subscribe(fn: () => void): () => void {
      hydrate();
      ensureChannel();
      listeners.add(fn);
      return () => {
        listeners.delete(fn);
      };
    },

    getSnapshot(): SurfaceStoreSnapshot {
      hydrate();
      return snapshot;
    },

    subscribeExternalState(surfaceKey: string, fn: (state: unknown) => void): () => void {
      ensureChannel();
      let set = externalStateListeners.get(surfaceKey);
      if (!set) {
        set = new Set();
        externalStateListeners.set(surfaceKey, set);
      }
      set.add(fn);
      return () => {
        const cur = externalStateListeners.get(surfaceKey);
        if (!cur) return;
        cur.delete(fn);
        if (cur.size === 0) externalStateListeners.delete(surfaceKey);
      };
    },

    subscribeSlotTransfer(fn: (pkt: Extract<ChannelPacket, { kind: 'slot-transfer' }>) => void): () => void {
      ensureChannel();
      slotTransferListeners.add(fn);
      return () => {
        slotTransferListeners.delete(fn);
      };
    },

    subscribeRevisionAdvance(fn: (pkt: Extract<ChannelPacket, { kind: 'revision-advance' }>) => void): () => void {
      ensureChannel();
      revisionAdvanceListeners.add(fn);
      return () => {
        revisionAdvanceListeners.delete(fn);
      };
    },

    registerSurface(input: {
      taskId: string;
      rootMessageId: string;
      blockId: string;
      explicitId?: string;
      title: string;
      preferredSlot: SurfacePreferredSlot;
      height?: number;
      code: string;
      order?: SurfaceMessageOrder;
    }): SurfaceRecord {
      hydrate();
      ensureChannel();
      const surfaceKey = makeSurfaceKey(input.taskId, input.rootMessageId, input.blockId);
      const existing = records.get(surfaceKey);
      const now = Date.now();
      const effectiveOrder = input.order ?? existing?.order;

      if (
        existing &&
        existing.code === input.code &&
        existing.title === input.title &&
        existing.preferredSlot === input.preferredSlot &&
        existing.height === input.height &&
        existing.explicitId === input.explicitId &&
        compareSurfaceOrder(effectiveOrder, existing.order) === 0
      ) {
        return existing;
      }

      const isCodeChanged = Boolean(existing && existing.code !== input.code);
      const record: SurfaceRecord = {
        surfaceKey,
        taskId: input.taskId,
        rootMessageId: input.rootMessageId,
        blockId: input.blockId,
        ...(input.explicitId ? { explicitId: input.explicitId } : {}),
        title: input.title,
        preferredSlot: input.preferredSlot,
        ...(input.height !== undefined ? { height: input.height } : {}),
        ...(effectiveOrder ? { order: effectiveOrder } : {}),
        code: input.code,
        revision: existing ? (isCodeChanged ? existing.revision + 1 : existing.revision) : 1,
        updatedAt: now,
      };

      lruSet(records, surfaceKey, record, SURFACE_MAX_ENTRIES, (sk) => isPinnedSurfaceKey(sk));

      let hasSeededState = false;
      let advancedNamed = false;

      if (input.explicitId) {
        const idxKey = makeNamedSurfaceIndexKey(input.taskId, input.explicitId);
        const priorNamed = namedStates.get(idxKey);
        const activeRightKey = rightStageByTask[input.taskId];
        const activeRec = activeRightKey ? records.get(activeRightKey) : undefined;

        const isOlderThanNamed = Boolean(
          priorNamed &&
            priorNamed.latestSurfaceKey &&
            priorNamed.latestSurfaceKey !== surfaceKey &&
            compareSurfaceOrder(effectiveOrder, priorNamed.latestOrder) < 0,
        );
        const isOlderThanActiveRight = Boolean(
          activeRec &&
            activeRec.surfaceKey !== surfaceKey &&
            activeRec.explicitId === input.explicitId &&
            compareSurfaceOrder(effectiveOrder, activeRec.order) < 0,
        );
        const isHistoricalBackfill = isOlderThanNamed || isOlderThanActiveRight;

        if (!isHistoricalBackfill) {
          // Seed initial state for a newer turn emitting the same explicit ID.
          if (!states.has(surfaceKey) && priorNamed) {
            lruSet(states, surfaceKey, { value: priorNamed.value, updatedAt: now }, SURFACE_MAX_ENTRIES, (sk) => isPinnedSurfaceKey(sk));
            hasSeededState = true;
          }

          const currentStateEntry = states.get(surfaceKey);
          const latestStateValue = currentStateEntry ? currentStateEntry.value : priorNamed?.value;
          lruSet(
            namedStates,
            idxKey,
            {
              value: latestStateValue ?? null,
              latestSurfaceKey: surfaceKey,
              ...(effectiveOrder ? { latestOrder: effectiveOrder } : {}),
              updatedAt: now,
            },
            SURFACE_MAX_ENTRIES,
            isPinnedNamedEntry,
          );

          // If Right Stage is currently open on an older revision of this explicitId in the same task,
          // smoothly advance the active right stage to the new revision while preserving state.
          if (activeRightKey && activeRightKey !== surfaceKey && activeRec?.explicitId === input.explicitId) {
            if (!states.has(surfaceKey) && states.has(activeRightKey)) {
              const carried = states.get(activeRightKey)!;
              lruSet(states, surfaceKey, { value: carried.value, updatedAt: now }, SURFACE_MAX_ENTRIES, (sk) => isPinnedSurfaceKey(sk));
              hasSeededState = true;
            }
            setRightStageForTask(input.taskId, surfaceKey);
            autoOpenSettledKeys.add(surfaceKey);
            advancedNamed = true;
          }

          // Notify any pop-out window watching this (taskId, explicitId) to advance smoothly.
          if (!existing) {
            const carriedState = states.get(surfaceKey);
            postChannel({
              kind: 'revision-advance',
              taskId: input.taskId,
              explicitId: input.explicitId,
              record,
              ...(carriedState ? { state: carriedState.value, hasState: true } : {}),
            });
          }
        }
      }

      if (isCodeChanged) {
        postChannel({ kind: 'code-update', record });
      }

      if (input.preferredSlot === 'top') {
        const curLatestTopKey = latestTopKeyByTask[input.taskId];
        const curLatestTopRec = curLatestTopKey ? records.get(curLatestTopKey) : undefined;
        if (!curLatestTopRec || compareSurfaceOrder(effectiveOrder, curLatestTopRec.order) >= 0) {
          latestTopKeyByTask = { ...latestTopKeyByTask, [input.taskId]: surfaceKey };
        }
      }

      if (hasSeededState || advancedNamed || !existing || isCodeChanged) {
        persist();
        emit();
      }
      return record;
    },

    getRecord(surfaceKey: string): SurfaceRecord | undefined {
      hydrate();
      return records.get(surfaceKey);
    },

    getState(surfaceKey: string): unknown {
      hydrate();
      const hit = states.get(surfaceKey);
      return hit ? hit.value : null;
    },

    setState(surfaceKey: string, nextState: unknown, opts?: { broadcast?: boolean }): boolean {
      hydrate();
      const rec = records.get(surfaceKey);
      return applyStateInternal(
        surfaceKey,
        rec?.taskId ?? '',
        rec?.explicitId,
        nextState,
        Date.now(),
        opts?.broadcast !== false,
        false,
      );
    },

    setSelection(candidate: Omit<SurfaceSelectionCandidate, 'updatedAt'>): void {
      hydrate();
      const entry: SurfaceSelectionCandidate = {
        ...candidate,
        updatedAt: Date.now(),
      };
      selectionByTask = { ...selectionByTask, [candidate.taskId]: entry };
      emit();
      postChannel({ kind: 'selection-update', taskId: candidate.taskId, selection: entry });
    },

    clearSelection(taskId: string): void {
      if (!selectionByTask[taskId]) return;
      const next = { ...selectionByTask };
      delete next[taskId];
      selectionByTask = next;
      emit();
      postChannel({ kind: 'selection-update', taskId, selection: null });
    },

    setLastHeight(surfaceKey: string, height: number): void {
      const clamped = clampSurfaceTopHeight(height, SURFACE_TOP_HEIGHT_MAX);
      if (lastHeightByKey[surfaceKey] === clamped) return;
      lastHeightByKey = { ...lastHeightByKey, [surfaceKey]: clamped };
      emit();
    },

    setTaskLatestAttempt(taskId: string, attemptId: string | undefined): void {
      if (!taskId || !attemptId) return;
      if (latestAttemptByTask[taskId] === attemptId) return;
      latestAttemptByTask = { ...latestAttemptByTask, [taskId]: attemptId };
      emit();
    },

    setRightSlotOccupied(taskId: string, occupied: boolean): void {
      if (!taskId) return;
      if (Boolean(rightSlotOccupiedByTask[taskId]) === occupied) return;
      rightSlotOccupiedByTask = { ...rightSlotOccupiedByTask, [taskId]: occupied };
      emit();
    },

    openInRightStage(taskId: string, surfaceKey: string, opts?: { manual?: boolean }): void {
      hydrate();
      if (!taskId || !surfaceKey) return;
      const manual = opts?.manual !== false;
      const wasWindow = Boolean(windowOpenKeys[surfaceKey]);
      if (wasWindow) {
        const nextWin = { ...windowOpenKeys };
        delete nextWin[surfaceKey];
        windowOpenKeys = nextWin;
      }
      if (reclaimedInlineKeys[surfaceKey]) {
        const nextInline = { ...reclaimedInlineKeys };
        delete nextInline[surfaceKey];
        reclaimedInlineKeys = nextInline;
      }
      setRightStageForTask(taskId, surfaceKey);
      if (manual) {
        dismissedKeys.delete(surfaceKey);
        manualRightOpenSeqByTask = {
          ...manualRightOpenSeqByTask,
          [taskId]: (manualRightOpenSeqByTask[taskId] ?? 0) + 1,
        };
      }
      emit();
      if (wasWindow) {
        const rec = records.get(surfaceKey);
        const st = states.get(surfaceKey);
        postChannel({
          kind: 'slot-transfer',
          taskId,
          surfaceKey,
          targetSlot: 'right',
          ...(rec ? { record: rec } : {}),
          ...(st ? { state: st.value, hasState: true } : {}),
        });
      }
    },

    closeRightStage(taskId: string): void {
      if (!taskId || !rightStageByTask[taskId]) return;
      const next = { ...rightStageByTask };
      delete next[taskId];
      rightStageByTask = next;
      emit();
    },

    dismissRightStage(taskId: string, surfaceKey?: string): void {
      const targetKey = surfaceKey ?? rightStageByTask[taskId];
      if (targetKey) {
        dismissedKeys.add(targetKey);
      }
      if (rightStageByTask[taskId]) {
        const next = { ...rightStageByTask };
        delete next[taskId];
        rightStageByTask = next;
        emit();
      }
    },

    reclaimToInline(taskId: string, surfaceKey: string): void {
      hydrate();
      const wasWindow = Boolean(windowOpenKeys[surfaceKey]);
      if (wasWindow) {
        const nextWin = { ...windowOpenKeys };
        delete nextWin[surfaceKey];
        windowOpenKeys = nextWin;
      }
      if (rightStageByTask[taskId] === surfaceKey) {
        const nextRight = { ...rightStageByTask };
        delete nextRight[taskId];
        rightStageByTask = nextRight;
        dismissedKeys.add(surfaceKey);
      }
      reclaimedInlineKeys = { ...reclaimedInlineKeys, [surfaceKey]: true };
      emit();
      if (wasWindow) {
        postChannel({
          kind: 'slot-transfer',
          taskId,
          surfaceKey,
          targetSlot: 'top',
        });
      }
    },

    clearReclaimedInline(surfaceKey: string): void {
      if (!reclaimedInlineKeys[surfaceKey]) return;
      const next = { ...reclaimedInlineKeys };
      delete next[surfaceKey];
      reclaimedInlineKeys = next;
      emit();
    },

    markWindowOpened(taskId: string, surfaceKey: string, broadcast = true): void {
      hydrate();
      addWindowOpenKey(surfaceKey);
      if (rightStageByTask[taskId] === surfaceKey) {
        const nextRight = { ...rightStageByTask };
        delete nextRight[taskId];
        rightStageByTask = nextRight;
      }
      persist();
      emit();
      if (broadcast) {
        postChannel({ kind: 'window-opened', taskId, surfaceKey });
      }
    },

    markWindowClosed(taskId: string, surfaceKey: string, broadcast = true): void {
      if (windowOpenKeys[surfaceKey]) {
        const nextWin = { ...windowOpenKeys };
        delete nextWin[surfaceKey];
        windowOpenKeys = nextWin;
        emit();
      }
      if (broadcast) {
        postChannel({ kind: 'window-closed', taskId, surfaceKey });
      }
    },

    transferFromWindowToRight(taskId: string, surfaceKey: string): void {
      hydrate();
      const rec = records.get(surfaceKey);
      const st = states.get(surfaceKey);
      if (windowOpenKeys[surfaceKey]) {
        const nextWin = { ...windowOpenKeys };
        delete nextWin[surfaceKey];
        windowOpenKeys = nextWin;
      }
      persist();
      emit();
      postChannel({
        kind: 'slot-transfer',
        taskId,
        surfaceKey,
        targetSlot: 'right',
        ...(rec ? { record: rec } : {}),
        ...(st ? { state: st.value, hasState: true } : {}),
      });
    },

    requestSnapshot(taskId: string, surfaceKey: string, explicitId?: string): void {
      ensureChannel();
      postChannel({
        kind: 'request-snapshot',
        taskId,
        surfaceKey,
        ...(explicitId ? { explicitId } : {}),
      });
    },

    hasForegroundGate(taskId: string): boolean {
      return Boolean(taskId && foregroundGates.has(taskId));
    },

    markLiveEventId(eventId: string, taskId?: string): void {
      const trimmed = eventId.trim();
      const tid = taskId?.trim() ?? '';
      if (!trimmed || !tid) return;
      // Scope live auto-open eligibility strictly to an active foreground session mount.
      if (!foregroundGates.has(tid)) return;
      if (typeof document !== 'undefined' && document.visibilityState !== 'visible') return;
      let set = liveEventIdsByTask.get(tid);
      if (!set) {
        set = new Set<string>();
        liveEventIdsByTask.set(tid, set);
      }
      set.delete(trimmed);
      set.add(trimmed);
      while (set.size > LIVE_EVENT_ID_LIMIT) {
        const oldest = set.values().next().value;
        if (oldest === undefined) break;
        set.delete(oldest);
      }
    },

    clearLiveEventIdsForTask(taskId: string): void {
      if (!taskId) return;
      liveEventIdsByTask.delete(taskId);
    },

    isLiveArrivedMessage(taskId: string, rootMessageId: string, eventIds?: readonly string[]): boolean {
      const set = liveEventIdsByTask.get(taskId);
      if (!set || set.size === 0) return false;
      if (rootMessageId && set.has(rootMessageId)) return true;
      if (eventIds) {
        for (const id of eventIds) {
          if (id && set.has(id)) return true;
        }
      }
      return false;
    },

    registerForegroundGate(taskId: string, probe: () => ForegroundGateSnapshot): () => void {
      foregroundGates.set(taskId, probe);
      return () => {
        if (foregroundGates.get(taskId) === probe) {
          foregroundGates.delete(taskId);
          liveEventIdsByTask.delete(taskId);
        }
      };
    },

    /**
     * Evaluates all 6 non-intrusive auto-open gates AT MOST ONCE when a closed `slot="right"` surface
     * becomes ready. Never queues a delayed popup if any gate fails, and never triggers on `editOf`.
     */
    tryAutoOpenRightStage(params: {
      taskId: string;
      surfaceKey: string;
      preferredSlot: SurfacePreferredSlot;
      rootMessageId: string;
      eventIds?: readonly string[];
      isEdited?: boolean;
    }): boolean {
      hydrate();
      const { taskId, surfaceKey, preferredSlot, rootMessageId, eventIds, isEdited } = params;

      // Gate 1: Block explicitly requests slot="right".
      if (preferredSlot !== 'right') return false;

      // Never trigger auto-open from an in-place bus_say editOf update.
      if (isEdited) {
        autoOpenSettledKeys.add(surfaceKey);
        return false;
      }

      // Gate 6: Never auto-open twice or after manual user dismissal.
      if (autoOpenSettledKeys.has(surfaceKey) || dismissedKeys.has(surfaceKey)) {
        return false;
      }

      // Mark settled immediately so failed gates never queue a delayed popup.
      autoOpenSettledKeys.add(surfaceKey);

      // Gate 2: Message event ID must have arrived live during the current foreground session mount.
      if (!this.isLiveArrivedMessage(taskId, rootMessageId, eventIds)) return false;

      // Gate 3: Foreground visible, at bottom, and not actively typing / IME-composing / editing queue.
      const gateProbe = foregroundGates.get(taskId);
      if (!gateProbe) return false;
      const fg = gateProbe();
      if (!fg.isForeground || !fg.atBottom || fg.composerBusy) return false;

      // Gate 4: Right slot is not occupied by ChildSessionDrawer, Hebi8 docks, ReviewOverlay, or another open surface.
      if (useWorkbenchStore.getState().review !== null) return false;
      if (rightSlotOccupiedByTask[taskId]) return false;
      if (rightStageByTask[taskId] && rightStageByTask[taskId] !== surfaceKey) return false;
      if (windowOpenKeys[surfaceKey]) return false;

      // Gate 5: Desktop viewport width >= 860.
      const viewportW = typeof window !== 'undefined' ? window.innerWidth : 0;
      if (viewportW < SURFACE_MIN_AUTO_OPEN_WIDTH) return false;

      setRightStageForTask(taskId, surfaceKey);
      emit();
      return true;
    },

    isDismissed(surfaceKey: string): boolean {
      return dismissedKeys.has(surfaceKey);
    },

    resetForTests(): void {
      records.clear();
      states.clear();
      namedStates.clear();
      rightStageByTask = {};
      activeRightTaskId = '';
      manualRightOpenSeqByTask = {};
      rightSlotOccupiedByTask = {};
      windowOpenKeys = {};
      selectionByTask = {};
      latestAttemptByTask = {};
      latestTopKeyByTask = {};
      lastHeightByKey = {};
      reclaimedInlineKeys = {};
      liveEventIdsByTask.clear();
      autoOpenSettledKeys.clear();
      dismissedKeys.clear();
      foregroundGates.clear();
      externalStateListeners.clear();
      slotTransferListeners.clear();
      revisionAdvanceListeners.clear();
      hydrated = true;
      if (channel) {
        try {
          channel.close();
        } catch {
          // ignore
        }
        channel = null;
      }
      if (!isPreview && typeof sessionStorage !== 'undefined') {
        try {
          sessionStorage.removeItem(storageKey());
        } catch {
          // ignore
        }
      }
      emit();
    },
  };
}

export const htmlSurfaceStore = createHtmlSurfaceStore();

/**
 * Called ONLY from `useRealtimeSync` in the non-replaying `msg.type === 'event'` branch.
 * Stamps newly arrived assistant prose event IDs strictly for the active foreground session
 * (excluding `editOf` in-place edits).
 */
export function stampLiveHtmlSurfaceEvent(ev: EventRecord): void {
  if (!ev || ev.kind !== 'acp.message_batch' || !ev.eventId || !ev.taskId) return;
  const editOf = typeof ev.payload?.editOf === 'string' ? ev.payload.editOf.trim() : '';
  if (editOf) return;
  htmlSurfaceStore.markLiveEventId(ev.eventId, ev.taskId);
}

export function useHtmlSurfaceSnapshot(): SurfaceStoreSnapshot {
  return useSyncExternalStore(htmlSurfaceStore.subscribe, htmlSurfaceStore.getSnapshot);
}

export function useActiveRightSurface(taskId: string | undefined): string | null {
  const snap = useHtmlSurfaceSnapshot();
  if (!taskId) return null;
  return snap.rightStageByTask[taskId] ?? null;
}

export function useManualRightOpenSeq(taskId: string | undefined): number {
  const snap = useHtmlSurfaceSnapshot();
  if (!taskId) return 0;
  return snap.manualRightOpenSeqByTask[taskId] ?? 0;
}
