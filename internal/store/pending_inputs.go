package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"strings"
	"time"
)

func scanPendingInput(scanner interface{ Scan(...any) error }) (protocol.PendingInput, error) {
	var pi protocol.PendingInput
	var kind, source, payloadJSON, state string
	var dispAtt sql.NullString
	if err := scanner.Scan(
		&pi.InputID, &pi.TaskID, &pi.ProjectID, &kind, &source,
		&pi.Body, &payloadJSON, &pi.Position, &state,
		&pi.CreatedAt, &pi.UpdatedAt, &dispAtt,
	); err != nil {
		return pi, err
	}
	pi.Kind = protocol.PendingInputKind(kind)
	pi.Source = protocol.PendingInputSource(source)
	pi.State = protocol.PendingInputState(state)
	if dispAtt.Valid {
		pi.DispatchedAttemptID = dispAtt.String
	}
	pi.Payload = map[string]any{}
	if payloadJSON != "" {
		_ = json.Unmarshal([]byte(payloadJSON), &pi.Payload)
	}
	// S8: Backfill empty legacy body from payload.prompt if present.
	if strings.TrimSpace(pi.Body) == "" {
		if prompt, ok := pi.Payload["prompt"].(string); ok && strings.TrimSpace(prompt) != "" {
			pi.Body = strings.TrimSpace(prompt)
		}
	}
	return pi, nil
}

func scanPendingInputWithRoute(scanner interface{ Scan(...any) error }) (protocol.PendingInput, sql.NullString, error) {
	var pi protocol.PendingInput
	var kind, source, payloadJSON, state string
	var routeJSON, dispAtt sql.NullString
	if err := scanner.Scan(
		&pi.InputID, &pi.TaskID, &pi.ProjectID, &kind, &source,
		&pi.Body, &payloadJSON, &routeJSON, &pi.Position, &state,
		&pi.CreatedAt, &pi.UpdatedAt, &dispAtt,
	); err != nil {
		return pi, routeJSON, err
	}
	pi.Kind = protocol.PendingInputKind(kind)
	pi.Source = protocol.PendingInputSource(source)
	pi.State = protocol.PendingInputState(state)
	if dispAtt.Valid {
		pi.DispatchedAttemptID = dispAtt.String
	}
	pi.Payload = map[string]any{}
	if payloadJSON != "" {
		_ = json.Unmarshal([]byte(payloadJSON), &pi.Payload)
	}
	if strings.TrimSpace(pi.Body) == "" {
		if prompt, ok := pi.Payload["prompt"].(string); ok && strings.TrimSpace(prompt) != "" {
			pi.Body = strings.TrimSpace(prompt)
		}
	}
	return pi, routeJSON, nil
}

// ListTasksPendingQueueDrain returns idle tasks with durable pending_queue_drain=1 so Hub startup
// and maintenance loops recover queued/steered consumption across crashes (B9).
func (s *Store) ListTasksPendingQueueDrain(ctx context.Context) ([]SteerConsumeNotice, error) {
	var out []SteerConsumeNotice
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT task_id, COALESCE(pending_steer_input_id, '')
			FROM tasks
			WHERE pending_queue_drain = 1 AND active_attempt_id IS NULL AND archived_at IS NULL
			ORDER BY updated_at ASC
		`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n SteerConsumeNotice
			if err := rows.Scan(&n.TaskID, &n.SteerInputID); err != nil {
				return err
			}
			out = append(out, n)
		}
		return rows.Err()
	})
	return out, err
}

func lookupAnnotationDeliveryIDsTx(ctx context.Context, tx *sql.Tx, taskID string, annotationIDs []string) ([]string, error) {
	if len(annotationIDs) == 0 {
		return nil, nil
	}
	placeholders := make([]string, len(annotationIDs))
	args := make([]any, 0, len(annotationIDs)+1)
	args = append(args, taskID)
	for i, id := range annotationIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
		SELECT DISTINCT delivery_id FROM annotations
		WHERE task_id = ? AND annotation_id IN (%s)
	`, strings.Join(placeholders, ",")), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		if id != "" {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// GetPendingInput returns one pending input row for taskID by inputID regardless of state
// (queued, dispatched, deleted, cancelled) so CLI/UI callers can inspect exact dispatchedAttemptId.
func (s *Store) GetPendingInput(ctx context.Context, taskID, inputID string) (protocol.PendingInput, error) {
	var out protocol.PendingInput
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `
			SELECT input_id, task_id, project_id, kind, source, body, payload_json, position, state, created_at, updated_at, dispatched_attempt_id
			FROM task_pending_inputs
			WHERE task_id = ? AND input_id = ?
		`, taskID, inputID)
		pi, err := scanPendingInput(row)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: pending input %s on task %s", ErrNotFound, inputID, taskID)
		}
		if err != nil {
			return err
		}
		out = pi
		return nil
	})
	return out, err
}

// ListPendingInputs returns all queued pending inputs for taskID in consumption order.
func (s *Store) ListPendingInputs(ctx context.Context, taskID string) ([]protocol.PendingInput, error) {
	out := []protocol.PendingInput{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var exists string
		if err := tx.QueryRowContext(ctx, `SELECT task_id FROM tasks WHERE task_id = ?`, taskID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT input_id, task_id, project_id, kind, source, body, payload_json, position, state, created_at, updated_at, dispatched_attempt_id
			FROM task_pending_inputs
			WHERE task_id = ? AND state = 'queued'
			ORDER BY position ASC, created_at ASC
		`, taskID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			pi, err := scanPendingInput(rows)
			if err != nil {
				return err
			}
			out = append(out, pi)
		}
		return rows.Err()
	})
	return out, err
}

// PendingInputRoute stores server-resolved, server-validated execution routing metadata
// in task_pending_inputs.route_json, strictly isolated from user-editable payload_json (NEW-1).
type PendingInputRoute struct {
	MachineID              string                        `json:"machineId,omitempty"`
	Adapter                protocol.Adapter              `json:"adapter,omitempty"`
	PartID                 string                        `json:"partId,omitempty"`
	LocationID             string                        `json:"locationId,omitempty"`
	Isolation              protocol.LocationIsolation    `json:"isolation,omitempty"`
	RouteExplicit          bool                          `json:"routeExplicit,omitempty"`
	DesiredConfig          map[string]string             `json:"desiredConfig"`
	ExplicitFullPermission bool                          `json:"explicitFullPermission,omitempty"`
	RequiredResources      []string                      `json:"requiredResources,omitempty"`
	WorktreePath           string                        `json:"worktreePath,omitempty"`
	BaseSHA                string                        `json:"baseSha,omitempty"`
	InputDeliveryID        string                        `json:"inputDeliveryId,omitempty"`
	PinnedInputDelivery    bool                          `json:"pinnedInputDelivery,omitempty"`
	AnchorCapability       string                        `json:"anchorCapability,omitempty"`
	Anchor                 *protocol.ProjectAnchorConfig `json:"anchor,omitempty"`
	ForceNewSession        bool                          `json:"forceNewSession,omitempty"`
	PreserveWorktree       bool                          `json:"preserveWorktree,omitempty"`
	RolloverFallbackHeader string                        `json:"rolloverFallbackHeader,omitempty"`
	DisableBusMirror       bool                          `json:"disableBusMirror,omitempty"`
	TriggerKind            protocol.TriggerKind          `json:"triggerKind,omitempty"`
	ActorKind              protocol.ActorKind            `json:"actorKind,omitempty"`
	ActorID                string                        `json:"actorId,omitempty"`
	InputProvenance        protocol.InputProvenanceKind  `json:"inputProvenance,omitempty"`
}

var reservedQueuePayloadKeys = map[string]bool{
	"machineId":              true,
	"adapter":                true,
	"partId":                 true,
	"locationId":             true,
	"isolation":              true,
	"routeExplicit":          true,
	"desiredConfig":          true,
	"explicitFullPermission": true,
	"requiredResources":      true,
	"worktreePath":           true,
	"baseSha":                true,
	"inputDeliveryId":        true,
	"pinnedInputDelivery":    true,
	"anchorCapability":       true,
	"anchor":                 true,
	"forceNewSession":        true,
	"preserveWorktree":       true,
	"rolloverFallbackHeader": true,
	"actorKind":              true,
	"actorId":                true,
	"initiatorActorKind":     true,
	"initiatorActorId":          true,
	"initiatorSource":           true,
	"steeringInFlightAttemptId": true,
}

func isPendingInputSteeringInFlightTx(ctx context.Context, tx *sql.Tx, taskID string, payload map[string]any) (bool, error) {
	inFlightAttID := strings.TrimSpace(stringField(payload, "steeringInFlightAttemptId"))
	if inFlightAttID == "" {
		return false, nil
	}
	var activeAttID string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(active_attempt_id, '') FROM tasks WHERE task_id = ?`, taskID).Scan(&activeAttID); err != nil {
		return false, err
	}
	return activeAttID != "" && activeAttID == inFlightAttID, nil
}

// SetPendingInputSteeringInFlight records or clears the active attempt ID currently delivering
// inputID via native _session/steering so Hub blocks conflicting edits/withdrawals while in-flight.
func (s *Store) SetPendingInputSteeringInFlight(ctx context.Context, taskID, inputID, attemptID string) error {
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `
			SELECT input_id, task_id, project_id, kind, source, body, payload_json, position, state, created_at, updated_at, dispatched_attempt_id
			FROM task_pending_inputs WHERE input_id = ? AND task_id = ?
		`, inputID, taskID)
		cur, err := scanPendingInput(row)
		if err != nil || cur.State != protocol.PendingInputQueued {
			return nil
		}
		if cur.Payload == nil {
			cur.Payload = map[string]any{}
		}
		attemptID = strings.TrimSpace(attemptID)
		if attemptID == "" {
			delete(cur.Payload, "steeringInFlightAttemptId")
		} else {
			cur.Payload["steeringInFlightAttemptId"] = attemptID
		}
		payloadBytes, err := json.Marshal(cur.Payload)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE task_pending_inputs SET payload_json = ?, updated_at = ?
			WHERE input_id = ? AND task_id = ? AND state = 'queued'
		`, string(payloadBytes), time.Now().UnixMilli(), inputID, taskID)
		return err
	})
}

func sanitizeUserPendingPayload(in map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range in {
		if reservedQueuePayloadKeys[k] {
			continue
		}
		out[k] = v
	}
	return out
}

func marshalPendingInputRoute(r *PendingInputRoute) (any, error) {
	if r == nil {
		return nil, nil
	}
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

func parsePendingInputRoute(raw sql.NullString) *PendingInputRoute {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil
	}
	var r PendingInputRoute
	if err := json.Unmarshal([]byte(raw.String), &r); err != nil {
		return nil
	}
	return &r
}

// EnqueuePendingInput appends a follow-up or annotation batch to task_pending_inputs.
// Public callers cannot inject server-only routing overrides via payload (NEW-1).
func (s *Store) EnqueuePendingInput(
	ctx context.Context,
	taskID string,
	kind protocol.PendingInputKind,
	source protocol.PendingInputSource,
	body string,
	payload map[string]any,
	actorID string,
) (protocol.PendingInput, *protocol.EventRecord, error) {
	return s.EnqueuePendingInputWithActor(ctx, taskID, kind, source, body, payload, protocol.ActorHuman, actorID)
}

// EnqueuePendingInputWithActor enforces Hub-authenticated actorKind so non-human callers
// (PA, agent, runner, system, schedule) can NEVER stamp human_direct/trusted=true or
// promote a worker task to interactive, even if source is omitted or spoofed.
func (s *Store) EnqueuePendingInputWithActor(
	ctx context.Context,
	taskID string,
	kind protocol.PendingInputKind,
	source protocol.PendingInputSource,
	body string,
	payload map[string]any,
	actorKind protocol.ActorKind,
	actorID string,
) (protocol.PendingInput, *protocol.EventRecord, error) {
	var out protocol.PendingInput
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()
	if kind == "" {
		kind = protocol.PendingInputFollowup
	}
	if !kind.IsValid() {
		return out, nil, fmt.Errorf("%w: invalid pending input kind %q", ErrInvalidInput, kind)
	}
	if actorKind == "" {
		actorKind = protocol.ActorHuman
	}
	// Authenticated non-human actor takes precedence over omitted or spoofed human source.
	if actorKind != protocol.ActorHuman {
		switch actorKind {
		case protocol.ActorPA:
			if source == "" || source == protocol.PendingSourceHuman || source == protocol.PendingSourceDiffDrawer || source == protocol.PendingSourceRyugi {
				source = protocol.PendingSourcePA
			}
		case protocol.ActorAgent:
			if source == "" || source == protocol.PendingSourceHuman || source == protocol.PendingSourceDiffDrawer || source == protocol.PendingSourceRyugi {
				source = protocol.PendingSourceAgent
			}
		default:
			if source == "" || source == protocol.PendingSourceHuman || source == protocol.PendingSourceDiffDrawer || source == protocol.PendingSourceRyugi {
				source = protocol.PendingSourceSystem
			}
		}
	}
	if source == "" {
		source = protocol.PendingSourceHuman
	}
	if !source.IsValid() {
		return out, nil, fmt.Errorf("%w: invalid pending input source %q", ErrInvalidInput, source)
	}
	payload = sanitizeUserPendingPayload(payload)
	delete(payload, "attachments")
	if actorID == "" {
		actorID = string(actorKind)
	}

	enqActorKind := actorKind
	enqProv := protocol.InputProvenanceHumanDirect
	if actorKind != protocol.ActorHuman {
		switch actorKind {
		case protocol.ActorPA:
			enqProv = protocol.InputProvenancePADispatch
		case protocol.ActorAgent:
			enqProv = protocol.InputProvenanceAgentDelegation
		default:
			enqProv = InferInputProvenance(actorKind, actorID, protocol.TriggerFollowup, payload, false, false, false, false)
			if enqProv.IsTrustedHuman() {
				enqProv = protocol.InputProvenanceSystem
			}
		}
	} else {
		switch source {
		case protocol.PendingSourcePA:
			enqActorKind = protocol.ActorPA
			enqProv = protocol.InputProvenancePADispatch
		case protocol.PendingSourceAgent:
			enqActorKind = protocol.ActorAgent
			enqProv = protocol.InputProvenanceAgentDelegation
		case protocol.PendingSourceSystem:
			enqActorKind = protocol.ActorSystem
			enqProv = protocol.InputProvenanceSystem
		case protocol.PendingSourceDiffDrawer, protocol.PendingSourceRyugi:
			enqActorKind = protocol.ActorHuman
			enqProv = protocol.InputProvenanceHumanAnnotation
		}
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		var archivedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT project_id, archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID, &archivedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, taskID)
		}

		var nextPos int
		if err := reserveQueuePositionTx(ctx, tx, taskID, IsDirectHumanFollowup(enqActorKind, source, payload), &nextPos); err != nil {
			return err
		}

		if _, ok := payload["prompt"]; !ok && body != "" {
			payload["prompt"] = body
		}
		payloadBytes, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		routeVal, err := marshalPendingInputRoute(&PendingInputRoute{
			ActorKind:       enqActorKind,
			ActorID:         actorID,
			InputProvenance: enqProv,
		})
		if err != nil {
			return err
		}

		inputID := newID("inp")
		_, err = tx.ExecContext(ctx, `
			INSERT INTO task_pending_inputs (
				input_id, task_id, project_id, kind, source, body, payload_json, route_json, position, state, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', ?, ?)
		`, inputID, taskID, projectID, string(kind), string(source), body, string(payloadBytes), routeVal, nextPos, now, now)
		if err != nil {
			return fmt.Errorf("insert pending input: %w", err)
		}
		if enqActorKind == protocol.ActorHuman && enqProv.IsTrustedHuman() && source == protocol.PendingSourceHuman {
			if err := upsertHumanParticipatedTaskTx(ctx, tx, taskID, now); err != nil {
				return err
			}
		}
		enqBody := body
		if rawPrompt, ok := payload["prompt"].(string); ok && strings.TrimSpace(rawPrompt) != "" {
			enqBody = rawPrompt
		}
		if strings.TrimSpace(enqBody) != "" {
			rec, rErr := recordContextInputTx(ctx, tx, recordContextInputTxParams{
				InputID:    inputID,
				TaskID:     taskID,
				ActorKind:  enqActorKind,
				ActorID:    actorID,
				Provenance: enqProv,
				RawBody:    enqBody,
				CreatedAt:  now,
			})
			if rErr != nil {
				return rErr
			}
			if enqActorKind == protocol.ActorHuman && enqProv.IsTrustedHuman() && rec.HasVerifiedHuman {
				if _, pErr := promoteWorkerToInteractiveTx(ctx, tx, taskID, rec.InputID, now); pErr != nil {
					return pErr
				}
			}
		}

		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  enqActorKind,
			ActorID:    actorID,
			Kind:       protocol.EventQueueUpdated,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"action":  "enqueued",
				"inputId": inputID,
				"kind":    kind,
				"source":  source,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		if enqActorKind == protocol.ActorHuman && enqProv.IsTrustedHuman() && source == protocol.PendingSourceHuman {
			if err := advanceHumanAckSeqTx(ctx, tx, taskID, ev.Seq); err != nil {
				return err
			}
		}
		emitted = &ev

		out = protocol.PendingInput{
			InputID:   inputID,
			TaskID:    taskID,
			ProjectID: projectID,
			Kind:      kind,
			Source:    source,
			Body:      body,
			Payload:   payload,
			Position:  nextPos,
			State:     protocol.PendingInputQueued,
			CreatedAt: now,
			UpdatedAt: now,
		}
		return nil
	})
	return out, emitted, err
}

// UpdatePendingInput edits the body/payload of a still-queued pending input as a human caller.
func (s *Store) UpdatePendingInput(ctx context.Context, taskID, inputID, body string, payload map[string]any, actorID string) (protocol.PendingInput, *protocol.EventRecord, error) {
	return s.UpdatePendingInputWithActor(ctx, taskID, inputID, body, payload, protocol.ActorHuman, actorID)
}

// UpdatePendingInputWithActor edits the body/payload of a still-queued pending input while enforcing
// the Hub-authenticated actorKind so non-human callers never promote worker -> interactive.
func (s *Store) UpdatePendingInputWithActor(ctx context.Context, taskID, inputID, body string, payload map[string]any, actorKind protocol.ActorKind, actorID string) (protocol.PendingInput, *protocol.EventRecord, error) {
	var out protocol.PendingInput
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()
	if actorKind == "" {
		actorKind = protocol.ActorHuman
	}
	if actorID == "" {
		actorID = string(actorKind)
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `
			SELECT input_id, task_id, project_id, kind, source, body, payload_json, route_json, position, state, created_at, updated_at, dispatched_attempt_id
			FROM task_pending_inputs WHERE input_id = ? AND task_id = ?
		`, inputID, taskID)
		cur, routeRaw, err := scanPendingInputWithRoute(row)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: pending input %s", ErrNotFound, inputID)
		}
		if err != nil {
			return err
		}
		if cur.State != protocol.PendingInputQueued {
			return fmt.Errorf("%w: pending input %s is already %s", ErrConflict, inputID, cur.State)
		}
		if inFlight, fErr := isPendingInputSteeringInFlightTx(ctx, tx, cur.TaskID, cur.Payload); fErr != nil {
			return fErr
		} else if inFlight {
			return fmt.Errorf("%w: pending input %s is currently being injected into the active turn", ErrConflict, inputID)
		}

		origBody := cur.Body
		origPrompt := stringField(cur.Payload, "prompt")

		merged := cur.Payload
		if merged == nil {
			merged = map[string]any{}
		}
		existingAttachments, hasExistingAttachments := cur.Payload["attachments"]
		// NEW-1: Reject/strip server-only routing keys from user-editable payload updates.
		for k, v := range sanitizeUserPendingPayload(payload) {
			merged[k] = v
		}
		if hasExistingAttachments {
			merged["attachments"] = existingAttachments
		} else {
			delete(merged, "attachments")
		}
		textChanged := false
		if body != "" {
			cur.Body = body
			merged["prompt"] = body
			textChanged = true
		} else if pStr, ok := merged["prompt"].(string); ok {
			trimmedPrompt := strings.TrimSpace(pStr)
			if trimmedPrompt != "" && (trimmedPrompt != origPrompt || trimmedPrompt != origBody) {
				cur.Body = trimmedPrompt
				merged["prompt"] = trimmedPrompt
				textChanged = true
			}
		}
		payloadBytes, err := json.Marshal(merged)
		if err != nil {
			return err
		}

		// If a non-human editor modifies a queued input's text, downgrade source & stored route_json
		// so ConsumeNextPendingInput and task_context_inputs never retain human_direct / trusted=true!
		var routeVal any
		if routeRaw.Valid && strings.TrimSpace(routeRaw.String) != "" {
			routeVal = routeRaw.String
		}
		if textChanged && actorKind != protocol.ActorHuman {
			if actorKind == protocol.ActorPA {
				cur.Source = protocol.PendingSourcePA
			} else {
				cur.Source = protocol.PendingSourceSystem
			}
			rt := parsePendingInputRoute(routeRaw)
			if rt == nil {
				rt = &PendingInputRoute{}
			}
			rt.ActorKind = actorKind
			rt.ActorID = actorID
			rt.InputProvenance = inferQueueEditorProvenance(actorKind, actorID)
			if rv, mErr := marshalPendingInputRoute(rt); mErr == nil {
				routeVal = rv
			}
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE task_pending_inputs SET source = ?, body = ?, payload_json = ?, route_json = ?, updated_at = ?
			WHERE input_id = ?
		`, string(cur.Source), cur.Body, string(payloadBytes), routeVal, now, inputID); err != nil {
			return err
		}
		if textChanged {
			if err := updatePendingContextInputTx(ctx, tx, taskID, inputID, cur.Body, actorKind, actorID); err != nil {
				return err
			}
		}
		if actorKind == protocol.ActorHuman {
			if err := upsertHumanParticipatedTaskTx(ctx, tx, taskID, now); err != nil {
				return err
			}
			if _, err := promoteWorkerToInteractiveTx(ctx, tx, taskID, inputID, now); err != nil {
				return err
			}
		}

		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  cur.ProjectID,
			TaskID:     taskID,
			ActorKind:  actorKind,
			ActorID:    actorID,
			Kind:       protocol.EventQueueUpdated,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"action":  "updated",
				"inputId": inputID,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		if actorKind == protocol.ActorHuman {
			if err := advanceHumanAckSeqTx(ctx, tx, taskID, ev.Seq); err != nil {
				return err
			}
		}
		emitted = &ev

		cur.Payload = merged
		cur.UpdatedAt = now
		out = cur
		return nil
	})
	return out, emitted, err
}

// DeletePendingInput cancels a queued pending input and releases any queued annotations back to open.
func (s *Store) DeletePendingInput(ctx context.Context, taskID, inputID, actorID string) (*protocol.EventRecord, error) {
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()
	if actorID == "" {
		actorID = "human"
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, `
			SELECT input_id, task_id, project_id, kind, source, body, payload_json, position, state, created_at, updated_at, dispatched_attempt_id
			FROM task_pending_inputs WHERE input_id = ? AND task_id = ?
		`, inputID, taskID)
		cur, err := scanPendingInput(row)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: pending input %s", ErrNotFound, inputID)
		}
		if err != nil {
			return err
		}
		if cur.State != protocol.PendingInputQueued {
			return fmt.Errorf("%w: pending input %s is already %s", ErrConflict, inputID, cur.State)
		}
		if inFlight, fErr := isPendingInputSteeringInFlightTx(ctx, tx, cur.TaskID, cur.Payload); fErr != nil {
			return fErr
		} else if inFlight {
			return fmt.Errorf("%w: pending input %s is currently being injected into the active turn", ErrConflict, inputID)
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE task_pending_inputs SET state = 'cancelled', updated_at = ?
			WHERE input_id = ?
		`, now, inputID); err != nil {
			return err
		}
		if err := decrementPromptAttachmentBlobRefsTx(ctx, tx, cur.Payload); err != nil {
			return err
		}
		if err := deletePendingContextInputTx(ctx, tx, taskID, inputID); err != nil {
			return err
		}
		if err := settleReviewGateOnWithdrawnInputTx(ctx, tx, taskID, inputID, now); err != nil {
			return err
		}

		// If this queued item held open->queued annotations, release them back to open
		var affectedDeliveryIDs []string
		if cur.Kind == protocol.PendingInputAnnotationBatch {
			if annIDs := extractStringSlice(cur.Payload, "annotationIds"); len(annIDs) > 0 {
				affectedDeliveryIDs, _ = lookupAnnotationDeliveryIDsTx(ctx, tx, taskID, annIDs)
				placeholders := make([]string, len(annIDs))
				args := make([]any, 0, len(annIDs)+1)
				args = append(args, taskID)
				for i, id := range annIDs {
					placeholders[i] = "?"
					args = append(args, id)
				}
				_, err := tx.ExecContext(ctx, fmt.Sprintf(`
					UPDATE annotations SET status = 'open', triggered_attempt_id = NULL
					WHERE task_id = ? AND status = 'queued' AND triggered_attempt_id IS NULL
					  AND annotation_id IN (%s)
				`, strings.Join(placeholders, ",")), args...)
				if err != nil {
					return err
				}
			}
		}

		evPayload := map[string]any{
			"action":  "cancelled",
			"inputId": inputID,
		}
		if len(affectedDeliveryIDs) > 0 {
			evPayload["deliveryIds"] = affectedDeliveryIDs
		}
		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  cur.ProjectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventQueueUpdated,
			Visibility: protocol.VisibilityTimeline,
			Payload:    evPayload,
			CreatedAt:  now,
		})
		if err != nil {
			return err
		}
		emitted = &ev
		return nil
	})
	return emitted, err
}

// ReorderPendingInputs updates positions of queued inputs inside a single transaction.
func (s *Store) ReorderPendingInputs(ctx context.Context, taskID string, orderedIDs []string, actorID string) ([]protocol.PendingInput, *protocol.EventRecord, error) {
	var out []protocol.PendingInput
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()
	if actorID == "" {
		actorID = "human"
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		var archivedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT project_id, archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID, &archivedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, taskID)
		}

		// Load current queued IDs
		rows, err := tx.QueryContext(ctx, `
			SELECT input_id, payload_json FROM task_pending_inputs
			WHERE task_id = ? AND state = 'queued'
			ORDER BY position ASC, created_at ASC
		`, taskID)
		if err != nil {
			return err
		}
		existing := map[string]bool{}
		existingOrder := []string{}
		inFlightFound := false
		for rows.Next() {
			var id, pJSON string
			if err := rows.Scan(&id, &pJSON); err != nil {
				rows.Close()
				return err
			}
			existing[id] = true
			existingOrder = append(existingOrder, id)
			var pMap map[string]any
			if pJSON != "" && json.Unmarshal([]byte(pJSON), &pMap) == nil {
				if strings.TrimSpace(stringField(pMap, "steeringInFlightAttemptId")) != "" {
					inFlightFound = true
				}
			}
		}
		rows.Close()
		if inFlightFound {
			var activeAttID string
			if err := tx.QueryRowContext(ctx, `SELECT COALESCE(active_attempt_id, '') FROM tasks WHERE task_id = ?`, taskID).Scan(&activeAttID); err != nil {
				return err
			}
			if activeAttID != "" {
				var count int
				if err := tx.QueryRowContext(ctx, `
					SELECT COUNT(*) FROM task_pending_inputs
					WHERE task_id = ? AND state = 'queued' AND json_extract(payload_json, '$.steeringInFlightAttemptId') = ?
				`, taskID, activeAttID).Scan(&count); err != nil {
					return err
				}
				if count > 0 {
					return fmt.Errorf("%w: cannot reorder while a queued input is actively being injected", ErrConflict)
				}
			}
		}

		finalOrder := make([]string, 0, len(existingOrder))
		seen := map[string]bool{}
		for _, id := range orderedIDs {
			if !existing[id] {
				return fmt.Errorf("%w: input %s is not queued on task %s", ErrInvalidInput, id, taskID)
			}
			if !seen[id] {
				seen[id] = true
				finalOrder = append(finalOrder, id)
			}
		}
		for _, id := range existingOrder {
			if !seen[id] {
				finalOrder = append(finalOrder, id)
			}
		}

		for idx, id := range finalOrder {
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_pending_inputs SET position = ?, updated_at = ? WHERE input_id = ?
			`, idx+1, now, id); err != nil {
				return err
			}
		}

		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventQueueUpdated,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"action":   "reordered",
				"inputIds": finalOrder,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		emitted = &ev

		qRows, err := tx.QueryContext(ctx, `
			SELECT input_id, task_id, project_id, kind, source, body, payload_json, position, state, created_at, updated_at, dispatched_attempt_id
			FROM task_pending_inputs
			WHERE task_id = ? AND state = 'queued'
			ORDER BY position ASC, created_at ASC
		`, taskID)
		if err != nil {
			return err
		}
		defer qRows.Close()
		out = []protocol.PendingInput{}
		for qRows.Next() {
			pi, err := scanPendingInput(qRows)
			if err != nil {
				return err
			}
			out = append(out, pi)
		}
		return qRows.Err()
	})
	return out, emitted, err
}

func dedupeStrings(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func isHumanProtectedPendingInput(pi protocol.PendingInput, rt *PendingInputRoute) bool {
	switch pi.Source {
	case protocol.PendingSourceHuman, protocol.PendingSourceDiffDrawer, protocol.PendingSourceRyugi:
		return true
	}
	if rt != nil && rt.ActorKind == protocol.ActorHuman {
		return true
	}
	return false
}

// ListDelegatePendingInputs returns queued pending inputs on targetTaskID visible to caller
// under strict parent/sibling delegate scope:
//   - Parent on direct child: all queued inputs.
//   - Sibling on peer child: only queued inputs originally enqueued by caller (delegatedFromTaskId == callerTaskID).
func (s *Store) ListDelegatePendingInputs(ctx context.Context, guard *RunnerParentControlGuard, targetTaskID string) ([]protocol.PendingInput, error) {
	if guard == nil {
		return nil, fmt.Errorf("%w: runner guard is required", ErrForbidden)
	}
	targetTaskID = strings.TrimSpace(targetTaskID)
	out := []protocol.PendingInput{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		if err := verifyRunnerParentControlTx(ctx, tx, guard); err != nil {
			return err
		}
		isParent, err := isDirectChildTaskTx(ctx, tx, guard.ParentTaskID, targetTaskID)
		if err != nil {
			return err
		}
		isSibling := false
		if !isParent {
			isSibling, err = isSiblingTaskTx(ctx, tx, guard.ParentTaskID, targetTaskID)
			if err != nil {
				return err
			}
		}
		if !isParent && !isSibling {
			return fmt.Errorf("%w: task %s is neither a direct child nor a sibling of %s", ErrForbidden, targetTaskID, guard.ParentTaskID)
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT input_id, task_id, project_id, kind, source, body, payload_json, position, state, created_at, updated_at, dispatched_attempt_id
			FROM task_pending_inputs
			WHERE task_id = ? AND state = 'queued'
			ORDER BY position ASC, created_at ASC
		`, targetTaskID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			pi, err := scanPendingInput(rows)
			if err != nil {
				return err
			}
			if isSibling && stringField(pi.Payload, "delegatedFromTaskId") != strings.TrimSpace(guard.ParentTaskID) {
				continue
			}
			out = append(out, pi)
		}
		return rows.Err()
	})
	return out, err
}

// WithdrawDelegatePendingInput atomically cancels a queued pending input on targetTaskID
// subject to strict parent/sibling authorization and human-input protection.
func (s *Store) WithdrawDelegatePendingInput(ctx context.Context, guard *RunnerParentControlGuard, targetTaskID, inputID, actorID string) (*protocol.EventRecord, error) {
	if guard == nil {
		return nil, fmt.Errorf("%w: runner guard is required", ErrForbidden)
	}
	targetTaskID = strings.TrimSpace(targetTaskID)
	inputID = strings.TrimSpace(inputID)
	if targetTaskID == "" || inputID == "" {
		return nil, fmt.Errorf("%w: childTaskId and inputId are required", ErrInvalidInput)
	}
	if strings.TrimSpace(actorID) == "" {
		actorID = "agent"
	}
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if err := verifyRunnerParentControlTx(ctx, tx, guard); err != nil {
			return err
		}
		isParent, err := isDirectChildTaskTx(ctx, tx, guard.ParentTaskID, targetTaskID)
		if err != nil {
			return err
		}
		isSibling := false
		if !isParent {
			isSibling, err = isSiblingTaskTx(ctx, tx, guard.ParentTaskID, targetTaskID)
			if err != nil {
				return err
			}
		}
		if !isParent && !isSibling {
			return fmt.Errorf("%w: task %s is neither a direct child nor a sibling of %s", ErrForbidden, targetTaskID, guard.ParentTaskID)
		}

		row := tx.QueryRowContext(ctx, `
			SELECT input_id, task_id, project_id, kind, source, body, payload_json, route_json, position, state, created_at, updated_at, dispatched_attempt_id
			FROM task_pending_inputs
			WHERE input_id = ? AND task_id = ?
		`, inputID, targetTaskID)
		cur, routeRaw, err := scanPendingInputWithRoute(row)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: pending input %s", ErrNotFound, inputID)
		}
		if err != nil {
			return err
		}
		rt := parsePendingInputRoute(routeRaw)
		if isHumanProtectedPendingInput(cur, rt) {
			return fmt.Errorf("%w: agents cannot withdraw human-queued input %s", ErrForbidden, inputID)
		}
		if isSibling && stringField(cur.Payload, "delegatedFromTaskId") != strings.TrimSpace(guard.ParentTaskID) {
			return fmt.Errorf("%w: sibling session %s can only withdraw inputs it queued itself", ErrForbidden, guard.ParentTaskID)
		}
		if cur.State != protocol.PendingInputQueued {
			return fmt.Errorf("%w: pending input %s is already %s", ErrConflict, inputID, cur.State)
		}
		if inFlight, fErr := isPendingInputSteeringInFlightTx(ctx, tx, cur.TaskID, cur.Payload); fErr != nil {
			return fErr
		} else if inFlight {
			return fmt.Errorf("%w: pending input %s is currently being injected into the active turn", ErrConflict, inputID)
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE task_pending_inputs SET state = 'cancelled', updated_at = ?
			WHERE input_id = ?
		`, now, inputID); err != nil {
			return err
		}
		if err := decrementPromptAttachmentBlobRefsTx(ctx, tx, cur.Payload); err != nil {
			return err
		}
		if err := deletePendingContextInputTx(ctx, tx, targetTaskID, inputID); err != nil {
			return err
		}
		if err := settleReviewGateOnWithdrawnInputTx(ctx, tx, targetTaskID, inputID, now); err != nil {
			return err
		}

		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + targetTaskID,
			ProjectID:  cur.ProjectID,
			TaskID:     targetTaskID,
			ActorKind:  protocol.ActorAgent,
			ActorID:    actorID,
			Kind:       protocol.EventQueueUpdated,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"action":              "cancelled",
				"inputId":             inputID,
				"delegatedFromTaskId": strings.TrimSpace(guard.ParentTaskID),
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		emitted = &ev
		return nil
	})
	return emitted, err
}

func settleReviewGateOnWithdrawnInputTx(ctx context.Context, tx *sql.Tx, taskID, inputID string, now int64) error {
	taskID = strings.TrimSpace(taskID)
	inputID = strings.TrimSpace(inputID)
	if taskID == "" || inputID == "" {
		return nil
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE task_review_gates
		SET state = 'escalated',
		    pending_step = '',
		    revise_input_id = '',
		    revise_attempt_id = '',
		    last_verdict_summary = CASE
		        WHEN last_verdict_summary != '' THEN last_verdict_summary || ' [revision input withdrawn]'
		        ELSE 'revision input withdrawn'
		    END,
		    updated_at = ?
		WHERE worker_task_id = ? AND state = 'revising' AND revise_input_id = ?
	`, now, taskID, inputID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	var pendingNotifCount int
	if err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM child_parent_notifications
		WHERE child_task_id = ? AND status = 'pending'
	`, taskID).Scan(&pendingNotifCount); err != nil {
		return err
	}
	if pendingNotifCount == 0 {
		if _, err := tx.ExecContext(ctx, `
			UPDATE child_parent_notifications
			SET status = 'pending',
			    retry_count = 0,
			    next_retry_at = 0,
			    last_error = NULL,
			    delivered_at = NULL
			WHERE notif_seq = (
				SELECT notif_seq FROM child_parent_notifications
				WHERE child_task_id = ?
				  AND status = 'skipped'
				  AND last_error = 'superseded by review revision round'
				ORDER BY notif_seq DESC
				LIMIT 1
			)
		`, taskID); err != nil {
			return err
		}
	}
	_ = resetChildTaskNotificationBackoffTx(ctx, tx, taskID)
	_, _, err = cancelDownstreamPipelineTasksTx(ctx, tx, []string{taskID}, taskID, "review gate revision input withdrawn", now, false)
	return err
}

// ReplaceDelegatePendingInput atomically replaces the body of a queued pending input on
// targetTaskID subject to strict parent/sibling authorization and human-input protection.
func (s *Store) ReplaceDelegatePendingInput(ctx context.Context, guard *RunnerParentControlGuard, targetTaskID, inputID, newBody, actorID string) (protocol.PendingInput, *protocol.EventRecord, error) {
	var out protocol.PendingInput
	if guard == nil {
		return out, nil, fmt.Errorf("%w: runner guard is required", ErrForbidden)
	}
	targetTaskID = strings.TrimSpace(targetTaskID)
	inputID = strings.TrimSpace(inputID)
	newBody = strings.TrimSpace(newBody)
	if targetTaskID == "" || inputID == "" || newBody == "" {
		return out, nil, fmt.Errorf("%w: childTaskId, inputId, and message are required", ErrInvalidInput)
	}
	if strings.TrimSpace(actorID) == "" {
		actorID = "agent"
	}
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if err := verifyRunnerParentControlTx(ctx, tx, guard); err != nil {
			return err
		}
		isParent, err := isDirectChildTaskTx(ctx, tx, guard.ParentTaskID, targetTaskID)
		if err != nil {
			return err
		}
		isSibling := false
		if !isParent {
			isSibling, err = isSiblingTaskTx(ctx, tx, guard.ParentTaskID, targetTaskID)
			if err != nil {
				return err
			}
		}
		if !isParent && !isSibling {
			return fmt.Errorf("%w: task %s is neither a direct child nor a sibling of %s", ErrForbidden, targetTaskID, guard.ParentTaskID)
		}

		row := tx.QueryRowContext(ctx, `
			SELECT input_id, task_id, project_id, kind, source, body, payload_json, route_json, position, state, created_at, updated_at, dispatched_attempt_id
			FROM task_pending_inputs
			WHERE input_id = ? AND task_id = ?
		`, inputID, targetTaskID)
		cur, routeRaw, err := scanPendingInputWithRoute(row)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: pending input %s", ErrNotFound, inputID)
		}
		if err != nil {
			return err
		}
		rt := parsePendingInputRoute(routeRaw)
		if isHumanProtectedPendingInput(cur, rt) {
			return fmt.Errorf("%w: agents cannot modify human-queued input %s", ErrForbidden, inputID)
		}
		if isSibling && stringField(cur.Payload, "delegatedFromTaskId") != strings.TrimSpace(guard.ParentTaskID) {
			return fmt.Errorf("%w: sibling session %s can only replace inputs it queued itself", ErrForbidden, guard.ParentTaskID)
		}
		if cur.State != protocol.PendingInputQueued {
			return fmt.Errorf("%w: pending input %s is already %s", ErrConflict, inputID, cur.State)
		}
		if inFlight, fErr := isPendingInputSteeringInFlightTx(ctx, tx, cur.TaskID, cur.Payload); fErr != nil {
			return fErr
		} else if inFlight {
			return fmt.Errorf("%w: pending input %s is currently being injected into the active turn", ErrConflict, inputID)
		}

		merged := cur.Payload
		if merged == nil {
			merged = map[string]any{}
		}
		cur.Body = newBody
		merged["prompt"] = newBody
		payloadBytes, err := json.Marshal(merged)
		if err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE task_pending_inputs SET body = ?, payload_json = ?, updated_at = ?
			WHERE input_id = ?
		`, cur.Body, string(payloadBytes), now, inputID); err != nil {
			return err
		}
		if newBody != "" {
			if err := updatePendingContextInputTx(ctx, tx, targetTaskID, inputID, cur.Body, protocol.ActorAgent, actorID); err != nil {
				return err
			}
		}

		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + targetTaskID,
			ProjectID:  cur.ProjectID,
			TaskID:     targetTaskID,
			ActorKind:  protocol.ActorAgent,
			ActorID:    actorID,
			Kind:       protocol.EventQueueUpdated,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"action":              "updated",
				"inputId":             inputID,
				"delegatedFromTaskId": strings.TrimSpace(guard.ParentTaskID),
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		emitted = &ev
		cur.Payload = merged
		cur.UpdatedAt = now
		out = cur
		return nil
	})
	return out, emitted, err
}

func extractStringSlice(m map[string]any, key string) []string {
	raw, ok := m[key]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func extractInt64Slice(m map[string]any, key string) []int64 {
	raw, ok := m[key]
	if !ok || raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case []int64:
		return v
	case []int:
		out := make([]int64, 0, len(v))
		for _, n := range v {
			out = append(out, int64(n))
		}
		return out
	case []any:
		out := make([]int64, 0, len(v))
		for _, item := range v {
			switch n := item.(type) {
			case int64:
				out = append(out, n)
			case int:
				out = append(out, int64(n))
			case float64:
				out = append(out, int64(n))
			}
		}
		return out
	default:
		return nil
	}
}
