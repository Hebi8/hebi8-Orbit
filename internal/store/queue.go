package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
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
	"anchorCapability":       true,
	"anchor":                 true,
	"forceNewSession":        true,
	"preserveWorktree":       true,
	"rolloverFallbackHeader": true,
	"actorKind":              true,
	"actorId":                true,
	"initiatorActorKind":     true,
	"initiatorActorId":       true,
	"initiatorSource":        true,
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

		origBody := cur.Body
		origPrompt := stringField(cur.Payload, "prompt")

		merged := cur.Payload
		if merged == nil {
			merged = map[string]any{}
		}
		// NEW-1: Reject/strip server-only routing keys from user-editable payload updates.
		for k, v := range sanitizeUserPendingPayload(payload) {
			merged[k] = v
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

		if _, err := tx.ExecContext(ctx, `
			UPDATE task_pending_inputs SET state = 'cancelled', updated_at = ?
			WHERE input_id = ?
		`, now, inputID); err != nil {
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
			SELECT input_id FROM task_pending_inputs
			WHERE task_id = ? AND state = 'queued'
			ORDER BY position ASC, created_at ASC
		`, taskID)
		if err != nil {
			return err
		}
		existing := map[string]bool{}
		existingOrder := []string{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			existing[id] = true
			existingOrder = append(existingOrder, id)
		}
		rows.Close()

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

// followupConfigTx records the user's reusable choices when the input is accepted.
// The returned map is the separate execution snapshot for this input (including
// turn-only options). Dequeuing it must never rewind a more recent selection.
func followupConfigTx(ctx context.Context, tx *sql.Tx, taskID string, prevAdapter protocol.Adapter, stored string, options map[string]string, adapter protocol.Adapter, explicitFull bool) (map[string]string, error) {
	original := map[string]string{}
	if strings.TrimSpace(stored) != "" {
		if err := json.Unmarshal([]byte(stored), &original); err != nil {
			return nil, err
		}
	}
	adapterChanged := adapter != "" && prevAdapter != "" && adapter != prevAdapter
	defaults := make(map[string]string, len(original))
	if !adapterChanged {
		maps.Copy(defaults, original)
		// Older tasks could store the initial attempt's full mode as a default.
		if protocol.IsFullBypassMode(defaults["mode"]) {
			if protocol.IsAgyYoloMode(adapter, defaults["mode"]) {
				defaults["mode"] = "yolo"
			} else {
				delete(defaults, "mode")
			}
		}
	}
	if model := strings.TrimSpace(options["model"]); model != "" {
		defaults["model"] = model
	}
	mode := strings.TrimSpace(options["mode"])
	switch strings.ToLower(mode) {
	case "default", "ask", "auto", "agent", "acceptedits", "accept-edits", "workspace-write", "plan", "read-only", "readonly":
		defaults["mode"] = mode
	case "yolo":
		if adapter == protocol.AdapterAgy && explicitFull {
			defaults["mode"] = "yolo"
		}
	}
	effortKeys := [...]string{"thought_level", "effort", "reasoning_effort"}
	for _, key := range effortKeys {
		if value := strings.TrimSpace(options[key]); value != "" {
			for _, alias := range effortKeys {
				delete(defaults, alias)
			}
			defaults[key] = value
			break
		}
	}
	if !maps.Equal(defaults, original) || adapterChanged {
		raw, err := json.Marshal(defaults)
		if err != nil {
			return nil, err
		}
		if adapterChanged {
			if _, err := tx.ExecContext(ctx, "UPDATE tasks SET preferred_adapter = ?, desired_config_json = ? WHERE task_id = ?", string(adapter), string(raw), taskID); err != nil {
				return nil, err
			}
		} else {
			if _, err := tx.ExecContext(ctx, "UPDATE tasks SET desired_config_json = ? WHERE task_id = ?", string(raw), taskID); err != nil {
				return nil, err
			}
		}
	}
	for k, v := range options {
		switch k {
		case "model", "thought_level", "effort", "reasoning_effort":
			// Already applied above, including effort alias normalization.
		case "mode":
			if mode != "" && (!protocol.IsFullBypassMode(mode) || explicitFull) {
				if protocol.IsAgyYoloMode(adapter, mode) {
					defaults[k] = "yolo"
				} else {
					defaults[k] = mode
				}
			}
		default:
			defaults[k] = v // Adapter-specific options apply to this attempt only.
		}
	}
	return defaults, nil
}

// SubmitFollowupParams defines inputs for atomic busy-vs-idle follow-up handling (B9, B11, S2).
type SubmitFollowupParams struct {
	TaskID                 string
	Body                   string
	Mode                   protocol.FollowupMode
	Source                 protocol.PendingInputSource
	MachineID              string
	Adapter                protocol.Adapter
	PartID                 string
	LocationID             string
	Isolation              protocol.LocationIsolation
	RouteExplicit          bool
	WorktreePath           string
	BaseSHA                string
	InputDeliveryID        string
	DesiredConfig          map[string]string
	ExplicitFullPermission bool
	RequiredResources      []string
	Anchor                 *protocol.ProjectAnchorConfig
	AnchorCapability       string
	DisableBusMirror       bool
	VerifiedSite           bool
	VerifiedAttemptID      string
	LeaseTTLMs             int64
	TriggerKind            protocol.TriggerKind
	ActorKind              protocol.ActorKind
	ActorID                string
	InputProvenance        protocol.InputProvenanceKind
	PayloadExtra           map[string]any
	PAIdempotency          *PAActionIdempotencySpec
	ChildNotification      *ChildNotificationDelivery
	RunnerParentGuard      *RunnerParentControlGuard
	DelegationSent         *RecordDelegationSentParams
	ReviewGateStepClear    *ReviewGateStepClearSpec
	RequireIdleUncancelled bool
}

// SubmitFollowupResult reports whether the follow-up started an Attempt directly, queued while busy,
// or persisted a steer cancellation against an active attempt.
type SubmitFollowupResult struct {
	Task                       protocol.TaskSummary
	Attempt                    *AttemptRecord
	PendingInput               *protocol.PendingInput
	ActiveToCancel             *AttemptRecord
	ReplayedReceipt            *protocol.PAActionResult
	Events                     []protocol.EventRecord
	NotificationAlreadyHandled bool
	NotificationSkipped        bool
	BusWakeAlreadyDelivered    bool
	ReviewGateAlreadyHandled   bool
}

// SubmitFollowupAtomic eliminates the check-vs-enqueue race (B9) by checking active_attempt_id,
// enforcing needs_verification (B11), freezing server-validated route_json (NEW-1/S2),
// deferring unpinned inputDeliveryId until consume time when busy (NEW-2),
// and optionally committing PA idempotency receipts inside ONE BEGIN IMMEDIATE tx (NEW-3).
func (s *Store) SubmitFollowupAtomic(ctx context.Context, p SubmitFollowupParams) (SubmitFollowupResult, error) {
	var res SubmitFollowupResult
	now := time.Now().UnixMilli()
	if p.Mode == "" {
		p.Mode = protocol.FollowupModeQueue
	}
	if !p.Mode.IsValid() {
		return res, fmt.Errorf("%w: invalid followup mode %q", ErrInvalidInput, p.Mode)
	}
	if p.Source == "" {
		p.Source = protocol.PendingSourceHuman
	}
	if p.ActorKind == "" {
		p.ActorKind = protocol.ActorHuman
	}
	if p.ActorID == "" {
		p.ActorID = string(p.ActorKind)
	}
	if p.LeaseTTLMs <= 0 {
		p.LeaseTTLMs = 45000
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		// P1-1: Atomically verify runner caller control + strict 1-hop delegate scope (direct child of top-level parent, or same-parent sibling when AllowSibling is set) inside the write tx.
		if p.RunnerParentGuard != nil {
			if err := verifyRunnerParentControlTx(ctx, tx, p.RunnerParentGuard); err != nil {
				return err
			}
			allowed, err := isDirectChildTaskTx(ctx, tx, p.RunnerParentGuard.ParentTaskID, p.TaskID)
			if err != nil {
				return err
			}
			if !allowed && p.RunnerParentGuard.AllowSibling {
				allowed, err = isSiblingTaskTx(ctx, tx, p.RunnerParentGuard.ParentTaskID, p.TaskID)
				if err != nil {
					return err
				}
			}
			if !allowed {
				return fmt.Errorf("%w: task %s is not within delegate scope of %s", ErrForbidden, p.TaskID, p.RunnerParentGuard.ParentTaskID)
			}
		}

		// NEW-3: Atomic PA idempotency check inside the SAME write transaction.
		if prevReceipt, found, err := lookupPAActionReceiptTx(ctx, tx, p.PAIdempotency); err != nil {
			return err
		} else if found {
			res.ReplayedReceipt = prevReceipt
			return nil
		}

		busWakeTicketID := stringField(p.PayloadExtra, "busWakeTicketId")
		busWakeReceipt := BusWakeReceipt{
			TicketID:         busWakeTicketID,
			TaskID:           p.TaskID,
			ConsumedMsgIDs:   extractStringSlice(p.PayloadExtra, "busWakeConsumedMsgIds"),
			ConsumedFeedSeqs: extractInt64Slice(p.PayloadExtra, "busWakeConsumedFeedSeqs"),
			HasExplicitSet:   boolField(p.PayloadExtra, "busWakeHasExplicitSet"),
			RequeueRemaining: boolField(p.PayloadExtra, "busWakeRequeueRemaining"),
		}
		if busWakeTicketID != "" {
			if delivered, wErr := hasBusWakeReceiptTx(ctx, tx, busWakeTicketID); wErr != nil {
				return wErr
			} else if delivered {
				res.BusWakeAlreadyDelivered = true
				return nil
			}
		}

		if p.ReviewGateStepClear != nil {
			var rgState, rgPendingStep string
			var rgRound int
			if gErr := tx.QueryRowContext(ctx, `
				SELECT state, current_round, pending_step
				FROM task_review_gates
				WHERE worker_task_id = ?
			`, strings.TrimSpace(p.ReviewGateStepClear.WorkerTaskID)).Scan(&rgState, &rgRound, &rgPendingStep); gErr != nil {
				if errors.Is(gErr, sql.ErrNoRows) {
					res.ReviewGateAlreadyHandled = true
					return nil
				}
				return gErr
			}
			if rgState != p.ReviewGateStepClear.ExpectedState ||
				rgRound != p.ReviewGateStepClear.ExpectedRound ||
				rgPendingStep != p.ReviewGateStepClear.ExpectedPendingStep {
				res.ReviewGateAlreadyHandled = true
				return nil
			}
		}

		clearReviewGateStepTx := func(reviseInputID, reviseAttemptID string) error {
			if p.ReviewGateStepClear == nil {
				return nil
			}
			if p.ReviewGateStepClear.ExpectedPendingStep == "wake_worker_revise" {
				if _, err := tx.ExecContext(ctx, `
					UPDATE task_review_gates
					SET pending_step = '', revise_input_id = ?, revise_attempt_id = ?, updated_at = ?
					WHERE worker_task_id = ? AND state = ? AND current_round = ? AND pending_step = ?
				`, strings.TrimSpace(reviseInputID), strings.TrimSpace(reviseAttemptID), now,
					strings.TrimSpace(p.ReviewGateStepClear.WorkerTaskID),
					p.ReviewGateStepClear.ExpectedState,
					p.ReviewGateStepClear.ExpectedRound,
					p.ReviewGateStepClear.ExpectedPendingStep,
				); err != nil {
					return err
				}
			} else {
				if _, err := tx.ExecContext(ctx, `
					UPDATE task_review_gates
					SET pending_step = '', updated_at = ?
					WHERE worker_task_id = ? AND state = ? AND current_round = ? AND pending_step = ?
				`, now,
					strings.TrimSpace(p.ReviewGateStepClear.WorkerTaskID),
					p.ReviewGateStepClear.ExpectedState,
					p.ReviewGateStepClear.ExpectedRound,
					p.ReviewGateStepClear.ExpectedPendingStep,
				); err != nil {
					return err
				}
			}
			if skipAttID := strings.TrimSpace(p.ReviewGateStepClear.SkipWorkerAttemptNotif); skipAttID != "" {
				if _, err := tx.ExecContext(ctx, `
					UPDATE child_parent_notifications
					SET status = 'skipped', last_error = 'superseded by review revision round', delivered_at = ?
					WHERE child_attempt_id = ? AND status = 'pending'
				`, now, skipAttID); err != nil {
					return err
				}
			}
			return nil
		}

		// P1 #5: When delivering durable child_parent_notifications (single or fan-in barrier batch),
		// verify at least one target row is still status='pending' AND parent task state inside this
		// SAME BEGIN IMMEDIATE transaction so concurrent cancellation/archival never restarts the parent
		// and delivery is never confirmed unless the parent enqueue/attempt commits atomically.
		var notifChildAttemptIDs []string
		var notifSeqByAttempt map[string]int64
		if p.ChildNotification != nil {
			notifSeqByAttempt = p.ChildNotification.NotifSeqByAttempt
		}
		if ids := p.ChildNotification.AttemptIDs(); len(ids) > 0 {
			for _, cid := range ids {
				wantSeq := notifSeqByAttempt[cid]
				var notifStatus string
				nErr := tx.QueryRowContext(ctx, `
					SELECT status FROM child_parent_notifications
					WHERE child_attempt_id = ? AND (? = 0 OR notif_seq = ?)
				`, cid, wantSeq, wantSeq).Scan(&notifStatus)
				if errors.Is(nErr, sql.ErrNoRows) {
					continue
				}
				if nErr != nil {
					return nErr
				}
				if notifStatus == "pending" {
					notifChildAttemptIDs = append(notifChildAttemptIDs, cid)
				}
			}
			if len(notifChildAttemptIDs) == 0 {
				res.NotificationAlreadyHandled = true
				return nil
			}
		}

		markChildNotificationDeliveredTx := func() error {
			for _, cid := range notifChildAttemptIDs {
				wantSeq := notifSeqByAttempt[cid]
				if _, err := tx.ExecContext(ctx, `
					UPDATE child_parent_notifications
					SET status = 'delivered', delivered_at = ?, last_error = NULL
					WHERE child_attempt_id = ? AND status = 'pending'
					  AND (? = 0 OR notif_seq = ?)
				`, now, cid, wantSeq, wantSeq); err != nil {
					return err
				}
				_, _ = tx.ExecContext(ctx, `
					UPDATE tasks SET parent_notified_attempt_id = ?
					WHERE task_id = (SELECT child_task_id FROM child_parent_notifications WHERE child_attempt_id = ?)
				`, cid, cid)
			}
			return nil
		}

		markChildNotificationsSkippedTx := func(reason string) error {
			for _, cid := range notifChildAttemptIDs {
				wantSeq := notifSeqByAttempt[cid]
				if _, err := tx.ExecContext(ctx, `
					UPDATE child_parent_notifications
					SET status = 'skipped', last_error = ?, delivered_at = ?
					WHERE child_attempt_id = ? AND status = 'pending'
					  AND (? = 0 OR notif_seq = ?)
				`, reason, now, cid, wantSeq, wantSeq); err != nil {
					return err
				}
			}
			return nil
		}

		recordDelegationSentTx := func() error {
			if p.DelegationSent == nil {
				return nil
			}
			ds := *p.DelegationSent
			if strings.TrimSpace(ds.TargetTaskID) == "" {
				ds.TargetTaskID = p.TaskID
			}
			if ds.Mode == "" {
				ds.Mode = p.Mode
			}
			evSent, err := insertDelegationSentTx(ctx, tx, ds, now)
			if err != nil {
				return err
			}
			res.Events = append(res.Events, evSent)
			return nil
		}

		var projectID, prefAdapter, desiredCfgJSON, reqResJSON, taskStateStr string
		var activeAtt, latestDlv sql.NullString
		var archivedAt sql.NullInt64
		err := tx.QueryRowContext(ctx, `
			SELECT project_id, state, active_attempt_id, latest_delivery_id, preferred_adapter, desired_config_json, required_resources, archived_at
			FROM tasks WHERE task_id = ?
		`, p.TaskID).Scan(&projectID, &taskStateStr, &activeAtt, &latestDlv, &prefAdapter, &desiredCfgJSON, &reqResJSON, &archivedAt)
		if errors.Is(err, sql.ErrNoRows) {
			if len(notifChildAttemptIDs) > 0 {
				_ = markChildNotificationsSkippedTx("parent task deleted")
				res.NotificationSkipped = true
				return nil
			}
			return fmt.Errorf("%w: task %s", ErrNotFound, p.TaskID)
		}
		if err != nil {
			return err
		}
		if len(notifChildAttemptIDs) > 0 && (archivedAt.Valid || protocol.TaskState(taskStateStr) == protocol.TaskStateCancelled) {
			reason := "parent task cancelled"
			if archivedAt.Valid {
				reason = "parent task archived"
			}
			if err := markChildNotificationsSkippedTx(reason); err != nil {
				return err
			}
			res.NotificationSkipped = true
			return nil
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, p.TaskID)
		}
		if p.RequireIdleUncancelled {
			if protocol.TaskState(taskStateStr) == protocol.TaskStateCancelled {
				return fmt.Errorf("%w: task %s", ErrTaskCancelled, p.TaskID)
			}
			if activeAtt.Valid && strings.TrimSpace(activeAtt.String) != "" {
				return fmt.Errorf("%w: task %s has active attempt %s", ErrTaskBusy, p.TaskID, activeAtt.String)
			}
			var queuedCnt int
			if qErr := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM task_pending_inputs WHERE task_id = ? AND state = 'queued'
			`, p.TaskID).Scan(&queuedCnt); qErr != nil {
				return qErr
			}
			if queuedCnt > 0 {
				return fmt.Errorf("%w: task %s has %d queued input(s)", ErrTaskBusy, p.TaskID, queuedCnt)
			}
			if roSt, roErr := loadTaskRolloverStateTx(ctx, tx, p.TaskID); roErr == nil {
				if roSt.ActiveRunID != "" || roSt.PendingSettlement != nil {
					return fmt.Errorf("%w: task %s has active rollover run", ErrTaskBusy, p.TaskID)
				}
			}
		}

		// Hop-TTL & causal trace tracking:
		// Human follow-up/steer resets auto_hop_count=0 and starts a fresh trace_id;
		// Bus wakeup follow-up carries forward the envelope's auto_hop_count and trace_id.
		if p.ActorKind == protocol.ActorHuman {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET auto_hop_count = 0, trace_id = ? WHERE task_id = ?
			`, newTraceID(), p.TaskID); err != nil {
				return err
			}
		} else if p.PayloadExtra != nil {
			if _, hasHop := p.PayloadExtra["busWakeAutoHopCount"]; hasHop {
				hopVal := int(int64Field(p.PayloadExtra, "busWakeAutoHopCount"))
				if hopVal < 0 {
					hopVal = 0
				}
				traceVal := stringField(p.PayloadExtra, "busWakeTraceId")
				if _, err := tx.ExecContext(ctx, `
					UPDATE tasks
					SET auto_hop_count = ?,
					    trace_id = COALESCE(NULLIF(?, ''), trace_id)
					WHERE task_id = ?
				`, hopVal, traceVal, p.TaskID); err != nil {
					return err
				}
			}
		}
		if p.RunnerParentGuard == nil && p.ChildNotification == nil && p.ReviewGateStepClear == nil &&
			(p.ActorKind == protocol.ActorHuman || (p.ActorKind == "" && p.Source == protocol.PendingSourceHuman)) {
			if err := upsertHumanParticipatedTaskTx(ctx, tx, p.TaskID, now); err != nil {
				return err
			}
		}

		prevAdapter := protocol.Adapter(prefAdapter)
		adapter := p.Adapter
		if adapter == "" {
			adapter = prevAdapter
		}
		mergedCfg, err := followupConfigTx(ctx, tx, p.TaskID, prevAdapter, desiredCfgJSON, p.DesiredConfig, adapter, p.ExplicitFullPermission)
		if err != nil {
			return err
		}
		reqResources := p.RequiredResources
		if reqResources == nil {
			reqResources = []string{}
			if reqResJSON != "" {
				_ = json.Unmarshal([]byte(reqResJSON), &reqResources)
			}
		}

		// User-visible payload holds prompt/mode/board metadata only; server-validated routing lives in route_json (NEW-1).
		userPayload := sanitizeUserPendingPayload(p.PayloadExtra)
		delete(userPayload, "busWakeConsumedMsgIds")
		delete(userPayload, "busWakeConsumedFeedSeqs")
		delete(userPayload, "busWakeHasExplicitSet")
		delete(userPayload, "busWakeRequeueRemaining")
		userPayload["prompt"] = p.Body
		userPayload["mode"] = p.Mode

		followupProv := p.InputProvenance
		if !followupProv.IsValid() {
			followupProv = InferInputProvenance(
				p.ActorKind, p.ActorID, p.TriggerKind, p.PayloadExtra,
				p.RunnerParentGuard != nil, p.ChildNotification != nil, p.ReviewGateStepClear != nil, false,
			)
		}
		hasModelOrAdapterSwitch := (p.Adapter != "" && p.Adapter != prevAdapter) ||
			(p.DesiredConfig != nil && (strings.TrimSpace(p.DesiredConfig["model"]) != "" || strings.TrimSpace(p.DesiredConfig["effort"]) != ""))
		recordFollowupContextAndPromoteTx := func(inputID, attemptID string) error {
			rec, rErr := recordContextInputTx(ctx, tx, recordContextInputTxParams{
				InputID:    inputID,
				TaskID:     p.TaskID,
				AttemptID:  attemptID,
				ActorKind:  p.ActorKind,
				ActorID:    p.ActorID,
				Provenance: followupProv,
				RawBody:    p.Body,
				CreatedAt:  now,
			})
			if rErr != nil {
				return rErr
			}
			isVerifiedHumanDirect := p.ActorKind == protocol.ActorHuman &&
				followupProv.IsTrustedHuman() &&
				p.RunnerParentGuard == nil &&
				p.ChildNotification == nil &&
				p.ReviewGateStepClear == nil
			if isVerifiedHumanDirect && (rec.HasVerifiedHuman || hasModelOrAdapterSwitch) {
				if _, pErr := promoteWorkerToInteractiveTx(ctx, tx, p.TaskID, rec.InputID, now); pErr != nil {
					return pErr
				}
			}
			return nil
		}

		// NEW-2: When queuing behind an active attempt without an explicitly pinned InputDeliveryID,
		// leave route.InputDeliveryID empty so ConsumeNextPendingInput resolves the latest formal delivery
		// AFTER the active attempt completes (avoiding stale D1 freeze when D2 is published!).
		queuedRoute := &PendingInputRoute{
			MachineID:              p.MachineID,
			Adapter:                adapter,
			PartID:                 p.PartID,
			LocationID:             p.LocationID,
			Isolation:              p.Isolation,
			RouteExplicit:          p.RouteExplicit,
			DesiredConfig:          mergedCfg,
			ExplicitFullPermission: p.ExplicitFullPermission || protocol.IsAgyYoloMode(adapter, mergedCfg["mode"]),
			RequiredResources:      reqResources,
			WorktreePath:           p.WorktreePath,
			BaseSHA:                p.BaseSHA,
			InputDeliveryID:        p.InputDeliveryID, // Only set if caller explicitly pinned a delivery
			AnchorCapability:       p.AnchorCapability,
			Anchor:                 p.Anchor,
			ForceNewSession:        p.Mode == protocol.FollowupModeForkNewSession,
			DisableBusMirror:       p.DisableBusMirror,
			TriggerKind:            p.TriggerKind,
			ActorKind:              p.ActorKind,
			ActorID:                p.ActorID,
			InputProvenance:        followupProv,
		}
		routeVal, err := marshalPendingInputRoute(queuedRoute)
		if err != nil {
			return err
		}

		if activeAtt.Valid && activeAtt.String != "" {
			actRec, err := loadAttemptRecordTx(ctx, tx, activeAtt.String)
			if err != nil {
				return err
			}

			// Proactive auto :seal preemption: if a normal user message arrives while a background
			// auto rollover_seal is in flight, preempt it cleanly so the user never waits behind it.
			preemptAutoSeal := false
			var autoSealPayload map[string]any
			if actRec.TriggerKind == protocol.TriggerRolloverSeal && actRec.TriggerPayloadJSON != "" {
				if json.Unmarshal([]byte(actRec.TriggerPayloadJSON), &autoSealPayload) == nil {
					if protocol.SessionRolloverTrigger(stringField(autoSealPayload, "rolloverTrigger")) == protocol.RolloverTriggerAuto {
						preemptAutoSeal = true
					}
				}
			}

			if p.Mode == protocol.FollowupModeSteer || preemptAutoSeal {
				// If the active attempt was never dispatched to any runner instance yet, cancel it immediately
				// and fall through to create the new attempt directly!
				if actRec.State == protocol.AttemptLeased && actRec.RunnerInstanceID == "" {
					cancelReason := "steered by user before dispatch"
					if preemptAutoSeal {
						cancelReason = "preempted by user message"
					}
					if _, err := tx.ExecContext(ctx, `
						UPDATE attempts
						SET cancel_requested = 1, cancel_reason_kind = 'steer', steer_input_id = NULL
						WHERE attempt_id = ?
					`, actRec.AttemptID); err != nil {
						return err
					}
					actRec.CancelRequested = true
					actRec.CancelReasonKind = "steer"
					actRec.SteerInputID = ""
					if err := cancelAttemptTx(ctx, tx, actRec, p.ActorID, cancelReason, now, &res.Events); err != nil {
						return err
					}
					if actRec.TriggerKind == protocol.TriggerRolloverSeal {
						var sealPayload map[string]any
						if actRec.TriggerPayloadJSON != "" {
							_ = json.Unmarshal([]byte(actRec.TriggerPayloadJSON), &sealPayload)
						}
						runID := stringField(sealPayload, "rolloverRunId")
						trig := protocol.SessionRolloverTrigger(stringField(sealPayload, "rolloverTrigger"))
						if !trig.IsValid() {
							trig = protocol.RolloverTriggerAuto
						}
						targetGen := int(int64Field(sealPayload, "rolloverTargetGen"))
						targetNodeID := stringField(sealPayload, "rolloverTargetNodeId")
						var usedBefore *int64
						if ub := int64Field(sealPayload, "rolloverUsedBefore"); ub > 0 {
							usedBefore = &ub
						}
						if st, stErr := loadTaskRolloverStateTx(ctx, tx, p.TaskID); stErr == nil {
							if st.ActiveRunID == "" || st.ActiveRunID == runID {
								st.ActiveRunID = ""
								st.ActivePhase = RolloverPhaseNone
								st.ActiveAttemptID = ""
								st.PendingSettlement = nil
								_ = saveTaskRolloverStateTx(ctx, tx, st, now)
							}
						}
						reason := "steered_by_user"
						if preemptAutoSeal {
							reason = "preempted_by_user"
						}
						if evInt, evErr := emitSessionRolloverEventTx(ctx, tx, projectID, p.TaskID, "", protocol.SessionRolloverEventPayload{
							RunID:      runID,
							Trigger:    trig,
							Status:     protocol.RolloverStatusInterrupted,
							Generation: targetGen,
							NodeID:     targetNodeID,
							UsedBefore: usedBefore,
							Reason:     reason,
						}, now); evErr == nil {
							res.Events = append(res.Events, evInt)
						}
					} else if actRec.TriggerKind == protocol.TriggerRolloverRenew {
						var renewPayload map[string]any
						if actRec.TriggerPayloadJSON != "" {
							_ = json.Unmarshal([]byte(actRec.TriggerPayloadJSON), &renewPayload)
						}
						runID := stringField(renewPayload, "rolloverRunId")
						trig := protocol.SessionRolloverTrigger(stringField(renewPayload, "rolloverTrigger"))
						if !trig.IsValid() {
							trig = protocol.RolloverTriggerManual
						}
						targetGen := int(int64Field(renewPayload, "rolloverTargetGen"))
						targetNodeID := stringField(renewPayload, "rolloverTargetNodeId")
						var usedBefore *int64
						if ub := int64Field(renewPayload, "rolloverUsedBefore"); ub > 0 {
							usedBefore = &ub
						}
						fallbackHeader := ""
						if st, stErr := loadTaskRolloverStateTx(ctx, tx, p.TaskID); stErr == nil {
							if st.PendingSwitch != nil {
								fallbackHeader = strings.TrimSpace(st.PendingSwitch.FallbackHeader)
								if runID == "" {
									runID = st.PendingSwitch.RunID
								}
								if st.PendingSwitch.Trigger.IsValid() {
									trig = st.PendingSwitch.Trigger
								}
								if targetGen <= 0 {
									targetGen = st.PendingSwitch.TargetGeneration
								}
								if targetNodeID == "" {
									targetNodeID = st.PendingSwitch.TargetNodeID
								}
								if usedBefore == nil && st.PendingSwitch.UsedBefore > 0 {
									v := st.PendingSwitch.UsedBefore
									usedBefore = &v
								}
							}
							st.ActiveRunID = ""
							st.ActivePhase = RolloverPhaseNone
							st.ActiveAttemptID = ""
							st.PendingSettlement = nil
							st.PendingSwitch = nil
							_ = saveTaskRolloverStateTx(ctx, tx, st, now)
						}
						_, _ = tx.ExecContext(ctx, `
							UPDATE agent_sessions
							SET locked = 1, runtime_state = 'dead', provider_session_id = NULL,
							    closed_at = COALESCE(closed_at, ?), last_activity_at = ?
							WHERE task_id = ?
						`, now, now, p.TaskID)
						if evInt, evErr := emitSessionRolloverEventTx(ctx, tx, projectID, p.TaskID, "", protocol.SessionRolloverEventPayload{
							RunID:      runID,
							Trigger:    trig,
							Status:     protocol.RolloverStatusInterrupted,
							Generation: targetGen,
							NodeID:     targetNodeID,
							UsedBefore: usedBefore,
							Reason:     "steered_by_user",
						}, now); evErr == nil {
							res.Events = append(res.Events, evInt)
						}
						// Carry ForceNewSession + preserveWorktree + compact fallback brief onto the steered turn!
						p.Mode = protocol.FollowupModeForkNewSession
						userPayload["forceNewProviderSession"] = true
						userPayload["preserveWorktree"] = true
						if fallbackHeader != "" {
							userPayload["rolloverFallbackHeader"] = fallbackHeader
						}
					}
					activeAtt.Valid = false
					activeAtt.String = ""
				} else {
					// Shift all existing queued inputs down by +1 and insert steered input at position 1.
					if _, err := tx.ExecContext(ctx, `
						UPDATE task_pending_inputs SET position = position + 1, updated_at = ?
						WHERE task_id = ? AND state = 'queued'
					`, now, p.TaskID); err != nil {
						return err
					}
					payloadBytes, err := json.Marshal(userPayload)
					if err != nil {
						return err
					}
					inputID := newID("inp")
					if _, err := tx.ExecContext(ctx, `
						INSERT INTO task_pending_inputs (
							input_id, task_id, project_id, kind, source, body, payload_json, route_json, position, state, created_at, updated_at
						) VALUES (?, ?, ?, 'followup', ?, ?, ?, ?, 1, 'queued', ?, ?)
					`, inputID, p.TaskID, projectID, string(p.Source), p.Body, string(payloadBytes), routeVal, now, now); err != nil {
						return err
					}
					if err := recordFollowupContextAndPromoteTx(inputID, ""); err != nil {
						return err
					}
					// B9: Persist explicit steer cancellation intent on the active attempt (and rollover state if internal).
					if _, err := tx.ExecContext(ctx, `
						UPDATE attempts
						SET cancel_requested = 1, cancel_reason_kind = 'steer', steer_input_id = ?
						WHERE attempt_id = ?
					`, inputID, actRec.AttemptID); err != nil {
						return err
					}
					if err := recordRolloverCancelIntentTx(ctx, tx, p.TaskID, actRec, "steer", inputID, now); err != nil {
						return err
					}
					actRec.CancelRequested = true
					actRec.CancelReasonKind = "steer"
					actRec.SteerInputID = inputID

					ev, err := insertEventTx(ctx, tx, eventInsert{
						StreamID:   "task:" + p.TaskID,
						ProjectID:  projectID,
						TaskID:     p.TaskID,
						ActorKind:  p.ActorKind,
						ActorID:    p.ActorID,
						Kind:       protocol.EventQueueUpdated,
						Visibility: protocol.VisibilityTimeline,
						Payload: map[string]any{
							"action":  "steered",
							"inputId": inputID,
							"kind":    protocol.PendingInputFollowup,
							"source":  p.Source,
						},
						CreatedAt: now,
					})
					if err != nil {
						return err
					}
					res.Events = append(res.Events, ev)
					res.PendingInput = &protocol.PendingInput{
						InputID:   inputID,
						TaskID:    p.TaskID,
						ProjectID: projectID,
						Kind:      protocol.PendingInputFollowup,
						Source:    p.Source,
						Body:      p.Body,
						Payload:   userPayload,
						Position:  1,
						State:     protocol.PendingInputQueued,
						CreatedAt: now,
						UpdatedAt: now,
					}
					res.ActiveToCancel = &actRec
					if err := clearReviewGateStepTx(inputID, ""); err != nil {
						return err
					}
					if err := recordDelegationSentTx(); err != nil {
						return err
					}
					res.Task, err = loadTaskSummaryTx(ctx, tx, p.TaskID)
					if err != nil {
						return err
					}
					if p.PAIdempotency != nil && strings.TrimSpace(p.PAIdempotency.Key) != "" {
						receipt := protocol.PAActionResult{
							Action:  p.PAIdempotency.Action,
							Status:  "ok",
							Summary: fmt.Sprintf("已向任务 %s 发送追问（mode=%s）", p.TaskID, p.Mode),
							Data: map[string]any{
								"taskId":    p.TaskID,
								"mode":      p.Mode,
								"inputId":   inputID,
								"attemptId": actRec.AttemptID,
							},
						}
						if err := savePAActionReceiptTx(ctx, tx, p.PAIdempotency, receipt, now); err != nil {
							return err
						}
					}
					if err := saveBusWakeReceiptTx(ctx, tx, busWakeReceipt, now); err != nil {
						return err
					}
					return nil
				}
			} else {
				// Queue or fork_new_session while busy -> enqueue into task_pending_inputs
				var nextPos int
				if err := reserveQueuePositionTx(ctx, tx, p.TaskID, IsDirectHumanFollowup(p.ActorKind, p.Source, userPayload), &nextPos); err != nil {
					return err
				}
				payloadBytes, err := json.Marshal(userPayload)
				if err != nil {
					return err
				}
				inputID := newID("inp")
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO task_pending_inputs (
						input_id, task_id, project_id, kind, source, body, payload_json, route_json, position, state, created_at, updated_at
					) VALUES (?, ?, ?, 'followup', ?, ?, ?, ?, ?, 'queued', ?, ?)
				`, inputID, p.TaskID, projectID, string(p.Source), p.Body, string(payloadBytes), routeVal, nextPos, now, now); err != nil {
					return err
				}
				if err := recordFollowupContextAndPromoteTx(inputID, ""); err != nil {
					return err
				}
				ev, err := insertEventTx(ctx, tx, eventInsert{
					StreamID:   "task:" + p.TaskID,
					ProjectID:  projectID,
					TaskID:     p.TaskID,
					ActorKind:  p.ActorKind,
					ActorID:    p.ActorID,
					Kind:       protocol.EventQueueUpdated,
					Visibility: protocol.VisibilityTimeline,
					Payload: map[string]any{
						"action":  "enqueued",
						"inputId": inputID,
						"kind":    protocol.PendingInputFollowup,
						"source":  p.Source,
					},
					CreatedAt: now,
				})
				if err != nil {
					return err
				}
				res.Events = append(res.Events, ev)
				res.PendingInput = &protocol.PendingInput{
					InputID:   inputID,
					TaskID:    p.TaskID,
					ProjectID: projectID,
					Kind:      protocol.PendingInputFollowup,
					Source:    p.Source,
					Body:      p.Body,
					Payload:   userPayload,
					Position:  nextPos,
					State:     protocol.PendingInputQueued,
					CreatedAt: now,
					UpdatedAt: now,
				}
				res.Task, err = loadTaskSummaryTx(ctx, tx, p.TaskID)
				if err != nil {
					return err
				}
				if err := clearReviewGateStepTx(inputID, ""); err != nil {
					return err
				}
				if err := markChildNotificationDeliveredTx(); err != nil {
					return err
				}
				if err := recordDelegationSentTx(); err != nil {
					return err
				}
				if p.PAIdempotency != nil && strings.TrimSpace(p.PAIdempotency.Key) != "" {
					receipt := protocol.PAActionResult{
						Action:  p.PAIdempotency.Action,
						Status:  "ok",
						Summary: fmt.Sprintf("已向任务 %s 发送追问（mode=%s）", p.TaskID, p.Mode),
						Data: map[string]any{
							"taskId":  p.TaskID,
							"mode":    p.Mode,
							"inputId": inputID,
						},
					}
					if err := savePAActionReceiptTx(ctx, tx, p.PAIdempotency, receipt, now); err != nil {
						return err
					}
				}
				if err := saveBusWakeReceiptTx(ctx, tx, busWakeReceipt, now); err != nil {
					return err
				}
				return nil
			}
		}

		// Pipeline wait barrier: if this task is queued waiting on an active predecessor pipeline edge
		// (after_task_id), NEVER jump ahead and create an attempt early; queue the follow-up so it
		// drains cleanly in order after the predecessor unlocks and runs attempt #1.
		if protocol.TaskState(taskStateStr) == protocol.TaskStateQueued {
			waitingOnPipeline, wErr := hasActiveIncomingPipelineEdgeTx(ctx, tx, p.TaskID)
			if wErr != nil {
				return wErr
			}
			if waitingOnPipeline {
				var pos int
				if p.Mode == protocol.FollowupModeSteer {
					if _, err := tx.ExecContext(ctx, `
						UPDATE task_pending_inputs SET position = position + 1, updated_at = ?
						WHERE task_id = ? AND state = 'queued'
					`, now, p.TaskID); err != nil {
						return err
					}
					pos = 1
				} else {
					if err := reserveQueuePositionTx(ctx, tx, p.TaskID, IsDirectHumanFollowup(p.ActorKind, p.Source, userPayload), &pos); err != nil {
						return err
					}
				}
				payloadBytes, err := json.Marshal(userPayload)
				if err != nil {
					return err
				}
				inputID := newID("inp")
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO task_pending_inputs (
						input_id, task_id, project_id, kind, source, body, payload_json, route_json, position, state, created_at, updated_at
					) VALUES (?, ?, ?, 'followup', ?, ?, ?, ?, ?, 'queued', ?, ?)
				`, inputID, p.TaskID, projectID, string(p.Source), p.Body, string(payloadBytes), routeVal, pos, now, now); err != nil {
					return err
				}
				if err := recordFollowupContextAndPromoteTx(inputID, ""); err != nil {
					return err
				}
				ev, err := insertEventTx(ctx, tx, eventInsert{
					StreamID:   "task:" + p.TaskID,
					ProjectID:  projectID,
					TaskID:     p.TaskID,
					ActorKind:  p.ActorKind,
					ActorID:    p.ActorID,
					Kind:       protocol.EventQueueUpdated,
					Visibility: protocol.VisibilityTimeline,
					Payload: map[string]any{
						"action":  "enqueued",
						"inputId": inputID,
						"kind":    protocol.PendingInputFollowup,
						"source":  p.Source,
					},
					CreatedAt: now,
				})
				if err != nil {
					return err
				}
				res.Events = append(res.Events, ev)
				res.PendingInput = &protocol.PendingInput{
					InputID:   inputID,
					TaskID:    p.TaskID,
					ProjectID: projectID,
					Kind:      protocol.PendingInputFollowup,
					Source:    p.Source,
					Body:      p.Body,
					Payload:   userPayload,
					Position:  pos,
					State:     protocol.PendingInputQueued,
					CreatedAt: now,
					UpdatedAt: now,
				}
				res.Task, err = loadTaskSummaryTx(ctx, tx, p.TaskID)
				if err != nil {
					return err
				}
				if err := clearReviewGateStepTx(inputID, ""); err != nil {
					return err
				}
				if err := markChildNotificationDeliveredTx(); err != nil {
					return err
				}
				if err := recordDelegationSentTx(); err != nil {
					return err
				}
				if p.PAIdempotency != nil && strings.TrimSpace(p.PAIdempotency.Key) != "" {
					receipt := protocol.PAActionResult{
						Action:  p.PAIdempotency.Action,
						Status:  "ok",
						Summary: fmt.Sprintf("已向等待前置流水线的任务 %s 排队追问", p.TaskID),
						Data: map[string]any{
							"taskId":  p.TaskID,
							"mode":    p.Mode,
							"inputId": inputID,
						},
					}
					if err := savePAActionReceiptTx(ctx, tx, p.PAIdempotency, receipt, now); err != nil {
						return err
					}
				}
				if err := saveBusWakeReceiptTx(ctx, tx, busWakeReceipt, now); err != nil {
					return err
				}
				return nil
			}
		}

		// P0 #2 Rollover Settlement & PendingSwitch Barrier:
		// 1. If a rollover run or PendingSettlement is unsettled while active_attempt_id is NULL, enqueue safely.
		// 2. If PendingSwitch is staged (e.g. seal committed AFTER Hub's pre-check and BEFORE this tx),
		//    NEVER bypass lazy :renew by creating a direct gen1 attempt:
		//    - For direct interactive followups, return ErrRolloverPendingSwitch so Hub immediately enters lazy :renew.
		//    - For non-interactive followups (PA idemp / child notif / delegate), enqueue with pending_queue_drain=1
		//      so queue drain triggers lazy :renew cleanly.
		if roSt, roErr := loadTaskRolloverStateTx(ctx, tx, p.TaskID); roErr != nil {
			return roErr
		} else {
			eligibleForPendingSwitch := projectID != protocol.PAProjectID &&
				protocol.SessionAdapter(adapter).IsValid() &&
				p.Mode != protocol.FollowupModeForkNewSession &&
				roSt.PendingSwitch != nil
			interactiveDirect := p.PAIdempotency == nil && p.ChildNotification == nil && p.RunnerParentGuard == nil && p.DelegationSent == nil && p.ReviewGateStepClear == nil
			if roSt.ActiveRunID == "" && roSt.PendingSettlement == nil && eligibleForPendingSwitch && interactiveDirect {
				return fmt.Errorf("%w: task %s has staged rollover run %s", ErrRolloverPendingSwitch, p.TaskID, roSt.PendingSwitch.RunID)
			}
			if roSt.ActiveRunID != "" || roSt.PendingSettlement != nil || eligibleForPendingSwitch {
				var pos int
				if p.Mode == protocol.FollowupModeSteer {
					if _, err := tx.ExecContext(ctx, `
						UPDATE task_pending_inputs SET position = position + 1, updated_at = ?
						WHERE task_id = ? AND state = 'queued'
					`, now, p.TaskID); err != nil {
						return err
					}
					pos = 1
				} else {
					if err := reserveQueuePositionTx(ctx, tx, p.TaskID, IsDirectHumanFollowup(p.ActorKind, p.Source, userPayload), &pos); err != nil {
						return err
					}
				}
				payloadBytes, err := json.Marshal(userPayload)
				if err != nil {
					return err
				}
				inputID := newID("inp")
				if _, err := tx.ExecContext(ctx, `
					INSERT INTO task_pending_inputs (
						input_id, task_id, project_id, kind, source, body, payload_json, route_json, position, state, created_at, updated_at
					) VALUES (?, ?, ?, 'followup', ?, ?, ?, ?, ?, 'queued', ?, ?)
				`, inputID, p.TaskID, projectID, string(p.Source), p.Body, string(payloadBytes), routeVal, pos, now, now); err != nil {
					return err
				}
				if err := recordFollowupContextAndPromoteTx(inputID, ""); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE tasks SET pending_queue_drain = 1
					WHERE task_id = ? AND active_attempt_id IS NULL
				`, p.TaskID); err != nil {
					return err
				}
				ev, err := insertEventTx(ctx, tx, eventInsert{
					StreamID:   "task:" + p.TaskID,
					ProjectID:  projectID,
					TaskID:     p.TaskID,
					ActorKind:  p.ActorKind,
					ActorID:    p.ActorID,
					Kind:       protocol.EventQueueUpdated,
					Visibility: protocol.VisibilityTimeline,
					Payload: map[string]any{
						"action":  "enqueued",
						"inputId": inputID,
						"kind":    protocol.PendingInputFollowup,
						"source":  p.Source,
					},
					CreatedAt: now,
				})
				if err != nil {
					return err
				}
				res.Events = append(res.Events, ev)
				res.PendingInput = &protocol.PendingInput{
					InputID:   inputID,
					TaskID:    p.TaskID,
					ProjectID: projectID,
					Kind:      protocol.PendingInputFollowup,
					Source:    p.Source,
					Body:      p.Body,
					Payload:   userPayload,
					Position:  pos,
					State:     protocol.PendingInputQueued,
					CreatedAt: now,
					UpdatedAt: now,
				}
				res.Task, err = loadTaskSummaryTx(ctx, tx, p.TaskID)
				if err != nil {
					return err
				}
				if err := clearReviewGateStepTx(inputID, ""); err != nil {
					return err
				}
				if err := markChildNotificationDeliveredTx(); err != nil {
					return err
				}
				if err := recordDelegationSentTx(); err != nil {
					return err
				}
				if p.PAIdempotency != nil && strings.TrimSpace(p.PAIdempotency.Key) != "" {
					receipt := protocol.PAActionResult{
						Action:  p.PAIdempotency.Action,
						Status:  "ok",
						Summary: fmt.Sprintf("已向任务 %s 发送追问（mode=%s）", p.TaskID, p.Mode),
						Data: map[string]any{
							"taskId":  p.TaskID,
							"mode":    p.Mode,
							"inputId": inputID,
						},
					}
					if err := savePAActionReceiptTx(ctx, tx, p.PAIdempotency, receipt, now); err != nil {
						return err
					}
				}
				if err := saveBusWakeReceiptTx(ctx, tx, busWakeReceipt, now); err != nil {
					return err
				}
				return nil
			}
		}

		// Task is idle -> resolve latest delivery NOW and enforce B11 needs_verification gate before creating Attempt
		inputDlv := p.InputDeliveryID
		if inputDlv == "" && latestDlv.Valid {
			inputDlv = latestDlv.String
		}

		lastAtt, err := checkNeedsVerificationTx(ctx, tx, p.TaskID, p.VerifiedSite, p.VerifiedAttemptID)
		if err != nil {
			return err
		}
		if lastAtt != nil {
			_, _ = tx.ExecContext(ctx, `
				UPDATE inbox_items SET state = 'resolved', resolved_at = ?, updated_at = ?
				WHERE inbox_id = ? AND state = 'open'
			`, now, now, "inb:blk:"+lastAtt.AttemptID)
			if lastAtt.State == protocol.AttemptNeedsVerification {
				if err := resetParentChildNotificationBackoffTx(ctx, tx, p.TaskID); err != nil {
					return err
				}
				if err := releaseQueuedAnnotationsTx(ctx, tx, lastAtt.AttemptID); err != nil {
					return err
				}
				userPayload["verifiedAttemptId"] = lastAtt.AttemptID
			}
		}

		if p.ExplicitFullPermission || protocol.IsAgyYoloMode(adapter, mergedCfg["mode"]) {
			userPayload["explicitFullPermission"] = true
		}

		triggerKind := p.TriggerKind
		if triggerKind == "" || !triggerKind.IsValid() {
			triggerKind = protocol.TriggerFollowup
		}

		att, evAtt, err := createAttemptInTx(ctx, tx, createAttemptTxParams{
			TaskID:            p.TaskID,
			ProjectID:         projectID,
			MachineID:         p.MachineID,
			Adapter:           adapter,
			PartID:            p.PartID,
			LocationID:        p.LocationID,
			Isolation:         p.Isolation,
			RouteExplicit:     p.RouteExplicit,
			TriggerKind:       triggerKind,
			TriggerPayload:    userPayload,
			Prompt:            p.Body,
			WorktreePath:      p.WorktreePath,
			BaseSHA:           p.BaseSHA,
			InputDeliveryID:   inputDlv,
			DesiredConfig:     mergedCfg,
			RequiredResources: reqResources,
			Anchor:            p.Anchor,
			AnchorCapability:  p.AnchorCapability,
			ForceNewSession:   p.Mode == protocol.FollowupModeForkNewSession,
			LeaseTTLMs:        p.LeaseTTLMs,
			ActorKind:         p.ActorKind,
			ActorID:           p.ActorID,
			Now:               now,
		})
		if err != nil {
			return err
		}
		res.Attempt = &att
		res.Events = append(res.Events, evAtt)
		if err := recordFollowupContextAndPromoteTx("", att.AttemptID); err != nil {
			return err
		}

		// B16: If this followup came from a board @mention, mark that board message consumed now.
		if bmID := stringField(p.PayloadExtra, "boardMessageId"); bmID != "" {
			bmTaskID := stringField(p.PayloadExtra, "boardTaskId")
			if bmTaskID == "" {
				bmTaskID = p.TaskID
			}
			bmMember := stringField(p.PayloadExtra, "boardMemberName")
			bmWorkerID := stringField(p.PayloadExtra, "boardWorkerTaskId")
			if bmWorkerID == "" && p.TaskID != bmTaskID {
				bmWorkerID = p.TaskID
			}
			bmSeq := int64Field(p.PayloadExtra, "boardSeq")
			if evBM, err := markBoardMessageConsumedTx(ctx, tx, bmTaskID, bmID, bmSeq, bmMember, bmWorkerID, now); err == nil && evBM != nil {
				res.Events = append(res.Events, *evBM)
			}
		}

		res.Task, err = loadTaskSummaryTx(ctx, tx, p.TaskID)
		if err != nil {
			return err
		}
		if err := clearReviewGateStepTx("", att.AttemptID); err != nil {
			return err
		}
		if p.ReviewGateStepClear == nil {
			if err := syncReviewGateReviseAttemptOnCreateTx(ctx, tx, p.TaskID, "", att.AttemptID, now); err != nil {
				return err
			}
		}
		if err := markChildNotificationDeliveredTx(); err != nil {
			return err
		}
		if err := recordDelegationSentTx(); err != nil {
			return err
		}
		if p.PAIdempotency != nil && strings.TrimSpace(p.PAIdempotency.Key) != "" {
			receipt := protocol.PAActionResult{
				Action:  p.PAIdempotency.Action,
				Status:  "ok",
				Summary: fmt.Sprintf("已向任务 %s 发送追问（mode=%s）", p.TaskID, p.Mode),
				Data: map[string]any{
					"taskId":    p.TaskID,
					"mode":      p.Mode,
					"attemptId": att.AttemptID,
				},
			}
			if err := savePAActionReceiptTx(ctx, tx, p.PAIdempotency, receipt, now); err != nil {
				return err
			}
		}
		busWakeReceipt.AttemptID = att.AttemptID
		if err := saveBusWakeReceiptTx(ctx, tx, busWakeReceipt, now); err != nil {
			return err
		}
		return nil
	})
	return res, err
}

// SteerPendingInput promotes inputID to the head of the task's queue (position 1, shifting others down),
// and if an active attempt exists, atomically persists steer cancellation intent (or cancels immediately
// if never dispatched) so Hub cancels the active attempt and auto-consumes inputID upon cancellation (B9).
func (s *Store) SteerPendingInput(ctx context.Context, taskID, inputID, actorID string) (protocol.PendingInput, *AttemptRecord, []protocol.EventRecord, error) {
	var promoted protocol.PendingInput
	var activeToCancel *AttemptRecord
	var events []protocol.EventRecord
	now := time.Now().UnixMilli()
	if actorID == "" {
		actorID = "human"
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		var activeAtt sql.NullString
		var archivedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT project_id, active_attempt_id, archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID, &activeAtt, &archivedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, taskID)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET auto_hop_count = 0, trace_id = ? WHERE task_id = ?
		`, newTraceID(), taskID); err != nil {
			return err
		}
		if err := upsertHumanParticipatedTaskTx(ctx, tx, taskID, now); err != nil {
			return err
		}
		if _, err := promoteWorkerToInteractiveTx(ctx, tx, taskID, inputID, now); err != nil {
			return err
		}

		rows, err := tx.QueryContext(ctx, `
			SELECT input_id FROM task_pending_inputs
			WHERE task_id = ? AND state = 'queued'
			ORDER BY position ASC, created_at ASC
		`, taskID)
		if err != nil {
			return err
		}
		var others []string
		found := false
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			if id == inputID {
				found = true
			} else {
				others = append(others, id)
			}
		}
		rows.Close()

		if !found {
			return fmt.Errorf("%w: pending input %s not queued on task %s", ErrNotFound, inputID, taskID)
		}

		ordered := append([]string{inputID}, others...)
		for idx, id := range ordered {
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_pending_inputs SET position = ?, updated_at = ? WHERE input_id = ?
			`, idx+1, now, id); err != nil {
				return err
			}
		}

		row := tx.QueryRowContext(ctx, `
			SELECT input_id, task_id, project_id, kind, source, body, payload_json, position, state, created_at, updated_at, dispatched_attempt_id
			FROM task_pending_inputs WHERE input_id = ?
		`, inputID)
		promoted, err = scanPendingInput(row)
		if err != nil {
			return err
		}

		if activeAtt.Valid && activeAtt.String != "" {
			actRec, err := loadAttemptRecordTx(ctx, tx, activeAtt.String)
			if err != nil {
				return err
			}
			if actRec.State == protocol.AttemptLeased && actRec.RunnerInstanceID == "" {
				if _, err := tx.ExecContext(ctx, `
					UPDATE attempts
					SET cancel_requested = 1, cancel_reason_kind = 'steer', steer_input_id = ?
					WHERE attempt_id = ?
				`, inputID, actRec.AttemptID); err != nil {
					return err
				}
				actRec.CancelRequested = true
				actRec.CancelReasonKind = "steer"
				actRec.SteerInputID = inputID
				if err := cancelAttemptTx(ctx, tx, actRec, actorID, "steered before dispatch", now, &events); err != nil {
					return err
				}
				if actRec.TriggerKind == protocol.TriggerRolloverSeal {
					var sealPayload map[string]any
					if actRec.TriggerPayloadJSON != "" {
						_ = json.Unmarshal([]byte(actRec.TriggerPayloadJSON), &sealPayload)
					}
					runID := stringField(sealPayload, "rolloverRunId")
					trig := protocol.SessionRolloverTrigger(stringField(sealPayload, "rolloverTrigger"))
					if !trig.IsValid() {
						trig = protocol.RolloverTriggerAuto
					}
					targetGen := int(int64Field(sealPayload, "rolloverTargetGen"))
					targetNodeID := stringField(sealPayload, "rolloverTargetNodeId")
					var usedBefore *int64
					if ub := int64Field(sealPayload, "rolloverUsedBefore"); ub > 0 {
						usedBefore = &ub
					}
					if st, stErr := loadTaskRolloverStateTx(ctx, tx, taskID); stErr == nil {
						if st.ActiveRunID == "" || st.ActiveRunID == runID {
							st.ActiveRunID = ""
							st.ActivePhase = RolloverPhaseNone
							st.ActiveAttemptID = ""
							st.PendingSettlement = nil
							_ = saveTaskRolloverStateTx(ctx, tx, st, now)
						}
					}
					if evInt, evErr := emitSessionRolloverEventTx(ctx, tx, projectID, taskID, "", protocol.SessionRolloverEventPayload{
						RunID:      runID,
						Trigger:    trig,
						Status:     protocol.RolloverStatusInterrupted,
						Generation: targetGen,
						NodeID:     targetNodeID,
						UsedBefore: usedBefore,
						Reason:     "steered_by_user",
					}, now); evErr == nil {
						events = append(events, evInt)
					}
				} else if actRec.TriggerKind == protocol.TriggerRolloverRenew {
					var renewPayload map[string]any
					if actRec.TriggerPayloadJSON != "" {
						_ = json.Unmarshal([]byte(actRec.TriggerPayloadJSON), &renewPayload)
					}
					runID := stringField(renewPayload, "rolloverRunId")
					trig := protocol.SessionRolloverTrigger(stringField(renewPayload, "rolloverTrigger"))
					if !trig.IsValid() {
						trig = protocol.RolloverTriggerManual
					}
					targetGen := int(int64Field(renewPayload, "rolloverTargetGen"))
					targetNodeID := stringField(renewPayload, "rolloverTargetNodeId")
					var usedBefore *int64
					if ub := int64Field(renewPayload, "rolloverUsedBefore"); ub > 0 {
						usedBefore = &ub
					}
					fallbackHeader := ""
					if st, stErr := loadTaskRolloverStateTx(ctx, tx, taskID); stErr == nil {
						if st.PendingSwitch != nil {
							fallbackHeader = strings.TrimSpace(st.PendingSwitch.FallbackHeader)
							if runID == "" {
								runID = st.PendingSwitch.RunID
							}
							if st.PendingSwitch.Trigger.IsValid() {
								trig = st.PendingSwitch.Trigger
							}
							if targetGen <= 0 {
								targetGen = st.PendingSwitch.TargetGeneration
							}
							if targetNodeID == "" {
								targetNodeID = st.PendingSwitch.TargetNodeID
							}
							if usedBefore == nil && st.PendingSwitch.UsedBefore > 0 {
								v := st.PendingSwitch.UsedBefore
								usedBefore = &v
							}
						}
						st.ActiveRunID = ""
						st.ActivePhase = RolloverPhaseNone
						st.ActiveAttemptID = ""
						st.PendingSettlement = nil
						st.PendingSwitch = nil
						_ = saveTaskRolloverStateTx(ctx, tx, st, now)
					}
					_, _ = tx.ExecContext(ctx, `
						UPDATE agent_sessions
						SET locked = 1, runtime_state = 'dead', provider_session_id = NULL,
						    closed_at = COALESCE(closed_at, ?), last_activity_at = ?
						WHERE task_id = ?
					`, now, now, taskID)
					attachRolloverFallbackToQueuedInputTx(ctx, tx, taskID, inputID, fallbackHeader, now)
					if evInt, evErr := emitSessionRolloverEventTx(ctx, tx, projectID, taskID, "", protocol.SessionRolloverEventPayload{
						RunID:      runID,
						Trigger:    trig,
						Status:     protocol.RolloverStatusInterrupted,
						Generation: targetGen,
						NodeID:     targetNodeID,
						UsedBefore: usedBefore,
						Reason:     "steered_by_user",
					}, now); evErr == nil {
						events = append(events, evInt)
					}
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE tasks SET pending_queue_drain = 1, pending_steer_input_id = ?
					WHERE task_id = ?
				`, inputID, taskID); err != nil {
					return err
				}
			} else {
				if _, err := tx.ExecContext(ctx, `
					UPDATE attempts
					SET cancel_requested = 1, cancel_reason_kind = 'steer', steer_input_id = ?
					WHERE attempt_id = ?
				`, inputID, actRec.AttemptID); err != nil {
					return err
				}
				if err := recordRolloverCancelIntentTx(ctx, tx, taskID, actRec, "steer", inputID, now); err != nil {
					return err
				}
				actRec.CancelRequested = true
				actRec.CancelReasonKind = "steer"
				actRec.SteerInputID = inputID
				activeToCancel = &actRec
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
				"action":  "steered",
				"inputId": inputID,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		events = append(events, ev)
		return nil
	})
	return promoted, activeToCancel, events, err
}

// DispatchAnnotationsParams configures atomic open -> queued annotation dispatch.
type DispatchAnnotationsParams struct {
	TaskID                 string
	AnnotationIDs          []string
	Message                string
	MachineID              string
	Adapter                protocol.Adapter
	WorktreePath           string
	BaseSHA                string
	InputDeliveryID        string
	DesiredConfig          map[string]string
	ExplicitFullPermission bool
	RequiredResources      []string
	Anchor                 *protocol.ProjectAnchorConfig
	AnchorCapability       string
	ForceNewSession        bool
	VerifiedSite           bool
	VerifiedAttemptID      string
	LeaseTTLMs             int64
	ActorKind              protocol.ActorKind
	ActorID                string
}

// DispatchAnnotationsResult captures whether annotations launched a new Attempt or entered task_pending_inputs.
type DispatchAnnotationsResult struct {
	QueuedCount  int
	Attempt      *AttemptRecord
	PendingInput *protocol.PendingInput
	Events       []protocol.EventRecord
}

// DispatchAnnotations atomically transitions all specified open annotations to 'queued'
// (verifying RowsAffected == len(uniqueIDs) to block duplicate clicks), then either enqueues
// an annotation_batch into task_pending_inputs (if an active attempt exists) or starts a new Attempt
// (enforcing B11 needs_verification gate and freezing effective route/config per S2).
func (s *Store) DispatchAnnotations(ctx context.Context, p DispatchAnnotationsParams) (DispatchAnnotationsResult, error) {
	var res DispatchAnnotationsResult
	now := time.Now().UnixMilli()
	effActorKind := p.ActorKind
	if effActorKind == "" {
		effActorKind = protocol.ActorHuman
	}
	if p.ActorID == "" {
		p.ActorID = string(effActorKind)
	}
	annProv := protocol.InputProvenanceHumanAnnotation
	if effActorKind != protocol.ActorHuman {
		annProv = InferInputProvenance(effActorKind, p.ActorID, protocol.TriggerAnnotationBatch, nil, false, false, false, false)
		if annProv.IsTrustedHuman() {
			annProv = protocol.InputProvenanceSystem
		}
	}

	uniqueIDs := dedupeStrings(p.AnnotationIDs)
	if len(uniqueIDs) == 0 {
		return res, fmt.Errorf("%w: annotationIds is required", ErrInvalidInput)
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, taskStateStr string
		var activeAtt, latestDlv sql.NullString
		var archivedAt sql.NullInt64
		var prefAdapter, desiredCfgJSON, reqResJSON string
		err := tx.QueryRowContext(ctx, `
			SELECT project_id, state, active_attempt_id, latest_delivery_id, preferred_adapter, desired_config_json, required_resources, archived_at
			FROM tasks WHERE task_id = ?
		`, p.TaskID).Scan(&projectID, &taskStateStr, &activeAtt, &latestDlv, &prefAdapter, &desiredCfgJSON, &reqResJSON, &archivedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, p.TaskID)
		}
		if err != nil {
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, p.TaskID)
		}

		// B11: If task is idle, enforce needs_verification gate BEFORE transitioning annotations!
		var lastAtt *AttemptRecord
		if !activeAtt.Valid || activeAtt.String == "" {
			lastAtt, err = checkNeedsVerificationTx(ctx, tx, p.TaskID, p.VerifiedSite, p.VerifiedAttemptID)
			if err != nil {
				return err
			}
			if lastAtt != nil && lastAtt.State == protocol.AttemptNeedsVerification {
				if err := resetParentChildNotificationBackoffTx(ctx, tx, p.TaskID); err != nil {
					return err
				}
				if err := releaseQueuedAnnotationsTx(ctx, tx, lastAtt.AttemptID); err != nil {
					return err
				}
			}
		}

		placeholders := make([]string, len(uniqueIDs))
		args := make([]any, 0, len(uniqueIDs)+1)
		args = append(args, p.TaskID)
		for i, id := range uniqueIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		inList := strings.Join(placeholders, ",")

		// Atomic open -> queued guard: affected rows MUST strictly equal len(uniqueIDs)
		updRes, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE annotations
			SET status = 'queued'
			WHERE task_id = ? AND status = 'open' AND annotation_id IN (%s)
		`, inList), args...)
		if err != nil {
			return err
		}
		affected, _ := updRes.RowsAffected()
		if int(affected) != len(uniqueIDs) {
			return fmt.Errorf("%w: expected %d open annotations on task %s, matched %d", ErrConflict, len(uniqueIDs), p.TaskID, affected)
		}
		res.QueuedCount = int(affected)

		// Load annotations to build structured prompt
		anRows, err := tx.QueryContext(ctx, fmt.Sprintf(`
			SELECT annotation_id, project_id, task_id, delivery_id, source, external_key,
			       anchor_json, body, status, triggered_attempt_id, resolution_delivery_id,
			       resolution_note, created_at, resolved_at
			FROM annotations
			WHERE task_id = ? AND annotation_id IN (%s)
			ORDER BY created_at ASC
		`, inList), args...)
		if err != nil {
			return err
		}
		var anns []protocol.AnnotationView
		hasRyugi, hasDiff := false, false
		deliveryIDSet := map[string]bool{}
		deliveryIDs := []string{}
		for anRows.Next() {
			an, err := scanAnnotationView(anRows)
			if err != nil {
				anRows.Close()
				return err
			}
			if an.Source == protocol.AnnotationSourceRyugi {
				hasRyugi = true
			} else if an.Source == protocol.AnnotationSourceDiffDrawer {
				hasDiff = true
			}
			if an.DeliveryID != "" && !deliveryIDSet[an.DeliveryID] {
				deliveryIDSet[an.DeliveryID] = true
				deliveryIDs = append(deliveryIDs, an.DeliveryID)
			}
			anns = append(anns, an)
		}
		anRows.Close()

		prompt, annHumanSpans := buildAnnotationBatchPromptWithSpans(anns, p.Message)
		source := protocol.PendingSourceHuman
		if effActorKind != protocol.ActorHuman {
			switch effActorKind {
			case protocol.ActorPA:
				source = protocol.PendingSourcePA
			case protocol.ActorAgent:
				source = protocol.PendingSourceAgent
			default:
				source = protocol.PendingSourceSystem
			}
		} else if hasRyugi && !hasDiff {
			source = protocol.PendingSourceRyugi
		} else if hasDiff {
			source = protocol.PendingSourceDiffDrawer
		}

		prevAdapter := protocol.Adapter(prefAdapter)
		adapter := p.Adapter
		if adapter == "" {
			adapter = prevAdapter
		}
		desiredCfg := map[string]string{}
		if desiredCfgJSON != "" && (prevAdapter == "" || adapter == prevAdapter) {
			_ = json.Unmarshal([]byte(desiredCfgJSON), &desiredCfg)
			if protocol.IsFullBypassMode(desiredCfg["mode"]) {
				if protocol.IsAgyYoloMode(adapter, desiredCfg["mode"]) {
					desiredCfg["mode"] = "yolo"
				} else {
					delete(desiredCfg, "mode")
				}
			}
		}
		for k, v := range p.DesiredConfig {
			trimmed := strings.TrimSpace(v)
			if k == "mode" {
				if trimmed == "" {
					continue
				}
				if protocol.IsFullBypassMode(trimmed) && !p.ExplicitFullPermission && !protocol.IsAgyYoloMode(adapter, desiredCfg["mode"]) {
					continue
				}
				if protocol.IsAgyYoloMode(adapter, trimmed) {
					trimmed = "yolo"
				}
				desiredCfg[k] = trimmed
			} else if trimmed != "" {
				desiredCfg[k] = v
			}
		}
		if protocol.IsFullBypassMode(desiredCfg["mode"]) && !p.ExplicitFullPermission && !protocol.IsAgyYoloMode(adapter, desiredCfg["mode"]) {
			delete(desiredCfg, "mode")
		}
		reqResources := p.RequiredResources
		if reqResources == nil {
			reqResources = []string{}
			if reqResJSON != "" {
				_ = json.Unmarshal([]byte(reqResJSON), &reqResources)
			}
		}
		inputDlv := p.InputDeliveryID
		if inputDlv == "" && latestDlv.Valid {
			inputDlv = latestDlv.String
		}

		explicitFull := p.ExplicitFullPermission || protocol.IsAgyYoloMode(adapter, desiredCfg["mode"])
		payload := map[string]any{
			"annotationIds": uniqueIDs,
			"deliveryIds":   deliveryIDs,
			"prompt":        prompt,
			"message":       p.Message,
		}
		if explicitFull {
			payload["explicitFullPermission"] = true
		}
		annRoute := &PendingInputRoute{
			MachineID:              p.MachineID,
			Adapter:                adapter,
			DesiredConfig:          desiredCfg,
			ExplicitFullPermission: explicitFull,
			RequiredResources:      reqResources,
			WorktreePath:           p.WorktreePath,
			BaseSHA:                p.BaseSHA,
			InputDeliveryID:        inputDlv,
			AnchorCapability:       p.AnchorCapability,
			Anchor:                 p.Anchor,
			ForceNewSession:        p.ForceNewSession,
			ActorKind:              effActorKind,
			ActorID:                p.ActorID,
			InputProvenance:        annProv,
		}
		annRouteVal, err := marshalPendingInputRoute(annRoute)
		if err != nil {
			return err
		}

		roUnsettled := false
		waitingOnPipeline := false
		if !activeAtt.Valid || activeAtt.String == "" {
			if protocol.TaskState(taskStateStr) == protocol.TaskStateQueued {
				var wErr error
				waitingOnPipeline, wErr = hasActiveIncomingPipelineEdgeTx(ctx, tx, p.TaskID)
				if wErr != nil {
					return wErr
				}
			}
			if !waitingOnPipeline {
				if roSt, roErr := loadTaskRolloverStateTx(ctx, tx, p.TaskID); roErr != nil {
					return roErr
				} else if roSt.ActiveRunID != "" || roSt.PendingSettlement != nil {
					roUnsettled = true
				} else if !p.ForceNewSession && roSt.PendingSwitch != nil && projectID != protocol.PAProjectID && protocol.SessionAdapter(adapter).IsValid() {
					// P0 #2: Seal committed pendingSwitch right after Hub's pre-check; abort cleanly
					// (SQLite rolls back open->queued annotation update) so Hub enters lazy :renew!
					return fmt.Errorf("%w: task %s has staged rollover run %s", ErrRolloverPendingSwitch, p.TaskID, roSt.PendingSwitch.RunID)
				}
			}
		}

		if (activeAtt.Valid && activeAtt.String != "") || roUnsettled || waitingOnPipeline {
			// Task currently running / swarm_monitoring / unsettled rollover / waiting on pipeline -> queue into task_pending_inputs
			var nextPos int
			if err := reserveQueuePositionTx(ctx, tx, p.TaskID, false, &nextPos); err != nil {
				return err
			}
			payloadBytes, err := json.Marshal(payload)
			if err != nil {
				return err
			}
			inputID := newID("inp")
			bodySummary := fmt.Sprintf("批注包 (%d 条)", len(anns))
			if strings.TrimSpace(p.Message) != "" {
				bodySummary += ": " + strings.TrimSpace(p.Message)
			}
			_, err = tx.ExecContext(ctx, `
				INSERT INTO task_pending_inputs (
					input_id, task_id, project_id, kind, source, body, payload_json, route_json, position, state, created_at, updated_at
				) VALUES (?, ?, ?, 'annotation_batch', ?, ?, ?, ?, ?, 'queued', ?, ?)
			`, inputID, p.TaskID, projectID, string(source), bodySummary, string(payloadBytes), annRouteVal, nextPos, now, now)
			if err != nil {
				return err
			}
			if roUnsettled && !waitingOnPipeline {
				if _, err := tx.ExecContext(ctx, `
					UPDATE tasks SET pending_queue_drain = 1
					WHERE task_id = ? AND active_attempt_id IS NULL
				`, p.TaskID); err != nil {
					return err
				}
			}
			ev, err := insertEventTx(ctx, tx, eventInsert{
				StreamID:   "task:" + p.TaskID,
				ProjectID:  projectID,
				TaskID:     p.TaskID,
				ActorKind:  effActorKind,
				ActorID:    p.ActorID,
				Kind:       protocol.EventQueueUpdated,
				Visibility: protocol.VisibilityTimeline,
				Payload: map[string]any{
					"action":        "annotation_batch_queued",
					"inputId":       inputID,
					"annotationIds": uniqueIDs,
					"deliveryIds":   deliveryIDs,
				},
				CreatedAt: now,
			})
			if err != nil {
				return err
			}
			res.Events = append(res.Events, ev)
			if effActorKind == protocol.ActorHuman {
				if err := upsertHumanParticipatedTaskTx(ctx, tx, p.TaskID, now); err != nil {
					return err
				}
			}
			if rec, rErr := recordContextInputTx(ctx, tx, recordContextInputTxParams{
				InputID:            inputID,
				TaskID:             p.TaskID,
				ActorKind:          effActorKind,
				ActorID:            p.ActorID,
				Provenance:         annProv,
				RawBody:            prompt,
				ExplicitHumanSpans: annHumanSpans,
				CreatedAt:          now,
			}); rErr != nil {
				return rErr
			} else if effActorKind == protocol.ActorHuman && annProv.IsTrustedHuman() && rec.HasVerifiedHuman {
				if _, pErr := promoteWorkerToInteractiveTx(ctx, tx, p.TaskID, rec.InputID, now); pErr != nil {
					return pErr
				}
			}
			res.PendingInput = &protocol.PendingInput{
				InputID:   inputID,
				TaskID:    p.TaskID,
				ProjectID: projectID,
				Kind:      protocol.PendingInputAnnotationBatch,
				Source:    source,
				Body:      bodySummary,
				Payload:   payload,
				Position:  nextPos,
				State:     protocol.PendingInputQueued,
				CreatedAt: now,
				UpdatedAt: now,
			}
			return nil
		}

		if lastAtt != nil {
			_, _ = tx.ExecContext(ctx, `
				UPDATE inbox_items SET state = 'resolved', resolved_at = ?, updated_at = ?
				WHERE inbox_id = ? AND state = 'open'
			`, now, now, "inb:blk:"+lastAtt.AttemptID)
			if lastAtt.State == protocol.AttemptNeedsVerification {
				payload["verifiedAttemptId"] = lastAtt.AttemptID
			}
		}

		// Task is idle -> start new Attempt immediately and bind triggered_attempt_id
		att, evAtt, err := createAttemptInTx(ctx, tx, createAttemptTxParams{
			TaskID:            p.TaskID,
			ProjectID:         projectID,
			MachineID:         p.MachineID,
			Adapter:           adapter,
			TriggerKind:       protocol.TriggerAnnotationBatch,
			TriggerPayload:    payload,
			Prompt:            prompt,
			WorktreePath:      p.WorktreePath,
			BaseSHA:           p.BaseSHA,
			InputDeliveryID:   inputDlv,
			DesiredConfig:     desiredCfg,
			RequiredResources: reqResources,
			Anchor:            p.Anchor,
			AnchorCapability:  p.AnchorCapability,
			ForceNewSession:   p.ForceNewSession,
			LeaseTTLMs:        p.LeaseTTLMs,
			ActorKind:         effActorKind,
			ActorID:           p.ActorID,
			Now:               now,
		})
		if err != nil {
			return err
		}

		bindArgs := make([]any, 0, len(uniqueIDs)+2)
		bindArgs = append(bindArgs, att.AttemptID, p.TaskID)
		for _, id := range uniqueIDs {
			bindArgs = append(bindArgs, id)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE annotations SET triggered_attempt_id = ?
			WHERE task_id = ? AND annotation_id IN (%s)
		`, inList), bindArgs...); err != nil {
			return err
		}

		// S6: Emit queue.updated with deliveryIds so open delivery drawers refresh queued annotation state immediately.
		evQ, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + p.TaskID,
			ProjectID:  projectID,
			TaskID:     p.TaskID,
			AttemptID:  att.AttemptID,
			ActorKind:  effActorKind,
			ActorID:    p.ActorID,
			Kind:       protocol.EventQueueUpdated,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"action":              "annotation_batch_dispatched",
				"dispatchedAttemptId": att.AttemptID,
				"annotationIds":       uniqueIDs,
				"deliveryIds":         deliveryIDs,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		if effActorKind == protocol.ActorHuman {
			if err := upsertHumanParticipatedTaskTx(ctx, tx, p.TaskID, now); err != nil {
				return err
			}
		}
		if rec, rErr := recordContextInputTx(ctx, tx, recordContextInputTxParams{
			TaskID:             p.TaskID,
			AttemptID:          att.AttemptID,
			ActorKind:          effActorKind,
			ActorID:            p.ActorID,
			Provenance:         annProv,
			RawBody:            prompt,
			ExplicitHumanSpans: annHumanSpans,
			CreatedAt:          now,
		}); rErr != nil {
			return rErr
		} else if effActorKind == protocol.ActorHuman && annProv.IsTrustedHuman() && rec.HasVerifiedHuman {
			if _, pErr := promoteWorkerToInteractiveTx(ctx, tx, p.TaskID, rec.InputID, now); pErr != nil {
				return pErr
			}
		}

		res.Attempt = &att
		res.Events = append(res.Events, evQ, evAtt)
		return nil
	})
	return res, err
}

// PeekNextPendingInput returns the next queued input (honoring preferredInputID when present)
// together with its server-persisted routing metadata without mutating queue state.
func (s *Store) PeekNextPendingInput(ctx context.Context, taskID, preferredInputID string) (*protocol.PendingInput, *PendingInputRoute, error) {
	var outPI *protocol.PendingInput
	var outRoute *PendingInputRoute
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		if strings.TrimSpace(preferredInputID) != "" {
			row := tx.QueryRowContext(ctx, `
				SELECT input_id, task_id, project_id, kind, source, body, payload_json, route_json, position, state, created_at, updated_at, dispatched_attempt_id
				FROM task_pending_inputs
				WHERE task_id = ? AND input_id = ? AND state = 'queued'
			`, taskID, preferredInputID)
			cand, rr, err := scanPendingInputWithRoute(row)
			if err == nil {
				outPI = &cand
				outRoute = parsePendingInputRoute(rr)
				return nil
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		row := tx.QueryRowContext(ctx, `
			SELECT input_id, task_id, project_id, kind, source, body, payload_json, route_json, position, state, created_at, updated_at, dispatched_attempt_id
			FROM task_pending_inputs
			WHERE task_id = ? AND state = 'queued'
			ORDER BY position ASC, created_at ASC
			LIMIT 1
		`, taskID)
		cand, rr, err := scanPendingInputWithRoute(row)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		outPI = &cand
		outRoute = parsePendingInputRoute(rr)
		return nil
	})
	return outPI, outRoute, err
}

// ClearPendingQueueDrain clears a stale pending_queue_drain marker when no queued items remain.
func (s *Store) ClearPendingQueueDrain(ctx context.Context, taskID string) error {
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE tasks SET pending_queue_drain = 0, pending_steer_input_id = NULL
			WHERE task_id = ?
		`, taskID)
		return err
	})
}

// RecordPendingQueueBlocked records a visible blocking reason when the head queued input
// cannot resolve any valid execution route/location, and clears pending_queue_drain so the
// maintenance scanner does not spin silently forever.
func (s *Store) RecordPendingQueueBlocked(ctx context.Context, taskID, inputID, reason string) (*protocol.EventRecord, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "排队输入无法出队：缺少可用的执行目录或设备路由"
	}
	now := time.Now().UnixMilli()
	var emitted *protocol.EventRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		var activeAtt sql.NullString
		var archivedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `
			SELECT project_id, active_attempt_id, archived_at FROM tasks WHERE task_id = ?
		`, taskID).Scan(&projectID, &activeAtt, &archivedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		if archivedAt.Valid {
			_, _ = tx.ExecContext(ctx, `UPDATE tasks SET pending_queue_drain = 0, pending_steer_input_id = NULL WHERE task_id = ?`, taskID)
			return nil
		}
		if !activeAtt.Valid || strings.TrimSpace(activeAtt.String) == "" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks
				SET state = ?, waiting_reason = ?, pending_queue_drain = 0, pending_steer_input_id = NULL, version = version + 1, updated_at = ?
				WHERE task_id = ?
			`, string(protocol.TaskStateWaitingResource), reason, now, taskID); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET pending_queue_drain = 0, pending_steer_input_id = NULL WHERE task_id = ?
			`, taskID); err != nil {
				return err
			}
		}
		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    "queue-dispatcher",
			Kind:       protocol.EventQueueUpdated,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"action":  "dispatch_blocked",
				"inputId": strings.TrimSpace(inputID),
				"reason":  reason,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		if err := touchHumanParticipatedEventTx(ctx, tx, taskID, ev.Seq, "排队受阻: "+reason); err != nil {
			return err
		}
		emitted = &ev
		return nil
	})
	return emitted, err
}

// RecoverIdleBlockedTask restores an idle waiting_resource task to in_review and clears waiting_reason
// once its pending input queue has been emptied (e.g. after deleting a blocked queue head).
func (s *Store) RecoverIdleBlockedTask(ctx context.Context, taskID string) (*protocol.EventRecord, error) {
	now := time.Now().UnixMilli()
	var emitted *protocol.EventRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, state string
		var activeAtt sql.NullString
		var archivedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, `
			SELECT project_id, state, active_attempt_id, archived_at FROM tasks WHERE task_id = ?
		`, taskID).Scan(&projectID, &state, &activeAtt, &archivedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if archivedAt.Valid || (activeAtt.Valid && strings.TrimSpace(activeAtt.String) != "") || protocol.TaskState(state) != protocol.TaskStateWaitingResource {
			return nil
		}
		var queuedCount int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_pending_inputs WHERE task_id = ? AND state = 'queued'`, taskID).Scan(&queuedCount); err != nil {
			return err
		}
		if queuedCount > 0 {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET state = ?, waiting_reason = NULL, pending_queue_drain = 0, pending_steer_input_id = NULL, version = version + 1, updated_at = ?
			WHERE task_id = ?
		`, string(protocol.TaskStateInReview), now, taskID); err != nil {
			return err
		}
		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    "queue-dispatcher",
			Kind:       protocol.EventTaskStateChanged,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"state": string(protocol.TaskStateInReview),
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

// ConsumeNextPendingInputParams configures automatic queue pop after an Attempt completes.
type ConsumeNextPendingInputParams struct {
	TaskID                 string
	PreferredInputID       string
	MachineID              string
	Adapter                protocol.Adapter
	PartID                 string
	LocationID             string
	Isolation              protocol.LocationIsolation
	RouteExplicit          bool
	WorktreePath           string
	BaseSHA                string
	InputDeliveryID        string
	DesiredConfig          map[string]string
	ExplicitFullPermission bool
	RequiredResources      []string
	Anchor                 *protocol.ProjectAnchorConfig
	AnchorCapability       string
	LeaseTTLMs             int64
	// ValidateRoute runs inside the BEGIN IMMEDIATE transaction against the FINAL resolved route
	// (including any server-stored route_json overrides) before creating the Attempt (NEW-1).
	ValidateRoute func(machineID string, adapter protocol.Adapter, anchor *protocol.ProjectAnchorConfig, actorKind protocol.ActorKind) error
}

// ConsumeNextPendingInput atomically pops the head (or preferred steered) queued item from task_pending_inputs,
// creates a new leased Attempt, marks the input 'dispatched', and binds any queued annotations.
// Returns (nil, nil, nil, nil) if no queued input exists, task already has an active attempt,
// or the latest attempt is in needs_verification (B11).
func (s *Store) ConsumeNextPendingInput(ctx context.Context, p ConsumeNextPendingInputParams) (*protocol.PendingInput, *AttemptRecord, []protocol.EventRecord, error) {
	var consumed *protocol.PendingInput
	var createdAtt *AttemptRecord
	var events []protocol.EventRecord
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, taskStateStr, prefAdapter, desiredCfgJSON, reqResJSON string
		var activeAtt, latestDlv sql.NullString
		var archivedAt sql.NullInt64
		err := tx.QueryRowContext(ctx, `
			SELECT project_id, state, active_attempt_id, latest_delivery_id, preferred_adapter, desired_config_json, required_resources, archived_at
			FROM tasks WHERE task_id = ?
		`, p.TaskID).Scan(&projectID, &taskStateStr, &activeAtt, &latestDlv, &prefAdapter, &desiredCfgJSON, &reqResJSON, &archivedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, p.TaskID)
		}
		if err != nil {
			return err
		}
		if archivedAt.Valid {
			_, _ = tx.ExecContext(ctx, `UPDATE tasks SET pending_queue_drain = 0, pending_steer_input_id = NULL WHERE task_id = ?`, p.TaskID)
			return nil
		}
		if activeAtt.Valid && activeAtt.String != "" {
			return nil
		}
		if protocol.TaskState(taskStateStr) == protocol.TaskStateQueued {
			if waitingPipe, wErr := hasActiveIncomingPipelineEdgeTx(ctx, tx, p.TaskID); wErr != nil {
				return wErr
			} else if waitingPipe {
				_, _ = tx.ExecContext(ctx, `UPDATE tasks SET pending_queue_drain = 0, pending_steer_input_id = NULL WHERE task_id = ?`, p.TaskID)
				return nil
			}
		}

		// P0 #2 Rollover Settlement Barrier: wait until active rollover / PendingSettlement settles
		// before consuming queued inputs (leaving pending_queue_drain intact).
		if roSt, roErr := loadTaskRolloverStateTx(ctx, tx, p.TaskID); roErr != nil {
			return roErr
		} else if roSt.ActiveRunID != "" || roSt.PendingSettlement != nil {
			return nil
		}

		// B11: NEVER auto-consume pending queue when previous attempt requires human site verification!
		if _, err := checkNeedsVerificationTx(ctx, tx, p.TaskID, false, ""); err != nil {
			if errors.Is(err, ErrVerificationRequired) {
				_, _ = tx.ExecContext(ctx, `UPDATE tasks SET pending_queue_drain = 0, pending_steer_input_id = NULL WHERE task_id = ?`, p.TaskID)
				return nil
			}
			return err
		}

		var pi protocol.PendingInput
		var routeRaw sql.NullString
		found := false
		if strings.TrimSpace(p.PreferredInputID) != "" {
			row := tx.QueryRowContext(ctx, `
				SELECT input_id, task_id, project_id, kind, source, body, payload_json, route_json, position, state, created_at, updated_at, dispatched_attempt_id
				FROM task_pending_inputs
				WHERE task_id = ? AND input_id = ? AND state = 'queued'
			`, p.TaskID, p.PreferredInputID)
			cand, rr, err := scanPendingInputWithRoute(row)
			if err == nil {
				pi = cand
				routeRaw = rr
				found = true
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if !found {
			row := tx.QueryRowContext(ctx, `
				SELECT input_id, task_id, project_id, kind, source, body, payload_json, route_json, position, state, created_at, updated_at, dispatched_attempt_id
				FROM task_pending_inputs
				WHERE task_id = ? AND state = 'queued'
				ORDER BY position ASC, created_at ASC
				LIMIT 1
			`, p.TaskID)
			cand, rr, err := scanPendingInputWithRoute(row)
			if errors.Is(err, sql.ErrNoRows) {
				// Queue is empty -> clear durable drain marker (B9)
				_, _ = tx.ExecContext(ctx, `UPDATE tasks SET pending_queue_drain = 0, pending_steer_input_id = NULL WHERE task_id = ?`, p.TaskID)
				return nil
			}
			if err != nil {
				return err
			}
			pi = cand
			routeRaw = rr
		}

		triggerKind := protocol.TriggerFollowup
		if pi.Kind == protocol.PendingInputAnnotationBatch {
			triggerKind = protocol.TriggerAnnotationBatch
		}
		prompt := pi.Body
		if rawPrompt, ok := pi.Payload["prompt"].(string); ok && strings.TrimSpace(rawPrompt) != "" {
			prompt = rawPrompt
		}

		// NEW-1: Read routing overrides STRICTLY from server-written route_json, NEVER from user-editable payload_json!
		// Dequeuing a queued item MUST NEVER mutate tasks.desired_config_json / preferred_adapter (never rewind newer defaults).
		rt := parsePendingInputRoute(routeRaw)
		machineID := p.MachineID
		adapter := p.Adapter
		partID := p.PartID
		locationID := p.LocationID
		isolation := p.Isolation
		routeExplicit := p.RouteExplicit
		reqResources := p.RequiredResources
		if reqResources == nil {
			reqResources = []string{}
			if reqResJSON != "" {
				_ = json.Unmarshal([]byte(reqResJSON), &reqResources)
			}
		}
		worktreePath := p.WorktreePath
		baseSHA := p.BaseSHA
		inputDlv := p.InputDeliveryID
		anchorCap := p.AnchorCapability
		anchor := p.Anchor
		forceNewSession := false
		actorKind := protocol.ActorHuman
		switch pi.Source {
		case protocol.PendingSourcePA:
			actorKind = protocol.ActorPA
		case protocol.PendingSourceAgent:
			actorKind = protocol.ActorAgent
		case protocol.PendingSourceSystem:
			actorKind = protocol.ActorSystem
		}

		if rt != nil {
			if rt.MachineID != "" {
				machineID = rt.MachineID
			}
			if rt.Adapter != "" {
				adapter = rt.Adapter
			}
			if rt.PartID != "" {
				partID = rt.PartID
			}
			if rt.LocationID != "" {
				locationID = rt.LocationID
			}
			if rt.Isolation != "" {
				isolation = rt.Isolation
			}
			if rt.RouteExplicit {
				routeExplicit = true
				partID = rt.PartID
				locationID = rt.LocationID
			}
			if rt.RequiredResources != nil {
				reqResources = rt.RequiredResources
			}
			if rt.WorktreePath != "" {
				worktreePath = rt.WorktreePath
			}
			if rt.BaseSHA != "" {
				baseSHA = rt.BaseSHA
			}
			if rt.InputDeliveryID != "" {
				inputDlv = rt.InputDeliveryID
			}
			if rt.AnchorCapability != "" {
				anchorCap = rt.AnchorCapability
			}
			if rt.Anchor != nil {
				anchor = rt.Anchor
			}
			forceNewSession = rt.ForceNewSession
			if rt.TriggerKind != "" && rt.TriggerKind.IsValid() && pi.Kind != protocol.PendingInputAnnotationBatch {
				triggerKind = rt.TriggerKind
			}
			if rt.ActorKind != "" {
				actorKind = rt.ActorKind
			}
		}
		if adapter == "" {
			adapter = protocol.Adapter(prefAdapter)
		}

		desiredCfg := map[string]string{}
		if rt != nil && rt.DesiredConfig != nil {
			// The route freezes the submitted choices, even if the queue is reordered.
			maps.Copy(desiredCfg, p.DesiredConfig)
			maps.Copy(desiredCfg, rt.DesiredConfig)
			if protocol.IsFullBypassMode(desiredCfg["mode"]) {
				if protocol.IsAgyYoloMode(adapter, desiredCfg["mode"]) {
					desiredCfg["mode"] = "yolo"
				} else if !rt.ExplicitFullPermission {
					delete(desiredCfg, "mode") // legacy queue snapshot
				}
			}
		} else {
			if desiredCfgJSON != "" && (prefAdapter == "" || adapter == protocol.Adapter(prefAdapter)) {
				_ = json.Unmarshal([]byte(desiredCfgJSON), &desiredCfg)
				if protocol.IsFullBypassMode(desiredCfg["mode"]) {
					if protocol.IsAgyYoloMode(adapter, desiredCfg["mode"]) {
						desiredCfg["mode"] = "yolo"
					} else {
						delete(desiredCfg, "mode")
					}
				}
			}
			for k, v := range p.DesiredConfig {
				trimmed := strings.TrimSpace(v)
				if k == "mode" {
					if trimmed == "" {
						continue
					}
					if protocol.IsFullBypassMode(trimmed) && !p.ExplicitFullPermission && !protocol.IsAgyYoloMode(adapter, desiredCfg["mode"]) {
						continue
					}
					if protocol.IsAgyYoloMode(adapter, trimmed) {
						trimmed = "yolo"
					}
					desiredCfg[k] = trimmed
				} else if trimmed != "" {
					desiredCfg[k] = v
				}
			}
		}
		// NEW-2: Normal queued followups leave rt.InputDeliveryID empty so latest formal delivery (e.g. D2) is resolved HERE!
		if inputDlv == "" && latestDlv.Valid {
			inputDlv = latestDlv.String
		}

		// NEW-1: Re-validate FINAL resolved route (principal guard + implemented adapter + anchor/machine check).
		if p.ValidateRoute != nil {
			if err := p.ValidateRoute(machineID, adapter, anchor, actorKind); err != nil {
				return err
			}
		}

		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET pending_queue_drain = 0, pending_steer_input_id = NULL WHERE task_id = ?`, p.TaskID); err != nil {
			return err
		}

		triggerPayload := sanitizeUserPendingPayload(pi.Payload)
		triggerPayload["initiatorActorKind"] = string(actorKind)
		if pi.Source != "" {
			triggerPayload["initiatorSource"] = string(pi.Source)
		}
		if (rt != nil && rt.ExplicitFullPermission) || (rt == nil && p.ExplicitFullPermission) || protocol.IsAgyYoloMode(adapter, desiredCfg["mode"]) {
			triggerPayload["explicitFullPermission"] = true
		}
		if rt != nil && rt.PreserveWorktree {
			triggerPayload["preserveWorktree"] = true
		}
		if rt != nil && strings.TrimSpace(rt.RolloverFallbackHeader) != "" {
			triggerPayload["rolloverFallbackHeader"] = strings.TrimSpace(rt.RolloverFallbackHeader)
			triggerPayload["forceNewProviderSession"] = true
			forceNewSession = true
		}

		att, evAtt, err := createAttemptInTx(ctx, tx, createAttemptTxParams{
			TaskID:            p.TaskID,
			ProjectID:         projectID,
			MachineID:         machineID,
			Adapter:           adapter,
			PartID:            partID,
			LocationID:        locationID,
			Isolation:         isolation,
			RouteExplicit:     routeExplicit,
			TriggerKind:       triggerKind,
			TriggerPayload:    triggerPayload,
			Prompt:            prompt,
			WorktreePath:      worktreePath,
			BaseSHA:           baseSHA,
			InputDeliveryID:   inputDlv,
			DesiredConfig:     desiredCfg,
			RequiredResources: reqResources,
			Anchor:            anchor,
			AnchorCapability:  anchorCap,
			ForceNewSession:   forceNewSession,
			LeaseTTLMs:        p.LeaseTTLMs,
			ActorKind:         protocol.ActorSystem,
			ActorID:           "queue-dispatcher",
			Now:               now,
		})
		if err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE task_pending_inputs
			SET state = 'dispatched', dispatched_attempt_id = ?, updated_at = ?
			WHERE input_id = ?
		`, att.AttemptID, now, pi.InputID); err != nil {
			return err
		}
		consumedProv := protocol.InputProvenanceKind("")
		consumedActorID := string(actorKind)
		if rt != nil {
			consumedProv = rt.InputProvenance
			if strings.TrimSpace(rt.ActorID) != "" {
				consumedActorID = rt.ActorID
			}
		}
		if !consumedProv.IsValid() {
			if pi.Kind == protocol.PendingInputAnnotationBatch && actorKind == protocol.ActorHuman {
				consumedProv = protocol.InputProvenanceHumanAnnotation
			} else {
				consumedProv = InferInputProvenance(actorKind, consumedActorID, triggerKind, triggerPayload, false, false, false, false)
			}
		}
		if strings.TrimSpace(prompt) != "" {
			if _, rErr := recordContextInputTx(ctx, tx, recordContextInputTxParams{
				InputID:       pi.InputID,
				TaskID:        p.TaskID,
				AttemptID:     att.AttemptID,
				ActorKind:     actorKind,
				ActorID:       consumedActorID,
				Provenance:    consumedProv,
				RawBody:       prompt,
				CreatedAt:     now,
				MaybeExisting: true,
			}); rErr != nil {
				return rErr
			}
		}
		if err := syncReviewGateReviseAttemptOnCreateTx(ctx, tx, p.TaskID, pi.InputID, att.AttemptID, now); err != nil {
			return err
		}

		// If annotation_batch, bind triggered_attempt_id on the queued annotations
		var affectedDeliveryIDs []string
		if pi.Kind == protocol.PendingInputAnnotationBatch {
			if annIDs := extractStringSlice(pi.Payload, "annotationIds"); len(annIDs) > 0 {
				affectedDeliveryIDs, _ = lookupAnnotationDeliveryIDsTx(ctx, tx, p.TaskID, annIDs)
				placeholders := make([]string, len(annIDs))
				args := make([]any, 0, len(annIDs)+2)
				args = append(args, att.AttemptID, p.TaskID)
				for i, id := range annIDs {
					placeholders[i] = "?"
					args = append(args, id)
				}
				_, err := tx.ExecContext(ctx, fmt.Sprintf(`
					UPDATE annotations SET triggered_attempt_id = ?
					WHERE task_id = ? AND status = 'queued' AND annotation_id IN (%s)
				`, strings.Join(placeholders, ",")), args...)
				if err != nil {
					return err
				}
			}
		}

		evQPayload := map[string]any{
			"action":              "dispatched",
			"inputId":             pi.InputID,
			"dispatchedAttemptId": att.AttemptID,
		}
		if fromTaskID := stringField(triggerPayload, "delegatedFromTaskId"); fromTaskID != "" {
			evQPayload["delegatedFromTaskId"] = fromTaskID
		}
		if rel := stringField(triggerPayload, "delegatedRelation"); rel != "" {
			evQPayload["delegatedRelation"] = rel
		}
		if len(affectedDeliveryIDs) > 0 {
			evQPayload["deliveryIds"] = affectedDeliveryIDs
		}
		evQ, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + p.TaskID,
			ProjectID:  projectID,
			TaskID:     p.TaskID,
			AttemptID:  att.AttemptID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    "queue-dispatcher",
			Kind:       protocol.EventQueueUpdated,
			Visibility: protocol.VisibilityTimeline,
			Payload:    evQPayload,
			CreatedAt:  now,
		})
		if err != nil {
			return err
		}

		// B16: If this queued input originated from a board @mention, mark that board message consumed now.
		if bmID := stringField(pi.Payload, "boardMessageId"); bmID != "" {
			bmTaskID := stringField(pi.Payload, "boardTaskId")
			if bmTaskID == "" {
				bmTaskID = p.TaskID
			}
			bmMember := stringField(pi.Payload, "boardMemberName")
			bmWorkerID := stringField(pi.Payload, "boardWorkerTaskId")
			if bmWorkerID == "" && p.TaskID != bmTaskID {
				bmWorkerID = p.TaskID
			}
			bmSeq := int64Field(pi.Payload, "boardSeq")
			if evBM, err := markBoardMessageConsumedTx(ctx, tx, bmTaskID, bmID, bmSeq, bmMember, bmWorkerID, now); err == nil && evBM != nil {
				events = append(events, *evBM)
			}
		}

		pi.State = protocol.PendingInputDispatched
		pi.DispatchedAttemptID = att.AttemptID
		pi.UpdatedAt = now
		consumed = &pi
		createdAtt = &att
		events = append(events, evQ, evAtt)
		return nil
	})
	return consumed, createdAtt, events, err
}

func buildAnnotationBatchPrompt(anns []protocol.AnnotationView, extraMessage string) string {
	prompt, _ := buildAnnotationBatchPromptWithSpans(anns, extraMessage)
	return prompt
}

func buildAnnotationBatchPromptWithSpans(anns []protocol.AnnotationView, extraMessage string) (string, []byteSpan) {
	var b strings.Builder
	var spans []byteSpan
	b.WriteString("请逐条处理以下审阅批注，并在完成后运行 `h8o deliver --summary \"...\" --final`：\n")
	if msg := strings.TrimSpace(extraMessage); msg != "" {
		b.WriteString("\n补充说明: ")
		start := b.Len()
		b.WriteString(msg)
		end := b.Len()
		spans = append(spans, byteSpan{start: start, end: end, kind: protocol.InputPartHuman})
		b.WriteString("\n")
	}
	for i, an := range anns {
		loc := ""
		if an.Anchor.Path != "" {
			loc = fmt.Sprintf("%s:%d-%d", an.Anchor.Path, an.Anchor.StartLine, an.Anchor.EndLine)
		} else if an.Anchor.Artifact != "" {
			loc = fmt.Sprintf("%s (%s)", an.Anchor.Artifact, an.Anchor.Section)
		}
		fmt.Fprintf(&b, "\n%d. [%s] %s\n   批注: ", i+1, an.Source, loc)
		start := b.Len()
		b.WriteString(an.Body)
		end := b.Len()
		if end > start {
			spans = append(spans, byteSpan{start: start, end: end, kind: protocol.InputPartHuman})
		}
		b.WriteString("\n")
	}
	return b.String(), spans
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

		if _, err := tx.ExecContext(ctx, `
			UPDATE task_pending_inputs SET state = 'cancelled', updated_at = ?
			WHERE input_id = ?
		`, now, inputID); err != nil {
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
