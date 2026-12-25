import type { QueryClient } from '@tanstack/react-query';
import type { BootstrapResponse, IDEScheme, NetworkSettingsView } from '../generated/protocol';
import { isPreview } from '../preview/mode';
import { api } from './api';
import { isValidIDEScheme } from './ide';
import { useWorkbenchStore } from '../store/useWorkbenchStore';

let preferredIDEWriteSeq = 0;
let desiredPreferredIDE: IDEScheme | null = null;
let flushInFlight = false;
let activeFlushPromise: Promise<void> | null = null;
let activeFlushQC: QueryClient | null = null;

export function hasPendingPreferredIDEWrite(): boolean {
  return flushInFlight || desiredPreferredIDE !== null;
}

export function getPreferredIDEWriteSeq(): number {
  return preferredIDEWriteSeq;
}

export function resetPreferredIDESyncStateForTest(): void {
  preferredIDEWriteSeq = 0;
  desiredPreferredIDE = null;
  flushInFlight = false;
  activeFlushPromise = null;
  activeFlushQC = null;
}

function patchCachedPreferredIDE(qc: QueryClient, scheme: IDEScheme): void {
  qc.setQueryData<BootstrapResponse>(['bootstrap'], (old) =>
    old?.setup ? { ...old, setup: { ...old.setup, preferredIde: scheme } } : old,
  );
  qc.setQueryData<NetworkSettingsView>(['network-settings'], (old) =>
    old ? { ...old, preferredIde: scheme } : old,
  );
}

async function runSerializedFlush(): Promise<void> {
  flushInFlight = true;
  try {
    while (desiredPreferredIDE !== null) {
      const target = desiredPreferredIDE;
      desiredPreferredIDE = null;
      const seq = preferredIDEWriteSeq;
      const qc = activeFlushQC;
      try {
        const updated = await api.updateNetworkSettings({ preferredIde: target });
        if (qc && desiredPreferredIDE === null && seq === preferredIDEWriteSeq) {
          const synced = isValidIDEScheme(updated?.preferredIde) ? updated.preferredIde : target;
          patchCachedPreferredIDE(qc, synced);
        }
      } catch {
        // Silently ignore offline / read-only failures so switching editor never blocks the user.
      }
    }
  } finally {
    flushInFlight = false;
    activeFlushPromise = null;
  }
}

/**
 * Updates preferredIDE immediately in local store + localStorage + React Query cache,
 * and serializes Hub persistence so rapid switches always commit the latest pick in order.
 */
export function selectAndPersistPreferredIDE(qc: QueryClient, next: IDEScheme): Promise<void> {
  useWorkbenchStore.getState().setPreferredIDE(next);
  patchCachedPreferredIDE(qc, next);
  if (isPreview) return Promise.resolve();

  preferredIDEWriteSeq += 1;
  desiredPreferredIDE = next;
  activeFlushQC = qc;

  if (!activeFlushPromise) {
    activeFlushPromise = runSerializedFlush();
  }
  return activeFlushPromise;
}
