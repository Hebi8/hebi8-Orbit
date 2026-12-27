package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"strings"
)

// --- Read-Only Live Authoritative Working Set Projection ---

// WorkingSetChildItem summarizes a child task for Section 4 (Live Working Set).
type WorkingSetChildItem struct {
	TaskID           string
	Title            string
	Role             string
	State            protocol.TaskState
	LatestDeliveryID string
}

// WorkingSetReviewGate summarizes an active/recent review gate.
type WorkingSetReviewGate struct {
	WorkerTaskID   string
	ReviewerTaskID string
	State          string
	CurrentRound   int
	MaxRounds      int
}

// WorkingSetWakeupEdge summarizes a DAG dependency / delegation edge.
type WorkingSetWakeupEdge struct {
	EdgeID     string
	FromTaskID string
	ToTaskID   string
	Kind       string
	State      string
}

// WorkingSetWakeGate summarizes an armed or triggered multi-condition wake gate.
type WorkingSetWakeGate struct {
	GateID         string
	Title          string
	State          string
	RequiredCount  int
	SatisfiedCount int
}

// WorkingSetApproval summarizes a pending approval.
type WorkingSetApproval struct {
	ApprovalID string
	TaskID     string
	ActionName string
	State      protocol.ApprovalState
}

// WorkingSetWorktree captures verified SQLite location/worktree/delivery state.
type WorkingSetWorktree struct {
	WorktreePath string
	Branch       string
	HeadSHA      string
	Dirty        bool
	Ahead        int
	Behind       int
	DirtyFiles   []string
	CheckedAt    int64
}

// WorkingSetOutcome summarizes a recent verified delivery or assistant conclusion.
type WorkingSetOutcome struct {
	AttemptID    string
	AttemptNo    int
	Adapter      protocol.Adapter
	State        protocol.AttemptState
	DeliveryID   string
	HeadSHA      string
	FilesChanged int
	Insertions   int
	Deletions    int
	Summary      string
	ReplyExcerpt string
}

// WorkingSetSnapshot is a strictly read-only SQLite snapshot for assembling the Working View.
type WorkingSetSnapshot struct {
	Task                   protocol.TaskSummary
	DeltaFloorAttemptNo    int
	DeltaFloorEventSeq     int64
	Continuity             protocol.TaskContinuityView
	Children               []WorkingSetChildItem
	ReviewGates            []WorkingSetReviewGate
	WakeupEdges            []WorkingSetWakeupEdge
	WakeGates              []WorkingSetWakeGate
	PendingApprovals       []WorkingSetApproval
	Worktree               WorkingSetWorktree
	RecentOutcomes         []WorkingSetOutcome
	Hebi8UnreadCount       int
	Hebi8OpenInboxCount    int
	Hebi8ActiveProjectList []string
	Hebi8RecentTasks       []protocol.TaskSummary
}

// LoadWorkingSetSnapshot builds a live authoritative Working Set strictly inside a read-only
// SQLite transaction (zero writes, zero cursor advancement!).
func (s *Store) LoadWorkingSetSnapshot(ctx context.Context, taskID string, excludeAttemptID string, minAttemptNo, maxAttemptNo int) (WorkingSetSnapshot, error) {
	var snap WorkingSetSnapshot
	excludeAttemptID = strings.TrimSpace(excludeAttemptID)

	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		task, err := loadTaskSummaryTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		snap.Task = task

		_ = tx.QueryRowContext(ctx, `SELECT COALESCE(delta_floor_attempt_no, 0), COALESCE(delta_floor_event_seq, 0) FROM tasks WHERE task_id = ?`, taskID).Scan(&snap.DeltaFloorAttemptNo, &snap.DeltaFloorEventSeq)
		if snap.DeltaFloorAttemptNo > minAttemptNo {
			minAttemptNo = snap.DeltaFloorAttemptNo
		}

		cont, err := loadTaskContinuityStateTx(ctx, tx, taskID)
		if err != nil {
			return err
		}
		snap.Continuity = cont

		// 1. Active / recent direct children (capped)
		cRows, err := tx.QueryContext(ctx, `
			SELECT task_id, title, COALESCE(delegated_role, ''), state, COALESCE(latest_delivery_id, '')
			FROM tasks
			WHERE parent_task_id = ? AND archived_at IS NULL
			ORDER BY updated_at DESC
			LIMIT 8
		`, taskID)
		if err == nil {
			for cRows.Next() {
				var it WorkingSetChildItem
				var stStr string
				if cRows.Scan(&it.TaskID, &it.Title, &it.Role, &stStr, &it.LatestDeliveryID) == nil {
					it.State = protocol.TaskState(stStr)
					snap.Children = append(snap.Children, it)
				}
			}
			cRows.Close()
		}

		// 2. Review gates involving this task
		rgRows, err := tx.QueryContext(ctx, `
			SELECT worker_task_id, reviewer_task_id, state, current_round, max_rounds
			FROM task_review_gates
			WHERE (worker_task_id = ? OR parent_task_id = ? OR reviewer_task_id = ? OR arbiter_task_id = ?)
			  AND state IN ('active', 'in_review', 'revising', 'arbitrating', 'escalated')
			ORDER BY updated_at DESC
			LIMIT 6
		`, taskID, taskID, taskID, taskID)
		if err == nil {
			for rgRows.Next() {
				var rg WorkingSetReviewGate
				if rgRows.Scan(&rg.WorkerTaskID, &rg.ReviewerTaskID, &rg.State, &rg.CurrentRound, &rg.MaxRounds) == nil {
					snap.ReviewGates = append(snap.ReviewGates, rg)
				}
			}
			rgRows.Close()
		}

		// 3. Active/fired DAG wakeup edges involving this task
		edRows, err := tx.QueryContext(ctx, `
			SELECT edge_id, from_task_id, to_task_id, kind, state
			FROM wakeup_edges
			WHERE (from_task_id = ? OR to_task_id = ?)
			  AND state IN ('active', 'fired')
			ORDER BY created_at DESC
			LIMIT 6
		`, taskID, taskID)
		if err == nil {
			for edRows.Next() {
				var ed WorkingSetWakeupEdge
				if edRows.Scan(&ed.EdgeID, &ed.FromTaskID, &ed.ToTaskID, &ed.Kind, &ed.State) == nil {
					snap.WakeupEdges = append(snap.WakeupEdges, ed)
				}
			}
			edRows.Close()
		}

		// 4. Armed/triggered wake gates targeting this task (or global for Hebi8)
		targetMB := "task:" + taskID
		wgQuery := `
			SELECT gate_id, title, state, required_facts_json, satisfied_facts_json
			FROM wake_gates
			WHERE state IN ('armed', 'triggered') AND target_mailbox = ?
			ORDER BY updated_at DESC
			LIMIT 6
		`
		wgArgs := []any{targetMB}
		if task.ProjectID == protocol.PAProjectID {
			wgQuery = `
				SELECT gate_id, title, state, required_facts_json, satisfied_facts_json
				FROM wake_gates
				WHERE state IN ('armed', 'triggered')
				ORDER BY updated_at DESC
				LIMIT 6
			`
			wgArgs = nil
		}
		wgRows, err := tx.QueryContext(ctx, wgQuery, wgArgs...)
		if err == nil {
			for wgRows.Next() {
				var wg WorkingSetWakeGate
				var reqJSON, satJSON string
				if wgRows.Scan(&wg.GateID, &wg.Title, &wg.State, &reqJSON, &satJSON) == nil {
					var reqs []string
					var sats map[string]any
					_ = json.Unmarshal([]byte(reqJSON), &reqs)
					_ = json.Unmarshal([]byte(satJSON), &sats)
					wg.RequiredCount = len(reqs)
					wg.SatisfiedCount = len(sats)
					snap.WakeGates = append(snap.WakeGates, wg)
				}
			}
			wgRows.Close()
		}

		// 5. Pending approvals
		apQuery := `
			SELECT approval_id, task_id, action_name, state
			FROM approvals
			WHERE state IN ('pending', 'approved_pending_delivery', 'rejected_pending_delivery')
			  AND task_id = ?
			ORDER BY created_at DESC
			LIMIT 6
		`
		apArgs := []any{taskID}
		if task.ProjectID == protocol.PAProjectID {
			apQuery = `
				SELECT approval_id, task_id, action_name, state
				FROM approvals
				WHERE state IN ('pending', 'approved_pending_delivery', 'rejected_pending_delivery')
				ORDER BY created_at DESC
				LIMIT 6
			`
			apArgs = nil
		}
		apRows, err := tx.QueryContext(ctx, apQuery, apArgs...)
		if err == nil {
			for apRows.Next() {
				var ap WorkingSetApproval
				var stStr string
				if apRows.Scan(&ap.ApprovalID, &ap.TaskID, &ap.ActionName, &stStr) == nil {
					ap.State = protocol.ApprovalState(stStr)
					snap.PendingApprovals = append(snap.PendingApprovals, ap)
				}
			}
			apRows.Close()
		}

		// 6. Worktree / Location runtime state / Folder changes
		var locID, wtPath, baseSHA, folderChangesJSON sql.NullString
		_ = tx.QueryRowContext(ctx, `
			SELECT location_id, worktree_path, base_sha, folder_changes_json
			FROM attempts
			WHERE task_id = ? AND trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
			  AND (? <= 0 OR attempt_no > ?)
			ORDER BY attempt_no DESC
			LIMIT 1
		`, taskID, minAttemptNo, minAttemptNo).Scan(&locID, &wtPath, &baseSHA, &folderChangesJSON)
		if wtPath.Valid {
			snap.Worktree.WorktreePath = strings.TrimSpace(wtPath.String)
		}
		if snap.Worktree.WorktreePath == "" {
			snap.Worktree.WorktreePath = lookupAnyTaskWorktreeDisplayTx(ctx, tx, taskID)
		}
		if baseSHA.Valid {
			snap.Worktree.HeadSHA = strings.TrimSpace(baseSHA.String)
		}
		// Prefer the task's latest delivery HEAD SHA for isolated worktrees before falling back
		// to the project location's shared repo runtime state.
		var latestDlvHead sql.NullString
		if snap.Task.LatestDeliveryID != "" {
			_ = tx.QueryRowContext(ctx, `
				SELECT d.head_sha
				FROM deliveries d
				JOIN attempts a ON a.attempt_id = d.attempt_id
				WHERE d.delivery_id = ? AND (? <= 0 OR a.attempt_no > ?)
			`, snap.Task.LatestDeliveryID, minAttemptNo, minAttemptNo).Scan(&latestDlvHead)
			if latestDlvHead.Valid && strings.TrimSpace(latestDlvHead.String) != "" {
				snap.Worktree.HeadSHA = strings.TrimSpace(latestDlvHead.String)
			}
		}
		if locID.Valid && strings.TrimSpace(locID.String) != "" {
			var branch, headSHA string
			var dirty, ahead, behind int
			var checkedAt int64
			if tx.QueryRowContext(ctx, `
				SELECT branch, head_sha, dirty, ahead, behind, checked_at
				FROM location_runtime_state
				WHERE location_id = ?
			`, strings.TrimSpace(locID.String)).Scan(&branch, &headSHA, &dirty, &ahead, &behind, &checkedAt) == nil {
				snap.Worktree.Branch = branch
				if snap.Worktree.HeadSHA == "" && headSHA != "" {
					snap.Worktree.HeadSHA = headSHA
				}
				if snap.Worktree.WorktreePath == "" {
					snap.Worktree.Dirty = dirty != 0
					snap.Worktree.Ahead = ahead
					snap.Worktree.Behind = behind
				}
				snap.Worktree.CheckedAt = checkedAt
			}
		}
		if folderChangesJSON.Valid && strings.TrimSpace(folderChangesJSON.String) != "" {
			var fc protocol.FolderChangesSummary
			if json.Unmarshal([]byte(folderChangesJSON.String), &fc) == nil && len(fc.Files) > 0 {
				snap.Worktree.Dirty = true
				for i, f := range fc.Files {
					if i >= 6 {
						break
					}
					snap.Worktree.DirtyFiles = append(snap.Worktree.DirtyFiles, f.Kind+":"+f.Path)
				}
			}
		}

		// 7. Recent verified outcomes (deliveries + last 3 terminal non-rollover attempts)
		oRows, err := tx.QueryContext(ctx, `
			SELECT a.attempt_id, a.attempt_no, a.adapter, a.state,
			       COALESCE(a.output_delivery_id, ''), COALESCE(d.head_sha, ''),
			       COALESCE(d.summary, ''), COALESCE(d.manifest_json, ''), COALESCE(a.error_detail, '')
			FROM attempts a
			LEFT JOIN deliveries d ON d.delivery_id = a.output_delivery_id
			WHERE a.task_id = ?
			  AND a.trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
			  AND a.state IN ('succeeded', 'needs_verification', 'failed', 'expired', 'cancelled')
			  AND (? <= 0 OR a.attempt_no > ?)
			  AND (? <= 0 OR a.attempt_no <= ?)
			ORDER BY a.attempt_no DESC
			LIMIT 4
		`, taskID, minAttemptNo, minAttemptNo, maxAttemptNo, maxAttemptNo)
		if err == nil {
			for oRows.Next() {
				var o WorkingSetOutcome
				var adpStr, stStr, manifestJSON, errDetail string
				if oRows.Scan(&o.AttemptID, &o.AttemptNo, &adpStr, &stStr, &o.DeliveryID, &o.HeadSHA, &o.Summary, &manifestJSON, &errDetail) == nil {
					if excludeAttemptID != "" && o.AttemptID == excludeAttemptID {
						continue
					}
					if maxAttemptNo > 0 && o.AttemptNo > maxAttemptNo {
						continue
					}
					o.Adapter = protocol.Adapter(adpStr)
					o.State = protocol.AttemptState(stStr)
					if manifestJSON != "" {
						var man protocol.DeliveryManifest
						if json.Unmarshal([]byte(manifestJSON), &man) == nil {
							o.FilesChanged = man.FilesChanged
							o.Insertions = man.Insertions
							o.Deletions = man.Deletions
						}
					}
					if o.Summary == "" && errDetail != "" {
						o.Summary = errDetail
					}
					snap.RecentOutcomes = append(snap.RecentOutcomes, o)
				}
			}
			oRows.Close()
		}
		// Attach bounded reply excerpts for the 2 most recent outcomes, then reverse to chronological order.
		for i := 0; i < len(snap.RecentOutcomes) && i < 2; i++ {
			snap.RecentOutcomes[i].ReplyExcerpt = loadAttemptAssistantReplyTx(ctx, tx, snap.RecentOutcomes[i].AttemptID, 600)
		}
		for i, j := 0, len(snap.RecentOutcomes)-1; i < j; i, j = i+1, j-1 {
			snap.RecentOutcomes[i], snap.RecentOutcomes[j] = snap.RecentOutcomes[j], snap.RecentOutcomes[i]
		}
		if len(snap.RecentOutcomes) > 0 && snap.Worktree.HeadSHA == "" {
			for i := len(snap.RecentOutcomes) - 1; i >= 0; i-- {
				if snap.RecentOutcomes[i].HeadSHA != "" {
					snap.Worktree.HeadSHA = snap.RecentOutcomes[i].HeadSHA
					break
				}
			}
		}

		// 8. Hebi8 main task global read-only workspace summary (zero cursor advancement!)
		if task.ProjectID == protocol.PAProjectID {
			_ = tx.QueryRowContext(ctx, `
				SELECT COUNT(*)
				FROM human_participated_tasks h
				JOIN tasks t ON t.task_id = h.task_id
				WHERE h.active = 1 AND t.archived_at IS NULL AND t.project_id != ?
				  AND h.last_event_seq > h.hebi8_ack_seq
			`, protocol.PAProjectID).Scan(&snap.Hebi8UnreadCount)
			_ = tx.QueryRowContext(ctx, `
				SELECT COUNT(*) FROM inbox_items WHERE state = 'open'
			`).Scan(&snap.Hebi8OpenInboxCount)
			pRows, pErr := tx.QueryContext(ctx, `
				SELECT p.display_name, p.project_id,
				       COALESCE(SUM(CASE WHEN t.state IN ('queued','running','waiting_approval','in_review') THEN 1 ELSE 0 END), 0)
				FROM projects p
				LEFT JOIN tasks t ON t.project_id = p.project_id AND t.archived_at IS NULL
				WHERE p.archived = 0 AND p.project_id NOT IN ('_scratch', '_pa')
				GROUP BY p.project_id
				ORDER BY p.display_name ASC
				LIMIT 6
			`)
			if pErr == nil {
				for pRows.Next() {
					var name, pid string
					var activeCnt int
					if pRows.Scan(&name, &pid, &activeCnt) == nil {
						snap.Hebi8ActiveProjectList = append(snap.Hebi8ActiveProjectList, fmt.Sprintf("%s(id=%s,active=%d)", name, pid, activeCnt))
					}
				}
				pRows.Close()
			}
			tRows, tErr := tx.QueryContext(ctx, `
				SELECT task_id, project_id, title, state
				FROM tasks
				WHERE archived_at IS NULL AND project_id != ?
				ORDER BY updated_at DESC
				LIMIT 6
			`, protocol.PAProjectID)
			if tErr == nil {
				for tRows.Next() {
					var ts protocol.TaskSummary
					var stStr string
					if tRows.Scan(&ts.TaskID, &ts.ProjectID, &ts.Title, &stStr) == nil {
						ts.State = protocol.TaskState(stStr)
						snap.Hebi8RecentTasks = append(snap.Hebi8RecentTasks, ts)
					}
				}
				tRows.Close()
			}
		}

		return nil
	})
	return snap, err
}

// GetTaskDeltaFloorAttemptNo returns tasks.delta_floor_attempt_no for taskID (0 if unset).
func (s *Store) GetTaskDeltaFloorAttemptNo(ctx context.Context, taskID string) (int, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return 0, nil
	}
	var floor int
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(delta_floor_attempt_no, 0) FROM tasks WHERE task_id = ?`, taskID).Scan(&floor); err != nil {
			if err == sql.ErrNoRows {
				return nil
			}
			return err
		}
		return nil
	})
	return floor, err
}

// CollectHebi8WindowMetadata collects lightweight deterministic metadata (linked tasks/deliveries,
// verified human input IDs, and recorded decision IDs) for a Hebi8 fold window [minAttemptNo, maxAttemptNo].
func (s *Store) CollectHebi8WindowMetadata(ctx context.Context, taskID string, minAttemptNo, maxAttemptNo int) (
	linkedTaskIDs []string,
	linkedDeliveryIDs []string,
	humanInputIDs []string,
	decisionIDs []string,
) {
	_ = s.WithReadTx(ctx, func(tx *sql.Tx) error {
		seenTask := map[string]bool{taskID: true}
		seenDlv := map[string]bool{}
		seenInp := map[string]bool{}
		seenDec := map[string]bool{}

		// 1. Collect verified human input IDs for attempts in window
		rows, err := tx.QueryContext(ctx, `
			SELECT i.input_id, a.trigger_payload_json
			FROM attempts a
			LEFT JOIN task_context_inputs i ON i.attempt_id = a.attempt_id AND i.has_verified_human = 1
			WHERE a.task_id = ?
			  AND a.attempt_no >= ?
			  AND (? <= 0 OR a.attempt_no <= ?)
			ORDER BY a.attempt_no ASC
		`, taskID, minAttemptNo, maxAttemptNo, maxAttemptNo)
		if err == nil {
			for rows.Next() {
				var inpID sql.NullString
				var tpJSON string
				if rows.Scan(&inpID, &tpJSON) == nil {
					if inpID.Valid && strings.TrimSpace(inpID.String) != "" && !seenInp[inpID.String] {
						seenInp[inpID.String] = true
						humanInputIDs = append(humanInputIDs, inpID.String)
					}
					if tpJSON != "" {
						var tp map[string]any
						if json.Unmarshal([]byte(tpJSON), &tp) == nil {
							if refs, ok := tp["refTasks"].([]any); ok {
								for _, item := range refs {
									if m, ok := item.(map[string]any); ok {
										if tid, _ := m["taskId"].(string); tid != "" && !seenTask[tid] {
											seenTask[tid] = true
											linkedTaskIDs = append(linkedTaskIDs, tid)
										}
									}
								}
							}
						}
					}
				}
			}
			rows.Close()
		}

		// 2. Collect decision IDs recorded since the previous fold boundary (including decisions confirmed
		//    after the last turn finished right before invoking fold!).
		var afterSeq int64
		if minAttemptNo > 1 {
			_ = tx.QueryRowContext(ctx, `
				SELECT COALESCE(MAX(seq), 0)
				FROM events
				WHERE task_id = ? AND kind = ?
			`, taskID, string(protocol.EventHebi8Folded)).Scan(&afterSeq)
		}
		dRows, dErr := tx.QueryContext(ctx, `
			SELECT event_id FROM events
			WHERE task_id = ? AND kind = ? AND seq > ?
			ORDER BY seq ASC
		`, taskID, string(protocol.EventContextDecision), afterSeq)
		if dErr == nil {
			for dRows.Next() {
				var eid string
				if dRows.Scan(&eid) == nil && eid != "" && !seenDec[eid] {
					seenDec[eid] = true
					decisionIDs = append(decisionIDs, eid)
				}
			}
			dRows.Close()
		}

		// 3. Collect any deliveries created on this task in the attempt range
		dlvRows, dlvErr := tx.QueryContext(ctx, `
			SELECT d.delivery_id
			FROM deliveries d
			JOIN attempts a ON a.attempt_id = d.attempt_id
			WHERE a.task_id = ? AND a.attempt_no >= ? AND (? <= 0 OR a.attempt_no <= ?)
			ORDER BY d.created_at ASC
		`, taskID, minAttemptNo, maxAttemptNo, maxAttemptNo)
		if dlvErr == nil {
			for dlvRows.Next() {
				var did string
				if dlvRows.Scan(&did) == nil && did != "" && !seenDlv[did] {
					seenDlv[did] = true
					linkedDeliveryIDs = append(linkedDeliveryIDs, did)
				}
			}
			dlvRows.Close()
		}
		return nil
	})
	return linkedTaskIDs, linkedDeliveryIDs, humanInputIDs, decisionIDs
}

// SessionRecovery contains only prior work that can be shown to an uninitialized
// provider. The active attempt and pre-reset history are never evidence of prior work.
type SessionRecovery struct {
	DeltaFloorAttemptNo int
	HasPriorTurn        bool
}

// LoadSessionRecovery inspects whether a task has dispatched prior work after its
// explicit reset floor so Hub can inject a bounded working-view recovery opening.
func (s *Store) LoadSessionRecovery(ctx context.Context, att AttemptRecord) (SessionRecovery, error) {
	var rec SessionRecovery
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT t.delta_floor_attempt_no, EXISTS (
				SELECT 1 FROM attempts a
				WHERE a.task_id = t.task_id AND a.attempt_no > t.delta_floor_attempt_no AND a.attempt_no < ?
				  AND a.trigger_kind NOT IN ('rollover_seal', 'rollover_renew')
				  AND (a.prompt_dispatched = 1 OR a.output_delivery_id IS NOT NULL)
			)
			FROM tasks t
			WHERE t.task_id = ?
		`, att.AttemptNo, att.TaskID).Scan(&rec.DeltaFloorAttemptNo, &rec.HasPriorTurn)
	})
	return rec, err
}
