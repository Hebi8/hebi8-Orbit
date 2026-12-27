package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const initialGoalEntryID = "goal_initial"

type contextGoalEventPayload struct {
	Action           protocol.GoalAction `json:"action"`
	GoalID           string              `json:"goalId,omitempty"`
	Title            string              `json:"title,omitempty"`
	PreviousGoalID   string              `json:"previousGoalId,omitempty"`
	InputID          string              `json:"inputId,omitempty"`
	Propose          bool                `json:"propose,omitempty"`
	ProposalID       string              `json:"proposalId,omitempty"`
	TargetGoalID     string              `json:"targetGoalId,omitempty"`
	ProposedBy       protocol.ActorKind  `json:"proposedBy,omitempty"`
	SeedInitialTitle string              `json:"seedInitialTitle,omitempty"`
	SeedInitialAt    int64               `json:"seedInitialAt,omitempty"`
}

func cleanInitialTaskGoalTitle(projectID, title, goal string) string {
	if strings.TrimSpace(projectID) == protocol.PAProjectID {
		return ""
	}
	g := strings.TrimSpace(goal)
	if g != "" {
		if parts, hasHuman := SplitContextInputParts("goal", g, protocol.InputProvenanceHumanDirect, protocol.ActorHuman); hasHuman {
			var clean []string
			for _, pt := range parts {
				if pt.Trusted && pt.Kind == protocol.InputPartHuman && strings.TrimSpace(pt.Text) != "" {
					clean = append(clean, strings.TrimSpace(pt.Text))
				}
			}
			if len(clean) > 0 {
				g = strings.Join(clean, " ")
			}
		}
		firstLine := strings.TrimSpace(strings.Split(g, "\n")[0])
		if firstLine != "" {
			return truncateRunes(strings.Join(strings.Fields(firstLine), " "), 160)
		}
	}
	t := strings.TrimSpace(title)
	if t != "" {
		return truncateRunes(strings.Join(strings.Fields(t), " "), 160)
	}
	return ""
}

type topLevelGoalTaskRow struct {
	ProjectID       string
	Title           string
	Goal            string
	CreatedAt       int64
	DeltaFloorSeq   int64
	DeltaFloorAttNo int
	Archived        bool
}

func loadTopLevelTaskForGoalsTx(ctx context.Context, tx *sql.Tx, taskID string, childErr error) (topLevelGoalTaskRow, error) {
	var row topLevelGoalTaskRow
	var parentID sql.NullString
	var archivedAt sql.NullInt64
	err := tx.QueryRowContext(ctx, `
		SELECT project_id, parent_task_id, title, goal, created_at, delta_floor_event_seq, delta_floor_attempt_no, archived_at
		FROM tasks WHERE task_id = ?
	`, strings.TrimSpace(taskID)).Scan(
		&row.ProjectID, &parentID, &row.Title, &row.Goal, &row.CreatedAt,
		&row.DeltaFloorSeq, &row.DeltaFloorAttNo, &archivedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return row, fmt.Errorf("%w: task %s", ErrNotFound, taskID)
	}
	if err != nil {
		return row, err
	}
	if parentID.Valid && strings.TrimSpace(parentID.String) != "" {
		if childErr == nil {
			childErr = ErrInvalidInput
		}
		return row, fmt.Errorf("%w: goal trail is only supported on top-level tasks", childErr)
	}
	row.Archived = archivedAt.Valid
	return row, nil
}

func openGoalInterval(entry *protocol.GoalEntry, seq, atMs int64) {
	entry.ActiveIntervals = append(entry.ActiveIntervals, protocol.GoalActiveInterval{
		FromSeq: seq,
		FromMs:  atMs,
	})
}

func closeGoalInterval(entry *protocol.GoalEntry, seq, atMs int64) {
	n := len(entry.ActiveIntervals)
	if n == 0 {
		return
	}
	last := &entry.ActiveIntervals[n-1]
	if last.ToMs == 0 && last.ToSeq == 0 {
		last.ToSeq = seq
		last.ToMs = atMs
	}
}

func replayGoalTrailRowsTx(
	ctx context.Context,
	tx *sql.Tx,
	taskID string,
	taskRow topLevelGoalTaskRow,
	minSeqExclusive int64,
	suppressFallback bool,
) (protocol.GoalTrailView, bool, error) {
	type resetBoundary struct {
		seq       int64
		createdAt int64
	}
	var resets []resetBoundary
	if minSeqExclusive == 0 {
		rRows, rErr := tx.QueryContext(ctx, `
			SELECT MIN(e.seq), MIN(e.created_at)
			FROM events e
			JOIN attempts a ON a.attempt_id = e.attempt_id
			WHERE e.task_id = ? AND a.attempt_no > 1
			  AND json_extract(a.trigger_payload_json, '$.mode') = 'fork_new_session'
			GROUP BY a.attempt_id
			ORDER BY a.attempt_no ASC
		`, taskID)
		if rErr == nil {
			for rRows.Next() {
				var seqVal, atVal *int64
				if rRows.Scan(&seqVal, &atVal) == nil && seqVal != nil && *seqVal > 0 {
					at := int64(0)
					if atVal != nil {
						at = *atVal
					}
					resets = append(resets, resetBoundary{seq: *seqVal, createdAt: at})
				}
			}
			rRows.Close()
		}
		if taskRow.DeltaFloorAttNo > 0 && taskRow.DeltaFloorSeq > 0 {
			covered := false
			for _, rb := range resets {
				if rb.seq-1 == taskRow.DeltaFloorSeq {
					covered = true
					break
				}
			}
			if !covered {
				var floorAt int64
				_ = tx.QueryRowContext(ctx, `SELECT COALESCE(created_at, 0) FROM events WHERE task_id = ? AND seq <= ? ORDER BY seq DESC LIMIT 1`, taskID, taskRow.DeltaFloorSeq).Scan(&floorAt)
				resets = append(resets, resetBoundary{seq: taskRow.DeltaFloorSeq + 1, createdAt: floorAt})
			}
		}
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT seq, payload_json, created_at
		FROM events
		WHERE task_id = ? AND kind = ? AND seq > ?
		ORDER BY seq ASC
	`, taskID, string(protocol.EventContextGoal), minSeqExclusive)
	if err != nil {
		return protocol.GoalTrailView{GoalTrail: []protocol.GoalEntry{}}, false, err
	}
	defer rows.Close()

	var trail []protocol.GoalEntry
	indexByID := map[string]int{}
	hasTrailMutation := false
	var pendingProposal *protocol.GoalProposal

	findActiveIdx := func() int {
		for i := range trail {
			if trail[i].State == protocol.GoalStateActive {
				return i
			}
		}
		return -1
	}

	deactivateGoal := func(idx int, nextState protocol.GoalState, seq, createdAt int64) {
		trail[idx].State = nextState
		trail[idx].UpdatedAt = createdAt
		trail[idx].EndSeq = seq
		closeGoalInterval(&trail[idx], seq, createdAt)
	}

	resetIdx := 0
	applyResetsBefore := func(limitSeq int64) {
		for resetIdx < len(resets) && (limitSeq <= 0 || resets[resetIdx].seq <= limitSeq) {
			rb := resets[resetIdx]
			resetIdx++
			pendingProposal = nil
			if actIdx := findActiveIdx(); actIdx >= 0 {
				endSeq := rb.seq - 1
				if endSeq < trail[actIdx].StartSeq {
					endSeq = trail[actIdx].StartSeq
				}
				endMs := rb.createdAt
				if endMs < trail[actIdx].UpdatedAt {
					endMs = trail[actIdx].UpdatedAt
				}
				deactivateGoal(actIdx, protocol.GoalStateParked, endSeq, endMs)
			}
		}
	}

	for rows.Next() {
		var seq, createdAt int64
		var raw string
		if err := rows.Scan(&seq, &raw, &createdAt); err != nil {
			return protocol.GoalTrailView{GoalTrail: []protocol.GoalEntry{}}, false, err
		}
		var p contextGoalEventPayload
		if json.Unmarshal([]byte(raw), &p) != nil || !p.Action.IsValid() {
			continue
		}
		if !hasTrailMutation && !suppressFallback && !p.Propose && p.Action != protocol.GoalActionDismissProposal && strings.TrimSpace(p.SeedInitialTitle) != "" {
			seedAt := p.SeedInitialAt
			if seedAt <= 0 {
				seedAt = taskRow.CreatedAt
			}
			initEntry := protocol.GoalEntry{
				ID:        initialGoalEntryID,
				Title:     strings.TrimSpace(p.SeedInitialTitle),
				State:     protocol.GoalStateActive,
				UpdatedAt: seedAt,
				StartSeq:  1,
			}
			openGoalInterval(&initEntry, 1, seedAt)
			indexByID[initialGoalEntryID] = len(trail)
			trail = append(trail, initEntry)
		}
		applyResetsBefore(seq)

		if p.Propose {
			if (p.Action == protocol.GoalActionStart || p.Action == protocol.GoalActionPivot) && strings.TrimSpace(p.Title) != "" {
				pendingProposal = &protocol.GoalProposal{
					ID:           strings.TrimSpace(p.ProposalID),
					Action:       p.Action,
					Title:        strings.TrimSpace(p.Title),
					TargetGoalID: strings.TrimSpace(p.TargetGoalID),
					ProposedBy:   p.ProposedBy,
					UpdatedAt:    createdAt,
				}
			}
			continue
		}

		if p.Action == protocol.GoalActionDismissProposal {
			pendingProposal = nil
			continue
		}

		hasTrailMutation = true
		pendingProposal = nil

		switch p.Action {
		case protocol.GoalActionStart:
			if actIdx := findActiveIdx(); actIdx >= 0 {
				deactivateGoal(actIdx, protocol.GoalStateParked, seq, createdAt)
			}
			id := strings.TrimSpace(p.GoalID)
			if id == "" {
				continue
			}
			if idx, exists := indexByID[id]; exists {
				trail[idx].Title = strings.TrimSpace(p.Title)
				trail[idx].State = protocol.GoalStateActive
				trail[idx].UpdatedAt = createdAt
				trail[idx].InputID = strings.TrimSpace(p.InputID)
				trail[idx].EndSeq = 0
				openGoalInterval(&trail[idx], seq, createdAt)
			} else {
				entry := protocol.GoalEntry{
					ID:        id,
					Title:     strings.TrimSpace(p.Title),
					State:     protocol.GoalStateActive,
					UpdatedAt: createdAt,
					InputID:   strings.TrimSpace(p.InputID),
					StartSeq:  seq,
				}
				openGoalInterval(&entry, seq, createdAt)
				indexByID[id] = len(trail)
				trail = append(trail, entry)
			}

		case protocol.GoalActionPark:
			targetIdx := findActiveIdx()
			if gid := strings.TrimSpace(p.GoalID); gid != "" {
				if idx, ok := indexByID[gid]; ok {
					targetIdx = idx
				} else {
					targetIdx = -1
				}
			}
			if targetIdx >= 0 && trail[targetIdx].State == protocol.GoalStateActive {
				deactivateGoal(targetIdx, protocol.GoalStateParked, seq, createdAt)
			}

		case protocol.GoalActionFinish:
			targetIdx := findActiveIdx()
			if gid := strings.TrimSpace(p.GoalID); gid != "" {
				if idx, ok := indexByID[gid]; ok {
					targetIdx = idx
				} else {
					targetIdx = -1
				}
			}
			if targetIdx >= 0 && trail[targetIdx].State == protocol.GoalStateActive {
				deactivateGoal(targetIdx, protocol.GoalStateDone, seq, createdAt)
			}

		case protocol.GoalActionPivot:
			targetIdx := findActiveIdx()
			if prev := strings.TrimSpace(p.PreviousGoalID); prev != "" {
				if idx, ok := indexByID[prev]; ok {
					targetIdx = idx
				} else {
					targetIdx = -1
				}
			}
			prevID := strings.TrimSpace(p.PreviousGoalID)
			if targetIdx >= 0 && trail[targetIdx].State == protocol.GoalStateActive {
				deactivateGoal(targetIdx, protocol.GoalStatePivoted, seq, createdAt)
				if prevID == "" {
					prevID = trail[targetIdx].ID
				}
			}
			newID := strings.TrimSpace(p.GoalID)
			if newID != "" && newID != prevID {
				entry := protocol.GoalEntry{
					ID:             newID,
					Title:          strings.TrimSpace(p.Title),
					State:          protocol.GoalStateActive,
					UpdatedAt:      createdAt,
					PreviousGoalID: prevID,
					InputID:        strings.TrimSpace(p.InputID),
					StartSeq:       seq,
				}
				openGoalInterval(&entry, seq, createdAt)
				indexByID[newID] = len(trail)
				trail = append(trail, entry)
			}

		case protocol.GoalActionResume:
			gid := strings.TrimSpace(p.GoalID)
			if gid == "" {
				continue
			}
			idx, ok := indexByID[gid]
			if ok {
				if trail[idx].State != protocol.GoalStateParked {
					continue
				}
				if actIdx := findActiveIdx(); actIdx >= 0 && actIdx != idx {
					deactivateGoal(actIdx, protocol.GoalStateParked, seq, createdAt)
				}
				if strings.TrimSpace(p.Title) != "" && trail[idx].Title == "" {
					trail[idx].Title = strings.TrimSpace(p.Title)
				}
				if strings.TrimSpace(p.InputID) != "" {
					trail[idx].InputID = strings.TrimSpace(p.InputID)
				}
				trail[idx].State = protocol.GoalStateActive
				trail[idx].UpdatedAt = createdAt
				trail[idx].EndSeq = 0
				openGoalInterval(&trail[idx], seq, createdAt)
			} else if minSeqExclusive > 0 && strings.TrimSpace(p.Title) != "" {
				// Self-contained post-reset resume of a goal originally created before delta_floor_event_seq:
				// park any post-reset active goal and materialize the resumed goal so WorkingView and UI stay aligned.
				if actIdx := findActiveIdx(); actIdx >= 0 {
					deactivateGoal(actIdx, protocol.GoalStateParked, seq, createdAt)
				}
				entry := protocol.GoalEntry{
					ID:             gid,
					Title:          strings.TrimSpace(p.Title),
					State:          protocol.GoalStateActive,
					UpdatedAt:      createdAt,
					PreviousGoalID: strings.TrimSpace(p.PreviousGoalID),
					InputID:        strings.TrimSpace(p.InputID),
					StartSeq:       seq,
				}
				openGoalInterval(&entry, seq, createdAt)
				indexByID[gid] = len(trail)
				trail = append(trail, entry)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return protocol.GoalTrailView{GoalTrail: []protocol.GoalEntry{}}, false, err
	}

	applyResetsBefore(0)

	if !hasTrailMutation {
		if !suppressFallback {
			if initTitle := cleanInitialTaskGoalTitle(taskRow.ProjectID, taskRow.Title, taskRow.Goal); initTitle != "" {
				initEntry := protocol.GoalEntry{
					ID:        initialGoalEntryID,
					Title:     initTitle,
					State:     protocol.GoalStateActive,
					UpdatedAt: taskRow.CreatedAt,
					StartSeq:  1,
				}
				openGoalInterval(&initEntry, 1, taskRow.CreatedAt)
				if len(resets) > 0 {
					rb := resets[0]
					endSeq := rb.seq - 1
					if endSeq < 1 {
						endSeq = 1
					}
					endMs := rb.createdAt
					if endMs < taskRow.CreatedAt {
						endMs = taskRow.CreatedAt
					}
					initEntry.State = protocol.GoalStateParked
					initEntry.EndSeq = endSeq
					initEntry.UpdatedAt = endMs
					closeGoalInterval(&initEntry, endSeq, endMs)
					return protocol.GoalTrailView{
						GoalTrail:       []protocol.GoalEntry{initEntry},
						ActiveGoalID:    "",
						PendingProposal: pendingProposal,
					}, false, nil
				}
				return protocol.GoalTrailView{
					GoalTrail:       []protocol.GoalEntry{initEntry},
					ActiveGoalID:    initialGoalEntryID,
					PendingProposal: pendingProposal,
				}, false, nil
			}
		}
		return protocol.GoalTrailView{
			GoalTrail:       []protocol.GoalEntry{},
			PendingProposal: pendingProposal,
		}, false, nil
	}

	if trail == nil {
		trail = []protocol.GoalEntry{}
	}
	activeID := ""
	for i := range trail {
		if trail[i].State == protocol.GoalStateActive {
			if activeID == "" {
				activeID = trail[i].ID
			} else {
				// Enforce at-most-one-active invariant deterministically.
				trail[i].State = protocol.GoalStateParked
				closeGoalInterval(&trail[i], trail[i].StartSeq, trail[i].UpdatedAt)
			}
		}
	}
	return protocol.GoalTrailView{
		GoalTrail:       trail,
		ActiveGoalID:    activeID,
		PendingProposal: pendingProposal,
	}, true, nil
}

// GetTaskGoalTrail replays context.goal events in seq order for a top-level task,
// falling back to the original task goal when no explicit context.goal events exist.
func (s *Store) GetTaskGoalTrail(ctx context.Context, taskID string) (protocol.GoalTrailView, error) {
	view, _, err := s.GetTaskGoalTrailForWorkingView(ctx, taskID, false)
	return view, err
}

// GetTaskGoalTrailForWorkingView loads the top-level task's GoalTrailView; when honorResetFloor is true
// and the session has been reset (/reset advancing delta_floor_event_seq / delta_floor_attempt_no),
// unresumed pre-reset goal events and pre-reset task.Goal fallback are isolated while post-reset
// self-contained resume events still take effect cleanly.
func (s *Store) GetTaskGoalTrailForWorkingView(
	ctx context.Context,
	taskID string,
	honorResetFloor bool,
) (protocol.GoalTrailView, bool, error) {
	var view protocol.GoalTrailView
	var hasExplicit bool
	err := s.WithReadTx(ctx, func(tx *sql.Tx) error {
		taskRow, err := loadTopLevelTaskForGoalsTx(ctx, tx, taskID, ErrInvalidInput)
		if err != nil {
			return err
		}
		var minSeq int64
		suppressFallback := false
		if honorResetFloor && (taskRow.DeltaFloorSeq > 0 || taskRow.DeltaFloorAttNo > 0) {
			minSeq = taskRow.DeltaFloorSeq
			suppressFallback = true
		}
		view, hasExplicit, err = replayGoalTrailRowsTx(ctx, tx, strings.TrimSpace(taskID), taskRow, minSeq, suppressFallback)
		return err
	})
	return view, hasExplicit, err
}

// UpdateTaskGoalTrail validates and appends a human or top-level agent context.goal event inside a single
// BEGIN IMMEDIATE transaction, guaranteeing at most one active goal and returning the updated view.
func (s *Store) UpdateTaskGoalTrail(
	ctx context.Context,
	taskID string,
	actorKind protocol.ActorKind,
	actorID string,
	req protocol.UpdateTaskGoalRequest,
) (protocol.GoalTrailView, protocol.EventRecord, error) {
	var out protocol.GoalTrailView
	var ev protocol.EventRecord

	taskID = strings.TrimSpace(taskID)
	if actorKind != protocol.ActorHuman && actorKind != protocol.ActorAgent {
		return out, ev, fmt.Errorf("%w: only human or top-level agent actions may modify goal trail", ErrForbidden)
	}
	if !req.Action.IsValid() {
		return out, ev, fmt.Errorf("%w: invalid goal action %q", ErrInvalidInput, req.Action)
	}
	title := strings.TrimSpace(strings.Join(strings.Fields(strings.TrimSpace(req.Title)), " "))
	targetID := strings.TrimSpace(req.GoalID)
	inputID := strings.TrimSpace(req.InputID)
	if strings.TrimSpace(actorID) == "" {
		if actorKind == protocol.ActorAgent {
			actorID = "agent"
		} else {
			actorID = "owner"
		}
	}
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		taskRow, err := loadTopLevelTaskForGoalsTx(ctx, tx, taskID, ErrForbidden)
		if err != nil {
			return err
		}
		if taskRow.Archived {
			return fmt.Errorf("%w: task %s", ErrTaskArchived, taskID)
		}
		if inputID != "" {
			var ownerTask string
			qErr := tx.QueryRowContext(ctx, `SELECT task_id FROM task_context_inputs WHERE input_id = ?`, inputID).Scan(&ownerTask)
			if errors.Is(qErr, sql.ErrNoRows) {
				qErr = tx.QueryRowContext(ctx, `SELECT task_id FROM task_pending_inputs WHERE input_id = ?`, inputID).Scan(&ownerTask)
			}
			if qErr != nil || strings.TrimSpace(ownerTask) != taskID {
				return fmt.Errorf("%w: inputId %s does not belong to task %s", ErrInvalidInput, inputID, taskID)
			}
		}

		curView, hasTrailMutation, err := replayGoalTrailRowsTx(ctx, tx, taskID, taskRow, 0, false)
		if err != nil {
			return err
		}

		var evPayload contextGoalEventPayload
		evPayload.Action = req.Action
		evPayload.InputID = inputID

		if req.Propose {
			if req.Action != protocol.GoalActionStart && req.Action != protocol.GoalActionPivot {
				return fmt.Errorf("%w: propose is only supported for action=start or action=pivot", ErrInvalidInput)
			}
			if title == "" {
				return fmt.Errorf("%w: title is required when proposing action=%s", ErrInvalidInput, req.Action)
			}
			if req.Action == protocol.GoalActionPivot {
				if curView.ActiveGoalID == "" {
					return fmt.Errorf("%w: no active goal to propose pivot", ErrInvalidInput)
				}
				if targetID != "" && targetID != curView.ActiveGoalID {
					return fmt.Errorf("%w: goalId %s is not the active goal (%s)", ErrInvalidInput, targetID, curView.ActiveGoalID)
				}
				evPayload.TargetGoalID = curView.ActiveGoalID
			}
			evPayload.Propose = true
			evPayload.ProposalID = newID("gprop")
			evPayload.Title = truncateRunes(title, 200)
			evPayload.ProposedBy = actorKind
		} else if req.Action == protocol.GoalActionDismissProposal {
			// Event-sourced dismissal clears pendingProposal without mutating goalTrail or activeGoalId.
		} else {
			if !hasTrailMutation && len(curView.GoalTrail) == 1 && curView.GoalTrail[0].ID == initialGoalEntryID {
				evPayload.SeedInitialTitle = curView.GoalTrail[0].Title
				evPayload.SeedInitialAt = curView.GoalTrail[0].UpdatedAt
			}

			switch req.Action {
			case protocol.GoalActionStart:
				if title == "" {
					return fmt.Errorf("%w: title is required for action=start", ErrInvalidInput)
				}
				evPayload.GoalID = newID("goal")
				evPayload.Title = truncateRunes(title, 200)

			case protocol.GoalActionPark, protocol.GoalActionFinish:
				if curView.ActiveGoalID == "" {
					return fmt.Errorf("%w: no active goal to %s", ErrInvalidInput, req.Action)
				}
				if targetID != "" && targetID != curView.ActiveGoalID {
					return fmt.Errorf("%w: goalId %s is not the active goal (%s)", ErrInvalidInput, targetID, curView.ActiveGoalID)
				}
				evPayload.GoalID = curView.ActiveGoalID

			case protocol.GoalActionPivot:
				if curView.ActiveGoalID == "" {
					return fmt.Errorf("%w: no active goal to pivot", ErrInvalidInput)
				}
				if targetID != "" && targetID != curView.ActiveGoalID {
					return fmt.Errorf("%w: goalId %s is not the active goal (%s)", ErrInvalidInput, targetID, curView.ActiveGoalID)
				}
				if title == "" {
					return fmt.Errorf("%w: title is required for action=pivot", ErrInvalidInput)
				}
				evPayload.PreviousGoalID = curView.ActiveGoalID
				evPayload.GoalID = newID("goal")
				evPayload.Title = truncateRunes(title, 200)

			case protocol.GoalActionResume:
				if targetID == "" {
					return fmt.Errorf("%w: goalId is required for action=resume", ErrInvalidInput)
				}
				var matched *protocol.GoalEntry
				for i := range curView.GoalTrail {
					if curView.GoalTrail[i].ID == targetID {
						matched = &curView.GoalTrail[i]
						break
					}
				}
				if matched == nil {
					return fmt.Errorf("%w: goalId %s not found", ErrInvalidInput, targetID)
				}
				if matched.State != protocol.GoalStateParked {
					return fmt.Errorf("%w: only parked goals can be resumed (current state: %s)", ErrInvalidInput, matched.State)
				}
				evPayload.GoalID = targetID
				evPayload.Title = matched.Title
				evPayload.PreviousGoalID = matched.PreviousGoalID
				if evPayload.InputID == "" {
					evPayload.InputID = matched.InputID
				}
			}
		}

		payloadMap := map[string]any{
			"action": string(evPayload.Action),
		}
		if evPayload.GoalID != "" {
			payloadMap["goalId"] = evPayload.GoalID
		}
		if evPayload.Title != "" {
			payloadMap["title"] = evPayload.Title
		}
		if evPayload.PreviousGoalID != "" {
			payloadMap["previousGoalId"] = evPayload.PreviousGoalID
		}
		if evPayload.InputID != "" {
			payloadMap["inputId"] = evPayload.InputID
		}
		if evPayload.Propose {
			payloadMap["propose"] = true
			payloadMap["proposalId"] = evPayload.ProposalID
			payloadMap["proposedBy"] = string(evPayload.ProposedBy)
			if evPayload.TargetGoalID != "" {
				payloadMap["targetGoalId"] = evPayload.TargetGoalID
			}
		}
		if evPayload.SeedInitialTitle != "" {
			payloadMap["seedInitialTitle"] = evPayload.SeedInitialTitle
			payloadMap["seedInitialAt"] = evPayload.SeedInitialAt
		}

		rec, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "task:" + taskID,
			ProjectID:  taskRow.ProjectID,
			TaskID:     taskID,
			ActorKind:  actorKind,
			ActorID:    actorID,
			Kind:       protocol.EventContextGoal,
			Visibility: protocol.VisibilityTimeline,
			Payload:    payloadMap,
			CreatedAt:  now,
		})
		if err != nil {
			return err
		}
		ev = rec

		out, _, err = replayGoalTrailRowsTx(ctx, tx, taskID, taskRow, 0, false)
		return err
	})
	return out, ev, err
}
