package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// RenewLeasesResult reports authoritative per-attempt lease deadlines, expired attempts,
// and active cancel_requested IDs from a runner.heartbeat renewal pass.
type RenewLeasesResult struct {
	CancelAttemptIDs      []string
	RenewedUntilByAttempt map[string]int64
	ExpiredAttemptIDs     []string
}

// RenewMachineLeasesWithDetails updates machine liveness/resources/adapters, renews lease_expires_at
// ONLY for active, non-expired attempts matching (attemptId, leaseToken, machineId), records
// last_renewed_at & pending_outbox_at, and returns both renewed deadlines and already-expired attempt IDs.
func (s *Store) RenewMachineLeasesWithDetails(
	ctx context.Context,
	machineID, runnerInstanceID string,
	leases []protocol.LiveAttemptLease,
	resources map[string]protocol.ResourceState,
	adapters []protocol.Adapter,
	nowMs, leaseTTLMs int64,
) (RenewLeasesResult, error) {
	if nowMs == 0 {
		nowMs = time.Now().UnixMilli()
	}
	if leaseTTLMs <= 0 {
		leaseTTLMs = 45000
	}
	if resources == nil {
		resources = map[string]protocol.ResourceState{}
	}
	resJSON, err := json.Marshal(resources)
	if err != nil {
		return RenewLeasesResult{}, err
	}
	var adaptersVal any
	if len(adapters) > 0 {
		if b, err := json.Marshal(adapters); err == nil {
			adaptersVal = string(b)
		}
	}
	out := RenewLeasesResult{
		RenewedUntilByAttempt: map[string]int64{},
	}
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			UPDATE machines
			SET status = 'online',
			    resources_json = ?,
			    adapters_json = COALESCE(?, adapters_json),
			    last_seen_at = ?,
			    updated_at = ?
			WHERE machine_id = ?
		`, string(resJSON), adaptersVal, nowMs, nowMs, machineID); err != nil {
			return err
		}
		newExp := nowMs + leaseTTLMs
		activeClause := protocol.SQLInClause(protocol.ActiveAttemptStates)
		for _, l := range leases {
			if l.AttemptID == "" || l.LeaseToken == "" {
				continue
			}
			pendingAt := l.OldestPendingOutboxAt
			if pendingAt < 0 {
				pendingAt = 0
			}
			updRes, err := tx.ExecContext(ctx, fmt.Sprintf(`
				UPDATE attempts
				SET lease_expires_at = ?,
				    last_renewed_at = ?,
				    pending_outbox_at = ?,
				    runner_instance_id = COALESCE(NULLIF(runner_instance_id, ''), ?)
				WHERE attempt_id = ? AND machine_id = ? AND lease_token = ?
				  AND state IN (%s) AND lease_expires_at >= ?
			`, activeClause), newExp, nowMs, pendingAt, runnerInstanceID, l.AttemptID, machineID, l.LeaseToken, nowMs)
			if err != nil {
				return err
			}
			rowsAff, _ := updRes.RowsAffected()
			if rowsAff > 0 {
				out.RenewedUntilByAttempt[l.AttemptID] = newExp
			} else {
				var curState string
				var curExp int64
				if qErr := tx.QueryRowContext(ctx, `
					SELECT state, lease_expires_at FROM attempts
					WHERE attempt_id = ? AND machine_id = ? AND lease_token = ?
				`, l.AttemptID, machineID, l.LeaseToken).Scan(&curState, &curExp); qErr == nil {
					if curState == string(protocol.AttemptExpired) || (protocol.IsActiveAttemptState(protocol.AttemptState(curState)) && curExp < nowMs) {
						out.ExpiredAttemptIDs = append(out.ExpiredAttemptIDs, l.AttemptID)
					}
				}
			}
			var cancelReq int
			if err := tx.QueryRowContext(ctx, fmt.Sprintf(`
				SELECT cancel_requested FROM attempts
				WHERE attempt_id = ? AND machine_id = ? AND lease_token = ?
				  AND state IN (%s)
			`, activeClause), l.AttemptID, machineID, l.LeaseToken).Scan(&cancelReq); err == nil && cancelReq != 0 {
				out.CancelAttemptIDs = append(out.CancelAttemptIDs, l.AttemptID)
			}
		}
		return nil
	})
	return out, err
}

// TryBindAttemptDispatchedWithLease atomically binds runnerInstanceID, records dispatched_at,
// refreshes lease_expires_at = MAX(lease_expires_at, nowMs+leaseTTLMs) for an active non-expired
// leased attempt, and returns (bound, authoritativeLeaseExpiresAt, err).
func (s *Store) TryBindAttemptDispatchedWithLease(
	ctx context.Context,
	attemptID, runnerInstanceID string,
	hebi8InboxShownSeqs map[string]int64,
	dispatchedDecisionSeq int64,
	nowMs, leaseTTLMs int64,
) (bool, int64, error) {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	if leaseTTLMs <= 0 {
		leaseTTLMs = 45000
	}
	ackJSON := ""
	if len(hebi8InboxShownSeqs) > 0 {
		clean := make(map[string]int64, len(hebi8InboxShownSeqs))
		for k, v := range hebi8InboxShownSeqs {
			k = strings.TrimSpace(k)
			if k != "" && v > 0 {
				clean[k] = v
			}
		}
		if len(clean) > 0 {
			b, err := json.Marshal(clean)
			if err != nil {
				return false, 0, err
			}
			ackJSON = string(b)
		}
	}
	var (
		bound      bool
		finalLease int64
	)
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		minExp := nowMs + leaseTTLMs
		res, err := tx.ExecContext(ctx, `
			UPDATE attempts
			SET runner_instance_id = ?,
			    hebi8_inbox_ack_json = ?,
			    dispatched_decision_seq = ?,
			    dispatched_at = ?,
			    lease_expires_at = MAX(lease_expires_at, ?)
			WHERE attempt_id = ? AND state = 'leased' AND cancel_requested = 0
			  AND (runner_instance_id IS NULL OR runner_instance_id = '')
			  AND lease_expires_at >= ?
		`, runnerInstanceID, ackJSON, dispatchedDecisionSeq, nowMs, minExp, attemptID, nowMs)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return nil
		}
		bound = true
		return tx.QueryRowContext(ctx, `SELECT lease_expires_at FROM attempts WHERE attempt_id = ?`, attemptID).Scan(&finalLease)
	})
	return bound, finalLease, err
}

// RollbackDispatchedAttemptLease conditionally reverts an uncommitted dispatch binding ONLY when
// wire transmission is proven unsent and no newer binding, renewal, reconcile, or outbox frame
// has touched the attempt.
func (s *Store) RollbackDispatchedAttemptLease(
	ctx context.Context,
	attemptID, runnerInstanceID string,
	expectedDispatchedAt int64,
) (bool, error) {
	attemptID = strings.TrimSpace(attemptID)
	runnerInstanceID = strings.TrimSpace(runnerInstanceID)
	if attemptID == "" || runnerInstanceID == "" || expectedDispatchedAt <= 0 {
		return false, nil
	}
	var rolledBack bool
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE attempts
			SET runner_instance_id = NULL,
			    dispatched_at = 0
			WHERE attempt_id = ?
			  AND state = 'leased'
			  AND runner_instance_id = ?
			  AND dispatched_at = ?
			  AND runner_received_at = 0
			  AND last_renewed_at = 0
			  AND reconciled_at = 0
			  AND last_acked_outbox = 0
		`, attemptID, runnerInstanceID, expectedDispatchedAt)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		rolledBack = n > 0
		return nil
	})
	return rolledBack, err
}
