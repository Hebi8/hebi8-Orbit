package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// BusTaskSnapshot holds the minimal task metadata needed to synchronize Orbit tasks
// with h8o-busd mailboxes.
type BusTaskSnapshot struct {
	TaskID          string
	ProjectID       string
	Title           string
	State           protocol.TaskState
	ActiveAttemptID string
}

func busTaskTitle(taskID, title, goal string) string {
	if title = strings.TrimSpace(title); title != "" {
		return title
	}
	first, _, _ := strings.Cut(goal, "\n")
	if first = strings.TrimSpace(first); first != "" {
		return first
	}
	return taskID
}

// ListUnarchivedTasksForBus returns all non-archived tasks so h8o-hub can synchronize
// mailbox lifecycle and presence state when h8o-busd starts.
func (s *Store) ListUnarchivedTasksForBus(ctx context.Context) ([]BusTaskSnapshot, error) {
	out := []BusTaskSnapshot{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT task_id, project_id, title, goal, state, active_attempt_id
			FROM tasks
			WHERE archived_at IS NULL
			ORDER BY created_at ASC
		`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var snap BusTaskSnapshot
			var goal, stateStr string
			var activeAtt sql.NullString
			if err := rows.Scan(&snap.TaskID, &snap.ProjectID, &snap.Title, &goal, &stateStr, &activeAtt); err != nil {
				return err
			}
			snap.State = protocol.TaskState(stateStr)
			if activeAtt.Valid {
				snap.ActiveAttemptID = activeAtt.String
			}
			snap.Title = busTaskTitle(snap.TaskID, snap.Title, goal)
			out = append(out, snap)
		}
		return rows.Err()
	})
	return out, err
}

// RecordBusSayToUser appends a live mid-turn assistant message batch onto the task's
// active attempt timeline without queuing it in busd.
func (s *Store) RecordBusSayToUser(ctx context.Context, taskID, attemptID, actorID, body, idempotencyKey string) (protocol.EventRecord, error) {
	return s.RecordBusSayToUserWithReply(ctx, taskID, attemptID, actorID, body, "", idempotencyKey, false)
}

func stringMapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func stringSlicesEqualAsSet(a, b []string) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	setA := make(map[string]struct{}, len(a))
	for _, s := range a {
		if t := strings.TrimSpace(s); t != "" {
			setA[t] = struct{}{}
		}
	}
	setB := make(map[string]struct{}, len(b))
	for _, s := range b {
		if t := strings.TrimSpace(s); t != "" {
			setB[t] = struct{}{}
		}
	}
	if len(setA) != len(setB) {
		return false
	}
	for k := range setA {
		if _, ok := setB[k]; !ok {
			return false
		}
	}
	return true
}

// isPendingInputStaticallyMirrorBlocked checks whether a pending input carries explicit
// routing, adapter/config/refTasks, fork_new_session, steer, delivery, or non-followup overrides
// that MUST never be mirrored onto busd or consumed mid-turn by the active attempt.
func isPendingInputStaticallyMirrorBlocked(pi protocol.PendingInput, rt *PendingInputRoute) bool {
	if pi.Kind != protocol.PendingInputFollowup {
		return true
	}
	if pi.Payload != nil {
		if modeStr, _ := pi.Payload["mode"].(string); modeStr != "" &&
			protocol.FollowupMode(modeStr) != protocol.FollowupModeQueue &&
			protocol.FollowupMode(modeStr) != protocol.FollowupModeInject {
			return true
		}
		if refs, ok := pi.Payload["refTasks"]; ok && refs != nil {
			switch v := refs.(type) {
			case []any:
				if len(v) > 0 {
					return true
				}
			case []protocol.ReferencedTaskMeta:
				if len(v) > 0 {
					return true
				}
			}
		}
		if len(extractPromptAttachmentsFromMap(pi.Payload)) > 0 {
			return true
		}
	}
	if rt != nil {
		if rt.DisableBusMirror || rt.RouteExplicit || rt.ForceNewSession || rt.InputDeliveryID != "" {
			return true
		}
		if rt.TriggerKind != "" && rt.TriggerKind != protocol.TriggerFollowup {
			return true
		}
	}
	return false
}

func stringMapsEqualIgnoringActiveFullMode(rtCfg, attCfg map[string]string) bool {
	if stringMapsEqual(rtCfg, attCfg) {
		return true
	}
	// Non-AGY single-turn full-bypass attempts intentionally omit "mode" from task defaults
	// so the next turn reverts unless re-authorized. Plain in-turn injections with no mode
	// override remain compatible with the active full-permission attempt.
	if strings.TrimSpace(rtCfg["mode"]) != "" || !protocol.IsFullBypassMode(attCfg["mode"]) {
		return false
	}
	for k, v := range rtCfg {
		if k == "mode" {
			continue
		}
		if attCfg[k] != v {
			return false
		}
	}
	for k, v := range attCfg {
		if k == "mode" {
			continue
		}
		if rtCfg[k] != v {
			return false
		}
	}
	return true
}

// isPendingInputRouteIncompatibleWithAttempt returns true when rt targets a different machine,
// adapter, part/location/isolation, desired config, or resource set than activeAtt.
func isPendingInputRouteIncompatibleWithAttempt(rt *PendingInputRoute, activeAtt *AttemptRecord) bool {
	if rt == nil || activeAtt == nil {
		return false
	}
	if rt.MachineID != "" && activeAtt.MachineID != "" && rt.MachineID != activeAtt.MachineID {
		return true
	}
	if rt.Adapter != "" && activeAtt.Adapter != "" && rt.Adapter != activeAtt.Adapter {
		return true
	}
	if rt.Isolation != "" && activeAtt.Isolation != "" && rt.Isolation != activeAtt.Isolation {
		return true
	}
	if rt.PartID != "" && activeAtt.PartID != "" && rt.PartID != activeAtt.PartID {
		return true
	}
	if rt.LocationID != "" && activeAtt.LocationID != "" && rt.LocationID != activeAtt.LocationID {
		return true
	}
	if rt.DesiredConfig != nil && !stringMapsEqualIgnoringActiveFullMode(rt.DesiredConfig, activeAtt.DesiredConfig) {
		return true
	}
	if !stringSlicesEqualAsSet(rt.RequiredResources, activeAtt.RequiredResources) {
		return true
	}
	return false
}

// IsPendingInputBusMirrorEligible reports whether inputID on taskID is currently queued,
// does not carry route/adapter/config/refTasks overrides, is not bound to a steer cancel,
// and matches the currently active attempt's execution config so mirroring it onto busd is safe.
func (s *Store) IsPendingInputBusMirrorEligible(ctx context.Context, taskID, inputID string) (bool, error) {
	taskID = strings.TrimSpace(taskID)
	inputID = strings.TrimSpace(inputID)
	if taskID == "" || inputID == "" {
		return false, nil
	}
	var eligible bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var activeAttID, pendingSteerID string
		var archivedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(active_attempt_id, ''), COALESCE(pending_steer_input_id, ''), archived_at
			FROM tasks WHERE task_id = ?
		`, taskID).Scan(&activeAttID, &pendingSteerID, &archivedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if archivedAt.Valid || activeAttID == "" || pendingSteerID == inputID {
			return nil
		}
		_, ok, err := pendingInputConsumableByAttemptTx(ctx, tx, taskID, inputID, activeAttID)
		if err != nil {
			return err
		}
		eligible = ok
		return nil
	})
	return eligible, err
}

// pendingInputConsumableByAttemptTx verifies that inputID is still queued and that
// callerAttemptID is the live, non-cancelling active attempt on taskID and neither
// tasks nor attempts has bound inputID or callerAttemptID to a Steer/cancel,
// nor does inputID carry route/adapter/config/refTasks overrides incompatible with callerAttemptID.
func pendingInputConsumableByAttemptTx(ctx context.Context, tx *sql.Tx, taskID, inputID, callerAttemptID string) (protocol.PendingInput, bool, error) {
	if taskID == "" || inputID == "" || callerAttemptID == "" {
		return protocol.PendingInput{}, false, nil
	}

	var activeAttID, pendingSteerID string
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(active_attempt_id, ''), COALESCE(pending_steer_input_id, '')
		FROM tasks WHERE task_id = ?
	`, taskID).Scan(&activeAttID, &pendingSteerID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return protocol.PendingInput{}, false, nil
		}
		return protocol.PendingInput{}, false, err
	}
	if activeAttID != callerAttemptID || pendingSteerID == inputID {
		return protocol.PendingInput{}, false, nil
	}

	actRec, err := loadAttemptRecordTx(ctx, tx, callerAttemptID)
	if err != nil {
		if errors.Is(err, ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
			return protocol.PendingInput{}, false, nil
		}
		return protocol.PendingInput{}, false, err
	}
	if actRec.TaskID != taskID || !slices.Contains(protocol.ActiveAttemptStates, actRec.State) || actRec.CancelRequested || actRec.SteerInputID != "" || actRec.TriggerKind.IsInternalRollover() {
		return protocol.PendingInput{}, false, nil
	}

	row := tx.QueryRowContext(ctx, `
		SELECT input_id, task_id, project_id, kind, source, body, payload_json, route_json, position, state, created_at, updated_at, dispatched_attempt_id
		FROM task_pending_inputs
		WHERE task_id = ? AND input_id = ?
	`, taskID, inputID)
	pi, routeRaw, scanErr := scanPendingInputWithRoute(row)
	if errors.Is(scanErr, sql.ErrNoRows) {
		return protocol.PendingInput{}, false, nil
	}
	if scanErr != nil {
		return protocol.PendingInput{}, false, scanErr
	}
	if pi.State != protocol.PendingInputQueued {
		return protocol.PendingInput{}, false, nil
	}
	rt := parsePendingInputRoute(routeRaw)
	if isPendingInputStaticallyMirrorBlocked(pi, rt) || isPendingInputRouteIncompatibleWithAttempt(rt, &actRec) {
		return protocol.PendingInput{}, false, nil
	}
	return pi, true, nil
}

// InspectPendingInputForHook checks read-only whether a mirrored pending input is still
// eligible to be surfaced to callerAttemptID (still queued, not withdrawn, not steered
// away from a cancelling attempt, and without route/adapter/config/refTasks overrides),
// returning the authoritative live body from Orbit Store.
// terminal=true indicates the pending input no longer exists, is no longer queued, or is
// permanently ineligible for bus mirroring, so callers may clean up the stale mirror in busd.
func (s *Store) InspectPendingInputForHook(ctx context.Context, taskID, inputID, callerAttemptID string) (eligible bool, terminal bool, latestBody string, err error) {
	taskID = strings.TrimSpace(taskID)
	inputID = strings.TrimSpace(inputID)
	callerAttemptID = strings.TrimSpace(callerAttemptID)
	if taskID == "" || inputID == "" {
		return false, true, "", nil
	}
	err = s.WithReadTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `
			SELECT input_id, task_id, project_id, kind, source, body, payload_json, route_json, position, state, created_at, updated_at, dispatched_attempt_id
			FROM task_pending_inputs
			WHERE task_id = ? AND input_id = ?
		`, taskID, inputID)
		pi, routeRaw, scanErr := scanPendingInputWithRoute(row)
		if errors.Is(scanErr, sql.ErrNoRows) {
			terminal = true
			return nil
		}
		if scanErr != nil {
			return scanErr
		}
		if pi.State != protocol.PendingInputQueued {
			terminal = true
			return nil
		}
		rt := parsePendingInputRoute(routeRaw)
		if isPendingInputStaticallyMirrorBlocked(pi, rt) {
			terminal = true
			return nil
		}
		if callerAttemptID != "" {
			checked, ok, pErr := pendingInputConsumableByAttemptTx(ctx, tx, taskID, inputID, callerAttemptID)
			if pErr != nil || !ok {
				return pErr
			}
			eligible = true
			latestBody = checked.Body
			return nil
		}
		// Without an explicit callerAttemptID (e.g., piggyback check), still suppress inputs
		// bound as a pending steer target on the task.
		var pendingSteerID string
		if qErr := tx.QueryRowContext(ctx, `SELECT COALESCE(pending_steer_input_id, '') FROM tasks WHERE task_id = ?`, taskID).Scan(&pendingSteerID); qErr == nil && pendingSteerID == inputID {
			return nil
		}
		eligible = true
		latestBody = pi.Body
		return nil
	})
	return eligible, terminal, latestBody, err
}

// InputBodyHash identifies the exact revision delivered by a bus read, even
// if two user edits have the same millisecond timestamp.
func InputBodyHash(body string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
}

// ConsumePendingInputInTurn atomically transitions a still-queued task_pending_inputs row
// to dispatched (tagged with the currently running attemptID) when the active turn reads it
// mid-flight via bus_read. Refuses consumption if the input was deleted/dispatched, if
// callerAttemptID is no longer the active attempt, if cancel_requested is set, or if the
// input is bound as a Steer target on tasks or attempts.
func (s *Store) ConsumePendingInputInTurn(ctx context.Context, taskID, inputID, attemptID, bodyHash string) (consumed bool, latestBody string, ev *protocol.EventRecord, err error) {
	taskID = strings.TrimSpace(taskID)
	inputID = strings.TrimSpace(inputID)
	attemptID = strings.TrimSpace(attemptID)
	if taskID == "" || inputID == "" || attemptID == "" {
		return false, "", nil, nil
	}
	now := time.Now().UnixMilli()
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		pi, ok, checkErr := pendingInputConsumableByAttemptTx(ctx, tx, taskID, inputID, attemptID)
		if checkErr != nil || !ok || InputBodyHash(pi.Body) != bodyHash {
			return checkErr
		}
		res, execErr := tx.ExecContext(ctx, `
			UPDATE task_pending_inputs
			SET state = 'dispatched', dispatched_attempt_id = ?, updated_at = ?
			WHERE task_id = ? AND input_id = ? AND state = 'queued'
		`, attemptID, now, taskID, inputID)
		if execErr != nil {
			return execErr
		}
		n, _ := res.RowsAffected()
		if n == 0 {
			return nil
		}
		if err := syncReviewGateReviseAttemptOnCreateTx(ctx, tx, taskID, inputID, attemptID, now); err != nil {
			return err
		}

		var remaining int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_pending_inputs WHERE task_id = ? AND state = 'queued'`, taskID).Scan(&remaining); err != nil {
			return err
		}
		if remaining == 0 {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET pending_queue_drain = 0, updated_at = ? WHERE task_id = ?
			`, now, taskID); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET updated_at = ? WHERE task_id = ?
			`, now, taskID); err != nil {
				return err
			}
		}

		rec, evErr := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  pi.ProjectID,
			TaskID:     taskID,
			AttemptID:  attemptID,
			ActorKind:  protocol.ActorAgent,
			ActorID:    "bus_read",
			Kind:       protocol.EventQueueUpdated,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"action":              "dispatched",
				"inputId":             inputID,
				"kind":                pi.Kind,
				"dispatchedAttemptId": attemptID,
				"consumedInTurn":      true,
			},
			CreatedAt: now,
		})
		if evErr != nil {
			return evErr
		}
		consumed = true
		latestBody = pi.Body
		ev = &rec
		return nil
	})
	return consumed, latestBody, ev, err
}

// BusWakeReceipt records the durable delivery receipt for a bus wake ticket, including
// the exact subset of direct messages and feed items that entered the wakeup prompt so
// crash-recovery replays the exact same subset AckWake without swallowing unshown items.
type BusWakeReceipt struct {
	TicketID         string   `json:"ticketId"`
	TaskID           string   `json:"taskId"`
	AttemptID        string   `json:"attemptId,omitempty"`
	ConsumedMsgIDs   []string `json:"consumedMsgIds,omitempty"`
	ConsumedFeedSeqs []int64  `json:"consumedFeedSeqs,omitempty"`
	HasExplicitSet   bool     `json:"hasExplicitSet,omitempty"`
	RequeueRemaining bool     `json:"requeueRemaining,omitempty"`
}

func busWakeReceiptKey(ticketID string) string {
	return "bus_wake:" + strings.TrimSpace(ticketID)
}

func getBusWakeReceiptTx(ctx context.Context, tx *sql.Tx, ticketID string) (BusWakeReceipt, bool, error) {
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" {
		return BusWakeReceipt{}, false, nil
	}
	var resultJSON string
	err := tx.QueryRowContext(ctx, `SELECT result_json FROM pa_action_receipts WHERE idempotency_key = ?`, busWakeReceiptKey(ticketID)).Scan(&resultJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return BusWakeReceipt{}, false, nil
	}
	if err != nil {
		return BusWakeReceipt{}, false, err
	}
	var rec BusWakeReceipt
	if strings.TrimSpace(resultJSON) != "" {
		_ = json.Unmarshal([]byte(resultJSON), &rec)
	}
	if rec.TicketID == "" {
		rec.TicketID = ticketID
	}
	return rec, true, nil
}

func hasBusWakeReceiptTx(ctx context.Context, tx *sql.Tx, ticketID string) (bool, error) {
	_, found, err := getBusWakeReceiptTx(ctx, tx, ticketID)
	return found, err
}

func saveBusWakeReceiptTx(ctx context.Context, tx *sql.Tx, rec BusWakeReceipt, now int64) error {
	rec.TicketID = strings.TrimSpace(rec.TicketID)
	if rec.TicketID == "" {
		return nil
	}
	rec.AttemptID = strings.TrimSpace(rec.AttemptID)
	if now == 0 {
		now = time.Now().UnixMilli()
	}
	payload, _ := json.Marshal(rec)
	_, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO pa_action_receipts (idempotency_key, action, param_hash, result_json, created_at)
		VALUES (?, 'bus_wake', ?, ?, ?)
	`, busWakeReceiptKey(rec.TicketID), rec.AttemptID, string(payload), now)
	return err
}

func deleteBusWakeReceiptsForAttemptTx(ctx context.Context, tx *sql.Tx, attemptID string) error {
	attemptID = strings.TrimSpace(attemptID)
	if attemptID == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		DELETE FROM pa_action_receipts
		WHERE action = 'bus_wake' AND param_hash = ?
	`, attemptID)
	return err
}

// GetBusWakeReceipt fetches the persisted wake delivery receipt (including exact consumed subset)
// for crash-recovery AckWake replay.
func (s *Store) GetBusWakeReceipt(ctx context.Context, ticketID string) (BusWakeReceipt, bool, error) {
	ticketID = strings.TrimSpace(ticketID)
	if ticketID == "" {
		return BusWakeReceipt{}, false, nil
	}
	var rec BusWakeReceipt
	var found bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var rErr error
		rec, found, rErr = getBusWakeReceiptTx(ctx, tx, ticketID)
		return rErr
	})
	return rec, found, err
}

// HasBusWakeReceipt reports whether a bus wake ticket was already durably committed to Orbit Store.
func (s *Store) HasBusWakeReceipt(ctx context.Context, ticketID string) (bool, error) {
	_, found, err := s.GetBusWakeReceipt(ctx, ticketID)
	return found, err
}

// FindBusWakeDeliveredMsgIDs checks pa_action_receipts(action='bus_wake') for taskID and
// returns the subset of candidateMsgIDs that were already durably delivered via a wake prompt
// (guarding against transient AckWakeSubset failures causing active turns to double-read them).
func (s *Store) FindBusWakeDeliveredMsgIDs(ctx context.Context, taskID string, candidateMsgIDs []string) (map[string]bool, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" || len(candidateMsgIDs) == 0 {
		return nil, nil
	}
	want := make(map[string]struct{}, len(candidateMsgIDs))
	for _, id := range candidateMsgIDs {
		if id = strings.TrimSpace(id); id != "" {
			want[id] = struct{}{}
		}
	}
	if len(want) == 0 {
		return nil, nil
	}
	delivered := map[string]bool{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT result_json
			FROM pa_action_receipts
			WHERE action = 'bus_wake' AND json_extract(result_json, '$.taskId') = ?
		`, taskID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var raw string
			if err := rows.Scan(&raw); err != nil {
				return err
			}
			var rec BusWakeReceipt
			if json.Unmarshal([]byte(raw), &rec) != nil {
				continue
			}
			for _, mid := range rec.ConsumedMsgIDs {
				if _, ok := want[mid]; ok {
					delivered[mid] = true
				}
			}
		}
		return rows.Err()
	})
	return delivered, err
}

// FindBusInjectedMsgAckModes checks durable attempt.input_injected events (source='bus') for taskID
// and returns the ackMode ("ack" or "suppress_wake") for matching candidateMsgIDs.
func (s *Store) FindBusInjectedMsgAckModes(ctx context.Context, taskID string, candidateMsgIDs []string) (map[string]string, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" || len(candidateMsgIDs) == 0 {
		return nil, nil
	}
	want := make(map[string]struct{}, len(candidateMsgIDs))
	for _, id := range candidateMsgIDs {
		if id = strings.TrimSpace(id); id != "" {
			want[id] = struct{}{}
		}
	}
	if len(want) == 0 {
		return nil, nil
	}
	modes := map[string]string{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT COALESCE(json_extract(payload_json, '$.busMsgId'), ''),
			       COALESCE(json_extract(payload_json, '$.busAckMode'), 'ack')
			FROM events
			WHERE task_id = ? AND kind = ? AND json_extract(payload_json, '$.source') = 'bus'
		`, taskID, string(protocol.EventAttemptInputInjected))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var mid, ackMode string
			if err := rows.Scan(&mid, &ackMode); err != nil {
				return err
			}
			mid = strings.TrimSpace(mid)
			if _, ok := want[mid]; !ok {
				continue
			}
			if ackMode = strings.TrimSpace(ackMode); ackMode == "" {
				ackMode = "ack"
			}
			if prev, exists := modes[mid]; !exists || prev != "ack" {
				modes[mid] = ackMode
			}
		}
		return rows.Err()
	})
	return modes, err
}

// TaskNeedsVerification reports whether taskID's latest non-rollover attempt is currently
// in needs_verification state, allowing bus wakeup loops to Nack without consuming messages.
func (s *Store) TaskNeedsVerification(ctx context.Context, taskID string) (bool, error) {
	var needs bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		_, vErr := checkNeedsVerificationTx(ctx, tx, taskID, false, "")
		if errors.Is(vErr, ErrVerificationRequired) {
			needs = true
			return nil
		}
		return vErr
	})
	return needs, err
}

// GetWorkspacePresence loads the retained global owner presence state (defaults to "online").
func (s *Store) GetWorkspacePresence(ctx context.Context) (protocol.WorkspacePresence, error) {
	out := protocol.WorkspacePresence{
		Status: protocol.WorkspacePresenceOnline,
	}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var statusStr, note string
		var updatedAt int64
		qErr := tx.QueryRowContext(ctx, `
			SELECT status, note, updated_at
			FROM workspace_presence
			WHERE id = 'default'
		`).Scan(&statusStr, &note, &updatedAt)
		if errors.Is(qErr, sql.ErrNoRows) {
			return nil
		}
		if qErr != nil {
			return qErr
		}
		st := protocol.WorkspacePresenceStatus(statusStr)
		if !st.IsValid() {
			st = protocol.WorkspacePresenceOnline
		}
		out = protocol.WorkspacePresence{
			Status:    st,
			Note:      note,
			UpdatedAt: updatedAt,
		}
		return nil
	})
	return out, err
}

// SetWorkspacePresence updates the retained global owner presence state atomically.
func (s *Store) SetWorkspacePresence(ctx context.Context, status protocol.WorkspacePresenceStatus, note string) (protocol.WorkspacePresence, error) {
	out, _, err := s.SetWorkspacePresenceWithEvent(ctx, status, note, protocol.ActorSystem, string(protocol.ActorSystem))
	return out, err
}

// SetWorkspacePresenceWithEvent updates workspace presence and appends EventBusStateChanged
// inside the same SQLite transaction for post-commit broadcast.
func (s *Store) SetWorkspacePresenceWithEvent(ctx context.Context, status protocol.WorkspacePresenceStatus, note string, actorKind protocol.ActorKind, actorID string) (protocol.WorkspacePresence, *protocol.EventRecord, error) {
	status = protocol.WorkspacePresenceStatus(strings.ToLower(strings.TrimSpace(string(status))))
	if !status.IsValid() {
		return protocol.WorkspacePresence{}, nil, fmt.Errorf("%w: invalid workspace presence status %q (expected online|sleeping|away|focus)", ErrInvalidInput, status)
	}
	note = strings.TrimSpace(note)
	if runes := []rune(note); len(runes) > 400 {
		note = string(runes[:400])
	}
	now := time.Now().UnixMilli()
	var out protocol.WorkspacePresence
	var evPtr *protocol.EventRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var prevUpdated int64
		_ = tx.QueryRowContext(ctx, `SELECT updated_at FROM workspace_presence WHERE id = 'default'`).Scan(&prevUpdated)
		if now <= prevUpdated {
			now = prevUpdated + 1
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO workspace_presence (id, status, note, updated_at)
			VALUES ('default', ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				status = excluded.status,
				note = excluded.note,
				updated_at = excluded.updated_at
		`, string(status), note, now); err != nil {
			return err
		}
		out = protocol.WorkspacePresence{
			Status:    status,
			Note:      note,
			UpdatedAt: now,
		}
		if actorKind == "" {
			actorKind = protocol.ActorSystem
		}
		if strings.TrimSpace(actorID) == "" {
			actorID = string(actorKind)
		}
		ev, evErr := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "global",
			ActorKind:  actorKind,
			ActorID:    actorID,
			Kind:       protocol.EventBusStateChanged,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"source": "hub",
				"scope":  "presence",
				"action": "set",
				"status": string(status),
			},
			CreatedAt: now,
		})
		if evErr != nil {
			return evErr
		}
		evPtr = &ev
		return nil
	})
	return out, evPtr, err
}

// TaskBusContext holds authoritative Hop-TTL and trace lineage fields for a task.
type TaskBusContext struct {
	AutoHopCount int
	TraceID      string
}

// GetTaskBusContext returns the current auto_hop_count and trace_id of taskID.
func (s *Store) GetTaskBusContext(ctx context.Context, taskID string) (TaskBusContext, error) {
	var out TaskBusContext
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		qErr := tx.QueryRowContext(ctx, `
			SELECT auto_hop_count, trace_id FROM tasks WHERE task_id = ?
		`, strings.TrimSpace(taskID)).Scan(&out.AutoHopCount, &out.TraceID)
		if errors.Is(qErr, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
		}
		return qErr
	})
	return out, err
}

// RaiseTaskAutoHopCount monotonically raises tasks.auto_hop_count (and sets trace_id if provided)
// when an active turn reads an incoming agent bus message with a higher hop count.
func (s *Store) RaiseTaskAutoHopCount(ctx context.Context, taskID string, hopCount int, traceID string) error {
	taskID = strings.TrimSpace(taskID)
	traceID = strings.TrimSpace(traceID)
	if taskID == "" || hopCount <= 0 {
		return nil
	}
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET auto_hop_count = MAX(auto_hop_count, ?),
			    trace_id = CASE WHEN ? != '' THEN ? ELSE trace_id END
			WHERE task_id = ?
		`, hopCount, traceID, traceID, taskID)
		return err
	})
}

// ClaimTaskBgWakeSlot atomically claims a consecutive background-job wakeup slot for (taskID, jobID)
// up to maxConsecutive without altering cross-session auto_hop_count.
// Replays of an already-recorded jobID are idempotent and return alreadySeen=true.
func (s *Store) ClaimTaskBgWakeSlot(ctx context.Context, taskID, jobID string, maxConsecutive int) (allowWake bool, count int, alreadySeen bool, err error) {
	taskID = strings.TrimSpace(taskID)
	jobID = strings.TrimSpace(jobID)
	if taskID == "" || jobID == "" {
		return false, 0, false, fmt.Errorf("%w: taskID and jobID are required", ErrInvalidInput)
	}
	if maxConsecutive <= 0 {
		maxConsecutive = 8
	}
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var raw string
		qErr := tx.QueryRowContext(ctx, `SELECT COALESCE(bg_wake_jobs_json, '[]') FROM tasks WHERE task_id = ?`, taskID).Scan(&raw)
		if errors.Is(qErr, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
		}
		if qErr != nil {
			return qErr
		}
		var jobs []string
		if strings.TrimSpace(raw) != "" {
			_ = json.Unmarshal([]byte(raw), &jobs)
		}
		for i, existing := range jobs {
			if existing == jobID {
				alreadySeen = true
				count = i + 1
				allowWake = i < maxConsecutive
				return nil
			}
		}
		if len(jobs) < maxConsecutive {
			jobs = append(jobs, jobID)
			encoded, mErr := json.Marshal(jobs)
			if mErr != nil {
				return mErr
			}
			if _, uErr := tx.ExecContext(ctx, `UPDATE tasks SET bg_wake_jobs_json = ? WHERE task_id = ?`, string(encoded), taskID); uErr != nil {
				return uErr
			}
			allowWake = true
			count = len(jobs)
			return nil
		}
		allowWake = false
		count = len(jobs) + 1
		return nil
	})
	return allowWake, count, alreadySeen, err
}

// ReleaseTaskBgWakeSlot removes jobID from tasks.bg_wake_jobs_json when a task consumes its
// background job completion mid-turn via `h8o bg status/logs` before sleeping.
func (s *Store) ReleaseTaskBgWakeSlot(ctx context.Context, taskID, jobID string) error {
	taskID = strings.TrimSpace(taskID)
	jobID = strings.TrimSpace(jobID)
	if taskID == "" || jobID == "" {
		return nil
	}
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var raw string
		qErr := tx.QueryRowContext(ctx, `SELECT COALESCE(bg_wake_jobs_json, '[]') FROM tasks WHERE task_id = ?`, taskID).Scan(&raw)
		if errors.Is(qErr, sql.ErrNoRows) {
			return nil
		}
		if qErr != nil {
			return qErr
		}
		var jobs []string
		if strings.TrimSpace(raw) != "" {
			_ = json.Unmarshal([]byte(raw), &jobs)
		}
		filtered := make([]string, 0, len(jobs))
		removed := false
		for _, existing := range jobs {
			if existing == jobID {
				removed = true
				continue
			}
			filtered = append(filtered, existing)
		}
		if !removed {
			return nil
		}
		encoded, mErr := json.Marshal(filtered)
		if mErr != nil {
			return mErr
		}
		_, uErr := tx.ExecContext(ctx, `UPDATE tasks SET bg_wake_jobs_json = ? WHERE task_id = ?`, string(encoded), taskID)
		return uErr
	})
}

// ListBgAbortTaskIDs checks a Runner's reported activeBgTaskIds against Hub SQLite and returns
// every taskID that is deleted, archived, or cancelled so the Runner can reap orphan bg jobs.
func (s *Store) ListBgAbortTaskIDs(ctx context.Context, taskIDs []string) ([]string, error) {
	seen := make(map[string]struct{}, len(taskIDs))
	unique := make([]string, 0, len(taskIDs))
	for _, id := range taskIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return nil, nil
	}
	var abortIDs []string
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		placeholders := make([]string, len(unique))
		args := make([]any, len(unique))
		for i, id := range unique {
			placeholders[i] = "?"
			args[i] = id
		}
		rows, qErr := tx.QueryContext(ctx, `
			SELECT task_id, state, archived_at
			FROM tasks
			WHERE task_id IN (`+strings.Join(placeholders, ",")+`)
		`, args...)
		if qErr != nil {
			return qErr
		}
		defer rows.Close()

		type taskStatus struct {
			state    protocol.TaskState
			archived bool
		}
		found := make(map[string]taskStatus, len(unique))
		for rows.Next() {
			var tid, st string
			var arch sql.NullInt64
			if err := rows.Scan(&tid, &st, &arch); err != nil {
				return err
			}
			found[tid] = taskStatus{
				state:    protocol.TaskState(st),
				archived: arch.Valid,
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, tid := range unique {
			info, ok := found[tid]
			if !ok || info.archived || info.state == protocol.TaskStateCancelled {
				abortIDs = append(abortIDs, tid)
			}
		}
		return nil
	})
	return abortIDs, err
}

// ListBusFanoutTasks resolves hierarchical bus fanout selectors:
//   - "@all": all unarchived, non-cancelled, non-_pa top-level sessions
//   - "@alls": all unarchived, non-cancelled, non-_pa top-level + child worker sessions
//   - "@proj:<projectId>": active top-level sessions under <projectId>
//   - "@proj:<projectId>:alls": active top-level + child sessions under <projectId>
//   - "@tag:<tag>": active sessions whose tags_json contains <tag> (case-insensitive)
func (s *Store) ListBusFanoutTasks(ctx context.Context, selector, excludeTaskID string) ([]protocol.TaskSummary, error) {
	sel := strings.TrimSpace(selector)
	excludeTaskID = strings.TrimSpace(excludeTaskID)
	var out []protocol.TaskSummary

	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var (
			query string
			args  []any
			tag   string
		)
		switch {
		case sel == "@all":
			query = taskSummarySelectSQL + `
				WHERE t.archived_at IS NULL
				  AND t.state != 'cancelled'
				  AND t.project_id != ?
				  AND (t.parent_task_id IS NULL OR t.parent_task_id = '')
				ORDER BY t.updated_at DESC
			`
			args = []any{protocol.PAProjectID}

		case sel == "@alls":
			query = taskSummarySelectSQL + `
				WHERE t.archived_at IS NULL
				  AND t.state != 'cancelled'
				  AND t.project_id != ?
				ORDER BY t.updated_at DESC
			`
			args = []any{protocol.PAProjectID}

		case strings.HasPrefix(sel, "@proj:"):
			rest := strings.TrimSpace(strings.TrimPrefix(sel, "@proj:"))
			includeChildren := false
			if strings.HasSuffix(rest, ":alls") {
				includeChildren = true
				rest = strings.TrimSpace(strings.TrimSuffix(rest, ":alls"))
			}
			if rest == "" {
				return fmt.Errorf("%w: empty project selector %q", ErrInvalidInput, sel)
			}
			if includeChildren {
				query = taskSummarySelectSQL + `
					WHERE t.archived_at IS NULL
					  AND t.state != 'cancelled'
					  AND t.project_id = ?
					ORDER BY t.updated_at DESC
				`
			} else {
				query = taskSummarySelectSQL + `
					WHERE t.archived_at IS NULL
					  AND t.state != 'cancelled'
					  AND t.project_id = ?
					  AND (t.parent_task_id IS NULL OR t.parent_task_id = '')
					ORDER BY t.updated_at DESC
				`
			}
			args = []any{rest}

		case strings.HasPrefix(sel, "@tag:"):
			tag = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(sel, "@tag:")))
			if tag == "" {
				return fmt.Errorf("%w: empty tag selector %q", ErrInvalidInput, sel)
			}
			query = taskSummarySelectSQL + `
				WHERE t.archived_at IS NULL
				  AND t.state != 'cancelled'
				  AND t.tags_json != '[]'
				ORDER BY t.updated_at DESC
			`

		default:
			return fmt.Errorf("%w: unsupported fanout selector %q", ErrInvalidInput, sel)
		}

		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			ts, err := scanTaskSummary(rows)
			if err != nil {
				return err
			}
			if excludeTaskID != "" && ts.TaskID == excludeTaskID {
				continue
			}
			if tag != "" {
				matched := false
				for _, t := range ts.Tags {
					if strings.ToLower(strings.TrimSpace(t)) == tag {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
			}
			out = append(out, ts)
		}
		return rows.Err()
	})
	if out == nil {
		out = []protocol.TaskSummary{}
	}
	return out, err
}

// RecordTaskBusAlert durably writes an observable EventTaskBlocked event and an open
// blocked inbox card for bus safety alerts (Hop-TTL circuit breaker or dead-letter wake tickets).
func (s *Store) RecordTaskBusAlert(ctx context.Context, taskID, alertKey, title, summary string, payload map[string]any) (protocol.EventRecord, error) {
	var ev protocol.EventRecord
	taskID = strings.TrimSpace(taskID)
	alertKey = strings.TrimSpace(alertKey)
	if taskID == "" {
		return ev, fmt.Errorf("%w: taskID is required", ErrInvalidInput)
	}
	if alertKey == "" {
		alertKey = newID("busalert")
	}
	now := time.Now().UnixMilli()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		if qErr := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); qErr != nil {
			if errors.Is(qErr, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return qErr
		}
		inboxID := "inb:bus:" + alertKey
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO inbox_items (
				inbox_id, project_id, task_id, category, ref_id, title, summary, priority, state, created_at, updated_at
			) VALUES (?, ?, ?, 'task_blocked', ?, ?, ?, 1, 'open', ?, ?)
			ON CONFLICT(inbox_id) DO UPDATE SET
				title = excluded.title,
				summary = excluded.summary,
				priority = excluded.priority,
				state = 'open',
				resolved_at = NULL,
				updated_at = excluded.updated_at
		`, inboxID, projectID, taskID, alertKey, title, summary, now, now); err != nil {
			return err
		}

		evPayload := cloneMap(payload)
		evPayload["title"] = title
		evPayload["summary"] = summary
		evPayload["alertKey"] = alertKey
		evPayload["inboxId"] = inboxID
		rec, inserted, err := insertEventIdempotentTx(ctx, tx, eventInsert{
			EventID:    "evt_busalert_" + alertKey,
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    "bus-bridge",
			Kind:       protocol.EventTaskBlocked,
			Visibility: protocol.VisibilityInbox,
			Payload:    evPayload,
			CreatedAt:  now,
		})
		if err != nil {
			return err
		}
		if inserted {
			alertSum := title
			if s := compactOneLineSummary(summary, 200); s != "" {
				alertSum = title + ": " + s
			}
			if err := touchHumanParticipatedEventTx(ctx, tx, taskID, rec.Seq, alertSum); err != nil {
				return err
			}
		}
		ev = rec
		return nil
	})
	return ev, err
}
