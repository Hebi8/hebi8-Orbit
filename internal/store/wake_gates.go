package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// WakeGateRecord represents a durable multi-condition wake gate stored in wake_gates.
type WakeGateRecord struct {
	GateID            string            `json:"gate_id"`
	TargetMailbox     string            `json:"target_mailbox"`
	Title             string            `json:"title"`
	RequiredFacts     []string          `json:"required_facts"`
	SatisfiedFacts    map[string]string `json:"satisfied_facts"`
	NotDuringPresence []string          `json:"not_during_presence,omitempty"`
	WakePrompt        string            `json:"wake_prompt"`
	Meta              json.RawMessage   `json:"meta,omitempty"`
	State             string            `json:"state"`
	BusDelivered      bool              `json:"bus_delivered"`
	CreatedAt         int64             `json:"created_at"`
	UpdatedAt         int64             `json:"updated_at"`
	TriggeredAt       *int64            `json:"triggered_at,omitempty"`
}

// CreateWakeGateParams specifies parameters for creating an armed multi-condition wake gate.
type CreateWakeGateParams struct {
	TargetMailbox     string
	Title             string
	RequiredFacts     []string
	NotDuringPresence []string
	WakePrompt        string
	Meta              json.RawMessage
}

func scanWakeGateRow(scanner interface{ Scan(...any) error }) (WakeGateRecord, error) {
	var g WakeGateRecord
	var reqJSON, satJSON, presJSON, metaJSON string
	var busDeliv int
	var trigAt sql.NullInt64
	if err := scanner.Scan(
		&g.GateID, &g.TargetMailbox, &g.Title,
		&reqJSON, &satJSON, &presJSON,
		&g.WakePrompt, &metaJSON, &g.State, &busDeliv,
		&g.CreatedAt, &g.UpdatedAt, &trigAt,
	); err != nil {
		return g, err
	}
	g.BusDelivered = busDeliv != 0
	_ = json.Unmarshal([]byte(reqJSON), &g.RequiredFacts)
	if g.RequiredFacts == nil {
		g.RequiredFacts = []string{}
	}
	_ = json.Unmarshal([]byte(satJSON), &g.SatisfiedFacts)
	if g.SatisfiedFacts == nil {
		g.SatisfiedFacts = map[string]string{}
	}
	_ = json.Unmarshal([]byte(presJSON), &g.NotDuringPresence)
	if strings.TrimSpace(metaJSON) != "" && strings.TrimSpace(metaJSON) != "{}" {
		g.Meta = json.RawMessage(metaJSON)
	}
	if trigAt.Valid {
		v := trigAt.Int64
		g.TriggeredAt = &v
	}
	return g, nil
}

func wakeGateFactsAllSatisfied(required []string, satisfied map[string]string) bool {
	if len(required) == 0 {
		return false
	}
	for _, f := range required {
		if _, ok := satisfied[f]; !ok {
			return false
		}
	}
	return true
}

func wakeGateBlockedByPresence(notDuring []string, current protocol.WorkspacePresenceStatus) bool {
	cur := string(current)
	if cur == "" {
		cur = string(protocol.WorkspacePresenceOnline)
	}
	for _, p := range notDuring {
		if strings.EqualFold(strings.TrimSpace(p), cur) {
			return true
		}
	}
	return false
}

// CreateWakeGate persists a new armed wake gate in wake_gates.
func (s *Store) CreateWakeGate(ctx context.Context, p CreateWakeGateParams) (WakeGateRecord, error) {
	out, _, err := s.CreateWakeGateWithEvent(ctx, p)
	return out, err
}

func (s *Store) CreateWakeGateWithEvent(ctx context.Context, p CreateWakeGateParams) (WakeGateRecord, *protocol.EventRecord, error) {
	var evPtr *protocol.EventRecord
	var out WakeGateRecord
	target := strings.TrimSpace(p.TargetMailbox)
	prompt := strings.TrimSpace(p.WakePrompt)
	if target == "" || prompt == "" {
		return out, nil, fmt.Errorf("%w: target_mailbox and wake_prompt are required", ErrInvalidInput)
	}

	seenFacts := map[string]bool{}
	reqFacts := make([]string, 0, len(p.RequiredFacts))
	for _, raw := range p.RequiredFacts {
		f := strings.TrimSpace(raw)
		if f == "" || seenFacts[f] {
			continue
		}
		seenFacts[f] = true
		reqFacts = append(reqFacts, f)
	}
	if len(reqFacts) == 0 {
		return out, nil, fmt.Errorf("%w: at least one required_facts entry is required", ErrInvalidInput)
	}

	seenPres := map[string]bool{}
	notDuring := make([]string, 0, len(p.NotDuringPresence))
	for _, raw := range p.NotDuringPresence {
		st := protocol.WorkspacePresenceStatus(strings.ToLower(strings.TrimSpace(raw)))
		if st == "" {
			continue
		}
		if !st.IsValid() {
			return out, nil, fmt.Errorf("%w: invalid presence status %q in not_during_presence", ErrInvalidInput, raw)
		}
		if !seenPres[string(st)] {
			seenPres[string(st)] = true
			notDuring = append(notDuring, string(st))
		}
	}

	title := strings.TrimSpace(p.Title)
	if title == "" {
		title = truncateRunes(prompt, 64)
	}

	metaStr := "{}"
	if trimmedMeta := strings.TrimSpace(string(p.Meta)); trimmedMeta != "" && trimmedMeta != "null" {
		if !json.Valid([]byte(trimmedMeta)) {
			return out, nil, fmt.Errorf("%w: meta must be valid JSON", ErrInvalidInput)
		}
		metaStr = trimmedMeta
	}

	reqJSON, err := json.Marshal(reqFacts)
	if err != nil {
		return out, nil, err
	}
	presJSON, err := json.Marshal(notDuring)
	if err != nil {
		return out, nil, err
	}

	now := time.Now().UnixMilli()
	gateID := newID("wgt")
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		state := "armed"
		satFacts := map[string]string{}
		satJSON := "{}"
		effMetaStr := metaStr
		var trigAtVal any
		var trigAtPtr *int64

		checkedTasks := map[string]bool{}
		for _, rf := range reqFacts {
			watchTaskID, ok := parseWakeGateSuccessFactTaskID(rf)
			if !ok || checkedTasks[watchTaskID] {
				continue
			}
			checkedTasks[watchTaskID] = true
			var taskState string
			if qErr := tx.QueryRowContext(ctx, `SELECT state FROM tasks WHERE task_id = ?`, watchTaskID).Scan(&taskState); qErr != nil {
				if errors.Is(qErr, sql.ErrNoRows) {
					continue
				}
				return qErr
			}
			if taskState != string(protocol.TaskStateFailed) && taskState != string(protocol.TaskStateCancelled) {
				continue
			}
			continuing, cErr := taskBlocksWakeGateShortCircuitTx(ctx, tx, watchTaskID, "")
			if cErr != nil {
				return cErr
			}
			if continuing {
				continue
			}
			var attID, attState, errCode, errDetail string
			var recoverable int
			qErr := tx.QueryRowContext(ctx, fmt.Sprintf(`
				SELECT a.attempt_id, a.state, COALESCE(a.error_code, ''), COALESCE(a.error_detail, ''),
				       CASE WHEN %s THEN 1 ELSE 0 END
				FROM attempts a
				WHERE a.task_id = ?
				  AND a.trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
				  AND COALESCE(a.cancel_reason_kind, '') != 'prewarm_release'
				ORDER BY a.attempt_no DESC
				LIMIT 1
			`, recoverableExpiredAttemptSQL("a")), watchTaskID).Scan(&attID, &attState, &errCode, &errDetail, &recoverable)
			if errors.Is(qErr, sql.ErrNoRows) {
				continue
			}
			if qErr != nil {
				return qErr
			}
			if recoverable != 0 || (attState != string(protocol.AttemptFailed) && attState != string(protocol.AttemptExpired) && attState != string(protocol.AttemptCancelled)) {
				continue
			}
			scFact := fmt.Sprintf("task:%s=%s", watchTaskID, attState)
			if slices.Contains(reqFacts, scFact) {
				continue
			}
			var baseMeta json.RawMessage
			if effMetaStr != "{}" {
				baseMeta = json.RawMessage(effMetaStr)
			}
			var scErr error
			satJSON, _, effMetaStr, scErr = prepareWakeGateShortCircuitTx(
				ctx, tx, target, baseMeta, satFacts,
				scFact, watchTaskID, attID, attState, fmt.Sprintf("attempt %s ended with %s", attID, attState), errCode, errDetail,
			)
			if scErr != nil {
				return scErr
			}
			if !wakeGateBlockedByPresence(notDuring, currentWorkspacePresenceTx(ctx, tx)) {
				state = "triggered"
				trigAtVal = now
				v := now
				trigAtPtr = &v
			}
			break
		}

		_, err := tx.ExecContext(ctx, `
			INSERT INTO wake_gates (
				gate_id, target_mailbox, title, required_facts_json, satisfied_facts_json,
				not_during_presence_json, wake_prompt, meta_json, state, bus_delivered, created_at, updated_at, triggered_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?)
		`, gateID, target, title, string(reqJSON), satJSON, string(presJSON), prompt, effMetaStr, state, now, now, trigAtVal)
		if err != nil {
			return err
		}
		out = WakeGateRecord{
			GateID:            gateID,
			TargetMailbox:     target,
			Title:             title,
			RequiredFacts:     reqFacts,
			SatisfiedFacts:    satFacts,
			NotDuringPresence: notDuring,
			WakePrompt:        prompt,
			State:             state,
			CreatedAt:         now,
			UpdatedAt:         now,
			TriggeredAt:       trigAtPtr,
		}
		if effMetaStr != "{}" {
			out.Meta = json.RawMessage(effMetaStr)
		}
		ev, evErr := insertBusStateChangedTx(ctx, tx, "gate", "created", map[string]any{
			"gateId": out.GateID,
		}, now)
		if evErr != nil {
			return evErr
		}
		evPtr = &ev
		return nil
	})
	return out, evPtr, err
}

func insertBusStateChangedTx(ctx context.Context, tx *sql.Tx, scope, action string, extra map[string]any, nowMs int64) (protocol.EventRecord, error) {
	payload := make(map[string]any, len(extra)+3)
	for k, v := range extra {
		payload[k] = v
	}
	payload["source"] = "hub"
	if scope != "" {
		payload["scope"] = scope
	}
	if action != "" {
		payload["action"] = action
	}
	return insertEventTx(ctx, tx, eventInsert{
		StreamID:   "global",
		ActorKind:  protocol.ActorSystem,
		ActorID:    "hub:bus",
		Kind:       protocol.EventBusStateChanged,
		Visibility: protocol.VisibilityTimeline,
		Payload:    payload,
		CreatedAt:  nowMs,
	})
}

// ListWakeGates returns wake_gates ordered newest-first, optionally filtered by state ('armed'|'triggered'|'cancelled').
func (s *Store) ListWakeGates(ctx context.Context, stateFilter string) ([]WakeGateRecord, error) {
	out := []WakeGateRecord{}
	stateFilter = strings.ToLower(strings.TrimSpace(stateFilter))
	if stateFilter == "all" {
		stateFilter = ""
	}
	if stateFilter != "" && stateFilter != "armed" && stateFilter != "triggered" && stateFilter != "cancelled" {
		return nil, fmt.Errorf("%w: invalid wake_gate state %q", ErrInvalidInput, stateFilter)
	}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var rows *sql.Rows
		var err error
		if stateFilter != "" {
			rows, err = tx.QueryContext(ctx, `
				SELECT gate_id, target_mailbox, title, required_facts_json, satisfied_facts_json,
				       not_during_presence_json, wake_prompt, meta_json, state, bus_delivered, created_at, updated_at, triggered_at
				FROM wake_gates WHERE state = ? ORDER BY created_at DESC
			`, stateFilter)
		} else {
			rows, err = tx.QueryContext(ctx, `
				SELECT gate_id, target_mailbox, title, required_facts_json, satisfied_facts_json,
				       not_during_presence_json, wake_prompt, meta_json, state, bus_delivered, created_at, updated_at, triggered_at
				FROM wake_gates ORDER BY created_at DESC
			`)
		}
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			g, err := scanWakeGateRow(rows)
			if err != nil {
				return err
			}
			out = append(out, g)
		}
		return rows.Err()
	})
	return out, err
}

// CancelWakeGate transitions an armed wake gate to cancelled.
func (s *Store) CancelWakeGate(ctx context.Context, gateID string) (WakeGateRecord, error) {
	out, _, err := s.CancelWakeGateWithEvent(ctx, gateID)
	return out, err
}

func (s *Store) CancelWakeGateWithEvent(ctx context.Context, gateID string) (WakeGateRecord, *protocol.EventRecord, error) {
	var out WakeGateRecord
	var evPtr *protocol.EventRecord
	gateID = strings.TrimSpace(gateID)
	if gateID == "" {
		return out, nil, fmt.Errorf("%w: gate_id is required", ErrInvalidInput)
	}
	now := time.Now().UnixMilli()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `
			SELECT gate_id, target_mailbox, title, required_facts_json, satisfied_facts_json,
			       not_during_presence_json, wake_prompt, meta_json, state, bus_delivered, created_at, updated_at, triggered_at
			FROM wake_gates WHERE gate_id = ?
		`, gateID)
		g, err := scanWakeGateRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: wake_gate %s", ErrNotFound, gateID)
		}
		if err != nil {
			return err
		}
		if g.State == "armed" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE wake_gates SET state = 'cancelled', updated_at = ?
				WHERE gate_id = ? AND state = 'armed'
			`, now, gateID); err != nil {
				return err
			}
			g.State = "cancelled"
			g.UpdatedAt = now
			ev, evErr := insertBusStateChangedTx(ctx, tx, "gate", "cancelled", map[string]any{
				"gateId": gateID,
			}, now)
			if evErr != nil {
				return evErr
			}
			evPtr = &ev
		}
		out = g
		return nil
	})
	return out, evPtr, err
}

// SignalWakeGateFact records a satisfied fact across all armed wake_gates requiring it, and
// atomically transitions any fully-satisfied gates (not blocked by current workspace presence)
// from armed -> triggered.
func (s *Store) SignalWakeGateFact(ctx context.Context, fact, evidence string) (int, []WakeGateRecord, error) {
	updated, triggered, _, err := s.SignalWakeGateFactWithEvent(ctx, fact, evidence)
	return updated, triggered, err
}

func (s *Store) SignalWakeGateFactWithEvent(ctx context.Context, fact, evidence string) (int, []WakeGateRecord, *protocol.EventRecord, error) {
	fact = strings.TrimSpace(fact)
	if fact == "" {
		return 0, nil, nil, fmt.Errorf("%w: fact is required", ErrInvalidInput)
	}
	now := time.Now().UnixMilli()

	var updated int
	var triggered []WakeGateRecord
	var evPtr *protocol.EventRecord

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		updated, triggered, txErr = signalWakeGateFactTx(ctx, tx, fact, evidence, now)
		if txErr != nil {
			return txErr
		}
		if updated > 0 || len(triggered) > 0 {
			ev, evErr := insertBusStateChangedTx(ctx, tx, "gate", "signaled", map[string]any{
				"fact":      fact,
				"updated":   updated,
				"triggered": len(triggered),
			}, now)
			if evErr != nil {
				return evErr
			}
			evPtr = &ev
		}
		return nil
	})
	return updated, triggered, evPtr, err
}

// signalWakeGateFactTx records a satisfied fact inside an existing BEGIN IMMEDIATE write tx,
// atomically transitioning any newly-satisfied armed wake_gates to state='triggered' with
// bus_delivered=0 so startup/maintenance recovery guarantees delivery across crashes.
func signalWakeGateFactTx(ctx context.Context, tx *sql.Tx, fact, evidence string, now int64) (int, []WakeGateRecord, error) {
	fact = strings.TrimSpace(fact)
	if fact == "" {
		return 0, nil, nil
	}
	evidence = truncateRunes(strings.TrimSpace(evidence), 500)
	if now == 0 {
		now = time.Now().UnixMilli()
	}

	currentPresence := currentWorkspacePresenceTx(ctx, tx)

	rows, err := tx.QueryContext(ctx, `
		SELECT gate_id, target_mailbox, title, required_facts_json, satisfied_facts_json,
		       not_during_presence_json, wake_prompt, meta_json, state, bus_delivered, created_at, updated_at, triggered_at
		FROM wake_gates
		WHERE state = 'armed'
		ORDER BY created_at ASC
	`)
	if err != nil {
		return 0, nil, err
	}
	var armed []WakeGateRecord
	for rows.Next() {
		g, err := scanWakeGateRow(rows)
		if err != nil {
			rows.Close()
			return 0, nil, err
		}
		armed = append(armed, g)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, nil, err
	}
	rows.Close()

	factAttemptID := extractWakeGateEvidenceAttemptID(evidence)
	var reviewWorkerID string
	if strings.HasPrefix(fact, "review:") && strings.HasSuffix(fact, "=approved") {
		reviewWorkerID = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(fact, "review:"), "=approved"))
	}
	failTaskID, failState, isTaskFailFact := parseTaskTerminalFailureFact(fact)
	var (
		failTaskChecked    bool
		failTaskContinuing bool
		failTaskErrLoaded  bool
		failErrCode        string
		failErrDetail      string
	)

	var updated int
	var triggered []WakeGateRecord
	for _, g := range armed {
		if !slices.Contains(g.RequiredFacts, fact) {
			if !isTaskFailFact || wakeGateIsShortCircuited(g.Meta) || !wakeGateHasUnsatisfiedSuccessFactForTask(g, failTaskID) {
				continue
			}
			if !failTaskChecked {
				var cErr error
				failTaskContinuing, cErr = taskBlocksWakeGateShortCircuitTx(ctx, tx, failTaskID, factAttemptID)
				if cErr != nil {
					return 0, nil, cErr
				}
				failTaskChecked = true
			}
			if failTaskContinuing {
				continue
			}
			if !failTaskErrLoaded {
				failErrCode, failErrDetail = loadTerminalAttemptErrorForTaskTx(ctx, tx, failTaskID, factAttemptID)
				failTaskErrLoaded = true
			}
			if g.SatisfiedFacts == nil {
				g.SatisfiedFacts = map[string]string{}
			}
			satJSON, updatedMetaRaw, updatedMetaStr, scErr := prepareWakeGateShortCircuitTx(
				ctx, tx, g.TargetMailbox, g.Meta, g.SatisfiedFacts,
				fact, failTaskID, factAttemptID, failState, evidence, failErrCode, failErrDetail,
			)
			if scErr != nil {
				return 0, nil, scErr
			}
			g.Meta = updatedMetaRaw
			updated++
			if !wakeGateBlockedByPresence(g.NotDuringPresence, currentPresence) {
				if _, err := tx.ExecContext(ctx, `
					UPDATE wake_gates
					SET satisfied_facts_json = ?, meta_json = ?, state = 'triggered', bus_delivered = 0, updated_at = ?, triggered_at = ?
					WHERE gate_id = ? AND state = 'armed'
				`, satJSON, updatedMetaStr, now, now, g.GateID); err != nil {
					return 0, nil, err
				}
				g.State = "triggered"
				g.BusDelivered = false
				g.UpdatedAt = now
				v := now
				g.TriggeredAt = &v
				triggered = append(triggered, g)
			} else {
				if _, err := tx.ExecContext(ctx, `
					UPDATE wake_gates
					SET satisfied_facts_json = ?, meta_json = ?, updated_at = ?
					WHERE gate_id = ? AND state = 'armed'
				`, satJSON, updatedMetaStr, now, g.GateID); err != nil {
					return 0, nil, err
				}
			}
			continue
		}
		if g.SatisfiedFacts == nil {
			g.SatisfiedFacts = map[string]string{}
		}
		evVal := evidence
		if evVal == "" {
			evVal = "ok"
		}
		g.SatisfiedFacts[fact] = evVal
		satJSON, err := json.Marshal(g.SatisfiedFacts)
		if err != nil {
			return 0, nil, err
		}

		var coveredRaw string
		_ = tx.QueryRowContext(ctx, `SELECT COALESCE(covered_attempts_json, '[]') FROM wake_gates WHERE gate_id = ?`, g.GateID).Scan(&coveredRaw)
		var covered []string
		_ = json.Unmarshal([]byte(coveredRaw), &covered)
		addCovered := func(aid string) {
			aid = strings.TrimSpace(aid)
			if aid != "" && !slices.Contains(covered, aid) {
				covered = append(covered, aid)
			}
		}
		if factAttemptID != "" {
			addCovered(factAttemptID)
		}
		if reviewWorkerID != "" {
			wantWorkerTaskFact := "task:" + reviewWorkerID + "=succeeded"
			if slices.Contains(g.RequiredFacts, wantWorkerTaskFact) {
				if evAttemptID := extractWakeGateEvidenceAttemptID(g.SatisfiedFacts[wantWorkerTaskFact]); evAttemptID != "" {
					addCovered(evAttemptID)
				}
			} else {
				var latestWorkerAtt string
				if qErr := tx.QueryRowContext(ctx, `
					SELECT attempt_id FROM attempts
					WHERE task_id = ? AND state = 'succeeded' AND COALESCE(finished_at, 0) >= ?
					ORDER BY attempt_no DESC LIMIT 1
				`, reviewWorkerID, g.CreatedAt).Scan(&latestWorkerAtt); qErr == nil {
					addCovered(latestWorkerAtt)
				}
			}
		}
		if covered == nil {
			covered = []string{}
		}
		covBytes, err := json.Marshal(covered)
		if err != nil {
			return 0, nil, err
		}

		updated++

		shouldTrigger := wakeGateFactsAllSatisfied(g.RequiredFacts, g.SatisfiedFacts) &&
			!wakeGateBlockedByPresence(g.NotDuringPresence, currentPresence)
		if shouldTrigger {
			if _, err := tx.ExecContext(ctx, `
				UPDATE wake_gates
				SET satisfied_facts_json = ?, covered_attempts_json = ?, state = 'triggered', bus_delivered = 0, updated_at = ?, triggered_at = ?
				WHERE gate_id = ? AND state = 'armed'
			`, string(satJSON), string(covBytes), now, now, g.GateID); err != nil {
				return 0, nil, err
			}
			g.State = "triggered"
			g.BusDelivered = false
			g.UpdatedAt = now
			v := now
			g.TriggeredAt = &v
			triggered = append(triggered, g)
		} else {
			if _, err := tx.ExecContext(ctx, `
				UPDATE wake_gates
				SET satisfied_facts_json = ?, covered_attempts_json = ?, updated_at = ?
				WHERE gate_id = ? AND state = 'armed'
			`, string(satJSON), string(covBytes), now, g.GateID); err != nil {
				return 0, nil, err
			}
		}
	}
	return updated, triggered, nil
}

// EvaluateArmedWakeGatesForPresence re-evaluates all armed wake_gates after workspace presence
// changes (e.g. sleeping -> online), atomically triggering any whose facts are all satisfied and
// whose not_during_presence no longer blocks currentStatus.
func (s *Store) EvaluateArmedWakeGatesForPresence(ctx context.Context, currentStatus protocol.WorkspacePresenceStatus) ([]WakeGateRecord, error) {
	triggered, _, err := s.EvaluateArmedWakeGatesForPresenceWithEvent(ctx, currentStatus)
	return triggered, err
}

func (s *Store) EvaluateArmedWakeGatesForPresenceWithEvent(ctx context.Context, currentStatus protocol.WorkspacePresenceStatus) ([]WakeGateRecord, *protocol.EventRecord, error) {
	now := time.Now().UnixMilli()
	var triggered []WakeGateRecord
	var evPtr *protocol.EventRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT gate_id, target_mailbox, title, required_facts_json, satisfied_facts_json,
			       not_during_presence_json, wake_prompt, meta_json, state, bus_delivered, created_at, updated_at, triggered_at
			FROM wake_gates
			WHERE state = 'armed'
			ORDER BY created_at ASC
		`)
		if err != nil {
			return err
		}
		var armed []WakeGateRecord
		for rows.Next() {
			g, err := scanWakeGateRow(rows)
			if err != nil {
				rows.Close()
				return err
			}
			armed = append(armed, g)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		for _, g := range armed {
			if !wakeGateFactsAllSatisfied(g.RequiredFacts, g.SatisfiedFacts) && !wakeGateIsShortCircuited(g.Meta) {
				continue
			}
			if wakeGateBlockedByPresence(g.NotDuringPresence, currentStatus) {
				continue
			}
			res, err := tx.ExecContext(ctx, `
				UPDATE wake_gates
				SET state = 'triggered', bus_delivered = 0, updated_at = ?, triggered_at = ?
				WHERE gate_id = ? AND state = 'armed'
			`, now, now, g.GateID)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				g.State = "triggered"
				g.BusDelivered = false
				g.UpdatedAt = now
				v := now
				g.TriggeredAt = &v
				triggered = append(triggered, g)
			}
		}
		if len(triggered) > 0 {
			ev, evErr := insertBusStateChangedTx(ctx, tx, "gate", "triggered_by_presence", map[string]any{
				"triggered": len(triggered),
			}, now)
			if evErr != nil {
				return evErr
			}
			evPtr = &ev
		}
		return nil
	})
	return triggered, evPtr, err
}

// ListUndeliveredTriggeredWakeGates returns triggered wake gates whose bus delivery has not yet been acknowledged.
func (s *Store) ListUndeliveredTriggeredWakeGates(ctx context.Context) ([]WakeGateRecord, error) {
	out := []WakeGateRecord{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT gate_id, target_mailbox, title, required_facts_json, satisfied_facts_json,
			       not_during_presence_json, wake_prompt, meta_json, state, bus_delivered, created_at, updated_at, triggered_at
			FROM wake_gates
			WHERE state = 'triggered' AND bus_delivered = 0
			ORDER BY triggered_at ASC, created_at ASC
		`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			g, err := scanWakeGateRow(rows)
			if err != nil {
				return err
			}
			out = append(out, g)
		}
		return rows.Err()
	})
	return out, err
}

// MarkWakeGateBusDelivered marks a triggered wake gate as delivered (or permanently settled) to busd.
func (s *Store) MarkWakeGateBusDelivered(ctx context.Context, gateID string) error {
	_, err := s.MarkWakeGateBusDeliveredWithEvent(ctx, gateID)
	return err
}

// MarkWakeGateBusDeliveredWithEvent marks a triggered wake gate as delivered and emits bus.state_changed atomically when mutated.
func (s *Store) MarkWakeGateBusDeliveredWithEvent(ctx context.Context, gateID string) (*protocol.EventRecord, error) {
	gateID = strings.TrimSpace(gateID)
	if gateID == "" {
		return nil, nil
	}
	var busEv *protocol.EventRecord
	now := time.Now().UnixMilli()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE wake_gates SET bus_delivered = 1, updated_at = ?
			WHERE gate_id = ? AND state = 'triggered' AND bus_delivered = 0
		`, now, gateID)
		if err != nil {
			return err
		}
		if n, nErr := res.RowsAffected(); nErr == nil && n > 0 {
			ev, evErr := insertBusStateChangedTx(ctx, tx, "wake_gates", "mark_delivered", map[string]any{
				"gateId": gateID,
			}, now)
			if evErr != nil {
				return evErr
			}
			evCopy := ev
			busEv = &evCopy
		}
		return nil
	})
	return busEv, err
}

// WebhookSourceRecord represents a configured HMAC-verified webhook ingress in webhook_sources.
// SecretHMAC is intentionally omitted from JSON serialization so GET listings NEVER leak plaintext secrets.
type WebhookSourceRecord struct {
	SourceID      string                `json:"source_id"`
	SecretHMAC    string                `json:"-"`
	HasSecret     bool                  `json:"has_secret"`
	Mode          string                `json:"mode"`
	TargetMailbox string                `json:"target_mailbox,omitempty"`
	TopicID       string                `json:"topic_id,omitempty"`
	FactTemplate  string                `json:"fact_template,omitempty"`
	Meta          *protocol.WebhookMeta `json:"meta,omitempty"`
	Enabled       bool                  `json:"enabled"`
	CreatedAt     int64                 `json:"created_at"`
	UpdatedAt     int64                 `json:"updated_at"`
}

// UpsertWebhookSourceParams configures creation or update of a webhook source.
type UpsertWebhookSourceParams struct {
	SourceID      string
	SecretHMAC    string
	Mode          string
	TargetMailbox string
	TopicID       string
	FactTemplate  string
	Meta          *protocol.WebhookMeta
	Enabled       *bool
}

const webhookSourceColumns = `source_id, secret_hmac, mode, target_mailbox, topic_id,
	fact_template, meta_json, enabled, created_at, updated_at`

func scanWebhookSourceRow(scanner interface{ Scan(...any) error }) (WebhookSourceRecord, error) {
	var r WebhookSourceRecord
	var metaJSON string
	var enabledInt int
	if err := scanner.Scan(
		&r.SourceID, &r.SecretHMAC, &r.Mode, &r.TargetMailbox, &r.TopicID,
		&r.FactTemplate, &metaJSON, &enabledInt, &r.CreatedAt, &r.UpdatedAt,
	); err != nil {
		return r, err
	}
	var meta protocol.WebhookMeta
	if err := json.Unmarshal([]byte(metaJSON), &meta); err != nil {
		return r, err
	}
	if meta.Spawn != nil {
		r.Meta = &meta
	}
	r.HasSecret = strings.TrimSpace(r.SecretHMAC) != ""
	r.Enabled = enabledInt != 0
	return r, nil
}

// UpsertWebhookSource creates or updates a webhook source in webhook_sources.
func (s *Store) UpsertWebhookSource(ctx context.Context, p UpsertWebhookSourceParams) (WebhookSourceRecord, error) {
	out, _, err := s.UpsertWebhookSourceWithEvent(ctx, p)
	return out, err
}

func (s *Store) UpsertWebhookSourceWithEvent(ctx context.Context, p UpsertWebhookSourceParams) (WebhookSourceRecord, *protocol.EventRecord, error) {
	var out WebhookSourceRecord
	var evPtr *protocol.EventRecord
	sourceID := strings.TrimSpace(p.SourceID)
	if sourceID == "" {
		return out, nil, fmt.Errorf("%w: source_id is required", ErrInvalidInput)
	}
	for _, ch := range sourceID {
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' || ch == '.') {
			return out, nil, fmt.Errorf("%w: source_id contains invalid character %q", ErrInvalidInput, ch)
		}
	}
	mode := strings.ToLower(strings.TrimSpace(p.Mode))
	if mode == "" {
		mode = "inbox"
	}
	if mode != "inbox" && mode != "immediate" {
		return out, nil, fmt.Errorf("%w: mode must be \"inbox\" or \"immediate\"", ErrInvalidInput)
	}
	targetMB := strings.TrimSpace(p.TargetMailbox)
	topicID := strings.TrimSpace(p.TopicID)
	if mode == "immediate" && targetMB == "" {
		return out, nil, fmt.Errorf("%w: target_mailbox is required when mode=\"immediate\"", ErrInvalidInput)
	}
	if mode == "inbox" && topicID == "" {
		topicID = "webhook:" + sourceID
	}
	projectID, spawn := strings.CutPrefix(targetMB, "spawn:")
	if p.Meta != nil && p.Meta.Spawn != nil && (mode != "immediate" || !spawn || strings.TrimSpace(projectID) == "") {
		return out, nil, fmt.Errorf("%w: meta.spawn requires an immediate spawn target", ErrInvalidInput)
	}
	enabled := true
	if p.Enabled != nil {
		enabled = *p.Enabled
	}
	secret := strings.TrimSpace(p.SecretHMAC)
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		existing, err := scanWebhookSourceRow(tx.QueryRowContext(ctx,
			"SELECT "+webhookSourceColumns+" FROM webhook_sources WHERE source_id = ?", sourceID))
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if secret == "" {
			secret = existing.SecretHMAC
			if secret == "" {
				return fmt.Errorf("%w: secret_hmac is required when creating webhook source %q", ErrInvalidInput, sourceID)
			}
		}
		// Omission preserves a binding only while editing the same immediate target.
		meta := p.Meta
		if meta == nil && mode == "immediate" && existing.Mode == mode && existing.TargetMailbox == targetMB {
			meta = existing.Meta
		}
		metaJSON := "{}"
		if meta != nil {
			raw, err := json.Marshal(meta)
			if err != nil {
				return err
			}
			metaJSON = string(raw)
		}
		var scanErr error
		out, scanErr = scanWebhookSourceRow(tx.QueryRowContext(ctx, `
			INSERT INTO webhook_sources (`+webhookSourceColumns+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(source_id) DO UPDATE SET
				secret_hmac = excluded.secret_hmac, mode = excluded.mode, target_mailbox = excluded.target_mailbox,
				topic_id = excluded.topic_id, fact_template = excluded.fact_template, meta_json = excluded.meta_json,
				enabled = excluded.enabled, updated_at = excluded.updated_at
			RETURNING `+webhookSourceColumns,
			sourceID, secret, mode, targetMB, topicID, strings.TrimSpace(p.FactTemplate), metaJSON, enabled, now, now))
		if scanErr != nil {
			return scanErr
		}
		ev, evErr := insertBusStateChangedTx(ctx, tx, "webhook", "upserted", map[string]any{
			"sourceId": out.SourceID,
		}, now)
		if evErr != nil {
			return evErr
		}
		evPtr = &ev
		return nil
	})
	return out, evPtr, err
}

// GetWebhookSource loads a single webhook source (including SecretHMAC for server-side verification).
func (s *Store) GetWebhookSource(ctx context.Context, sourceID string) (WebhookSourceRecord, error) {
	var out WebhookSourceRecord
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `
			SELECT `+webhookSourceColumns+`
			FROM webhook_sources WHERE source_id = ?
		`, strings.TrimSpace(sourceID))
		r, err := scanWebhookSourceRow(row)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: webhook source %s", ErrNotFound, sourceID)
		}
		if err != nil {
			return err
		}
		out = r
		return nil
	})
	return out, err
}

// ListWebhookSources lists all configured webhook sources (SecretHMAC is omitted from JSON).
func (s *Store) ListWebhookSources(ctx context.Context) ([]WebhookSourceRecord, error) {
	out := []WebhookSourceRecord{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT `+webhookSourceColumns+`
			FROM webhook_sources ORDER BY source_id ASC
		`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			r, err := scanWebhookSourceRow(rows)
			if err != nil {
				return err
			}
			out = append(out, r)
		}
		return rows.Err()
	})
	return out, err
}

// DeleteWebhookSource removes a configured webhook source.
func (s *Store) DeleteWebhookSource(ctx context.Context, sourceID string) error {
	_, err := s.DeleteWebhookSourceWithEvent(ctx, sourceID)
	return err
}

func (s *Store) DeleteWebhookSourceWithEvent(ctx context.Context, sourceID string) (*protocol.EventRecord, error) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return nil, fmt.Errorf("%w: source_id is required", ErrInvalidInput)
	}
	var evPtr *protocol.EventRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM webhook_sources WHERE source_id = ?`, sourceID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("%w: webhook source %s", ErrNotFound, sourceID)
		}
		ev, evErr := insertBusStateChangedTx(ctx, tx, "webhook", "deleted", map[string]any{
			"sourceId": sourceID,
		}, time.Now().UnixMilli())
		if evErr != nil {
			return evErr
		}
		evPtr = &ev
		return nil
	})
	return evPtr, err
}
