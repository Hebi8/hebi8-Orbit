package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// ReviewGateBindSpec atomically binds a newly created Reviewer task to its Worker's review gate
// and clears pending_step inside the same SQLite write transaction BEFORE WS dispatch.
type ReviewGateBindSpec struct {
	WorkerTaskID         string
	ExpectedRound        int
	ParentFullPermission *bool
}

// ReviewGateArbiterBindSpec atomically binds a newly created 1-shot 3rd-party Arbiter task
// to its Worker's review gate and clears pending_step='spawn_arbiter' inside the same write tx.
type ReviewGateArbiterBindSpec struct {
	WorkerTaskID         string
	ParentFullPermission *bool
}

// ReviewGateStepClearSpec atomically clears task_review_gates.pending_step inside SubmitFollowupAtomic
// once the reviewer wake-up or worker revision follow-up has been durably persisted.
type ReviewGateStepClearSpec struct {
	WorkerTaskID           string
	ExpectedState          string
	ExpectedRound          int
	ExpectedPendingStep    string
	SkipWorkerAttemptNotif string
}

// closeReviewGatesOnTasksRemovedTx updates task_review_gates when taskIDs are cancelled, archived,
// or deleted. Workers (and parents when includeParent=true) transition unfinished gates to 'cancelled';
// if a paired Reviewer is removed while the gate is 'active'/'revising', reviewer_task_id is cleared
// so the next round spawns a fresh Reviewer without bypassing review; if 'in_review', the gate is
// escalated, its worker's parent notification backoff is cleared, and the escalated worker IDs are
// returned so callers can cascade-cancel their downstream pipelines.
func closeReviewGatesOnTasksRemovedTx(
	ctx context.Context,
	tx *sql.Tx,
	taskIDs []string,
	includeParent bool,
	reason string,
	now int64,
) ([]string, error) {
	ids := dedupeStrings(taskIDs)
	if len(ids) == 0 {
		return nil, nil
	}
	if now == 0 {
		now = time.Now().UnixMilli()
	}
	reason = truncateRunes(strings.TrimSpace(reason), 2000)
	ph := sqlPlaceholders(len(ids))
	idArgs := toAnySlice(ids)

	// 1. Cancel unfinished gates owned by removed workers (or removed parents).
	if includeParent {
		args := make([]any, 0, len(ids)*2+2)
		args = append(args, reason, now)
		args = append(args, idArgs...)
		args = append(args, idArgs...)
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE task_review_gates
			SET state = 'cancelled', pending_step = '', revise_input_id = '', revise_attempt_id = '', last_verdict_summary = ?, updated_at = ?
			WHERE (worker_task_id IN (%s) OR parent_task_id IN (%s))
			  AND state IN ('active', 'in_review', 'revising', 'arbitrating')
		`, ph, ph), args...); err != nil {
			return nil, err
		}
	} else {
		args := make([]any, 0, len(ids)+2)
		args = append(args, reason, now)
		args = append(args, idArgs...)
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE task_review_gates
			SET state = 'cancelled', pending_step = '', revise_input_id = '', revise_attempt_id = '', last_verdict_summary = ?, updated_at = ?
			WHERE worker_task_id IN (%s)
			  AND state IN ('active', 'in_review', 'revising', 'arbitrating')
		`, ph), args...); err != nil {
			return nil, err
		}
	}

	// 2. Handle gates where one of the removed tasks was the paired Reviewer (worker still alive).
	var reviewerRows *sql.Rows
	var err error
	if includeParent {
		args := make([]any, 0, len(ids)*3)
		args = append(args, idArgs...)
		args = append(args, idArgs...)
		args = append(args, idArgs...)
		reviewerRows, err = tx.QueryContext(ctx, fmt.Sprintf(`
			SELECT worker_task_id, state
			FROM task_review_gates
			WHERE reviewer_task_id IN (%s)
			  AND worker_task_id NOT IN (%s)
			  AND parent_task_id NOT IN (%s)
			  AND state IN ('active', 'in_review', 'revising')
		`, ph, ph, ph), args...)
	} else {
		args := make([]any, 0, len(ids)*2)
		args = append(args, idArgs...)
		args = append(args, idArgs...)
		reviewerRows, err = tx.QueryContext(ctx, fmt.Sprintf(`
			SELECT worker_task_id, state
			FROM task_review_gates
			WHERE reviewer_task_id IN (%s)
			  AND worker_task_id NOT IN (%s)
			  AND state IN ('active', 'in_review', 'revising')
		`, ph, ph), args...)
	}
	if err != nil {
		return nil, err
	}
	type revGateRef struct {
		workerID string
		state    string
	}
	var affected []revGateRef
	for reviewerRows.Next() {
		var r revGateRef
		if err := reviewerRows.Scan(&r.workerID, &r.state); err != nil {
			reviewerRows.Close()
			return nil, err
		}
		affected = append(affected, r)
	}
	if err := reviewerRows.Err(); err != nil {
		reviewerRows.Close()
		return nil, err
	}
	reviewerRows.Close()

	var escalatedWorkers []string
	for _, r := range affected {
		if r.state == "in_review" {
			escSummary := reason
			if escSummary == "" {
				escSummary = "reviewer task was cancelled, archived, or deleted during review"
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_review_gates
				SET state = 'escalated', pending_step = '', revise_input_id = '', revise_attempt_id = '', reviewer_task_id = '',
				    last_verdict_summary = ?, updated_at = ?
				WHERE worker_task_id = ? AND state = 'in_review'
			`, escSummary, now, r.workerID); err != nil {
				return nil, err
			}
			if err := resetChildTaskNotificationBackoffTx(ctx, tx, r.workerID); err != nil {
				return nil, err
			}
			escalatedWorkers = append(escalatedWorkers, r.workerID)
		} else {
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_review_gates
				SET reviewer_task_id = '', updated_at = ?
				WHERE worker_task_id = ? AND state IN ('active', 'revising')
			`, now, r.workerID); err != nil {
				return nil, err
			}
		}
	}

	// 3. Handle gates where one of the removed tasks was the active Arbiter (worker still alive).
	var arbiterRows *sql.Rows
	if includeParent {
		args := make([]any, 0, len(ids)*3)
		args = append(args, idArgs...)
		args = append(args, idArgs...)
		args = append(args, idArgs...)
		arbiterRows, err = tx.QueryContext(ctx, fmt.Sprintf(`
			SELECT worker_task_id
			FROM task_review_gates
			WHERE arbiter_task_id IN (%s)
			  AND worker_task_id NOT IN (%s)
			  AND parent_task_id NOT IN (%s)
			  AND state = 'arbitrating'
		`, ph, ph, ph), args...)
	} else {
		args := make([]any, 0, len(ids)*2)
		args = append(args, idArgs...)
		args = append(args, idArgs...)
		arbiterRows, err = tx.QueryContext(ctx, fmt.Sprintf(`
			SELECT worker_task_id
			FROM task_review_gates
			WHERE arbiter_task_id IN (%s)
			  AND worker_task_id NOT IN (%s)
			  AND state = 'arbitrating'
		`, ph, ph), args...)
	}
	if err != nil {
		return nil, err
	}
	var arbiterWorkers []string
	for arbiterRows.Next() {
		var wid string
		if err := arbiterRows.Scan(&wid); err != nil {
			arbiterRows.Close()
			return nil, err
		}
		arbiterWorkers = append(arbiterWorkers, wid)
	}
	if err := arbiterRows.Err(); err != nil {
		arbiterRows.Close()
		return nil, err
	}
	arbiterRows.Close()

	for _, wid := range arbiterWorkers {
		arbSummary := reason
		if arbSummary == "" {
			arbSummary = "arbiter task was cancelled, archived, or deleted during arbitration"
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET state = 'escalated', pending_step = '', revise_input_id = '', revise_attempt_id = '',
			    arbiter_task_id = '', arbiter_ruling = 'unavailable', arbiter_verdict_summary = ?, updated_at = ?
			WHERE worker_task_id = ? AND state = 'arbitrating'
		`, arbSummary, now, wid); err != nil {
			return nil, err
		}
		if err := resetChildTaskNotificationBackoffTx(ctx, tx, wid); err != nil {
			return nil, err
		}
		escalatedWorkers = append(escalatedWorkers, wid)
	}
	return escalatedWorkers, nil
}

// TaskReviewGateRecord represents one row in task_review_gates.
type TaskReviewGateRecord struct {
	WorkerTaskID          string                     `json:"worker_task_id"`
	ParentTaskID          string                     `json:"parent_task_id"`
	ReviewerTaskID        string                     `json:"reviewer_task_id,omitempty"`
	Adapter               protocol.Adapter           `json:"adapter"`
	DesiredConfigJSON     string                     `json:"desired_config_json"`
	Rubric                string                     `json:"rubric,omitempty"`
	AllowedFiles          []string                   `json:"allowed_files,omitempty"`
	ClosedDecisions       []string                   `json:"closed_decisions,omitempty"`
	ArbiterConfig         protocol.ReviewArbiterSpec `json:"arbiter_config,omitempty"`
	ArbiterTaskID         string                     `json:"arbiter_task_id,omitempty"`
	DisputeSummary        string                     `json:"dispute_summary,omitempty"`
	ArbiterRuling         string                     `json:"arbiter_ruling,omitempty"`
	ArbiterVerdictSummary string                     `json:"arbiter_verdict_summary,omitempty"`
	MaxRounds             int                        `json:"max_rounds"`
	CurrentRound          int                        `json:"current_round"`
	State                 string                     `json:"state"`
	PendingStep           string                     `json:"pending_step,omitempty"`
	ReviseInputID         string                     `json:"revise_input_id,omitempty"`
	ReviseAttemptID       string                     `json:"revise_attempt_id,omitempty"`
	LastVerdictSummary    string                     `json:"last_verdict_summary,omitempty"`
	UpdatedAt             int64                      `json:"updated_at"`
}

const reviewGateSelectColumns = `
	worker_task_id, parent_task_id, reviewer_task_id, adapter,
	desired_config_json, rubric, allowed_files_json, closed_decisions_json,
	arbiter_config_json, arbiter_task_id, dispute_summary, arbiter_ruling,
	arbiter_verdict_summary, max_rounds, current_round,
	state, pending_step, revise_input_id, revise_attempt_id,
	last_verdict_summary, updated_at`

func scanReviewGateRow(scanner interface{ Scan(...any) error }) (TaskReviewGateRecord, error) {
	var g TaskReviewGateRecord
	var adp, allowedJSON, closedJSON, arbiterJSON string
	err := scanner.Scan(
		&g.WorkerTaskID, &g.ParentTaskID, &g.ReviewerTaskID, &adp,
		&g.DesiredConfigJSON, &g.Rubric, &allowedJSON, &closedJSON,
		&arbiterJSON, &g.ArbiterTaskID, &g.DisputeSummary, &g.ArbiterRuling,
		&g.ArbiterVerdictSummary, &g.MaxRounds, &g.CurrentRound,
		&g.State, &g.PendingStep, &g.ReviseInputID, &g.ReviseAttemptID,
		&g.LastVerdictSummary, &g.UpdatedAt,
	)
	if err != nil {
		return g, err
	}
	g.Adapter = protocol.Adapter(adp)
	if strings.TrimSpace(allowedJSON) != "" {
		var af []string
		if json.Unmarshal([]byte(allowedJSON), &af) == nil && len(af) > 0 {
			g.AllowedFiles = af
		}
	}
	if strings.TrimSpace(closedJSON) != "" {
		var cd []string
		if json.Unmarshal([]byte(closedJSON), &cd) == nil && len(cd) > 0 {
			g.ClosedDecisions = cd
		}
	}
	if strings.TrimSpace(arbiterJSON) != "" {
		_ = json.Unmarshal([]byte(arbiterJSON), &g.ArbiterConfig)
	}
	return g, nil
}

// GetReviewGateByWorker loads the review gate attached to workerTaskID (if any).
func (s *Store) GetReviewGateByWorker(ctx context.Context, workerTaskID string) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var found bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, strings.TrimSpace(workerTaskID))
		g, err := scanReviewGateRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = g
		found = true
		return nil
	})
	return out, found, err
}

// GetReviewGateByReviewer loads the review gate served by reviewerTaskID (if any).
func (s *Store) GetReviewGateByReviewer(ctx context.Context, reviewerTaskID string) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var found bool
	reviewerTaskID = strings.TrimSpace(reviewerTaskID)
	if reviewerTaskID == "" {
		return out, false, nil
	}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE reviewer_task_id = ? LIMIT 1`, reviewerTaskID)
		g, err := scanReviewGateRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = g
		found = true
		return nil
	})
	return out, found, err
}

// GetReviewGateByArbiter loads the review gate adjudicated by arbiterTaskID (if any).
func (s *Store) GetReviewGateByArbiter(ctx context.Context, arbiterTaskID string) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var found bool
	arbiterTaskID = strings.TrimSpace(arbiterTaskID)
	if arbiterTaskID == "" {
		return out, false, nil
	}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE arbiter_task_id = ? LIMIT 1`, arbiterTaskID)
		g, err := scanReviewGateRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		out = g
		found = true
		return nil
	})
	return out, found, err
}

// ListPendingStepReviewGates returns active in_review/revising/arbitrating gates whose next attempt
// creation was interrupted before completion (pending_step != ”).
func (s *Store) ListPendingStepReviewGates(ctx context.Context) ([]TaskReviewGateRecord, error) {
	out := []TaskReviewGateRecord{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+reviewGateSelectColumns+`
			FROM task_review_gates
			WHERE pending_step != '' AND state IN ('in_review', 'revising', 'arbitrating')
			ORDER BY updated_at ASC
		`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			g, err := scanReviewGateRow(rows)
			if err != nil {
				return err
			}
			out = append(out, g)
		}
		return rows.Err()
	})
	return out, err
}

// syncReviewGateReviseAttemptOnCreateTx promotes a queued revise_input_id onto the newly created
// (or mid-turn bus_read) Attempt, or rebinds revise_attempt_id when a human Steer supersedes the
// prior revision Attempt.
func syncReviewGateReviseAttemptOnCreateTx(ctx context.Context, tx *sql.Tx, workerTaskID, inputID, newAttemptID string, now int64) error {
	workerTaskID = strings.TrimSpace(workerTaskID)
	inputID = strings.TrimSpace(inputID)
	newAttemptID = strings.TrimSpace(newAttemptID)
	if workerTaskID == "" || newAttemptID == "" {
		return nil
	}
	if inputID != "" {
		res, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET revise_attempt_id = ?, revise_input_id = '', updated_at = ?
			WHERE worker_task_id = ? AND state = 'revising' AND revise_input_id = ?
		`, newAttemptID, now, workerTaskID, inputID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return nil
		}
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE task_review_gates
		SET revise_attempt_id = ?, updated_at = ?
		WHERE worker_task_id = ?
		  AND state = 'revising'
		  AND revise_input_id = ''
		  AND revise_attempt_id != ''
		  AND EXISTS (
			SELECT 1 FROM attempts a
			WHERE a.attempt_id = task_review_gates.revise_attempt_id
			  AND a.state = 'cancelled'
			  AND a.cancel_reason_kind = 'steer'
		  )
	`, newAttemptID, now, workerTaskID)
	return err
}

// reviewGateMatchesWorkerAttempt enforces strict revision-round attempt identity in 'revising':
//   - pending_step != ” means revision follow-up has not been persisted yet -> reject all attempts.
//   - revise_attempt_id != ” means only that exact bound attempt (or its Steer-rebound successor)
//     may advance or escalate this revision round.
//   - revise_input_id != ” with revise_attempt_id == ” means the revision input is still queued
//     behind an older in-flight attempt -> neither success nor failure of the older attempt may
//     consume or escalate the gate.
func reviewGateMatchesWorkerAttempt(gate TaskReviewGateRecord, finishedAttemptID string) bool {
	if gate.State != "revising" {
		return true
	}
	if strings.TrimSpace(gate.PendingStep) != "" {
		return false
	}
	finishedAttemptID = strings.TrimSpace(finishedAttemptID)
	revAtt := strings.TrimSpace(gate.ReviseAttemptID)
	revInp := strings.TrimSpace(gate.ReviseInputID)
	if revAtt != "" {
		return finishedAttemptID != "" && finishedAttemptID == revAtt
	}
	if revInp != "" {
		return false
	}
	return true
}

// reviewGateMatchesReviewerAttemptTx enforces strict round attempt identity in 'in_review':
//   - pending_step != ” means the current round's Reviewer attempt has not been spawned or
//     woken yet -> reject all Reviewer attempt verdicts/failures (prevents stale wave2_settled=0
//     replay of an earlier round's Reviewer attempt from prematurely consuming the new round).
//   - When finishedAttemptID is non-empty:
//     1) gate.ReviewerTaskID must be non-empty, with no active_attempt_id and no queued
//     review-gate round wakeups in pending_inputs;
//     2) finishedAttemptID must be the latest non-rollover attempt of gate.ReviewerTaskID;
//     3) if finishedAttemptID's trigger_payload_json encodes reviewGateRound (> 0), it must
//     equal gate.CurrentRound.
func reviewGateMatchesReviewerAttemptTx(ctx context.Context, tx *sql.Tx, gate TaskReviewGateRecord, finishedAttemptID string) (bool, error) {
	if gate.State != "in_review" {
		return false, nil
	}
	if strings.TrimSpace(gate.PendingStep) != "" {
		return false, nil
	}
	finishedAttemptID = strings.TrimSpace(finishedAttemptID)
	if finishedAttemptID == "" {
		return true, nil
	}
	revID := strings.TrimSpace(gate.ReviewerTaskID)
	if revID == "" {
		return false, nil
	}

	var activeAttID sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT active_attempt_id FROM tasks WHERE task_id = ?`, revID).Scan(&activeAttID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if strings.TrimSpace(activeAttID.String) != "" {
		return false, nil
	}

	var queuedRoundWakeups int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(1) FROM task_pending_inputs
		WHERE task_id = ? AND state = 'queued'
		  AND COALESCE(json_extract(payload_json, '$.reviewGateRound'), 0) > 0
	`, revID).Scan(&queuedRoundWakeups); err != nil {
		return false, err
	}
	if queuedRoundWakeups > 0 {
		return false, nil
	}

	var latestAttID string
	var triggerPayloadJSON sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT attempt_id, trigger_payload_json
		FROM attempts
		WHERE task_id = ? AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
		ORDER BY attempt_no DESC
		LIMIT 1
	`, revID).Scan(&latestAttID, &triggerPayloadJSON); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if strings.TrimSpace(latestAttID) != finishedAttemptID {
		return false, nil
	}

	if raw := strings.TrimSpace(triggerPayloadJSON.String); raw != "" {
		var tp struct {
			ReviewGateRound int `json:"reviewGateRound"`
		}
		if json.Unmarshal([]byte(raw), &tp) == nil && tp.ReviewGateRound > 0 && tp.ReviewGateRound != gate.CurrentRound {
			return false, nil
		}
	}
	return true, nil
}

// BeginReviewGateRound atomically transitions a worker's review gate from active/revising to in_review,
// increments current_round, and records pending_step='spawn_or_wake_reviewer' for crash recovery.
// For Round 2+ ('revising'), strictly verifies finishedAttemptID equals the bound revise_attempt_id.
func (s *Store) BeginReviewGateRound(ctx context.Context, workerTaskID, finishedAttemptID string) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var transitioned bool
	now := time.Now().UnixMilli()
	workerTaskID = strings.TrimSpace(workerTaskID)
	finishedAttemptID = strings.TrimSpace(finishedAttemptID)

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		gate, err := scanReviewGateRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if gate.State != "active" && gate.State != "revising" {
			return nil
		}
		if !reviewGateMatchesWorkerAttempt(gate, finishedAttemptID) {
			return nil
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET state = 'in_review', current_round = current_round + 1,
			    pending_step = 'spawn_or_wake_reviewer',
			    revise_input_id = '', revise_attempt_id = '',
			    updated_at = ?
			WHERE worker_task_id = ? AND state IN ('active', 'revising')
		`, now, workerTaskID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		// Skip any older superseded worker notifications so upon approval only the reviewed attempt notifies parent.
		if finishedAttemptID != "" {
			if err := skipChildParentNotificationsForTasksTx(ctx, tx, []string{workerTaskID}, finishedAttemptID, "superseded by newer reviewed worker attempt", now); err != nil {
				return err
			}
		}
		row2 := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		g, err := scanReviewGateRow(row2)
		if err != nil {
			return err
		}
		out = g
		transitioned = true
		return nil
	})
	return out, transitioned, err
}

// MarkReviewGateEscalatedForWorkerAttempt atomically escalates workerTaskID's review gate on a
// non-succeeded worker attempt ONLY when the gate is in 'active' or (in 'revising') when
// finishedAttemptID strictly matches the bound revise_attempt_id.
func (s *Store) MarkReviewGateEscalatedForWorkerAttempt(ctx context.Context, workerTaskID, finishedAttemptID, verdictSummary string) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var transitioned bool
	now := time.Now().UnixMilli()
	workerTaskID = strings.TrimSpace(workerTaskID)
	finishedAttemptID = strings.TrimSpace(finishedAttemptID)
	verdictSummary = truncateRunes(verdictSummary, 2000)

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		gate, err := scanReviewGateRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if gate.State != "active" && gate.State != "revising" {
			return nil
		}
		if !reviewGateMatchesWorkerAttempt(gate, finishedAttemptID) {
			return nil
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET state = 'escalated', pending_step = '', revise_input_id = '', revise_attempt_id = '',
			    last_verdict_summary = ?, updated_at = ?
			WHERE worker_task_id = ? AND state IN ('active', 'revising')
		`, verdictSummary, now, workerTaskID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		_ = resetChildTaskNotificationBackoffTx(ctx, tx, workerTaskID)
		row2 := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		g, err := scanReviewGateRow(row2)
		if err != nil {
			return err
		}
		out = g
		transitioned = true
		return nil
	})
	return out, transitioned, err
}

// MarkReviewGateEscalatedForWorkerDispute atomically escalates a revising worker's review gate
// when the worker emits <review_dispute> and arbitration is disabled (preserving Reviewer's last_verdict_summary).
func (s *Store) MarkReviewGateEscalatedForWorkerDispute(ctx context.Context, workerTaskID, finishedAttemptID, disputeSummary string) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var transitioned bool
	now := time.Now().UnixMilli()
	workerTaskID = strings.TrimSpace(workerTaskID)
	finishedAttemptID = strings.TrimSpace(finishedAttemptID)
	disputeSummary = truncateRunes(disputeSummary, 2000)

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		gate, err := scanReviewGateRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if gate.State != "revising" || !reviewGateMatchesWorkerAttempt(gate, finishedAttemptID) {
			return nil
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET state = 'escalated', pending_step = '', revise_input_id = '', revise_attempt_id = '',
			    dispute_summary = ?, updated_at = ?
			WHERE worker_task_id = ? AND state = 'revising'
		`, disputeSummary, now, workerTaskID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		if finishedAttemptID != "" {
			if err := skipChildParentNotificationsForTasksTx(ctx, tx, []string{workerTaskID}, finishedAttemptID, "superseded by disputed worker attempt", now); err != nil {
				return err
			}
		}
		_ = resetChildTaskNotificationBackoffTx(ctx, tx, workerTaskID)
		row2 := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		g, err := scanReviewGateRow(row2)
		if err != nil {
			return err
		}
		out = g
		transitioned = true
		return nil
	})
	return out, transitioned, err
}

// BeginReviewGateArbitration atomically transitions a review gate from 'revising' (worker <review_dispute>)
// or 'in_review' (max-rounds changes_requested) into state='arbitrating', pending_step='spawn_arbiter'.
// Guarantees at most one arbitration pass per gate (rejects if arbiter_task_id is already set).
func (s *Store) BeginReviewGateArbitration(
	ctx context.Context,
	workerTaskID, fromState, finishedAttemptID, disputeSummary, lastVerdictSummary string,
) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var transitioned bool
	now := time.Now().UnixMilli()
	workerTaskID = strings.TrimSpace(workerTaskID)
	fromState = strings.TrimSpace(fromState)
	finishedAttemptID = strings.TrimSpace(finishedAttemptID)
	disputeSummary = truncateRunes(disputeSummary, 2000)
	lastVerdictSummary = truncateRunes(lastVerdictSummary, 2000)

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		gate, err := scanReviewGateRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if gate.State != fromState || strings.TrimSpace(gate.ArbiterTaskID) != "" {
			return nil
		}
		if fromState == "revising" && !reviewGateMatchesWorkerAttempt(gate, finishedAttemptID) {
			return nil
		}
		if fromState == "in_review" {
			matched, mErr := reviewGateMatchesReviewerAttemptTx(ctx, tx, gate, finishedAttemptID)
			if mErr != nil || !matched {
				return mErr
			}
		}

		nextDispute := gate.DisputeSummary
		if disputeSummary != "" {
			nextDispute = disputeSummary
		}
		nextVerdict := gate.LastVerdictSummary
		if lastVerdictSummary != "" {
			nextVerdict = lastVerdictSummary
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET state = 'arbitrating', pending_step = 'spawn_arbiter',
			    revise_input_id = '', revise_attempt_id = '',
			    dispute_summary = ?, last_verdict_summary = ?, updated_at = ?
			WHERE worker_task_id = ? AND state = ? AND arbiter_task_id = ''
		`, nextDispute, nextVerdict, now, workerTaskID, fromState)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		if fromState == "revising" && finishedAttemptID != "" {
			if err := skipChildParentNotificationsForTasksTx(ctx, tx, []string{workerTaskID}, finishedAttemptID, "superseded by disputed worker attempt", now); err != nil {
				return err
			}
		}
		row2 := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		g, err := scanReviewGateRow(row2)
		if err != nil {
			return err
		}
		out = g
		transitioned = true
		return nil
	})
	return out, transitioned, err
}

// CompleteReviewGateArbitration atomically records the 1-shot Arbiter ruling and verdict summary,
// transitions state='arbitrating' -> 'escalated', clears pending_step, and unblocks parent wakeup.
func (s *Store) CompleteReviewGateArbitration(ctx context.Context, workerTaskID, ruling, summary string) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var transitioned bool
	now := time.Now().UnixMilli()
	workerTaskID = strings.TrimSpace(workerTaskID)
	ruling = strings.TrimSpace(ruling)
	summary = truncateRunes(summary, 2000)

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET state = 'escalated', pending_step = '',
			    arbiter_ruling = ?, arbiter_verdict_summary = ?, updated_at = ?
			WHERE worker_task_id = ? AND state = 'arbitrating'
		`, ruling, summary, now, workerTaskID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		_ = resetChildTaskNotificationBackoffTx(ctx, tx, workerTaskID)
		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		g, err := scanReviewGateRow(row)
		if err != nil {
			return err
		}
		out = g
		transitioned = true
		return nil
	})
	return out, transitioned, err
}

// ClearReviewGateReviewer clears a stale reviewer_task_id on workerTaskID's review gate
// (for example when a previously bound Reviewer was archived or deleted before the next round).
func (s *Store) ClearReviewGateReviewer(ctx context.Context, workerTaskID string) error {
	now := time.Now().UnixMilli()
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET reviewer_task_id = '', updated_at = ?
			WHERE worker_task_id = ?
		`, now, strings.TrimSpace(workerTaskID))
		return err
	})
}

// MarkReviewGateApproved atomically transitions workerTaskID's review gate from in_review to approved
// AND signals the review:<workerTaskID>=approved WakeGate fact inside the SAME BEGIN IMMEDIATE tx
// (leaving newly-triggered wake_gates with bus_delivered=0 for immediate delivery or crash recovery).
// MarkReviewGateApproved atomically transitions workerTaskID's review gate from in_review to approved
// and records any triggered wake gates inside the same write transaction.
func (s *Store) MarkReviewGateApproved(ctx context.Context, workerTaskID, verdictSummary string) (TaskReviewGateRecord, bool, []WakeGateRecord, error) {
	out, transitioned, triggered, _, err := s.MarkReviewGateApprovedWithEvent(ctx, workerTaskID, verdictSummary)
	return out, transitioned, triggered, err
}

// MarkReviewGateApprovedWithEvent atomically transitions workerTaskID's review gate from in_review to approved,
// signals the review fact for wake gates, and emits a hub bus.state_changed event when wake gates trigger.
func (s *Store) MarkReviewGateApprovedWithEvent(ctx context.Context, workerTaskID, verdictSummary string) (TaskReviewGateRecord, bool, []WakeGateRecord, *protocol.EventRecord, error) {
	return s.MarkReviewGateApprovedForReviewerAttemptWithEvent(ctx, workerTaskID, "", verdictSummary)
}

// MarkReviewGateApprovedForReviewerAttemptWithEvent atomically transitions workerTaskID's review gate
// from in_review to approved ONLY when finishedAttemptID matches the active round's Reviewer attempt.
func (s *Store) MarkReviewGateApprovedForReviewerAttemptWithEvent(
	ctx context.Context,
	workerTaskID, finishedAttemptID, verdictSummary string,
) (TaskReviewGateRecord, bool, []WakeGateRecord, *protocol.EventRecord, error) {
	var out TaskReviewGateRecord
	var transitioned bool
	var triggered []WakeGateRecord
	var busEv *protocol.EventRecord
	now := time.Now().UnixMilli()
	workerTaskID = strings.TrimSpace(workerTaskID)
	finishedAttemptID = strings.TrimSpace(finishedAttemptID)
	verdictSummary = truncateRunes(verdictSummary, 2000)

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		row0 := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		gate, err := scanReviewGateRow(row0)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		matched, err := reviewGateMatchesReviewerAttemptTx(ctx, tx, gate, finishedAttemptID)
		if err != nil || !matched {
			return err
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET state = 'approved', pending_step = '', revise_input_id = '', revise_attempt_id = '',
			    last_verdict_summary = ?, updated_at = ?
			WHERE worker_task_id = ? AND state = 'in_review' AND pending_step = ''
		`, verdictSummary, now, workerTaskID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		_ = resetChildTaskNotificationBackoffTx(ctx, tx, workerTaskID)
		_, trig, sigErr := signalWakeGateFactTx(ctx, tx, fmt.Sprintf("review:%s=approved", workerTaskID), verdictSummary, now)
		if sigErr != nil {
			return sigErr
		}
		triggered = trig
		if len(trig) > 0 {
			ev, evErr := insertBusStateChangedTx(ctx, tx, "wake_gates", "signal_fact", map[string]any{
				"fact":  fmt.Sprintf("review:%s=approved", workerTaskID),
				"count": len(trig),
			}, now)
			if evErr != nil {
				return evErr
			}
			evCopy := ev
			busEv = &evCopy
		}

		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		g, err := scanReviewGateRow(row)
		if err != nil {
			return err
		}
		out = g
		transitioned = true
		return nil
	})
	return out, transitioned, triggered, busEv, err
}

// MarkReviewGateRevising atomically transitions workerTaskID's review gate from in_review to revising
// and records pending_step='wake_worker_revise' for crash recovery.
func (s *Store) MarkReviewGateRevising(ctx context.Context, workerTaskID, verdictSummary string) (TaskReviewGateRecord, bool, error) {
	return s.MarkReviewGateRevisingForReviewerAttempt(ctx, workerTaskID, "", verdictSummary)
}

// MarkReviewGateRevisingForReviewerAttempt atomically transitions workerTaskID's review gate from
// in_review to revising ONLY when finishedAttemptID matches the active round's Reviewer attempt.
func (s *Store) MarkReviewGateRevisingForReviewerAttempt(ctx context.Context, workerTaskID, finishedAttemptID, verdictSummary string) (TaskReviewGateRecord, bool, error) {
	return s.transitionReviewGateFromInReview(ctx, workerTaskID, finishedAttemptID, "revising", "wake_worker_revise", verdictSummary, false)
}

// MarkReviewGateEscalatedForReviewerAttempt atomically transitions workerTaskID's review gate from
// in_review to escalated ONLY when finishedAttemptID matches the active round's Reviewer attempt.
func (s *Store) MarkReviewGateEscalatedForReviewerAttempt(ctx context.Context, workerTaskID, finishedAttemptID, verdictSummary string) (TaskReviewGateRecord, bool, error) {
	return s.transitionReviewGateFromInReview(ctx, workerTaskID, finishedAttemptID, "escalated", "", verdictSummary, true)
}

func (s *Store) transitionReviewGateFromInReview(
	ctx context.Context,
	workerTaskID, finishedAttemptID, toState, pendingStep, verdictSummary string,
	resetNotifBackoff bool,
) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var transitioned bool
	now := time.Now().UnixMilli()
	workerTaskID = strings.TrimSpace(workerTaskID)
	finishedAttemptID = strings.TrimSpace(finishedAttemptID)
	verdictSummary = truncateRunes(verdictSummary, 2000)

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		row0 := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		gate, err := scanReviewGateRow(row0)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		matched, err := reviewGateMatchesReviewerAttemptTx(ctx, tx, gate, finishedAttemptID)
		if err != nil || !matched {
			return err
		}

		res, err := tx.ExecContext(ctx, `
			UPDATE task_review_gates
			SET state = ?, pending_step = ?, revise_input_id = '', revise_attempt_id = '',
			    last_verdict_summary = ?, updated_at = ?
			WHERE worker_task_id = ? AND state = 'in_review' AND pending_step = ''
		`, toState, pendingStep, verdictSummary, now, workerTaskID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		if resetNotifBackoff {
			_ = resetChildTaskNotificationBackoffTx(ctx, tx, workerTaskID)
		}
		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		g, err := scanReviewGateRow(row)
		if err != nil {
			return err
		}
		out = g
		transitioned = true
		return nil
	})
	return out, transitioned, err
}

// MarkReviewGateEscalated atomically transitions workerTaskID's review gate from any active state to escalated.
func (s *Store) MarkReviewGateEscalated(ctx context.Context, workerTaskID, verdictSummary string) (TaskReviewGateRecord, bool, error) {
	return s.transitionReviewGate(ctx, workerTaskID, []string{"active", "in_review", "revising", "arbitrating"}, "escalated", "", verdictSummary, true)
}

func (s *Store) transitionReviewGate(
	ctx context.Context,
	workerTaskID string,
	fromStates []string,
	toState, pendingStep, verdictSummary string,
	resetNotifBackoff bool,
) (TaskReviewGateRecord, bool, error) {
	var out TaskReviewGateRecord
	var transitioned bool
	now := time.Now().UnixMilli()
	workerTaskID = strings.TrimSpace(workerTaskID)
	verdictSummary = truncateRunes(verdictSummary, 2000)

	placeholders := make([]string, len(fromStates))
	args := make([]any, 0, len(fromStates)+5)
	args = append(args, toState, pendingStep, verdictSummary, now, workerTaskID)
	for i, st := range fromStates {
		placeholders[i] = "?"
		args = append(args, st)
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE task_review_gates
			SET state = ?, pending_step = ?, revise_input_id = '', revise_attempt_id = '', last_verdict_summary = ?, updated_at = ?
			WHERE worker_task_id = ? AND state IN (%s)
		`, strings.Join(placeholders, ",")), args...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		if resetNotifBackoff {
			_ = resetChildTaskNotificationBackoffTx(ctx, tx, workerTaskID)
		}
		row := tx.QueryRowContext(ctx, `SELECT `+reviewGateSelectColumns+` FROM task_review_gates WHERE worker_task_id = ?`, workerTaskID)
		g, err := scanReviewGateRow(row)
		if err != nil {
			return err
		}
		out = g
		transitioned = true
		return nil
	})
	return out, transitioned, err
}

// IdleCloseSettledReviewGateHelperSessions sweeps any unlocked live agent_sessions on idle
// Reviewer/Arbiter helper tasks whose ReviewGate has already settled ('approved', 'escalated',
// or 'cancelled') or whose 1-shot child Arbiter turn has finished/expired (including after
// lease-expiry cancellation where ScanExpiredAttempts ran ahead of Runner cancel receipts).
// Never touches Worker sessions.
func (s *Store) IdleCloseSettledReviewGateHelperSessions(ctx context.Context) ([]AgentSessionRecord, error) {
	now := time.Now().UnixMilli()
	var closed []AgentSessionRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		closed, txErr = idleCloseAgentSessionsWhereTx(ctx, tx, now, `
			EXISTS (
				SELECT 1 FROM task_review_gates g
				WHERE g.state IN ('approved', 'escalated', 'cancelled')
				  AND (g.reviewer_task_id = s.task_id OR g.arbiter_task_id = s.task_id)
				  AND g.worker_task_id != s.task_id
			)
			OR (t.delegated_role = 'arbiter' AND COALESCE(t.parent_task_id, '') != '')
		`)
		return txErr
	})
	return closed, err
}
