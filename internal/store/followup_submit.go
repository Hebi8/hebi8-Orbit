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
	PreserveFullPermission bool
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
	ActiveAttempt              *AttemptRecord
	InjectEligible             bool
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
		isHumanParticipated := p.RunnerParentGuard == nil && p.ChildNotification == nil && p.ReviewGateStepClear == nil &&
			(p.ActorKind == protocol.ActorHuman || (p.ActorKind == "" && p.Source == protocol.PendingSourceHuman))
		if isHumanParticipated {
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
		effectiveExplicitFull := p.ExplicitFullPermission
		if p.PreserveFullPermission && !effectiveExplicitFull && strings.TrimSpace(mergedCfg["mode"]) == "" {
			if prevFullAdapter, prevFullMode, latestFull, lErr := isTaskLatestAcceptedFullPermissionTx(ctx, tx, p.TaskID); lErr != nil {
				return lErr
			} else if latestFull {
				modeToNorm := prevFullMode
				if modeToNorm == "" || (prevFullAdapter != "" && prevFullAdapter != adapter) {
					modeToNorm = "full"
				}
				mergedCfg["mode"] = protocol.NormalizeFullBypassModeForAdapter(adapter, modeToNorm)
				effectiveExplicitFull = true
			}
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
			ExplicitFullPermission: effectiveExplicitFull || protocol.IsAgyYoloMode(adapter, mergedCfg["mode"]),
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
					if err := incrementPromptAttachmentBlobRefsTx(ctx, tx, userPayload); err != nil {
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
					if isHumanParticipated {
						if err := advanceHumanAckSeqTx(ctx, tx, p.TaskID, ev.Seq); err != nil {
							return err
						}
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
				if err := incrementPromptAttachmentBlobRefsTx(ctx, tx, userPayload); err != nil {
					return err
				}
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
				if isHumanParticipated {
					if err := advanceHumanAckSeqTx(ctx, tx, p.TaskID, ev.Seq); err != nil {
						return err
					}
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
				actCopy := actRec
				res.ActiveAttempt = &actCopy
				if _, ok, eligErr := pendingInputConsumableByAttemptTx(ctx, tx, p.TaskID, inputID, actRec.AttemptID); eligErr == nil {
					res.InjectEligible = ok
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
				if err := incrementPromptAttachmentBlobRefsTx(ctx, tx, userPayload); err != nil {
					return err
				}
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
				if isHumanParticipated {
					if err := advanceHumanAckSeqTx(ctx, tx, p.TaskID, ev.Seq); err != nil {
						return err
					}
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
				if err := incrementPromptAttachmentBlobRefsTx(ctx, tx, userPayload); err != nil {
					return err
				}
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
				if isHumanParticipated {
					if err := advanceHumanAckSeqTx(ctx, tx, p.TaskID, ev.Seq); err != nil {
						return err
					}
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

		if effectiveExplicitFull || protocol.IsAgyYoloMode(adapter, mergedCfg["mode"]) {
			userPayload["explicitFullPermission"] = true
		}

		triggerKind := p.TriggerKind
		if triggerKind == "" || !triggerKind.IsValid() {
			triggerKind = protocol.TriggerFollowup
		}

		if err := incrementPromptAttachmentBlobRefsTx(ctx, tx, userPayload); err != nil {
			return err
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
			PinInputDelivery:  p.InputDeliveryID != "",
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
		if isHumanParticipated {
			if err := advanceHumanAckSeqTx(ctx, tx, p.TaskID, evAtt.Seq); err != nil {
				return err
			}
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
		if err := advanceHumanAckSeqTx(ctx, tx, taskID, ev.Seq); err != nil {
			return err
		}
		events = append(events, ev)
		return nil
	})
	return promoted, activeToCancel, events, err
}
