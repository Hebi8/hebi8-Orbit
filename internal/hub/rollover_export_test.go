package hub

import (
	"context"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"github.com/Hebi8/hebi8-Orbit/internal/store"
)

// RecoverOrphanedRolloverRunsForTest exposes recoverOrphanedRolloverRuns for deterministic
// race/interleaving regression tests in package hub_test.
func (s *Server) RecoverOrphanedRolloverRunsForTest(ctx context.Context) {
	s.recoverOrphanedRolloverRuns(ctx)
}

// OnOutboxBatchRolloverHooksForTest exposes onOutboxBatchRolloverHooks for deterministic
// race/interleaving regression tests in package hub_test.
func (s *Server) OnOutboxBatchRolloverHooksForTest(ctx context.Context, batchAttemptID string, res store.IngestOutboxResult) {
	s.onOutboxBatchRolloverHooks(ctx, batchAttemptID, res)
}

// SetSpineSnapshotHookForTest installs a deterministic test hook for h8s Subject Snapshot resolution.
func (s *Server) SetSpineSnapshotHookForTest(fn func(ctx context.Context, adapter protocol.Adapter, mode string, cwd string) (string, bool, bool)) {
	s.testHookMu.Lock()
	s.spineSnapshotHook = fn
	s.testHookMu.Unlock()
}

// TrimPreservingPolarityForTest exposes trimPreservingPolarity for unit testing in package hub_test.
func TrimPreservingPolarityForTest(s string, maxUnits int) string {
	return trimPreservingPolarity(s, maxUnits)
}
