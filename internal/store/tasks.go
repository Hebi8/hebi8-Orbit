package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// AttemptRecord extends AttemptView with internal scheduling & lease fields.
type AttemptRecord struct {
	protocol.AttemptView
	WBSessionID                  string
	ProviderSessionID            string
	SessionCWD                   string
	SessionLocked                bool
	SessionLastSyncedAttemptNo   int
	SessionLastSyncedDecisionSeq int64
	DispatchedDecisionSeq        int64
	PromptDispatched             bool
	InputDeliveryID              string
	TriggerPayloadJSON           string
	DesiredConfig                map[string]string
	RequiredResources            []string
	Anchor                       *protocol.ProjectAnchorConfig
	AnchorCapability             string
	LeaseToken                   string
	LeaseExpiresAt               int64
	LastAckedOutbox              int64
	RunnerInstanceID             string
	ResumeState                  string
	TargetEnv                    string
	DeployPhase                  string
	CancelRequested              bool
	CancelReasonKind             string
	SteerInputID                 string
	Hebi8InboxAckJSON            string
}

type storedAttemptAnchor struct {
	Capability string                        `json:"capability,omitempty"`
	Anchor     *protocol.ProjectAnchorConfig `json:"anchor,omitempty"`
}

// AgentSessionRecord stores an underlying ACP session row.
type AgentSessionRecord struct {
	WBSessionID         string
	TaskID              string
	ProjectID           string
	MachineID           string
	Adapter             protocol.SessionAdapter
	ProviderSessionID   string
	CWD                 string
	DesiredConfigJSON   string
	RuntimeState        protocol.SessionRuntimeState
	Locked              bool
	LastSyncedAttemptNo int
	LastActivityAt      int64
	CreatedAt           int64
}

// CreateTaskParams specifies validated parameters for atomic task (+ optional attempt) creation.
type CreateTaskParams struct {
	ProjectID            string
	ParentTaskID         string
	DelegatedByTaskID    string
	NotifyUpstream       bool
	SettlePolicy         string
	BarrierGroup         string
	AfterTaskID          string
	ReviewGate           *protocol.ReviewGateSpec
	PipelineRoutePayload string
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
	BusWakeReceipt       *BusWakeReceipt
	ReviewGateBind       *ReviewGateBindSpec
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
			if parentProjectID == protocol.PAProjectID {
				return fmt.Errorf("%w: parent task %s belongs to %s", ErrPANoSubsessions, p.ParentTaskID, protocol.PAProjectID)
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
				predGateLocked := predGateState == "active" || predGateState == "in_review" || predGateState == "revising"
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
			rgCfg := map[string]string{}
			if m := strings.TrimSpace(p.ReviewGate.Model); m != "" {
				rgCfg["model"] = m
			}
			if ef := strings.TrimSpace(p.ReviewGate.Effort); ef != "" {
				rgCfg["thought_level"] = ef
			}
			b, err := json.Marshal(rgCfg)
			if err != nil {
				return err
			}
			reviewGateCfgJSON = string(b)
		}

		title := strings.TrimSpace(p.Title)
		if title == "" {
			title = strings.TrimSpace(p.Goal)
			if nl := strings.IndexByte(title, '\n'); nl > 0 {
				title = title[:nl]
			}
			if len([]rune(title)) > 80 {
				title = string([]rune(title)[:80])
			}
		}
		if title == "" {
			title = "Untitled Task"
		}

		reqResJSON, err := json.Marshal(p.RequiredResources)
		if err != nil {
			return err
		}
		attemptConfig := maps.Clone(p.DesiredConfig)
		if protocol.IsAgyYoloMode(p.Adapter, attemptConfig["mode"]) {
			attemptConfig["mode"] = "yolo"
		}
		taskConfig := maps.Clone(attemptConfig)
		if protocol.IsFullBypassMode(taskConfig["mode"]) && !(protocol.IsAgyYoloMode(p.Adapter, taskConfig["mode"]) && p.TriggerPayload["explicitFullPermission"] == true) {
			delete(taskConfig, "mode")
		}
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
				title, goal, tags_json, auto_hop_count, trace_id,
				required_capability, required_resources, preferred_adapter, desired_config_json,
				part_id, location_id,
				state, created_by, idempotency_key, version, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'queued', ?, ?, 1, ?, ?)
		`, taskID, p.ProjectID, parentVal, rootTaskID, settlePolicy, barrierGroup, afterTaskID,
			delegatedByVal, delegatedRoleVal,
			notifyParent, delegationDepth,
			title, p.Goal, tagsJSON, initialHopCount, initialTraceID,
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
				p.RunnerParentGuard != nil, false, p.ReviewGateBind != nil, p.BusWakeReceipt != nil,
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
					rubric, max_rounds, current_round, state, last_verdict_summary, updated_at
				) VALUES (?, ?, '', ?, ?, ?, ?, 0, 'active', '', ?)
			`, taskID, p.ParentTaskID, string(reviewGateAdapter), reviewGateCfgJSON, reviewGateRubric, reviewGateMaxRounds, now); err != nil {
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

		// Implicitly enroll human-created non-_pa top-level sessions (and direct human REST child sessions)
		// into Hebi8's participated inbox; pure agent-spawned background children stay excluded.
		if p.ProjectID != protocol.PAProjectID && p.RunnerParentGuard == nil && p.ReviewGateBind == nil && isHumanCreatedBy(p.CreatedBy) {
			isTopHuman := p.ParentTaskID == "" && (p.ActorKind == "" || p.ActorKind == protocol.ActorHuman)
			isDirectHumanChild := p.ParentTaskID != "" && p.ActorKind == protocol.ActorHuman
			if isTopHuman || isDirectHumanChild {
				if err := upsertHumanParticipatedTaskTx(ctx, tx, taskID, now); err != nil {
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
		_, _ = tx.ExecContext(ctx, `
			UPDATE task_rollover_state
			SET pending_switch_json = '', active_run_id = '', active_phase = '', active_attempt_id = '',
			    pending_settlement_json = '', cancel_intent_kind = '', cancel_steer_input_id = '', updated_at = ?
			WHERE task_id = ?
		`, now, taskID)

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

// CreateNextAttemptParams configures creating a subsequent Attempt for an existing Task.
type CreateNextAttemptParams struct {
	TaskID            string
	MachineID         string
	Adapter           protocol.Adapter
	PartID            string
	LocationID        string
	Isolation         protocol.LocationIsolation
	RouteExplicit     bool
	TriggerKind       protocol.TriggerKind
	TriggerPayload    map[string]any
	Prompt            string
	WorktreePath      string
	BaseSHA           string
	InputDeliveryID   string
	DesiredConfig     map[string]string
	RequiredResources []string
	Anchor            *protocol.ProjectAnchorConfig
	AnchorCapability  string
	ForceNewSession   bool
	VerifiedSite      bool
	VerifiedAttemptID string
	LeaseTTLMs        int64
	ActorKind         protocol.ActorKind
	ActorID           string
	InputProvenance   protocol.InputProvenanceKind
}

// checkNeedsVerificationTx enforces B11 across ALL continuation entry points.
// If the task's most recent attempt ended in needs_verification, callers MUST provide
// verifiedSite=true (and, if verifiedAttemptID is non-empty, it must match that attempt).
func checkNeedsVerificationTx(ctx context.Context, tx *sql.Tx, taskID string, verifiedSite bool, verifiedAttemptID string) (*AttemptRecord, error) {
	var lastAttemptID string
	err := tx.QueryRowContext(ctx, `
		SELECT attempt_id FROM attempts
		WHERE task_id = ? AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
		ORDER BY attempt_no DESC LIMIT 1
	`, taskID).Scan(&lastAttemptID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	lastAtt, err := loadAttemptRecordTx(ctx, tx, lastAttemptID)
	if err != nil {
		return nil, err
	}
	if lastAtt.State == protocol.AttemptNeedsVerification {
		if !verifiedSite {
			return &lastAtt, fmt.Errorf("%w: previous attempt %s is in needs_verification; pass verifiedSite=true after inspecting state", ErrVerificationRequired, lastAtt.AttemptID)
		}
		if id := strings.TrimSpace(verifiedAttemptID); id != "" && id != lastAtt.AttemptID {
			return &lastAtt, fmt.Errorf("%w: verifiedAttemptId %q does not match needs_verification attempt %q", ErrVerificationRequired, verifiedAttemptID, lastAtt.AttemptID)
		}
	}
	return &lastAtt, nil
}

// CreateNextAttempt atomically starts a new Attempt for an idle Task.
// Rejects with ErrConflict if an active attempt already exists, or ErrVerificationRequired
// when continuing after a needs_verification attempt without verifiedSite=true.
func (s *Store) CreateNextAttempt(ctx context.Context, p CreateNextAttemptParams) (protocol.TaskSummary, AttemptRecord, []protocol.EventRecord, error) {
	var task protocol.TaskSummary
	var att AttemptRecord
	var events []protocol.EventRecord
	now := time.Now().UnixMilli()
	if p.LeaseTTLMs <= 0 {
		p.LeaseTTLMs = 45000
	}
	if p.ActorKind == "" {
		p.ActorKind = protocol.ActorHuman
	}
	if p.ActorID == "" {
		p.ActorID = string(p.ActorKind)
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID, taskGoal, taskStateStr string
		var activeAttID, latestDlvID, desiredCfgJSON, reqResJSON sql.NullString
		var archivedAt sql.NullInt64
		var prefAdapter string
		err := tx.QueryRowContext(ctx, `
			SELECT project_id, state, goal, active_attempt_id, latest_delivery_id, preferred_adapter, desired_config_json, required_resources, archived_at
			FROM tasks WHERE task_id = ?
		`, p.TaskID).Scan(&projectID, &taskStateStr, &taskGoal, &activeAttID, &latestDlvID, &prefAdapter, &desiredCfgJSON, &reqResJSON, &archivedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, p.TaskID)
		}
		if err != nil {
			return err
		}
		if archivedAt.Valid {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, p.TaskID)
		}
		if activeAttID.Valid && activeAttID.String != "" {
			return fmt.Errorf("%w: task %s already has active attempt %s", ErrConflict, p.TaskID, activeAttID.String)
		}
		if protocol.TaskState(taskStateStr) == protocol.TaskStateQueued {
			if waitingPipe, wErr := hasActiveIncomingPipelineEdgeTx(ctx, tx, p.TaskID); wErr != nil {
				return wErr
			} else if waitingPipe {
				return fmt.Errorf("%w: task %s is waiting on an active predecessor pipeline task", ErrConflict, p.TaskID)
			}
		}

		// B11: Unified needs_verification gate across ALL continuation entry points
		lastAtt, err := checkNeedsVerificationTx(ctx, tx, p.TaskID, p.VerifiedSite, p.VerifiedAttemptID)
		if err != nil {
			return err
		}

		adapter := p.Adapter
		if adapter == "" {
			adapter = protocol.Adapter(prefAdapter)
		}
		desiredCfg := maps.Clone(p.DesiredConfig)
		if len(desiredCfg) == 0 && desiredCfgJSON.Valid {
			desiredCfg = map[string]string{}
			_ = json.Unmarshal([]byte(desiredCfgJSON.String), &desiredCfg)
			if protocol.IsFullBypassMode(desiredCfg["mode"]) {
				if protocol.Adapter(prefAdapter) == protocol.AdapterAgy && protocol.IsAgyYoloMode(adapter, desiredCfg["mode"]) {
					desiredCfg["mode"] = "yolo"
				} else {
					delete(desiredCfg, "mode")
				}
			}
		} else if protocol.IsAgyYoloMode(adapter, desiredCfg["mode"]) {
			desiredCfg["mode"] = "yolo"
		}
		reqResources := p.RequiredResources
		if reqResources == nil {
			reqResources = []string{}
			if reqResJSON.Valid && reqResJSON.String != "" {
				_ = json.Unmarshal([]byte(reqResJSON.String), &reqResources)
			}
		}
		inputDeliveryID := p.InputDeliveryID
		if inputDeliveryID == "" && latestDlvID.Valid {
			inputDeliveryID = latestDlvID.String
		}

		prompt := p.Prompt
		triggerPayload := cloneMap(p.TriggerPayload)
		if protocol.IsAgyYoloMode(adapter, desiredCfg["mode"]) {
			triggerPayload["explicitFullPermission"] = true
		}
		if lastAtt != nil && p.TriggerKind == protocol.TriggerRetry && lastAtt.TriggerPayloadJSON != "" {
			var prevPayload map[string]any
			if err := json.Unmarshal([]byte(lastAtt.TriggerPayloadJSON), &prevPayload); err == nil {
				if strings.TrimSpace(prompt) == "" {
					if prevPrompt, ok := prevPayload["prompt"].(string); ok && strings.TrimSpace(prevPrompt) != "" {
						prompt = prevPrompt
					}
				}
				if _, ok := triggerPayload["annotationIds"]; !ok {
					if prevAnns, ok := prevPayload["annotationIds"]; ok {
						triggerPayload["annotationIds"] = prevAnns
					}
				}
			}
		}
		if p.TriggerKind == protocol.TriggerRetry {
			if strings.TrimSpace(prompt) == "" {
				prompt = taskGoal
			}
			if note := stringField(triggerPayload, "note"); note != "" && !strings.Contains(prompt, note) {
				prompt = prompt + "\n\n重试补充说明: " + note
			}
			triggerPayload["prompt"] = prompt
		}
		if lastAtt != nil && lastAtt.State == protocol.AttemptNeedsVerification {
			triggerPayload["verifiedAttemptId"] = lastAtt.AttemptID
		}

		// Resolve any previous blocked inbox card for the last attempt when retrying/continuing
		if lastAtt != nil {
			_, _ = tx.ExecContext(ctx, `
				UPDATE inbox_items SET state = 'resolved', resolved_at = ?, updated_at = ?
				WHERE inbox_id = ? AND state = 'open'
			`, now, now, "inb:blk:"+lastAtt.AttemptID)
		}
		if p.ActorKind == protocol.ActorHuman {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET auto_hop_count = 0, trace_id = ? WHERE task_id = ?
			`, newTraceID(), p.TaskID); err != nil {
				return err
			}
		}

		createdAtt, evAtt, err := createAttemptInTx(ctx, tx, createAttemptTxParams{
			TaskID:            p.TaskID,
			ProjectID:         projectID,
			MachineID:         p.MachineID,
			Adapter:           adapter,
			PartID:            p.PartID,
			LocationID:        p.LocationID,
			Isolation:         p.Isolation,
			TriggerKind:       p.TriggerKind,
			TriggerPayload:    triggerPayload,
			Prompt:            prompt,
			WorktreePath:      p.WorktreePath,
			BaseSHA:           p.BaseSHA,
			InputDeliveryID:   inputDeliveryID,
			DesiredConfig:     desiredCfg,
			RequiredResources: reqResources,
			Anchor:            p.Anchor,
			AnchorCapability:  p.AnchorCapability,
			ForceNewSession:   p.ForceNewSession,
			LeaseTTLMs:        p.LeaseTTLMs,
			ActorKind:         p.ActorKind,
			ActorID:           p.ActorID,
			Now:               now,
		})
		if err != nil {
			return err
		}

		if lastAtt != nil && p.TriggerKind == protocol.TriggerRetry {
			if _, err := tx.ExecContext(ctx, `
				UPDATE task_review_gates
				SET revise_attempt_id = ?, updated_at = ?
				WHERE worker_task_id = ? AND state = 'revising' AND revise_input_id = '' AND revise_attempt_id = ?
			`, createdAtt.AttemptID, now, p.TaskID, lastAtt.AttemptID); err != nil {
				return fmt.Errorf("rebind review gate revision attempt on retry: %w", err)
			}
		}

		// B11: Never leave queued annotations stranded on a terminal needs_verification attempt.
		// On retry, carry them forward onto the new attempt; on other continuations, release them back to open.
		if lastAtt != nil && lastAtt.State == protocol.AttemptNeedsVerification {
			if err := resetParentChildNotificationBackoffTx(ctx, tx, p.TaskID); err != nil {
				return err
			}
			if p.TriggerKind == protocol.TriggerRetry {
				if _, err := tx.ExecContext(ctx, `
					UPDATE annotations SET triggered_attempt_id = ?
					WHERE triggered_attempt_id = ? AND status = 'queued'
				`, createdAtt.AttemptID, lastAtt.AttemptID); err != nil {
					return err
				}
			} else {
				if err := releaseQueuedAnnotationsTx(ctx, tx, lastAtt.AttemptID); err != nil {
					return err
				}
			}
		}

		att = createdAtt
		events = append(events, evAtt)
		if strings.TrimSpace(prompt) != "" && p.TriggerKind != protocol.TriggerRetry && !p.TriggerKind.IsInternalRollover() {
			nextProv := p.InputProvenance
			if !nextProv.IsValid() {
				nextProv = InferInputProvenance(p.ActorKind, p.ActorID, p.TriggerKind, triggerPayload, false, false, false, false)
			}
			rec, rErr := recordContextInputTx(ctx, tx, recordContextInputTxParams{
				TaskID:     p.TaskID,
				AttemptID:  createdAtt.AttemptID,
				ActorKind:  p.ActorKind,
				ActorID:    p.ActorID,
				Provenance: nextProv,
				RawBody:    prompt,
				CreatedAt:  now,
			})
			if rErr != nil {
				return rErr
			}
			if p.ActorKind == protocol.ActorHuman && nextProv.IsTrustedHuman() && rec.HasVerifiedHuman {
				if _, pErr := promoteWorkerToInteractiveTx(ctx, tx, p.TaskID, rec.InputID, now); pErr != nil {
					return pErr
				}
			}
		}

		task, err = loadTaskSummaryTx(ctx, tx, p.TaskID)
		return err
	})
	return task, att, events, err
}

type createAttemptTxParams struct {
	TaskID            string
	ProjectID         string
	MachineID         string
	Adapter           protocol.Adapter
	PartID            string
	LocationID        string
	Isolation         protocol.LocationIsolation
	RouteExplicit     bool
	TriggerKind       protocol.TriggerKind
	TriggerPayload    map[string]any
	Prompt            string
	WorktreePath      string
	BaseSHA           string
	InputDeliveryID   string
	DesiredConfig     map[string]string
	RequiredResources []string
	Anchor            *protocol.ProjectAnchorConfig
	AnchorCapability  string
	ForceNewSession   bool
	LeaseTTLMs        int64
	ActorKind         protocol.ActorKind
	ActorID           string
	Now               int64
}

func createAttemptInTx(ctx context.Context, tx *sql.Tx, p createAttemptTxParams) (AttemptRecord, protocol.EventRecord, error) {
	if p.Now == 0 {
		p.Now = time.Now().UnixMilli()
	}
	if p.LeaseTTLMs <= 0 {
		p.LeaseTTLMs = 45000
	}
	if p.DesiredConfig == nil {
		p.DesiredConfig = map[string]string{}
	}
	if p.TriggerPayload == nil {
		p.TriggerPayload = map[string]any{}
	}
	if _, ok := p.TriggerPayload["initiatorActorKind"]; !ok && p.ActorKind != "" {
		p.TriggerPayload["initiatorActorKind"] = string(p.ActorKind)
	}
	if _, ok := p.TriggerPayload["initiatorActorId"]; !ok && strings.TrimSpace(p.ActorID) != "" {
		p.TriggerPayload["initiatorActorId"] = strings.TrimSpace(p.ActorID)
	}
	if p.Prompt != "" {
		if _, ok := p.TriggerPayload["prompt"]; !ok {
			p.TriggerPayload["prompt"] = p.Prompt
		}
	}

	// Enforce active child quota uniformly across ALL attempt creation & reactivation paths
	// (CreateTask, follow-up, retry, queue dispatch, annotation dispatch).
	var taskParentID sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT parent_task_id FROM tasks WHERE task_id = ?`, p.TaskID).Scan(&taskParentID); err != nil {
		return AttemptRecord{}, protocol.EventRecord{}, err
	}
	if taskParentID.Valid && strings.TrimSpace(taskParentID.String) != "" {
		if err := checkActiveChildLimitTx(ctx, tx, strings.TrimSpace(taskParentID.String), p.TaskID); err != nil {
			return AttemptRecord{}, protocol.EventRecord{}, err
		}
	}

	machineID := p.MachineID
	if machineID == "" {
		err := tx.QueryRowContext(ctx, `
			SELECT machine_id FROM machines
			ORDER BY CASE WHEN transport_mode = 'local_ws' THEN 0 ELSE 1 END, machine_id ASC
			LIMIT 1
		`).Scan(&machineID)
		if errors.Is(err, sql.ErrNoRows) {
			machineID = "hub-node"
			_, err = tx.ExecContext(ctx, `
				INSERT INTO machines (machine_id, transport_mode, status, capabilities_json, resources_json, last_seen_at, updated_at)
				VALUES (?, 'local_ws', 'online', '["primary-dev"]', '{}', ?, ?)
			`, machineID, p.Now, p.Now)
			if err != nil {
				return AttemptRecord{}, protocol.EventRecord{}, err
			}
		} else if err != nil {
			return AttemptRecord{}, protocol.EventRecord{}, err
		}
	}

	var nextAttemptNo int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(attempt_no), 0) + 1 FROM attempts WHERE task_id = ?`, p.TaskID).Scan(&nextAttemptNo); err != nil {
		return AttemptRecord{}, protocol.EventRecord{}, err
	}
	if nextAttemptNo > 1 && !p.TriggerKind.IsInternalRollover() {
		if _, err := tx.ExecContext(ctx, `
			UPDATE attempts
			SET error_code = 'RUNNER_LEASE_LOST',
			    wave2_settled = 1
			WHERE task_id = ? AND attempt_no < ?
			  AND state = 'expired' AND error_code = ?
		`, p.TaskID, nextAttemptNo, provisionalExpiredErrorCode); err != nil {
			return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("retire superseded provisional expiry on %s: %w", p.TaskID, err)
		}
	}

	// Capture explicit user session reset (fork_new_session) BEFORE checking Hebi8 pending fold opening,
	// so an explicit reset never inherits a stale pending fold opening and advances both attempt & event reset floors.
	wasExplicitReset := p.ForceNewSession &&
		p.TriggerKind != protocol.TriggerRolloverRenew &&
		strings.TrimSpace(stringField(p.TriggerPayload, "rolloverFallbackHeader")) == "" &&
		int64Field(p.TriggerPayload, "hebi8OpeningGeneration") == 0

	// Atomically consult Hebi8 Fold-Rollover generation state inside this SAME BEGIN IMMEDIATE tx:
	// ensures no concurrent follow-up/retry/queue-drain can ever reuse a pre-fold session or miss the opening!
	// Leading '/' slash commands (e.g. /compact) MUST NOT trigger or consume the pending fold opening.
	// Explicit resets (fork_new_session) clear any pending fold opening rather than injecting pre-reset history.
	isSlashPrompt := strings.HasPrefix(strings.TrimSpace(p.Prompt), "/")
	if p.ProjectID == protocol.PAProjectID && (wasExplicitReset || !isSlashPrompt) {
		if isMain, mErr := isHebi8MainTaskTx(ctx, tx, p.TaskID); mErr != nil {
			return AttemptRecord{}, protocol.EventRecord{}, mErr
		} else if isMain {
			st, stErr := loadHebi8RolloverStateTx(ctx, tx)
			if stErr != nil {
				return AttemptRecord{}, protocol.EventRecord{}, stErr
			}
			if wasExplicitReset {
				if st.PendingOpeningGen > 0 {
					st.PendingOpeningGen = 0
					if err := saveHebi8RolloverStateTx(ctx, tx, st, p.Now); err != nil {
						return AttemptRecord{}, protocol.EventRecord{}, err
					}
				}
			} else if st.Generation > 0 && st.PendingOpeningGen == st.Generation && nextAttemptNo > st.LastFoldedAttemptNo {
				rows, err := tx.QueryContext(ctx, `
					SELECT trigger_payload_json FROM attempts
					WHERE task_id = ? AND attempt_no > ? AND state = 'succeeded'
				`, p.TaskID, st.LastFoldedAttemptNo)
				if err != nil {
					return AttemptRecord{}, protocol.EventRecord{}, err
				}
				openingDelivered := false
				for rows.Next() {
					var tpJSON string
					if err := rows.Scan(&tpJSON); err != nil {
						rows.Close()
						return AttemptRecord{}, protocol.EventRecord{}, err
					}
					var tp map[string]any
					_ = json.Unmarshal([]byte(tpJSON), &tp)
					if gen, ok := tp["hebi8OpeningGeneration"].(float64); ok && int64(gen) == st.Generation {
						openingDelivered = true
						break
					}
					if _, hasGen := tp["hebi8OpeningGeneration"]; !hasGen {
						if pr := strings.TrimSpace(extractFullPromptText(tpJSON)); !strings.HasPrefix(pr, "/") {
							openingDelivered = true
							break
						}
					}
				}
				if err := rows.Err(); err != nil {
					rows.Close()
					return AttemptRecord{}, protocol.EventRecord{}, err
				}
				rows.Close()
				if openingDelivered {
					st.PendingOpeningGen = 0
					if err := saveHebi8RolloverStateTx(ctx, tx, st, p.Now); err != nil {
						return AttemptRecord{}, protocol.EventRecord{}, err
					}
				} else {
					p.ForceNewSession = true
					p.TriggerPayload["hebi8OpeningGeneration"] = st.Generation
					p.TriggerPayload["hebi8LastFoldedAttemptNo"] = st.LastFoldedAttemptNo
				}
			}
		}
	}

	cfgBytes, err := json.Marshal(p.DesiredConfig)
	if err != nil {
		return AttemptRecord{}, protocol.EventRecord{}, err
	}
	reqResources := p.RequiredResources
	if reqResources == nil {
		var taskReqJSON sql.NullString
		_ = tx.QueryRowContext(ctx, `SELECT required_resources FROM tasks WHERE task_id = ?`, p.TaskID).Scan(&taskReqJSON)
		reqResources = []string{}
		if taskReqJSON.Valid && taskReqJSON.String != "" {
			_ = json.Unmarshal([]byte(taskReqJSON.String), &reqResources)
		}
	}
	reqResBytes, err := json.Marshal(reqResources)
	if err != nil {
		return AttemptRecord{}, protocol.EventRecord{}, err
	}
	var anchorVal any
	if p.Anchor != nil || p.AnchorCapability != "" {
		ab, err := json.Marshal(storedAttemptAnchor{
			Capability: p.AnchorCapability,
			Anchor:     p.Anchor,
		})
		if err != nil {
			return AttemptRecord{}, protocol.EventRecord{}, err
		}
		anchorVal = string(ab)
	}
	// When forcing a new provider session (e.g. rollover :renew or fallback), preserve the prior
	// worktree/CWD strictly within the same (machine, location, part) when requested and atomically
	// lock & clear provider_session_id on all prior agent_sessions for this task so stale resume IDs
	// can never pull back to an old ACP session (Lody Hard Trap #1).
	if p.ForceNewSession {
		if p.TriggerKind == protocol.TriggerRolloverRenew || boolField(p.TriggerPayload, "preserveWorktree") {
			if strings.TrimSpace(p.WorktreePath) == "" {
				wt, base := lookupTaskWorktreeForRouteTx(ctx, tx, p.TaskID, machineID, p.LocationID, p.PartID)
				p.WorktreePath = wt
				if strings.TrimSpace(p.BaseSHA) == "" && base != "" {
					p.BaseSHA = base
				}
			} else if strings.TrimSpace(p.BaseSHA) == "" {
				p.BaseSHA = lookupWorktreeBaseSHATx(ctx, tx, p.TaskID, machineID, p.WorktreePath)
			}
			if strings.TrimSpace(p.WorktreePath) == "" {
				delete(p.TriggerPayload, "preserveWorktree")
			}
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions
			SET locked = 1, runtime_state = 'dead', provider_session_id = NULL,
			    closed_at = COALESCE(closed_at, ?), last_activity_at = ?
			WHERE task_id = ? AND (locked = 0 OR runtime_state != 'dead' OR provider_session_id IS NOT NULL)
		`, p.Now, p.Now, p.TaskID); err != nil {
			return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("lock prior agent_sessions for force new session: %w", err)
		}
		// Advance tasks.delta_floor_attempt_no & delta_floor_event_seq ONLY on an explicit user session reset
		// (fork_new_session), NOT on continuity-preserving fresh-session transitions (:renew, Hebi8 fold opening,
		// or rollover fallback). Covers idle task-level decisions recorded between attempts!
		if wasExplicitReset {
			p.TriggerPayload["forceNewProviderSession"] = true
			var maxPrevAttemptNo int
			if qErr := tx.QueryRowContext(ctx, `
				SELECT COALESCE(MAX(attempt_no), 0)
				FROM attempts
				WHERE task_id = ?
			`, p.TaskID).Scan(&maxPrevAttemptNo); qErr != nil {
				return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("query max attempt_no for delta floor: %w", qErr)
			}
			var maxPrevEventSeq int64
			if qErr := tx.QueryRowContext(ctx, `
				SELECT COALESCE(MAX(seq), 0)
				FROM events
				WHERE task_id = ?
			`, p.TaskID).Scan(&maxPrevEventSeq); qErr != nil {
				return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("query max event seq for delta floor: %w", qErr)
			}
			if maxPrevAttemptNo > 0 || maxPrevEventSeq > 0 {
				if _, err := tx.ExecContext(ctx, `
					UPDATE tasks
					SET delta_floor_attempt_no = MAX(delta_floor_attempt_no, ?),
					    delta_floor_event_seq = MAX(delta_floor_event_seq, ?)
					WHERE task_id = ?
				`, maxPrevAttemptNo, maxPrevEventSeq, p.TaskID); err != nil {
					return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("advance tasks delta floor: %w", err)
				}
			}
		}
	}

	payloadBytes, err := json.Marshal(p.TriggerPayload)
	if err != nil {
		return AttemptRecord{}, protocol.EventRecord{}, err
	}

	// Resolve or create wb_session_id for ACP adapters
	var wbSessionVal any
	var wbSessionID string
	var providerSessionID string
	var sessionCWD string
	var sessionLastSynced int
	if protocol.SessionAdapter(p.Adapter).IsValid() {
		reused := false
		if !p.ForceNewSession {
			var sid, cwd, rstate string
			var provSID sql.NullString
			var locked, lastSynced int
			err := tx.QueryRowContext(ctx, `
				SELECT wb_session_id, provider_session_id, cwd, runtime_state, locked, last_synced_attempt_no
				FROM agent_sessions
				WHERE task_id = ? AND machine_id = ? AND adapter = ?
				ORDER BY created_at DESC, rowid DESC LIMIT 1
			`, p.TaskID, machineID, string(p.Adapter)).Scan(&sid, &provSID, &cwd, &rstate, &locked, &lastSynced)
			if err == nil && locked == 0 && rstate != string(protocol.SessionDead) {
				if p.WorktreePath == "" || cwd == p.WorktreePath {
					wbSessionID = sid
					if provSID.Valid {
						providerSessionID = provSID.String
					}
					sessionCWD = cwd
					sessionLastSynced = lastSynced
					reused = true
				}
			}
		}
		if !reused {
			if !p.ForceNewSession && strings.TrimSpace(p.WorktreePath) == "" && !protocol.IsVirtualProjectID(p.ProjectID) {
				var lastState, lastDisp string
				if qErr := tx.QueryRowContext(ctx, `
					SELECT state, COALESCE(execution_disposition, '')
					FROM attempts
					WHERE task_id = ? AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
					ORDER BY attempt_no DESC LIMIT 1
				`, p.TaskID).Scan(&lastState, &lastDisp); qErr == nil &&
					(protocol.AttemptState(lastState) == protocol.AttemptExpired || protocol.AttemptState(lastState) == protocol.AttemptNeedsVerification) &&
					lastDisp != "" &&
					protocol.AttemptExecutionDisposition(lastDisp) != protocol.ExecutionConfirmedUnstarted {
					wt, base := lookupTaskWorktreeForRouteTx(ctx, tx, p.TaskID, machineID, p.LocationID, p.PartID)
					if wt != "" {
						p.WorktreePath = wt
						if strings.TrimSpace(p.BaseSHA) == "" && base != "" {
							p.BaseSHA = base
						}
					}
				}
			}
			wbSessionID = newID("ses")
			sessionCWD = p.WorktreePath
			initLastSynced := 0
			if p.ForceNewSession {
				if qErr := tx.QueryRowContext(ctx, `
					SELECT COALESCE(MAX(attempt_no), 0)
					FROM attempts
					WHERE task_id = ?
				`, p.TaskID).Scan(&initLastSynced); qErr != nil {
					return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("query max attempt_no for force new session: %w", qErr)
				}
			}
			sessionLastSynced = initLastSynced
			_, err := tx.ExecContext(ctx, `
				INSERT INTO agent_sessions (
					wb_session_id, task_id, project_id, machine_id, adapter,
					cwd, desired_config_json, runtime_state, locked, last_synced_attempt_no, last_activity_at, created_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, 'starting', 0, ?, ?, ?)
			`, wbSessionID, p.TaskID, p.ProjectID, machineID, string(p.Adapter),
				sessionCWD, string(cfgBytes), initLastSynced, p.Now, p.Now)
			if err != nil {
				return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("insert agent_session: %w", err)
			}
			if nextAttemptNo > 1 {
				if err := bumpTaskRuntimeEpochTx(ctx, tx, p.TaskID, p.Now); err != nil {
					return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("bump runtime_epoch: %w", err)
				}
			}
		}
		wbSessionVal = wbSessionID
	}

	attemptID := newID("att")
	leaseToken := randomHex(16)
	leaseExpiresAt := p.Now + p.LeaseTTLMs

	var worktreeVal, baseSHAVal, inputDlvVal any
	effectiveWT := strings.TrimSpace(p.WorktreePath)
	if effectiveWT == "" {
		effectiveWT = strings.TrimSpace(sessionCWD)
	}
	if effectiveWT != "" {
		worktreeVal = effectiveWT
		// Keep the verified worktree base until Runner reports the actual checkout,
		// even when a frozen input delivery takes precedence during preparation.
		if strings.TrimSpace(p.BaseSHA) == "" {
			p.BaseSHA = lookupWorktreeBaseSHATx(ctx, tx, p.TaskID, machineID, effectiveWT)
		}
	}
	if p.BaseSHA != "" {
		baseSHAVal = p.BaseSHA
	}
	if p.InputDeliveryID != "" {
		inputDlvVal = p.InputDeliveryID
	}

	if !p.RouteExplicit && (strings.TrimSpace(p.PartID) == "" || strings.TrimSpace(p.LocationID) == "" || p.Isolation == "") {
		var prevMachine, prevPart, prevLoc, prevIso sql.NullString
		_ = tx.QueryRowContext(ctx, `
			SELECT machine_id, part_id, location_id, isolation
			FROM attempts
			WHERE task_id = ?
			ORDER BY attempt_no DESC
			LIMIT 1
		`, p.TaskID).Scan(&prevMachine, &prevPart, &prevLoc, &prevIso)
		// Only inherit prior location/part/isolation when staying on the same machine.
		sameMachine := !prevMachine.Valid || prevMachine.String == "" || prevMachine.String == machineID
		if sameMachine {
			if strings.TrimSpace(p.PartID) == "" && prevPart.Valid {
				p.PartID = prevPart.String
			}
			if strings.TrimSpace(p.LocationID) == "" && prevLoc.Valid {
				p.LocationID = prevLoc.String
			}
			if p.Isolation == "" && prevIso.Valid && prevIso.String != "" {
				p.Isolation = protocol.LocationIsolation(prevIso.String)
			}
		}
	}

	var partVal, locVal, isoVal any
	if strings.TrimSpace(p.PartID) != "" {
		partVal = strings.TrimSpace(p.PartID)
	}
	if strings.TrimSpace(p.LocationID) != "" {
		locVal = strings.TrimSpace(p.LocationID)
	}
	if p.Isolation != "" {
		isoVal = string(p.Isolation)
	}

	_, err = tx.ExecContext(ctx, `
		INSERT INTO attempts (
			attempt_id, task_id, project_id, attempt_no, machine_id, adapter,
			part_id, location_id, isolation,
			wb_session_id, trigger_kind, trigger_payload_json, worktree_path,
			input_delivery_id, base_sha, state, lease_token, lease_expires_at,
			last_acked_outbox, started_at,
			desired_config_json, required_resources_json, anchor_json
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'leased', ?, ?, 0, ?, ?, ?, ?)
	`, attemptID, p.TaskID, p.ProjectID, nextAttemptNo, machineID, string(p.Adapter),
		partVal, locVal, isoVal,
		wbSessionVal, string(p.TriggerKind), string(payloadBytes), worktreeVal,
		inputDlvVal, baseSHAVal, leaseToken, leaseExpiresAt, p.Now,
		string(cfgBytes), string(reqResBytes), anchorVal)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("%w: %v", ErrConflict, err)
		}
		return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("insert attempt: %w", err)
	}

	if p.TriggerKind == protocol.TriggerRolloverSeal {
		// Background :seal must stay visually quiet (keep task state and updated_at untouched).
		_, err = tx.ExecContext(ctx, `
			UPDATE tasks
			SET active_attempt_id = ?
			WHERE task_id = ?
		`, attemptID, p.TaskID)
	} else if p.TriggerKind == protocol.TriggerRolloverRenew {
		_, err = tx.ExecContext(ctx, `
			UPDATE tasks
			SET state = 'running', active_attempt_id = ?, waiting_reason = NULL, version = version + 1, updated_at = ?
			WHERE task_id = ?
		`, attemptID, p.Now, p.TaskID)
	} else {
		_, err = tx.ExecContext(ctx, `
			UPDATE tasks
			SET state = 'queued', active_attempt_id = ?, waiting_reason = NULL, version = version + 1, updated_at = ?
			WHERE task_id = ?
		`, attemptID, p.Now, p.TaskID)
	}
	if err != nil {
		return AttemptRecord{}, protocol.EventRecord{}, fmt.Errorf("update task active_attempt_id: %w", err)
	}

	attStartedPayload := map[string]any{
		"attemptNo":   nextAttemptNo,
		"machineId":   machineID,
		"adapter":     p.Adapter,
		"triggerKind": p.TriggerKind,
		"wbSessionId": wbSessionID,
	}
	if fromTaskID, ok := p.TriggerPayload["delegatedFromTaskId"].(string); ok && strings.TrimSpace(fromTaskID) != "" {
		attStartedPayload["delegatedFromTaskId"] = strings.TrimSpace(fromTaskID)
	}
	if rel, ok := p.TriggerPayload["delegatedRelation"].(string); ok && strings.TrimSpace(rel) != "" {
		attStartedPayload["delegatedRelation"] = strings.TrimSpace(rel)
	}
	evVis := protocol.VisibilityTimeline
	if p.TriggerKind.IsInternalRollover() {
		evVis = protocol.VisibilityAudit
	}
	ev, err := insertEventTx(ctx, tx, eventInsert{
		StreamID:   "task:" + p.TaskID,
		ProjectID:  p.ProjectID,
		TaskID:     p.TaskID,
		AttemptID:  attemptID,
		ActorKind:  p.ActorKind,
		ActorID:    p.ActorID,
		Kind:       protocol.EventAttemptStarted,
		Visibility: evVis,
		Payload:    attStartedPayload,
		CreatedAt:  p.Now,
	})
	if err != nil {
		return AttemptRecord{}, protocol.EventRecord{}, err
	}

	att, err := loadAttemptRecordTx(ctx, tx, attemptID)
	if err != nil {
		return AttemptRecord{}, protocol.EventRecord{}, err
	}
	att.ProviderSessionID = providerSessionID
	att.SessionCWD = sessionCWD
	att.SessionLastSyncedAttemptNo = sessionLastSynced
	att.DesiredConfig = p.DesiredConfig
	return att, ev, nil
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

// GetAttemptRecord loads full attempt + session metadata for dispatching or inspection.
func (s *Store) GetAttemptRecord(ctx context.Context, attemptID string) (AttemptRecord, error) {
	var out AttemptRecord
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var err error
		out, err = loadAttemptRecordTx(ctx, tx, attemptID)
		return err
	})
	return out, err
}

func loadAttemptRecordTx(ctx context.Context, tx *sql.Tx, attemptID string) (AttemptRecord, error) {
	var a AttemptRecord
	var adapter, trigger, state string
	var partID, locationID, isolation, folderChangesJSON sql.NullString
	var wbSessID, worktree, inputDlv, baseSHA, outDlv, compSrc, errCode, errDetail sql.NullString
	var runnerInst, resumeState, targetEnv, deployPhase, execDisp, lateTerm sql.NullString
	var cancelReasonKind, steerInputID, hebi8InboxAckJSON sql.NullString
	var attCfgJSON, attReqResJSON, attAnchorJSON sql.NullString
	var provSID, sessCWD, taskCfgJSON, taskReqResJSON sql.NullString
	var sessLocked, sessLastSynced, sessLastDecisionSeq sql.NullInt64
	var cancelRequested, promptDispatched int
	var dispatchedDecisionSeq int64
	var finishedAt sql.NullInt64

	err := tx.QueryRowContext(ctx, `
		SELECT a.attempt_id, a.task_id, a.project_id, a.attempt_no, a.machine_id, a.adapter,
		       a.part_id, a.location_id, a.isolation, a.folder_changes_json,
		       a.wb_session_id, a.trigger_kind, a.trigger_payload_json, a.worktree_path,
		       a.input_delivery_id, a.base_sha, a.output_delivery_id, a.target_env, a.deploy_phase,
		       a.state, a.resume_state, a.completion_source, a.lease_token, a.lease_expires_at,
		       a.last_acked_outbox, a.prompt_dispatched, a.dispatched_decision_seq, a.runner_instance_id, a.error_code, a.error_detail,
		       a.execution_disposition, a.late_terminal_state, a.late_completed_at,
		       a.dispatched_at, a.runner_received_at, a.last_renewed_at, a.pending_outbox_at, a.reconciled_at,
		       a.started_at, a.finished_at,
		       a.cancel_requested, a.cancel_reason_kind, a.steer_input_id, a.hebi8_inbox_ack_json,
		       a.desired_config_json, a.required_resources_json, a.anchor_json,
		       s.provider_session_id, s.cwd, s.locked, s.last_synced_attempt_no, s.last_synced_decision_seq,
		       t.desired_config_json, t.required_resources
		FROM attempts a
		LEFT JOIN agent_sessions s ON s.wb_session_id = a.wb_session_id
		LEFT JOIN tasks t ON t.task_id = a.task_id
		WHERE a.attempt_id = ?
	`, attemptID).Scan(
		&a.AttemptID, &a.TaskID, &a.ProjectID, &a.AttemptNo, &a.MachineID, &adapter,
		&partID, &locationID, &isolation, &folderChangesJSON,
		&wbSessID, &trigger, &a.TriggerPayloadJSON, &worktree,
		&inputDlv, &baseSHA, &outDlv, &targetEnv, &deployPhase,
		&state, &resumeState, &compSrc, &a.LeaseToken, &a.LeaseExpiresAt,
		&a.LastAckedOutbox, &promptDispatched, &dispatchedDecisionSeq, &runnerInst, &errCode, &errDetail,
		&execDisp, &lateTerm, &a.LateCompletedAt,
		&a.DispatchedAt, &a.RunnerReceivedAt, &a.LastRenewedAt, &a.PendingOutboxAt, &a.ReconciledAt,
		&a.StartedAt, &finishedAt,
		&cancelRequested, &cancelReasonKind, &steerInputID, &hebi8InboxAckJSON,
		&attCfgJSON, &attReqResJSON, &attAnchorJSON,
		&provSID, &sessCWD, &sessLocked, &sessLastSynced, &sessLastDecisionSeq,
		&taskCfgJSON, &taskReqResJSON,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return a, fmt.Errorf("%w: attempt %s", ErrNotFound, attemptID)
	}
	if err != nil {
		return a, err
	}
	a.Adapter = protocol.Adapter(adapter)
	if partID.Valid {
		a.PartID = partID.String
	}
	if locationID.Valid {
		a.LocationID = locationID.String
	}
	if isolation.Valid {
		a.Isolation = protocol.LocationIsolation(isolation.String)
	}
	if folderChangesJSON.Valid && strings.TrimSpace(folderChangesJSON.String) != "" {
		var fc protocol.FolderChangesSummary
		if json.Unmarshal([]byte(folderChangesJSON.String), &fc) == nil {
			a.FolderChanges = &fc
		}
	}
	a.TriggerKind = protocol.TriggerKind(trigger)
	a.State = protocol.AttemptState(state)
	a.PromptText = extractBoundedPromptText(a.TriggerPayloadJSON)
	a.RefTasks = extractReferencedTasks(a.TriggerPayloadJSON)
	a.CancelRequested = cancelRequested != 0
	if cancelReasonKind.Valid {
		a.CancelReasonKind = cancelReasonKind.String
	}
	if steerInputID.Valid {
		a.SteerInputID = steerInputID.String
	}
	if hebi8InboxAckJSON.Valid {
		a.Hebi8InboxAckJSON = hebi8InboxAckJSON.String
	}
	if wbSessID.Valid {
		a.WBSessionID = wbSessID.String
	}
	if worktree.Valid {
		a.WorktreePath = worktree.String
	}
	if inputDlv.Valid {
		a.InputDeliveryID = inputDlv.String
	}
	if baseSHA.Valid {
		a.BaseSHA = baseSHA.String
	}
	if outDlv.Valid {
		a.OutputDeliveryID = outDlv.String
	}
	if targetEnv.Valid {
		a.TargetEnv = targetEnv.String
	}
	if deployPhase.Valid {
		a.DeployPhase = deployPhase.String
	}
	if resumeState.Valid {
		a.ResumeState = resumeState.String
	}
	if compSrc.Valid {
		cs := protocol.CompletionSource(compSrc.String)
		a.CompletionSource = &cs
	}
	if runnerInst.Valid {
		a.RunnerInstanceID = runnerInst.String
	}
	if errCode.Valid {
		a.ErrorCode = errCode.String
	}
	if errDetail.Valid {
		a.ErrorDetail = errDetail.String
	}
	if execDisp.Valid && execDisp.String != "" {
		a.ExecutionDisposition = protocol.AttemptExecutionDisposition(execDisp.String)
	}
	if lateTerm.Valid && lateTerm.String != "" {
		a.LateTerminalState = protocol.AttemptState(lateTerm.String)
	}
	if finishedAt.Valid {
		v := finishedAt.Int64
		a.FinishedAt = &v
	}
	if provSID.Valid {
		a.ProviderSessionID = provSID.String
	}
	if sessCWD.Valid {
		a.SessionCWD = sessCWD.String
	}
	a.PromptDispatched = promptDispatched != 0
	a.DispatchedDecisionSeq = dispatchedDecisionSeq
	if sessLocked.Valid {
		a.SessionLocked = sessLocked.Int64 != 0
	}
	if sessLastSynced.Valid {
		a.SessionLastSyncedAttemptNo = int(sessLastSynced.Int64)
	}
	if sessLastDecisionSeq.Valid {
		a.SessionLastSyncedDecisionSeq = sessLastDecisionSeq.Int64
	}
	a.DesiredConfig = map[string]string{}
	if attCfgJSON.Valid && attCfgJSON.String != "" {
		_ = json.Unmarshal([]byte(attCfgJSON.String), &a.DesiredConfig)
	} else if taskCfgJSON.Valid && taskCfgJSON.String != "" {
		_ = json.Unmarshal([]byte(taskCfgJSON.String), &a.DesiredConfig)
	}
	a.RequiredResources = []string{}
	if attReqResJSON.Valid && attReqResJSON.String != "" {
		_ = json.Unmarshal([]byte(attReqResJSON.String), &a.RequiredResources)
	} else if taskReqResJSON.Valid && taskReqResJSON.String != "" {
		_ = json.Unmarshal([]byte(taskReqResJSON.String), &a.RequiredResources)
	}
	if attAnchorJSON.Valid && attAnchorJSON.String != "" {
		var sa storedAttemptAnchor
		if err := json.Unmarshal([]byte(attAnchorJSON.String), &sa); err == nil {
			a.AnchorCapability = sa.Capability
			a.Anchor = sa.Anchor
		}
	}
	return a, nil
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

// ListLeasedAttemptsForMachine lists undispatched attempts currently in 'leased' state for machineID.
func (s *Store) ListLeasedAttemptsForMachine(ctx context.Context, machineID string) ([]AttemptRecord, error) {
	var out []AttemptRecord
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT attempt_id FROM attempts
			WHERE machine_id = ? AND state = 'leased' AND cancel_requested = 0
			  AND (runner_instance_id IS NULL OR runner_instance_id = '')
			ORDER BY started_at ASC
		`, machineID)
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
			rec, err := loadAttemptRecordTx(ctx, tx, id)
			if err != nil {
				return err
			}
			out = append(out, rec)
		}
		return nil
	})
	return out, err
}

// ListAttemptRawEvents returns raw_acp (plus attempt-scoped durable compact/rollover timeline) events lazily for one attempt.
func (s *Store) ListAttemptRawEvents(ctx context.Context, attemptID string, afterSeq int64, limit int) ([]protocol.EventRecord, error) {
	return s.ListAttemptRawEventsByKinds(ctx, attemptID, nil, afterSeq, limit)
}

// ListAttemptRawEventsByKinds returns raw_acp (plus attempt-scoped durable compact/rollover timeline) events
// for one attempt, optionally filtered to specific event kinds.
func (s *Store) ListAttemptRawEventsByKinds(ctx context.Context, attemptID string, kinds []protocol.EventKind, afterSeq int64, limit int) ([]protocol.EventRecord, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	out := []protocol.EventRecord{}
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var exists string
		if err := tx.QueryRowContext(ctx, `SELECT attempt_id FROM attempts WHERE attempt_id = ?`, attemptID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: attempt %s", ErrNotFound, attemptID)
			}
			return err
		}
		query := `
			SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
			       actor_kind, actor_id, kind, visibility, payload_json, created_at
			FROM events
			WHERE attempt_id = ?
			  AND (visibility = 'raw_acp' OR (visibility = 'timeline' AND kind IN ('acp.compact_done', 'session.rollover', 'session_context_rollover')))
			  AND seq > ?`
		args := []any{attemptID, afterSeq}
		if len(kinds) > 0 {
			placeholders := make([]string, len(kinds))
			for i, k := range kinds {
				placeholders[i] = "?"
				args = append(args, string(k))
			}
			query += fmt.Sprintf(" AND kind IN (%s)", strings.Join(placeholders, ","))
		}
		query += `
			ORDER BY seq ASC
			LIMIT ?`
		args = append(args, limit)
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			ev, err := scanEventRecord(rows)
			if err != nil {
				return err
			}
			out = append(out, ev)
		}
		return rows.Err()
	})
	return out, err
}

// CancelTaskResult reports how a cancel request was handled.
type CancelTaskResult struct {
	Attempt         AttemptRecord
	CancelledNow    bool
	NeedsRunnerSend bool
	AffectedTaskIDs []string
	ReplayedReceipt *protocol.PAActionResult
	Events          []protocol.EventRecord
}

// CancelTaskActiveAttempt either immediately cancels a never-dispatched leased attempt
// or persists cancel_requested=1 so Hub sends attempt.cancel and retries across reconnects/frames.
func (s *Store) CancelTaskActiveAttempt(ctx context.Context, taskID, actorID, reason string, forceImmediate bool) (CancelTaskResult, error) {
	return s.CancelTaskActiveAttemptWithIdempotency(ctx, taskID, actorID, reason, forceImmediate, nil)
}

// FailUndispatchedAttempt atomically marks a never-dispatched leased attempt as failed and
// clears tasks.active_attempt_id so prompt/opening preparation errors never leave a zombie
// leased attempt blocking subsequent turns.
func (s *Store) FailUndispatchedAttempt(ctx context.Context, attemptID, errorCode, errorDetail string) ([]protocol.EventRecord, error) {
	var events []protocol.EventRecord
	now := time.Now().UnixMilli()
	if strings.TrimSpace(errorCode) == "" {
		errorCode = "ERR_DISPATCH_PREPARE"
	}
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		att, err := loadAttemptRecordTx(ctx, tx, attemptID)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		// Only transition leased attempts that were never dispatched to a runner.
		if att.State != protocol.AttemptLeased || att.RunnerInstanceID != "" {
			return nil
		}
		settledValue := 0
		if att.TriggerKind.IsInternalRollover() {
			settledValue = 1
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE attempts
			SET state = 'failed', error_code = ?, error_detail = ?, finished_at = ?, wave2_settled = ?
			WHERE attempt_id = ? AND state = 'leased'
		`, errorCode, errorDetail, now, settledValue, att.AttemptID); err != nil {
			return err
		}
		if err := deleteBusWakeReceiptsForAttemptTx(ctx, tx, att.AttemptID); err != nil {
			return err
		}
		if att.TriggerKind.IsInternalRollover() {
			if att.TriggerKind == protocol.TriggerRolloverSeal {
				if _, err := tx.ExecContext(ctx, `
					UPDATE tasks SET active_attempt_id = NULL
					WHERE task_id = ? AND active_attempt_id = ?
				`, att.TaskID, att.AttemptID); err != nil {
					return err
				}
			} else {
				if _, err := tx.ExecContext(ctx, `
					UPDATE tasks SET state = 'in_review', active_attempt_id = NULL, waiting_reason = NULL, version = version + 1
					WHERE task_id = ? AND active_attempt_id = ?
				`, att.TaskID, att.AttemptID); err != nil {
					return err
				}
			}
			if err := recordRolloverAttemptTerminalTx(ctx, tx, att, protocol.AttemptFailed, errorCode, errorDetail, now); err != nil {
				return err
			}
			ev1, err := insertEventTx(ctx, tx, eventInsert{
				StreamID:   "task:" + att.TaskID,
				ProjectID:  att.ProjectID,
				TaskID:     att.TaskID,
				AttemptID:  att.AttemptID,
				ActorKind:  protocol.ActorSystem,
				ActorID:    "hub",
				Kind:       protocol.EventAttemptFinished,
				Visibility: protocol.VisibilityAudit,
				Payload: map[string]any{
					"state":       protocol.AttemptFailed,
					"errorCode":   errorCode,
					"errorDetail": errorDetail,
				},
				CreatedAt: now,
			})
			if err != nil {
				return err
			}
			events = append(events, ev1)
			return nil
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE tasks
			SET state = 'failed', active_attempt_id = NULL, waiting_reason = NULL,
			    pending_queue_drain = 0, pending_steer_input_id = NULL,
			    version = version + 1, updated_at = ?
			WHERE task_id = ? AND active_attempt_id = ?
		`, now, att.TaskID, att.AttemptID); err != nil {
			return err
		}
		revertedDeliveryIDs, _ := lookupQueuedAnnotationDeliveryIDsTx(ctx, tx, att.AttemptID)
		if err := releaseQueuedAnnotationsTx(ctx, tx, att.AttemptID); err != nil {
			return err
		}
		if err := expirePendingApprovalsForAttemptTx(ctx, tx, att.AttemptID, now); err != nil {
			return err
		}
		if err := enqueueChildParentNotificationTx(ctx, tx, att.TaskID, att.AttemptID, protocol.AttemptFailed, now); err != nil {
			return err
		}
		ev1Payload := map[string]any{
			"state":       protocol.AttemptFailed,
			"errorCode":   errorCode,
			"errorDetail": errorDetail,
		}
		if len(revertedDeliveryIDs) > 0 {
			ev1Payload["revertedDeliveryIds"] = revertedDeliveryIDs
			ev1Payload["deliveryIds"] = revertedDeliveryIDs
		}
		ev1, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + att.TaskID,
			ProjectID:  att.ProjectID,
			TaskID:     att.TaskID,
			AttemptID:  att.AttemptID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    "hub",
			Kind:       protocol.EventAttemptFinished,
			Visibility: protocol.VisibilityTimeline,
			Payload:    ev1Payload,
			CreatedAt:  now,
		})
		if err != nil {
			return err
		}
		if err := touchHumanParticipatedEventTx(ctx, tx, att.TaskID, ev1.Seq, buildAttemptFinishedParticipatedSummaryTx(ctx, tx, att, protocol.AttemptFailed, errorDetail, "")); err != nil {
			return err
		}
		ev2, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + att.TaskID,
			ProjectID:  att.ProjectID,
			TaskID:     att.TaskID,
			AttemptID:  att.AttemptID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    "hub",
			Kind:       protocol.EventTaskStateChanged,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"state":     protocol.TaskStateFailed,
				"errorCode": errorCode,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		events = append(events, ev1, ev2)
		return nil
	})
	return events, err
}

// CancelTaskActiveAttemptWithIdempotency performs cancel + PA idempotency receipt verification/storage
// inside a single BEGIN IMMEDIATE transaction (NEW-3).
func (s *Store) CancelTaskActiveAttemptWithIdempotency(ctx context.Context, taskID, actorID, reason string, forceImmediate bool, idemp *PAActionIdempotencySpec) (CancelTaskResult, error) {
	return s.CancelTaskActiveAttemptWithGuard(ctx, taskID, actorID, reason, forceImmediate, idemp, nil)
}

// CancelTaskActiveAttemptWithGuard cancels a task's active attempt while optionally verifying
// runner parent control + descendant scope atomically inside the same write transaction (P1-1).
func (s *Store) CancelTaskActiveAttemptWithGuard(ctx context.Context, taskID, actorID, reason string, forceImmediate bool, idemp *PAActionIdempotencySpec, guard *RunnerParentControlGuard) (CancelTaskResult, error) {
	var res CancelTaskResult
	now := time.Now().UnixMilli()
	if actorID == "" {
		actorID = "human"
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if guard != nil {
			if err := verifyRunnerParentControlTx(ctx, tx, guard); err != nil {
				return err
			}
			isDirectChild, err := isDirectChildTaskTx(ctx, tx, guard.ParentTaskID, taskID)
			if err != nil {
				return err
			}
			if !isDirectChild {
				return fmt.Errorf("%w: task %s is not a direct child of top-level parent %s", ErrForbidden, taskID, guard.ParentTaskID)
			}
		}
		if prevReceipt, found, err := lookupPAActionReceiptTx(ctx, tx, idemp); err != nil {
			return err
		} else if found {
			res.ReplayedReceipt = prevReceipt
			return nil
		}

		var activeAttID sql.NullString
		var archivedAt sql.NullInt64
		var projectID, taskStateStr string
		err := tx.QueryRowContext(ctx, `SELECT project_id, state, active_attempt_id, archived_at FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID, &taskStateStr, &activeAttID, &archivedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
		}
		if err != nil {
			return err
		}
		if !activeAttID.Valid || activeAttID.String == "" {
			if !archivedAt.Valid && protocol.TaskState(taskStateStr) == protocol.TaskStateQueued {
				waitingPipe, wErr := hasActiveIncomingPipelineEdgeTx(ctx, tx, taskID)
				if wErr != nil {
					return wErr
				}
				if waitingPipe {
					cancelReason := strings.TrimSpace(reason)
					if cancelReason == "" {
						cancelReason = "cancelled while waiting on predecessor pipeline task"
					}
					if _, err := tx.ExecContext(ctx, `
						UPDATE tasks
						SET state = 'cancelled', waiting_reason = ?, pending_queue_drain = 0, pending_steer_input_id = NULL,
						    version = version + 1, updated_at = ?
						WHERE task_id = ? AND state = 'queued' AND active_attempt_id IS NULL
					`, cancelReason, now, taskID); err != nil {
						return err
					}
					evCancel, err := insertEventTx(ctx, tx, eventInsert{
						StreamID:   "task:" + taskID,
						ProjectID:  projectID,
						TaskID:     taskID,
						ActorKind:  protocol.ActorHuman,
						ActorID:    actorID,
						Kind:       protocol.EventTaskCancelled,
						Visibility: protocol.VisibilityTimeline,
						Payload: map[string]any{
							"reason": cancelReason,
						},
						CreatedAt: now,
					})
					if err != nil {
						return err
					}
					res.Events = append(res.Events, evCancel)
					if err := touchHumanParticipatedEventTx(ctx, tx, taskID, evCancel.Seq, "已取消: "+cancelReason); err != nil {
						return err
					}
					escalatedWorkers, err := closeReviewGatesOnTasksRemovedTx(ctx, tx, []string{taskID}, false, cancelReason, now)
					if err != nil {
						return err
					}
					if err := skipChildParentNotificationsForTasksTx(ctx, tx, []string{taskID}, "", cancelReason, now); err != nil {
						return err
					}
					seeds := append([]string{taskID}, escalatedWorkers...)
					cascadedIDs, cascadeEvs, err := cancelDownstreamPipelineTasksTx(ctx, tx, seeds, taskID, cancelReason, now, true)
					if err != nil {
						return err
					}
					res.Events = append(res.Events, cascadeEvs...)
					res.AffectedTaskIDs = dedupeStrings(append(seeds, cascadedIDs...))
					res.CancelledNow = true
					res.NeedsRunnerSend = false
					if idemp != nil && strings.TrimSpace(idemp.Key) != "" {
						receipt := protocol.PAActionResult{
							Action:  idemp.Action,
							Status:  "ok",
							Summary: fmt.Sprintf("已取消等待前置流水线的任务 %s", taskID),
							Data: map[string]any{
								"taskId": taskID,
							},
						}
						if err := savePAActionReceiptTx(ctx, tx, idemp, receipt, now); err != nil {
							return err
						}
					}
					return nil
				}
			}
			return fmt.Errorf("%w: task %s has no active attempt", ErrConflict, taskID)
		}

		att, err := loadAttemptRecordTx(ctx, tx, activeAttID.String)
		if err != nil {
			return err
		}
		res.Attempt = att

		// B10: Only cancel immediately without runner confirmation when explicitly forced
		// OR when the leased attempt has NEVER been dispatched to any runner_instance_id.
		neverDispatched := att.State == protocol.AttemptLeased && att.RunnerInstanceID == ""
		if !forceImmediate && !neverDispatched {
			if _, err := tx.ExecContext(ctx, `
				UPDATE attempts
				SET cancel_requested = 1,
				    cancel_reason_kind = 'human',
				    steer_input_id = NULL
				WHERE attempt_id = ?
			`, att.AttemptID); err != nil {
				return err
			}
			if err := recordRolloverCancelIntentTx(ctx, tx, taskID, att, "human", "", now); err != nil {
				return err
			}
			res.Attempt.CancelRequested = true
			res.Attempt.CancelReasonKind = "human"
			res.Attempt.SteerInputID = ""
			res.NeedsRunnerSend = true
		} else {
			if _, err := tx.ExecContext(ctx, `
				UPDATE attempts
				SET cancel_requested = 1,
				    cancel_reason_kind = 'human',
				    steer_input_id = NULL
				WHERE attempt_id = ?
			`, att.AttemptID); err != nil {
				return err
			}
			att.CancelRequested = true
			att.CancelReasonKind = "human"
			att.SteerInputID = ""
			res.Attempt = att
			affected, err := cancelAttemptWithAffectedTx(ctx, tx, att, actorID, reason, now, &res.Events)
			if err != nil {
				return err
			}
			res.AffectedTaskIDs = affected
			res.CancelledNow = true
			res.NeedsRunnerSend = !neverDispatched
		}

		if idemp != nil && strings.TrimSpace(idemp.Key) != "" {
			receipt := protocol.PAActionResult{
				Action:  idemp.Action,
				Status:  "ok",
				Summary: fmt.Sprintf("已请求取消任务 %s（attempt=%s）", taskID, att.AttemptID),
				Data: map[string]any{
					"taskId":    taskID,
					"attemptId": att.AttemptID,
				},
			}
			if err := savePAActionReceiptTx(ctx, tx, idemp, receipt, now); err != nil {
				return err
			}
		}
		return nil
	})
	return res, err
}

func cancelAttemptTx(ctx context.Context, tx *sql.Tx, att AttemptRecord, actorID, reason string, now int64, events *[]protocol.EventRecord) error {
	_, err := cancelAttemptWithAffectedTx(ctx, tx, att, actorID, reason, now, events)
	return err
}

func cancelAttemptWithAffectedTx(ctx context.Context, tx *sql.Tx, att AttemptRecord, actorID, reason string, now int64, events *[]protocol.EventRecord) ([]string, error) {
	settledValue := 0
	if att.TriggerKind.IsInternalRollover() || att.CancelReasonKind == "steer" {
		settledValue = 1
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE attempts
		SET state = 'cancelled', error_code = 'CANCELLED', error_detail = ?, finished_at = ?, wave2_settled = ?
		WHERE attempt_id = ?
	`, reason, now, settledValue, att.AttemptID); err != nil {
		return nil, err
	}
	if att.PromptDispatched && att.WBSessionID != "" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions
			SET last_synced_attempt_no = MAX(last_synced_attempt_no, ?),
			    last_synced_decision_seq = MAX(last_synced_decision_seq, ?)
			WHERE wb_session_id = ?
		`, att.AttemptNo, att.DispatchedDecisionSeq, att.WBSessionID); err != nil {
			return nil, err
		}
	}
	if att.TriggerKind.IsInternalRollover() {
		if att.TriggerKind == protocol.TriggerRolloverSeal {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET active_attempt_id = NULL
				WHERE task_id = ? AND active_attempt_id = ?
			`, att.TaskID, att.AttemptID); err != nil {
				return nil, err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET state = 'in_review', active_attempt_id = NULL, waiting_reason = NULL, version = version + 1
				WHERE task_id = ? AND active_attempt_id = ?
			`, att.TaskID, att.AttemptID); err != nil {
				return nil, err
			}
		}
		if err := recordRolloverAttemptTerminalTx(ctx, tx, att, protocol.AttemptCancelled, "CANCELLED", reason, now); err != nil {
			return nil, err
		}
		if err := expirePendingApprovalsForAttemptTx(ctx, tx, att.AttemptID, now); err != nil {
			return nil, err
		}
		ev1, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + att.TaskID,
			ProjectID:  att.ProjectID,
			TaskID:     att.TaskID,
			AttemptID:  att.AttemptID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    actorID,
			Kind:       protocol.EventAttemptFinished,
			Visibility: protocol.VisibilityAudit,
			Payload: map[string]any{
				"state":  protocol.AttemptCancelled,
				"reason": reason,
			},
			CreatedAt: now,
		})
		if err != nil {
			return nil, err
		}
		*events = append(*events, ev1)
		return []string{att.TaskID}, nil
	}

	isSteer := att.CancelReasonKind == "steer"
	drainFlag := 0
	var steerVal any
	if isSteer && att.SteerInputID != "" {
		drainFlag = 1
		steerVal = att.SteerInputID
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET state = 'cancelled', active_attempt_id = NULL, waiting_reason = NULL,
		    pending_queue_drain = ?, pending_steer_input_id = ?,
		    version = version + 1, updated_at = ?
		WHERE task_id = ? AND active_attempt_id = ?
	`, drainFlag, steerVal, now, att.TaskID, att.AttemptID); err != nil {
		return nil, err
	}
	// Release any queued annotations tied to this attempt back to 'open' and report affected deliveries (S6)
	revertedDeliveryIDs, _ := lookupQueuedAnnotationDeliveryIDsTx(ctx, tx, att.AttemptID)
	if err := releaseQueuedAnnotationsTx(ctx, tx, att.AttemptID); err != nil {
		return nil, err
	}
	// Expire any pending approvals on this attempt & resolve their inbox cards
	if err := expirePendingApprovalsForAttemptTx(ctx, tx, att.AttemptID, now); err != nil {
		return nil, err
	}
	_, _ = tx.ExecContext(ctx, `
		UPDATE inbox_items SET state = 'resolved', resolved_at = ?, updated_at = ?
		WHERE inbox_id = ? AND state = 'open'
	`, now, now, "inb:blk:"+att.AttemptID)

	ev1Payload := map[string]any{
		"state":  protocol.AttemptCancelled,
		"reason": reason,
	}
	if isSteer {
		ev1Payload["cancelReasonKind"] = "steer"
	}
	if len(revertedDeliveryIDs) > 0 {
		ev1Payload["revertedDeliveryIds"] = revertedDeliveryIDs
		ev1Payload["deliveryIds"] = revertedDeliveryIDs
	}
	ev1, err := insertEventTx(ctx, tx, eventInsert{
		StreamID:   "task:" + att.TaskID,
		ProjectID:  att.ProjectID,
		TaskID:     att.TaskID,
		AttemptID:  att.AttemptID,
		ActorKind:  protocol.ActorHuman,
		ActorID:    actorID,
		Kind:       protocol.EventAttemptFinished,
		Visibility: protocol.VisibilityTimeline,
		Payload:    ev1Payload,
		CreatedAt:  now,
	})
	if err != nil {
		return nil, err
	}
	*events = append(*events, ev1)

	if isSteer {
		return []string{att.TaskID}, nil
	}

	if err := skipChildParentNotificationsForTasksTx(ctx, tx, []string{att.TaskID}, att.AttemptID, "superseded by cancellation", now); err != nil {
		return nil, err
	}
	if err := enqueueChildParentNotificationTx(ctx, tx, att.TaskID, att.AttemptID, protocol.AttemptCancelled, now); err != nil {
		return nil, err
	}
	escalatedWorkers, err := closeReviewGatesOnTasksRemovedTx(ctx, tx, []string{att.TaskID}, false, reason, now)
	if err != nil {
		return nil, err
	}
	seeds := append([]string{att.TaskID}, escalatedWorkers...)
	cascadedIDs, cascadeEvs, err := cancelDownstreamPipelineTasksTx(ctx, tx, seeds, att.TaskID, reason, now, true)
	if err != nil {
		return nil, err
	}

	ev2, err := insertEventTx(ctx, tx, eventInsert{
		StreamID:   "task:" + att.TaskID,
		ProjectID:  att.ProjectID,
		TaskID:     att.TaskID,
		AttemptID:  att.AttemptID,
		ActorKind:  protocol.ActorHuman,
		ActorID:    actorID,
		Kind:       protocol.EventTaskCancelled,
		Visibility: protocol.VisibilityTimeline,
		Payload: map[string]any{
			"reason": reason,
		},
		CreatedAt: now,
	})
	if err != nil {
		return nil, err
	}
	*events = append(*events, ev2)
	*events = append(*events, cascadeEvs...)
	if err := touchHumanParticipatedEventTx(ctx, tx, att.TaskID, ev2.Seq, buildAttemptFinishedParticipatedSummaryTx(ctx, tx, att, protocol.AttemptCancelled, reason, "")); err != nil {
		return nil, err
	}
	return dedupeStrings(append(seeds, cascadedIDs...)), nil
}

// expireAttemptInTx transitions an active attempt whose lease has expired inside an existing write tx.
// Used by ScanExpiredAttempts, IngestOutboxBatch (B4), and ReconcileRunnerHello (B4).
func expireAttemptInTx(ctx context.Context, tx *sql.Tx, att *AttemptRecord, nowMs int64, actorID string, events *[]protocol.EventRecord) error {
	return expireAttemptWithDispositionInTx(ctx, tx, att, nowMs, actorID, "", "", "", events)
}

func expireAttemptWithDispositionInTx(
	ctx context.Context,
	tx *sql.Tx,
	att *AttemptRecord,
	nowMs int64,
	actorID string,
	runnerDisp protocol.AttemptExecutionDisposition,
	runnerErrCode, runnerErrDetail string,
	events *[]protocol.EventRecord,
) error {
	if actorID == "" {
		actorID = "lease-scanner"
	}
	hasUncertain, err := expireOrMarkUncertainApprovalsTx(ctx, tx, att.AttemptID, nowMs, events)
	if err != nil {
		return err
	}

	if att.CancelRequested && !hasUncertain {
		unstarted := att.State == protocol.AttemptLeased &&
			strings.TrimSpace(att.RunnerInstanceID) == "" &&
			att.DispatchedAt == 0 &&
			att.LastAckedOutbox == 0
		if err := cancelAttemptTx(ctx, tx, *att, actorID, "已请求取消且租约超时，归档为已取消", nowMs, events); err != nil {
			return err
		}
		if !unstarted && strings.TrimSpace(att.WBSessionID) != "" {
			if _, err := tx.ExecContext(ctx, `
				UPDATE agent_sessions
				SET locked = 1, runtime_state = 'dead', provider_session_id = NULL, last_activity_at = ?
				WHERE wb_session_id = ?
			`, nowMs, att.WBSessionID); err != nil {
				return err
			}
		}
		att.State = protocol.AttemptCancelled
		if att.CancelReasonKind == "steer" {
			var steerVal any
			if att.SteerInputID != "" {
				steerVal = att.SteerInputID
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET pending_queue_drain = 1, pending_steer_input_id = ?
				WHERE task_id = ?
			`, steerVal, att.TaskID); err != nil {
				return err
			}
		}
		return nil
	}

	var hasMsgBatchPre int
	_ = tx.QueryRowContext(ctx, `
		SELECT EXISTS(SELECT 1 FROM events WHERE attempt_id = ? AND kind = 'acp.message_batch' AND COALESCE(json_extract(payload_json, '$.late_arrival'), 0) = 0)
	`, att.AttemptID).Scan(&hasMsgBatchPre)

	confirmedUnstarted := (att.State == protocol.AttemptLeased &&
		strings.TrimSpace(att.RunnerInstanceID) == "" &&
		att.DispatchedAt == 0 &&
		att.LastAckedOutbox == 0) ||
		(runnerDisp == protocol.ExecutionConfirmedUnstarted && att.OutputDeliveryID == "" && hasMsgBatchPre == 0)
	newAttState := protocol.AttemptExpired
	newTaskState := protocol.TaskStateFailed
	execDisp := protocol.ExecutionPossiblyExecuted
	errCode := "LEASE_EXPIRED_POSSIBLY_EXECUTED"
	reason := "Runner 租约超时失联，本地可能已开始执行，请先核对现场再决定是否重跑"
	inboxTitle := "任务租约超时 · 请核对现场"
	if confirmedUnstarted {
		execDisp = protocol.ExecutionConfirmedUnstarted
		errCode = "LEASE_EXPIRED_UNSTARTED"
		reason = "租约超时前尚未派发开工，已确认未启动执行"
		if strings.TrimSpace(runnerErrDetail) != "" {
			reason = strings.TrimSpace(runnerErrDetail)
		}
		inboxTitle = "任务租约超时 · 未启动执行"
	} else if strings.TrimSpace(runnerErrDetail) != "" {
		reason = strings.TrimSpace(runnerErrDetail)
		if strings.TrimSpace(runnerErrCode) != "" {
			errCode = strings.TrimSpace(runnerErrCode)
		}
	}
	if hasUncertain {
		newAttState = protocol.AttemptNeedsVerification
		newTaskState = protocol.TaskStateInReview
		execDisp = protocol.ExecutionPossiblyExecuted
		errCode = "APPROVAL_CRASH_WINDOW"
		reason = "批准发出后租约过期，工具可能已执行，请核对现场后再决定是否重跑"
		inboxTitle = "待核对现场 · 批准窗口超时"
	}
	if execDisp == protocol.ExecutionPossiblyExecuted && att.WBSessionID != "" {
		// Quarantine the warm session until the same Runner proves ownership.
		// An uncertain approval or a hidden rollover must always start cold.
		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions SET locked = 1, runtime_state = 'dead',
			    provider_session_id = CASE WHEN ? THEN NULL ELSE provider_session_id END
			WHERE wb_session_id = ?
		`, hasUncertain || att.TriggerKind.IsInternalRollover(), att.WBSessionID); err != nil {
			return err
		}
	}

	settledValue := 0
	if att.TriggerKind.IsInternalRollover() {
		settledValue = 1
	}
	if newAttState == protocol.AttemptExpired && errCode == provisionalExpiredErrorCode {
		var taskArchived bool
		_ = tx.QueryRowContext(ctx, `SELECT archived_at IS NOT NULL FROM tasks WHERE task_id = ?`, att.TaskID).Scan(&taskArchived)
		if taskArchived {
			errCode = "RUNNER_LEASE_LOST"
			settledValue = 1
		}
	}
	preserveSwarmResume := newAttState == protocol.AttemptExpired && att.State == protocol.AttemptSwarmMonitoring
	if _, err := tx.ExecContext(ctx, `
		UPDATE attempts
		SET state = ?, error_code = ?, error_detail = ?, execution_disposition = ?,
		    resume_state = CASE WHEN ? THEN 'swarm_monitoring' ELSE resume_state END,
		    finished_at = ?, wave2_settled = ?
		WHERE attempt_id = ?
	`, string(newAttState), errCode, reason, string(execDisp), preserveSwarmResume, nowMs, settledValue, att.AttemptID); err != nil {
		return err
	}
	if preserveSwarmResume {
		att.ResumeState = string(protocol.ResumeStateSwarmMonitoring)
	}
	att.State = newAttState
	att.ErrorCode = errCode
	att.ErrorDetail = reason
	att.ExecutionDisposition = execDisp
	deliveredBeforeExpiry := false
	if newAttState == protocol.AttemptNeedsVerification {
		deliveredBeforeExpiry = true
	} else if att.OutputDeliveryID != "" {
		deliveredBeforeExpiry = true
	} else {
		var hasMsgBatch int
		if qErr := tx.QueryRowContext(ctx, `
			SELECT EXISTS(SELECT 1 FROM events WHERE attempt_id = ? AND kind = 'acp.message_batch')
		`, att.AttemptID).Scan(&hasMsgBatch); qErr == nil && hasMsgBatch > 0 {
			deliveredBeforeExpiry = true
		}
	}
	if !deliveredBeforeExpiry && att.PromptDispatched {
		if _, err := tx.ExecContext(ctx, `
			UPDATE attempts SET prompt_dispatched = 0 WHERE attempt_id = ?
		`, att.AttemptID); err != nil {
			return err
		}
		att.PromptDispatched = false
	}
	if deliveredBeforeExpiry && att.WBSessionID != "" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE agent_sessions
			SET last_synced_attempt_no = MAX(last_synced_attempt_no, ?),
			    last_synced_decision_seq = MAX(last_synced_decision_seq, ?)
			WHERE wb_session_id = ?
		`, att.AttemptNo, att.DispatchedDecisionSeq, att.WBSessionID); err != nil {
			return err
		}
	}

	if att.TriggerKind.IsInternalRollover() {
		if att.TriggerKind == protocol.TriggerRolloverSeal {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET active_attempt_id = NULL
				WHERE task_id = ? AND active_attempt_id = ?
			`, att.TaskID, att.AttemptID); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, `
				UPDATE tasks SET state = 'in_review', active_attempt_id = NULL, waiting_reason = NULL, version = version + 1
				WHERE task_id = ? AND active_attempt_id = ?
			`, att.TaskID, att.AttemptID); err != nil {
				return err
			}
		}
		if err := recordRolloverAttemptTerminalTx(ctx, tx, *att, newAttState, errCode, reason, nowMs); err != nil {
			return err
		}
		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + att.TaskID,
			ProjectID:  att.ProjectID,
			TaskID:     att.TaskID,
			AttemptID:  att.AttemptID,
			ActorKind:  protocol.ActorSystem,
			ActorID:    actorID,
			Kind:       protocol.EventAttemptFinished,
			Visibility: protocol.VisibilityAudit,
			Payload: map[string]any{
				"state":     newAttState,
				"errorCode": errCode,
				"reason":    reason,
			},
			CreatedAt: nowMs,
		})
		if err != nil {
			return err
		}
		*events = append(*events, ev)
		return nil
	}

	var revertedDeliveryIDs []string
	if !hasUncertain {
		revertedDeliveryIDs, _ = lookupQueuedAnnotationDeliveryIDsTx(ctx, tx, att.AttemptID)
		if err := releaseQueuedAnnotationsTx(ctx, tx, att.AttemptID); err != nil {
			return err
		}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE tasks
		SET state = ?, active_attempt_id = NULL, waiting_reason = ?,
		    pending_queue_drain = 0, pending_steer_input_id = NULL,
		    version = version + 1, updated_at = ?
		WHERE task_id = ? AND active_attempt_id = ?
	`, string(newTaskState), reason, nowMs, att.TaskID, att.AttemptID); err != nil {
		return err
	}

	if err := upsertBlockedInboxTx(ctx, tx, att.ProjectID, att.TaskID, att.AttemptID, inboxTitle, reason, 2, nowMs); err != nil {
		return err
	}
	if err := enqueueChildParentNotificationTx(ctx, tx, att.TaskID, att.AttemptID, newAttState, nowMs); err != nil {
		return err
	}

	evPayload := map[string]any{
		"state":                newAttState,
		"errorCode":            errCode,
		"reason":               reason,
		"executionDisposition": execDisp,
	}
	if len(revertedDeliveryIDs) > 0 {
		evPayload["revertedDeliveryIds"] = revertedDeliveryIDs
		evPayload["deliveryIds"] = revertedDeliveryIDs
	}
	ev, err := insertEventTx(ctx, tx, eventInsert{
		StreamID:   "task:" + att.TaskID,
		ProjectID:  att.ProjectID,
		TaskID:     att.TaskID,
		AttemptID:  att.AttemptID,
		ActorKind:  protocol.ActorSystem,
		ActorID:    actorID,
		Kind:       protocol.EventAttemptFinished,
		Visibility: protocol.VisibilityInbox,
		Payload:    evPayload,
		CreatedAt:  nowMs,
	})
	if err != nil {
		return err
	}
	*events = append(*events, ev)
	if err := touchHumanParticipatedEventTx(ctx, tx, att.TaskID, ev.Seq, buildAttemptFinishedParticipatedSummaryTx(ctx, tx, *att, newAttState, reason, "")); err != nil {
		return err
	}
	return nil
}

// ScanExpiredAttempts marks all active attempts whose lease_expires_at < nowMs as expired,
// releases queued annotations back to open, clears active_attempt_id, and records task_blocked inbox cards.
func (s *Store) ScanExpiredAttempts(ctx context.Context, nowMs int64) ([]string, []protocol.EventRecord, error) {
	if nowMs == 0 {
		nowMs = time.Now().UnixMilli()
	}
	var expiredIDs []string
	var events []protocol.EventRecord

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, fmt.Sprintf(`
			SELECT attempt_id FROM attempts
			WHERE state IN (%s) AND lease_expires_at < ?
		`, protocol.SQLInClause(protocol.ActiveAttemptStates)), nowMs)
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
			att, err := loadAttemptRecordTx(ctx, tx, id)
			if err != nil {
				return err
			}
			if err := expireAttemptInTx(ctx, tx, &att, nowMs, "lease-scanner", &events); err != nil {
				return err
			}
			expiredIDs = append(expiredIDs, att.AttemptID)
		}
		return nil
	})
	return expiredIDs, events, err
}

// RenewMachineLeases renews live attempts and returns IDs that need another attempt.cancel.
func (s *Store) RenewMachineLeases(
	ctx context.Context,
	machineID, runnerInstanceID string,
	leases []protocol.LiveAttemptLease,
	resources map[string]protocol.ResourceState,
	adapters []protocol.Adapter,
	nowMs, leaseTTLMs int64,
) ([]string, error) {
	det, err := s.RenewMachineLeasesWithDetails(ctx, machineID, runnerInstanceID, leases, resources, adapters, nowMs, leaseTTLMs)
	return det.CancelAttemptIDs, err
}

// SetMachineStatus updates a machine's connectivity status in SQLite and emits
// machine.state_changed when the status actually transitions.
func (s *Store) SetMachineStatus(ctx context.Context, machineID string, status protocol.MachineStatus) (*protocol.EventRecord, error) {
	now := time.Now().UnixMilli()
	var emitted *protocol.EventRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var prevStatus string
		err := tx.QueryRowContext(ctx, `SELECT status FROM machines WHERE machine_id = ?`, machineID).Scan(&prevStatus)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE machines SET status = ?, updated_at = ? WHERE machine_id = ?
		`, string(status), now, machineID); err != nil {
			return err
		}
		if prevStatus != string(status) {
			ev, err := insertEventTx(ctx, tx, eventInsert{
				StreamID:   "global",
				ActorKind:  protocol.ActorSystem,
				ActorID:    "runner-gateway",
				Kind:       protocol.EventMachineStateChanged,
				Visibility: protocol.VisibilityTimeline,
				Payload: map[string]any{
					"machineId":  machineID,
					"prevStatus": prevStatus,
					"status":     status,
				},
				CreatedAt: now,
			})
			if err != nil {
				return err
			}
			emitted = &ev
		}
		return nil
	})
	return emitted, err
}

// TryBindAttemptDispatched atomically binds a leased, non-cancel-requested attempt to
// runnerInstanceID right before sending attempt.dispatch. Returns true only if bound.
func (s *Store) TryBindAttemptDispatched(ctx context.Context, attemptID, runnerInstanceID string) (bool, error) {
	return s.TryBindAttemptDispatchedWithInboxAck(ctx, attemptID, runnerInstanceID, nil)
}

// TryBindAttemptDispatchedWithInboxAck atomically binds runnerInstanceID AND durably persists
// the exact Hebi8 shown-inbox watermark map (taskId -> shownEventSeq) onto attempts BEFORE
// attempt.dispatch is written to the wire, so crash recovery and first running/succeeded
// outbox commits atomically acknowledge only the exact shown items inside ONE write tx.
func (s *Store) TryBindAttemptDispatchedWithInboxAck(
	ctx context.Context,
	attemptID, runnerInstanceID string,
	hebi8InboxShownSeqs map[string]int64,
) (bool, error) {
	return s.TryBindAttemptDispatchedWithMeta(ctx, attemptID, runnerInstanceID, hebi8InboxShownSeqs, 0)
}

// TryBindAttemptDispatchedWithMeta atomically binds runnerInstanceID, persists the exact
// Hebi8 shown-inbox watermark map (taskId -> shownEventSeq), and records dispatchedDecisionSeq
// onto attempts BEFORE attempt.dispatch is written to the wire.
func (s *Store) TryBindAttemptDispatchedWithMeta(
	ctx context.Context,
	attemptID, runnerInstanceID string,
	hebi8InboxShownSeqs map[string]int64,
	dispatchedDecisionSeq int64,
) (bool, error) {
	bound, _, err := s.TryBindAttemptDispatchedWithLease(ctx, attemptID, runnerInstanceID, hebi8InboxShownSeqs, dispatchedDecisionSeq, time.Now().UnixMilli(), 45000)
	return bound, err
}

// BindAttemptRunnerInstance records which runnerInstanceId accepted an attempt dispatch.
func (s *Store) BindAttemptRunnerInstance(ctx context.Context, attemptID, runnerInstanceID string) error {
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE attempts SET runner_instance_id = ? WHERE attempt_id = ?
		`, runnerInstanceID, attemptID)
		return err
	})
}

// UpdateAttemptLeaseExpiry is a helper primarily for tests to advance/expire leases cleanly.
func (s *Store) UpdateAttemptLeaseExpiry(ctx context.Context, attemptID string, expiresAt int64) error {
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE attempts SET lease_expires_at = ? WHERE attempt_id = ?`, expiresAt, attemptID)
		return err
	})
}

func releaseQueuedAnnotationsTx(ctx context.Context, tx *sql.Tx, attemptID string) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE annotations
		SET status = 'open', triggered_attempt_id = NULL
		WHERE triggered_attempt_id = ? AND status = 'queued'
	`, attemptID)
	return err
}

func upsertBlockedInboxTx(ctx context.Context, tx *sql.Tx, projectID, taskID, attemptID, title, summary string, priority int, now int64) error {
	inboxID := "inb:blk:" + attemptID
	_, err := tx.ExecContext(ctx, `
		INSERT INTO inbox_items (
			inbox_id, project_id, task_id, category, ref_id, title, summary,
			priority, state, created_at, updated_at
		) VALUES (?, ?, ?, 'task_blocked', ?, ?, ?, ?, 'open', ?, ?)
		ON CONFLICT(inbox_id) DO UPDATE SET
			title = excluded.title,
			summary = excluded.summary,
			priority = excluded.priority,
			state = 'open',
			updated_at = excluded.updated_at,
			resolved_at = NULL
	`, inboxID, projectID, taskID, attemptID, title, summary, priority, now, now)
	return err
}

func collectTaskTreeIDsTx(ctx context.Context, tx *sql.Tx, rootTaskID string) ([]string, error) {
	seen := map[string]bool{rootTaskID: true}
	order := []string{rootTaskID}
	for i := 0; i < len(order); i++ {
		cur := order[i]
		rows, err := tx.QueryContext(ctx, `SELECT task_id FROM tasks WHERE parent_task_id = ?`, cur)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var cid string
			if err := rows.Scan(&cid); err != nil {
				rows.Close()
				return nil, err
			}
			if !seen[cid] {
				seen[cid] = true
				order = append(order, cid)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return order, nil
}

func sqlPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?,", n-1) + "?"
}

func toAnySlice(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

func isHebi8MainTaskInTreeTx(ctx context.Context, tx *sql.Tx, allIDs []string) (bool, error) {
	var rawSetting string
	err := tx.QueryRowContext(ctx, `SELECT value_json FROM hub_settings WHERE key = ?`, hebi8MainTaskSettingKey).Scan(&rawSetting)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var doc struct {
		TaskID string `json:"taskId"`
	}
	if json.Unmarshal([]byte(rawSetting), &doc) != nil {
		return false, nil
	}
	mainID := strings.TrimSpace(doc.TaskID)
	if mainID == "" {
		return false, nil
	}
	for _, id := range allIDs {
		if id == mainID {
			return true, nil
		}
	}
	return false, nil
}

// ErrProtectedTask aliases ErrForbidden for protected task guard checks (e.g. Hebi8 main task).
var ErrProtectedTask = ErrForbidden

func checkTaskTreeProtectedTx(ctx context.Context, tx *sql.Tx, taskID, projectID string) error {
	allIDs, err := collectTaskTreeIDsTx(ctx, tx, taskID)
	if err != nil {
		return err
	}
	if isMain, mErr := isHebi8MainTaskInTreeTx(ctx, tx, allIDs); mErr != nil {
		return mErr
	} else if isMain {
		return fmt.Errorf("%w: cannot archive the Hebi8 main conversation", ErrProtectedTask)
	}
	if projectID == protocol.PAProjectID {
		ph := sqlPlaceholders(len(allIDs))
		idArgs := toAnySlice(allIDs)
		var otherActivePA int
		if err := tx.QueryRowContext(ctx,
			fmt.Sprintf(`SELECT COUNT(*) FROM tasks WHERE project_id = ? AND archived_at IS NULL AND task_id NOT IN (%s)`, ph),
			append([]any{protocol.PAProjectID}, idArgs...)...,
		).Scan(&otherActivePA); err != nil {
			return err
		}
		if otherActivePA == 0 {
			return fmt.Errorf("%w: cannot archive the only active Hebi8 conversation", ErrProtectedTask)
		}
	}
	return nil
}

// CheckTaskTreeProtected verifies whether taskID (or any subtask in its tree) is a protected
// Hebi8 main conversation or the sole active _pa conversation.
func (s *Store) CheckTaskTreeProtected(ctx context.Context, taskID string) error {
	return s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		return checkTaskTreeProtectedTx(ctx, tx, taskID, projectID)
	})
}

// CancelActiveAttemptIfArchivable atomically checks task-tree protection (e.g. Hebi8 main task)
// and cancels/requests cancel on the task's active attempt inside ONE BEGIN IMMEDIATE write tx,
// eliminating TOCTOU races between main-task selection and archive-with-cancel.
func (s *Store) CancelActiveAttemptIfArchivable(ctx context.Context, taskID, actorID, reason string) (CancelTaskResult, error) {
	var res CancelTaskResult
	now := time.Now().UnixMilli()
	if actorID == "" {
		actorID = "human"
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		var activeAttID sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT project_id, active_attempt_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID, &activeAttID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
		}
		if err != nil {
			return err
		}
		if err := checkTaskTreeProtectedTx(ctx, tx, taskID, projectID); err != nil {
			return err
		}
		if !activeAttID.Valid || activeAttID.String == "" {
			return fmt.Errorf("%w: task %s has no active attempt", ErrConflict, taskID)
		}

		att, err := loadAttemptRecordTx(ctx, tx, activeAttID.String)
		if err != nil {
			return err
		}
		res.Attempt = att

		// Only cancel immediately without runner confirmation when the leased attempt
		// has NEVER been dispatched to any runner_instance_id.
		neverDispatched := att.State == protocol.AttemptLeased && att.RunnerInstanceID == ""
		if !neverDispatched {
			if _, err := tx.ExecContext(ctx, `
				UPDATE attempts
				SET cancel_requested = 1,
				    cancel_reason_kind = 'human',
				    steer_input_id = NULL
				WHERE attempt_id = ?
			`, att.AttemptID); err != nil {
				return err
			}
			if err := recordRolloverCancelIntentTx(ctx, tx, taskID, att, "human", "", now); err != nil {
				return err
			}
			res.Attempt.CancelRequested = true
			res.Attempt.CancelReasonKind = "human"
			res.Attempt.SteerInputID = ""
			res.NeedsRunnerSend = true
		} else {
			if _, err := tx.ExecContext(ctx, `
				UPDATE attempts
				SET cancel_requested = 1,
				    cancel_reason_kind = 'human',
				    steer_input_id = NULL
				WHERE attempt_id = ?
			`, att.AttemptID); err != nil {
				return err
			}
			att.CancelRequested = true
			att.CancelReasonKind = "human"
			att.SteerInputID = ""
			res.Attempt = att
			affected, err := cancelAttemptWithAffectedTx(ctx, tx, att, actorID, reason, now, &res.Events)
			if err != nil {
				return err
			}
			res.AffectedTaskIDs = affected
			res.CancelledNow = true
			res.NeedsRunnerSend = false
		}
		return nil
	})
	return res, err
}

// ArchiveTask archives a task and its direct/descendant subtasks in one transaction,
// dismissing open inbox items, deactivating ryugi_bindings, and emitting task.archived.
// Returns ErrTaskActive if the task or any subtask currently has an active attempt.
func (s *Store) ArchiveTask(ctx context.Context, taskID, actorID string) (protocol.TaskSummary, *protocol.EventRecord, error) {
	task, _, events, err := s.ArchiveTaskWithTree(ctx, taskID, actorID)
	var ev *protocol.EventRecord
	if len(events) > 0 {
		e := events[0]
		ev = &e
	}
	return task, ev, err
}

// ArchiveTaskWithTree archives a task and its entire descendant tree in one transaction,
// closing unfinished review gates, cascading downstream queued pipeline siblings, skipping
// stale pending parent notifications, and returning all affected task IDs and events.
func (s *Store) ArchiveTaskWithTree(ctx context.Context, taskID, actorID string) (protocol.TaskSummary, []string, []protocol.EventRecord, error) {
	var out protocol.TaskSummary
	var affectedIDs []string
	var events []protocol.EventRecord
	now := time.Now().UnixMilli()
	if actorID == "" {
		actorID = "human"
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		var activeAtt sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT project_id, active_attempt_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID, &activeAtt)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
		}
		if err != nil {
			return err
		}

		allIDs, err := collectTaskTreeIDsTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		ph := sqlPlaceholders(len(allIDs))
		idArgs := toAnySlice(allIDs)

		// Reject if target task or any subtask has an active attempt.
		var activeCount int
		if err := tx.QueryRowContext(ctx,
			fmt.Sprintf(`SELECT COUNT(*) FROM tasks WHERE task_id IN (%s) AND active_attempt_id IS NOT NULL AND active_attempt_id != ''`, ph),
			idArgs...,
		).Scan(&activeCount); err != nil {
			return err
		}
		if activeCount > 0 {
			return fmt.Errorf("%w: task %s has an active attempt", ErrTaskActive, taskID)
		}

		// Protect the unique Hebi8 main conversation (hebi8_main_task_id) and sole active _pa conversation from accidental archive.
		if isMain, mErr := isHebi8MainTaskInTreeTx(ctx, tx, allIDs); mErr != nil {
			return mErr
		} else if isMain {
			return fmt.Errorf("%w: cannot archive the Hebi8 main conversation", ErrForbidden)
		}
		if projectID == protocol.PAProjectID {
			var otherActivePA int
			if err := tx.QueryRowContext(ctx,
				fmt.Sprintf(`SELECT COUNT(*) FROM tasks WHERE project_id = ? AND archived_at IS NULL AND task_id NOT IN (%s)`, ph),
				append([]any{protocol.PAProjectID}, idArgs...)...,
			).Scan(&otherActivePA); err != nil {
				return err
			}
			if otherActivePA == 0 {
				return fmt.Errorf("%w: cannot archive the only active Hebi8 conversation", ErrForbidden)
			}
		}

		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`UPDATE tasks SET archived_at = COALESCE(archived_at, ?), version = version + 1 WHERE task_id IN (%s)`, ph),
			append([]any{now}, idArgs...)...,
		); err != nil {
			return fmt.Errorf("archive tasks: %w", err)
		}

		// Permanently close any provisional passive lease expiries before archive dismantles DAG/review edges,
		// preventing a later Unarchive from re-opening recovery against cancelled orchestration.
		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`UPDATE attempts SET error_code = 'RUNNER_LEASE_LOST', wave2_settled = 1 WHERE task_id IN (%s) AND state = 'expired' AND error_code = ?`, ph),
			append(append([]any(nil), idArgs...), provisionalExpiredErrorCode)...,
		); err != nil {
			return fmt.Errorf("finalize provisional expired attempts on archive: %w", err)
		}

		// If archiving an unstarted queued pipeline task whose active incoming pipeline edge will be
		// cancelled below, atomically transition it to 'cancelled' (preserving updated_at) so a later
		// Unarchive cannot leave a zombie queued task with no incoming edge wedging parent Barriers.
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE tasks
			SET state = 'cancelled',
			    waiting_reason = COALESCE(NULLIF(waiting_reason, ''), 'archived before pipeline start'),
			    pending_queue_drain = 0,
			    pending_steer_input_id = NULL
			WHERE task_id IN (%s)
			  AND state = 'queued'
			  AND (active_attempt_id IS NULL OR active_attempt_id = '')
			  AND NOT EXISTS (SELECT 1 FROM attempts a WHERE a.task_id = tasks.task_id)
			  AND EXISTS (
				SELECT 1 FROM wakeup_edges e
				WHERE e.to_task_id = tasks.task_id AND e.kind = 'pipeline' AND e.state = 'active'
			  )
		`, ph), idArgs...); err != nil {
			return fmt.Errorf("cancel unstarted queued pipeline tasks on archive: %w", err)
		}

		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`UPDATE inbox_items SET state = 'dismissed', resolved_at = ?, updated_at = ? WHERE task_id IN (%s) AND state = 'open'`, ph),
			append([]any{now, now}, idArgs...)...,
		); err != nil {
			return fmt.Errorf("dismiss task inbox_items: %w", err)
		}

		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`UPDATE ryugi_bindings SET active = 0, updated_at = ? WHERE task_id IN (%s) AND active = 1`, ph),
			append([]any{now}, idArgs...)...,
		); err != nil {
			return fmt.Errorf("deactivate ryugi_bindings: %w", err)
		}

		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`UPDATE human_participated_tasks SET active = 0 WHERE task_id IN (%s)`, ph),
			idArgs...,
		); err != nil {
			return fmt.Errorf("deactivate human_participated_tasks: %w", err)
		}

		escalatedWorkers, err := closeReviewGatesOnTasksRemovedTx(ctx, tx, allIDs, true, "task archived", now)
		if err != nil {
			return fmt.Errorf("settle review gates on archive: %w", err)
		}
		cascadeSeeds := append(append([]string(nil), allIDs...), escalatedWorkers...)
		cascadedIDs, cascadeEvs, err := cancelDownstreamPipelineTasksTx(
			ctx, tx, cascadeSeeds, taskID,
			fmt.Sprintf("predecessor task %s archived", taskID), now, false,
		)
		if err != nil {
			return fmt.Errorf("cascade pipeline on archive: %w", err)
		}
		edgeArgs := make([]any, 0, len(allIDs)*2+1)
		edgeArgs = append(edgeArgs, now)
		edgeArgs = append(edgeArgs, idArgs...)
		edgeArgs = append(edgeArgs, idArgs...)
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE wakeup_edges SET state = 'cancelled', fired_at = ?
			WHERE state = 'active' AND (from_task_id IN (%s) OR to_task_id IN (%s))
		`, ph, ph), edgeArgs...); err != nil {
			return fmt.Errorf("cancel wakeup_edges on archive: %w", err)
		}
		if err := skipChildParentNotificationsForArchivedTasksTx(ctx, tx, allIDs, "task archived", now); err != nil {
			return fmt.Errorf("skip child_parent_notifications on archive: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM task_reaction_actions WHERE task_id IN (%s) AND event_id = ''`, ph), idArgs...); err != nil {
			return fmt.Errorf("purge unsettled task_reaction_actions on archive: %w", err)
		}

		affectedIDs = dedupeStrings(append(cascadeSeeds, cascadedIDs...))

		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventTaskArchived,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"taskId":     taskID,
				"projectId":  projectID,
				"archivedAt": now,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		events = append([]protocol.EventRecord{ev}, cascadeEvs...)

		task, err := loadTaskSummaryTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		out = task
		return nil
	})
	return out, affectedIDs, events, err
}

// UnarchiveTask restores an archived task and its subtasks, reactivating ryugi_bindings
// whose frozen_project_dir still exists on disk, and emits task.unarchived.
func (s *Store) UnarchiveTask(ctx context.Context, taskID, actorID string) (protocol.TaskSummary, *protocol.EventRecord, error) {
	task, _, ev, err := s.UnarchiveTaskWithTree(ctx, taskID, actorID)
	return task, ev, err
}

// UnarchiveTaskWithTree restores an archived task and its entire descendant tree in one transaction,
// also returning all affected task IDs for downstream sidecar sync.
func (s *Store) UnarchiveTaskWithTree(ctx context.Context, taskID, actorID string) (protocol.TaskSummary, []string, *protocol.EventRecord, error) {
	var out protocol.TaskSummary
	var affectedIDs []string
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()
	if actorID == "" {
		actorID = "human"
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}

		allIDs, err := collectTaskTreeIDsTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		affectedIDs = allIDs
		ph := sqlPlaceholders(len(allIDs))
		idArgs := toAnySlice(allIDs)

		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`UPDATE tasks SET archived_at = NULL, version = version + 1 WHERE task_id IN (%s)`, ph),
			idArgs...,
		); err != nil {
			return fmt.Errorf("unarchive tasks: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			fmt.Sprintf(`UPDATE human_participated_tasks SET active = 1 WHERE task_id IN (%s)`, ph),
			idArgs...,
		); err != nil {
			return fmt.Errorf("reactivate human_participated_tasks: %w", err)
		}

		// Reactivate ryugi_bindings whose frozen directory still exists on disk.
		bRows, err := tx.QueryContext(ctx,
			fmt.Sprintf(`SELECT binding_id, frozen_project_dir FROM ryugi_bindings WHERE task_id IN (%s) AND active = 0`, ph),
			idArgs...,
		)
		if err != nil {
			return fmt.Errorf("query ryugi_bindings for unarchive: %w", err)
		}
		var reactivateIDs []string
		for bRows.Next() {
			var bid, dir string
			if err := bRows.Scan(&bid, &dir); err != nil {
				bRows.Close()
				return err
			}
			if strings.TrimSpace(dir) != "" {
				if info, sErr := os.Stat(dir); sErr == nil && info.IsDir() {
					reactivateIDs = append(reactivateIDs, bid)
				}
			}
		}
		if err := bRows.Err(); err != nil {
			bRows.Close()
			return err
		}
		bRows.Close()

		for _, bid := range reactivateIDs {
			if _, err := tx.ExecContext(ctx, `UPDATE ryugi_bindings SET active = 1, updated_at = ? WHERE binding_id = ?`, now, bid); err != nil {
				return fmt.Errorf("reactivate ryugi_binding %s: %w", bid, err)
			}
		}

		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventTaskUnarchived,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"taskId":    taskID,
				"projectId": projectID,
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
	return out, affectedIDs, emitted, err
}

// DeleteTask permanently deletes a task and all its subtasks across all 12 dependent child tables
// in strict reverse FK order inside a single write transaction. Returns the owning projectID,
// a deduplicated list of deleted deliveryIDs (so Hub cleans up only under its own dataDir/deliveries/),
// and the emitted task.deleted event. Symmetrically decrements delivery_blobs.ref_count for removed deliveries.
func (s *Store) DeleteTask(ctx context.Context, taskID, actorID string) (string, []string, *protocol.EventRecord, error) {
	projID, dlvIDs, _, _, events, err := s.DeleteTaskWithTree(ctx, taskID, actorID)
	var ev *protocol.EventRecord
	if len(events) > 0 {
		e := events[0]
		ev = &e
	}
	return projID, dlvIDs, ev, err
}

// DeleteTaskWithTree permanently deletes a task and its descendant tree in one transaction,
// settling paired review gates, cascading downstream queued pipeline siblings, cancelling
// armed wake_gates targeting deleted tasks, and returning all deleted/cascaded IDs and events.
func (s *Store) DeleteTaskWithTree(ctx context.Context, taskID, actorID string) (string, []string, []string, []string, []protocol.EventRecord, error) {
	var projectID string
	var deliveryIDs []string
	var deletedIDs []string
	var cascadedIDs []string
	var events []protocol.EventRecord
	now := time.Now().UnixMilli()
	if actorID == "" {
		actorID = "human"
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&projectID); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}

		allIDs, err := collectTaskTreeIDsTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		deletedIDs = allIDs
		ph := sqlPlaceholders(len(allIDs))
		idArgs := toAnySlice(allIDs)

		// Reject if any task in the tree has an active attempt.
		var activeCount int
		if err := tx.QueryRowContext(ctx,
			fmt.Sprintf(`SELECT COUNT(*) FROM tasks WHERE task_id IN (%s) AND active_attempt_id IS NOT NULL AND active_attempt_id != ''`, ph),
			idArgs...,
		).Scan(&activeCount); err != nil {
			return err
		}
		if activeCount > 0 {
			return fmt.Errorf("%w: task %s has an active attempt", ErrTaskActive, taskID)
		}
		var activeAttRows int
		if err := tx.QueryRowContext(ctx,
			fmt.Sprintf(`SELECT COUNT(*) FROM attempts WHERE task_id IN (%s) AND state IN (%s)`, ph, protocol.SQLInClause(protocol.ActiveAttemptStates)),
			idArgs...,
		).Scan(&activeAttRows); err != nil {
			return err
		}
		if activeAttRows > 0 {
			return fmt.Errorf("%w: task %s has an active attempt", ErrTaskActive, taskID)
		}

		// Protect the unique Hebi8 main conversation (hebi8_main_task_id) and sole _pa conversation from deletion.
		if isMain, mErr := isHebi8MainTaskInTreeTx(ctx, tx, allIDs); mErr != nil {
			return mErr
		} else if isMain {
			return fmt.Errorf("%w: cannot delete the Hebi8 main conversation", ErrForbidden)
		}
		if projectID == protocol.PAProjectID {
			var otherPA int
			if err := tx.QueryRowContext(ctx,
				fmt.Sprintf(`SELECT COUNT(*) FROM tasks WHERE project_id = ? AND task_id NOT IN (%s)`, ph),
				append([]any{protocol.PAProjectID}, idArgs...)...,
			).Scan(&otherPA); err != nil {
				return err
			}
			if otherPA == 0 {
				return fmt.Errorf("%w: cannot delete the only Hebi8 conversation", ErrForbidden)
			}
		}

		// Collect deleted delivery IDs (for safe Hub-side dataDir/deliveries/<deliveryId> cleanup)
		// and symmetrically decrement delivery_blobs.ref_count once per distinct sha256 per delivery.
		seenDlvs := map[string]bool{}
		blobDecCounts := map[string]int{}
		dlvRows, err := tx.QueryContext(ctx, fmt.Sprintf(`SELECT delivery_id, manifest_json FROM deliveries WHERE task_id IN (%s)`, ph), idArgs...)
		if err != nil {
			return fmt.Errorf("query deliveries for delete: %w", err)
		}
		for dlvRows.Next() {
			var dlvID, manifestJSON string
			if err := dlvRows.Scan(&dlvID, &manifestJSON); err != nil {
				dlvRows.Close()
				return err
			}
			dlvID = strings.TrimSpace(dlvID)
			if dlvID != "" && !seenDlvs[dlvID] {
				seenDlvs[dlvID] = true
				deliveryIDs = append(deliveryIDs, dlvID)
			}
			if strings.TrimSpace(manifestJSON) != "" {
				var man protocol.DeliveryManifest
				if json.Unmarshal([]byte(manifestJSON), &man) == nil && len(man.Blobs) > 0 {
					seenInDlv := map[string]bool{}
					for _, b := range man.Blobs {
						sha := strings.ToLower(strings.TrimSpace(b.SHA256))
						if sha != "" && !seenInDlv[sha] {
							seenInDlv[sha] = true
							blobDecCounts[sha]++
						}
					}
				}
			}
		}
		if err := dlvRows.Err(); err != nil {
			dlvRows.Close()
			return err
		}
		dlvRows.Close()

		for sha, dec := range blobDecCounts {
			if _, err := tx.ExecContext(ctx, `
				UPDATE delivery_blobs SET ref_count = MAX(0, ref_count - ?) WHERE sha256 = ?
			`, dec, sha); err != nil {
				return fmt.Errorf("decrement delivery_blobs ref_count for %s: %w", sha, err)
			}
		}

		// Reverse FK cascade cleanup across all 12 child tables + subtasks -> target task.
		// 1. annotations (clear any cross-task references to these deliveries/attempts first)
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE annotations SET resolution_delivery_id = NULL
			WHERE resolution_delivery_id IN (SELECT delivery_id FROM deliveries WHERE task_id IN (%s))
		`, ph), idArgs...); err != nil {
			return fmt.Errorf("clear annotation resolution_delivery_id: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE annotations SET triggered_attempt_id = NULL
			WHERE triggered_attempt_id IN (SELECT attempt_id FROM attempts WHERE task_id IN (%s))
		`, ph), idArgs...); err != nil {
			return fmt.Errorf("clear annotation triggered_attempt_id: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM annotations WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete annotations: %w", err)
		}

		// 2. ryugi_bindings
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM ryugi_bindings WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete ryugi_bindings: %w", err)
		}

		// 3. deliveries + atomically enqueue deleted deliveryIDs into pending_delivery_cleanups in the same tx
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM deliveries WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete deliveries: %w", err)
		}
		for _, dlvID := range deliveryIDs {
			if _, err := tx.ExecContext(ctx, `
				INSERT OR REPLACE INTO pending_delivery_cleanups (delivery_id, created_at)
				VALUES (?, ?)
			`, dlvID, now); err != nil {
				return fmt.Errorf("record pending_delivery_cleanups for %s: %w", dlvID, err)
			}
		}

		// 4. approvals
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM approvals WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete approvals: %w", err)
		}

		// 5. task_pending_inputs
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM task_pending_inputs WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete task_pending_inputs: %w", err)
		}

		// 6. inbox_items
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM inbox_items WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete inbox_items: %w", err)
		}

		// 7. task_sources
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM task_sources WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete task_sources: %w", err)
		}

		// 8. board_messages
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM board_messages WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete board_messages: %w", err)
		}

		// 9. board_members (clear references to worker_task_id from any parent board first)
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE board_members SET worker_task_id = NULL WHERE worker_task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("clear board_members.worker_task_id: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM board_members WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete board_members: %w", err)
		}

		// 9b. child_parent_notifications (must precede attempts & tasks deletion due to FKs)
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			DELETE FROM child_parent_notifications
			WHERE child_task_id IN (%s)
			   OR parent_task_id IN (%s)
			   OR child_attempt_id IN (SELECT attempt_id FROM attempts WHERE task_id IN (%s))
		`, ph, ph, ph), append(append(append([]any(nil), idArgs...), idArgs...), idArgs...)...); err != nil {
			return fmt.Errorf("delete child_parent_notifications: %w", err)
		}

		// 10. attempts
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM attempts WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete attempts: %w", err)
		}

		// 11. agent_sessions
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM agent_sessions WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete agent_sessions: %w", err)
		}

		// 12. events
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM events WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete events: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM human_participated_tasks WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete human_participated_tasks: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM task_context_inputs WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete task_context_inputs: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM task_continuity_state WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete task_continuity_state: %w", err)
		}

		// 12b. Settle paired review gates & downstream pipeline sibling chains BEFORE removing edges/gates.
		escalatedWorkers, err := closeReviewGatesOnTasksRemovedTx(ctx, tx, allIDs, true, "task deleted", now)
		if err != nil {
			return fmt.Errorf("settle review gates on delete: %w", err)
		}
		cascadeSeeds := append(append([]string(nil), allIDs...), escalatedWorkers...)
		dsCancelledIDs, cascadeEvs, err := cancelDownstreamPipelineTasksTx(
			ctx, tx, cascadeSeeds, taskID,
			fmt.Sprintf("predecessor task %s deleted", taskID), now, false,
		)
		if err != nil {
			return fmt.Errorf("cascade pipeline on delete: %w", err)
		}
		cascadedIDs = dedupeStrings(append(append([]string(nil), dsCancelledIDs...), escalatedWorkers...))

		// Cancel any armed wake_gates whose target_mailbox points to a deleted task.
		mbArgs := make([]any, 0, len(allIDs)+1)
		mbArgs = append(mbArgs, now)
		for _, id := range allIDs {
			mbArgs = append(mbArgs, "task:"+id)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
			UPDATE wake_gates SET state = 'cancelled', updated_at = ?
			WHERE state = 'armed' AND target_mailbox IN (%s)
		`, ph), mbArgs...); err != nil {
			return fmt.Errorf("cancel wake_gates targeting deleted tasks: %w", err)
		}

		// task_reaction_actions, task_rollover_state, wakeup_edges, task_review_gates
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM task_reaction_actions WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete task_reaction_actions: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM task_rollover_state WHERE task_id IN (%s)`, ph), idArgs...); err != nil {
			return fmt.Errorf("delete task_rollover_state: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM wakeup_edges WHERE from_task_id IN (%s) OR to_task_id IN (%s)`, ph, ph), append(append([]any(nil), idArgs...), idArgs...)...); err != nil {
			return fmt.Errorf("delete wakeup_edges: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`DELETE FROM task_review_gates WHERE worker_task_id IN (%s) OR parent_task_id IN (%s)`, ph, ph), append(append([]any(nil), idArgs...), idArgs...)...); err != nil {
			return fmt.Errorf("delete task_review_gates: %w", err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`UPDATE task_review_gates SET reviewer_task_id = '', updated_at = ? WHERE reviewer_task_id IN (%s)`, ph), append([]any{now}, idArgs...)...); err != nil {
			return fmt.Errorf("clear dangling reviewer_task_id in task_review_gates: %w", err)
		}

		// 13. subtasks (deepest first) -> target task
		for i := len(allIDs) - 1; i >= 0; i-- {
			if _, err := tx.ExecContext(ctx, `DELETE FROM tasks WHERE task_id = ?`, allIDs[i]); err != nil {
				return fmt.Errorf("delete task %s: %w", allIDs[i], err)
			}
		}

		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "project:" + projectID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventTaskDeleted,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"taskId":       taskID,
				"projectId":    projectID,
				"deletedCount": len(allIDs),
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		events = append([]protocol.EventRecord{ev}, cascadeEvs...)
		return nil
	})
	return projectID, deliveryIDs, deletedIDs, cascadedIDs, events, err
}

// CrossAdapterDeltaTurn summarizes one terminal turn produced by another ACP session
// on the same task that the target agent_session has not yet observed.
type CrossAdapterDeltaTurn struct {
	AttemptID        string
	AttemptNo        int
	Adapter          protocol.Adapter
	State            protocol.AttemptState
	PromptText       string
	ReplyText        string
	ErrorDetail      string
	OutputDeliveryID string
	DeliverySummary  string
	FilesChanged     int
	Insertions       int
	Deletions        int
	FolderChanges    *protocol.FolderChangesSummary
}

// ListCrossAdapterDeltaTurns returns terminal valid turns on att.TaskID that occurred
// strictly after the target agent_session's last_synced_attempt_no watermark and before
// att.AttemptNo, executed outside att.WBSessionID, ordered by attempt_no ASC.
func (s *Store) ListCrossAdapterDeltaTurns(ctx context.Context, att AttemptRecord) ([]CrossAdapterDeltaTurn, int, error) {
	if strings.TrimSpace(att.TaskID) == "" || strings.TrimSpace(att.WBSessionID) == "" || att.AttemptNo <= 1 {
		return nil, 0, nil
	}
	var out []CrossAdapterDeltaTurn
	var syncedWatermark int
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var lastSynced int
		if err := tx.QueryRowContext(ctx, `
			SELECT last_synced_attempt_no
			FROM agent_sessions
			WHERE wb_session_id = ?
		`, att.WBSessionID).Scan(&lastSynced); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		syncedWatermark = lastSynced

		var taskGoal string
		var deltaFloor int
		_ = tx.QueryRowContext(ctx, `SELECT goal, COALESCE(delta_floor_attempt_no, 0) FROM tasks WHERE task_id = ?`, att.TaskID).Scan(&taskGoal, &deltaFloor)
		if deltaFloor > syncedWatermark {
			syncedWatermark = deltaFloor
		}

		rows, err := tx.QueryContext(ctx, `
			SELECT a.attempt_id, a.attempt_no, a.adapter, a.state,
			       a.trigger_payload_json, a.error_detail, a.output_delivery_id, a.folder_changes_json,
			       d.summary, d.manifest_json
			FROM attempts a
			LEFT JOIN deliveries d ON d.delivery_id = a.output_delivery_id
			WHERE a.task_id = ?
			  AND a.attempt_no > ?
			  AND a.attempt_no < ?
			  AND (a.wb_session_id IS NULL OR a.wb_session_id != ?)
			  AND a.trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
			  AND (
				a.state IN ('succeeded', 'needs_verification')
				OR (a.state IN ('failed', 'cancelled', 'expired') AND (a.prompt_dispatched = 1 OR a.output_delivery_id IS NOT NULL))
			  )
			ORDER BY a.attempt_no ASC
		`, att.TaskID, syncedWatermark, att.AttemptNo, att.WBSessionID)
		if err != nil {
			return err
		}
		type rawRow struct {
			turn           CrossAdapterDeltaTurn
			triggerPayload string
			folderChanges  sql.NullString
			manifestJSON   sql.NullString
		}
		var rawRows []rawRow
		for rows.Next() {
			var rr rawRow
			var adapterStr, stateStr string
			var errDetail, outDlv, dlvSummary sql.NullString
			if err := rows.Scan(
				&rr.turn.AttemptID, &rr.turn.AttemptNo, &adapterStr, &stateStr,
				&rr.triggerPayload, &errDetail, &outDlv, &rr.folderChanges,
				&dlvSummary, &rr.manifestJSON,
			); err != nil {
				rows.Close()
				return err
			}
			rr.turn.Adapter = protocol.Adapter(adapterStr)
			rr.turn.State = protocol.AttemptState(stateStr)
			if errDetail.Valid {
				rr.turn.ErrorDetail = errDetail.String
			}
			if outDlv.Valid {
				rr.turn.OutputDeliveryID = outDlv.String
			}
			if dlvSummary.Valid {
				rr.turn.DeliverySummary = dlvSummary.String
			}
			rawRows = append(rawRows, rr)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		for _, rr := range rawRows {
			t := rr.turn
			t.PromptText = strings.TrimSpace(extractBoundedPromptText(rr.triggerPayload))
			if t.PromptText == "" && t.AttemptNo == 1 {
				t.PromptText = strings.TrimSpace(taskGoal)
			}
			if rr.manifestJSON.Valid && strings.TrimSpace(rr.manifestJSON.String) != "" {
				var m protocol.DeliveryManifest
				if json.Unmarshal([]byte(rr.manifestJSON.String), &m) == nil {
					t.FilesChanged = m.FilesChanged
					t.Insertions = m.Insertions
					t.Deletions = m.Deletions
				}
			}
			if rr.folderChanges.Valid && strings.TrimSpace(rr.folderChanges.String) != "" {
				var fc protocol.FolderChangesSummary
				if json.Unmarshal([]byte(rr.folderChanges.String), &fc) == nil {
					t.FolderChanges = &fc
				}
			}

			reply, err := selectAttemptReplyTx(ctx, tx, t.AttemptID)
			if err != nil {
				return err
			}
			t.ReplyText = reply.text
			out = append(out, t)
		}
		return nil
	})
	return out, syncedWatermark, err
}
