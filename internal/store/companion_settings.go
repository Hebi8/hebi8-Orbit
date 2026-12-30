package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-Orbit/internal/protocol"
)

const (
	companionSettingsKey           = "companion_settings"
	maxCompanionDisplayNameRunes   = 32
	maxCompanionWakeBatchThreshold = 20
)

// ErrInvalidAvatarBlob indicates an invalid or nonexistent SHA-256 avatar blob reference.
var ErrInvalidAvatarBlob = errors.New("invalid avatar blob")

// NormalizeCompanionDisplayName trims surrounding whitespace, collapses internal control
// characters and whitespace runs, truncates to 32 runes, and falls back to "Hebi8" when empty.
func NormalizeCompanionDisplayName(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	prevSpace := false
	for _, r := range raw {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			if b.Len() > 0 && !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		b.WriteRune(r)
		prevSpace = false
	}
	s := strings.TrimSpace(b.String())
	if utf8.RuneCountInString(s) > maxCompanionDisplayNameRunes {
		s = strings.TrimSpace(string([]rune(s)[:maxCompanionDisplayNameRunes]))
	}
	if s == "" {
		return protocol.DefaultCompanionDisplayName
	}
	return s
}

func isLowercaseSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func normalizeCompanionSettingsView(v protocol.CompanionSettingsView) protocol.CompanionSettingsView {
	v.DisplayName = NormalizeCompanionDisplayName(v.DisplayName)
	v.AvatarSha256 = strings.TrimSpace(v.AvatarSha256)
	if v.AvatarSha256 != "" && !isLowercaseSHA256Hex(v.AvatarSha256) {
		v.AvatarSha256 = ""
	}
	if v.WakeBatchThreshold <= 0 {
		v.WakeBatchThreshold = protocol.DefaultCompanionWakeBatchThreshold
	} else if v.WakeBatchThreshold > maxCompanionWakeBatchThreshold {
		v.WakeBatchThreshold = maxCompanionWakeBatchThreshold
	}
	return v
}

func loadCompanionSettingsTx(ctx context.Context, tx *sql.Tx) (protocol.CompanionSettingsView, error) {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value_json FROM hub_settings WHERE key = ?`, companionSettingsKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return normalizeCompanionSettingsView(protocol.CompanionSettingsView{DisplayName: protocol.DefaultCompanionDisplayName}), nil
	}
	if err != nil {
		return protocol.CompanionSettingsView{}, err
	}
	var view protocol.CompanionSettingsView
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &view); err != nil {
			return protocol.CompanionSettingsView{}, err
		}
	}
	return normalizeCompanionSettingsView(view), nil
}

// GetCompanionSettings returns Hub-managed companion identity settings stored in hub_settings.
func (s *Store) GetCompanionSettings(ctx context.Context) (protocol.CompanionSettingsView, error) {
	raw, ok, err := s.GetHubSetting(ctx, companionSettingsKey)
	if err != nil {
		return protocol.CompanionSettingsView{}, err
	}
	var view protocol.CompanionSettingsView
	if ok && strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &view); err != nil {
			return protocol.CompanionSettingsView{}, err
		}
	}
	return normalizeCompanionSettingsView(view), nil
}

// UpdateCompanionSettings atomically updates companion_settings inside a BEGIN IMMEDIATE write
// transaction, validates optional avatarSha256 against delivery_blobs, maintains blob ref_count,
// and emits EventCompanionSettingsChanged on stream "global".
func (s *Store) UpdateCompanionSettings(
	ctx context.Context,
	actorID string,
	req protocol.UpdateCompanionSettingsRequest,
) (protocol.CompanionSettingsView, protocol.EventRecord, error) {
	actor := strings.TrimSpace(actorID)
	if actor == "" {
		actor = "human"
	}
	now := time.Now().UnixMilli()
	var updated protocol.CompanionSettingsView
	var ev protocol.EventRecord
	err := s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		cur, err := loadCompanionSettingsTx(ctx, tx)
		if err != nil {
			return err
		}
		prevAvatar := cur.AvatarSha256

		if req.DisplayName != nil {
			cur.DisplayName = NormalizeCompanionDisplayName(*req.DisplayName)
		}
		if req.AvatarSha256 != nil {
			sha := *req.AvatarSha256
			if sha == "" {
				cur.AvatarSha256 = ""
			} else {
				if !isLowercaseSHA256Hex(sha) {
					return fmt.Errorf("%w: avatarSha256 must be 64 lowercase hex characters", ErrInvalidAvatarBlob)
				}
				var exists int
				err := tx.QueryRowContext(ctx, `SELECT 1 FROM delivery_blobs WHERE sha256 = ?`, sha).Scan(&exists)
				if errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("%w: blob %s does not exist", ErrInvalidAvatarBlob, sha)
				}
				if err != nil {
					return err
				}
				cur.AvatarSha256 = sha
			}
		}
		if req.WakeBatchThreshold != nil {
			if *req.WakeBatchThreshold < 1 || *req.WakeBatchThreshold > maxCompanionWakeBatchThreshold {
				return fmt.Errorf("%w: wakeBatchThreshold must be between 1 and %d", ErrInvalidInput, maxCompanionWakeBatchThreshold)
			}
			cur.WakeBatchThreshold = *req.WakeBatchThreshold
		}
		cur = normalizeCompanionSettingsView(cur)

		if cur.AvatarSha256 != prevAvatar {
			if prevAvatar != "" {
				if _, err := tx.ExecContext(ctx, `UPDATE delivery_blobs SET ref_count = MAX(0, ref_count - 1) WHERE sha256 = ?`, prevAvatar); err != nil {
					return err
				}
			}
			if cur.AvatarSha256 != "" {
				if _, err := tx.ExecContext(ctx, `UPDATE delivery_blobs SET ref_count = ref_count + 1 WHERE sha256 = ?`, cur.AvatarSha256); err != nil {
					return err
				}
			}
		}

		raw, err := json.Marshal(cur)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO hub_settings (key, value_json, updated_at)
			VALUES (?, ?, ?)
			ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at
		`, companionSettingsKey, string(raw), now); err != nil {
			return err
		}

		ev, err = insertEventTx(ctx, tx, eventInsert{
			StreamID:   "global",
			ActorKind:  protocol.ActorHuman,
			ActorID:    actor,
			Kind:       protocol.EventCompanionSettingsChanged,
			Visibility: protocol.VisibilityTimeline,
			Payload: map[string]any{
				"displayName":        cur.DisplayName,
				"avatarSha256":       cur.AvatarSha256,
				"wakeBatchThreshold": cur.WakeBatchThreshold,
			},
			CreatedAt: now,
		})
		if err != nil {
			return err
		}
		updated = cur
		return nil
	})
	return updated, ev, err
}
