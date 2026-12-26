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

// StartRolloverRenewParams configures Form B lazy :renew while atomically holding a user turn.
type StartRolloverRenewParams struct {
	TaskID                 string
	ExistingHeldInputID    string
	HoldFollowup           *SubmitFollowupParams
	HoldAnnotations        *DispatchAnnotationsParams
	MachineID              string
	Adapter                protocol.Adapter
	PartID                 string
	LocationID             string
	Isolation              protocol.LocationIsolation
	RouteExplicit          bool
	DesiredConfig          map[string]string
	ExplicitFullPermission bool
	RequiredResources      []string
	Anchor                 *protocol.ProjectAnchorConfig
	AnchorCapability       string
	LeaseTTLMs             int64
	HandoffPromptOverride  string
	FallbackHeaderOverride string
}

// StartRolloverRenewResult returns the hidden :renew attempt, held PendingInput (if newly inserted),
// locked prior agent sessions to close on runners, and all emitted events.
type StartRolloverRenewResult struct {
	Started                 bool
	BusWakeAlreadyDelivered bool
	Task                    protocol.TaskSummary
	RenewAttempt            *AttemptRecord
	HeldInput               *protocol.PendingInput
	QueuedAnnCount          int
	ClosedSessions          []AgentSessionRecord
	Events                  []protocol.EventRecord
}

// StartRolloverRenew atomically transitions a task with pendingSwitch into Form B lazy :renew:
// 1. Verifies task is idle and pendingSwitch is staged with no active_run_id or pendingSettlement.
// 2. Optionally holds the incoming user followup or annotation batch at position 1 in task_pending_inputs.
// 3. Locks & clears all prior agent_sessions for taskID (Lody Hard Trap #1).
// 4. Creates a hidden rollover_renew attempt on a fresh wb_session_id (reusing worktree ONLY on matching machine/location).
// 5. Emits session.rollover(switching).
// If task is busy or has no pendingSwitch (race), returns Started=false without error so caller can proceed normally.
func (s *Store) StartRolloverRenew(ctx context.Context, p StartRolloverRenewParams) (StartRolloverRenewResult, error) {
	var res StartRolloverRenewResult
	now := time.Now().UnixMilli()
	if p.LeaseTTLMs <= 0 {
		p.LeaseTTLMs = 45000
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var busWakeReceipt BusWakeReceipt
		if p.HoldFollowup != nil {
			busWakeTicketID := stringField(p.HoldFollowup.PayloadExtra, "busWakeTicketId")
			busWakeReceipt = BusWakeReceipt{
				TicketID:         busWakeTicketID,
				TaskID:           p.TaskID,
				ConsumedMsgIDs:   extractStringSlice(p.HoldFollowup.PayloadExtra, "busWakeConsumedMsgIds"),
				ConsumedFeedSeqs: extractInt64Slice(p.HoldFollowup.PayloadExtra, "busWakeConsumedFeedSeqs"),
				HasExplicitSet:   boolField(p.HoldFollowup.PayloadExtra, "busWakeHasExplicitSet"),
				RequeueRemaining: boolField(p.HoldFollowup.PayloadExtra, "busWakeRequeueRemaining"),
			}
			if busWakeTicketID != "" {
				if delivered, wErr := hasBusWakeReceiptTx(ctx, tx, busWakeTicketID); wErr != nil {
					return wErr
				} else if delivered {
					res.BusWakeAlreadyDelivered = true
					return nil
				}
			}
		}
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
			return fmt.Errorf("%w: task %s", ErrTaskArchived, p.TaskID)
		}
		requireIdle := p.HoldFollowup != nil && p.HoldFollowup.RequireIdleUncancelled
		if requireIdle && protocol.TaskState(taskStateStr) == protocol.TaskStateCancelled {
			return fmt.Errorf("%w: task %s", ErrTaskCancelled, p.TaskID)
		}
		if activeAtt.Valid && activeAtt.String != "" {
			if requireIdle {
				return fmt.Errorf("%w: task %s has active attempt %s", ErrTaskBusy, p.TaskID, activeAtt.String)
			}
			return nil
		}
		if requireIdle {
			var queuedCnt int
			if qErr := tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM task_pending_inputs WHERE task_id = ? AND state = 'queued'
			`, p.TaskID).Scan(&queuedCnt); qErr != nil {
				return qErr
			}
			if queuedCnt > 0 {
				return fmt.Errorf("%w: task %s has %d queued input(s)", ErrTaskBusy, p.TaskID, queuedCnt)
			}
		}

		st, err := loadTaskRolloverStateTx(ctx, tx, p.TaskID)
		if err != nil {
			return err
		}
		if st.ActiveRunID != "" || st.PendingSettlement != nil {
			if requireIdle {
				return fmt.Errorf("%w: task %s has active rollover run", ErrTaskBusy, p.TaskID)
			}
			return nil
		}
		if st.PendingSwitch == nil {
			return nil
		}
		pending := *st.PendingSwitch

		// Enforce needs_verification gate before starting renew if this was triggered by a direct user turn.
		var verifiedSite bool
		var verifiedAttemptID string
		if p.HoldFollowup != nil {
			verifiedSite = p.HoldFollowup.VerifiedSite
			verifiedAttemptID = p.HoldFollowup.VerifiedAttemptID
		} else if p.HoldAnnotations != nil {
			verifiedSite = p.HoldAnnotations.VerifiedSite
			verifiedAttemptID = p.HoldAnnotations.VerifiedAttemptID
		}
		lastAtt, err := checkNeedsVerificationTx(ctx, tx, p.TaskID, verifiedSite, verifiedAttemptID)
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

		heldInputID := strings.TrimSpace(p.ExistingHeldInputID)
		effectiveAdapter := p.Adapter
		if effectiveAdapter == "" {
			effectiveAdapter = protocol.Adapter(prefAdapter)
		}
		renewCfg := map[string]string{}
		explicitFull := p.ExplicitFullPermission

		// Hold incoming followup at position 1 inside the SAME transaction.
		if p.HoldFollowup != nil {
			fp := *p.HoldFollowup
			if fp.Mode == "" {
				fp.Mode = protocol.FollowupModeQueue
			}
			if fp.Source == "" {
				fp.Source = protocol.PendingSourceHuman
			}
			if fp.ActorKind == "" {
				fp.ActorKind = protocol.ActorHuman
			}
			if fp.ActorID == "" {
				fp.ActorID = string(fp.ActorKind)
			}
			prevAdp := protocol.Adapter(prefAdapter)
			adp := fp.Adapter
			if adp == "" {
				adp = prevAdp
			}
			effectiveAdapter = adp
			mergedCfg, err := followupConfigTx(ctx, tx, p.TaskID, prevAdp, desiredCfgJSON, fp.DesiredConfig, adp, fp.ExplicitFullPermission)
			if err != nil {
				return err
			}
			for k, v := range mergedCfg {
				renewCfg[k] = v
			}
			explicitFull = fp.ExplicitFullPermission || protocol.IsAgyYoloMode(adp, mergedCfg["mode"])

			reqResources := fp.RequiredResources
			if reqResources == nil {
				reqResources = []string{}
				if reqResJSON != "" {
					_ = json.Unmarshal([]byte(reqResJSON), &reqResources)
				}
			}
			if fp.ActorKind == protocol.ActorHuman {
				if _, err := tx.ExecContext(ctx, `
					UPDATE tasks SET auto_hop_count = 0, trace_id = ? WHERE task_id = ?
				`, newTraceID(), p.TaskID); err != nil {
					return err
				}
			} else if fp.PayloadExtra != nil {
				if _, hasHop := fp.PayloadExtra["busWakeAutoHopCount"]; hasHop {
					hopVal := int(int64Field(fp.PayloadExtra, "busWakeAutoHopCount"))
					if hopVal < 0 {
						hopVal = 0
					}
					traceVal := stringField(fp.PayloadExtra, "busWakeTraceId")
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
			userPayload := sanitizeUserPendingPayload(fp.PayloadExtra)
			delete(userPayload, "busWakeConsumedMsgIds")
			delete(userPayload, "busWakeConsumedFeedSeqs")
			delete(userPayload, "busWakeHasExplicitSet")
			delete(userPayload, "busWakeRequeueRemaining")
			userPayload["prompt"] = fp.Body
			userPayload["mode"] = fp.Mode
			followupProv := fp.InputProvenance
			if !followupProv.IsValid() {
				followupProv = InferInputProvenance(
					fp.ActorKind, fp.ActorID, fp.TriggerKind, fp.PayloadExtra,
					fp.RunnerParentGuard != nil, fp.ChildNotification != nil, fp.ReviewGateStepClear != nil, false,
				)
			}
			queuedRoute := &PendingInputRoute{
				MachineID:              fp.MachineID,
				Adapter:                adp,
				PartID:                 fp.PartID,
				LocationID:             fp.LocationID,
				Isolation:              fp.Isolation,
				RouteExplicit:          fp.RouteExplicit,
				DesiredConfig:          mergedCfg,
				ExplicitFullPermission: explicitFull,
				RequiredResources:      reqResources,
				WorktreePath:           fp.WorktreePath,
				BaseSHA:                fp.BaseSHA,
				InputDeliveryID:        fp.InputDeliveryID,
				AnchorCapability:       fp.AnchorCapability,
				Anchor:                 fp.Anchor,
				ForceNewSession:        false, // Reuse the brand-new session that :renew opens!
				DisableBusMirror:       fp.DisableBusMirror,
				TriggerKind:            fp.TriggerKind,
				ActorKind:              fp.ActorKind,
				ActorID:                fp.ActorID,
				InputProvenance:        followupProv,
			}
			routeVal, err := marshalPendingInputRoute(queuedRoute)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_pending_inputs SET position = position + 1, updated_at = ?
				WHERE task_id = ? AND state = 'queued'
			`, now, p.TaskID); err != nil {
				return err
			}
			if err := incrementPromptAttachmentBlobRefsTx(ctx, tx, userPayload); err != nil {
				return err
			}
			payloadBytes, err := json.Marshal(userPayload)
			if err != nil {
				return err
			}
			heldInputID = newID("inp")
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO task_pending_inputs (
					input_id, task_id, project_id, kind, source, body, payload_json, route_json, position, state, created_at, updated_at
				) VALUES (?, ?, ?, 'followup', ?, ?, ?, ?, 1, 'queued', ?, ?)
			`, heldInputID, p.TaskID, projectID, string(fp.Source), fp.Body, string(payloadBytes), routeVal, now, now); err != nil {
				return err
			}
			if rec, rErr := recordContextInputTx(ctx, tx, recordContextInputTxParams{
				InputID:    heldInputID,
				TaskID:     p.TaskID,
				ActorKind:  fp.ActorKind,
				ActorID:    fp.ActorID,
				Provenance: followupProv,
				RawBody:    fp.Body,
				CreatedAt:  now,
			}); rErr != nil {
				return rErr
			} else if fp.ActorKind == protocol.ActorHuman && followupProv.IsTrustedHuman() &&
				fp.RunnerParentGuard == nil && fp.ChildNotification == nil && fp.ReviewGateStepClear == nil &&
				(rec.HasVerifiedHuman || (fp.Adapter != "" && fp.Adapter != prevAdp) || (fp.DesiredConfig != nil && (strings.TrimSpace(fp.DesiredConfig["model"]) != "" || strings.TrimSpace(fp.DesiredConfig["effort"]) != ""))) {
				if _, pErr := promoteWorkerToInteractiveTx(ctx, tx, p.TaskID, rec.InputID, now); pErr != nil {
					return pErr
				}
			}
			evQ, err := insertEventTx(ctx, tx, eventInsert{
				StreamID:   "task:" + p.TaskID,
				ProjectID:  projectID,
				TaskID:     p.TaskID,
				ActorKind:  fp.ActorKind,
				ActorID:    fp.ActorID,
				Kind:       protocol.EventQueueUpdated,
				Visibility: protocol.VisibilityTimeline,
				Payload: map[string]any{
					"action":  "enqueued",
					"inputId": heldInputID,
					"kind":    protocol.PendingInputFollowup,
					"source":  fp.Source,
				},
				CreatedAt: now,
			})
			if err != nil {
				return err
			}
			res.Events = append(res.Events, evQ)
			res.HeldInput = &protocol.PendingInput{
				InputID:   heldInputID,
				TaskID:    p.TaskID,
				ProjectID: projectID,
				Kind:      protocol.PendingInputFollowup,
				Source:    fp.Source,
				Body:      fp.Body,
				Payload:   userPayload,
				Position:  1,
				State:     protocol.PendingInputQueued,
				CreatedAt: now,
				UpdatedAt: now,
			}
		} else if p.HoldAnnotations != nil {
			ap := *p.HoldAnnotations
			uniqueIDs := dedupeStrings(ap.AnnotationIDs)
			if len(uniqueIDs) == 0 {
				return fmt.Errorf("%w: annotationIds is required", ErrInvalidInput)
			}
			if ap.ActorID == "" {
				ap.ActorID = "human"
			}
			placeholders := make([]string, len(uniqueIDs))
			args := make([]any, 0, len(uniqueIDs)+1)
			args = append(args, p.TaskID)
			for i, id := range uniqueIDs {
				placeholders[i] = "?"
				args = append(args, id)
			}
			inList := strings.Join(placeholders, ",")
			updRes, err := tx.ExecContext(ctx, fmt.Sprintf(`
				UPDATE annotations SET status = 'queued'
				WHERE task_id = ? AND status = 'open' AND annotation_id IN (%s)
			`, inList), args...)
			if err != nil {
				return err
			}
			affected, _ := updRes.RowsAffected()
			if int(affected) != len(uniqueIDs) {
				return fmt.Errorf("%w: expected %d open annotations on task %s, matched %d", ErrConflict, len(uniqueIDs), p.TaskID, affected)
			}
			res.QueuedAnnCount = int(affected)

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

			prompt, annHumanSpans := buildAnnotationBatchPromptWithSpans(anns, ap.Message)
			annActorKind := ap.ActorKind
			if annActorKind == "" {
				annActorKind = protocol.ActorHuman
			}
			annProv := protocol.InputProvenanceHumanAnnotation
			if annActorKind != protocol.ActorHuman {
				annProv = InferInputProvenance(annActorKind, ap.ActorID, protocol.TriggerAnnotationBatch, nil, false, false, false, false)
				if annProv.IsTrustedHuman() {
					annProv = protocol.InputProvenanceSystem
				}
			}
			source := protocol.PendingSourceHuman
			if annActorKind != protocol.ActorHuman {
				switch annActorKind {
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
			if ap.Adapter != "" {
				effectiveAdapter = ap.Adapter
			}
			if desiredCfgJSON != "" {
				_ = json.Unmarshal([]byte(desiredCfgJSON), &renewCfg)
				if protocol.IsFullBypassMode(renewCfg["mode"]) {
					if protocol.IsAgyYoloMode(effectiveAdapter, renewCfg["mode"]) {
						renewCfg["mode"] = "yolo"
					} else {
						delete(renewCfg, "mode")
					}
				}
			}
			explicitFull = ap.ExplicitFullPermission || protocol.IsAgyYoloMode(effectiveAdapter, renewCfg["mode"])
			payload := map[string]any{
				"annotationIds": uniqueIDs,
				"deliveryIds":   deliveryIDs,
				"prompt":        prompt,
				"message":       ap.Message,
			}
			if explicitFull {
				payload["explicitFullPermission"] = true
			}
			annRoute := &PendingInputRoute{
				MachineID:              ap.MachineID,
				Adapter:                effectiveAdapter,
				DesiredConfig:          renewCfg,
				ExplicitFullPermission: explicitFull,
				RequiredResources:      ap.RequiredResources,
				WorktreePath:           ap.WorktreePath,
				BaseSHA:                ap.BaseSHA,
				InputDeliveryID:        ap.InputDeliveryID,
				PinnedInputDelivery:    ap.InputDeliveryID != "",
				AnchorCapability:       ap.AnchorCapability,
				Anchor:                 ap.Anchor,
				ForceNewSession:        false,
				ActorKind:              annActorKind,
				ActorID:                ap.ActorID,
				InputProvenance:        annProv,
			}
			routeVal, err := marshalPendingInputRoute(annRoute)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_pending_inputs SET position = position + 1, updated_at = ?
				WHERE task_id = ? AND state = 'queued'
			`, now, p.TaskID); err != nil {
				return err
			}
			payloadBytes, err := json.Marshal(payload)
			if err != nil {
				return err
			}
			heldInputID = newID("inp")
			bodySummary := fmt.Sprintf("批注包 (%d 条)", len(anns))
			if strings.TrimSpace(ap.Message) != "" {
				bodySummary += ": " + strings.TrimSpace(ap.Message)
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO task_pending_inputs (
					input_id, task_id, project_id, kind, source, body, payload_json, route_json, position, state, created_at, updated_at
				) VALUES (?, ?, ?, 'annotation_batch', ?, ?, ?, ?, 1, 'queued', ?, ?)
			`, heldInputID, p.TaskID, projectID, string(source), bodySummary, string(payloadBytes), routeVal, now, now); err != nil {
				return err
			}
			if rec, rErr := recordContextInputTx(ctx, tx, recordContextInputTxParams{
				InputID:            heldInputID,
				TaskID:             p.TaskID,
				ActorKind:          annActorKind,
				ActorID:            ap.ActorID,
				Provenance:         annProv,
				RawBody:            prompt,
				ExplicitHumanSpans: annHumanSpans,
				CreatedAt:          now,
			}); rErr != nil {
				return rErr
			} else if annActorKind == protocol.ActorHuman && annProv.IsTrustedHuman() && rec.HasVerifiedHuman {
				if _, pErr := promoteWorkerToInteractiveTx(ctx, tx, p.TaskID, rec.InputID, now); pErr != nil {
					return pErr
				}
			}
			evQ, err := insertEventTx(ctx, tx, eventInsert{
				StreamID:   "task:" + p.TaskID,
				ProjectID:  projectID,
				TaskID:     p.TaskID,
				ActorKind:  annActorKind,
				ActorID:    ap.ActorID,
				Kind:       protocol.EventQueueUpdated,
				Visibility: protocol.VisibilityTimeline,
				Payload: map[string]any{
					"action":        "annotation_batch_queued",
					"inputId":       heldInputID,
					"annotationIds": uniqueIDs,
					"deliveryIds":   deliveryIDs,
				},
				CreatedAt: now,
			})
			if err != nil {
				return err
			}
			res.Events = append(res.Events, evQ)
			res.HeldInput = &protocol.PendingInput{
				InputID:   heldInputID,
				TaskID:    p.TaskID,
				ProjectID: projectID,
				Kind:      protocol.PendingInputAnnotationBatch,
				Source:    source,
				Body:      bodySummary,
				Payload:   payload,
				Position:  1,
				State:     protocol.PendingInputQueued,
				CreatedAt: now,
				UpdatedAt: now,
			}
		} else {
			// Using existing queued input: load config from p.DesiredConfig or task defaults.
			if len(p.DesiredConfig) > 0 {
				for k, v := range p.DesiredConfig {
					renewCfg[k] = v
				}
			} else if desiredCfgJSON != "" {
				_ = json.Unmarshal([]byte(desiredCfgJSON), &renewCfg)
				if protocol.IsFullBypassMode(renewCfg["mode"]) {
					if protocol.IsAgyYoloMode(effectiveAdapter, renewCfg["mode"]) {
						renewCfg["mode"] = "yolo"
					} else {
						delete(renewCfg, "mode")
					}
				}
			}
			if protocol.IsAgyYoloMode(effectiveAdapter, renewCfg["mode"]) {
				renewCfg["mode"] = "yolo"
				explicitFull = true
			}
		}

		// Lody Hard Trap #1: Atomically collect, lock, and clear provider_session_id on ALL prior agent_sessions
		// BEFORE creating the fresh rollover_renew session so stale resume IDs can NEVER pull back to old ACP sessions!
		sRows, err := tx.QueryContext(ctx, `
			SELECT wb_session_id, task_id, project_id, machine_id, adapter,
			       COALESCE(provider_session_id, ''), cwd, desired_config_json,
			       runtime_state, locked, last_activity_at, created_at
			FROM agent_sessions
			WHERE task_id = ? AND (locked = 0 OR runtime_state != 'dead' OR provider_session_id IS NOT NULL)
		`, p.TaskID)
		if err != nil {
			return err
		}
		for sRows.Next() {
			var rec AgentSessionRecord
			var adp, rstate string
			var locked int
			if err := sRows.Scan(
				&rec.WBSessionID, &rec.TaskID, &rec.ProjectID, &rec.MachineID, &adp,
				&rec.ProviderSessionID, &rec.CWD, &rec.DesiredConfigJSON,
				&rstate, &locked, &rec.LastActivityAt, &rec.CreatedAt,
			); err != nil {
				sRows.Close()
				return err
			}
			rec.Adapter = protocol.SessionAdapter(adp)
			rec.RuntimeState = protocol.SessionRuntimeState(rstate)
			rec.Locked = locked != 0
			res.ClosedSessions = append(res.ClosedSessions, rec)
		}
		if err := sRows.Err(); err != nil {
			sRows.Close()
			return err
		}
		sRows.Close()

		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions
			SET locked = 1, runtime_state = 'dead', provider_session_id = NULL,
			    closed_at = COALESCE(closed_at, ?), last_activity_at = ?
			WHERE task_id = ?
		`, now, now, p.TaskID); err != nil {
			return fmt.Errorf("lock prior agent_sessions before renew: %w", err)
		}

		// Strictly scope worktree/CWD reuse to the target machine + location/part (never leak Machine A's path onto Machine B!).
		worktreePath, baseSHA := lookupTaskWorktreeForRouteTx(ctx, tx, p.TaskID, p.MachineID, p.LocationID, p.PartID, p.Isolation)
		renewInputDlv := ""
		if latestDlv.Valid {
			renewInputDlv = strings.TrimSpace(latestDlv.String)
		}

		if strings.TrimSpace(p.HandoffPromptOverride) != "" {
			pending.HandoffPrompt = strings.TrimSpace(p.HandoffPromptOverride)
			if st.PendingSwitch != nil {
				st.PendingSwitch.HandoffPrompt = pending.HandoffPrompt
			}
		}
		if strings.TrimSpace(p.FallbackHeaderOverride) != "" {
			pending.FallbackHeader = strings.TrimSpace(p.FallbackHeaderOverride)
			if st.PendingSwitch != nil {
				st.PendingSwitch.FallbackHeader = pending.FallbackHeader
			}
		}

		tp := map[string]any{
			"prompt":                  pending.HandoffPrompt,
			"forceNewProviderSession": true,
			"temporaryThoughtLevel":   "low",
			"rolloverRunId":           pending.RunID,
			"rolloverTrigger":         string(pending.Trigger),
			"rolloverTargetGen":       pending.TargetGeneration,
			"rolloverTargetNodeId":    pending.TargetNodeID,
			"rolloverUsedBefore":      pending.UsedBefore,
			"rolloverHeldInputId":     heldInputID,
			// Retain the sealed facts for a fresh Working View if :renew fails.
			// Only successful renewal promotes them to the active generation.
			"rolloverSealedThrough": pending.SealedThroughAttNo,
			"rolloverCard":          pending.CandidateStateCard,
			"rolloverSpineItem":     pending.CandidateSpineItem,
			"rolloverUserHint":      pending.UserHint,
		}
		if worktreePath != "" {
			tp["preserveWorktree"] = true
		}
		if explicitFull || protocol.IsAgyYoloMode(effectiveAdapter, renewCfg["mode"]) {
			tp["explicitFullPermission"] = true
		}

		att, evAtt, err := createAttemptInTx(ctx, tx, createAttemptTxParams{
			TaskID:            p.TaskID,
			ProjectID:         projectID,
			MachineID:         p.MachineID,
			Adapter:           effectiveAdapter,
			PartID:            p.PartID,
			LocationID:        p.LocationID,
			Isolation:         p.Isolation,
			RouteExplicit:     p.RouteExplicit,
			TriggerKind:       protocol.TriggerRolloverRenew,
			TriggerPayload:    tp,
			Prompt:            pending.HandoffPrompt,
			WorktreePath:      worktreePath,
			BaseSHA:           baseSHA,
			InputDeliveryID:   renewInputDlv,
			DesiredConfig:     renewCfg,
			RequiredResources: p.RequiredResources,
			Anchor:            p.Anchor,
			AnchorCapability:  p.AnchorCapability,
			ForceNewSession:   true,
			LeaseTTLMs:        p.LeaseTTLMs,
			ActorKind:         protocol.ActorSystem,
			ActorID:           "rollover",
			Now:               now,
		})
		if err != nil {
			return err
		}

		st.ActiveRunID = pending.RunID
		st.ActivePhase = RolloverPhaseRenewing
		st.ActiveAttemptID = att.AttemptID
		st.PendingSettlement = nil
		st.CancelIntentKind = ""
		st.CancelSteerInputID = ""
		if err := saveTaskRolloverStateTx(ctx, tx, st, now); err != nil {
			return err
		}

		var usedBefore *int64
		if pending.UsedBefore > 0 {
			v := pending.UsedBefore
			usedBefore = &v
		}
		evSwitch, err := emitSessionRolloverEventTx(ctx, tx, projectID, p.TaskID, "", protocol.SessionRolloverEventPayload{
			RunID:      pending.RunID,
			Trigger:    pending.Trigger,
			Status:     protocol.RolloverStatusSwitching,
			Generation: pending.TargetGeneration,
			NodeID:     pending.TargetNodeID,
			UsedBefore: usedBefore,
		}, now)
		if err != nil {
			return err
		}

		task, err := loadTaskSummaryTx(ctx, tx, p.TaskID)
		if err != nil {
			return err
		}
		receiptAttID := att.AttemptID
		if res.HeldInput != nil {
			// When the wakeup body is durably held in task_pending_inputs, failing :renew
			// before dispatch leaves the held input queued; do not roll back the receipt.
			receiptAttID = ""
		}
		busWakeReceipt.AttemptID = receiptAttID
		if err := saveBusWakeReceiptTx(ctx, tx, busWakeReceipt, now); err != nil {
			return err
		}
		res.Started = true
		res.Task = task
		res.RenewAttempt = &att
		res.Events = append(res.Events, evAtt, evSwitch)
		return nil
	})
	return res, err
}

// CommitRolloverRenewSuccess commits the new generation via strict CAS on (active_run_id, active_phase="renewing", active_attempt_id),
// resets peak/degraded counters, clears pendingSwitch & pendingSettlement, sets durable pending_queue_drain=1
// for heldInputID, and emits session.rollover(done). Returns (nil, nil) if already settled.
func (s *Store) CommitRolloverRenewSuccess(
	ctx context.Context,
	taskID, runID, expectedAttemptID, heldInputID string,
	usedAfter *int64,
) (*protocol.EventRecord, error) {
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()
	expectedAttemptID = strings.TrimSpace(expectedAttemptID)
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		st, err := loadTaskRolloverStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if st.ActiveRunID == "" || st.ActiveRunID != runID || st.ActivePhase != RolloverPhaseRenewing {
			return nil
		}
		if expectedAttemptID != "" && st.ActiveAttemptID != "" && st.ActiveAttemptID != expectedAttemptID {
			return nil
		}

		targetGen := st.Generation + 1
		targetNodeID := protocol.FormatRolloverNodeID(targetGen)
		trigger := protocol.RolloverTriggerManual
		var usedBefore *int64
		var covFromSeq, covToSeq, covFromMs, covToMs int64
		if st.PendingSwitch != nil {
			ps := st.PendingSwitch
			covFromSeq = ps.CoveredFromSeq
			covToSeq = ps.CoveredToSeq
			covFromMs = ps.CoveredFromMs
			covToMs = ps.CoveredToMs
			if ps.RunID != "" {
				runID = ps.RunID
			}
			if ps.Trigger.IsValid() {
				trigger = ps.Trigger
			}
			if ps.TargetGeneration > 0 {
				targetGen = ps.TargetGeneration
			}
			if ps.TargetNodeID != "" {
				targetNodeID = ps.TargetNodeID
			}
			if ps.UsedBefore > 0 {
				v := ps.UsedBefore
				usedBefore = &v
			}
			if ps.CandidateStateCard != nil {
				st.StateCard = *ps.CandidateStateCard
			}
			if ps.CandidateSpineItem != nil {
				filtered := make([]SessionRolloverSpineItem, 0, len(st.Spine)+1)
				for _, item := range st.Spine {
					if item.Gen != ps.TargetGeneration {
						filtered = append(filtered, item)
					}
				}
				filtered = append(filtered, *ps.CandidateSpineItem)
				if len(filtered) > rolloverMaxSpineEntries {
					filtered = filtered[len(filtered)-rolloverMaxSpineEntries:]
				}
				st.Spine = filtered
			}
			if ps.SealedThroughAttNo > st.LastSealedAttemptNo {
				st.LastSealedAttemptNo = ps.SealedThroughAttNo
			}
		}

		var usedAfterVal int64
		if usedAfter != nil && *usedAfter > 0 {
			usedAfterVal = *usedAfter
		}
		st.Generation = targetGen
		st.ActiveNodeID = targetNodeID
		st.LastRolloverUsedTokens = usedAfterVal
		st.PeakUsedTokens = usedAfterVal // Hard Trap #6: reset peak to new generation's baseline!
		st.PeakUsageSessionKey = ""
		st.DegradedByNativeCompact = false
		st.ActiveRunID = ""
		st.ActivePhase = RolloverPhaseNone
		st.ActiveAttemptID = ""
		st.PendingSettlement = nil
		st.CancelIntentKind = ""
		st.CancelSteerInputID = ""
		st.PendingSwitch = nil
		if err := saveTaskRolloverStateTx(ctx, tx, st, now); err != nil {
			return err
		}

		// Ensure held user input drains durably across crashes as well.
		var steerVal any
		if strings.TrimSpace(heldInputID) != "" {
			steerVal = strings.TrimSpace(heldInputID)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET pending_queue_drain = 1, pending_steer_input_id = ?
			WHERE task_id = ? AND active_attempt_id IS NULL
		`, steerVal, taskID); err != nil {
			return err
		}

		var doneTitle, doneSummary string
		var doneTags []string
		if len(st.Spine) > 0 {
			lastSp := st.Spine[len(st.Spine)-1]
			if lastSp.Gen == targetGen {
				doneTitle = firstNonEmptyTrimmed(lastSp.Title, lastSp.OneLiner)
				doneTags = protocol.NormalizeNodeTags(lastSp.Tags, protocol.MaxRolloverNodeTags)
				doneSummary = firstNonEmptyTrimmed(lastSp.Summary, lastSp.OneLiner)
			}
		}
		ev, err := emitSessionRolloverEventTx(ctx, tx, projectID, taskID, "", protocol.SessionRolloverEventPayload{
			RunID:          runID,
			Trigger:        trigger,
			Status:         protocol.RolloverStatusDone,
			Generation:     targetGen,
			NodeID:         targetNodeID,
			Title:          doneTitle,
			Tags:           doneTags,
			Summary:        doneSummary,
			UsedBefore:     usedBefore,
			UsedAfter:      usedAfter,
			CoveredFromSeq: covFromSeq,
			CoveredToSeq:   covToSeq,
			CoveredFromMs:  covFromMs,
			CoveredToMs:    covToMs,
		}, now)
		if err != nil {
			return err
		}
		emitted = &ev
		return nil
	})
	return emitted, err
}

// CancelRolloverRenew cleanly settles a human Stop during :renew via strict CAS:
// locks any renew agent_session, clears pendingSwitch & active state, preserves held/queued
// items WITHOUT setting pending_queue_drain=1 (no auto-execution), and emits session.rollover(interrupted).
func (s *Store) CancelRolloverRenew(
	ctx context.Context,
	taskID, runID, expectedAttemptID, heldInputID, reason string,
) (*protocol.EventRecord, error) {
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()
	expectedAttemptID = strings.TrimSpace(expectedAttemptID)
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		st, err := loadTaskRolloverStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if st.ActiveRunID == "" || st.ActiveRunID != runID || st.ActivePhase != RolloverPhaseRenewing {
			return nil
		}
		if expectedAttemptID != "" && st.ActiveAttemptID != "" && st.ActiveAttemptID != expectedAttemptID {
			return nil
		}

		targetGen := st.Generation + 1
		targetNodeID := protocol.FormatRolloverNodeID(targetGen)
		trigger := protocol.RolloverTriggerManual
		fallbackHeader := ""
		var usedBefore *int64
		if st.PendingSwitch != nil {
			ps := st.PendingSwitch
			if ps.RunID != "" {
				runID = ps.RunID
			}
			if ps.Trigger.IsValid() {
				trigger = ps.Trigger
			}
			if ps.TargetGeneration > 0 {
				targetGen = ps.TargetGeneration
			}
			if ps.TargetNodeID != "" {
				targetNodeID = ps.TargetNodeID
			}
			if ps.UsedBefore > 0 {
				v := ps.UsedBefore
				usedBefore = &v
			}
			fallbackHeader = strings.TrimSpace(ps.FallbackHeader)
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions
			SET locked = 1, runtime_state = 'dead', provider_session_id = NULL,
			    closed_at = COALESCE(closed_at, ?), last_activity_at = ?
			WHERE task_id = ?
		`, now, now, taskID); err != nil {
			return err
		}

		st.ActiveRunID = ""
		st.ActivePhase = RolloverPhaseNone
		st.ActiveAttemptID = ""
		st.PendingSettlement = nil
		st.CancelIntentKind = ""
		st.CancelSteerInputID = ""
		st.PendingSwitch = nil
		if err := saveTaskRolloverStateTx(ctx, tx, st, now); err != nil {
			return err
		}

		// Preserve fallback metadata on held input if user manually triggers it later,
		// but explicitly do NOT enable pending_queue_drain on human Stop!
		if targetInputID := strings.TrimSpace(heldInputID); targetInputID != "" {
			attachRolloverFallbackToQueuedInputTx(ctx, tx, taskID, targetInputID, fallbackHeader, now)
		}

		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET pending_queue_drain = 0, pending_steer_input_id = NULL
			WHERE task_id = ? AND active_attempt_id IS NULL
		`, taskID); err != nil {
			return err
		}

		ev, err := emitSessionRolloverEventTx(ctx, tx, projectID, taskID, "", protocol.SessionRolloverEventPayload{
			RunID:      runID,
			Trigger:    trigger,
			Status:     protocol.RolloverStatusInterrupted,
			Generation: targetGen,
			NodeID:     targetNodeID,
			UsedBefore: usedBefore,
			Reason:     truncateRunes(reason, 200),
		}, now)
		if err != nil {
			return err
		}
		emitted = &ev
		return nil
	})
	return emitted, err
}

func attachRolloverFallbackToQueuedInputTx(ctx context.Context, tx *sql.Tx, taskID, inputID, fallbackHeader string, now int64) {
	inputID = strings.TrimSpace(inputID)
	if inputID == "" {
		return
	}
	var routeRaw sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT route_json FROM task_pending_inputs
		WHERE task_id = ? AND input_id = ? AND state = 'queued'
	`, taskID, inputID).Scan(&routeRaw); err != nil {
		return
	}
	rt := parsePendingInputRoute(routeRaw)
	if rt == nil {
		rt = &PendingInputRoute{}
	}
	rt.ForceNewSession = true
	rt.PreserveWorktree = true
	if strings.TrimSpace(fallbackHeader) != "" {
		rt.RolloverFallbackHeader = strings.TrimSpace(fallbackHeader)
	}
	if routeVal, mErr := marshalPendingInputRoute(rt); mErr == nil {
		_, _ = tx.ExecContext(ctx, `
			UPDATE task_pending_inputs SET route_json = ?, updated_at = ?
			WHERE input_id = ?
		`, routeVal, now, inputID)
	}
}

// FailRolloverRenewAndPrepareFallback handles :renew failure OR steer preemption safely via strict CAS:
// locks any failed renew session, clears pendingSwitch & active state, stamps a compact fallback
// handoff header + ForceNewSession + PreserveWorktree onto targetInputID (e.g. steerInputID on steer,
// or heldInputID on execution failure), sets durable pending_queue_drain=1, and emits session.rollover(status).
// Returns (nil, nil) if already settled.
func (s *Store) FailRolloverRenewAndPrepareFallback(
	ctx context.Context,
	taskID, runID, expectedAttemptID, targetInputID string,
	status protocol.SessionRolloverStatus,
	errReason string,
) (*protocol.EventRecord, error) {
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()
	expectedAttemptID = strings.TrimSpace(expectedAttemptID)
	if !status.IsValid() {
		status = protocol.RolloverStatusFailed
	}
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		st, err := loadTaskRolloverStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if st.ActiveRunID == "" || st.ActiveRunID != runID || st.ActivePhase != RolloverPhaseRenewing {
			return nil
		}
		if expectedAttemptID != "" && st.ActiveAttemptID != "" && st.ActiveAttemptID != expectedAttemptID {
			return nil
		}

		targetGen := st.Generation + 1
		targetNodeID := protocol.FormatRolloverNodeID(targetGen)
		trigger := protocol.RolloverTriggerManual
		fallbackHeader := ""
		var usedBefore *int64
		if st.PendingSwitch != nil {
			ps := st.PendingSwitch
			if ps.RunID != "" {
				runID = ps.RunID
			}
			if ps.Trigger.IsValid() {
				trigger = ps.Trigger
			}
			if ps.TargetGeneration > 0 {
				targetGen = ps.TargetGeneration
			}
			if ps.TargetNodeID != "" {
				targetNodeID = ps.TargetNodeID
			}
			if ps.UsedBefore > 0 {
				v := ps.UsedBefore
				usedBefore = &v
			}
			fallbackHeader = strings.TrimSpace(ps.FallbackHeader)
		}

		// Lock any failed/steered renew agent_sessions so the fallback turn opens a clean fresh ACP session.
		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions
			SET locked = 1, runtime_state = 'dead', provider_session_id = NULL,
			    closed_at = COALESCE(closed_at, ?), last_activity_at = ?
			WHERE task_id = ?
		`, now, now, taskID); err != nil {
			return err
		}

		st.ActiveRunID = ""
		st.ActivePhase = RolloverPhaseNone
		st.ActiveAttemptID = ""
		st.PendingSettlement = nil
		st.CancelIntentKind = ""
		st.CancelSteerInputID = ""
		st.PendingSwitch = nil
		if err := saveTaskRolloverStateTx(ctx, tx, st, now); err != nil {
			return err
		}

		// Attach compact fallback handoff header & ForceNewSession onto the target queued input.
		resolvedInputID := strings.TrimSpace(targetInputID)
		if resolvedInputID == "" {
			_ = tx.QueryRowContext(ctx, `
				SELECT input_id FROM task_pending_inputs
				WHERE task_id = ? AND state = 'queued'
				ORDER BY position ASC, created_at ASC LIMIT 1
			`, taskID).Scan(&resolvedInputID)
		}
		if resolvedInputID != "" {
			attachRolloverFallbackToQueuedInputTx(ctx, tx, taskID, resolvedInputID, fallbackHeader, now)
		}

		var steerVal any
		if resolvedInputID != "" {
			steerVal = resolvedInputID
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET pending_queue_drain = 1, pending_steer_input_id = ?
			WHERE task_id = ? AND active_attempt_id IS NULL
		`, steerVal, taskID); err != nil {
			return err
		}

		ev, err := emitSessionRolloverEventTx(ctx, tx, projectID, taskID, "", protocol.SessionRolloverEventPayload{
			RunID:      runID,
			Trigger:    trigger,
			Status:     status,
			Generation: targetGen,
			NodeID:     targetNodeID,
			UsedBefore: usedBefore,
			Reason:     truncateRunes(errReason, 200),
		}, now)
		if err != nil {
			return err
		}
		emitted = &ev
		return nil
	})
	return emitted, err
}

// ListRolloverTasksNeedingSettlement returns tasks with an unsettled rollover run or persisted
// PendingSettlement whose rollover attempt is no longer active on tasks.active_attempt_id,
// paired with the real persisted AttemptRecord so Hub settlement/recovery replays from ground truth.
func (s *Store) ListRolloverTasksNeedingSettlement(ctx context.Context) ([]RolloverSettlementCandidate, error) {
	var out []RolloverSettlementCandidate
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT r.task_id
			FROM task_rollover_state r
			JOIN tasks t ON t.task_id = r.task_id
			WHERE (r.active_run_id != '' OR COALESCE(r.pending_settlement_json, '') != '')
			  AND (
			    t.active_attempt_id IS NULL OR t.active_attempt_id = ''
			    OR (COALESCE(r.active_attempt_id, '') != '' AND t.active_attempt_id != r.active_attempt_id)
			  )
		`)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		for _, id := range ids {
			st, err := loadTaskRolloverStateTx(ctx, tx, id)
			if err != nil {
				return err
			}
			if st.ActiveRunID == "" && st.PendingSettlement == nil {
				continue
			}
			cand := RolloverSettlementCandidate{State: st}
			attID := st.ActiveAttemptID
			if attID == "" && st.PendingSettlement != nil {
				attID = st.PendingSettlement.AttemptID
			}
			if attID != "" {
				if att, aErr := loadAttemptRecordTx(ctx, tx, attID); aErr == nil {
					cand.ActiveAttempt = &att
				}
			}
			out = append(out, cand)
		}
		return nil
	})
	return out, err
}

// ListOrphanedRolloverTasks returns TaskRolloverState rows needing settlement or orphan cleanup.
func (s *Store) ListOrphanedRolloverTasks(ctx context.Context) ([]TaskRolloverState, error) {
	cands, err := s.ListRolloverTasksNeedingSettlement(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]TaskRolloverState, 0, len(cands))
	for _, c := range cands {
		out = append(out, c.State)
	}
	return out, nil
}
