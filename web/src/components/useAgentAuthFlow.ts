import { useCallback, useEffect, useRef, useState } from 'react';
import type {
  AgentAuthSessionView,
  AgentProbe,
  MachineView,
  SessionAdapter,
} from '../generated/protocol';
import { ApiError, api, errMsg } from '../lib/api';
import { agentAuthSessionKey, isAgentAuthTerminal } from '../lib/v41';
import { toast, useWorkbenchStore } from '../store/useWorkbenchStore';

/** Finds the freshest non-terminal auth session for `(machineId, adapter)` stored in memory. */
export function findActiveAgentAuthSession(
  sessionsById: Readonly<Record<string, AgentAuthSessionView>>,
  machineId: string | undefined,
  adapter: string,
): AgentAuthSessionView | null {
  if (!machineId || !adapter) return null;
  let best: AgentAuthSessionView | null = null;
  for (const sess of Object.values(sessionsById)) {
    if (sess.machineId !== machineId || sess.adapter !== adapter) continue;
    if (isAgentAuthTerminal(sess.status)) continue;
    if (
      !best ||
      sess.updatedAt > best.updatedAt ||
      (sess.updatedAt === best.updatedAt && sess.version > best.version)
    ) {
      best = sess;
    }
  }
  return best;
}

/**
 * Shared inline ACP auth lifecycle hook decoupled from component mount/unmount:
 * - Unmounting (switching tabs or closing Settings) NEVER cancels an active backend session.
 * - Re-mounting on the same `(machineId, adapter)` automatically restores any active session from store.
 * - Only explicit user cancel (`cancelAuthFlow`) or method-switch restart (`startAuthFlow`) cancels a backend session.
 */
export function useAgentAuthFlow(params: {
  isGlobal: boolean;
  machine?: MachineView;
  adapter: SessionAdapter;
  probe?: AgentProbe;
  supportsInAppAuth: boolean;
  onRefreshDone: () => void;
}) {
  const { isGlobal, machine, adapter, probe, supportsInAppAuth, onRefreshDone } = params;
  const machineId = !isGlobal ? machine?.machineId : undefined;

  const initialRecovered = machineId
    ? findActiveAgentAuthSession(useWorkbenchStore.getState().agentAuthSessionsById, machineId, adapter)
    : null;

  const [authOpen, setAuthOpen] = useState(() => Boolean(initialRecovered));
  const [authStarting, setAuthStarting] = useState(false);
  const [authLegacyFallback, setAuthLegacyFallback] = useState(false);
  const [ownedSessionId, setOwnedSessionId] = useState<string | null>(() => initialRecovered?.sessionId ?? null);

  const authStoreKey =
    machineId && ownedSessionId ? agentAuthSessionKey(machineId, adapter, ownedSessionId) : '';
  const authSession = useWorkbenchStore((s) =>
    authStoreKey ? (s.agentAuthSessionsById[authStoreKey] ?? null) : null,
  );
  const activeStoreSessionId = useWorkbenchStore(
    (s) => findActiveAgentAuthSession(s.agentAuthSessionsById, machineId, adapter)?.sessionId ?? null,
  );
  const applyAgentAuthSession = useWorkbenchStore((s) => s.applyAgentAuthSession);
  const clearAgentAuthSession = useWorkbenchStore((s) => s.clearAgentAuthSession);

  const mountedRef = useRef(true);
  const opSeqRef = useRef(0);
  const explicitSeqRef = useRef(0);
  const cancelledIdsRef = useRef<Set<string>>(new Set());
  const ownedSessionIdRef = useRef<string | null>(ownedSessionId);
  ownedSessionIdRef.current = ownedSessionId;
  const authSessionRef = useRef<AgentAuthSessionView | null>(authSession);
  authSessionRef.current = authSession;
  const probeStateRef = useRef(probe?.state);
  probeStateRef.current = probe?.state;
  const prevProbeStateRef = useRef(probe?.state);
  const prevTargetKeyRef = useRef(`${machineId ?? ''}::${adapter}`);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
    };
  }, []);

  // Re-bind cleanly when the hook target `(machineId, adapter)` changes without cancelling prior target's session.
  useEffect(() => {
    const targetKey = `${machineId ?? ''}::${adapter}`;
    if (prevTargetKeyRef.current === targetKey) return;
    prevTargetKeyRef.current = targetKey;
    prevProbeStateRef.current = probe?.state;
    const recovered = findActiveAgentAuthSession(
      useWorkbenchStore.getState().agentAuthSessionsById,
      machineId,
      adapter,
    );
    setAuthStarting(false);
    setAuthLegacyFallback(false);
    if (recovered) {
      setOwnedSessionId(recovered.sessionId);
      ownedSessionIdRef.current = recovered.sessionId;
      setAuthOpen(true);
    } else {
      setOwnedSessionId(null);
      ownedSessionIdRef.current = null;
      setAuthOpen(false);
    }
  }, [machineId, adapter, probe?.state]);

  // Auto-restore if an active session for this `(machineId, adapter)` arrives in store (e.g. resolved from a prior in-flight start).
  useEffect(() => {
    if (!machineId || authOpen || ownedSessionId || !activeStoreSessionId) return;
    if (cancelledIdsRef.current.has(activeStoreSessionId)) return;
    setOwnedSessionId(activeStoreSessionId);
    ownedSessionIdRef.current = activeStoreSessionId;
    setAuthOpen(true);
    setAuthLegacyFallback(false);
    setAuthStarting(false);
  }, [machineId, authOpen, ownedSessionId, activeStoreSessionId]);

  useEffect(() => {
    if (!machineId || !authOpen || !ownedSessionId || authSession?.status !== 'authenticated') return;
    onRefreshDone();
    const targetId = ownedSessionId;
    const timer = window.setTimeout(() => {
      if (!mountedRef.current || ownedSessionIdRef.current !== targetId) return;
      setAuthOpen(false);
      setOwnedSessionId(null);
      clearAgentAuthSession(machineId, adapter, targetId);
    }, 1400);
    return () => window.clearTimeout(timer);
  }, [machineId, authOpen, ownedSessionId, authSession?.status, adapter, clearAgentAuthSession, onRefreshDone]);

  // Auto-close auth card UI ONLY when probe transitions from needs_login -> ready (e.g. external CLI login),
  // preserving ready-state re-login and NEVER cancelling any backend auth session without explicit user action.
  useEffect(() => {
    const prevState = prevProbeStateRef.current;
    prevProbeStateRef.current = probe?.state;
    if (
      machineId &&
      prevState === 'needs_login' &&
      probe?.state === 'ready' &&
      authOpen &&
      authSession?.status !== 'authenticated'
    ) {
      const targetId = ownedSessionIdRef.current;
      opSeqRef.current += 1;
      setAuthOpen(false);
      setAuthStarting(false);
      setOwnedSessionId(null);
      if (targetId) clearAgentAuthSession(machineId, adapter, targetId);
    }
  }, [machineId, probe?.state, authOpen, authSession?.status, adapter, clearAgentAuthSession]);

  const startAuthFlow = useCallback(
    async (methodId?: string) => {
      if (!machineId || !mountedRef.current) return;
      const myOp = ++opSeqRef.current;
      const myExplicitSeq = ++explicitSeqRef.current;
      const startedFromNeedsLogin = probeStateRef.current === 'needs_login';
      const prevOwnedId = ownedSessionIdRef.current;
      const prevOwnedSess = authSessionRef.current;
      setOwnedSessionId(null);
      ownedSessionIdRef.current = null;
      setAuthOpen(true);
      setAuthLegacyFallback(false);

      if (prevOwnedId) {
        cancelledIdsRef.current.add(prevOwnedId);
        clearAgentAuthSession(machineId, adapter, prevOwnedId);
        if (!prevOwnedSess || !isAgentAuthTerminal(prevOwnedSess.status)) {
          await api.cancelAgentAuth(machineId, adapter, prevOwnedId).catch(() => {});
        }
      }
      if (!mountedRef.current || opSeqRef.current !== myOp) return;

      if (!supportsInAppAuth) {
        setAuthStarting(false);
        setAuthLegacyFallback(true);
        return;
      }
      setAuthStarting(true);
      try {
        const res = await api.startAgentAuth(machineId, adapter, methodId ? { methodId } : {});
        // Cancel late backend sessions ONLY when the user explicitly cancelled or restarted the flow.
        if (explicitSeqRef.current !== myExplicitSeq) {
          if (res.session?.sessionId && !isAgentAuthTerminal(res.session.status)) {
            void api.cancelAgentAuth(machineId, adapter, res.session.sessionId).catch(() => {});
          }
          return;
        }
        // If an external CLI login already converged needs_login -> ready while start was in-flight,
        // stay quietly closed without calling cancelAgentAuth.
        if (startedFromNeedsLogin && probeStateRef.current === 'ready') {
          return;
        }
        // Persist into global store even if component unmounted mid-request so switching back restores it.
        useWorkbenchStore.getState().applyAgentAuthSession(res.session);
        if (!mountedRef.current || opSeqRef.current !== myOp) return;
        setOwnedSessionId(res.session.sessionId);
        ownedSessionIdRef.current = res.session.sessionId;
      } catch (e) {
        if (!mountedRef.current || opSeqRef.current !== myOp) return;
        if (e instanceof ApiError && (e.status === 501 || e.code === 'ERR_CAPABILITY_UNSUPPORTED')) {
          setAuthLegacyFallback(true);
        } else {
          toast(errMsg(e), 'err');
          setAuthOpen(false);
        }
      } finally {
        if (mountedRef.current && opSeqRef.current === myOp) setAuthStarting(false);
      }
    },
    [machineId, adapter, supportsInAppAuth, clearAgentAuthSession],
  );

  const cancelAuthFlow = useCallback(async () => {
    if (!machineId) return;
    opSeqRef.current += 1;
    explicitSeqRef.current += 1;
    const ownedId = ownedSessionIdRef.current;
    const ownedSess = authSessionRef.current;
    setAuthOpen(false);
    setAuthStarting(false);
    setAuthLegacyFallback(false);
    setOwnedSessionId(null);
    ownedSessionIdRef.current = null;
    if (ownedId) {
      cancelledIdsRef.current.add(ownedId);
      clearAgentAuthSession(machineId, adapter, ownedId);
      if (!ownedSess || !isAgentAuthTerminal(ownedSess.status)) {
        try {
          await api.cancelAgentAuth(machineId, adapter, ownedId);
        } catch {
          // ignore cancel failure
        }
      }
    }
  }, [machineId, adapter, clearAgentAuthSession]);

  return {
    authOpen,
    authStarting,
    authLegacyFallback,
    authSession,
    mountedRef,
    opSeqRef,
    startAuthFlow,
    cancelAuthFlow,
    applyAgentAuthSession,
  };
}
