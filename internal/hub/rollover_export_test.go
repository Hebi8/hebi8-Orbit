package hub

import (
	"context"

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
