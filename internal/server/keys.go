package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
)

// apiKey is an agent API credential. Each key is one requester: requests,
// grants and reservations are bound to it.
type apiKey struct {
	ID         int64
	Name       string
	CreatedAt  time.Time
	LastUsedAt time.Time
	RevokedAt  time.Time
}

func (k *apiKey) requesterID() string { return fmt.Sprintf("key:%d", k.ID) }

// keyTokenPrefix marks gh-gate API keys so they are recognizable in files and
// secret scanners.
const keyTokenPrefix = "ghgate_"

func validKeyName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, c := range name {
		if unicode.IsControl(c) {
			return false
		}
	}
	return true
}

// createKey stores a new key and returns it with its token. Only the token's
// hash is stored, so the token cannot be shown again.
func (s *Server) createKey(ctx context.Context, name string) (*apiKey, string, error) {
	name = strings.TrimSpace(name)
	if !validKeyName(name) {
		return nil, "", errf(400, "key name must be 1 to 64 characters without control characters")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, "", err
	}
	defer tx.Rollback()
	// Names label requesters in the UI. They stay unique after revocation so
	// a replacement key cannot be mistaken for the revoked one.
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM api_keys WHERE name = ?`, name).Scan(&n); err != nil {
		return nil, "", err
	}
	if n > 0 {
		return nil, "", errf(400, "a key named %q already exists or existed", name)
	}
	token := keyTokenPrefix + randomToken()
	now := s.now()
	res, err := tx.ExecContext(ctx, `INSERT INTO api_keys (name, token_hash, created_at) VALUES (?, ?, ?)`, name, hashToken(token), now.Unix())
	if err != nil {
		return nil, "", err
	}
	id, _ := res.LastInsertId()
	s.logEvent(ctx, tx, 0, 0, "key created", fmt.Sprintf("#%d %s", id, name))
	if err := tx.Commit(); err != nil {
		return nil, "", err
	}
	return &apiKey{ID: id, Name: name, CreatedAt: now}, token, nil
}

// revokeKey revokes a key and its unexpired grants.
func (s *Server) revokeKey(ctx context.Context, id int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now().Unix()
	res, err := tx.ExecContext(ctx, `UPDATE api_keys SET revoked_at = ? WHERE id = ? AND revoked_at = 0`, now, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNotFound
	}
	if _, err := tx.ExecContext(ctx, `UPDATE grants SET revoked_at = ? WHERE requester_id = ? AND revoked_at = 0 AND expires_at > ?`, now, fmt.Sprintf("key:%d", id), now); err != nil {
		return err
	}
	s.logEvent(ctx, tx, 0, 0, "key revoked", fmt.Sprintf("#%d and its grants", id))
	return tx.Commit()
}

// keyByToken returns the active key with token and records its use.
func (s *Server) keyByToken(ctx context.Context, token string) (*apiKey, error) {
	var k apiKey
	var used int64
	err := s.db.QueryRowContext(ctx, `SELECT id, name, last_used_at FROM api_keys WHERE token_hash = ? AND revoked_at = 0`, hashToken(token)).Scan(&k.ID, &k.Name, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errf(401, "the API key is not valid or was revoked")
	}
	if err != nil {
		return nil, err
	}
	// Polling clients call often; the write is limited to once a minute.
	if now := s.now().Unix(); now-used >= 60 {
		s.db.ExecContext(ctx, `UPDATE api_keys SET last_used_at = ? WHERE id = ? AND last_used_at <= ?`, now, k.ID, now-60)
	}
	return &k, nil
}

// keyActive reports whether requesterID names an API key that is not
// revoked. Network identities used before API keys never are.
func keyActive(ctx context.Context, q querier, requesterID string) (bool, error) {
	id, ok := strings.CutPrefix(requesterID, "key:")
	if !ok {
		return false, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT 1 FROM api_keys WHERE id = ? AND revoked_at = 0`, id)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	found := rows.Next()
	return found, rows.Err()
}

func (s *Server) listKeys(ctx context.Context, where string, args ...any) ([]*apiKey, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, created_at, last_used_at, revoked_at FROM api_keys WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*apiKey
	for rows.Next() {
		var k apiKey
		var created, used, revoked int64
		if err := rows.Scan(&k.ID, &k.Name, &created, &used, &revoked); err != nil {
			return nil, err
		}
		k.CreatedAt = time.Unix(created, 0)
		if used != 0 {
			k.LastUsedAt = time.Unix(used, 0)
		}
		if revoked != 0 {
			k.RevokedAt = time.Unix(revoked, 0)
		}
		out = append(out, &k)
	}
	return out, rows.Err()
}
