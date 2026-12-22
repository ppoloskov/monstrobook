package audible

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"monstrobook/internal/ids"

	_ "modernc.org/sqlite"
)

const storeSchema = `
CREATE TABLE IF NOT EXISTS user_settings (
  user_id TEXT PRIMARY KEY,
  enabled INTEGER NOT NULL DEFAULT 1,
  interval_minutes INTEGER NOT NULL DEFAULT 0,
  pull_timeout_seconds INTEGER NOT NULL DEFAULT 3,
  last_sync_at INTEGER,
  last_result TEXT,
  updated_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS accounts (
  id TEXT PRIMARY KEY,
  user_id TEXT NOT NULL,
  label TEXT NOT NULL,
  marketplace TEXT NOT NULL,
  credentials BLOB NOT NULL,
  enabled INTEGER NOT NULL DEFAULT 1,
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
  account_id TEXT NOT NULL,
  asin TEXT NOT NULL,
  acr TEXT NOT NULL,
  PRIMARY KEY (account_id, asin)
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
	Label       string `json:"label"`
	Serial      string `json:"serial"`
	Verifier    string `json:"verifier"`
}

func (p pendingLogin) String() string { return "pendingLogin{redacted}" }

// userSettings is the per-user Audible master switch and schedule.
type userSettings struct {
	UserID             string
	Enabled            bool
	IntervalMinutes    int
	PullTimeoutSeconds int
	LastSyncAt         int64
	LastResult         SyncResult
}

// Account is one linked Audible login. Credentials stay in the sidecar store.
type Account struct {
	ID          string
	UserID      string
	Label       string
	Marketplace string
	Enabled     bool
	LastSyncAt  int64
	LastResult  SyncResult
	Credentials credentials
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
	if err := migrateStore(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.ExecContext(context.Background(), storeSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init audible store: %w", err)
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

func (s *store) saveSettings(ctx context.Context, st userSettings) error {
	result, err := json.Marshal(st.LastResult)
	if err != nil {
		return err
	}
	enabled := 0
	if st.Enabled {
		enabled = 1
	}
	timeout := st.PullTimeoutSeconds
	if timeout <= 0 {
		timeout = defaultPullTimeout
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO user_settings(user_id, enabled, interval_minutes, pull_timeout_seconds, last_sync_at, last_result, updated_at)
VALUES(?,?,?,?,?,?,?)
ON CONFLICT(user_id) DO UPDATE SET enabled=excluded.enabled, interval_minutes=excluded.interval_minutes,
pull_timeout_seconds=excluded.pull_timeout_seconds, last_sync_at=excluded.last_sync_at, last_result=excluded.last_result, updated_at=excluded.updated_at`,
		st.UserID, enabled, st.IntervalMinutes, timeout, nullMillis(st.LastSyncAt), string(result), time.Now().UnixMilli())
	return err
}

func (s *store) loadSettings(ctx context.Context, userID string) (userSettings, error) {
	st := userSettings{UserID: userID, Enabled: true, IntervalMinutes: defaultInterval, PullTimeoutSeconds: defaultPullTimeout}
	var enabled int
	var last sql.NullInt64
	var result sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT enabled, interval_minutes, pull_timeout_seconds, last_sync_at, last_result FROM user_settings WHERE user_id = ?`, userID).
		Scan(&enabled, &st.IntervalMinutes, &st.PullTimeoutSeconds, &last, &result)
	if err == sql.ErrNoRows {
		return st, nil
	}
	if err != nil {
		return userSettings{}, err
	}
	st.Enabled = enabled == 1
	if st.PullTimeoutSeconds <= 0 {
		st.PullTimeoutSeconds = defaultPullTimeout
	}
	if last.Valid {
		st.LastSyncAt = last.Int64
	}
	if result.Valid && result.String != "" {
		_ = json.Unmarshal([]byte(result.String), &st.LastResult)
	}
	return st, nil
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
	if acc.ID == "" {
		id, err := ids.New()
		if err != nil {
			return err
		}
		acc.ID = id
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO accounts(id, user_id, label, marketplace, credentials, enabled, last_sync_at, last_result, created_at, updated_at)
VALUES(?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(id) DO UPDATE SET label=excluded.label, marketplace=excluded.marketplace, credentials=excluded.credentials,
enabled=excluded.enabled, last_sync_at=excluded.last_sync_at, last_result=excluded.last_result, updated_at=excluded.updated_at`,
		acc.ID, acc.UserID, acc.Label, acc.Marketplace, blob, enabled, nullMillis(acc.LastSyncAt), string(result), now, now)
	return err
}

func (s *store) scanAccount(blob []byte, acc *Account, enabled int, last sql.NullInt64, result sql.NullString) error {
	plain, err := decrypt(s.key, blob)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(plain, &acc.Credentials); err != nil {
		return err
	}
	acc.Enabled = enabled == 1
	if last.Valid {
		acc.LastSyncAt = last.Int64
	}
	if result.Valid && result.String != "" {
		_ = json.Unmarshal([]byte(result.String), &acc.LastResult)
	}
	return nil
}

func (s *store) loadAccount(ctx context.Context, userID, accountID string) (Account, bool, error) {
	var acc Account
	var blob []byte
	var enabled int
	var last sql.NullInt64
	var result sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT id, user_id, label, marketplace, credentials, enabled, last_sync_at, last_result FROM accounts WHERE id = ? AND user_id = ?`, accountID, userID).
		Scan(&acc.ID, &acc.UserID, &acc.Label, &acc.Marketplace, &blob, &enabled, &last, &result)
	if err == sql.ErrNoRows {
		return Account{}, false, nil
	}
	if err != nil {
		return Account{}, false, err
	}
	if err := s.scanAccount(blob, &acc, enabled, last, result); err != nil {
		return Account{}, false, err
	}
	return acc, true, nil
}

func (s *store) listAccounts(ctx context.Context, userID string) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, user_id, label, marketplace, credentials, enabled, last_sync_at, last_result FROM accounts WHERE user_id = ? ORDER BY created_at, id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var acc Account
		var blob []byte
		var enabled int
		var last sql.NullInt64
		var result sql.NullString
		if err := rows.Scan(&acc.ID, &acc.UserID, &acc.Label, &acc.Marketplace, &blob, &enabled, &last, &result); err != nil {
			return nil, err
		}
		if err := s.scanAccount(blob, &acc, enabled, last, result); err != nil {
			return nil, err
		}
		out = append(out, acc)
	}
	return out, rows.Err()
}

func (s *store) deleteAccount(ctx context.Context, userID, accountID string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM acr_cache WHERE account_id = ?`, accountID); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM accounts WHERE id = ? AND user_id = ?`, accountID, userID)
	return err
}

func (s *store) deleteUser(ctx context.Context, userID string) error {
	accounts, err := s.listAccounts(ctx, userID)
	if err != nil {
		return err
	}
	for _, acc := range accounts {
		if err := s.deleteAccount(ctx, userID, acc.ID); err != nil {
			return err
		}
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM pending WHERE user_id = ?`, userID)
	return err
}

func (s *store) listDueUsers(ctx context.Context) ([]userSettings, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT user_id FROM user_settings WHERE enabled = 1 AND interval_minutes > 0`)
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
	out := make([]userSettings, 0, len(ids))
	for _, id := range ids {
		st, err := s.loadSettings(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, nil
}

func (s *store) cachedACR(ctx context.Context, accountID, asin string) (string, error) {
	var acr string
	err := s.db.QueryRowContext(ctx, `SELECT acr FROM acr_cache WHERE account_id = ? AND asin = ?`, accountID, asin).Scan(&acr)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return acr, err
}

func (s *store) ownersOf(ctx context.Context, userID, asin string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT c.account_id FROM acr_cache c JOIN accounts a ON a.id = c.account_id WHERE a.user_id = ? AND c.asin = ?`, userID, asin)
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
	return ids, rows.Err()
}

func (s *store) putACR(ctx context.Context, accountID, asin, acr string) error {
	if acr == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO acr_cache(account_id, asin, acr) VALUES(?,?,?)
ON CONFLICT(account_id, asin) DO UPDATE SET acr=excluded.acr`, accountID, asin, acr)
	return err
}

func tableColumns(db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.QueryContext(context.Background(), `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	have := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return nil, err
		}
		have[name] = true
	}
	return have, rows.Err()
}

// migrateStore upgrades a single-account sidecar to linked accounts.
func migrateStore(db *sql.DB) error {
	have, err := tableColumns(db, "accounts")
	if err != nil {
		return fmt.Errorf("inspect audible accounts: %w", err)
	}
	if len(have) == 0 || have["id"] {
		return migrateACR(db)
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
	acrCols, err := tableColumns(db, "acr_cache")
	if err != nil {
		return err
	}
	legacyACR := acrCols["user_id"]
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`ALTER TABLE accounts RENAME TO accounts_legacy`); err != nil {
		return fmt.Errorf("rename legacy audible accounts: %w", err)
	}
	if _, err := tx.Exec(storeSchema); err != nil {
		return fmt.Errorf("create multi-account audible schema: %w", err)
	}
	rows, err := tx.Query(`SELECT user_id, marketplace, credentials, enabled, interval_minutes, pull_timeout_seconds, last_sync_at, last_result, created_at, updated_at FROM accounts_legacy`)
	if err != nil {
		return err
	}
	type legacy struct {
		userID, marketplace string
		cred                []byte
		enabled, interval   int
		timeout             int
		last                sql.NullInt64
		result              sql.NullString
		created, updated    int64
	}
	var old []legacy
	for rows.Next() {
		var row legacy
		if err := rows.Scan(&row.userID, &row.marketplace, &row.cred, &row.enabled, &row.interval, &row.timeout, &row.last, &row.result, &row.created, &row.updated); err != nil {
			_ = rows.Close()
			return err
		}
		old = append(old, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if legacyACR {
		if _, err := tx.Exec(`ALTER TABLE acr_cache RENAME TO acr_cache_legacy`); err != nil {
			return err
		}
		if _, err := tx.Exec(`CREATE TABLE acr_cache (account_id TEXT NOT NULL, asin TEXT NOT NULL, acr TEXT NOT NULL, PRIMARY KEY (account_id, asin))`); err != nil {
			return err
		}
	}
	for _, row := range old {
		id, err := ids.New()
		if err != nil {
			return err
		}
		label := strings.ToUpper(row.marketplace)
		if _, err := tx.Exec(`INSERT INTO user_settings(user_id, enabled, interval_minutes, pull_timeout_seconds, last_sync_at, last_result, updated_at) VALUES(?,?,?,?,?,?,?)`,
			row.userID, row.enabled, row.interval, row.timeout, row.last, row.result, row.updated); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO accounts(id, user_id, label, marketplace, credentials, enabled, last_sync_at, last_result, created_at, updated_at) VALUES(?,?,?,?,?,?,?,?,?,?)`,
			id, row.userID, label, row.marketplace, row.cred, row.enabled, row.last, row.result, row.created, row.updated); err != nil {
			return err
		}
		if legacyACR {
			if _, err := tx.Exec(`INSERT INTO acr_cache(account_id, asin, acr) SELECT ?, asin, acr FROM acr_cache_legacy WHERE user_id = ?`, id, row.userID); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(`DROP TABLE accounts_legacy`); err != nil {
		return err
	}
	if legacyACR {
		if _, err := tx.Exec(`DROP TABLE acr_cache_legacy`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func migrateACR(db *sql.DB) error {
	have, err := tableColumns(db, "acr_cache")
	if err != nil || len(have) == 0 || have["account_id"] {
		return err
	}
	if _, err := db.ExecContext(context.Background(), `ALTER TABLE acr_cache RENAME TO acr_cache_legacy`); err != nil {
		return err
	}
	if _, err := db.ExecContext(context.Background(), `CREATE TABLE acr_cache (account_id TEXT NOT NULL, asin TEXT NOT NULL, acr TEXT NOT NULL, PRIMARY KEY (account_id, asin))`); err != nil {
		return err
	}
	_, err = db.ExecContext(context.Background(), `DROP TABLE acr_cache_legacy`)
	return err
}

func nullMillis(v int64) any {
	if v == 0 {
		return nil
	}
	return v
}

func defaultLabel(marketplace, label string) string {
	label = strings.TrimSpace(label)
	if label == "" {
		return strings.ToUpper(marketplace)
	}
	if len(label) > 64 {
		return label[:64]
	}
	return label
}
