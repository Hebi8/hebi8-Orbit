package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	// ErrPasskeyAlreadyEnrolled is returned when attempting enrollment without a replace-authorized setup token.
	ErrPasskeyAlreadyEnrolled = errors.New("passkey already enrolled")
	// ErrPasskeySetupTokenInvalid is returned when a setup token is missing, unknown, expired, or already used.
	ErrPasskeySetupTokenInvalid = errors.New("invalid or expired passkey setup token")
	// ErrPasskeyNotEnrolled is returned when verifying an assertion with no enrolled Passkey.
	ErrPasskeyNotEnrolled = errors.New("passkey not enrolled")
	// ErrPasskeyCredentialMismatch is returned when an assertion credential ID does not match the enrolled Passkey.
	ErrPasskeyCredentialMismatch = errors.New("passkey credential mismatch")
	// ErrPasskeySignCountRollback is returned when a non-zero authenticator signCount does not strictly advance.
	ErrPasskeySignCountRollback = errors.New("passkey signCount rollback detected")
)

// PasskeyCredential represents the single enrolled owner ES256 WebAuthn Passkey.
type PasskeyCredential struct {
	CredID    string
	PublicKey []byte
	SignCount uint32
	RPID      string
	Origin    string
	CreatedAt int64
	UpdatedAt int64
}

// EnrollPasskeyParams supplies parameters for atomic Passkey enrollment/rotation.
type EnrollPasskeyParams struct {
	SetupTokenHash string
	CredID         string
	PublicKey      []byte
	SignCount      uint32
	RPID           string
	Origin         string
	NowMs          int64
}

// GetPasskeyCredential returns the enrolled Passkey credential, or (nil, nil) if none is enrolled.
func (s *Store) GetPasskeyCredential(ctx context.Context) (*PasskeyCredential, error) {
	var c PasskeyCredential
	var signCount int64
	err := s.ro.QueryRowContext(ctx, `
		SELECT cred_id, public_key, sign_count, rp_id, origin, created_at, updated_at
		FROM passkey_credential
		WHERE id = 1
	`).Scan(&c.CredID, &c.PublicKey, &signCount, &c.RPID, &c.Origin, &c.CreatedAt, &c.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.SignCount = uint32(signCount)
	return &c, nil
}

// CreatePasskeySetupToken stores a hashed one-time setup token for CLI-initiated Passkey enrollment/replacement.
func (s *Store) CreatePasskeySetupToken(ctx context.Context, tokenHash string, allowReplace bool, expiresAtMs int64) error {
	tokenHash = strings.TrimSpace(tokenHash)
	if tokenHash == "" {
		return fmt.Errorf("%w: tokenHash is required", ErrInvalidInput)
	}
	nowMs := time.Now().UnixMilli()
	if expiresAtMs <= nowMs {
		return fmt.Errorf("%w: expiresAtMs must be in the future", ErrInvalidInput)
	}
	allowInt := 0
	if allowReplace {
		allowInt = 1
	}
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM passkey_setup_tokens WHERE expires_at <= ?`, nowMs); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO passkey_setup_tokens (token_hash, allow_replace, expires_at, created_at)
			VALUES (?, ?, ?, ?)
		`, tokenHash, allowInt, expiresAtMs, nowMs)
		return err
	})
}

// CheckPasskeySetupToken validates (without burning) whether tokenHash is currently active and whether it allows replacing an enrolled credential.
func (s *Store) CheckPasskeySetupToken(ctx context.Context, tokenHash string, nowMs int64) (valid bool, allowReplace bool, err error) {
	tokenHash = strings.TrimSpace(tokenHash)
	if tokenHash == "" {
		return false, false, nil
	}
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	var allowInt int
	var exp int64
	err = s.ro.QueryRowContext(ctx, `
		SELECT allow_replace, expires_at
		FROM passkey_setup_tokens
		WHERE token_hash = ?
	`, tokenHash).Scan(&allowInt, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	if exp <= nowMs {
		return false, false, nil
	}
	return true, allowInt != 0, nil
}

// EnrollPasskeyCredential atomically validates/burns the optional setup token and stores the Passkey credential.
// When SetupTokenHash is empty (first-time enrollment by an authenticated full human operator), it fails with
// ErrPasskeyAlreadyEnrolled if a credential already exists.
func (s *Store) EnrollPasskeyCredential(ctx context.Context, p EnrollPasskeyParams) error {
	p.CredID = strings.TrimSpace(p.CredID)
	p.RPID = strings.TrimSpace(p.RPID)
	p.Origin = strings.TrimSpace(p.Origin)
	p.SetupTokenHash = strings.TrimSpace(p.SetupTokenHash)
	if p.CredID == "" || len(p.PublicKey) != 65 || p.RPID == "" || p.Origin == "" {
		return fmt.Errorf("%w: invalid passkey credential fields", ErrInvalidInput)
	}
	nowMs := p.NowMs
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}

	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var existing int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM passkey_credential WHERE id = 1`).Scan(&existing); err != nil {
			return err
		}
		if p.SetupTokenHash != "" {
			var allowInt int
			var exp int64
			err := tx.QueryRowContext(ctx, `
				SELECT allow_replace, expires_at
				FROM passkey_setup_tokens
				WHERE token_hash = ?
			`, p.SetupTokenHash).Scan(&allowInt, &exp)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && exp <= nowMs) {
				if err == nil {
					_, _ = tx.ExecContext(ctx, `DELETE FROM passkey_setup_tokens WHERE token_hash = ?`, p.SetupTokenHash)
				}
				return ErrPasskeySetupTokenInvalid
			}
			if err != nil {
				return err
			}
			if existing > 0 && allowInt == 0 {
				return ErrPasskeyAlreadyEnrolled
			}
			// Burn the one-time setup token atomically in the same transaction.
			if _, err := tx.ExecContext(ctx, `DELETE FROM passkey_setup_tokens WHERE token_hash = ?`, p.SetupTokenHash); err != nil {
				return err
			}
		} else if existing > 0 {
			return ErrPasskeyAlreadyEnrolled
		}

		_, err := tx.ExecContext(ctx, `
			INSERT INTO passkey_credential (id, cred_id, public_key, sign_count, rp_id, origin, created_at, updated_at)
			VALUES (1, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				cred_id = excluded.cred_id,
				public_key = excluded.public_key,
				sign_count = excluded.sign_count,
				rp_id = excluded.rp_id,
				origin = excluded.origin,
				updated_at = excluded.updated_at
		`, p.CredID, p.PublicKey, int64(p.SignCount), p.RPID, p.Origin, nowMs, nowMs)
		return err
	})
}

// VerifyAndAdvancePasskeySignCount atomically checks credID and signCount rollback protection and persists newCount.
// Synced passkeys (e.g. iCloud Keychain) with old == 0 && new == 0 are allowed.
func (s *Store) VerifyAndAdvancePasskeySignCount(ctx context.Context, credID string, newCount uint32, nowMs int64) error {
	if nowMs <= 0 {
		nowMs = time.Now().UnixMilli()
	}
	return s.WithWriteTx(ctx, func(tx *sql.Tx) error {
		var storedCredID string
		var oldCount int64
		err := tx.QueryRowContext(ctx, `
			SELECT cred_id, sign_count
			FROM passkey_credential
			WHERE id = 1
		`).Scan(&storedCredID, &oldCount)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrPasskeyNotEnrolled
		}
		if err != nil {
			return err
		}
		if storedCredID != credID {
			return ErrPasskeyCredentialMismatch
		}
		if oldCount > 0 && int64(newCount) <= oldCount {
			return ErrPasskeySignCountRollback
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE passkey_credential
			SET sign_count = ?, updated_at = ?
			WHERE id = 1
		`, int64(newCount), nowMs)
		return err
	})
}
