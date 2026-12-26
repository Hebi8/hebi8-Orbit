package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"strings"
	"time"
)

// PutBlobRecord registers a content-addressed blob in delivery_blobs with ref_count = 0.
// Delivery references increment ref_count once per distinct delivery sha256 inside CreateManualImportDelivery.
func (s *Store) PutBlobRecord(ctx context.Context, sha256Hex string, sizeBytes int64, storagePath string) error {
	now := time.Now().UnixMilli()
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO delivery_blobs (sha256, size_bytes, storage_path, ref_count, created_at)
			VALUES (?, ?, ?, 0, ?)
			ON CONFLICT(sha256) DO NOTHING
		`, sha256Hex, sizeBytes, storagePath, now)
		return err
	})
}

// BlobRecord holds a row from delivery_blobs.
type BlobRecord struct {
	SHA256      string
	SizeBytes   int64
	StoragePath string
	RefCount    int
	CreatedAt   int64
}

// GetBlobRecord looks up a blob by sha256.
func (s *Store) GetBlobRecord(ctx context.Context, sha256Hex string) (BlobRecord, error) {
	var b BlobRecord
	err := s.ro.QueryRowContext(ctx, `
		SELECT sha256, size_bytes, storage_path, ref_count, created_at
		FROM delivery_blobs WHERE sha256 = ?
	`, sha256Hex).Scan(&b.SHA256, &b.SizeBytes, &b.StoragePath, &b.RefCount, &b.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return b, ErrNotFound
	}
	return b, err
}

// MaxEventSeq returns the current highest committed sequence number in events.
func (s *Store) MaxEventSeq(ctx context.Context) (int64, error) {
	var maxSeq int64
	err := s.ro.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events`).Scan(&maxSeq)
	return maxSeq, err
}

// ListEventsPage returns one ascending page of committed non-raw events with seq > afterSeq
// (and seq <= upToSeq when upToSeq > 0), enabling unbounded gapless WebSocket replay & tailing.
func (s *Store) ListEventsPage(ctx context.Context, afterSeq, upToSeq int64, limit int) ([]protocol.EventRecord, error) {
	return s.ListEventsPageWithWatched(ctx, afterSeq, upToSeq, limit, nil)
}

// ListEventsPageWithWatched returns one ascending page of committed events with seq > afterSeq
// (and seq <= upToSeq when upToSeq > 0): all non-raw events, acp.usage, acp.commands_update,
// in-place bus_say editOf revisions (so cross-attempt edits on completed turns reach WS live/replay
// without watching full attempt history), plus live raw_acp streaming frames for any attemptId
// explicitly listed in watchedAttemptIDs.
func (s *Store) ListEventsPageWithWatched(
	ctx context.Context,
	afterSeq, upToSeq int64,
	limit int,
	watchedAttemptIDs []string,
) ([]protocol.EventRecord, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}

	const busSayEditPredicate = `(kind = 'acp.message_batch' AND json_extract(payload_json, '$.source') = 'bus_say' AND COALESCE(json_extract(payload_json, '$.editOf'), '') != '')`

	var b strings.Builder
	b.WriteString(`
		SELECT seq, event_id, stream_id, project_id, task_id, attempt_id,
		       actor_kind, actor_id, kind, visibility, payload_json, created_at
		FROM events
		WHERE seq > ?`)
	args := make([]any, 0, len(watchedAttemptIDs)+4)
	args = append(args, afterSeq)
	if upToSeq > 0 {
		b.WriteString(` AND seq <= ?`)
		args = append(args, upToSeq)
	}
	if len(watchedAttemptIDs) == 0 {
		b.WriteString(` AND (visibility != 'raw_acp' OR kind IN ('acp.usage', 'acp.commands_update') OR ` + busSayEditPredicate + `)`)
	} else {
		placeholders := make([]string, len(watchedAttemptIDs))
		for i, aid := range watchedAttemptIDs {
			placeholders[i] = "?"
			args = append(args, aid)
		}
		b.WriteString(` AND (visibility != 'raw_acp' OR kind IN ('acp.usage', 'acp.commands_update') OR ` + busSayEditPredicate + ` OR (visibility = 'raw_acp' AND attempt_id IN (`)
		b.WriteString(strings.Join(placeholders, ","))
		b.WriteString(`) AND kind IN ('acp.message_batch', 'acp.thought_batch', 'acp.tool_call', 'acp.tool_call_update')))`)
	}
	b.WriteString(`
		ORDER BY seq ASC
		LIMIT ?`)
	args = append(args, limit)

	rows, err := s.ro.QueryContext(ctx, b.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var events []protocol.EventRecord
	for rows.Next() {
		ev, err := scanEventRecord(rows)
		if err != nil {
			return nil, err
		}
		events = append(events, ev)
	}
	return events, rows.Err()
}

type eventInsert struct {
	EventID    string
	StreamID   string
	ProjectID  string
	TaskID     string
	AttemptID  string
	ActorKind  protocol.ActorKind
	ActorID    string
	Kind       protocol.EventKind
	Visibility protocol.EventVisibility
	Payload    map[string]any
	CreatedAt  int64
}

func insertEventTx(ctx context.Context, tx *sql.Tx, e eventInsert) (protocol.EventRecord, error) {
	if e.EventID == "" {
		e.EventID = newID("evt")
	}
	if e.CreatedAt == 0 {
		e.CreatedAt = time.Now().UnixMilli()
	}
	if e.Payload == nil {
		e.Payload = map[string]any{}
	}
	payloadBytes, err := json.Marshal(e.Payload)
	if err != nil {
		return protocol.EventRecord{}, err
	}
	var pid, tid, aid any
	if e.ProjectID != "" {
		pid = e.ProjectID
	}
	if e.TaskID != "" {
		tid = e.TaskID
	}
	if e.AttemptID != "" {
		aid = e.AttemptID
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO events (
			event_id, stream_id, project_id, task_id, attempt_id,
			actor_kind, actor_id, kind, visibility, payload_json, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, e.EventID, e.StreamID, pid, tid, aid,
		string(e.ActorKind), e.ActorID, string(e.Kind), string(e.Visibility),
		string(payloadBytes), e.CreatedAt)
	if err != nil {
		return protocol.EventRecord{}, fmt.Errorf("insert event %s: %w", e.Kind, err)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return protocol.EventRecord{}, err
	}
	return protocol.EventRecord{
		Seq:        seq,
		EventID:    e.EventID,
		StreamID:   e.StreamID,
		ProjectID:  e.ProjectID,
		TaskID:     e.TaskID,
		AttemptID:  e.AttemptID,
		ActorKind:  e.ActorKind,
		ActorID:    e.ActorID,
		Kind:       e.Kind,
		Visibility: e.Visibility,
		Payload:    e.Payload,
		CreatedAt:  e.CreatedAt,
	}, nil
}

// AppendEventParams describes a non-task event persisted to SQLite events for /ws/client delivery.
type AppendEventParams struct {
	EventID    string
	StreamID   string
	ProjectID  string
	TaskID     string
	AttemptID  string
	ActorKind  protocol.ActorKind
	ActorID    string
	Kind       protocol.EventKind
	Visibility protocol.EventVisibility
	Payload    map[string]any
	CreatedAt  int64
}

// AppendEvent inserts a single event into the SQLite events table inside a write transaction.
func (s *Store) AppendEvent(ctx context.Context, p AppendEventParams) (protocol.EventRecord, error) {
	if p.Visibility == "" {
		p.Visibility = protocol.VisibilityAudit
	}
	if p.ActorKind == "" {
		p.ActorKind = protocol.ActorSystem
	}
	var out protocol.EventRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		rec, txErr := insertEventTx(ctx, tx, eventInsert{
			EventID:    p.EventID,
			StreamID:   p.StreamID,
			ProjectID:  p.ProjectID,
			TaskID:     p.TaskID,
			AttemptID:  p.AttemptID,
			ActorKind:  p.ActorKind,
			ActorID:    p.ActorID,
			Kind:       p.Kind,
			Visibility: p.Visibility,
			Payload:    p.Payload,
			CreatedAt:  p.CreatedAt,
		})
		if txErr != nil {
			return txErr
		}
		out = rec
		return nil
	})
	return out, err
}

// AppendGlobalEvent inserts a global event into events and returns the committed record with seq.
func (s *Store) AppendGlobalEvent(ctx context.Context, kind protocol.EventKind, actorKind protocol.ActorKind, actorID string, payload map[string]any) (protocol.EventRecord, error) {
	if actorKind == "" {
		actorKind = protocol.ActorSystem
	}
	if strings.TrimSpace(actorID) == "" {
		actorID = string(actorKind)
	}
	var ev protocol.EventRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var txErr error
		ev, txErr = insertEventTx(ctx, tx, eventInsert{
			StreamID:   "global",
			ActorKind:  actorKind,
			ActorID:    actorID,
			Kind:       kind,
			Visibility: protocol.VisibilityTimeline,
			Payload:    payload,
			CreatedAt:  time.Now().UnixMilli(),
		})
		return txErr
	})
	return ev, err
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
