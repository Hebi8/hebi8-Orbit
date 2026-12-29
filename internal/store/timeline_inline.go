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
