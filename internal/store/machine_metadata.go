package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
	"strings"
	"time"
)

// UpdateMachineMetadata updates display_alias, role, allowed_roots_json, and/or ssh_alias on a machine.
func (s *Store) UpdateMachineMetadata(ctx context.Context, machineID string, req protocol.UpdateMachineRequest, actorID string) (protocol.EventRecord, error) {
	now := time.Now().UnixMilli()
	var ev protocol.EventRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		removedSet, err := loadRemovedMachinesSetTx(ctx, tx)
		if err != nil {
			return err
		}
		if removedSet[machineID] {
			return fmt.Errorf("%w: machine %s", ErrNotFound, machineID)
		}
		var curAlias, curRole, curRootsJSON string
		var curSSHAlias sql.NullString
		err = tx.QueryRowContext(ctx, `
			SELECT display_alias, role, allowed_roots_json, ssh_alias FROM machines WHERE machine_id = ?
		`, machineID).Scan(&curAlias, &curRole, &curRootsJSON, &curSSHAlias)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: machine %s", ErrNotFound, machineID)
		}
		if err != nil {
			return err
		}
		if req.DisplayAlias != nil {
			curAlias = strings.TrimSpace(*req.DisplayAlias)
		}
		if req.Role != nil {
			if !req.Role.IsValid() {
				return fmt.Errorf("%w: invalid machine role %q", ErrInvalidInput, *req.Role)
			}
			curRole = string(*req.Role)
		}
		if req.AllowedRoots != nil {
			cleaned := make([]string, 0, len(req.AllowedRoots))
			seen := map[string]bool{}
			for _, r := range req.AllowedRoots {
				t := strings.TrimSpace(r)
				if t == "" || seen[t] {
					continue
				}
				seen[t] = true
				cleaned = append(cleaned, t)
			}
			b, err := json.Marshal(cleaned)
			if err != nil {
				return err
			}
			curRootsJSON = string(b)
		}
		if req.SSHAlias != nil {
			curSSHAlias = sql.NullString{String: strings.TrimSpace(*req.SSHAlias), Valid: true}
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE machines
			SET display_alias = ?, role = ?, allowed_roots_json = ?, ssh_alias = ?, updated_at = ?
			WHERE machine_id = ?
		`, curAlias, curRole, curRootsJSON, curSSHAlias, now, machineID); err != nil {
			return err
		}
		if curSSHAlias.Valid {
			_, _ = tx.ExecContext(ctx, `UPDATE registry_machines SET role = ?, ssh_alias = ? WHERE machine_id = ?`, curRole, curSSHAlias.String, machineID)
		} else {
			_, _ = tx.ExecContext(ctx, `UPDATE registry_machines SET role = ? WHERE machine_id = ?`, curRole, machineID)
		}
		payload := map[string]any{
			"machineId":    machineID,
			"displayAlias": curAlias,
			"role":         curRole,
		}
		if curSSHAlias.Valid {
			payload["sshAlias"] = curSSHAlias.String
		}
		var err2 error
		ev, err2 = insertEventTx(ctx, tx, eventInsert{
			StreamID:   "global",
			ActorKind:  protocol.ActorHuman,
			ActorID:    actorID,
			Kind:       protocol.EventMachineStateChanged,
			Visibility: protocol.VisibilityTimeline,
			Payload:    payload,
			CreatedAt:  now,
		})
		return err2
	})
	return ev, err
}

// UpdateMachineOS persists self-reported OS (e.g. "darwin", "linux") reported in runner.hello.
func (s *Store) UpdateMachineOS(ctx context.Context, machineID, osName string) error {
	osName = strings.TrimSpace(osName)
	if machineID == "" || osName == "" {
		return nil
	}
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE machines SET os_name = ? WHERE machine_id = ?`, osName, machineID)
		return err
	})
}

// GetMachineAllowedRoots returns any custom allowed roots saved for a machine.
func (s *Store) GetMachineAllowedRoots(ctx context.Context, machineID string) []string {
	var raw string
	if err := s.ro.QueryRowContext(ctx, `SELECT allowed_roots_json FROM machines WHERE machine_id = ?`, machineID).Scan(&raw); err != nil {
		return nil
	}
	var roots []string
	_ = json.Unmarshal([]byte(raw), &roots)
	return roots
}
