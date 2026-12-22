package audible

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

const storeSchema = `
CREATE TABLE IF NOT EXISTS accounts (
  user_id TEXT PRIMARY KEY,
  marketplace TEXT NOT NULL,
  credentials BLOB NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
  interval_minutes INTEGER NOT NULL DEFAULT 0,
  pull_timeout_seconds INTEGER NOT NULL DEFAULT 3,
  last_sync_at INTEGER,
  last_result TEXT,
  created_at INTEGER NOT NULL,
  updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS pending (
  user_id TEXT PRIMARY KEY,
  payload BLOB NOT NULL,
  expires_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS acr_cache (
  user_id TEXT NOT NULL,
  asin TEXT NOT NULL,
  acr TEXT NOT NULL,
  PRIMARY KEY (user_id, asin)
);
`

// credentials is the secret half of a linked Audible account. String redacts it.
type credentials struct {
	AccessToken      string `json:"accessToken"`
	RefreshToken     string `json:"refreshToken"`
	ExpiresAt        int64  `json:"expiresAt"`
	ADPToken         string `json:"adpToken"`
	DevicePrivateKey string `json:"devicePrivateKey"`
	DeviceSerial     string `json:"deviceSerial"`
}

func (c credentials) String() string { return "credentials{redacted}" }

type pendingLogin struct {
	Marketplace string `json:"marketplace"`
	Serial      string `json:"serial"`
	Verifier    string `json:"verifier"`
}

func (p pendingLogin) String() string { return "pendingLogin{redacted}" }

// Account is the non-secret view of a user's Audible link.
type Account struct {
	UserID             string
	Marketplace        string
	Enabled            bool
	IntervalMinutes    int
	PullTimeoutSeconds int
	LastSyncAt         int64
	LastResult         SyncResult
	Credentials        credentials
}

// SyncResult is the last completed sync, stored without secrets.
type SyncResult struct {
	Pulled    int    `json:"pulled"`
	Pushed    int    `json:"pushed"`
	Skipped   int    `json:"skipped"`
	Unmatched int    `json:"unmatched"`
	Failed    int    `json:"failed"`
	Error     string `json:"error,omitempty"`
	At        int64  `json:"at,omitempty"`
}

type store struct {
	db  *sql.DB
	key []byte
}

func openStore(path string, secret []byte) (*store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("audible store directory: %w", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open audible store: %w", err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(context.Background(), storeSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init audible store: %w", err)
	}
	if err := migrateStore(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil && !os.IsNotExist(err) {
		_ = db.Close()
		return nil, fmt.Errorf("chmod audible store: %w", err)
	}
	return &store{db: db, key: deriveKey(secret)}, nil
}

func (s *store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *store) putPending(ctx context.Context, userID string, pending pendingLogin, expiresAt int64) error {
	raw, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	blob, err := encrypt(s.key, raw)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO pending(user_id, payload, expires_at) VALUES(?,?,?)
ON CONFLICT(user_id) DO UPDATE SET payload=excluded.payload, expires_at=excluded.expires_at`, userID, blob, expiresAt)
	return err
}

func (s *store) takePending(ctx context.Context, userID string, now int64) (pendingLogin, error) {
	var blob []byte
	var expires int64
	err := s.db.QueryRowContext(ctx, `SELECT payload, expires_at FROM pending WHERE user_id = ?`, userID).Scan(&blob, &expires)
	if err == sql.ErrNoRows {
		return pendingLogin{}, fmt.Errorf("no Audible login is in progress")
	}
	if err != nil {
		return pendingLogin{}, err
	}
	_, _ = s.db.ExecContext(ctx, `DELETE FROM pending WHERE user_id = ?`, userID)
	if expires < now {
		return pendingLogin{}, fmt.Errorf("Audible login expired; start connect again")
	}
	plain, err := decrypt(s.key, blob)
	if err != nil {
		return pendingLogin{}, err
	}
	var pending pendingLogin
	if err := json.Unmarshal(plain, &pending); err != nil {
		return pendingLogin{}, err
	}
	return pending, nil
}

func (s *store) saveAccount(ctx context.Context, acc Account) error {
	raw, err := json.Marshal(acc.Credentials)
	if err != nil {
		return err
	}
	blob, err := encrypt(s.key, raw)
	if err != nil {
		return err
	}
	result, err := json.Marshal(acc.LastResult)
	if err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	enabled := 0
	if acc.Enabled {
		enabled = 1
	}
	timeout := acc.PullTimeoutSeconds
	if timeout <= 0 {
		timeout = defaultPullTimeout
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO accounts(user_id, marketplace, credentials, enabled, interval_minutes, pull_timeout_seconds, last_sync_at, last_result, created_at, updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(user_id) DO UPDATE SET marketplace=excluded.marketplace, credentials=excluded.credentials, enabled=excluded.enabled,
interval_minutes=excluded.interval_minutes, pull_timeout_seconds=excluded.pull_timeout_seconds, last_sync_at=excluded.last_sync_at, last_result=excluded.last_result, updated_at=excluded.updated_at`,
		acc.UserID, acc.Marketplace, blob, enabled, acc.IntervalMinutes, timeout, nullMillis(acc.LastSyncAt), string(result), now, now)
	return err
}

func (s *store) loadAccount(ctx context.Context, userID string) (Account, bool, error) {
	var acc Account
	var blob []byte
	var enabled int
	var last sql.NullInt64
	var result sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT marketplace, credentials, enabled, interval_minutes, pull_timeout_seconds, last_sync_at, last_result FROM accounts WHERE user_id = ?`, userID).
		Scan(&acc.Marketplace, &blob, &enabled, &acc.IntervalMinutes, &acc.PullTimeoutSeconds, &last, &result)
	if err == sql.ErrNoRows {
		return Account{}, false, nil
	}
	if err != nil {
		return Account{}, false, err
	}
	plain, err := decrypt(s.key, blob)
	if err != nil {
		return Account{}, false, err
	}
	if err := json.Unmarshal(plain, &acc.Credentials); err != nil {
		return Account{}, false, err
	}
	acc.UserID = userID
	acc.Enabled = enabled == 1
	if acc.PullTimeoutSeconds <= 0 {
		acc.PullTimeoutSeconds = defaultPullTimeout
	}
	if last.Valid {
		acc.LastSyncAt = last.Int64
	}
	if result.Valid && result.String != "" {
		_ = json.Unmarshal([]byte(result.String), &acc.LastResult)
	}
	return acc, true, nil
}

func (s *store) deleteAccount(ctx context.Context, userID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM accounts WHERE user_id = ?`, userID); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM pending WHERE user_id = ?`, userID); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM acr_cache WHERE user_id = ?`, userID)
	return err
}

func (s *store) listEnabled(ctx context.Context) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT user_id FROM accounts WHERE enabled = 1 AND interval_minutes > 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]Account, 0, len(ids))
	for _, id := range ids {
		acc, ok, err := s.loadAccount(ctx, id)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, acc)
		}
	}
	return out, nil
}

func (s *store) cachedACR(ctx context.Context, userID, asin string) (string, error) {
	var acr string
	err := s.db.QueryRowContext(ctx, `SELECT acr FROM acr_cache WHERE user_id = ? AND asin = ?`, userID, asin).Scan(&acr)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return acr, err
}

func (s *store) putACR(ctx context.Context, userID, asin, acr string) error {
	if acr == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO acr_cache(user_id, asin, acr) VALUES(?,?,?)
ON CONFLICT(user_id, asin) DO UPDATE SET acr=excluded.acr`, userID, asin, acr)
	return err
}

// migrateStore keeps older sidecar files readable. CREATE TABLE IF NOT EXISTS
// does not change an existing table, so new columns would be added here.
func migrateStore(db *sql.DB) error {
	rows, err := db.QueryContext(context.Background(), `PRAGMA table_info(accounts)`)
	if err != nil {
		return fmt.Errorf("inspect audible accounts: %w", err)
	}
	defer rows.Close()
	have := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return err
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !have["interval_minutes"] {
		if _, err := db.ExecContext(context.Background(), `ALTER TABLE accounts ADD COLUMN interval_minutes INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("migrate audible interval: %w", err)
		}
	}
	if !have["pull_timeout_seconds"] {
		if _, err := db.ExecContext(context.Background(), `ALTER TABLE accounts ADD COLUMN pull_timeout_seconds INTEGER NOT NULL DEFAULT 3`); err != nil {
			return fmt.Errorf("migrate audible pull timeout: %w", err)
		}
	}
	return nil
}

func nullMillis(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}
