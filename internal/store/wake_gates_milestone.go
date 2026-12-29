package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func wakeGateIsShortCircuited(meta json.RawMessage) bool {
	var doc map[string]any
	if len(meta) == 0 || json.Unmarshal(meta, &doc) != nil {
		return false
	}
	v, _ := doc["short_circuited"].(bool)
	return v
}

func parseTaskTerminalFailureFact(fact string) (taskID, failState string, ok bool) {
	rest, hasPrefix := strings.CutPrefix(fact, "task:")
	if !hasPrefix {
		return "", "", false
	}
	eq := strings.LastIndexByte(rest, '=')
	if eq <= 0 || eq == len(rest)-1 {
		return "", "", false
	}
	taskID, failState = strings.TrimSpace(rest[:eq]), strings.TrimSpace(rest[eq+1:])
	switch failState {
	case string(protocol.AttemptFailed), string(protocol.AttemptExpired), string(protocol.AttemptCancelled):
		return taskID, failState, taskID != ""
	}
	return "", "", false
}

func parseWakeGateSuccessFactTaskID(fact string) (string, bool) {
	if rest, ok := strings.CutPrefix(fact, "task:"); ok {
		if id, ok := strings.CutSuffix(rest, "=succeeded"); ok {
			id = strings.TrimSpace(id)
			return id, id != ""
		}
	}
	if rest, ok := strings.CutPrefix(fact, "review:"); ok {
		if id, ok := strings.CutSuffix(rest, "=approved"); ok {
			id = strings.TrimSpace(id)
			return id, id != ""
		}
	}
	return "", false
}

func wakeGateHasUnsatisfiedSuccessFactForTask(g WakeGateRecord, taskID string) bool {
	wantTask, wantReview := "task:"+taskID+"=succeeded", "review:"+taskID+"=approved"
	for _, req := range g.RequiredFacts {
		if req == wantTask || req == wantReview {
			if _, sat := g.SatisfiedFacts[req]; !sat {
				return true
			}
		}
	}
	return false
}

func wakeGateTargetTaskID(targetMailbox string) string {
	mb := strings.TrimSpace(targetMailbox)
	if id, ok := strings.CutPrefix(mb, "task:"); ok {
		return strings.TrimSpace(id)
	}
	if strings.Contains(mb, ":") {
		return ""
	}
	return mb
}

func currentWorkspacePresenceTx(ctx context.Context, tx *sql.Tx) protocol.WorkspacePresenceStatus {
	var presStr string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM workspace_presence WHERE id = 'default'`).Scan(&presStr); err == nil && presStr != "" {
		return protocol.WorkspacePresenceStatus(presStr)
	}
	return protocol.WorkspacePresenceOnline
}

func taskBlocksWakeGateShortCircuitTx(ctx context.Context, tx *sql.Tx, taskID, attemptID string) (bool, error) {
	var blocked int
	attemptID = strings.TrimSpace(attemptID)
	err := tx.QueryRowContext(ctx, fmt.Sprintf(`
		SELECT EXISTS (
			SELECT 1 FROM tasks t WHERE t.task_id = ? AND (
				(t.active_attempt_id IS NOT NULL AND t.active_attempt_id != '')
				OR (t.pending_steer_input_id IS NOT NULL AND t.pending_steer_input_id != '')
				OR (t.pending_queue_drain != 0 AND EXISTS (SELECT 1 FROM task_pending_inputs pi WHERE pi.task_id = t.task_id AND pi.state = 'queued'))
				OR EXISTS (SELECT 1 FROM attempts a WHERE a.task_id = t.task_id AND (a.state IN (%s) OR %s))
				OR EXISTS (SELECT 1 FROM task_review_gates rg WHERE rg.worker_task_id = t.task_id AND rg.state IN ('active', 'in_review', 'revising', 'arbitrating'))
			)
		) OR (? != '' AND EXISTS (
			SELECT 1 FROM (
				SELECT attempt_id, state FROM attempts
				WHERE task_id = ?
				  AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
				  AND COALESCE(cancel_reason_kind, '') != 'prewarm_release'
				ORDER BY attempt_no DESC LIMIT 1
			) latest
			WHERE latest.attempt_id != ?
			   OR latest.state NOT IN ('failed', 'expired', 'cancelled')
		))
	`, protocol.SQLInClause(protocol.ActiveAttemptStates), recoverableExpiredAttemptSQL("a")), taskID, attemptID, taskID, attemptID).Scan(&blocked)
	return blocked != 0, err
}

func hasDirectFailureWakePathTx(ctx context.Context, tx *sql.Tx, sourceTaskID, targetTaskID, attemptID string) (bool, error) {
	sourceTaskID, targetTaskID, attemptID = strings.TrimSpace(sourceTaskID), strings.TrimSpace(targetTaskID), strings.TrimSpace(attemptID)
	if sourceTaskID == "" || targetTaskID == "" || sourceTaskID == targetTaskID {
		return false, nil
	}
	var exists int
	err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM tasks t
			WHERE t.task_id = ? AND t.parent_task_id = ? AND t.archived_at IS NULL AND t.notify_parent_on_finish = 1
		) OR EXISTS (
			SELECT 1 FROM wakeup_edges e
			WHERE e.from_task_id = ? AND e.to_task_id = ? AND e.kind = 'delegation'
			  AND (
				e.state = 'active'
				OR (e.state = 'fired' AND ? != '' AND json_valid(e.payload_json) AND json_extract(e.payload_json, '$.attemptId') = ?)
			  )
		)
	`, sourceTaskID, targetTaskID, sourceTaskID, targetTaskID, attemptID, attemptID).Scan(&exists)
	return exists != 0, err
}

func loadTerminalAttemptErrorForTaskTx(ctx context.Context, tx *sql.Tx, taskID, attemptID string) (errCode, errDetail string) {
	var c, d string
	if attemptID = strings.TrimSpace(attemptID); attemptID != "" {
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(error_code, ''), COALESCE(error_detail, '') FROM attempts WHERE attempt_id = ? AND task_id = ?`, attemptID, taskID).Scan(&c, &d); err == nil {
			return strings.TrimSpace(c), strings.TrimSpace(d)
		}
	}
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(error_code, ''), COALESCE(error_detail, '') FROM attempts
		WHERE task_id = ? AND state IN ('succeeded', 'failed', 'expired', 'cancelled', 'needs_verification')
		  AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew') AND COALESCE(cancel_reason_kind, '') != 'prewarm_release'
		ORDER BY attempt_no DESC LIMIT 1
	`, taskID).Scan(&c, &d); err == nil {
		return strings.TrimSpace(c), strings.TrimSpace(d)
	}
	return "", ""
}

func prepareWakeGateShortCircuitTx(
	ctx context.Context, tx *sql.Tx,
	targetMailbox string, existingMeta json.RawMessage, satFacts map[string]string,
	fact, taskID, attemptID, failState, rawEvidence, errCode, errDetail string,
) (satJSON string, metaRaw json.RawMessage, metaStr string, err error) {
	errCode, errDetail = strings.TrimSpace(errCode), strings.TrimSpace(errDetail)
	errSummary := FormatAttemptError(errCode, errDetail)
	evVal := strings.TrimSpace(rawEvidence)
	if errSummary != "" {
		if evVal == "" || evVal == "ok" {
			evVal = errSummary
		} else if !strings.Contains(evVal, errSummary) {
			evVal = evVal + ": " + errSummary
		}
	}
	if evVal == "" {
		evVal = failState
	}
	evVal = truncateRunes(evVal, 500)
	if errSummary == "" {
		errSummary = evVal
	}
	satFacts[fact] = evVal
	satBytes, err := json.Marshal(satFacts)
	if err != nil {
		return "", nil, "", err
	}
	noWake, err := hasDirectFailureWakePathTx(ctx, tx, taskID, wakeGateTargetTaskID(targetMailbox), attemptID)
	if err != nil {
		return "", nil, "", err
	}
	doc := map[string]any{}
	if len(existingMeta) > 0 {
		_ = json.Unmarshal(existingMeta, &doc)
		if doc == nil {
			doc = map[string]any{}
		}
	}
	doc["short_circuited"] = true
	doc["short_circuit_fact"] = fact
	doc["short_circuit_task_id"] = taskID
	doc["short_circuit_state"] = failState
	doc["short_circuit_error"] = errSummary
	doc["short_circuit_no_wake"] = noWake
	if errCode != "" {
		doc["error_code"] = errCode
	}
	if errDetail != "" {
		doc["error_detail"] = errDetail
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return "", nil, "", err
	}
	return string(satBytes), json.RawMessage(b), string(b), nil
}

func wakeGateMetaSuppressesSingleReturn(meta RawJSONOrBytes) bool {
	if len(meta) == 0 {
		return false
	}
	var doc map[string]any
	if json.Unmarshal(meta, &doc) != nil || doc == nil {
		return false
	}
	for _, k := range []string{"suppress_single_return", "suppressSingleReturn", "milestone_preset", "milestonePreset"} {
		if b, ok := doc[k].(bool); ok {
			return b
		}
	}
	return false
}

type RawJSONOrBytes = []byte

func extractWakeGateEvidenceAttemptID(evidence string) string {
	evidence = strings.TrimSpace(evidence)
	if !strings.HasPrefix(evidence, "attempt ") {
		return ""
	}
	rest := strings.TrimSpace(strings.TrimPrefix(evidence, "attempt "))
	if rest == "" {
		return ""
	}
	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return ""
	}
	return strings.TrimSpace(fields[0])
}

// ShouldSuppressSingleReturnByWakeGate reports whether a milestone WakeGate suppresses duplicate
// single-item parent wakeup for sourceTaskID's attemptID.
func (s *Store) ShouldSuppressSingleReturnByWakeGate(ctx context.Context, sourceTaskID, targetTaskID, attemptID string) (string, bool, error) {
	gateID, suppress, _, err := s.InspectSingleReturnMilestoneGate(ctx, sourceTaskID, targetTaskID, attemptID)
	return gateID, suppress, err
}

// InspectSingleReturnMilestoneGate evaluates whether attemptID on sourceTaskID was actually covered
// by an armed or triggered milestone WakeGate targeting targetTaskID:
//   - Pre-arm attempts whose Wave 2 terminal fact already settled before the gate existed are NEVER suppressed.
//   - Post-trigger followup attempts after the gate fired are NEVER suppressed.
//   - If an armed milestone gate watches task:<sourceTaskID>=succeeded while attemptID still has
//     wave2_settled = 0, waitForSettlement is returned true so child delivery waits until fact evaluation settles.
func (s *Store) InspectSingleReturnMilestoneGate(
	ctx context.Context,
	sourceTaskID, targetTaskID, attemptID string,
) (gateID string, suppress bool, waitForSettlement bool, err error) {
	sourceTaskID = strings.TrimSpace(sourceTaskID)
	targetTaskID = strings.TrimSpace(targetTaskID)
	attemptID = strings.TrimSpace(attemptID)
	if sourceTaskID == "" || targetTaskID == "" {
		return "", false, false, nil
	}
	wantTaskFact := "task:" + sourceTaskID + "=succeeded"
	wantReviewFact := "review:" + sourceTaskID + "=approved"
	mbPrefixed := "task:" + targetTaskID

	err = s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var curAttemptNo int
		var curFinishedAt int64
		orchestrationSettled := 1
		if attemptID != "" {
			_ = tx.QueryRowContext(ctx, `
				SELECT attempt_no, COALESCE(finished_at, 0), COALESCE(wave2_settled, 1)
				FROM attempts
				WHERE attempt_id = ? AND task_id = ?
			`, attemptID, sourceTaskID).Scan(&curAttemptNo, &curFinishedAt, &orchestrationSettled)
		}

		rows, qErr := tx.QueryContext(ctx, `
			SELECT gate_id, state, required_facts_json, satisfied_facts_json,
			       COALESCE(covered_attempts_json, '[]'), meta_json, created_at, COALESCE(triggered_at, 0)
			FROM wake_gates
			WHERE state IN ('armed', 'triggered')
			  AND (target_mailbox = ? OR target_mailbox = ?)
			ORDER BY CASE WHEN state = 'armed' THEN 0 ELSE 1 END, created_at DESC
		`, mbPrefixed, targetTaskID)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()

		type gateCandidate struct {
			gateID      string
			state       string
			reqJSON     string
			satJSON     string
			covJSON     string
			metaJSON    string
			createdAt   int64
			triggeredAt int64
		}
		var cands []gateCandidate
		for rows.Next() {
			var c gateCandidate
			if err := rows.Scan(
				&c.gateID, &c.state, &c.reqJSON, &c.satJSON,
				&c.covJSON, &c.metaJSON, &c.createdAt, &c.triggeredAt,
			); err != nil {
				return err
			}
			cands = append(cands, c)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()

		for _, c := range cands {
			if !wakeGateMetaSuppressesSingleReturn([]byte(c.metaJSON)) {
				continue
			}
			var facts []string
			if json.Unmarshal([]byte(c.reqJSON), &facts) != nil {
				continue
			}
			hasTaskFact := false
			hasReviewFact := false
			for _, f := range facts {
				switch strings.TrimSpace(f) {
				case wantTaskFact:
					hasTaskFact = true
				case wantReviewFact:
					hasReviewFact = true
				}
			}
			if !hasTaskFact && !hasReviewFact {
				continue
			}

			var covered []string
			_ = json.Unmarshal([]byte(c.covJSON), &covered)
			if attemptID != "" && slices.Contains(covered, attemptID) {
				gateID = c.gateID
				suppress = true
				return nil
			}

			if c.state == "armed" {
				if attemptID == "" {
					gateID = c.gateID
					suppress = true
					return nil
				}
				if hasTaskFact && orchestrationSettled == 0 {
					// Terminal Wave 2 fact for attemptID has not yet run signalWakeGateFactTx;
					// hold briefly so coverage is recorded deterministically before deciding.
					gateID = c.gateID
					waitForSettlement = true
					return nil
				}
				if !hasTaskFact && hasReviewFact {
					// Review-only gate without task:<id>=succeeded: suppress only attempts that
					// finished at or after gate creation (never pre-arm backlog).
					if curFinishedAt == 0 || curFinishedAt >= c.createdAt {
						gateID = c.gateID
						suppress = true
						return nil
					}
				}
			}

			// Legacy fallback ONLY for pre-migration wake_gates rows where covered_attempts_json was empty.
			if len(covered) == 0 && attemptID != "" && curAttemptNo > 0 {
				var sat map[string]string
				_ = json.Unmarshal([]byte(c.satJSON), &sat)
				if hasTaskFact {
					if covID := extractWakeGateEvidenceAttemptID(sat[wantTaskFact]); covID != "" {
						if covID == attemptID {
							gateID = c.gateID
							suppress = true
							return nil
						}
						var covNo int
						if sErr := tx.QueryRowContext(ctx, `SELECT attempt_no FROM attempts WHERE attempt_id = ? AND task_id = ?`, covID, sourceTaskID).Scan(&covNo); sErr == nil && covNo > 0 {
							if curAttemptNo <= covNo && (curFinishedAt == 0 || curFinishedAt >= c.createdAt) {
								gateID = c.gateID
								suppress = true
								return nil
							}
						}
					}
				} else if hasReviewFact && c.state == "triggered" && c.triggeredAt > 0 && curFinishedAt >= c.createdAt && curFinishedAt <= c.triggeredAt {
					gateID = c.gateID
					suppress = true
					return nil
				}
			}
		}
		return nil
	})
	return gateID, suppress, waitForSettlement, err
}
