package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

// RecordAgentAuthEvent persists minimal, non-sensitive agent.auth_updated lifecycle metadata
// to SQLite events. Active authorization URLs, device user codes, credentials, and raw
// diagnostics are strictly excluded from persistent history.
func (s *Store) RecordAgentAuthEvent(ctx context.Context, machineID string, view protocol.AgentAuthSessionView) (protocol.EventRecord, error) {
	now := time.Now().UnixMilli()
	payload := map[string]any{
		"sessionId": view.SessionID,
		"machineId": machineID,
		"adapter":   string(view.Adapter),
		"status":    string(view.Status),
		"version":   view.Version,
		"updatedAt": view.UpdatedAt,
	}

	var emitted protocol.EventRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		ev, err := insertEventTx(ctx, tx, eventInsert{
			StreamID:   "global",
			ActorKind:  protocol.ActorRunner,
			ActorID:    "runner:" + machineID,
			Kind:       protocol.EventAgentAuthUpdated,
			Visibility: protocol.VisibilityTimeline,
			Payload:    payload,
			CreatedAt:  now,
		})
		if err != nil {
			return err
		}
		emitted = ev
		return nil
	})
	return emitted, err
}
