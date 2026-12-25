package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"maps"
	"strings"
	"time"
)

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
			InputDeliveryID:        p.InputDeliveryID,
			PinnedInputDelivery:    p.InputDeliveryID != "",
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
				if err := advanceHumanAckSeqTx(ctx, tx, p.TaskID, ev.Seq); err != nil {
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
			PinInputDelivery:  p.InputDeliveryID != "",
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
			if err := advanceHumanAckSeqTx(ctx, tx, p.TaskID, evQ.Seq); err != nil {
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
			// Legacy annotation routes can carry the latest ID
			// observed at enqueue time without an explicit pin.
			if rt.InputDeliveryID != "" && (pi.Kind != protocol.PendingInputAnnotationBatch || rt.PinnedInputDelivery) {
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
		// Resolve implicit followups and annotations only after the prior turn settles.
		pinned := inputDlv != ""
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
			PinInputDelivery:  pinned,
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
