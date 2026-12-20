package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
)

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
