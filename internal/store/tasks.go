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

// CreateTaskParams specifies validated parameters for atomic task (+ optional attempt) creation.
type CreateTaskParams struct {
	ProjectID            string
	ParentTaskID         string
	DelegatedByTaskID    string
	NotifyUpstream       bool
	SettlePolicy         string
	BarrierGroup         string
	AfterTaskID          string
	ReviewGate                     *protocol.ReviewGateSpec
	ReviewGateParentFullPermission *bool
	PipelineRoutePayload           string
	DelegatedByAttemptID string
	DelegatedRole        string
	NotifyParentOnFinish *bool
	Title                string
	Goal                 string
	Tags                 []string
	RequiredCapability   string
	RequiredResources    []string
	Adapter              protocol.Adapter
	DesiredConfig        map[string]string
	CreatedBy            protocol.TaskCreatedBy
	IdempotencyKey       string
	Sources              []protocol.CreateTaskSourceInput
	MachineID            string
	PartID               string
	LocationID           string
	Isolation            protocol.LocationIsolation
	RouteExplicit        bool
	ProjectGitIsolation  protocol.LocationIsolation
	Anchor               *protocol.ProjectAnchorConfig
	AnchorCapability     string
	WorktreePath         string
	BaseSHA              string
	InputDeliveryID      string
	Prompt               string
	TriggerKind          protocol.TriggerKind
	TriggerPayload       map[string]any
	CreateAttempt        bool
	LeaseTTLMs           int64
	ActorID              string
	ActorKind            protocol.ActorKind
	InputProvenance      protocol.InputProvenanceKind
	PAIdempotency        *PAActionIdempotencySpec
	RunnerParentGuard    *RunnerParentControlGuard
	BusWakeReceipt        *BusWakeReceipt
	ReviewGateBind        *ReviewGateBindSpec
	ReviewGateArbiterBind *ReviewGateArbiterBindSpec
}

// CreateTaskResult returns created (or idempotently found) entities and events.
type CreateTaskResult struct {
	Task                     protocol.TaskSummary
	Attempt                  *AttemptRecord
	AttemptPrompt            string
	Sources                  []protocol.TaskSource
	Created                  bool
	BusWakeAlreadyDelivered  bool
	ReviewGateAlreadyHandled bool
	ReplayedReceipt          *protocol.PAActionResult
	Events                   []protocol.EventRecord
}

// CreateTask atomically inserts a new Task (including _scratch), optional TaskSources,
// optional initial leased Attempt + AgentSession, and emits timeline events.
func (s *Store) CreateTask(ctx context.Context, p CreateTaskParams) (CreateTaskResult, error) {
	var res CreateTaskResult
	now := time.Now().UnixMilli()
	if p.LeaseTTLMs <= 0 {
		p.LeaseTTLMs = 45000
	}
	if p.CreatedBy == "" {
		p.CreatedBy = protocol.TaskCreatedByHuman
	}
	if p.ActorKind == "" {
		p.ActorKind = protocol.ActorHuman
	}
	if p.ActorID == "" {
		p.ActorID = string(p.ActorKind)
	}
	if p.TriggerKind == "" {
		p.TriggerKind = protocol.TriggerInitial
	}
	if p.RequiredCapability == "" {
		p.RequiredCapability = "primary-dev"
	}
	if p.Adapter == "" {
		p.Adapter = protocol.AdapterAgy
	}
	if p.DesiredConfig == nil {
		p.DesiredConfig = map[string]string{}
	}
	if p.RequiredResources == nil {
		p.RequiredResources = []string{}
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		// P1-1: Atomically verify runner's live control of parent attempt inside the write tx before any lookup/write.
		if p.RunnerParentGuard != nil {
			if err := verifyRunnerParentControlTx(ctx, tx, p.RunnerParentGuard); err != nil {
				return err
			}
		}

		// NEW-3: Atomic PA idempotency check inside the SAME write transaction.
		if prevReceipt, found, err := lookupPAActionReceiptTx(ctx, tx, p.PAIdempotency); err != nil {
			return err
		} else if found {
			res.ReplayedReceipt = prevReceipt
			res.Created = false
			return nil
		}

		if p.ReviewGateBind != nil {
			var rgState, rgPendingStep string
			var rgRound int
			if gErr := tx.QueryRowContext(ctx, `
				SELECT state, current_round, pending_step
				FROM task_review_gates
				WHERE worker_task_id = ?
			`, strings.TrimSpace(p.ReviewGateBind.WorkerTaskID)).Scan(&rgState, &rgRound, &rgPendingStep); gErr != nil {
				if errors.Is(gErr, sql.ErrNoRows) {
					res.ReviewGateAlreadyHandled = true
					return nil
				}
				return gErr
			}
			if rgState != "in_review" || rgRound != p.ReviewGateBind.ExpectedRound || rgPendingStep != "spawn_or_wake_reviewer" {
				res.ReviewGateAlreadyHandled = true
				return nil
			}
		}

		if p.ReviewGateArbiterBind != nil {
			var rgState, rgPendingStep, rgArbiterID string
			if gErr := tx.QueryRowContext(ctx, `
				SELECT state, pending_step, arbiter_task_id
				FROM task_review_gates
				WHERE worker_task_id = ?
			`, strings.TrimSpace(p.ReviewGateArbiterBind.WorkerTaskID)).Scan(&rgState, &rgPendingStep, &rgArbiterID); gErr != nil {
				if errors.Is(gErr, sql.ErrNoRows) {
					res.ReviewGateAlreadyHandled = true
					return nil
				}
				return gErr
			}
			if rgState != "arbitrating" || rgPendingStep != "spawn_arbiter" || strings.TrimSpace(rgArbiterID) != "" {
				res.ReviewGateAlreadyHandled = true
				return nil
			}
		}

		if p.BusWakeReceipt != nil && strings.TrimSpace(p.BusWakeReceipt.TicketID) != "" {
			if delivered, wErr := hasBusWakeReceiptTx(ctx, tx, p.BusWakeReceipt.TicketID); wErr != nil {
				return wErr
			} else if delivered {
				res.BusWakeAlreadyDelivered = true
				res.Created = false
				if p.IdempotencyKey != "" {
					var existingTaskID string
					if qErr := tx.QueryRowContext(ctx, `SELECT task_id FROM tasks WHERE idempotency_key = ?`, p.IdempotencyKey).Scan(&existingTaskID); qErr == nil {
						if task, lErr := loadTaskSummaryTx(ctx, tx, existingTaskID); lErr == nil {
							res.Task = task
						}
					}
				}
				return nil
			}
		}

		// Verify project exists
		var exists string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM projects WHERE project_id = ? AND archived = 0`, p.ProjectID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: project %s", ErrNotFound, p.ProjectID)
			}
			return err
		}

		// Idempotency key check: MUST match BOTH project_id AND parent_task_id so one parent can NEVER
		// observe or replay another parent's task summary/attempt/sources under the same project!
		if p.IdempotencyKey != "" {
			var existingTaskID string
			err := tx.QueryRowContext(ctx, `SELECT task_id FROM tasks WHERE idempotency_key = ?`, p.IdempotencyKey).Scan(&existingTaskID)
			if err == nil {
				task, err := loadTaskSummaryTx(ctx, tx, existingTaskID)
				if err != nil {
					return err
				}
				if task.ProjectID != p.ProjectID || task.ParentTaskID != p.ParentTaskID {
					return fmt.Errorf("%w: idempotency key already bound to another task scope", ErrConflict)
				}
				res.Task = task
				res.Created = false
				if task.ActiveAttemptID != "" {
					if att, err := loadAttemptRecordTx(ctx, tx, task.ActiveAttemptID); err == nil {
						res.Attempt = &att
					}
				}
				srcs, _ := listTaskSourcesTx(ctx, tx, existingTaskID)
				res.Sources = srcs
				if p.ReviewGateBind != nil {
					if _, err := tx.ExecContext(ctx, `
						UPDATE task_review_gates
						SET reviewer_task_id = ?, pending_step = '', updated_at = ?
						WHERE worker_task_id = ? AND state = 'in_review' AND current_round = ?
					`, existingTaskID, now, strings.TrimSpace(p.ReviewGateBind.WorkerTaskID), p.ReviewGateBind.ExpectedRound); err != nil {
						return fmt.Errorf("bind review gate reviewer on idempotency hit: %w", err)
					}
				}
				if p.ReviewGateArbiterBind != nil {
					if _, err := tx.ExecContext(ctx, `
						UPDATE task_review_gates
						SET arbiter_task_id = ?, pending_step = '', updated_at = ?
						WHERE worker_task_id = ? AND state = 'arbitrating'
					`, existingTaskID, now, strings.TrimSpace(p.ReviewGateArbiterBind.WorkerTaskID)); err != nil {
						return fmt.Errorf("bind review gate arbiter on idempotency hit: %w", err)
					}
				}
				if p.BusWakeReceipt != nil && strings.TrimSpace(p.BusWakeReceipt.TicketID) != "" {
					rcpt := *p.BusWakeReceipt
					if rcpt.TaskID == "" {
						rcpt.TaskID = existingTaskID
					}
					if err := saveBusWakeReceiptTx(ctx, tx, rcpt, now); err != nil {
						return err
					}
				}
				return nil
			} else if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}

		// Persist project-wide Git isolation preference atomically inside CreateTask ONLY after
		// PA receipt and idempotency-key dedup checks confirm this is a genuinely new task.
		if p.ProjectGitIsolation != "" && !protocol.IsVirtualProjectID(p.ProjectID) {
			if evProj, changed, isoErr := setProjectGitIsolationTx(ctx, tx, p.ProjectID, p.ProjectGitIsolation, p.ActorID, now); isoErr != nil {
				return isoErr
			} else if changed {
				res.Events = append(res.Events, evProj)
			}
		}

		// Verify parent task exists, is NOT archived, is NOT PA/Hebi8, and satisfies single-layer depth & active-child caps.
		var parentVal any
		var parentProjectID string
		var rootTaskID string
		settlePolicy := strings.TrimSpace(p.SettlePolicy)
		barrierGroup := strings.TrimSpace(p.BarrierGroup)
		afterTaskID := strings.TrimSpace(p.AfterTaskID)
		effectiveCreateAttempt := p.CreateAttempt
		effectiveInputDeliveryID := strings.TrimSpace(p.InputDeliveryID)
		effectiveAttemptPrompt := p.Prompt
		if strings.TrimSpace(effectiveAttemptPrompt) == "" {
			effectiveAttemptPrompt = p.Goal
		}
		effectiveTriggerPayload := cloneMap(p.TriggerPayload)
		insertPipelineEdgeState := ""
		predFastPathTaskID := ""
		delegationDepth := 0

		if settlePolicy != "" && settlePolicy != "immediate" && settlePolicy != "barrier" {
			return fmt.Errorf("%w: invalid settlePolicy %q (expected immediate or barrier)", ErrInvalidInput, settlePolicy)
		}
		if settlePolicy == "barrier" && barrierGroup == "" {
			barrierGroup = "default"
		}

		if p.ParentTaskID == "" {
			if afterTaskID != "" || p.ReviewGate != nil {
				return fmt.Errorf("%w: afterTaskId and reviewGate are only supported on child tasks", ErrInvalidInput)
			}
			if delegBy := strings.TrimSpace(p.DelegatedByTaskID); delegBy != "" {
				var delegArchived sql.NullInt64
				if err := tx.QueryRowContext(ctx, `SELECT archived_at FROM tasks WHERE task_id = ?`, delegBy).Scan(&delegArchived); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						return fmt.Errorf("%w: delegatedByTaskId %s", ErrNotFound, delegBy)
					}
					return err
				}
				if delegArchived.Valid {
					return fmt.Errorf("%w: delegatedByTaskId %s is archived", ErrTaskArchived, delegBy)
				}
				rootTaskID = delegBy
			}
			if p.NotifyUpstream && rootTaskID == "" {
				return fmt.Errorf("%w: notifyUpstream requires delegatedByTaskId", ErrInvalidInput)
			}
		} else {
			var parentOfParent, parentRoot sql.NullString
			var parentArchived sql.NullInt64
			if err := tx.QueryRowContext(ctx, `
				SELECT project_id, parent_task_id, root_task_id, archived_at
				FROM tasks WHERE task_id = ?
			`, p.ParentTaskID).Scan(&parentProjectID, &parentOfParent, &parentRoot, &parentArchived); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("%w: parent task %s", ErrNotFound, p.ParentTaskID)
				}
				return err
			}
			if parentArchived.Valid {
				return fmt.Errorf("%w: parent task %s is archived", ErrTaskArchived, p.ParentTaskID)
			}
			if parentOfParent.Valid && strings.TrimSpace(parentOfParent.String) != "" {
				return fmt.Errorf("%w: child session %s cannot spawn grandchild sessions (max depth %d)", ErrMaxSubsessionDepth, p.ParentTaskID, maxDelegationDepth)
			}
			parentDepth, err := computeTaskDepthTx(ctx, tx, p.ParentTaskID)
			if err != nil {
				return err
			}
			delegationDepth = parentDepth + 1
			if delegationDepth > maxDelegationDepth {
				return fmt.Errorf("%w: delegation depth %d exceeds maximum %d", ErrMaxSubsessionDepth, delegationDepth, maxDelegationDepth)
			}
			if err := checkActiveChildLimitTx(ctx, tx, p.ParentTaskID, ""); err != nil {
				return err
			}
			parentVal = p.ParentTaskID
			if parentRoot.Valid && strings.TrimSpace(parentRoot.String) != "" {
				rootTaskID = strings.TrimSpace(parentRoot.String)
			} else {
				rootTaskID = p.ParentTaskID
			}

			if afterTaskID != "" {
				var predProjectID string
				var predParent, predState, predActiveAtt, predLatestDlv sql.NullString
				var predArchived sql.NullInt64
				if err := tx.QueryRowContext(ctx, `
					SELECT project_id, parent_task_id, state, active_attempt_id, latest_delivery_id, archived_at
					FROM tasks WHERE task_id = ?
				`, afterTaskID).Scan(&predProjectID, &predParent, &predState, &predActiveAtt, &predLatestDlv, &predArchived); err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						return fmt.Errorf("%w: afterTaskId %s not found", ErrNotFound, afterTaskID)
					}
					return err
				}
				if predArchived.Valid {
					return fmt.Errorf("%w: afterTaskId %s is archived", ErrTaskArchived, afterTaskID)
				}
				if !predParent.Valid || strings.TrimSpace(predParent.String) != p.ParentTaskID {
					return fmt.Errorf("%w: afterTaskId %s must be a sibling child under the same parent %s", ErrInvalidInput, afterTaskID, p.ParentTaskID)
				}
				var predLastAttID, predLastAttState string
				_ = tx.QueryRowContext(ctx, `
					SELECT attempt_id, state FROM attempts
					WHERE task_id = ? AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
					  AND COALESCE(cancel_reason_kind, '') != 'prewarm_release'
					ORDER BY attempt_no DESC LIMIT 1
				`, afterTaskID).Scan(&predLastAttID, &predLastAttState)
				var predGateState string
				_ = tx.QueryRowContext(ctx, `
					SELECT state FROM task_review_gates WHERE worker_task_id = ?
				`, afterTaskID).Scan(&predGateState)

				if predState.String == string(protocol.TaskStateFailed) ||
					predState.String == string(protocol.TaskStateCancelled) ||
					predLastAttState == string(protocol.AttemptFailed) ||
					predLastAttState == string(protocol.AttemptCancelled) ||
					predLastAttState == string(protocol.AttemptExpired) ||
					predLastAttState == string(protocol.AttemptNeedsVerification) ||
					predGateState == "escalated" ||
					predGateState == "cancelled" {
					return fmt.Errorf("%w: afterTaskId %s already ended without clean success", ErrInvalidInput, afterTaskID)
				}
				predGateLocked := predGateState == "active" || predGateState == "in_review" || predGateState == "revising" || predGateState == "arbitrating"
				predAlreadySucceeded := (!predActiveAtt.Valid || strings.TrimSpace(predActiveAtt.String) == "") &&
					predLastAttState == string(protocol.AttemptSucceeded) &&
					!predGateLocked
				if predAlreadySucceeded {
					insertPipelineEdgeState = "fired"
					predFastPathTaskID = afterTaskID
					sameProject := strings.TrimSpace(predProjectID) != "" && strings.TrimSpace(predProjectID) == strings.TrimSpace(p.ProjectID)
					var predCtx ChildResultContext
					if predLastAttID != "" {
						if loaded, lErr := loadAttemptChildResultContextTx(ctx, tx, afterTaskID, predLastAttID); lErr == nil {
							predCtx = loaded
						}
					}
					if predCtx.ChildTaskID == "" {
						predCtx.ChildTaskID = afterTaskID
						predCtx.ChildProjectID = predProjectID
					}
					if predCtx.DeliveryID == "" && predLatestDlv.Valid && strings.TrimSpace(predLatestDlv.String) != "" {
						predCtx.DeliveryID = strings.TrimSpace(predLatestDlv.String)
					}
					if effectiveInputDeliveryID == "" && sameProject && predCtx.DeliveryID != "" {
						effectiveInputDeliveryID = predCtx.DeliveryID
					}
					effectiveAttemptPrompt = BuildPipelineHandoffPrompt(effectiveAttemptPrompt, predCtx, !sameProject)
					effectiveTriggerPayload["prompt"] = effectiveAttemptPrompt
					effectiveTriggerPayload["pipelineFromTaskId"] = afterTaskID
					if predLastAttID != "" {
						effectiveTriggerPayload["pipelineFromAttemptId"] = predLastAttID
					}
					if !sameProject {
						effectiveTriggerPayload["pipelineCrossProject"] = true
					}
					if predCtx.DeliveryID != "" {
						effectiveTriggerPayload["pipelineFromDeliveryId"] = predCtx.DeliveryID
					}
				} else {
					insertPipelineEdgeState = "active"
					effectiveCreateAttempt = false
				}
			}
		}

		var reviewGateAdapter protocol.Adapter
		var reviewGateCfgJSON string
		var reviewGateRubric string
		var reviewGateAllowedJSON = "[]"
		var reviewGateClosedJSON = "[]"
		var reviewGateArbiterJSON = "{}"
		var reviewGateMaxRounds int
		if p.ReviewGate != nil {
			reviewGateAdapter = p.ReviewGate.Adapter
			if reviewGateAdapter == "" {
				reviewGateAdapter = p.Adapter
			}
			if !reviewGateAdapter.IsValid() || reviewGateAdapter == protocol.AdapterSSHDeploy || reviewGateAdapter == protocol.AdapterManual {
				return fmt.Errorf("%w: invalid reviewGate adapter %q", ErrInvalidInput, reviewGateAdapter)
			}
			reviewGateMaxRounds = p.ReviewGate.MaxRounds
			if reviewGateMaxRounds <= 0 {
				reviewGateMaxRounds = 2
			}
			if reviewGateMaxRounds > 3 {
				reviewGateMaxRounds = 3
			}
			reviewGateRubric = strings.TrimSpace(p.ReviewGate.Rubric)
			allowedClean := dedupeStrings(p.ReviewGate.AllowedFiles)
			if len(allowedClean) > 0 {
				ab, err := json.Marshal(allowedClean)
				if err != nil {
					return err
				}
				reviewGateAllowedJSON = string(ab)
			}
			closedClean := dedupeStrings(p.ReviewGate.ClosedDecisions)
			if len(closedClean) > 0 {
				cb, err := json.Marshal(closedClean)
				if err != nil {
					return err
				}
				reviewGateClosedJSON = string(cb)
			}
			if p.ReviewGate.Arbiter != nil {
				arb := protocol.ReviewArbiterSpec{
					Disabled: p.ReviewGate.Arbiter.Disabled,
					Adapter:  protocol.Adapter(strings.TrimSpace(string(p.ReviewGate.Arbiter.Adapter))),
					Model:    strings.TrimSpace(p.ReviewGate.Arbiter.Model),
					Effort:   strings.TrimSpace(p.ReviewGate.Arbiter.Effort),
				}
				if arb.Adapter != "" && (!arb.Adapter.IsValid() || arb.Adapter == protocol.AdapterSSHDeploy || arb.Adapter == protocol.AdapterManual) {
					return fmt.Errorf("%w: invalid reviewGate arbiter adapter %q", ErrInvalidInput, arb.Adapter)
				}
				arbb, err := json.Marshal(arb)
				if err != nil {
					return err
				}
				reviewGateArbiterJSON = string(arbb)
			}
			rgCfg := map[string]string{}
			if m := strings.TrimSpace(p.ReviewGate.Model); m != "" {
				rgCfg["model"] = m
			}
			if ef := strings.TrimSpace(p.ReviewGate.Effort); ef != "" {
				rgCfg["thought_level"] = ef
			}
			if p.ReviewGateParentFullPermission != nil {
				if *p.ReviewGateParentFullPermission {
					rgCfg["_parent_full_permission"] = "true"
				} else {
					rgCfg["_parent_full_permission"] = "false"
				}
			}
			b, err := json.Marshal(rgCfg)
			if err != nil {
				return err
			}
			reviewGateCfgJSON = string(b)
		}

		title := strings.TrimSpace(p.Title)
		titleSource := "explicit"
		if title == "" {
			if p.ProjectID != protocol.PAProjectID {
				titleSource = "auto"
			}
			title = deriveAutoTaskTitle(p.Goal)
			if strings.TrimSpace(p.Goal) == "" {
				if atts := extractPromptAttachmentsFromMap(effectiveTriggerPayload); len(atts) > 0 {
					title = deriveAutoAttachmentTitle(atts)
				}
			}
		}

		if effectiveCreateAttempt || insertPipelineEdgeState == "active" {
			if err := incrementPromptAttachmentBlobRefsTx(ctx, tx, effectiveTriggerPayload); err != nil {
				return err
			}
		}

		reqResJSON, err := json.Marshal(p.RequiredResources)
		if err != nil {
			return err
		}
		attemptConfig := maps.Clone(p.DesiredConfig)
		if p.ProjectID == protocol.PAProjectID {
			delete(attemptConfig, "mcps")
		} else {
			normalizeConfigMCPs(attemptConfig)
		}
		if protocol.IsAgyYoloMode(p.Adapter, attemptConfig["mode"]) {
			attemptConfig["mode"] = "yolo"
		}
		taskConfig := maps.Clone(attemptConfig)
		if protocol.IsFullBypassMode(taskConfig["mode"]) && !(protocol.IsAgyYoloMode(p.Adapter, taskConfig["mode"]) && p.TriggerPayload["explicitFullPermission"] == true) {
			delete(taskConfig, "mode")
		}
		normalizeConfigMCPs(taskConfig)
		cfgJSON, err := json.Marshal(taskConfig)
		if err != nil {
			return err
		}
		var idempVal any
		if p.IdempotencyKey != "" {
			idempVal = p.IdempotencyKey
		}

		var partVal, locVal any
		if strings.TrimSpace(p.PartID) != "" {
			partVal = strings.TrimSpace(p.PartID)
		}
		if strings.TrimSpace(p.LocationID) != "" {
			locVal = strings.TrimSpace(p.LocationID)
		}
		var delegatedByVal, delegatedRoleVal any
		if v := strings.TrimSpace(p.DelegatedByAttemptID); v != "" {
			delegatedByVal = v
		}
		if v := strings.TrimSpace(p.DelegatedRole); v != "" {
			delegatedRoleVal = v
		}
		notifyParent := 1
		if p.NotifyParentOnFinish != nil && !*p.NotifyParentOnFinish {
			notifyParent = 0
		}
		normTags := protocol.NormalizeTaskTags(p.Tags)
		tagsJSON := "[]"
		if len(normTags) > 0 {
			if tb, mErr := json.Marshal(normTags); mErr == nil {
				tagsJSON = string(tb)
			}
		}
		initialHopCount := 0
		initialTraceID := newTraceID()
		if p.ActorKind != protocol.ActorHuman && p.ParentTaskID != "" {
			var parentHop int
			var parentTrace string
			if qErr := tx.QueryRowContext(ctx, `SELECT auto_hop_count, trace_id FROM tasks WHERE task_id = ?`, p.ParentTaskID).Scan(&parentHop, &parentTrace); qErr == nil {
				initialHopCount = parentHop
				if strings.TrimSpace(parentTrace) != "" {
					initialTraceID = strings.TrimSpace(parentTrace)
				}
			}
		}

		taskID := newID("tsk")
		_, err = tx.ExecContext(ctx, `
			INSERT INTO tasks (
				task_id, project_id, parent_task_id, root_task_id, settle_policy, barrier_group, after_task_id,
				delegated_by_attempt_id, delegated_role,
				notify_parent_on_finish, delegation_depth,
				title, title_source, goal, tags_json, auto_hop_count, trace_id,
				required_capability, required_resources, preferred_adapter, desired_config_json,
				part_id, location_id,
				state, created_by, idempotency_key, version, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', ?, ?, 1, ?, ?)
		`, taskID, p.ProjectID, parentVal, rootTaskID, settlePolicy, barrierGroup, afterTaskID,
			delegatedByVal, delegatedRoleVal,
			notifyParent, delegationDepth,
			title, titleSource, p.Goal, tagsJSON, initialHopCount, initialTraceID,
			p.RequiredCapability, string(reqResJSON), string(p.Adapter), string(cfgJSON),
			partVal, locVal,
			string(p.CreatedBy), idempVal, now, now)
		if err != nil {
			return fmt.Errorf("insert task: %w", err)
		}

		initProvenance := p.InputProvenance
		if !initProvenance.IsValid() {
			initProvenance = InferInputProvenance(
				p.ActorKind, p.ActorID, p.TriggerKind, effectiveTriggerPayload,
				p.RunnerParentGuard != nil, false, p.ReviewGateBind != nil || p.ReviewGateArbiterBind != nil, p.BusWakeReceipt != nil,
			)
		}
		initTier := ClassifyInitialContinuityTier(p.ProjectID, p.ParentTaskID, p.DelegatedByTaskID, p.ActorKind, initProvenance)
		if err := initTaskContinuityStateTx(ctx, tx, taskID, initTier, p.ActorKind, p.ActorID, initProvenance, now); err != nil {
			return fmt.Errorf("init task_continuity_state: %w", err)
		}

		if p.ParentTaskID == "" && rootTaskID != "" && p.NotifyUpstream {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO wakeup_edges (
					edge_id, from_task_id, to_task_id, kind, policy, forward_delivery, payload_json, state, created_at
				) VALUES (?, ?, ?, 'delegation', 'on_terminal_once', 1, '{}', 'active', ?)
			`, newID("edg"), taskID, rootTaskID, now); err != nil {
				return fmt.Errorf("insert delegation wakeup edge: %w", err)
			}
		}

		if p.ParentTaskID != "" && afterTaskID != "" && insertPipelineEdgeState != "" {
			pipePayload := strings.TrimSpace(p.PipelineRoutePayload)
			if pipePayload == "" {
				pipePayload = "{}"
			}
			var firedAtVal any
			if insertPipelineEdgeState == "fired" {
				firedAtVal = now
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO wakeup_edges (
					edge_id, from_task_id, to_task_id, kind, policy, forward_delivery, payload_json, state, created_at, fired_at
				) VALUES (?, ?, ?, 'pipeline', 'on_succeeded_once', 1, ?, ?, ?, ?)
			`, newID("edg"), afterTaskID, taskID, pipePayload, insertPipelineEdgeState, now, firedAtVal); err != nil {
				return fmt.Errorf("insert pipeline wakeup edge: %w", err)
			}
		}

		if p.ReviewGate != nil {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO task_review_gates (
					worker_task_id, parent_task_id, reviewer_task_id, adapter, desired_config_json,
					rubric, allowed_files_json, closed_decisions_json, arbiter_config_json,
					max_rounds, current_round, state, last_verdict_summary, updated_at
				) VALUES (?, ?, '', ?, ?, ?, ?, ?, ?, ?, 0, 'active', '', ?)
			`, taskID, p.ParentTaskID, string(reviewGateAdapter), reviewGateCfgJSON, reviewGateRubric,
				reviewGateAllowedJSON, reviewGateClosedJSON, reviewGateArbiterJSON,
				reviewGateMaxRounds, now); err != nil {
				return fmt.Errorf("insert task_review_gates: %w", err)
			}
		}

		// Insert optional initial task_sources
		res.Sources = []protocol.TaskSource{}
		for _, input := range p.Sources {
			src, err := insertTaskSourceTx(ctx, tx, taskID, p.ProjectID, input, now)
			if err != nil {
				return fmt.Errorf("insert task source: %w", err)
			}
			res.Sources = append(res.Sources, src)
		}

		evTask, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  p.ProjectID,
			TaskID:     taskID,
			ActorKind:  p.ActorKind,
			ActorID:    p.ActorID,
			Kind:       protocol.EventTaskCreated,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"title":              title,
				"goal":               p.Goal,
				"requiredCapability": p.RequiredCapability,
				"adapter":            p.Adapter,
				"parentTaskId":       p.ParentTaskID,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		res.Events = append(res.Events, evTask)

		// Enroll human-created top-level sessions (including _pa for human OS notifications,
		// plus direct human REST child sessions); enroll watched top-level delegations and
		// feed_alert-spawned top-level tasks with human_subscribed=0 (so they surface in
		// Hebi8 Inbox without spamming desktop notifications); exclude unwatched agent/PA errands.
		if p.RunnerParentGuard == nil && p.ReviewGateBind == nil && p.ReviewGateArbiterBind == nil {
			isTopHuman := isHumanCreatedBy(p.CreatedBy) && p.ParentTaskID == "" &&
				(p.ActorKind == "" || p.ActorKind == protocol.ActorHuman)
			isDirectHumanChild := isHumanCreatedBy(p.CreatedBy) && p.ParentTaskID != "" && p.ActorKind == protocol.ActorHuman
			isWatchedDelegation := p.ParentTaskID == "" && p.ProjectID != protocol.PAProjectID && p.NotifyUpstream && rootTaskID != ""
			isFeedAlertSpawn := p.ParentTaskID == "" && p.ProjectID != protocol.PAProjectID && strings.TrimSpace(p.ActorID) == "bus:spawn:feed_alert"
			if isTopHuman || isDirectHumanChild {
				if err := upsertHumanParticipatedTaskTx(ctx, tx, taskID, now); err != nil {
					return err
				}
				if err := advanceHumanAckSeqTx(ctx, tx, taskID, evTask.Seq); err != nil {
					return err
				}
			} else if isWatchedDelegation || isFeedAlertSpawn {
				if err := upsertWatchedOrFeedTaskTx(ctx, tx, taskID, now); err != nil {
					return err
				}
			}
		}

		if effectiveCreateAttempt {
			att, evAtt, err := createAttemptInTx(ctx, tx, createAttemptTxParams{
				TaskID:            taskID,
				ProjectID:         p.ProjectID,
				MachineID:         p.MachineID,
				Adapter:           p.Adapter,
				PartID:            p.PartID,
				LocationID:        p.LocationID,
				Isolation:         p.Isolation,
				RouteExplicit:     p.RouteExplicit,
				TriggerKind:       p.TriggerKind,
				TriggerPayload:    effectiveTriggerPayload,
				Prompt:            effectiveAttemptPrompt,
				WorktreePath:      p.WorktreePath,
				BaseSHA:           p.BaseSHA,
				InputDeliveryID:   effectiveInputDeliveryID,
				PinInputDelivery:  strings.TrimSpace(p.InputDeliveryID) != "",
				DesiredConfig:     attemptConfig,
				RequiredResources: p.RequiredResources,
				Anchor:            p.Anchor,
				AnchorCapability:  p.AnchorCapability,
				ForceNewSession:   true,
				LeaseTTLMs:        p.LeaseTTLMs,
				ActorKind:         p.ActorKind,
				ActorID:           p.ActorID,
				Now:               now,
			})
			if err != nil {
				return err
			}
			res.Attempt = &att
			res.AttemptPrompt = effectiveAttemptPrompt
			res.Events = append(res.Events, evAtt)
		}

		initialRawBody := p.Goal
		if strings.TrimSpace(initialRawBody) == "" {
			initialRawBody = effectiveAttemptPrompt
		}
		initialAttemptID := ""
		if res.Attempt != nil {
			initialAttemptID = res.Attempt.AttemptID
		}
		if strings.TrimSpace(initialRawBody) != "" {
			if _, err := recordContextInputTx(ctx, tx, recordContextInputTxParams{
				TaskID:     taskID,
				AttemptID:  initialAttemptID,
				ActorKind:  p.ActorKind,
				ActorID:    p.ActorID,
				Provenance: initProvenance,
				RawBody:    initialRawBody,
				CreatedAt:  now,
			}); err != nil {
				return err
			}
		}
		if predFastPathTaskID != "" {
			_, _ = tx.ExecContext(ctx, `
				UPDATE child_parent_notifications
				SET status = 'skipped', last_error = ?, delivered_at = ?
				WHERE child_task_id = ? AND status = 'pending'
			`, fmt.Sprintf("handed off to downstream pipeline task %s", taskID), now, predFastPathTaskID)
		}
		if p.ReviewGateBind != nil {
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_review_gates
				SET reviewer_task_id = ?, pending_step = '', updated_at = ?
				WHERE worker_task_id = ? AND state = 'in_review' AND current_round = ?
			`, taskID, now, strings.TrimSpace(p.ReviewGateBind.WorkerTaskID), p.ReviewGateBind.ExpectedRound); err != nil {
				return fmt.Errorf("bind review gate reviewer: %w", err)
			}
		}
		if p.ReviewGateArbiterBind != nil {
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_review_gates
				SET arbiter_task_id = ?, pending_step = '', updated_at = ?
				WHERE worker_task_id = ? AND state = 'arbitrating' AND pending_step = 'spawn_arbiter'
			`, taskID, now, strings.TrimSpace(p.ReviewGateArbiterBind.WorkerTaskID)); err != nil {
				return fmt.Errorf("bind review gate arbiter: %w", err)
			}
		}

		task, err := loadTaskSummaryTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if p.ParentTaskID != "" {
			childMachineID := strings.TrimSpace(p.MachineID)
			if res.Attempt != nil && res.Attempt.MachineID != "" {
				childMachineID = res.Attempt.MachineID
			}
			spawnPayload := map[string]any{
				"childTaskId":          taskID,
				"projectId":            p.ProjectID,
				"title":                title,
				"role":                 strings.TrimSpace(p.DelegatedRole),
				"delegatedByAttemptId": strings.TrimSpace(p.DelegatedByAttemptID),
				"state":                task.State,
				"adapter":              p.Adapter,
				"machineId":            childMachineID,
			}
			evSpawn, err := insertEventTx(ctx, tx, eventInsert{
				StreamID:   "task:" + p.ParentTaskID,
				ProjectID:  parentProjectID,
				TaskID:     p.ParentTaskID,
				AttemptID:  strings.TrimSpace(p.DelegatedByAttemptID),
				ActorKind:  p.ActorKind,
				ActorID:    p.ActorID,
				Kind:       protocol.EventTaskChildSpawned,
				Visibility: protocol.VisibilityTimeline,
				Payload:    spawnPayload,
				CreatedAt:  now,
			})
			if err != nil {
				return err
			}
			res.Events = append(res.Events, evSpawn)
		}
		res.Task = task
		res.Created = true
		if p.PAIdempotency != nil && strings.TrimSpace(p.PAIdempotency.Key) != "" {
			receipt := protocol.PAActionResult{
				Action:  p.PAIdempotency.Action,
				Status:  "ok",
				Summary: fmt.Sprintf("已为 %s 创建任务 %s", task.ProjectID, task.TaskID),
				Data: map[string]any{
					"taskId":    task.TaskID,
					"projectId": task.ProjectID,
				},
			}
			if res.Attempt != nil {
				receipt.Data["attemptId"] = res.Attempt.AttemptID
			}
			if err := savePAActionReceiptTx(ctx, tx, p.PAIdempotency, receipt, now); err != nil {
				return err
			}
		}
		if p.BusWakeReceipt != nil && strings.TrimSpace(p.BusWakeReceipt.TicketID) != "" {
			rcpt := *p.BusWakeReceipt
			if rcpt.TaskID == "" {
				rcpt.TaskID = task.TaskID
			}
			if err := saveBusWakeReceiptTx(ctx, tx, rcpt, now); err != nil {
				return err
			}
		}
		return nil
	})
	return res, err
}

// BindScratchTaskToProject atomically migrates a task from the built-in _scratch virtual
// project to a real logical project while enforcing all composite foreign keys at COMMIT.
func (s *Store) BindScratchTaskToProject(ctx context.Context, taskID, targetProjectID, actorID string) (protocol.TaskSummary, *protocol.EventRecord, error) {
	var out protocol.TaskSummary
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()
	if actorID == "" {
		actorID = "human"
	}

	if targetProjectID == "" || targetProjectID == protocol.ScratchProjectID {
		return out, nil, fmt.Errorf("%w: target projectId must be a real project", ErrInvalidInput)
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var curProject, curCapability string
		var activeAtt sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT project_id, required_capability, active_attempt_id FROM tasks WHERE task_id = ?`, taskID).Scan(&curProject, &curCapability, &activeAtt)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
		}
		if err != nil {
			return err
		}
		if curProject != protocol.ScratchProjectID {
			return fmt.Errorf("%w: task %s is already bound to project %s", ErrConflict, taskID, curProject)
		}
		if activeAtt.Valid && activeAtt.String != "" {
			return fmt.Errorf("%w: cannot rebind task %s while attempt %s is active", ErrConflict, taskID, activeAtt.String)
		}

		var exists, targetCfgJSON string
		if err := tx.QueryRowContext(ctx, `SELECT project_id, config_json FROM projects WHERE project_id = ? AND archived = 0`, targetProjectID).Scan(&exists, &targetCfgJSON); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: project %s", ErrNotFound, targetProjectID)
			}
			return err
		}

		nextCapability := curCapability
		var targetCfg protocol.ProjectConfig
		if err := json.Unmarshal([]byte(targetCfgJSON), &targetCfg); err == nil {
			if targetCfg.DefaultCapability != "" {
				if nextCapability == "" || (len(targetCfg.Anchors) > 0 && targetCfg.Anchors[nextCapability].Machine == "") {
					nextCapability = targetCfg.DefaultCapability
				}
			}
		}

		// Defer composite FK verification to COMMIT so parent + all child tables update atomically.
		if _, err := tx.ExecContext(ctx, `PRAGMA defer_foreign_keys = ON`); err != nil {
			return fmt.Errorf("defer foreign keys: %w", err)
		}

		tables := []string{
			"tasks",
			"agent_sessions",
			"attempts",
			"task_pending_inputs",
			"deliveries",
			"ryugi_bindings",
			"annotations",
			"approvals",
			"inbox_items",
			"task_sources",
			"board_messages",
			"board_members",
			"human_participated_tasks",
			"events",
		}
		for _, tbl := range tables {
			if _, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE %s SET project_id = ? WHERE task_id = ?`, tbl), targetProjectID, taskID); err != nil {
				return fmt.Errorf("rebind %s: %w", tbl, err)
			}
		}
		// B14: Lock & terminate all prior _scratch ACP sessions (and close any provisional passive expiry)
		// so the next project turn MUST open a fresh session in the project's worktree.
		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions
			SET locked = 1, runtime_state = 'dead', provider_session_id = NULL,
			    closed_at = COALESCE(closed_at, ?), last_activity_at = ?
			WHERE task_id = ?
		`, now, now, taskID); err != nil {
			return fmt.Errorf("lock prior scratch sessions: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE attempts
			SET error_code = 'RUNNER_LEASE_LOST', wave2_settled = 1
			WHERE task_id = ? AND state = 'expired' AND error_code = ?
		`, taskID, provisionalExpiredErrorCode); err != nil {
			return fmt.Errorf("finalize provisional scratch expiry: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks SET required_capability = ?, version = version + 1, updated_at = ? WHERE task_id = ?
		`, nextCapability, now, taskID); err != nil {
			return err
		}

		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  targetProjectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventTaskProjectBound,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"fromProjectId": protocol.ScratchProjectID,
				"toProjectId":   targetProjectID,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		emitted = &ev

		task, err := loadTaskSummaryTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		out = task
		return nil
	})
	return out, emitted, err
}

// GetTask loads a single TaskSummary by taskID.
func (s *Store) GetTask(ctx context.Context, taskID string) (protocol.TaskSummary, error) {
	var out protocol.TaskSummary
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = loadTaskSummaryTx(ctx, tx, taskID)
		return err
	})
	return out, err
}

func loadTaskSummaryTx(ctx context.Context, tx *sql.Tx, taskID string) (protocol.TaskSummary, error) {
	row := tx.QueryRowContext(ctx, taskSummarySelectSQL+` WHERE t.task_id = ?`, taskID)
	ts, err := scanTaskSummary(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ts, fmt.Errorf("%w: task %s", ErrNotFound, taskID)
	}
	return ts, err
}

// GetTaskExecutionDefaults returns the persisted desired_config_json and required_resources
// on a task so fork_new_session inherits parent task execution defaults when not overridden (S2).
func (s *Store) GetTaskExecutionDefaults(ctx context.Context, taskID string) (map[string]string, []string, error) {
	cfg := map[string]string{}
	res := []string{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var cfgJSON, resJSON sql.NullString
		var adapter string
		err := tx.QueryRowContext(ctx, `
			SELECT desired_config_json, required_resources, preferred_adapter FROM tasks WHERE task_id = ?
		`, taskID).Scan(&cfgJSON, &resJSON, &adapter)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
		}
		if err != nil {
			return err
		}
		if cfgJSON.Valid && cfgJSON.String != "" {
			_ = json.Unmarshal([]byte(cfgJSON.String), &cfg)
			if protocol.IsFullBypassMode(cfg["mode"]) {
				if protocol.IsAgyYoloMode(protocol.Adapter(adapter), cfg["mode"]) {
					cfg["mode"] = "yolo"
				} else {
					delete(cfg, "mode")
				}
			}
		}
		if resJSON.Valid && resJSON.String != "" {
			_ = json.Unmarshal([]byte(resJSON.String), &res)
		}
		return nil
	})
	return cfg, res, err
}

func deriveAutoTaskTitle(goal string) string {
	title := strings.TrimSpace(goal)
	if nl := strings.IndexByte(title, '\n'); nl > 0 {
		title = title[:nl]
	}
	if len([]rune(title)) > 80 {
		title = string([]rune(title)[:80])
	}
	if title == "" {
		return "Untitled Task"
	}
	return title
}

// AgentSessionTitleParams describes an ACP session_info_update title bound to a session.
type AgentSessionTitleParams struct {
	MachineID         string
	TaskID            string
	Adapter           protocol.Adapter
	WBSessionID       string
	ProviderSessionID string
	Title             string
	ObservedAt        int64
}

// ApplyAgentSessionTitle updates a task's title from an ACP session_info_update when the task
// does not have an explicit user-provided title and the update matches the current session binding.
func (s *Store) ApplyAgentSessionTitle(ctx context.Context, p AgentSessionTitleParams) (string, bool, *protocol.EventRecord, error) {
	p.TaskID = strings.TrimSpace(p.TaskID)
	p.MachineID = strings.TrimSpace(p.MachineID)
	p.WBSessionID = strings.TrimSpace(p.WBSessionID)
	p.ProviderSessionID = strings.TrimSpace(p.ProviderSessionID)
	if protocol.SanitizeAgentSessionTitle(p.Title) == "" || p.TaskID == "" || p.WBSessionID == "" {
		return "", false, nil, nil
	}
	var (
		applied string
		changed bool
		emitted *protocol.EventRecord
	)
	now := time.Now().UnixMilli()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var err error
		applied, changed, emitted, err = applyAgentSessionTitleTx(ctx, tx, p, now)
		return err
	})
	return applied, changed, emitted, err
}

func applyAgentSessionTitleTx(ctx context.Context, tx *sql.Tx, p AgentSessionTitleParams, now int64) (string, bool, *protocol.EventRecord, error) {
	clean := protocol.SanitizeAgentSessionTitle(p.Title)
	taskID := strings.TrimSpace(p.TaskID)
	wbSessionID := strings.TrimSpace(p.WBSessionID)
	machineID := strings.TrimSpace(p.MachineID)
	provSID := strings.TrimSpace(p.ProviderSessionID)
	if clean == "" || taskID == "" || wbSessionID == "" {
		return "", false, nil, nil
	}
	var (
		projectID, curTitle, titleSource, titleSessionID string
		titleObservedAt                                  int64
		parentTaskID                                     sql.NullString
		archivedAt                                       sql.NullInt64
	)
	err := tx.QueryRowContext(ctx, `
		SELECT project_id, parent_task_id, title, title_source, title_session_id, title_observed_at, archived_at
		FROM tasks WHERE task_id = ?
	`, taskID).Scan(&projectID, &parentTaskID, &curTitle, &titleSource, &titleSessionID, &titleObservedAt, &archivedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil, nil
	}
	if err != nil {
		return "", false, nil, err
	}
	if archivedAt.Valid || projectID == protocol.PAProjectID || titleSource == "explicit" {
		return curTitle, false, nil, nil
	}

	var (
		curMachineID, curAdapter, curWBSessionID, curProvSID, curRuntimeState string
		curLocked                                                             int
	)
	err = tx.QueryRowContext(ctx, `
		SELECT a.machine_id, a.adapter, COALESCE(a.wb_session_id, ''),
		       COALESCE(s.provider_session_id, ''), COALESCE(s.runtime_state, ''), COALESCE(s.locked, 0)
		FROM attempts a
		LEFT JOIN agent_sessions s ON s.wb_session_id = a.wb_session_id
		WHERE a.task_id = ? AND a.trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
		ORDER BY a.attempt_no DESC
		LIMIT 1
	`, taskID).Scan(&curMachineID, &curAdapter, &curWBSessionID, &curProvSID, &curRuntimeState, &curLocked)
	if errors.Is(err, sql.ErrNoRows) {
		return curTitle, false, nil, nil
	}
	if err != nil {
		return "", false, nil, err
	}
	if (machineID != "" && curMachineID != machineID) ||
		(p.Adapter != "" && curAdapter != string(p.Adapter)) ||
		curWBSessionID == "" || curWBSessionID != wbSessionID ||
		curLocked != 0 || curRuntimeState == string(protocol.SessionDead) ||
		(provSID != "" && curProvSID != "" && curProvSID != provSID) {
		return curTitle, false, nil, nil
	}
	if titleSessionID == wbSessionID && titleObservedAt > 0 && (p.ObservedAt <= 0 || p.ObservedAt <= titleObservedAt) {
		return curTitle, false, nil, nil
	}

	if now <= 0 {
		now = time.Now().UnixMilli()
	}
	nextObservedAt := max(p.ObservedAt, 0)
	if curTitle == clean && titleSource == "agent" {
		if titleSessionID != wbSessionID || nextObservedAt > titleObservedAt {
			_, _ = tx.ExecContext(ctx, `UPDATE tasks SET title_session_id = ?, title_observed_at = ? WHERE task_id = ?`, wbSessionID, nextObservedAt, taskID)
		}
		return curTitle, false, nil, nil
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET title = ?, title_source = 'agent', title_session_id = ?, title_observed_at = ?,
		    version = version + 1, updated_at = ?
		WHERE task_id = ?
	`, clean, wbSessionID, nextObservedAt, now, taskID); err != nil {
		return "", false, nil, err
	}
	actorID := strings.TrimSpace(string(p.Adapter))
	if actorID == "" {
		actorID = curAdapter
	}
	if actorID == "" {
		actorID = "agent"
	}
	payload := map[string]any{
		"taskId":        taskID,
		"title":         clean,
		"previousTitle": curTitle,
		"source":        "agent",
	}
	if parentTaskID.Valid && strings.TrimSpace(parentTaskID.String) != "" {
		payload["parentTaskId"] = strings.TrimSpace(parentTaskID.String)
	}
	ev, err := insertEventTx(ctx, tx, eventInsert{
		StreamID:   "task:" + taskID,
		ProjectID:  projectID,
		TaskID:     taskID,
		ActorKind:  protocol.ActorAgent,
		ActorID:    actorID,
		Kind:       protocol.EventTaskRenamed,
		Visibility: protocol.VisibilityTimeline,
		Payload:    payload,
		CreatedAt:  now,
	})
	if err != nil {
		return "", false, nil, err
	}
	return clean, true, &ev, nil
}

func normalizeConfigMCPs(cfg map[string]string) {
	if cfg == nil {
		return
	}
	raw, exists := cfg["mcps"]
	if !exists {
		return
	}
	if norm := protocol.FormatMCPNamesCSV(protocol.NormalizeMCPNamesCSV(raw)); norm != "" {
		cfg["mcps"] = norm
	} else {
		delete(cfg, "mcps")
	}
}

// UpdateTaskMCPs atomically updates the canonical external MCP attachment list in
// tasks.desired_config_json["mcps"], bumps version/updated_at, and emits EventTaskUpdated.
func (s *Store) UpdateTaskMCPs(ctx context.Context, taskID string, mcps []string, actorID string) (protocol.TaskSummary, map[string]string, *protocol.EventRecord, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return protocol.TaskSummary{}, nil, nil, fmt.Errorf("%w: taskId is required", ErrInvalidInput)
	}
	for _, raw := range mcps {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if !protocol.IsValidMCPName(name) {
			return protocol.TaskSummary{}, nil, nil, fmt.Errorf("%w: invalid or reserved MCP server name %q", ErrInvalidInput, name)
		}
	}
	normList := protocol.NormalizeMCPNames(mcps)
	normCSV := protocol.FormatMCPNamesCSV(normList)
	if strings.TrimSpace(actorID) == "" {
		actorID = "human"
	}

	var (
		task       protocol.TaskSummary
		runtimeCfg map[string]string
		emitted    *protocol.EventRecord
	)
	now := time.Now().UnixMilli()
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var (
			projectID, prefAdapter, desiredCfgJSON string
			parentTaskID                           sql.NullString
			archivedAt                             sql.NullInt64
		)
		if err := tx.QueryRowContext(ctx, `
			SELECT project_id, parent_task_id, preferred_adapter, desired_config_json, archived_at
			FROM tasks WHERE task_id = ?
		`, taskID).Scan(&projectID, &parentTaskID, &prefAdapter, &desiredCfgJSON, &archivedAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, taskID)
		}
		if projectID == protocol.PAProjectID && normCSV != "" {
			return fmt.Errorf("%w: PA/Hebi8 session cannot attach external MCP servers", ErrInvalidInput)
		}

		cfg := map[string]string{}
		if strings.TrimSpace(desiredCfgJSON) != "" {
			if err := json.Unmarshal([]byte(desiredCfgJSON), &cfg); err != nil {
				return err
			}
		}
		if normCSV != "" {
			cfg["mcps"] = normCSV
		} else {
			delete(cfg, "mcps")
		}
		cfgBytes, err := json.Marshal(cfg)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET desired_config_json = ?, version = version + 1, updated_at = ?
			WHERE task_id = ?
		`, string(cfgBytes), now, taskID); err != nil {
			return err
		}
		loaded, err := loadTaskSummaryTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		task = loaded

		if len(cfg) > 0 {
			rc := maps.Clone(cfg)
			if protocol.IsFullBypassMode(rc["mode"]) {
				if protocol.IsAgyYoloMode(protocol.Adapter(prefAdapter), rc["mode"]) {
					rc["mode"] = "yolo"
				} else {
					delete(rc, "mode")
				}
			}
			if len(rc) > 0 {
				runtimeCfg = rc
			}
		}

		payload := map[string]any{
			"taskId": taskID,
			"mcps":   normList,
		}
		if parentTaskID.Valid && strings.TrimSpace(parentTaskID.String) != "" {
			payload["parentTaskId"] = strings.TrimSpace(parentTaskID.String)
		}
		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventTaskUpdated,
			Visibility: protocol.VisibilityTimeline,
			Payload:    payload,
			CreatedAt:  now,
		})
		if err != nil {
			return err
		}
		emitted = &ev
		return nil
	})
	return task, runtimeCfg, emitted, err
}
