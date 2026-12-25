import type { QueryClient } from '@tanstack/react-query';
import type { BootstrapResponse, IDEScheme, NetworkSettingsView } from '../generated/protocol';
import { isPreview } from '../preview/mode';
import { api } from './api';
import { isValidIDEScheme } from './ide';
import { useWorkbenchStore } from '../store/useWorkbenchStore';

let preferredIDEWriteSeq = 0;
let preferredIDEPendingWrites = 0;

export function hasPendingPreferredIDEWrite(): boolean {
  return preferredIDEPendingWrites > 0;
}

export function getPreferredIDEWriteSeq(): number {
  return preferredIDEWriteSeq;
}

export function resetPreferredIDESyncStateForTest(): void {
  preferredIDEWriteSeq = 0;
  preferredIDEPendingWrites = 0;
}

function patchCachedPreferredIDE(qc: QueryClient, scheme: IDEScheme): void {
  qc.setQueryData<BootstrapResponse>(['bootstrap'], (old) =>
    old?.setup ? { ...old, setup: { ...old.setup, preferredIde: scheme } } : old,
  );
  qc.setQueryData<NetworkSettingsView>(['network-settings'], (old) =>
    old ? { ...old, preferredIde: scheme } : old,
  );
}

/**
 * Updates preferredIDE immediately in local store + localStorage + React Query cache,
 * and asynchronously persists it to the Hub when outside preview mode.
 */
export function selectAndPersistPreferredIDE(qc: QueryClient, next: IDEScheme): Promise<void> {
  useWorkbenchStore.getState().setPreferredIDE(next);
  patchCachedPreferredIDE(qc, next);
  if (isPreview) return Promise.resolve();

  const seq = ++preferredIDEWriteSeq;
  preferredIDEPendingWrites += 1;

  return api
    .updateNetworkSettings({ preferredIde: next })
    .then((updated) => {
      if (seq !== preferredIDEWriteSeq) return;
      const synced = isValidIDEScheme(updated?.preferredIde) ? updated.preferredIde : next;
      patchCachedPreferredIDE(qc, synced);
    })
    .catch(() => {
      // Silently ignore offline / read-only failures so switching editor never blocks the user.
    })
    .finally(() => {
      preferredIDEPendingWrites = Math.max(0, preferredIDEPendingWrites - 1);
    });
}
