package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

func scanTaskSource(scanner interface{ Scan(...any) error }) (protocol.TaskSource, error) {
	var s protocol.TaskSource
	var kind string
	if err := scanner.Scan(&s.SourceID, &s.TaskID, &s.ProjectID, &kind, &s.Label, &s.URIOrRef, &s.CreatedAt); err != nil {
		return s, err
	}
	s.Kind = protocol.TaskSourceKind(kind)
	return s, nil
}

func listTaskSourcesTx(ctx context.Context, tx *sql.Tx, taskID string) ([]protocol.TaskSource, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT source_id, task_id, project_id, kind, label, uri_or_ref, created_at
		FROM task_sources WHERE task_id = ? ORDER BY created_at ASC
	`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []protocol.TaskSource{}
	for rows.Next() {
		src, err := scanTaskSource(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, src)
	}
	return out, rows.Err()
}

// ListTaskSources lists all attached Sources for a task.
func (s *Store) ListTaskSources(ctx context.Context, taskID string) ([]protocol.TaskSource, error) {
	var out []protocol.TaskSource
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var exists string
		if err := tx.QueryRowContext(ctx, `SELECT task_id FROM tasks WHERE task_id = ?`, taskID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}
		var err error
		out, err = listTaskSourcesTx(ctx, tx, taskID)
		return err
	})
	return out, err
}

var h8cAnchor = regexp.MustCompile(`^h8c://[^/?#]+/[^/?#]+#id[0-9]+$`)

func insertTaskSourceTx(ctx context.Context, tx *sql.Tx, taskID, projectID string, in protocol.CreateTaskSourceInput, now int64) (protocol.TaskSource, error) {
	src := protocol.TaskSource{
		TaskID: taskID, ProjectID: projectID, Kind: in.Kind, CreatedAt: now,
		Label: strings.TrimSpace(in.Label), URIOrRef: strings.TrimSpace(in.URIOrRef),
	}
	if src.URIOrRef == "" {
		return src, fmt.Errorf("%w: uriOrRef is required", ErrInvalidInput)
	}
	switch src.Kind {
	case protocol.TaskSourceLink, protocol.TaskSourceFile:
	case protocol.TaskSourceH8S:
		id := strings.TrimPrefix(src.URIOrRef, "note://")
		if id == "" || strings.ContainsAny(id, "/?#") || strings.IndexFunc(id, unicode.IsSpace) >= 0 {
			return src, fmt.Errorf("%w: expected note://<id> or a decision ID", ErrInvalidInput)
		}
	case protocol.TaskSourceH8C:
		if !h8cAnchor.MatchString(src.URIOrRef) || strings.IndexFunc(src.URIOrRef, unicode.IsSpace) >= 0 {
			return src, fmt.Errorf("%w: expected h8c://<node>/<session_key>#id<msg_id>", ErrInvalidInput)
		}
	default:
		return src, fmt.Errorf("%w: invalid source kind %q", ErrInvalidInput, src.Kind)
	}
	if src.Label == "" {
		src.Label = src.URIOrRef
	}
	src.SourceID = newID("src")
	_, err := tx.ExecContext(ctx, `
		INSERT INTO task_sources (source_id, task_id, project_id, kind, label, uri_or_ref, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, src.SourceID, taskID, projectID, src.Kind, src.Label, src.URIOrRef, now)
	return src, err
}

// AddTaskSource attaches a file, link, or context anchor to a task.
func (s *Store) AddTaskSource(ctx context.Context, taskID string, in protocol.CreateTaskSourceInput, actorID string) (protocol.TaskSource, *protocol.EventRecord, error) {
	var out protocol.TaskSource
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

		src, err := insertTaskSourceTx(ctx, tx, taskID, projectID, in, now)
		if err != nil {
			return err
		}
		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventTaskSourceAdded,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"sourceId": src.SourceID,
				"kind":     src.Kind,
				"label":    src.Label,
				"uriOrRef": src.URIOrRef,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		emitted = &ev

		out = src
		return nil
	})
	return out, emitted, err
}

// DeleteTaskSource removes a source from a task.
func (s *Store) DeleteTaskSource(ctx context.Context, taskID, sourceID, actorID string) (*protocol.EventRecord, error) {
	var emitted *protocol.EventRecord
	now := time.Now().UnixMilli()
	if actorID == "" {
		actorID = "human"
	}

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var projectID string
		var kind protocol.TaskSourceKind
		if err := tx.QueryRowContext(ctx, `SELECT project_id, kind FROM task_sources WHERE source_id = ? AND task_id = ?`, sourceID, taskID).Scan(&projectID, &kind); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: source %s", ErrNotFound, sourceID)
			}
			return err
		}
		if kind == protocol.TaskSourceNmem {
			return fmt.Errorf("%w: historical sources are read-only", ErrConflict)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_sources WHERE source_id = ? AND task_id = ?`, sourceID, taskID); err != nil {
			return err
		}
		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  projectID,
			TaskID:     taskID,
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventTaskSourceRemoved,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"sourceId": sourceID,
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

func scanBoardMember(scanner interface{ Scan(...any) error }) (protocol.BoardMemberCursor, error) {
	var bm protocol.BoardMemberCursor
	var machID, adapter, state, step, workerTID, sourceKind, role, brief, extSID sql.NullString
	if err := scanner.Scan(
		&bm.TaskID, &bm.ProjectID, &bm.MemberName, &machID, &adapter,
		&state, &bm.LastConsumedSeq, &step, &workerTID,
		&sourceKind, &role, &brief, &extSID, &bm.UpdatedAt,
	); err != nil {
		return bm, err
	}
	if machID.Valid {
		bm.MachineID = machID.String
	}
	if adapter.Valid {
		bm.Adapter = protocol.Adapter(adapter.String)
	}
	bm.State = protocol.BoardMemberState(state.String)
	if step.Valid {
		bm.CurrentStep = step.String
	}
	if workerTID.Valid {
		bm.WorkerTaskID = workerTID.String
	}
	if sourceKind.Valid {
		bm.SourceKind = sourceKind.String
	}
	if role.Valid {
		bm.Role = role.String
	}
	if brief.Valid {
		bm.Brief = brief.String
	}
	if extSID.Valid {
		bm.ExternalSessionID = extSID.String
	}
	return bm, nil
}

func upsertBoardMemberTx(ctx context.Context, tx *sql.Tx, bm protocol.BoardMemberCursor) (*protocol.EventRecord, error) {
	if bm.UpdatedAt == 0 {
		bm.UpdatedAt = time.Now().UnixMilli()
	}
	var machVal, adpVal, stepVal, workerVal, srcKindVal, roleVal, briefVal, extSIDVal any
	if bm.MachineID != "" {
		machVal = bm.MachineID
	}
	if bm.Adapter != "" {
		adpVal = string(bm.Adapter)
	}
	if bm.CurrentStep != "" {
		stepVal = bm.CurrentStep
	}
	if bm.WorkerTaskID != "" {
		workerVal = bm.WorkerTaskID
	}
	if bm.SourceKind != "" {
		srcKindVal = bm.SourceKind
	}
	if bm.Role != "" {
		roleVal = bm.Role
	}
	if bm.Brief != "" {
		briefVal = bm.Brief
	}
	if bm.ExternalSessionID != "" {
		extSIDVal = bm.ExternalSessionID
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO board_members (
			task_id, project_id, member_name, machine_id, adapter, state,
			last_consumed_seq, current_step, worker_task_id,
			source_kind, role, brief, external_session_id, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(task_id, member_name) DO UPDATE SET
			machine_id = COALESCE(excluded.machine_id, board_members.machine_id),
			adapter = COALESCE(excluded.adapter, board_members.adapter),
			state = excluded.state,
			last_consumed_seq = MAX(board_members.last_consumed_seq, excluded.last_consumed_seq),
			current_step = COALESCE(excluded.current_step, board_members.current_step),
			worker_task_id = COALESCE(excluded.worker_task_id, board_members.worker_task_id),
			source_kind = COALESCE(excluded.source_kind, board_members.source_kind),
			role = COALESCE(excluded.role, board_members.role),
			brief = COALESCE(excluded.brief, board_members.brief),
			external_session_id = COALESCE(excluded.external_session_id, board_members.external_session_id),
			updated_at = excluded.updated_at
	`, bm.TaskID, bm.ProjectID, bm.MemberName, machVal, adpVal, string(bm.State),
		bm.LastConsumedSeq, stepVal, workerVal,
		srcKindVal, roleVal, briefVal, extSIDVal, bm.UpdatedAt)
	if err != nil {
		return nil, fmt.Errorf("upsert board_member %s: %w", bm.MemberName, err)
	}
	evPayload := map[string]any{
		"memberName":      bm.MemberName,
		"state":           bm.State,
		"lastConsumedSeq": bm.LastConsumedSeq,
		"currentStep":     bm.CurrentStep,
		"workerTaskId":    bm.WorkerTaskID,
	}
	if bm.SourceKind != "" {
		evPayload["sourceKind"] = bm.SourceKind
	}
	if bm.Role != "" {
		evPayload["role"] = bm.Role
	}
	if bm.Brief != "" {
		evPayload["brief"] = bm.Brief
	}
	if bm.ExternalSessionID != "" {
		evPayload["externalSessionId"] = bm.ExternalSessionID
	}
	ev, err := insertEventTx(ctx, tx, eventInsert{
		StreamID:   "task:" + bm.TaskID,
		ProjectID:  bm.ProjectID,
		TaskID:     bm.TaskID,
		ActorKind:  protocol.ActorAgent,
		ActorID:    bm.MemberName,
		Kind:       protocol.EventBoardMemberUpdated,
		Visibility: protocol.VisibilityTimeline,
		Payload:    evPayload,
		CreatedAt:  bm.UpdatedAt,
	})
	if err != nil {
		return nil, err
	}
	return &ev, nil
}

func listTaskBoardMembersTx(ctx context.Context, tx *sql.Tx, taskID string) ([]protocol.BoardMemberCursor, error) {
	members := []protocol.BoardMemberCursor{}
	seenMembers := map[string]bool{}
	seenWorkerTaskIDs := map[string]bool{}

	mRows, err := tx.QueryContext(ctx, `
		SELECT task_id, project_id, member_name, machine_id, adapter, state, last_consumed_seq, current_step, worker_task_id,
		       source_kind, role, brief, external_session_id, updated_at
		FROM board_members
		WHERE task_id = ?
		ORDER BY member_name ASC
	`, taskID)
	if err != nil {
		return nil, err
	}
	defer mRows.Close()
	for mRows.Next() {
		bm, err := scanBoardMember(mRows)
		if err != nil {
			return nil, err
		}
		seenMembers[bm.MemberName] = true
		if bm.WorkerTaskID != "" {
			seenWorkerTaskIDs[bm.WorkerTaskID] = true
		}
		members = append(members, bm)
	}
	if err := mRows.Err(); err != nil {
		return nil, err
	}

	// Surface cross-machine child tasks (parent_task_id = taskID) as board members.
	// B16: If a persisted board_members row already exists under the child task's display title with empty worker_task_id,
	// enrich that row with childID rather than allowing a NULL-worker_task_id row to shadow the child task!
	cRows, err := tx.QueryContext(ctx, `
		SELECT t.task_id, t.project_id, t.title, t.goal, t.delegated_role, t.preferred_adapter, t.state, t.updated_at, a.machine_id
		FROM tasks t
		LEFT JOIN attempts a ON a.attempt_id = t.active_attempt_id
		WHERE t.parent_task_id = ? AND t.archived_at IS NULL
		ORDER BY t.created_at ASC
	`, taskID)
	if err != nil {
		return nil, err
	}
	defer cRows.Close()
	for cRows.Next() {
		var childID, childProj, title, goal, adapter, tstate string
		var updatedAt int64
		var roleNull, mach sql.NullString
		if err := cRows.Scan(&childID, &childProj, &title, &goal, &roleNull, &adapter, &tstate, &updatedAt, &mach); err != nil {
			return nil, err
		}
		if seenWorkerTaskIDs[childID] {
			continue
		}
		mState := childTaskStateToMemberState(protocol.TaskState(tstate))
		mid := ""
		if mach.Valid {
			mid = mach.String
		}
		roleStr := ""
		if roleNull.Valid {
			roleStr = roleNull.String
		}
		briefStr := truncateRunes(strings.TrimSpace(goal), 240)
		merged := false
		for i := range members {
			if members[i].WorkerTaskID == "" && (strings.EqualFold(members[i].MemberName, title) || members[i].MemberName == childID) {
				members[i].WorkerTaskID = childID
				if members[i].MachineID == "" {
					members[i].MachineID = mid
				}
				if members[i].Adapter == "" {
					members[i].Adapter = protocol.Adapter(adapter)
				}
				if members[i].SourceKind == "" {
					members[i].SourceKind = "orbit_child"
				}
				if members[i].Role == "" && roleStr != "" {
					members[i].Role = roleStr
				}
				if members[i].Brief == "" && briefStr != "" {
					members[i].Brief = briefStr
				}
				seenWorkerTaskIDs[childID] = true
				merged = true
				break
			}
		}
		if merged || seenMembers[childID] {
			continue
		}
		members = append(members, protocol.BoardMemberCursor{
			TaskID:       taskID,
			ProjectID:    childProj,
			MemberName:   title,
			MachineID:    mid,
			Adapter:      protocol.Adapter(adapter),
			State:        mState,
			WorkerTaskID: childID,
			SourceKind:   "orbit_child",
			Role:         roleStr,
			Brief:        briefStr,
			UpdatedAt:    updatedAt,
		})
	}
	if err := cRows.Err(); err != nil {
		return nil, err
	}
	return members, nil
}

func childTaskStateToMemberState(st protocol.TaskState) protocol.BoardMemberState {
	switch st {
	case protocol.TaskStateRunning, protocol.TaskStateQueued, protocol.TaskStateWaitingApproval, protocol.TaskStateWaitingResource:
		return protocol.BoardMemberWorking
	case protocol.TaskStateCancelled:
		return protocol.BoardMemberKilled
	case protocol.TaskStateDone, protocol.TaskStateFailed:
		return protocol.BoardMemberStopped
	default:
		return protocol.BoardMemberWaiting
	}
}

// GetWorkerStream returns the drill-down event stream for a specific swarm member or child worker task.
func (s *Store) GetWorkerStream(ctx context.Context, taskID, workerName string) (protocol.WorkerStreamResponse, error) {
	resp := protocol.WorkerStreamResponse{
		TaskID:     taskID,
		WorkerName: workerName,
		Events:     []protocol.EventRecord{},
	}

	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		var exists string
		if err := tx.QueryRowContext(ctx, `SELECT task_id FROM tasks WHERE task_id = ?`, taskID).Scan(&exists); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: task %s", ErrNotFound, taskID)
			}
			return err
		}

		// 1. Check persisted board_members (matching member_name or worker_task_id)
		row := tx.QueryRowContext(ctx, `
			SELECT task_id, project_id, member_name, machine_id, adapter, state, last_consumed_seq, current_step, worker_task_id,
			       source_kind, role, brief, external_session_id, updated_at
			FROM board_members
			WHERE task_id = ? AND (member_name = ? OR worker_task_id = ?)
			LIMIT 1
		`, taskID, workerName, workerName)
		if bm, err := scanBoardMember(row); err == nil {
			resp.Member = &bm
		}

		// 2. Also support virtual cross-machine child tasks (parent_task_id = taskID) matched by stable workerTaskId or title
		if resp.Member == nil {
			var childID, childProj, title, adapter, tstate string
			var updatedAt int64
			var mach sql.NullString
			err := tx.QueryRowContext(ctx, `
				SELECT t.task_id, t.project_id, t.title, t.preferred_adapter, t.state, t.updated_at, a.machine_id
				FROM tasks t
				LEFT JOIN attempts a ON a.attempt_id = t.active_attempt_id
				WHERE t.parent_task_id = ? AND t.archived_at IS NULL
				  AND (t.task_id = ? OR t.title = ?)
				ORDER BY CASE WHEN t.task_id = ? THEN 0 ELSE 1 END, t.created_at ASC
				LIMIT 1
			`, taskID, workerName, workerName, workerName).Scan(&childID, &childProj, &title, &adapter, &tstate, &updatedAt, &mach)
			if err == nil {
				bm := protocol.BoardMemberCursor{
					TaskID:       taskID,
					ProjectID:    childProj,
					MemberName:   title,
					MachineID:    mach.String,
					Adapter:      protocol.Adapter(adapter),
					State:        childTaskStateToMemberState(protocol.TaskState(tstate)),
					WorkerTaskID: childID,
					UpdatedAt:    updatedAt,
				}
				resp.Member = &bm
			}
		}

		// If backed by a linked child task, return that child task's real event stream (full thought/tool stream available!)
		if resp.Member != nil && resp.Member.WorkerTaskID != "" {
			resp.PrivateStreamAvailable = true
			eRows, err := tx.QueryContext(ctx, `
				SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
				       actor_kind, actor_id, kind, visibility, payload_json, created_at
				FROM events WHERE task_id = ?
				ORDER BY seq ASC LIMIT 500
			`, resp.Member.WorkerTaskID)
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
			return eRows.Err()
		}

		// Native Swarm member: provider does not expose private worker internal reasoning streams
		resp.PrivateStreamAvailable = false
		resp.StreamNotice = "原生 Swarm 成员私有内部推理流未由 provider 透出，以下展示共享消息板往来与可观测事件。"

		eRows, err := tx.QueryContext(ctx, `
			SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
			       actor_kind, actor_id, kind, visibility, payload_json, created_at
			FROM events
			WHERE task_id = ?
			ORDER BY seq ASC LIMIT 1000
		`, taskID)
		if err != nil {
			return err
		}
		defer eRows.Close()
		for eRows.Next() {
			ev, err := scanEventRecord(eRows)
			if err != nil {
				return err
			}
			if eventMatchesWorker(ev, workerName) {
				resp.Events = append(resp.Events, ev)
			}
		}
		return eRows.Err()
	})
	return resp, err
}

func eventMatchesWorker(ev protocol.EventRecord, workerName string) bool {
	want := strings.TrimPrefix(strings.TrimSpace(workerName), "@")
	if want == "" {
		return false
	}
	if strings.EqualFold(strings.TrimPrefix(ev.ActorID, "@"), want) {
		return true
	}
	for _, k := range []string{"workerName", "memberName", "authorName", "targetMention", "name", "recipient"} {
		if v, ok := ev.Payload[k].(string); ok && strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(v), "@"), want) {
			return true
		}
	}
	return false
}
