package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/martinezsaweczko/telegram-download-golang/internal/secretbox"
)

// maxAccountKeyLen matches telegram_sessions.account_key.
const maxAccountKeyLen = 64

// ErrSessionNotFound reports that no session is stored for the account.
// The Telegram adapter maps it to gotd's session.ErrNotFound.
var ErrSessionNotFound = errors.New("telegram session not found")

// SessionStoreConfig configures NewSessionStore.
type SessionStoreConfig struct {
	DB *sql.DB
	// Box encrypts the session; its version is stored as key_version.
	Box *secretbox.Box
	// AccountKey names the account, at most 64 characters. It is part of
	// the associated data, so a session copied to another account's row
	// fails to decrypt.
	AccountKey string
}

// SessionStore keeps one Telegram session, encrypted, per account key. The
// session is a credential for the whole account: it never appears in logs
// or errors.
//
// The key_version column only helps find rows sealed under an old key during
// a rotation. Load ignores it and trusts the version byte inside the
// ciphertext, which is authenticated.
//
// Accepted risk: someone with write access to the database can roll the row
// back to an older ciphertext of the same account. It still authenticates,
// because the associated data binds a ciphertext to its account, not to a
// point in time. The worst outcome is a stale session that Telegram rejects,
// which forces a new login; that attacker could delete the row anyway.
type SessionStore struct {
	db         *sql.DB
	box        *secretbox.Box
	accountKey string
	ad         []byte
}

// NewSessionStore validates cfg and returns a store.
func NewSessionStore(cfg SessionStoreConfig) (*SessionStore, error) {
	switch {
	case cfg.DB == nil:
		return nil, errors.New("session store: DB is required")
	case cfg.Box == nil:
		return nil, errors.New("session store: encryption box is required")
	case cfg.AccountKey == "" || len(cfg.AccountKey) > maxAccountKeyLen:
		return nil, fmt.Errorf("session store: account key must be 1 to %d characters", maxAccountKeyLen)
	}
	return &SessionStore{
		db:         cfg.DB,
		box:        cfg.Box,
		accountKey: cfg.AccountKey,
		ad:         sessionAssociatedData(cfg.AccountKey),
	}, nil
}

// sessionAssociatedData binds a sealed session to its purpose and row.
func sessionAssociatedData(accountKey string) []byte {
	return []byte("telegram-session:" + accountKey)
}

// Load returns the decrypted session, or ErrSessionNotFound. A row that
// fails to authenticate returns an error matching secretbox.ErrAuthentication
// (wrong key or tampered row) or secretbox.ErrUnknownVersion.
func (s *SessionStore) Load(ctx context.Context) ([]byte, error) {
	var sealed []byte
	err := s.db.QueryRowContext(ctx,
		"SELECT ciphertext FROM telegram_sessions WHERE account_key = ?", s.accountKey,
	).Scan(&sealed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrSessionNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("loading telegram session: %w", err)
	}
	data, err := s.box.Open(sealed, s.ad)
	if err != nil {
		return nil, fmt.Errorf("decrypting telegram session: %w", err)
	}
	return data, nil
}

// Store encrypts data and inserts or replaces the account's session.
func (s *SessionStore) Store(ctx context.Context, data []byte) error {
	sealed := s.box.Seal(data, s.ad)
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO telegram_sessions (account_key, ciphertext, key_version)
		VALUES (?, ?, ?) AS new
		ON DUPLICATE KEY UPDATE ciphertext = new.ciphertext, key_version = new.key_version`,
		s.accountKey, sealed, s.box.Version(),
	)
	if err != nil {
		return fmt.Errorf("storing telegram session: %w", err)
	}
	return nil
}
