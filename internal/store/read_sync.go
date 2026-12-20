package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// MarkTasksSeenResult reports the monotonically merged seen watermarks and optional WS broadcast event.
type MarkTasksSeenResult struct {
	Response protocol.MarkTasksSeenResponse
	Event    *protocol.EventRecord
}

// MarkTasksSeen monotonically advances tasks.seen_ready_version = MAX(seen_ready_version, MIN(candidate, ready_version))
// inside a single BEGIN IMMEDIATE transaction without bumping ready_version or updated_at.
// Emits a single EventTasksSeenUpdated ("task.seen_updated") on stream "global" when one or more rows advance.
func (s *Store) MarkTasksSeen(ctx context.Context, entries []protocol.SeenTaskSyncEntry, actorID string) (MarkTasksSeenResult, error) {
	out := MarkTasksSeenResult{
		Response: protocol.MarkTasksSeenResponse{
			SeenTasks: map[string]int64{},
		},
	}
	if len(entries) == 0 {
		return out, nil
	}
	dedup := make(map[string]int64, len(entries))
	order := make([]string, 0, len(entries))
	for _, e := range entries {
		tid := strings.TrimSpace(e.TaskID)
		if tid == "" || e.ReadyVersion <= 0 {
			continue
		}
		if prev, ok := dedup[tid]; !ok {
			dedup[tid] = e.ReadyVersion
			order = append(order, tid)
		} else if e.ReadyVersion > prev {
			dedup[tid] = e.ReadyVersion
		}
	}
	if len(order) == 0 {
		return out, nil
	}
	if strings.TrimSpace(actorID) == "" {
		actorID = "human"
	}
	now := time.Now().UnixMilli()

	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var updated []protocol.SeenTaskSyncEntry
		for _, tid := range order {
			cand := dedup[tid]
			var readyVer, seenVer int64
			err := tx.QueryRowContext(ctx, `
				SELECT ready_version, seen_ready_version FROM tasks WHERE task_id = ?
			`, tid).Scan(&readyVer, &seenVer)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			clamped := cand
			if clamped > readyVer {
				clamped = readyVer
			}
			if clamped > seenVer {
				if _, err := tx.ExecContext(ctx, `
					UPDATE tasks SET seen_ready_version = ? WHERE task_id = ? AND seen_ready_version < ?
				`, clamped, tid, clamped); err != nil {
					return err
				}
				seenVer = clamped
				updated = append(updated, protocol.SeenTaskSyncEntry{
					TaskID:       tid,
					ReadyVersion: seenVer,
				})
			}
			if seenVer > 0 {
				out.Response.SeenTasks[tid] = seenVer
			}
		}
		out.Response.Updated = updated
		if len(updated) > 0 {
			rawEntries := make([]map[string]any, 0, len(updated))
			for _, u := range updated {
				rawEntries = append(rawEntries, map[string]any{
					"taskId":       u.TaskID,
					"readyVersion": u.ReadyVersion,
				})
			}
			ev, err := insertEventTx(ctx, tx, eventInsert{
				StreamID:   "global",
				ActorKind:  protocol.ActorHuman,
				ActorID:    actorID,
				Kind:       protocol.EventTasksSeenUpdated,
				Visibility: protocol.VisibilityTimeline,
				Payload: map[string]any{
					"entries": rawEntries,
				},
				CreatedAt: now,
			})
			if err != nil {
				return err
			}
			out.Event = &ev
		}
		return nil
	})
	return out, err
}

func loadWorkspaceSeenTasksTx(ctx context.Context, tx *sql.Tx) (map[string]int64, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT task_id, MIN(seen_ready_version, ready_version)
		FROM tasks
		WHERE seen_ready_version > 0
		ORDER BY updated_at DESC
		LIMIT 4000
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var tid string
		var ver int64
		if err := rows.Scan(&tid, &ver); err != nil {
			return nil, err
		}
		if tid != "" && ver > 0 {
			out[tid] = ver
		}
	}
	return out, rows.Err()
}
