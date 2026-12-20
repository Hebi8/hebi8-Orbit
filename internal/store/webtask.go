package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// No agent_sessions FK: provider threads can outlive a runner. Keep this
// queue inside the Hub's existing transaction and handover boundary.
const webTasksDDL = `CREATE TABLE IF NOT EXISTS web_tasks (
 id TEXT PRIMARY KEY, version INTEGER NOT NULL, active INTEGER NOT NULL,
 updated_at INTEGER NOT NULL, body TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS web_tasks_active ON web_tasks(active,updated_at);`

type WebTaskRecord struct {
	protocol.WebTask
	Binding   string
	AnswerID  string
	Reviewed  string
	LastCard  string
	Attempted []string
	// Persist intent before a remote click. An interrupted write is never
	// automatically retried; the next observation reconciles the provider UI.
	InFlight string
}

func (r WebTaskRecord) Live() bool {
	return r.Phase == "starting" || r.Phase == "running" || r.Phase == "waiting"
}
func (s *Store) WebTask(ctx context.Context, id string) (WebTaskRecord, error) {
	var r WebTaskRecord
	var b string
	err := s.ro.QueryRowContext(ctx, "SELECT body FROM web_tasks WHERE id=?", id).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, err
	}
	err = json.Unmarshal([]byte(b), &r)
	return r, err
}
func (s *Store) WebTasks(ctx context.Context, activeOnly bool) ([]WebTaskRecord, error) {
	q := "SELECT body FROM web_tasks"
	if activeOnly {
		q += " WHERE active=1"
	}
	rows, err := s.ro.QueryContext(ctx, q+" ORDER BY updated_at DESC,id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []WebTaskRecord
	for rows.Next() {
		var raw string
		if err = rows.Scan(&raw); err != nil {
			return nil, err
		}
		var r WebTaskRecord
		if err = json.Unmarshal([]byte(raw), &r); err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	return list, rows.Err()
}
func (s *Store) SaveWebTask(ctx context.Context, r *WebTaskRecord) error {
	next := *r
	next.Version++
	next.UpdatedAt = time.Now().UnixMilli()
	b, err := json.Marshal(next)
	if err != nil {
		return err
	}
	active := next.Live() || next.Archive == "pending"
	err = s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var result sql.Result
		var err error
		if r.Version == 0 {
			result, err = tx.ExecContext(ctx, "INSERT INTO web_tasks(id,version,active,updated_at,body) VALUES(?,?,?,?,?) ON CONFLICT(id) DO NOTHING", r.ID, next.Version, active, next.UpdatedAt, string(b))
		} else {
			result, err = tx.ExecContext(ctx, "UPDATE web_tasks SET version=?,active=?,updated_at=?,body=? WHERE id=? AND version=?", next.Version, active, next.UpdatedAt, string(b), r.ID, r.Version)
		}
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrConflict
		}
		return nil
	})
	if err == nil {
		*r = next
	}
	return err
}
