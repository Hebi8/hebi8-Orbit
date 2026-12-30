package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// TimelineOptions configures optional event hydration for GetTaskTimelineWithOptions.
// Default GetTaskTimeline callers keep InlineRecentRaw=false so CLI polling, Deliveries views,
// and internal Hub metadata checks avoid querying or serializing raw ACP payloads.
type TimelineOptions struct {
	BeforeSeq       int64
	IncludeRaw      bool
	InlineRecentRaw bool
}

func resolveExistingHebi8MainTaskIDTx(ctx context.Context, tx *sql.Tx) (string, bool, error) {
	var rawSetting string
	if err := tx.QueryRowContext(ctx, `SELECT value_json FROM hub_settings WHERE key = ?`, hebi8MainTaskSettingKey).Scan(&rawSetting); err == nil {
		var doc struct {
			TaskID string `json:"taskId"`
		}
		if json.Unmarshal([]byte(rawSetting), &doc) == nil && strings.TrimSpace(doc.TaskID) != "" {
			var tid string
			qErr := tx.QueryRowContext(ctx, `
				SELECT task_id FROM tasks
				WHERE task_id = ? AND project_id = ? AND archived_at IS NULL
			`, strings.TrimSpace(doc.TaskID), protocol.PAProjectID).Scan(&tid)
			if qErr == nil && tid != "" {
				return tid, true, nil
			}
			if qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
				return "", false, qErr
			}
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}

	var existingID string
	err := tx.QueryRowContext(ctx, `
		SELECT task_id FROM tasks
		WHERE project_id = ? AND archived_at IS NULL AND (parent_task_id IS NULL OR parent_task_id = '')
		ORDER BY updated_at DESC, created_at DESC
		LIMIT 1
	`, protocol.PAProjectID).Scan(&existingID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return existingID, false, nil
}

func listAttemptRawEventsPageTx(
	ctx context.Context,
	tx *sql.Tx,
	attemptID string,
	kinds []protocol.EventKind,
	afterSeq int64,
	limit int,
	probeHasMore bool,
) ([]protocol.EventRecord, bool, error) {
	query := `
		SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
		       actor_kind, actor_id, kind, visibility, payload_json, created_at
		FROM events
		WHERE attempt_id = ?
		  AND (
		    visibility = 'raw_acp'
		    OR (
		      visibility = 'timeline'
		      AND (
		        kind IN ('acp.compact_done', 'session.rollover', 'session_context_rollover', 'attempt.input_injected')
		        OR (kind = 'queue.updated' AND json_extract(payload_json, '$.consumedInTurn') = 1)
		      )
		    )
		  )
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
	queryLimit := limit
	if probeHasMore {
		queryLimit = limit + 1
	}
	query += `
		ORDER BY seq ASC
		LIMIT ?`
	args = append(args, queryLimit)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := []protocol.EventRecord{}
	for rows.Next() {
		ev, err := scanEventRecord(rows)
		if err != nil {
			return nil, false, err
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	complete := true
	if probeHasMore && len(out) > limit {
		complete = false
		out = out[:limit]
	}
	return out, complete, nil
}

type timelineMessageProbe struct {
	assistantChunk
	Body     string `json:"body"`
	Spoken   string `json:"spoken"`
	Messages []struct {
		Kind string `json:"kind"`
		Text string `json:"text"`
		Body string `json:"body"`
	} `json:"messages"`
}

// populateTimelineAttemptInputIDsTx attaches leading input IDs (from task_context_inputs and
// non-queued task_pending_inputs) to each AttemptView in chronological order while strictly
// excluding mid-turn InTurnInputs so the frontend resolves inp_* reply anchors synchronously on Frame 1.
func populateTimelineAttemptInputIDsTx(ctx context.Context, tx *sql.Tx, resp *protocol.TaskTimelineResponse) error {
	if len(resp.Attempts) == 0 {
		return nil
	}
	idxByAttemptID := make(map[string]int, len(resp.Attempts))
	for i := range resp.Attempts {
		idxByAttemptID[resp.Attempts[i].AttemptID] = i
	}
	excludedInTurn := make(map[string]struct{}, len(resp.InTurnInputs))
	for _, inp := range resp.InTurnInputs {
		if id := strings.TrimSpace(inp.InputID); id != "" {
			excludedInTurn[id] = struct{}{}
		}
	}
	seenPerAttempt := make(map[string]map[string]struct{}, len(resp.Attempts))
	addID := func(attemptID, inputID string) {
		aid := strings.TrimSpace(attemptID)
		iid := strings.TrimSpace(inputID)
		if aid == "" || iid == "" {
			return
		}
		if _, excluded := excludedInTurn[iid]; excluded {
			return
		}
		idx, ok := idxByAttemptID[aid]
		if !ok {
			return
		}
		seen := seenPerAttempt[aid]
		if seen == nil {
			seen = make(map[string]struct{}, 2)
			seenPerAttempt[aid] = seen
		}
		if _, dup := seen[iid]; dup {
			return
		}
		seen[iid] = struct{}{}
		resp.Attempts[idx].InputIDs = append(resp.Attempts[idx].InputIDs, iid)
	}

	ctxRows, err := tx.QueryContext(ctx, `
		SELECT attempt_id, input_id
		FROM task_context_inputs
		WHERE task_id = ? AND attempt_id != ''
		ORDER BY turn_no ASC, created_at ASC
	`, resp.Task.TaskID)
	if err != nil {
		return err
	}
	for ctxRows.Next() {
		var aid, iid string
		if scanErr := ctxRows.Scan(&aid, &iid); scanErr != nil {
			ctxRows.Close()
			return scanErr
		}
		addID(aid, iid)
	}
	if rowsErr := ctxRows.Err(); rowsErr != nil {
		ctxRows.Close()
		return rowsErr
	}
	ctxRows.Close()

	piRows, err := tx.QueryContext(ctx, `
		SELECT dispatched_attempt_id, input_id
		FROM task_pending_inputs
		WHERE task_id = ? AND state != 'queued' AND dispatched_attempt_id IS NOT NULL AND dispatched_attempt_id != ''
		ORDER BY position ASC, created_at ASC
	`, resp.Task.TaskID)
	if err != nil {
		return err
	}
	for piRows.Next() {
		var aid, iid string
		if scanErr := piRows.Scan(&aid, &iid); scanErr != nil {
			piRows.Close()
			return scanErr
		}
		addID(aid, iid)
	}
	if rowsErr := piRows.Err(); rowsErr != nil {
		piRows.Close()
		return rowsErr
	}
	piRows.Close()
	return nil
}

// populateTimelineAttemptReplyKindsTx annotates terminal attempts with AttemptView.ReplyKind
// ("bus_say" | "prose" | "none") so Frame-1 timeline mounts and persisted viewCache snapshots
// fold silent background wakeups, hide empty voice_prewarm shells, and suppress fake child_result
// wakeup rails synchronously without waiting for 2-by-2 historical /raw hydration.
func populateTimelineAttemptReplyKindsTx(ctx context.Context, tx *sql.Tx, resp *protocol.TaskTimelineResponse) error {
	if len(resp.Attempts) == 0 {
		return nil
	}
	isPA := resp.Task.ProjectID == protocol.PAProjectID

	replyEventIDs := make([]string, 0, len(resp.ReplyEventIDs))
	seenEventIDs := make(map[string]struct{}, len(resp.ReplyEventIDs))
	for i := range resp.Attempts {
		att := &resp.Attempts[i]
		if protocol.IsActiveAttemptState(att.State) {
			continue
		}
		if rid := strings.TrimSpace(resp.ReplyEventIDs[att.AttemptID]); rid != "" {
			if _, ok := seenEventIDs[rid]; !ok {
				seenEventIDs[rid] = struct{}{}
				replyEventIDs = append(replyEventIDs, rid)
			}
		}
	}

	sourceByEventID := make(map[string]string, len(replyEventIDs))
	const sqlBatchSize = 200
	for start := 0; start < len(replyEventIDs); start += sqlBatchSize {
		end := min(start+sqlBatchSize, len(replyEventIDs))
		chunk := replyEventIDs[start:end]
		placeholders := strings.TrimRight(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := tx.QueryContext(ctx,
			`SELECT event_id, COALESCE(json_extract(payload_json, '$.source'), '') FROM events WHERE event_id IN (`+placeholders+`)`,
			args...,
		)
		if err != nil {
			return err
		}
		for rows.Next() {
			var eid, src string
			if scanErr := rows.Scan(&eid, &src); scanErr != nil {
				rows.Close()
				return scanErr
			}
			sourceByEventID[eid] = src
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			rows.Close()
			return rowsErr
		}
		rows.Close()
	}

	var needScanIDs []string
	idxByAttemptID := make(map[string]int, len(resp.Attempts))
	for i := range resp.Attempts {
		att := &resp.Attempts[i]
		idxByAttemptID[att.AttemptID] = i
		if protocol.IsActiveAttemptState(att.State) {
			continue
		}
		rid := strings.TrimSpace(resp.ReplyEventIDs[att.AttemptID])
		if rid != "" {
			if sourceByEventID[rid] == "bus_say" {
				att.ReplyKind = protocol.AttemptReplyBusSay
				continue
			}
			if !isPA {
				att.ReplyKind = protocol.AttemptReplyProse
				continue
			}
			// PA turn settled on native Detail prose; check whether an upfront bus_say also occurred.
			att.ReplyKind = protocol.AttemptReplyProse
			needScanIDs = append(needScanIDs, att.AttemptID)
			continue
		}
		needScanIDs = append(needScanIDs, att.AttemptID)
	}

	if len(needScanIDs) == 0 {
		return nil
	}

	hasBusSay := make(map[string]bool, len(needScanIDs))
	hasVisibleOther := make(map[string]bool, len(needScanIDs))
	for start := 0; start < len(needScanIDs); start += sqlBatchSize {
		end := min(start+sqlBatchSize, len(needScanIDs))
		chunk := needScanIDs[start:end]
		placeholders := strings.TrimRight(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, 0, len(chunk)+5)
		for _, id := range chunk {
			args = append(args, id)
		}
		args = append(args,
			string(protocol.EventACPMessageBatch),
			string(protocol.EventACPThoughtBatch),
			string(protocol.EventACPToolCall),
			string(protocol.EventACPCompactDone),
			string(protocol.EventAttemptInputInjected),
		)
		rows, err := tx.QueryContext(ctx,
			`SELECT attempt_id, event_id, kind,
			        CASE WHEN kind = 'acp.message_batch' THEN payload_json ELSE '' END
			 FROM events
			 WHERE attempt_id IN (`+placeholders+`)
			   AND (
			     kind IN (?, ?, ?, ?, ?)
			     OR (kind = 'queue.updated' AND json_extract(payload_json, '$.consumedInTurn') = 1)
			   )
			   AND COALESCE(json_extract(payload_json, '$.late_arrival'), 0) = 0
			 ORDER BY attempt_id ASC, seq ASC`,
			args...,
		)
		if err != nil {
			return err
		}
		var (
			curAid string
			proj   replyProjection
		)
		flushAttempt := func() {
			if curAid == "" {
				return
			}
			if ans := proj.answer(); ans.eventID != "" {
				if ans.isBusSay {
					hasBusSay[curAid] = true
				} else {
					hasVisibleOther[curAid] = true
				}
			}
			proj = replyProjection{}
		}
		for rows.Next() {
			var aid, eventID, kind, raw string
			if scanErr := rows.Scan(&aid, &eventID, &kind, &raw); scanErr != nil {
				rows.Close()
				return scanErr
			}
			if aid != curAid {
				flushAttempt()
				curAid = aid
			}
			if kind == string(protocol.EventAttemptInputInjected) {
				hasVisibleOther[aid] = true
				proj.resetForHumanInput()
				continue
			}
			if kind != string(protocol.EventACPMessageBatch) {
				proj.onWorkBoundary()
				continue
			}
			var probe timelineMessageProbe
			if json.Unmarshal([]byte(raw), &probe) != nil {
				continue
			}
			if probe.Source == "bus_say" {
				det := ""
				if probe.Detail != nil {
					det = *probe.Detail
				}
				if strings.TrimSpace(probe.Text) != "" ||
					strings.TrimSpace(probe.Body) != "" ||
					strings.TrimSpace(det) != "" ||
					strings.TrimSpace(probe.Spoken) != "" {
					hasBusSay[aid] = true
				}
				if probe.Text == "" && probe.Body != "" {
					probe.Text = probe.Body
				}
				proj.append(eventID, probe.assistantChunk)
				continue
			}
			if len(probe.Messages) > 0 {
				proj.flush()
				if !probe.Unsolicited && probe.Phase != protocol.PhaseCommentary {
					for _, m := range probe.Messages {
						if m.Kind == "thought" || m.Kind == "tool_call" || m.Kind == "tool_result" {
							continue
						}
						txt := m.Text
						if txt == "" {
							txt = m.Body
						}
						if strings.TrimSpace(txt) != "" && !isSilentTurnCloseToken(txt) {
							hasVisibleOther[aid] = true
							break
						}
					}
				}
				continue
			}
			if probe.Text == "" && probe.Body != "" {
				probe.Text = probe.Body
			}
			proj.append(eventID, probe.assistantChunk)
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			rows.Close()
			return rowsErr
		}
		rows.Close()
		flushAttempt()
	}

	for _, aid := range needScanIDs {
		idx := idxByAttemptID[aid]
		att := &resp.Attempts[idx]
		if hasBusSay[aid] {
			att.ReplyKind = protocol.AttemptReplyBusSay
		} else if att.ReplyKind == protocol.AttemptReplyProse || hasVisibleOther[aid] {
			att.ReplyKind = protocol.AttemptReplyProse
		} else {
			att.ReplyKind = protocol.AttemptReplyNone
		}
	}
	return nil
}

func isApprovalTerminalState(st protocol.ApprovalState) bool {
	return st == protocol.ApprovalConsumedAllowed ||
		st == protocol.ApprovalConsumedRejected ||
		st == protocol.ApprovalExpired
}

func isNonHumanWakeupAttemptForInline(att *protocol.AttemptView) bool {
	if att.TriggerKind == protocol.TriggerManualImport {
		return false
	}
	if att.TriggerKind == protocol.TriggerChildResult || att.ChildResult != nil || len(att.ChildResults) > 0 {
		return true
	}
	if strings.TrimSpace(att.BusWakeReason) != "" || strings.TrimSpace(att.BusWakeTicketID) != "" {
		return true
	}
	if _, matched := parseBusWakePromptPrefix(att.PromptText); matched {
		return true
	}
	if att.InitiatorActorKind != "" && att.InitiatorActorKind != protocol.ActorHuman {
		return true
	}
	return false
}

// buildFoldedOrHiddenAttemptSet identifies terminal attempts that collapse into SilentPatrolGroup
// or hide as empty voice_prewarm standby shells on initial timeline render, so InlineRecentRaw
// reserves all 6 inline turn slots for visible conversation turns.
func buildFoldedOrHiddenAttemptSet(resp *protocol.TaskTimelineResponse) map[string]bool {
	if len(resp.Attempts) == 0 {
		return nil
	}
	isPA := resp.Task.ProjectID == protocol.PAProjectID

	hasInTurnInput := make(map[string]bool, len(resp.InTurnInputs))
	for _, inp := range resp.InTurnInputs {
		if inp.AttemptID != "" {
			hasInTurnInput[inp.AttemptID] = true
		}
	}
	hasAnyApproval := make(map[string]bool, len(resp.Approvals))
	hasBlockingSilentApproval := make(map[string]bool, len(resp.Approvals))
	for _, ap := range resp.Approvals {
		if ap.AttemptID == "" {
			continue
		}
		hasAnyApproval[ap.AttemptID] = true
		if ap.Kind == protocol.ApprovalACPElicitation || !isApprovalTerminalState(ap.State) {
			hasBlockingSilentApproval[ap.AttemptID] = true
		}
	}
	hasDelivery := make(map[string]bool, len(resp.Deliveries))
	for _, d := range resp.Deliveries {
		if d.AttemptID != "" {
			hasDelivery[d.AttemptID] = true
		}
	}
	hasNonPADelegation := make(map[string]bool)
	if !isPA {
		for _, ev := range resp.Events {
			if ev.AttemptID != "" && ev.Kind == protocol.EventDelegationSent {
				hasNonPADelegation[ev.AttemptID] = true
			}
		}
		for _, ch := range resp.Children {
			if ch.DelegatedByAttemptID != "" {
				hasNonPADelegation[ch.DelegatedByAttemptID] = true
			}
		}
	}

	skip := make(map[string]bool)
	for i := range resp.Attempts {
		att := &resp.Attempts[i]
		if protocol.IsActiveAttemptState(att.State) {
			continue
		}
		hasFolderFiles := att.FolderChanges != nil && len(att.FolderChanges.Files) > 0
		if att.TriggerKind == protocol.TriggerVoicePrewarm {
			if att.ReplyKind == protocol.AttemptReplyNone &&
				strings.TrimSpace(att.PromptText) == "" &&
				att.OutputDeliveryID == "" &&
				!hasFolderFiles &&
				!hasInTurnInput[att.AttemptID] &&
				!hasAnyApproval[att.AttemptID] &&
				!hasDelivery[att.AttemptID] {
				skip[att.AttemptID] = true
			}
			continue
		}
		isSilentFoldedReply := (isPA && att.ReplyKind != protocol.AttemptReplyBusSay) ||
			(!isPA && att.TurnPresenceMode == protocol.TurnPresenceSubscribedWakeup && att.ReplyKind == protocol.AttemptReplyNone)
		if isSilentFoldedReply &&
			att.State == protocol.AttemptSucceeded &&
			isNonHumanWakeupAttemptForInline(att) &&
			att.OutputDeliveryID == "" &&
			!hasFolderFiles &&
			!hasInTurnInput[att.AttemptID] &&
			!hasBlockingSilentApproval[att.AttemptID] &&
			!hasDelivery[att.AttemptID] &&
			!hasNonPADelegation[att.AttemptID] {
			skip[att.AttemptID] = true
		}
	}
	return skip
}

func inlineRecentVisibleAttemptRawTx(ctx context.Context, tx *sql.Tx, resp *protocol.TaskTimelineResponse) error {
	if len(resp.Attempts) == 0 {
		return nil
	}
	skip := buildFoldedOrHiddenAttemptSet(resp)
	selected := make([]protocol.AttemptView, 0, TimelineInlineRecentAttempts)
	for i := len(resp.Attempts) - 1; i >= 0 && len(selected) < TimelineInlineRecentAttempts; i-- {
		att := resp.Attempts[i]
		if skip[att.AttemptID] {
			continue
		}
		selected = append(selected, att)
	}
	if len(selected) == 0 {
		return nil
	}
	resp.RecentAttemptRaw = make(map[string][]protocol.EventRecord, len(selected))
	resp.AttemptRawComplete = make(map[string]bool, len(selected))
	for i := len(selected) - 1; i >= 0; i-- {
		att := selected[i]
		rawEvs, complete, rawErr := listAttemptRawEventsPageTx(ctx, tx, att.AttemptID, nil, 0, TimelineInlineAttemptRawLimit, true)
		if rawErr != nil {
			return rawErr
		}
		resp.RecentAttemptRaw[att.AttemptID] = rawEvs
		resp.AttemptRawComplete[att.AttemptID] = complete
	}
	return nil
}
