package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"strings"
)

const taskSummarySelectSQL = `
		SELECT t.task_id, t.project_id, t.parent_task_id,
		       t.root_task_id, t.settle_policy, t.barrier_group, t.after_task_id,
		       t.delegated_by_attempt_id, t.delegated_role,
		       (SELECT COUNT(*) FROM tasks ct WHERE ct.parent_task_id = t.task_id AND ct.archived_at IS NULL) AS child_count,
		       (SELECT COUNT(*) FROM tasks ct WHERE ct.parent_task_id = t.task_id AND ct.archived_at IS NULL AND ct.state IN ('queued', 'waiting_resource', 'running', 'waiting_approval')) AS active_child_count,
		       (SELECT COUNT(*) FROM approvals ap
		        JOIN tasks ct ON ct.task_id = ap.task_id
		        JOIN attempts ca ON ca.attempt_id = ap.attempt_id
		        WHERE ct.parent_task_id = t.task_id
		          AND ct.archived_at IS NULL
		          AND ap.attempt_id = ct.active_attempt_id
		          AND ca.state IN ('leased', 'preparing', 'waiting_resource', 'running', 'swarm_monitoring', 'waiting_approval')
		          AND ap.state = 'pending') AS pending_child_approvals,
		       t.title, t.goal, t.tags_json,
		       t.required_capability, t.preferred_adapter, t.state, t.waiting_reason,
		       t.active_attempt_id, a.state, t.latest_delivery_id, d.head_sha,
		       (SELECT COUNT(*) FROM annotations an WHERE an.task_id = t.task_id AND an.status = 'open') AS open_ann,
		       (SELECT COUNT(*) FROM deliveries dl WHERE dl.task_id = t.task_id) AS dlv_count,
		       (SELECT COUNT(*) FROM task_pending_inputs pi WHERE pi.task_id = t.task_id AND pi.state = 'queued') AS queued_inputs,
		       (SELECT COUNT(*) FROM board_members bm WHERE bm.task_id = t.task_id AND bm.state IN ('working', 'waiting'))
		       + (SELECT COUNT(*) FROM tasks ct WHERE ct.parent_task_id = t.task_id AND ct.archived_at IS NULL AND ct.state NOT IN ('done', 'cancelled')
		          AND NOT EXISTS (SELECT 1 FROM board_members bm2 WHERE bm2.task_id = t.task_id AND bm2.worker_task_id = ct.task_id)) AS worker_count,
		       t.version, t.ready_version, MIN(t.seen_ready_version, t.ready_version),
		       COALESCE(h.human_subscribed, 0), COALESCE(h.human_ack_seq, 0), COALESCE(h.human_notify_seq, 0),
		       COALESCE(h.human_notify_kind, ''), COALESCE(h.human_notify_summary, ''),
		       t.created_by, t.created_at, t.updated_at, t.archived_at
		FROM tasks t
		LEFT JOIN attempts a ON a.attempt_id = t.active_attempt_id
		LEFT JOIN deliveries d ON d.delivery_id = t.latest_delivery_id
		LEFT JOIN human_participated_tasks h ON h.task_id = t.task_id AND h.active = 1
`

func archivedFilterSQL(filter string) string {
	switch strings.ToLower(strings.TrimSpace(filter)) {
	case "only":
		return "t.archived_at IS NOT NULL"
	case "all":
		return "1 = 1"
	default:
		return "t.archived_at IS NULL"
	}
}

// ListProjectTasks returns tasks for a project ordered by recent updates.
// Optional archivedFilter supports "active" (default), "only", or "all".
func (s *Store) ListProjectTasks(ctx context.Context, projectID string, archivedFilter ...string) ([]protocol.TaskSummary, error) {
	if _, err := s.GetProject(ctx, projectID); err != nil {
		return nil, err
	}
	filter := "active"
	if len(archivedFilter) > 0 && strings.TrimSpace(archivedFilter[0]) != "" {
		filter = archivedFilter[0]
	}
	orderClause := `ORDER BY t.updated_at DESC`
	if strings.EqualFold(strings.TrimSpace(filter), "only") {
		orderClause = `ORDER BY COALESCE(t.archived_at, t.updated_at) DESC, t.updated_at DESC`
	}
	tasks := []protocol.TaskSummary{}
	rows, err := s.ro.QueryContext(ctx, taskSummarySelectSQL+`
		WHERE t.project_id = ? AND `+archivedFilterSQL(filter)+`
		`+orderClause, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		ts, err := scanTaskSummary(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, ts)
	}
	return tasks, rows.Err()
}

func scanTaskSummary(scanner interface{ Scan(...any) error }) (protocol.TaskSummary, error) {
	var ts protocol.TaskSummary
	var parentID, rootID, settlePolicy, barrierGroup, afterID, delegatedByAtt, delegatedRole, tagsJSON, waitingReason, activeAttID, activeAttState, latestDlvID, latestHead sql.NullString
	var archivedAt sql.NullInt64
	var adapter, state, createdBy string
	var humanSubInt int
	var humanAckSeq, humanNotifySeq int64
	var humanNotifyKind, humanNotifySummary string
	if err := scanner.Scan(
		&ts.TaskID, &ts.ProjectID, &parentID,
		&rootID, &settlePolicy, &barrierGroup, &afterID,
		&delegatedByAtt, &delegatedRole,
		&ts.ChildCount, &ts.ActiveChildCount, &ts.PendingChildApprovals,
		&ts.Title, &ts.Goal, &tagsJSON,
		&ts.RequiredCapability, &adapter, &state, &waitingReason,
		&activeAttID, &activeAttState, &latestDlvID, &latestHead,
		&ts.OpenAnnotationCount, &ts.DeliveryCount,
		&ts.QueuedInputCount, &ts.WorkerCount,
		&ts.Version, &ts.ReadyVersion, &ts.SeenReadyVersion,
		&humanSubInt, &humanAckSeq, &humanNotifySeq, &humanNotifyKind, &humanNotifySummary,
		&createdBy, &ts.CreatedAt, &ts.UpdatedAt, &archivedAt,
	); err != nil {
		return ts, err
	}
	ts.HumanSubscribed = humanSubInt != 0
	ts.HumanNotifySeq = humanNotifySeq
	ts.HumanUnread = ts.HumanSubscribed && humanNotifySeq > humanAckSeq
	ts.HumanNotifyKind = humanNotifyKind
	ts.HumanNotifySummary = humanNotifySummary
	ts.PreferredAdapter = protocol.Adapter(adapter)
	ts.State = protocol.TaskState(state)
	ts.CreatedBy = protocol.TaskCreatedBy(createdBy)
	if parentID.Valid {
		ts.ParentTaskID = parentID.String
	}
	if rootID.Valid {
		ts.RootTaskID = rootID.String
	}
	if settlePolicy.Valid {
		ts.SettlePolicy = settlePolicy.String
	}
	if barrierGroup.Valid {
		ts.BarrierGroup = barrierGroup.String
	}
	if afterID.Valid {
		ts.AfterTaskID = afterID.String
	}
	if delegatedByAtt.Valid {
		ts.DelegatedByAttemptID = delegatedByAtt.String
	}
	if delegatedRole.Valid {
		ts.DelegatedRole = delegatedRole.String
	}
	if tagsJSON.Valid && strings.TrimSpace(tagsJSON.String) != "" && strings.TrimSpace(tagsJSON.String) != "[]" {
		var parsed []string
		if json.Unmarshal([]byte(tagsJSON.String), &parsed) == nil {
			ts.Tags = protocol.NormalizeTaskTags(parsed)
		}
	}
	if waitingReason.Valid {
		ts.WaitingReason = waitingReason.String
	}
	if activeAttID.Valid {
		ts.ActiveAttemptID = activeAttID.String
	}
	if activeAttState.Valid {
		st := protocol.AttemptState(activeAttState.String)
		ts.ActiveAttemptState = &st
	}
	if latestDlvID.Valid {
		ts.LatestDeliveryID = latestDlvID.String
	}
	if latestHead.Valid {
		ts.LatestDeliveryHead = latestHead.String
	}
	if archivedAt.Valid {
		v := archivedAt.Int64
		ts.ArchivedAt = &v
	}
	return ts, nil
}

const (
	// TimelineInlineRecentAttempts is the number of tail visible turns whose raw ACP events
	// are inlined directly in GetTaskTimeline (beforeSeq == 0) so initial paint requires 1 RTT.
	TimelineInlineRecentAttempts = 6
	// TimelineInlineAttemptRawLimit matches the client raw page size (500).
	TimelineInlineAttemptRawLimit = 500
)

// GetTaskTimeline loads a task with its attempts, immutable deliveries,
// Ryugi bindings, annotations, pending inputs, approvals, sources, board members,
// and timeline events inside a read-only transaction (without inline raw ACP payloads).
func (s *Store) GetTaskTimeline(ctx context.Context, taskID string, beforeSeq int64, includeRaw bool) (protocol.TaskTimelineResponse, error) {
	return s.GetTaskTimelineWithOptions(ctx, taskID, TimelineOptions{
		BeforeSeq:  beforeSeq,
		IncludeRaw: includeRaw,
	})
}

// GetTaskTimelineWithOptions loads a task timeline and optionally inlines tail recent raw ACP turns
// when opts.InlineRecentRaw is requested by conversation consumers.
func (s *Store) GetTaskTimelineWithOptions(ctx context.Context, taskID string, opts TimelineOptions) (protocol.TaskTimelineResponse, error) {
	beforeSeq := opts.BeforeSeq
	includeRaw := opts.IncludeRaw
	resp := protocol.TaskTimelineResponse{
		Attempts:      []protocol.AttemptView{},
		Deliveries:    []protocol.DeliveryView{},
		Annotations:   []protocol.AnnotationView{},
		PendingInputs: []protocol.PendingInput{},
		Approvals:     []protocol.ApprovalView{},
		Sources:       []protocol.TaskSource{},
		BoardMembers:  []protocol.BoardMemberCursor{},
		Events:        []protocol.EventRecord{},
	}

	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx, taskSummarySelectSQL+`
			WHERE t.task_id = ?
		`, taskID)
		task, err := scanTaskSummary(row)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		resp.Task = task
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events`).Scan(&resp.SnapshotSeq); err != nil {
			return fmt.Errorf("query timeline snapshotSeq: %w", err)
		}

		var cfgRaw sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT desired_config_json FROM tasks WHERE task_id = ?`, taskID).Scan(&cfgRaw); err == nil && cfgRaw.Valid && cfgRaw.String != "" {
			var m map[string]string
			if json.Unmarshal([]byte(cfgRaw.String), &m) == nil && len(m) > 0 {
				if protocol.IsFullBypassMode(m["mode"]) {
					if protocol.IsAgyYoloMode(resp.Task.PreferredAdapter, m["mode"]) {
						m["mode"] = "yolo"
					} else {
						delete(m, "mode")
					}
				}
				if len(m) > 0 {
					resp.RuntimeConfig = m
				}
			}
		}

		// Attempts (hide internal rollover :seal / :renew attempts from user-visible timeline turns)
		aRows, err := tx.QueryContext(ctx, `
			SELECT attempt_id, task_id, project_id, attempt_no, machine_id, adapter,
			       part_id, location_id, isolation, folder_changes_json, token_usage_json,
			       trigger_kind, trigger_payload_json, desired_config_json, worktree_path, base_sha, output_delivery_id,
			       state, completion_source, error_code, error_detail,
			       execution_disposition, late_terminal_state, late_completed_at, session_reset_reason,
			       turn_presence_mode,
			       dispatched_at, runner_received_at, last_renewed_at, pending_outbox_at, reconciled_at,
			       started_at, finished_at
			FROM attempts
			WHERE task_id = ? AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
			ORDER BY attempt_no ASC
		`, taskID)
		if err != nil {
			return err
		}
		defer aRows.Close()
		for aRows.Next() {
			att, err := scanAttemptView(aRows)
			if err != nil {
				return err
			}
			if att.PromptText == "" && att.TriggerKind == protocol.TriggerInitial {
				att.PromptText = truncatePromptText(resp.Task.Goal)
			}
			refineAttemptInitiatorFromTask(&att, resp.Task.ParentTaskID, resp.Task.DelegatedByAttemptID, resp.Task.CreatedBy, resp.Task.Goal)
			resp.Attempts = append(resp.Attempts, att)
		}
		if err := aRows.Err(); err != nil {
			return err
		}

		resp.ReplyEventIDs, err = replyAnchorsTx(ctx, tx, taskID)
		if err != nil {
			return err
		}

		// A dispatched in-turn message has left the queue but belongs next
		// to its original attempt, including beyond the timeline event page.
		resp.InTurnInputs, err = listInTurnInputsTx(ctx, tx, taskID)
		if err != nil {
			return err
		}

		// Ryugi bindings grouped by delivery_id
		bindingsByDelivery := map[string][]protocol.RyugiBindingView{}
		bRows, err := tx.QueryContext(ctx, `
			SELECT binding_id, delivery_id, project_id, task_id, frozen_project_dir,
			       artifact_locator, derived_artifact_id, open_url,
			       last_thread_receipt, last_changes_receipt, active, created_at, updated_at
			FROM ryugi_bindings
			WHERE task_id = ?
			ORDER BY artifact_locator ASC
		`, taskID)
		if err != nil {
			return err
		}
		defer bRows.Close()
		for bRows.Next() {
			b, err := scanRyugiBinding(bRows)
			if err != nil {
				return err
			}
			bindingsByDelivery[b.DeliveryID] = append(bindingsByDelivery[b.DeliveryID], b)
		}
		if err := bRows.Err(); err != nil {
			return err
		}

		// Deliveries
		dRows, err := tx.QueryContext(ctx, `
			SELECT d.delivery_id, d.project_id, d.task_id, d.attempt_id, d.source_machine_id,
			       d.repo_identity, d.base_sha, d.head_sha, d.git_ref, d.kind, d.summary,
			       d.manifest_json, d.frozen_snapshot_dir, d.ryugi_sync_state,
			       d.late_arrival, d.pinned, d.created_at,
			       (SELECT COUNT(*) FROM annotations an WHERE an.delivery_id = d.delivery_id AND an.status = 'open') AS open_ann
			FROM deliveries d
			WHERE d.task_id = ?
			ORDER BY d.created_at ASC
		`, taskID)
		if err != nil {
			return err
		}
		defer dRows.Close()
		for dRows.Next() {
			dlv, err := scanDeliveryView(dRows)
			if err != nil {
				return err
			}
			dlv.RyugiBindings = bindingsByDelivery[dlv.DeliveryID]
			resp.Deliveries = append(resp.Deliveries, dlv)
		}
		if err := dRows.Err(); err != nil {
			return err
		}

		// Annotations
		anRows, err := tx.QueryContext(ctx, `
			SELECT annotation_id, project_id, task_id, delivery_id, source, external_key,
			       anchor_json, body, status, triggered_attempt_id, resolution_delivery_id,
			       resolution_note, created_at, resolved_at
			FROM annotations
			WHERE task_id = ?
			ORDER BY created_at ASC
		`, taskID)
		if err != nil {
			return err
		}
		defer anRows.Close()
		for anRows.Next() {
			an, err := scanAnnotationView(anRows)
			if err != nil {
				return err
			}
			resp.Annotations = append(resp.Annotations, an)
		}
		if err := anRows.Err(); err != nil {
			return err
		}

		// Pending Inputs (queued)
		piRows, err := tx.QueryContext(ctx, `
			SELECT input_id, task_id, project_id, kind, source, body, payload_json, position, state, created_at, updated_at, dispatched_attempt_id
			FROM task_pending_inputs
			WHERE task_id = ? AND state = 'queued'
			ORDER BY position ASC, created_at ASC
		`, taskID)
		if err != nil {
			return err
		}
		defer piRows.Close()
		for piRows.Next() {
			pi, err := scanPendingInput(piRows)
			if err != nil {
				return err
			}
			resp.PendingInputs = append(resp.PendingInputs, pi)
		}
		if err := piRows.Err(); err != nil {
			return err
		}

		// Approvals
		apRows, err := tx.QueryContext(ctx, approvalSelectSQL+`
			WHERE task_id = ?
			ORDER BY created_at DESC
		`, taskID)
		if err != nil {
			return err
		}
		defer apRows.Close()
		for apRows.Next() {
			ap, err := scanApprovalView(apRows)
			if err != nil {
				return err
			}
			resp.Approvals = append(resp.Approvals, ap)
		}
		if err := apRows.Err(); err != nil {
			return err
		}

		// Task Sources
		srcRows, err := tx.QueryContext(ctx, `
			SELECT source_id, task_id, project_id, kind, label, uri_or_ref, created_at
			FROM task_sources
			WHERE task_id = ?
			ORDER BY created_at ASC
		`, taskID)
		if err != nil {
			return err
		}
		defer srcRows.Close()
		for srcRows.Next() {
			src, err := scanTaskSource(srcRows)
			if err != nil {
				return err
			}
			resp.Sources = append(resp.Sources, src)
		}
		if err := srcRows.Err(); err != nil {
			return err
		}

		// Board Members (persisted board_members + virtual parent_task_id child tasks)
		boardMembers, err := listTaskBoardMembersTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		resp.BoardMembers = boardMembers

		// Delegated child sessions (live summary cards for this task)
		children, err := listChildTasksTx(ctx, tx, taskID, false)
		if err != nil {
			return err
		}
		if len(children) > 0 {
			resp.Children = children
		}
		uSummary, uErr := summarizeTaskTreeTokenUsageTx(ctx, tx, taskID)
		if uErr != nil {
			return uErr
		}
		resp.TokenUsage = uSummary

		// Parent & sibling context when viewing a delegated child task
		if resp.Task.ParentTaskID != "" {
			if pRef, pErr := loadParentTaskRefTx(ctx, tx, resp.Task.ParentTaskID); pErr == nil && pRef != nil {
				resp.ParentSummary = pRef
			}
			if sibs, sErr := listChildTasksTx(ctx, tx, resp.Task.ParentTaskID, false); sErr == nil && len(sibs) > 0 {
				resp.SiblingChildren = sibs
			}
		}

		// Events: fetch newest page via ORDER BY seq DESC LIMIT 500, then reverse to ascending order
		var evQuery string
		args := []any{taskID}
		if includeRaw {
			evQuery = `SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
			                  actor_kind, actor_id, kind, visibility, payload_json, created_at
			           FROM events WHERE task_id = ?`
		} else {
			evQuery = `SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
			                  actor_kind, actor_id, kind, visibility, payload_json, created_at
			           FROM events WHERE task_id = ? AND visibility != 'raw_acp'`
		}
		if beforeSeq > 0 {
			evQuery += ` AND seq < ?`
			args = append(args, beforeSeq)
		}
		evQuery += ` ORDER BY seq DESC LIMIT 500`

		eRows, err := tx.QueryContext(ctx, evQuery, args...)
		if err != nil {
			return err
		}
		defer eRows.Close()
		for eRows.Next() {
			ev, err := scanEventRecord(eRows)
			if err != nil {
				return err
			}
			resp.Events = append(resp.Events, ev)
		}
		if err := eRows.Err(); err != nil {
			return err
		}
		// Reverse descending page back into ascending chronological order
		for i, j := 0, len(resp.Events)-1; i < j; i, j = i+1, j-1 {
			resp.Events[i], resp.Events[j] = resp.Events[j], resp.Events[i]
		}
		// Preserve earlier standalone child receipt timeline events past the 500-event page cap on primary loads.
		if beforeSeq == 0 && !includeRaw && len(resp.Events) >= 500 {
			firstLoadedSeq := resp.Events[0].Seq
			rcRows, rcErr := tx.QueryContext(ctx, `
				SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
				       actor_kind, actor_id, kind, visibility, payload_json, created_at
				FROM events
				WHERE task_id = ? AND kind = ? AND seq < ?
				ORDER BY seq ASC
			`, taskID, string(protocol.EventTaskChildReceipt), firstLoadedSeq)
			if rcErr == nil {
				var olderReceipts []protocol.EventRecord
				for rcRows.Next() {
					if ev, sErr := scanEventRecord(rcRows); sErr == nil {
						olderReceipts = append(olderReceipts, ev)
					}
				}
				rcRows.Close()
				if len(olderReceipts) > 0 {
					resp.Events = append(olderReceipts, resp.Events...)
				}
			}
		}

		// Inline raw ACP events for the tail visible turns only when explicitly requested by
		// conversation consumers on primary loads (beforeSeq == 0 && !includeRaw), keeping CLI
		// polling, Deliveries tabs, and internal Hub metadata checks lightweight.
		if opts.InlineRecentRaw && beforeSeq == 0 && !includeRaw && len(resp.Attempts) > 0 {
			startIdx := 0
			if len(resp.Attempts) > TimelineInlineRecentAttempts {
				startIdx = len(resp.Attempts) - TimelineInlineRecentAttempts
			}
			tailAttempts := resp.Attempts[startIdx:]
			resp.RecentAttemptRaw = make(map[string][]protocol.EventRecord, len(tailAttempts))
			resp.AttemptRawComplete = make(map[string]bool, len(tailAttempts))
			for _, att := range tailAttempts {
				rawEvs, complete, rawErr := listAttemptRawEventsPageTx(ctx, tx, att.AttemptID, nil, 0, TimelineInlineAttemptRawLimit, true)
				if rawErr != nil {
					return rawErr
				}
				resp.RecentAttemptRaw[att.AttemptID] = rawEvs
				resp.AttemptRawComplete[att.AttemptID] = complete
			}
		}

		// Real ACP context window usage scoped to the task's latest live session.
		if cu, cuErr := loadTaskLatestContextUsageTx(ctx, tx, taskID); cuErr == nil && cu != nil {
			resp.ContextUsage = cu
		}
		// Linear session rollover summary & full-history run list (independent of 500-event page cap).
		if ro, roErr := loadTaskRolloverSummaryTx(ctx, tx, taskID); roErr == nil && ro != nil {
			resp.Rollover = ro
		}
		if runs, runErr := loadTaskRolloverRunsTx(ctx, tx, taskID); runErr == nil && len(runs) > 0 {
			resp.RolloverRuns = runs
		}
		if reacts, rErr := loadTaskLatestReactionEventsTx(ctx, tx, taskID); rErr == nil && len(reacts) > 0 {
			resp.ReactionEvents = reacts
		}
		// Command discovery must survive timeline pagination and raw-event filtering.
		var commandsRaw string
		commandAdapter := resp.Task.PreferredAdapter
		if len(resp.Attempts) > 0 && resp.Attempts[len(resp.Attempts)-1].Adapter != "" {
			commandAdapter = resp.Attempts[len(resp.Attempts)-1].Adapter
		}
		if commandAdapter == "" {
			commandAdapter = protocol.AdapterAgy
		}
		if err := tx.QueryRowContext(ctx, `SELECT payload_json FROM events WHERE task_id = ? AND kind = ? AND actor_id = ? AND COALESCE(json_extract(payload_json, '$.late_arrival'), 0) = 0 ORDER BY seq DESC LIMIT 1`, taskID, protocol.EventACPCommandsUpdate, commandAdapter).Scan(&commandsRaw); err == nil {
			var payload struct {
				Commands []protocol.AgentSlashCommand `json:"commands"`
			}
			if json.Unmarshal([]byte(commandsRaw), &payload) == nil {
				if payload.Commands == nil {
					payload.Commands = []protocol.AgentSlashCommand{}
				}
				resp.Commands = &payload.Commands
			}
		}
		return nil
	})
	if err != nil {
		return resp, err
	}
	if reviewData, rErr := s.ComputeTaskCodeReview(ctx, taskID, false); rErr == nil && (reviewData.Summary.Available || reviewData.Source != "") {
		sum := reviewData.Summary
		resp.CodeReview = &sum
	}
	s.enrichChildTasksLiveStats(ctx, resp.Children)
	s.enrichChildTasksLiveStats(ctx, resp.SiblingChildren)
	return resp, nil
}

func extractRolloverRunIDFromTriggerPayload(triggerPayloadJSON string) string {
	if strings.TrimSpace(triggerPayloadJSON) == "" {
		return ""
	}
	var doc struct {
		RolloverRunID string `json:"rolloverRunId"`
	}
	if json.Unmarshal([]byte(triggerPayloadJSON), &doc) != nil {
		return ""
	}
	return strings.TrimSpace(doc.RolloverRunID)
}

// inspectRolloverRenewCommitmentTx checks whether a rollover_renew attempt actually committed a new
// generation via session.rollover(status='done') for its rolloverRunId (note: an accepted human Stop
// followed by buffered Runner success leaves attempts.state='succeeded' while recording
// session.rollover(status='interrupted'), which is NOT a committed renewal).
func inspectRolloverRenewCommitmentTx(
	ctx context.Context,
	tx *sql.Tx,
	taskID, attState string,
	sessLocked int,
	sessRuntimeState, trigPayloadJSON string,
) (committed bool, doneAt int64) {
	runID := extractRolloverRunIDFromTriggerPayload(trigPayloadJSON)
	if runID != "" {
		var ts int64
		qErr := tx.QueryRowContext(ctx, `
			SELECT created_at
			FROM events
			WHERE task_id = ? AND kind = ?
			  AND json_extract(payload_json, '$.runId') = ?
			  AND json_extract(payload_json, '$.status') = 'done'
			ORDER BY seq DESC
			LIMIT 1
		`, taskID, string(protocol.EventSessionRollover), runID).Scan(&ts)
		if qErr == nil {
			return true, ts
		}
		return false, 0
	}
	// Fallback only for synthetic test fixtures without rolloverRunId in trigger_payload_json.
	if attState != string(protocol.AttemptSucceeded) || sessLocked != 0 || sessRuntimeState == "" || sessRuntimeState == string(protocol.SessionDead) {
		return false, 0
	}
	_ = tx.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(created_at), 0)
		FROM events
		WHERE task_id = ? AND kind = ? AND json_extract(payload_json, '$.status') = 'done'
	`, taskID, string(protocol.EventSessionRollover)).Scan(&doneAt)
	return true, doneAt
}

func loadTaskLatestContextUsageTx(ctx context.Context, tx *sql.Tx, taskID string) (*protocol.ContextUsage, error) {
	var latestAttID, trigKind, attState, trigPayload, sessID, runtimeState string
	var latestAttNo, locked int
	err := tx.QueryRowContext(ctx, `
		SELECT a.attempt_id, a.attempt_no, a.trigger_kind, a.state, COALESCE(a.trigger_payload_json, ''),
		       COALESCE(a.wb_session_id, ''), COALESCE(s.runtime_state, ''), COALESCE(s.locked, 0)
		FROM attempts a
		LEFT JOIN agent_sessions s ON s.wb_session_id = a.wb_session_id
		WHERE a.task_id = ?
		  AND ((a.wb_session_id IS NOT NULL AND TRIM(a.wb_session_id) != '') OR a.trigger_kind = 'rollover_renew')
		  AND a.trigger_kind != 'rollover_seal'
		ORDER BY a.attempt_no DESC
		LIMIT 1
	`, taskID).Scan(&latestAttID, &latestAttNo, &trigKind, &attState, &trigPayload, &sessID, &runtimeState, &locked)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	sessID = strings.TrimSpace(sessID)
	latestRenewUncommitted := false
	if trigKind == string(protocol.TriggerRolloverRenew) {
		committed, _ := inspectRolloverRenewCommitmentTx(ctx, tx, taskID, attState, locked, runtimeState, trigPayload)
		latestRenewUncommitted = !committed
	}

	if latestRenewUncommitted {
		// Uncommitted :renew (in-flight switching, failed, or human-stopped with buffered Runner success):
		// StartRolloverRenew/CancelRolloverRenew locks prior agent_sessions to prevent ACP resume, NOT because
		// a new generation committed. Preserve the last committed generation's display sample.
		var deltaFloorAttNo int
		var projectID string
		_ = tx.QueryRowContext(ctx, `SELECT COALESCE(delta_floor_attempt_no, 0), project_id FROM tasks WHERE task_id = ?`, taskID).Scan(&deltaFloorAttNo, &projectID)
		lastFoldedAttNo := 0
		if projectID == protocol.PAProjectID {
			_ = tx.QueryRowContext(ctx, `SELECT COALESCE(last_folded_attempt_no, 0) FROM hebi8_rollover_state WHERE id = 1`).Scan(&lastFoldedAttNo)
		}

		pRows, pErr := tx.QueryContext(ctx, `
			SELECT a.attempt_id, a.attempt_no, a.trigger_kind, a.state, COALESCE(a.trigger_payload_json, ''),
			       a.wb_session_id, s.runtime_state, s.locked
			FROM attempts a
			JOIN agent_sessions s ON s.wb_session_id = a.wb_session_id
			WHERE a.task_id = ? AND a.attempt_no < ?
			  AND a.wb_session_id IS NOT NULL AND TRIM(a.wb_session_id) != ''
			  AND a.trigger_kind != 'rollover_seal'
			ORDER BY a.attempt_no DESC
		`, taskID, latestAttNo)
		if pErr != nil {
			return nil, pErr
		}
		type prevCand struct {
			attID, trig, state, payload, sessID, runtimeState string
			attNo, locked                                     int
		}
		var cands []prevCand
		for pRows.Next() {
			var c prevCand
			if err := pRows.Scan(&c.attID, &c.attNo, &c.trig, &c.state, &c.payload, &c.sessID, &c.runtimeState, &c.locked); err != nil {
				pRows.Close()
				return nil, err
			}
			cands = append(cands, c)
		}
		if err := pRows.Err(); err != nil {
			pRows.Close()
			return nil, err
		}
		pRows.Close()

		var prevAttID, prevState, prevSessID string
		var prevAttNo int
		foundPrev := false
		for _, c := range cands {
			if c.trig == string(protocol.TriggerRolloverRenew) {
				committed, _ := inspectRolloverRenewCommitmentTx(ctx, tx, taskID, c.state, c.locked, c.runtimeState, c.payload)
				if !committed {
					continue
				}
			}
			prevAttID = c.attID
			prevAttNo = c.attNo
			prevState = c.state
			prevSessID = strings.TrimSpace(c.sessID)
			foundPrev = true
			break
		}
		if !foundPrev || prevSessID == "" || prevAttNo <= deltaFloorAttNo || prevAttNo <= lastFoldedAttNo || prevState == string(protocol.AttemptNeedsVerification) {
			return nil, nil
		}
		var boundaryAfterPrev int
		_ = tx.QueryRowContext(ctx, `
			SELECT COUNT(*)
			FROM events e
			WHERE e.task_id = ? AND e.kind IN ('hebi8.folded', 'task.project_bound')
			  AND e.seq > COALESCE((SELECT MAX(seq) FROM events WHERE task_id = ? AND attempt_id = ?), 0)
		`, taskID, taskID, prevAttID).Scan(&boundaryAfterPrev)
		if boundaryAfterPrev > 0 {
			return nil, nil
		}
		sessID = prevSessID
	} else if sessID == "" || runtimeState == "" || locked != 0 || runtimeState == string(protocol.SessionDead) {
		// Session was rolled over, locked, or closed (e.g. Hebi8 manual fold / needs_verification);
		// never fall back to task-wide history even if a later manual_import attempt has no wb_session_id.
		return nil, nil
	}

	type rawUsageRow struct {
		attID       string
		trigKind    string
		attState    string
		trigPayload string
		sessRuntime string
		sessLocked  int
		payloadRaw  string
		createdAt   int64
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT COALESCE(e.attempt_id, ''), a.trigger_kind, a.state, COALESCE(a.trigger_payload_json, ''),
		       s.runtime_state, s.locked, e.payload_json, e.created_at
		FROM events e
		JOIN attempts a ON a.attempt_id = e.attempt_id
		JOIN agent_sessions s ON s.wb_session_id = a.wb_session_id
		WHERE e.task_id = ? AND e.kind = ? AND a.wb_session_id = ?
		  AND a.trigger_kind != 'rollover_seal'
		  AND a.state != 'expired'
		  AND COALESCE(json_extract(e.payload_json, '$.late_arrival'), 0) = 0
		ORDER BY e.seq DESC
		LIMIT 20
	`, taskID, string(protocol.EventACPUsage), sessID)
	if err != nil {
		return nil, err
	}
	var usageRows []rawUsageRow
	for rows.Next() {
		var r rawUsageRow
		if err := rows.Scan(&r.attID, &r.trigKind, &r.attState, &r.trigPayload, &r.sessRuntime, &r.sessLocked, &r.payloadRaw, &r.createdAt); err != nil {
			rows.Close()
			return nil, err
		}
		usageRows = append(usageRows, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	for _, r := range usageRows {
		var doc struct {
			Used int64 `json:"used"`
			Size int64 `json:"size"`
		}
		if json.Unmarshal([]byte(r.payloadRaw), &doc) != nil || doc.Size <= 0 {
			continue
		}
		updatedAt := r.createdAt
		if r.trigKind == string(protocol.TriggerRolloverRenew) {
			committed, doneAt := inspectRolloverRenewCommitmentTx(ctx, tx, taskID, r.attState, r.sessLocked, r.sessRuntime, r.trigPayload)
			if !committed {
				continue
			}
			if doneAt > updatedAt {
				updatedAt = doneAt
			}
		}
		return &protocol.ContextUsage{
			Used:      doc.Used,
			Size:      doc.Size,
			AttemptID: r.attID,
			UpdatedAt: updatedAt,
		}, nil
	}
	return nil, nil
}

func stripChildReceiptRefsForDisplay(raw string) string {
	if raw == "" {
		return ""
	}
	lines := strings.Split(raw, "\n")
	kept := make([]string, 0, len(lines))
	inBarrier := false
	for _, line := range lines {
		if strings.HasPrefix(line, "- [子会话回执]") || strings.HasPrefix(line, "- [并行子会话批次回执") {
			inBarrier = strings.HasPrefix(line, "- [并行子会话批次回执")
			continue
		}
		if inBarrier && strings.HasPrefix(line, "  · ") {
			continue
		}
		inBarrier = false
		kept = append(kept, line)
	}
	joined := strings.TrimSpace(strings.Join(kept, "\n"))
	if joined == "" {
		return raw
	}
	return joined
}

func extractBoundedPromptText(triggerPayloadJSON string) string {
	return extractBoundedPromptTextForTrigger("", triggerPayloadJSON)
}

func extractBoundedPromptTextForTrigger(trigger protocol.TriggerKind, triggerPayloadJSON string) string {
	if strings.TrimSpace(triggerPayloadJSON) == "" {
		return ""
	}
	var tp map[string]any
	if err := json.Unmarshal([]byte(triggerPayloadJSON), &tp); err != nil {
		return ""
	}
	prompt, _ := tp["prompt"].(string)
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		prompt, _ = tp["goal"].(string)
		prompt = strings.TrimSpace(prompt)
	}
	if trigger != protocol.TriggerChildResult && prompt != "" {
		_, hasCR := tp["childResults"]
		_, hasSingleCR := tp["childResult"]
		if hasCR || hasSingleCR {
			prompt = stripChildReceiptRefsForDisplay(prompt)
		}
	}
	return truncatePromptText(prompt)
}

func extractReferencedTasks(triggerPayloadJSON string) []protocol.ReferencedTaskMeta {
	if strings.TrimSpace(triggerPayloadJSON) == "" {
		return nil
	}
	var doc struct {
		RefTasks []protocol.ReferencedTaskMeta `json:"refTasks"`
	}
	if err := json.Unmarshal([]byte(triggerPayloadJSON), &doc); err != nil || len(doc.RefTasks) == 0 {
		return nil
	}
	return doc.RefTasks
}

func extractChildResultMeta(triggerPayloadJSON string) *protocol.ChildResultMeta {
	if strings.TrimSpace(triggerPayloadJSON) == "" {
		return nil
	}
	var doc struct {
		ChildResult *protocol.ChildResultMeta `json:"childResult"`
	}
	if err := json.Unmarshal([]byte(triggerPayloadJSON), &doc); err != nil || doc.ChildResult == nil || doc.ChildResult.ChildTaskID == "" {
		return nil
	}
	return doc.ChildResult
}

func extractChildResultsMeta(triggerPayloadJSON string) []protocol.ChildResultMeta {
	if strings.TrimSpace(triggerPayloadJSON) == "" {
		return nil
	}
	var doc struct {
		ChildResults []protocol.ChildResultMeta `json:"childResults"`
	}
	if err := json.Unmarshal([]byte(triggerPayloadJSON), &doc); err != nil || len(doc.ChildResults) == 0 {
		return nil
	}
	return doc.ChildResults
}

func extractDelegatedOrigin(triggerPayloadJSON string) (string, string) {
	if strings.TrimSpace(triggerPayloadJSON) == "" {
		return "", ""
	}
	var doc struct {
		DelegatedFromTaskID string `json:"delegatedFromTaskId"`
		DelegatedRelation   string `json:"delegatedRelation"`
	}
	if err := json.Unmarshal([]byte(triggerPayloadJSON), &doc); err != nil {
		return "", ""
	}
	return strings.TrimSpace(doc.DelegatedFromTaskID), strings.TrimSpace(doc.DelegatedRelation)
}

func parseBusWakePromptPrefix(prompt string) (reason string, matched bool) {
	p := strings.TrimSpace(prompt)
	for _, hdr := range []string{"[Bus Wakeup", "[Bus Spawn"} {
		if !strings.HasPrefix(p, hdr) {
			continue
		}
		rest := p[len(hdr):]
		end := strings.IndexByte(rest, ']')
		if end < 0 {
			return "", true
		}
		inner := strings.TrimSpace(rest[:end])
		inner = strings.TrimPrefix(inner, "·")
		inner = strings.TrimPrefix(inner, ":")
		inner = strings.TrimPrefix(inner, "-")
		return strings.TrimSpace(inner), true
	}
	return "", false
}

func extractBusWakeMeta(tp map[string]any, promptText string) (reason, ticketID string, hasBusPrefix bool) {
	reason = strings.TrimSpace(stringField(tp, "busWakeReason"))
	ticketID = strings.TrimSpace(stringField(tp, "busWakeTicketId"))
	actorID := strings.TrimSpace(stringField(tp, "initiatorActorId"))
	if reason == "" {
		if rest, ok := strings.CutPrefix(actorID, "bus:spawn:"); ok {
			reason = strings.TrimSpace(rest)
		} else if rest, ok := strings.CutPrefix(actorID, "bus:"); ok {
			reason = strings.TrimSpace(rest)
		}
	}
	checkPrompt := strings.TrimSpace(promptText)
	if checkPrompt == "" {
		checkPrompt = strings.TrimSpace(stringField(tp, "prompt"))
		if checkPrompt == "" {
			checkPrompt = strings.TrimSpace(stringField(tp, "goal"))
		}
	}
	promptReason, prefix := parseBusWakePromptPrefix(checkPrompt)
	hasBusPrefix = prefix
	if reason == "" && promptReason != "" {
		reason = promptReason
	}
	return reason, ticketID, hasBusPrefix
}

func projectAttemptInitiator(a *protocol.AttemptView, triggerPayloadJSON string) {
	var tp map[string]any
	if strings.TrimSpace(triggerPayloadJSON) != "" {
		_ = json.Unmarshal([]byte(triggerPayloadJSON), &tp)
	}
	if boolField(tp, "voiceMode") {
		a.VoiceMode = true
	}
	reason, ticketID, hasBusPrefix := extractBusWakeMeta(tp, a.PromptText)
	a.BusWakeReason = reason
	a.BusWakeTicketID = ticketID

	initActorKind := protocol.ActorKind(strings.TrimSpace(stringField(tp, "initiatorActorKind")))
	initActorID := strings.TrimSpace(stringField(tp, "initiatorActorId"))
	initSource := strings.TrimSpace(stringField(tp, "initiatorSource"))

	switch {
	case a.TriggerKind == protocol.TriggerChildResult ||
		a.TriggerKind.IsInternalRollover() ||
		reason != "" ||
		ticketID != "" ||
		hasBusPrefix ||
		initSource == string(protocol.PendingSourceSystem):
		a.InitiatorActorKind = protocol.ActorSystem
	case a.DelegatedFromTaskID != "" || initSource == string(protocol.PendingSourceAgent):
		a.InitiatorActorKind = protocol.ActorAgent
	case initSource == string(protocol.PendingSourcePA):
		a.InitiatorActorKind = protocol.ActorPA
	case isNonHumanActorIDPrefix(initActorID):
		lowerActorID := strings.ToLower(initActorID)
		switch {
		case strings.HasPrefix(lowerActorID, "agent:"):
			a.InitiatorActorKind = protocol.ActorAgent
		case strings.HasPrefix(lowerActorID, "pa:"):
			a.InitiatorActorKind = protocol.ActorPA
		default:
			a.InitiatorActorKind = protocol.ActorSystem
		}
	case initActorKind.IsValid():
		a.InitiatorActorKind = initActorKind
	case a.TriggerKind == protocol.TriggerAnnotationBatch:
		a.InitiatorActorKind = protocol.ActorHuman
	case a.TriggerKind == protocol.TriggerFollowup ||
		a.TriggerKind == protocol.TriggerRetry ||
		a.TriggerKind == protocol.TriggerInitial ||
		a.TriggerKind == protocol.TriggerWorkspaceImport ||
		a.TriggerKind == protocol.TriggerDeploy:
		a.InitiatorActorKind = protocol.ActorHuman
	}
}

// ExtractInitiatorActorID extracts the initiatorActorId field from an attempt's trigger_payload_json.
func ExtractInitiatorActorID(triggerPayloadJSON string) string {
	if strings.TrimSpace(triggerPayloadJSON) == "" {
		return ""
	}
	var tp map[string]any
	if json.Unmarshal([]byte(triggerPayloadJSON), &tp) != nil {
		return ""
	}
	return strings.TrimSpace(stringField(tp, "initiatorActorId"))
}

func hasReviewGateTriggerPayload(triggerPayloadJSON string) bool {
	if strings.TrimSpace(triggerPayloadJSON) == "" {
		return false
	}
	var tp map[string]any
	if json.Unmarshal([]byte(triggerPayloadJSON), &tp) != nil {
		return false
	}
	return strings.TrimSpace(stringField(tp, "reviewGateWorkerTaskId")) != "" ||
		strings.TrimSpace(stringField(tp, "reviewGateReviewerTaskId")) != ""
}

func hasBusWakePromptMarker(text string) bool {
	return strings.Contains(text, "[Bus Wakeup") || strings.Contains(text, "[Bus Spawn")
}

// ResolveTurnPresenceMode deterministically classifies an attempt's turn presence mode:
// "human_present" | "subscribed_wakeup" | "unattended" | "hebi8_human" | "hebi8_patrol".
// Internal rollover and manual import attempts return "".
func ResolveTurnPresenceMode(
	view protocol.AttemptView,
	triggerPayloadJSON string,
	parentTaskID string,
	humanSubscribed bool,
	promptOverride string,
) string {
	if view.TriggerKind.IsInternalRollover() || view.TriggerKind == protocol.TriggerManualImport {
		return ""
	}
	if view.InitiatorActorKind == "" {
		ProjectAttemptInitiatorForView(&view, triggerPayloadJSON, parentTaskID, "", "", "")
	}
	isChildInitial := strings.TrimSpace(parentTaskID) != "" && (view.AttemptNo <= 1 || view.TriggerKind == protocol.TriggerInitial)
	isHumanTurn := view.TriggerKind != protocol.TriggerChildResult &&
		strings.TrimSpace(view.BusWakeReason) == "" &&
		strings.TrimSpace(view.BusWakeTicketID) == "" &&
		!isChildInitial &&
		view.InitiatorActorKind == protocol.ActorHuman

	if view.ProjectID == protocol.PAProjectID && strings.TrimSpace(parentTaskID) == "" {
		if isHumanTurn {
			return protocol.TurnPresenceHebi8Human
		}
		return protocol.TurnPresenceHebi8Patrol
	}
	if isHumanTurn {
		return protocol.TurnPresenceHumanPresent
	}
	if humanSubscribed &&
		!isChildInitial &&
		!strings.HasPrefix(ExtractInitiatorActorID(triggerPayloadJSON), "review_gate:") &&
		!hasReviewGateTriggerPayload(triggerPayloadJSON) &&
		strings.TrimSpace(view.DelegatedFromTaskID) == "" {
		isBackgroundWakeup := view.TriggerKind == protocol.TriggerChildResult ||
			strings.TrimSpace(view.BusWakeReason) != "" ||
			strings.TrimSpace(view.BusWakeTicketID) != "" ||
			hasBusWakePromptMarker(promptOverride) ||
			hasBusWakePromptMarker(view.PromptText) ||
			hasBusWakePromptMarker(extractFullPromptText(triggerPayloadJSON))
		if isBackgroundWakeup {
			return protocol.TurnPresenceSubscribedWakeup
		}
	}
	return protocol.TurnPresenceUnattended
}

func refineAttemptInitiatorFromTask(
	a *protocol.AttemptView,
	parentTaskID, delegatedByAttemptID string,
	createdBy protocol.TaskCreatedBy,
	goal string,
) {
	if a.TriggerKind == protocol.TriggerInitial || (a.AttemptNo == 1 && a.TriggerKind != protocol.TriggerManualImport) {
		promptToCheck := strings.TrimSpace(a.PromptText)
		if promptToCheck == "" {
			promptToCheck = strings.TrimSpace(goal)
		}
		if promptReason, matched := parseBusWakePromptPrefix(promptToCheck); matched {
			if a.BusWakeReason == "" && promptReason != "" {
				a.BusWakeReason = promptReason
			}
			a.InitiatorActorKind = protocol.ActorSystem
		} else if a.InitiatorActorKind == protocol.ActorSystem || a.BusWakeReason != "" || a.BusWakeTicketID != "" {
			a.InitiatorActorKind = protocol.ActorSystem
		} else if strings.TrimSpace(parentTaskID) != "" || strings.TrimSpace(delegatedByAttemptID) != "" {
			if createdBy == protocol.TaskCreatedByPA || a.InitiatorActorKind == protocol.ActorPA {
				a.InitiatorActorKind = protocol.ActorPA
			} else {
				a.InitiatorActorKind = protocol.ActorAgent
			}
		} else {
			switch {
			case createdBy == protocol.TaskCreatedByPA:
				a.InitiatorActorKind = protocol.ActorPA
			case strings.EqualFold(string(createdBy), "agent"):
				a.InitiatorActorKind = protocol.ActorAgent
			case createdBy != "" &&
				createdBy != protocol.TaskCreatedByHuman &&
				createdBy != protocol.TaskCreatedByCLI &&
				createdBy != protocol.TaskCreatedByTemplate &&
				createdBy != protocol.TaskCreatedByAnnotation:
				a.InitiatorActorKind = protocol.ActorSystem
			case a.InitiatorActorKind == "":
				a.InitiatorActorKind = protocol.ActorHuman
			}
		}
	}
	// Read-only fallback for legacy rows created before turn_presence_mode was persisted.
	// Intentionally passes humanSubscribed=false so toggling the subscription bell never mutates historical turns.
	if strings.TrimSpace(a.TurnPresenceMode) == "" {
		a.TurnPresenceMode = ResolveTurnPresenceMode(*a, "", parentTaskID, false, "")
	}
}

// ProjectAttemptInitiatorForView derives deterministic wakeup and initiator metadata
// for an AttemptView from its trigger payload and owning task origin.
func ProjectAttemptInitiatorForView(
	a *protocol.AttemptView,
	triggerPayloadJSON string,
	parentTaskID, delegatedByAttemptID string,
	createdBy protocol.TaskCreatedBy,
	goal string,
) {
	projectAttemptInitiator(a, triggerPayloadJSON)
	refineAttemptInitiatorFromTask(a, parentTaskID, delegatedByAttemptID, createdBy, goal)
}

// ListRecentTasksOptions configures server-side filtering, sorting, and archived metadata counts for GET /api/tasks.
type ListRecentTasksOptions struct {
	Limit          int
	Query          string
	ExcludeProject string
	ProjectID      string
	MachineID      string
	ArchivedFilter string // "active" | "only" | "all"
	Sort           string // "archived_at" | "updated_at" | "title"
	TopLevelOnly   bool
}

// ListRecentTasksResult returns filtered/sorted tasks and (for archived=only) full untruncated top-level counts.
type ListRecentTasksResult struct {
	Tasks         []protocol.TaskSummary
	ProjectCounts map[string]int
	MachineCounts map[string]int
	TotalCount    int
}

// ListRecentTasks returns recent non-archived tasks across all projects ordered by recency.
func (s *Store) ListRecentTasks(ctx context.Context, limit int) ([]protocol.TaskSummary, error) {
	return s.ListRecentTasksFiltered(ctx, limit, "", "", "", "active")
}

// ListRecentTasksFiltered returns recent tasks filtered by optional search keyword
// (matching title, goal, project_id, or project display_name), optional excluded project ID,
// optional included projectId, and archivedFilter ("active" | "only" | "all", default "active").
func (s *Store) ListRecentTasksFiltered(ctx context.Context, limit int, query, excludeProject, projectID, archivedFilter string) ([]protocol.TaskSummary, error) {
	res, err := s.ListRecentTasksWithMeta(ctx, ListRecentTasksOptions{
		Limit:          limit,
		Query:          query,
		ExcludeProject: excludeProject,
		ProjectID:      projectID,
		ArchivedFilter: archivedFilter,
	})
	return res.Tasks, err
}

// An archived task usually has no active attempt. The last execution can also move machines.
const latestAttemptMachineSQL = `(SELECT last.machine_id FROM attempts last
	WHERE last.task_id = t.task_id ORDER BY last.attempt_no DESC LIMIT 1)`

// ListRecentTasksWithMeta filters and sorts tasks in SQL before LIMIT, and when archivedFilter=="only"
// computes untruncated top-level archived counts by project and machine inside the same read transaction.
func (s *Store) ListRecentTasksWithMeta(ctx context.Context, opts ListRecentTasksOptions) (ListRecentTasksResult, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = 80
	}
	if limit > 200 {
		limit = 200
	}
	q := strings.ToLower(strings.TrimSpace(opts.Query))
	excludeProject := strings.TrimSpace(opts.ExcludeProject)
	projectID := strings.TrimSpace(opts.ProjectID)
	archivedFilter := strings.TrimSpace(opts.ArchivedFilter)
	sortKey := strings.ToLower(strings.TrimSpace(opts.Sort))
	isArchivedOnly := strings.EqualFold(archivedFilter, "only")

	res := ListRecentTasksResult{
		Tasks: []protocol.TaskSummary{},
	}
	if isArchivedOnly {
		res.ProjectCounts = map[string]int{}
		res.MachineCounts = map[string]int{}
	}

	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var sb strings.Builder
		sb.WriteString(taskSummarySelectSQL)
		sb.WriteString(` LEFT JOIN projects p ON p.project_id = t.project_id`)
		sb.WriteString(` WHERE ` + archivedFilterSQL(archivedFilter))
		args := []any{}
		if opts.TopLevelOnly {
			sb.WriteString(` AND (t.parent_task_id IS NULL OR t.parent_task_id = '')`)
		}
		if projectID != "" {
			sb.WriteString(` AND t.project_id = ?`)
			args = append(args, projectID)
		}
		if machineID := strings.TrimSpace(opts.MachineID); machineID != "" {
			sb.WriteString(` AND ` + latestAttemptMachineSQL + ` = ?`)
			args = append(args, machineID)
		}
		if excludeProject != "" {
			sb.WriteString(` AND t.project_id != ?`)
			args = append(args, excludeProject)
		}
		if q != "" {
			escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q)
			like := "%" + escaped + "%"
			sb.WriteString(` AND (LOWER(t.title) LIKE ? ESCAPE '\' OR LOWER(t.goal) LIKE ? ESCAPE '\' OR LOWER(t.project_id) LIKE ? ESCAPE '\' OR LOWER(COALESCE(p.display_name, '')) LIKE ? ESCAPE '\')`)
			args = append(args, like, like, like, like)
		}
		switch sortKey {
		case "title":
			sb.WriteString(` ORDER BY LOWER(COALESCE(NULLIF(TRIM(t.title), ''), NULLIF(TRIM(t.goal), ''), t.task_id)) ASC, t.updated_at DESC LIMIT ?`)
		case "updated_at":
			sb.WriteString(` ORDER BY t.updated_at DESC LIMIT ?`)
		case "archived_at":
			sb.WriteString(` ORDER BY COALESCE(t.archived_at, t.updated_at) DESC, t.updated_at DESC LIMIT ?`)
		default:
			if isArchivedOnly {
				sb.WriteString(` ORDER BY COALESCE(t.archived_at, t.updated_at) DESC, t.updated_at DESC LIMIT ?`)
			} else {
				sb.WriteString(` ORDER BY t.updated_at DESC LIMIT ?`)
			}
		}
		args = append(args, limit)

		rows, err := tx.QueryContext(ctx, sb.String(), args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			ts, err := scanTaskSummary(rows)
			if err != nil {
				return err
			}
			res.Tasks = append(res.Tasks, ts)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		if isArchivedOnly {
			var csb strings.Builder
			csb.WriteString(`SELECT t.project_id, ` + latestAttemptMachineSQL + ` AS last_machine_id, COUNT(*)
				FROM tasks t WHERE t.archived_at IS NOT NULL AND (t.parent_task_id IS NULL OR t.parent_task_id = '')`)
			cArgs := []any{}
			if excludeProject != "" {
				csb.WriteString(` AND t.project_id != ?`)
				cArgs = append(cArgs, excludeProject)
			}
			csb.WriteString(` GROUP BY t.project_id, last_machine_id`)
			cRows, err := tx.QueryContext(ctx, csb.String(), cArgs...)
			if err != nil {
				return err
			}
			defer cRows.Close()
			for cRows.Next() {
				var pid string
				var machine sql.NullString
				var cnt int
				if err := cRows.Scan(&pid, &machine, &cnt); err != nil {
					return err
				}
				res.ProjectCounts[pid] += cnt
				if machine.Valid {
					res.MachineCounts[machine.String] += cnt
				}
				res.TotalCount += cnt
			}
			if err := cRows.Err(); err != nil {
				return err
			}
		}
		return nil
	})
	return res, err
}

func truncatePromptText(prompt string) string {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return ""
	}
	const maxRunes = 2000
	runes := []rune(prompt)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes]) + "…"
	}
	return prompt
}

func scanAttemptView(scanner interface{ Scan(...any) error }) (protocol.AttemptView, error) {
	var a protocol.AttemptView
	var adapter, trigger, triggerPayloadJSON, state string
	var partID, locationID, isolation, folderChangesJSON, tokenUsageJSON, desiredCfgJSON sql.NullString
	var worktree, baseSHA, outDlv, compSrc, errCode, errDetail, execDisp, lateTerm, resetReason, turnPresenceMode sql.NullString
	var finishedAt sql.NullInt64
	if err := scanner.Scan(
		&a.AttemptID, &a.TaskID, &a.ProjectID, &a.AttemptNo, &a.MachineID, &adapter,
		&partID, &locationID, &isolation, &folderChangesJSON, &tokenUsageJSON,
		&trigger, &triggerPayloadJSON, &desiredCfgJSON, &worktree, &baseSHA, &outDlv,
		&state, &compSrc, &errCode, &errDetail,
		&execDisp, &lateTerm, &a.LateCompletedAt, &resetReason,
		&turnPresenceMode,
		&a.DispatchedAt, &a.RunnerReceivedAt, &a.LastRenewedAt, &a.PendingOutboxAt, &a.ReconciledAt,
		&a.StartedAt, &finishedAt,
	); err != nil {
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
	if tokenUsageJSON.String != "" {
		var usage *protocol.TokenUsage
		if json.Unmarshal([]byte(tokenUsageJSON.String), &usage) == nil {
			a.TokenUsage = usage
		}
	}
	a.TriggerKind = protocol.TriggerKind(trigger)
	a.PromptText = extractBoundedPromptTextForTrigger(a.TriggerKind, triggerPayloadJSON)
	a.Attachments = extractPromptAttachments(triggerPayloadJSON)
	if desiredCfgJSON.Valid && strings.TrimSpace(desiredCfgJSON.String) != "" {
		var cfg map[string]string
		if json.Unmarshal([]byte(desiredCfgJSON.String), &cfg) == nil {
			a.MCPs = protocol.NormalizeMCPNamesCSV(cfg["mcps"])
		}
	}
	a.RefTasks = extractReferencedTasks(triggerPayloadJSON)
	a.ChildResult = extractChildResultMeta(triggerPayloadJSON)
	a.ChildResults = extractChildResultsMeta(triggerPayloadJSON)
	a.DelegatedFromTaskID, a.DelegatedRelation = extractDelegatedOrigin(triggerPayloadJSON)
	projectAttemptInitiator(&a, triggerPayloadJSON)
	a.State = protocol.AttemptState(state)
	if worktree.Valid {
		a.WorktreePath = worktree.String
	}
	if baseSHA.Valid {
		a.BaseSHA = baseSHA.String
	}
	if outDlv.Valid {
		a.OutputDeliveryID = outDlv.String
	}
	if compSrc.Valid {
		cs := protocol.CompletionSource(compSrc.String)
		a.CompletionSource = &cs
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
	if resetReason.Valid && protocol.SessionResetReason(resetReason.String).IsValid() {
		a.SessionResetReason = protocol.SessionResetReason(resetReason.String)
	}
	if turnPresenceMode.Valid && strings.TrimSpace(turnPresenceMode.String) != "" {
		a.TurnPresenceMode = strings.TrimSpace(turnPresenceMode.String)
	}
	if finishedAt.Valid {
		v := finishedAt.Int64
		a.FinishedAt = &v
	}
	return a, nil
}

func scanDeliveryView(scanner interface{ Scan(...any) error }) (protocol.DeliveryView, error) {
	var d protocol.DeliveryView
	var kind, manifestJSON, ryugiState string
	var frozenDir sql.NullString
	var lateArrival, pinned int
	if err := scanner.Scan(
		&d.DeliveryID, &d.ProjectID, &d.TaskID, &d.AttemptID, &d.SourceMachineID,
		&d.RepoIdentity, &d.BaseSHA, &d.HeadSHA, &d.GitRef, &kind, &d.Summary,
		&manifestJSON, &frozenDir, &ryugiState,
		&lateArrival, &pinned, &d.CreatedAt, &d.OpenAnnotations,
	); err != nil {
		return d, err
	}
	d.Kind = protocol.DeliveryKind(kind)
	d.RyugiSyncState = protocol.RyugiSyncState(ryugiState)
	d.LateArrival = lateArrival != 0
	d.Pinned = pinned != 0
	if frozenDir.Valid {
		d.FrozenSnapshotDir = frozenDir.String
	}
	_ = json.Unmarshal([]byte(manifestJSON), &d.Manifest)
	return d, nil
}

func scanRyugiBinding(scanner interface{ Scan(...any) error }) (protocol.RyugiBindingView, error) {
	var b protocol.RyugiBindingView
	var lastThread, lastChanges sql.NullString
	var active int
	if err := scanner.Scan(
		&b.BindingID, &b.DeliveryID, &b.ProjectID, &b.TaskID, &b.FrozenProjectDir,
		&b.ArtifactLocator, &b.DerivedArtifactID, &b.OpenURL,
		&lastThread, &lastChanges, &active, &b.CreatedAt, &b.UpdatedAt,
	); err != nil {
		return b, err
	}
	if lastThread.Valid {
		b.LastThreadReceipt = lastThread.String
	}
	if lastChanges.Valid {
		b.LastChangesReceipt = lastChanges.String
	}
	b.Active = active != 0
	return b, nil
}

func scanAnnotationView(scanner interface{ Scan(...any) error }) (protocol.AnnotationView, error) {
	var an protocol.AnnotationView
	var source, anchorJSON, status string
	var extKey, trigAtt, resDlv, resNote sql.NullString
	var resolvedAt sql.NullInt64
	if err := scanner.Scan(
		&an.AnnotationID, &an.ProjectID, &an.TaskID, &an.DeliveryID,
		&source, &extKey, &anchorJSON, &an.Body, &status,
		&trigAtt, &resDlv, &resNote, &an.CreatedAt, &resolvedAt,
	); err != nil {
		return an, err
	}
	an.Source = protocol.AnnotationSource(source)
	an.Status = protocol.AnnotationStatus(status)
	if extKey.Valid {
		an.ExternalKey = extKey.String
	}
	if trigAtt.Valid {
		an.TriggeredAttemptID = trigAtt.String
	}
	if resDlv.Valid {
		an.ResolutionDeliveryID = resDlv.String
	}
	if resNote.Valid {
		an.ResolutionNote = resNote.String
	}
	if resolvedAt.Valid {
		v := resolvedAt.Int64
		an.ResolvedAt = &v
	}
	_ = json.Unmarshal([]byte(anchorJSON), &an.Anchor)
	return an, nil
}

func scanEventRecord(scanner interface{ Scan(...any) error }) (protocol.EventRecord, error) {
	var ev protocol.EventRecord
	var projectID, taskID, attemptID sql.NullString
	var actorKind, kind, vis, payloadJSON string
	if err := scanner.Scan(
		&ev.Seq, &ev.EventID, &ev.StreamID, &projectID, &taskID, &attemptID,
		&actorKind, &ev.ActorID, &kind, &vis, &payloadJSON, &ev.CreatedAt,
	); err != nil {
		return ev, err
	}
	ev.ActorKind = protocol.ActorKind(actorKind)
	ev.Kind = protocol.EventKind(kind)
	ev.Visibility = protocol.EventVisibility(vis)
	if projectID.Valid {
		ev.ProjectID = projectID.String
	}
	if taskID.Valid {
		ev.TaskID = taskID.String
	}
	if attemptID.Valid {
		ev.AttemptID = attemptID.String
	}
	ev.Payload = map[string]any{}
	_ = json.Unmarshal([]byte(payloadJSON), &ev.Payload)
	return ev, nil
}

func accumulateTokenUsage(dst, src *protocol.TokenUsage) *protocol.TokenUsage {
	if src == nil {
		return dst
	}
	if dst == nil {
		cp := *src
		return &cp
	}
	dst.Input += src.Input
	dst.Output += src.Output
	dst.CachedRead += src.CachedRead
	dst.CachedWrite += src.CachedWrite
	dst.Thought += src.Thought
	return dst
}

func summarizeTaskTreeTokenUsageTx(ctx context.Context, tx *sql.Tx, taskID string) (*protocol.TaskTokenUsageSummary, error) {
	var childCount int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE parent_task_id = ?`, taskID).Scan(&childCount); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT task_id, COALESCE(token_usage_json, ''), COALESCE(session_reset_reason, ''),
		       CASE WHEN prompt_dispatched = 1
		              OR state IN ('succeeded', 'running', 'swarm_monitoring', 'waiting_approval')
		              OR COALESCE(execution_disposition, '') IN ('possibly_executed', 'late_terminal', 'late_completed')
		            THEN 1 ELSE 0 END
		FROM attempts
		WHERE (task_id = ? OR task_id IN (SELECT task_id FROM tasks WHERE parent_task_id = ?))
		  AND ((token_usage_json IS NOT NULL AND token_usage_json != '') OR session_reset_reason IN ('resume_fallback', 'worktree_switched'))
	`, taskID, taskID)
	if err != nil {
		return nil, err
	}
	var selfUsage, childUsage *protocol.TokenUsage
	coldResets := 0
	for rows.Next() {
		var tid, rawU, resetR string
		var executed int
		if err := rows.Scan(&tid, &rawU, &resetR, &executed); err != nil {
			rows.Close()
			return nil, err
		}
		if rawU != "" {
			var parsed *protocol.TokenUsage
			if json.Unmarshal([]byte(rawU), &parsed) == nil && parsed != nil {
				if tid == taskID {
					selfUsage = accumulateTokenUsage(selfUsage, parsed)
				} else {
					childUsage = accumulateTokenUsage(childUsage, parsed)
				}
			}
		}
		if executed == 1 && (resetR == string(protocol.SessionResetResumeFallback) || resetR == string(protocol.SessionResetWorktreeSwitched)) {
			coldResets++
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	if selfUsage == nil && childUsage == nil && coldResets == 0 {
		return nil, nil
	}
	var totalUsage *protocol.TokenUsage
	totalUsage = accumulateTokenUsage(totalUsage, selfUsage)
	totalUsage = accumulateTokenUsage(totalUsage, childUsage)
	return &protocol.TaskTokenUsageSummary{
		Self:           selfUsage,
		Children:       childUsage,
		Total:          totalUsage,
		ChildCount:     childCount,
		ColdResetCount: coldResets,
	}, nil
}
