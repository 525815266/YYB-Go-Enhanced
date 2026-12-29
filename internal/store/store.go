package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"yyb_go/internal/qbbrowser"

	_ "modernc.org/sqlite"
)

var ErrQQBrowserBridgeDowngrade = errors.New("QQBrowser standalone authorization cannot be replaced by a browser token push")

const schema = `
CREATE TABLE IF NOT EXISTS wechat_accounts (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    openid          TEXT    NOT NULL UNIQUE,
    uin             INTEGER,
    alias           TEXT,
    nickname        TEXT,
    remark          TEXT,
    avatar          TEXT,
    user_info       TEXT,
    login_buffer    TEXT    NOT NULL,
    credentials     TEXT,
    status          TEXT,
    last_checked_at INTEGER,
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_wxacc_uin ON wechat_accounts(uin);

CREATE TABLE IF NOT EXISTS sessions (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    wechat_account_id INTEGER NOT NULL REFERENCES wechat_accounts(id) ON DELETE CASCADE,
    uin               INTEGER,
    tcp_proxy         TEXT    NOT NULL DEFAULT '',
    session_blob      TEXT    NOT NULL,
    expires_at        INTEGER NOT NULL,
    created_at        INTEGER NOT NULL,
    updated_at        INTEGER NOT NULL,
    UNIQUE(wechat_account_id, tcp_proxy)
);
CREATE INDEX IF NOT EXISTS idx_sessions_expires ON sessions(expires_at);

CREATE TABLE IF NOT EXISTS features (
    code        INTEGER PRIMARY KEY,
    name        TEXT    NOT NULL UNIQUE,
    description TEXT,
    enabled     INTEGER NOT NULL DEFAULT 1
);

CREATE TABLE IF NOT EXISTS account_script_jobs (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    account_id    INTEGER NOT NULL REFERENCES wechat_accounts(id) ON DELETE CASCADE,
    script_key    TEXT    NOT NULL,
    ql_cron_id    INTEGER NOT NULL,
    schedule      TEXT    NOT NULL,
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL,
    UNIQUE(account_id, script_key)
);
CREATE INDEX IF NOT EXISTS idx_account_script_jobs_account ON account_script_jobs(account_id);

CREATE TABLE IF NOT EXISTS account_push_settings (
    account_id     INTEGER PRIMARY KEY REFERENCES wechat_accounts(id) ON DELETE CASCADE,
    channel        TEXT    NOT NULL DEFAULT 'none',
    token_env_name TEXT    NOT NULL DEFAULT '',
    topic_env_name TEXT    NOT NULL DEFAULT '',
    created_at     INTEGER NOT NULL,
    updated_at     INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS proxy_provider_profiles (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    name       TEXT    NOT NULL UNIQUE,
    provider   TEXT    NOT NULL DEFAULT 'ipzan',
    proxy_type TEXT    NOT NULL DEFAULT 'http',
    api_url    TEXT    NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS account_proxy_settings (
    account_id             INTEGER PRIMARY KEY REFERENCES wechat_accounts(id) ON DELETE CASCADE,
    mode                   TEXT    NOT NULL DEFAULT 'direct',
    proxy_type             TEXT    NOT NULL DEFAULT 'http',
    static_proxy           TEXT    NOT NULL DEFAULT '',
    api_url                TEXT    NOT NULL DEFAULT '',
    provider_profile_id    INTEGER,
    region_code            TEXT    NOT NULL DEFAULT '',
    region_province        TEXT    NOT NULL DEFAULT '',
    region_city            TEXT    NOT NULL DEFAULT '',
    refresh_ahead_seconds  INTEGER NOT NULL DEFAULT 300,
    protocol_proxy_mode    TEXT    NOT NULL DEFAULT 'account',
    created_at             INTEGER NOT NULL,
    updated_at             INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS app_settings (
    key        TEXT PRIMARY KEY,
    value      TEXT NOT NULL,
    updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS account_circuit_settings (
    account_id INTEGER PRIMARY KEY REFERENCES wechat_accounts(id) ON DELETE CASCADE,
    enabled INTEGER NOT NULL CHECK(enabled IN (0,1))
);

CREATE TABLE IF NOT EXISTS account_links (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    token_hash      TEXT    NOT NULL UNIQUE,
    kind            TEXT    NOT NULL,
    account_id      INTEGER NOT NULL REFERENCES wechat_accounts(id) ON DELETE CASCADE,
    owner_user_id   INTEGER,
    expected_openid TEXT    NOT NULL DEFAULT '',
    token_ciphertext TEXT   NOT NULL DEFAULT '',
    target_product TEXT    NOT NULL DEFAULT '',
    switch_confirmed INTEGER NOT NULL DEFAULT 0,
    allow_multi_channel INTEGER NOT NULL DEFAULT 0,
    scan_proxy_profile_id INTEGER,
    multi_primary_id INTEGER REFERENCES wechat_accounts(id) ON DELETE CASCADE,
    expires_at      INTEGER NOT NULL,
    used_at         INTEGER,
    revoked_at      INTEGER,
    created_at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_account_links_expires ON account_links(expires_at);
CREATE TABLE IF NOT EXISTS account_link_scans (
    link_id INTEGER NOT NULL REFERENCES account_links(id) ON DELETE CASCADE,
    product TEXT NOT NULL,
    account_id INTEGER NOT NULL REFERENCES wechat_accounts(id) ON DELETE CASCADE,
    PRIMARY KEY(link_id, product)
);
`

var defaultFeatures = []Feature{
	{Code: 1001, Name: "getCode", Description: stringPtr("wx.login code"), Enabled: true},
	{Code: 1002, Name: "getPhoneNumber", Description: stringPtr("取手机号"), Enabled: true},
	{Code: 1003, Name: "operateWxData", Description: stringPtr("通用云函数代理"), Enabled: true},
}

type DB struct {
	sql *sql.DB
}

type WechatAccount struct {
	ID             int64          `json:"id"`
	OpenID         string         `json:"openid"`
	UIN            *int64         `json:"uin,omitempty"`
	Alias          *string        `json:"alias,omitempty"`
	Nickname       *string        `json:"nickname,omitempty"`
	Remark         *string        `json:"remark,omitempty"`
	Avatar         *string        `json:"avatar,omitempty"`
	UserInfo       map[string]any `json:"user_info,omitempty"`
	LoginBuffer    string         `json:"login_buffer,omitempty"`
	Credentials    map[string]any `json:"credentials,omitempty"`
	Status         *string        `json:"status,omitempty"`
	LastCheckedAt  *int64         `json:"last_checked_at,omitempty"`
	FleetPrimaryID *int64         `json:"fleet_primary_id,omitempty"`
	CreatedAt      int64          `json:"created_at"`
	UpdatedAt      int64          `json:"updated_at"`
	credentialJSON sql.NullString
}

type AccountHeartbeat struct {
	Connected       bool  `json:"connected"`
	IntervalSeconds int64 `json:"interval_seconds"`
	LastPingAt      int64 `json:"last_ping_at,omitempty"`
	NextPingAt      int64 `json:"next_ping_at,omitempty"`
}

// FleetWarning identifies only the affected visible channel, never its profile.
type FleetWarning struct {
	ID             int64  `json:"id"`
	ScanProduct    string `json:"scan_product"`
	ProtocolHealth string `json:"protocol_health,omitempty"`
	RenewalHealth  string `json:"renewal_health,omitempty"`
}

type AccountPublic struct {
	ScanProduct            string            `json:"scan_product"`
	FleetPrimaryID         *int64            `json:"fleet_primary_id"`
	ID                     int64             `json:"id"`
	OpenID                 string            `json:"openid"`
	ChannelOpenID          string            `json:"channel_openid,omitempty"`
	UIN                    *int64            `json:"uin"`
	Alias                  *string           `json:"alias"`
	Nickname               *string           `json:"nickname"`
	Remark                 *string           `json:"remark"`
	Avatar                 *string           `json:"avatar"`
	Status                 *string           `json:"status"`
	RefreshTokenObservedAt *int64            `json:"refresh_token_observed_at,omitempty"`
	CredentialExpiresAt    *int64            `json:"credential_expires_at,omitempty"`
	CredentialExpiresIn    int64             `json:"credential_expires_in,omitempty"`
	RescanRecommended      bool              `json:"rescan_recommended"`
	ProtocolHealth         string            `json:"protocol_health,omitempty"`
	RenewalHealth          string            `json:"renewal_health,omitempty"`
	FleetWarnings          []FleetWarning    `json:"fleet_warnings,omitempty"`
	Heartbeat              *AccountHeartbeat `json:"heartbeat,omitempty"`
	LastCheckedAt          *int64            `json:"last_checked_at"`
	CreatedAt              int64             `json:"created_at"`
	UpdatedAt              int64             `json:"updated_at"`
}

type SessionRow struct {
	ID              int64
	WechatAccountID int64
	UIN             *int64
	TCPProxy        string
	SessionBlob     map[string]any
	ExpiresAt       int64
	CreatedAt       int64
	UpdatedAt       int64
	blobJSON        string
}

type Feature struct {
	Code        int     `json:"code"`
	Name        string  `json:"name"`
	Description *string `json:"description"`
	Enabled     bool    `json:"enabled"`
}

func Open(path string) (*DB, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err = db.ExecContext(ctx, "PRAGMA busy_timeout=5000"); err != nil {
		_ = db.Close()
		return nil, err
	}
	if path != ":memory:" {
		_, _ = db.ExecContext(ctx, "PRAGMA journal_mode=WAL")
	}
	_, _ = db.ExecContext(ctx, "PRAGMA synchronous=NORMAL")
	_, _ = db.ExecContext(ctx, "PRAGMA foreign_keys=ON")
	if err = migrateSessionsTable(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err = db.ExecContext(ctx, schema); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err = migrateAccountRemark(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err = migrateAccountProxySettings(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err = migrateAccountLinks(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err = migrateAccountFleet(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	out := &DB{sql: db}
	if err = out.EnsureDefaultFeatures(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return out, nil
}

func migrateAccountLinks(ctx context.Context, db *sql.DB) error {
	for _, column := range []struct{ name, definition string }{
		{"token_ciphertext", "TEXT NOT NULL DEFAULT ''"},
		{"revoked_at", "INTEGER"},
		{"target_product", "TEXT NOT NULL DEFAULT ''"},
		{"switch_confirmed", "INTEGER NOT NULL DEFAULT 0"},
		{"allow_multi_channel", "INTEGER NOT NULL DEFAULT 0"},
		{"scan_proxy_profile_id", "INTEGER"},
		{"multi_primary_id", "INTEGER REFERENCES wechat_accounts(id) ON DELETE CASCADE"},
	} {
		exists, err := sqliteColumnExists(ctx, db, "account_links", column.name)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		if _, err = db.ExecContext(ctx, "ALTER TABLE account_links ADD COLUMN "+column.name+" "+column.definition); err != nil {
			return err
		}
	}
	return nil
}

func (db *DB) Close() error {
	if db == nil || db.sql == nil {
		return nil
	}
	err := db.sql.Close()
	if db.sql.Stats().OpenConnections == 0 {
		return err
	}
	// sql.DB.Close stops new queries but does not wait for an in-flight
	// connection opener. SQLite may still create/remove WAL files in that
	// interval, so callers must not remove the data directory yet.
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	timeout := time.NewTimer(5 * time.Second)
	defer timeout.Stop()
	for db.sql.Stats().OpenConnections != 0 {
		select {
		case <-ticker.C:
		case <-timeout.C:
			return errors.Join(err, errors.New("database close: pending connections did not stop within 5s"))
		}
	}
	return err
}

func (db *DB) EnsureDefaultFeatures(ctx context.Context) error {
	for _, f := range defaultFeatures {
		desc := nullableString(f.Description)
		if _, err := db.sql.ExecContext(ctx,
			"INSERT OR IGNORE INTO features(code, name, description, enabled) VALUES(?,?,?,1)",
			f.Code, f.Name, desc,
		); err != nil {
			return err
		}
	}
	return nil
}

func migrateSessionsTable(ctx context.Context, db *sql.DB) error {
	oldExists, err := sqliteTableExists(ctx, db, "wmpf_sessions")
	if err != nil {
		return err
	}
	if !oldExists {
		return nil
	}
	newExists, err := sqliteTableExists(ctx, db, "sessions")
	if err != nil {
		return err
	}
	if !newExists {
		if _, err = db.ExecContext(ctx, "DROP INDEX IF EXISTS idx_sess_expires"); err != nil {
			return err
		}
		_, err = db.ExecContext(ctx, "ALTER TABLE wmpf_sessions RENAME TO sessions")
		return err
	}
	if _, err = db.ExecContext(ctx, `
INSERT OR IGNORE INTO sessions
(id, wechat_account_id, uin, tcp_proxy, session_blob, expires_at, created_at, updated_at)
SELECT id, wechat_account_id, uin, tcp_proxy, session_blob, expires_at, created_at, updated_at
FROM wmpf_sessions`); err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "DROP TABLE wmpf_sessions")
	return err
}

func sqliteTableExists(ctx context.Context, db *sql.DB, name string) (bool, error) {
	var n int
	err := db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?", name).Scan(&n)
	return n > 0, err
}

func migrateAccountRemark(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, "PRAGMA table_info(wechat_accounts)")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			return err
		}
		if name == "remark" {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "ALTER TABLE wechat_accounts ADD COLUMN remark TEXT")
	return err
}

func migrateAccountFleet(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, "PRAGMA table_info(wechat_accounts)")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			return err
		}
		if name == "fleet_primary_id" {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "ALTER TABLE wechat_accounts ADD COLUMN fleet_primary_id INTEGER")
	return err
}

func migrateAccountProxySettings(ctx context.Context, db *sql.DB) error {
	columns := []struct {
		name       string
		definition string
	}{
		{"provider_profile_id", "INTEGER"},
		{"region_code", "TEXT NOT NULL DEFAULT ''"},
		{"region_province", "TEXT NOT NULL DEFAULT ''"},
		{"region_city", "TEXT NOT NULL DEFAULT ''"},
		{"refresh_ahead_seconds", "INTEGER NOT NULL DEFAULT 300"},
		{"protocol_proxy_mode", "TEXT NOT NULL DEFAULT 'account'"},
	}
	for _, column := range columns {
		exists, err := sqliteColumnExists(ctx, db, "account_proxy_settings", column.name)
		if err != nil {
			return err
		}
		if exists {
			continue
		}
		if _, err = db.ExecContext(ctx, "ALTER TABLE account_proxy_settings ADD COLUMN "+column.name+" "+column.definition); err != nil {
			return err
		}
	}
	return nil
}

func sqliteColumnExists(ctx context.Context, db *sql.DB, table, wanted string) (bool, error) {
	rows, err := db.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			return false, err
		}
		if name == wanted {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (db *DB) UpsertAccount(ctx context.Context, openid, loginBuffer string, alias, nickname, avatar *string, userInfo map[string]any, credentials map[string]any, status *string, scanOnlyProxy ...bool) (*WechatAccount, error) {
	openid = strings.TrimSpace(openid)
	if openid == "" {
		return nil, errors.New("openid is required")
	}
	now := time.Now().Unix()
	userJSON, err := marshalNullable(userInfo)
	if err != nil {
		return nil, err
	}
	credJSON, err := marshalNullable(credentials)
	if err != nil {
		return nil, err
	}
	// Keep the lookup, lowest-free-ID calculation and write in one transaction.
	// Otherwise two simultaneous successful scans can both select the same gap.
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	// Reuse the lowest free account slot. This keeps a single account at ID 1
	// after it is deleted and scanned again, while preserving existing IDs.
	var existingID int64
	var previousCredentials sql.NullString
	err = tx.QueryRowContext(ctx, "SELECT id,credentials FROM wechat_accounts WHERE openid=?", openid).Scan(&existingID, &previousCredentials)
	if err == nil {
		if credentials["provider"] == "qbbrowser" {
			var previous, incoming struct {
				Provider string                `json:"provider"`
				QQ       qbbrowser.Credentials `json:"qbbrowser"`
			}
			_ = json.Unmarshal([]byte(previousCredentials.String), &previous)
			_ = json.Unmarshal([]byte(credJSON.String), &incoming)
			// An extension left running must not erase the standalone refresh
			// chain. Check inside the write transaction to cover concurrent scans.
			if previous.Provider == "qbbrowser" && previous.QQ.CanRefresh() && !incoming.QQ.CanRefresh() {
				return nil, ErrQQBrowserBridgeDowngrade
			}
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE wechat_accounts SET login_buffer=?, alias=?, nickname=?, avatar=?, user_info=?, credentials=?, status=?, updated_at=? WHERE id=?`,
			loginBuffer, nullableString(alias), nullableString(nickname), nullableString(avatar),
			userJSON, credJSON, nullableString(status), now, existingID,
		)
	} else if errors.Is(err, sql.ErrNoRows) {
		rows, queryErr := tx.QueryContext(ctx, "SELECT id FROM wechat_accounts ORDER BY id")
		if queryErr != nil {
			return nil, queryErr
		}
		nextID := int64(1)
		for rows.Next() {
			var id int64
			if scanErr := rows.Scan(&id); scanErr != nil {
				_ = rows.Close()
				return nil, scanErr
			}
			if id < nextID {
				continue
			}
			if id == nextID {
				nextID++
				continue
			}
			break
		}
		if queryErr = rows.Err(); queryErr != nil {
			_ = rows.Close()
			return nil, queryErr
		}
		_ = rows.Close()
		existingID = nextID
		_, err = tx.ExecContext(ctx,
			`INSERT INTO wechat_accounts
			(id, openid, login_buffer, alias, nickname, avatar, user_info, credentials, status, created_at, updated_at)
			VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			nextID, openid, loginBuffer, nullableString(alias), nullableString(nickname), nullableString(avatar),
			userJSON, credJSON, nullableString(status), now, now,
		)
	} else {
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	if len(scanOnlyProxy) > 0 && scanOnlyProxy[0] {
		if err = setDirectScanEgress(ctx, tx, existingID, now); err != nil {
			return nil, err
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return db.GetAccountByOpenID(ctx, openid)
}

func (db *DB) GetAccount(ctx context.Context, id int64) (*WechatAccount, error) {
	return db.scanAccount(db.sql.QueryRowContext(ctx, selectAccountSQL+" WHERE id=?", id))
}

func (db *DB) GetAccountByOpenID(ctx context.Context, openid string) (*WechatAccount, error) {
	return db.scanAccount(db.sql.QueryRowContext(ctx, selectAccountSQL+" WHERE openid=?", openid))
}

func (db *DB) GetAccountByUIN(ctx context.Context, uin int64) (*WechatAccount, error) {
	return db.scanAccount(db.sql.QueryRowContext(ctx, selectAccountSQL+" WHERE uin=?", uin))
}

func (db *DB) ResolveAccount(ctx context.Context, ref string) (*WechatAccount, error) {
	if ref == "" {
		return nil, sql.ErrNoRows
	}
	if isDigits(ref) {
		n, _ := strconv.ParseInt(ref, 10, 64)
		if acc, err := db.GetAccountByUIN(ctx, n); err == nil {
			return acc, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		return db.GetAccount(ctx, n)
	}
	return db.GetAccountByOpenID(ctx, ref)
}

// SetAccountFleet binds an account into the fleet rooted at primaryID.
// primaryID 0 unbinds. A primary anchors its own fleet by self-binding:
// without the self-reference, requests aimed at the primary would never
// dispatch to the members.
func (db *DB) SetAccountFleet(ctx context.Context, accountID, primaryID int64) error {
	var target *int64
	if primaryID > 0 {
		target = &primaryID
	}
	_, err := db.sql.ExecContext(ctx, "UPDATE wechat_accounts SET fleet_primary_id=?, updated_at=? WHERE id=?",
		target, time.Now().Unix(), accountID)
	return err
}

// FleetMembers returns the fleet rooted at primaryID (the primary itself
// plus every account bound to it), oldest id first for stable ordering.
func (db *DB) FleetMembers(ctx context.Context, primaryID int64) ([]*WechatAccount, error) {
	rows, err := db.sql.QueryContext(ctx, selectAccountSQL+" WHERE id=? OR fleet_primary_id=? ORDER BY id", primaryID, primaryID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*WechatAccount, 0, 3)
	for rows.Next() {
		acc, err := scanAccountRows(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, acc)
	}
	return out, rows.Err()
}

func (db *DB) ListAccounts(ctx context.Context) ([]*WechatAccount, error) {
	rows, err := db.sql.QueryContext(ctx, selectAccountSQL+" ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*WechatAccount
	for rows.Next() {
		acc, err := scanAccountRows(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, acc)
	}
	return out, rows.Err()
}

// IsIncomplete reports the narrow class of records that can only have come
// from an interrupted/legacy scan. An account with credentials, or one that
// was explicitly marked alive/expired, is always protected from cleanup.
func (a *WechatAccount) IsIncomplete() bool {
	if a == nil || strings.TrimSpace(a.OpenID) == "" {
		return true
	}
	status := ""
	if a.Status != nil {
		status = strings.ToLower(strings.TrimSpace(*a.Status))
	}
	if status == "alive" || status == "expired" {
		return false
	}
	return strings.TrimSpace(a.LoginBuffer) == "" && len(a.Credentials) == 0
}

// ListIncompleteAccounts returns only conservative cleanup candidates. It is
// intentionally separate from ListAccounts so normal account APIs never hide
// a record merely because its credentials are currently unavailable.
func (db *DB) ListIncompleteAccounts(ctx context.Context) ([]*WechatAccount, error) {
	accounts, err := db.ListAccounts(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]*WechatAccount, 0)
	for _, account := range accounts {
		if account.IsIncomplete() {
			out = append(out, account)
		}
	}
	return out, nil
}

// DeleteIncompleteAccounts deletes only IDs that are still incomplete at the
// time of the delete. Re-reading inside the transaction prevents a successful
// scan that reused the same ID between preview and confirmation from being
// accidentally removed.
func (db *DB) DeleteIncompleteAccounts(ctx context.Context, ids []int64) ([]int64, error) {
	if len(ids) == 0 {
		return []int64{}, nil
	}
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	removed := make([]int64, 0, len(ids))
	seen := make(map[int64]struct{}, len(ids))
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		account, scanErr := scanAccountRows(tx.QueryRowContext(ctx, selectAccountSQL+" WHERE id=?", id))
		if errors.Is(scanErr, sql.ErrNoRows) {
			continue
		}
		if scanErr != nil {
			return nil, scanErr
		}
		if !account.IsIncomplete() {
			continue
		}
		deleted, deleteErr := deleteAccountRow(ctx, tx, id)
		if deleteErr != nil {
			return nil, deleteErr
		}
		if deleted {
			removed = append(removed, id)
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return removed, nil
}

// CompactAccountIDs moves existing accounts into the lowest contiguous IDs,
// preserving their current order. All YYB-owned child tables are remapped in
// the same transaction. The caller is responsible for remapping account
// ownership kept in the separate auth database.
func (db *DB) CompactAccountIDs(ctx context.Context) (map[int64]int64, error) {
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	// Foreign keys are checked at commit, allowing the parent and child IDs to
	// be moved through a collision-free temporary namespace.
	if _, err = tx.ExecContext(ctx, "PRAGMA defer_foreign_keys=ON"); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT id FROM wechat_accounts ORDER BY id")
	if err != nil {
		return nil, err
	}
	var oldIDs []int64
	for rows.Next() {
		var id int64
		if err = rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		oldIDs = append(oldIDs, id)
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	mapping := make(map[int64]int64, len(oldIDs))
	for index, oldID := range oldIDs {
		newID := int64(index + 1)
		if oldID != newID {
			mapping[oldID] = newID
		}
	}
	if len(mapping) == 0 {
		return map[int64]int64{}, tx.Commit()
	}
	// Move every affected parent row to a negative temporary ID first. IDs are
	// positive in normal operation, so this namespace cannot collide.
	for oldID := range mapping {
		if _, err = tx.ExecContext(ctx, "UPDATE wechat_accounts SET id=? WHERE id=?", -oldID, oldID); err != nil {
			return nil, err
		}
	}
	childTables := []struct{ table, column string }{
		{"sessions", "wechat_account_id"},
		{"account_script_jobs", "account_id"},
		{"account_push_settings", "account_id"},
		{"account_proxy_settings", "account_id"},
		{"account_circuit_settings", "account_id"},
		{"account_links", "account_id"},
		{"account_links", "multi_primary_id"},
		{"account_link_scans", "account_id"},
	}
	for oldID := range mapping {
		// Fleets point at their primary by ID, so the pointer moves with it.
		if _, err = tx.ExecContext(ctx, "UPDATE wechat_accounts SET fleet_primary_id=? WHERE fleet_primary_id=?", -oldID, oldID); err != nil {
			return nil, err
		}
		for _, child := range childTables {
			if _, err = tx.ExecContext(ctx, "UPDATE "+child.table+" SET "+child.column+"=? WHERE "+child.column+"=?", -oldID, oldID); err != nil {
				return nil, err
			}
		}
		if _, err = tx.ExecContext(ctx, "UPDATE app_settings SET key=? WHERE key=?", accountReferenceKey(-oldID), accountReferenceKey(oldID)); err != nil {
			return nil, err
		}
	}
	for oldID, newID := range mapping {
		if _, err = tx.ExecContext(ctx, "UPDATE wechat_accounts SET id=? WHERE id=?", newID, -oldID); err != nil {
			return nil, err
		}
		if _, err = tx.ExecContext(ctx, "UPDATE wechat_accounts SET fleet_primary_id=? WHERE fleet_primary_id=?", newID, -oldID); err != nil {
			return nil, err
		}
		for _, child := range childTables {
			if _, err = tx.ExecContext(ctx, "UPDATE "+child.table+" SET "+child.column+"=? WHERE "+child.column+"=?", newID, -oldID); err != nil {
				return nil, err
			}
		}
		if _, err = tx.ExecContext(ctx, "UPDATE app_settings SET key=? WHERE key=?", accountReferenceKey(newID), accountReferenceKey(-oldID)); err != nil {
			return nil, err
		}
	}
	// Keep SQLite's AUTOINCREMENT metadata aligned for any external inserts.
	_, _ = tx.ExecContext(ctx, "UPDATE sqlite_sequence SET seq=? WHERE name='wechat_accounts'", int64(len(oldIDs)))
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return mapping, nil
}

func (db *DB) SetAccountUIN(ctx context.Context, id, uin int64) error {
	_, err := db.sql.ExecContext(ctx, "UPDATE wechat_accounts SET uin=?, updated_at=? WHERE id=?", uin, time.Now().Unix(), id)
	return err
}

func (db *DB) SetAccountProfile(ctx context.Context, id int64, nickname, avatar *string, userInfo map[string]any) error {
	userJSON, err := marshalNullable(userInfo)
	if err != nil {
		return err
	}
	_, err = db.sql.ExecContext(ctx,
		"UPDATE wechat_accounts SET nickname=?, avatar=?, user_info=?, updated_at=? WHERE id=?",
		nullableString(nickname), nullableString(avatar), userJSON, time.Now().Unix(), id,
	)
	return err
}

func (db *DB) SetAccountRemark(ctx context.Context, id int64, remark string) error {
	remark = strings.TrimSpace(remark)
	var value any
	if remark != "" {
		value = remark
	}
	_, err := db.sql.ExecContext(ctx, "UPDATE wechat_accounts SET remark=?, updated_at=? WHERE id=?", value, time.Now().Unix(), id)
	return err
}

func (db *DB) GetSetting(ctx context.Context, key string) (string, error) {
	var value string
	err := db.sql.QueryRowContext(ctx, "SELECT value FROM app_settings WHERE key=?", key).Scan(&value)
	return value, err
}

func (db *DB) SetSetting(ctx context.Context, key, value string) error {
	_, err := db.sql.ExecContext(ctx, `
INSERT INTO app_settings(key, value, updated_at) VALUES(?,?,?)
ON CONFLICT(key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at`, key, value, time.Now().Unix())
	return err
}

// EnsureSetting stores value only when key is absent and returns the value
// actually stored, so concurrent first writers agree on one value.
func (db *DB) EnsureSetting(ctx context.Context, key, value string) (string, error) {
	if _, err := db.sql.ExecContext(ctx, `
INSERT INTO app_settings(key, value, updated_at) VALUES(?,?,?)
ON CONFLICT(key) DO NOTHING`, key, value, time.Now().Unix()); err != nil {
		return "", err
	}
	return db.GetSetting(ctx, key)
}

func (db *DB) SetAccountCredential(ctx context.Context, id int64, loginBuffer string, credentials map[string]any) error {
	credJSON, err := marshalNullable(credentials)
	if err != nil {
		return err
	}
	_, err = db.sql.ExecContext(ctx,
		"UPDATE wechat_accounts SET login_buffer=?, credentials=?, updated_at=? WHERE id=?",
		loginBuffer, credJSON, time.Now().Unix(), id,
	)
	return err
}

func (db *DB) SetAccountCredentialStatus(ctx context.Context, id int64, loginBuffer string, credentials map[string]any, status string) error {
	credJSON, err := marshalNullable(credentials)
	if err != nil {
		return err
	}
	now := time.Now().Unix()
	_, err = db.sql.ExecContext(ctx,
		"UPDATE wechat_accounts SET login_buffer=?, credentials=?, status=?, last_checked_at=?, updated_at=? WHERE id=?",
		loginBuffer, credJSON, status, now, now, id,
	)
	return err
}

// ApplyCredentialRefresh rejects results from requests that started before a
// rescan, manual status change, deletion or ID compaction. Keep the exact JSON
// read from SQLite: reserializing an imported record may change whitespace/order.
func (db *DB) ApplyCredentialRefresh(ctx context.Context, expected *WechatAccount, loginBuffer string, credentials map[string]any, status string) (bool, error) {
	if status == "expired" {
		loginBuffer, credentials = "", keepChannelMarkers(expected.Credentials)
	}
	if status == StatusSessionOnly {
		// Keep the scan timestamp as audit metadata and the channel marker,
		// never rejected tokens.
		credentials = keepChannelMarkers(expected.Credentials)
		if observed := int64Credential(expected.Credentials, "refresh_token_observed_at"); observed > 0 {
			if credentials == nil {
				credentials = map[string]any{}
			}
			credentials["refresh_token_observed_at"] = observed
		}
		loginBuffer = ""
	}
	encoded, err := marshalNullable(credentials)
	if err != nil {
		return false, err
	}
	now := time.Now().Unix()
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx,
		`UPDATE wechat_accounts SET login_buffer=?, credentials=?, status=?, last_checked_at=?, updated_at=?
WHERE id=? AND openid=? AND credentials IS ? AND login_buffer=? AND status IS ?`,
		loginBuffer, encoded, status, now, now, expected.ID, expected.OpenID, expected.credentialJSON, expected.LoginBuffer, nullableString(expected.Status))
	if err != nil {
		return false, err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if count == 1 && status == "expired" {
		if _, err = tx.ExecContext(ctx, "DELETE FROM sessions WHERE wechat_account_id=?", expected.ID); err != nil {
			return false, err
		}
	}
	return count == 1, tx.Commit()
}

func (db *DB) SetAccountStatus(ctx context.Context, id int64, status string) error {
	now := time.Now().Unix()
	if status == "expired" {
		// Expiry wipes secrets but keeps the non-secret channel identity.
		var raw sql.NullString
		if err := db.sql.QueryRowContext(ctx, "SELECT credentials FROM wechat_accounts WHERE id=?", id).Scan(&raw); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var current map[string]any
		if raw.Valid {
			_ = json.Unmarshal([]byte(raw.String), &current)
		}
		kept, err := marshalNullable(keepChannelMarkers(current))
		if err != nil {
			return err
		}
		_, err = db.sql.ExecContext(ctx,
			"UPDATE wechat_accounts SET login_buffer='', credentials=?, status=?, last_checked_at=?, updated_at=? WHERE id=?",
			kept, status, now, now, id,
		)
		return err
	}
	_, err := db.sql.ExecContext(ctx,
		"UPDATE wechat_accounts SET status=?, last_checked_at=?, updated_at=? WHERE id=?",
		status, now, now, id,
	)
	return err
}

func (db *DB) DeleteAccount(ctx context.Context, id int64) error {
	return db.deleteAccount(ctx, id, nil)
}

// DeleteAccountIfUnchanged protects a rescan or a reused ID while an external
// panel was being contacted. Check and delete in the same SQLite transaction.
func (db *DB) DeleteAccountIfUnchanged(ctx context.Context, expected *WechatAccount) error {
	if expected == nil {
		return ErrAccountAuthorizationChanged
	}
	return db.deleteAccount(ctx, expected.ID, expected)
}

func (db *DB) deleteAccount(ctx context.Context, id int64, expected *WechatAccount) error {
	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if expected != nil {
		var ok int
		err = tx.QueryRowContext(ctx, `SELECT 1 FROM wechat_accounts WHERE id=? AND openid=? AND created_at=?
			AND credentials IS ? AND login_buffer=? AND status IS ? AND fleet_primary_id IS ?`,
			id, expected.OpenID, expected.CreatedAt, expected.credentialJSON, expected.LoginBuffer, expected.Status, expected.FleetPrimaryID).Scan(&ok)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAccountAuthorizationChanged
		}
		if err != nil {
			return err
		}
	}
	deleted, err := deleteAccountRow(ctx, tx, id)
	if err != nil {
		return err
	}
	if !deleted {
		return sql.ErrNoRows
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM app_settings WHERE key=?", accountReferenceKey(id)); err != nil {
		return err
	}
	return tx.Commit()
}

// deleteAccountRow removes one account row and keeps its fleet consistent in
// the same transaction. Account IDs are reused after a delete, so a member left
// pointing at a removed primary could later be adopted by an unrelated new
// account. Members of a removed primary move to the lowest remaining ID; a fleet
// left with a single account is dissolved.
func deleteAccountRow(ctx context.Context, tx *sql.Tx, id int64) (bool, error) {
	var formerPrimary sql.NullInt64
	if err := tx.QueryRowContext(ctx, "SELECT fleet_primary_id FROM wechat_accounts WHERE id=?", id).Scan(&formerPrimary); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	result, err := tx.ExecContext(ctx, "DELETE FROM wechat_accounts WHERE id=?", id)
	if err != nil {
		return false, err
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if affected != 1 {
		return false, nil
	}
	return true, repairFleetAfterDelete(ctx, tx, id, formerPrimary)
}

func repairFleetAfterDelete(ctx context.Context, tx *sql.Tx, removedID int64, formerPrimary sql.NullInt64) error {
	// A removed primary: its members move to the lowest remaining ID.
	rows, err := tx.QueryContext(ctx, "SELECT id FROM wechat_accounts WHERE fleet_primary_id=? ORDER BY id", removedID)
	if err != nil {
		return err
	}
	var orphans []int64
	for rows.Next() {
		var member int64
		if err = rows.Scan(&member); err != nil {
			_ = rows.Close()
			return err
		}
		orphans = append(orphans, member)
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	switch {
	case len(orphans) == 1:
		if _, err = tx.ExecContext(ctx, "UPDATE wechat_accounts SET fleet_primary_id=NULL WHERE id=?", orphans[0]); err != nil {
			return err
		}
	case len(orphans) > 1:
		if _, err = tx.ExecContext(ctx, "UPDATE wechat_accounts SET fleet_primary_id=? WHERE fleet_primary_id=?", orphans[0], removedID); err != nil {
			return err
		}
	}
	// A removed member: a fleet that is left with one account is dissolved.
	if formerPrimary.Valid && formerPrimary.Int64 != removedID {
		var left int
		if err = tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM wechat_accounts WHERE id=? OR fleet_primary_id=?", formerPrimary.Int64, formerPrimary.Int64).Scan(&left); err != nil {
			return err
		}
		if left <= 1 {
			if _, err = tx.ExecContext(ctx, "UPDATE wechat_accounts SET fleet_primary_id=NULL WHERE id=? OR fleet_primary_id=?", formerPrimary.Int64, formerPrimary.Int64); err != nil {
				return err
			}
		}
	}
	return nil
}

func (db *DB) GetSession(ctx context.Context, accountID int64, tcpProxy string) (*SessionRow, error) {
	row := db.sql.QueryRowContext(ctx,
		"SELECT id, wechat_account_id, uin, tcp_proxy, session_blob, expires_at, created_at, updated_at FROM sessions WHERE wechat_account_id=? AND tcp_proxy=? AND expires_at>?",
		accountID, tcpProxy, time.Now().Unix(),
	)
	return scanSession(row)
}

// GetSessionForRecovery also reads a legacy local-cache deadline. The caller
// must validate the issued PSK deadline before attempting to reuse the state.
func (db *DB) GetSessionForRecovery(ctx context.Context, accountID int64, tcpProxy string) (*SessionRow, error) {
	row := db.sql.QueryRowContext(ctx,
		"SELECT id, wechat_account_id, uin, tcp_proxy, session_blob, expires_at, created_at, updated_at FROM sessions WHERE wechat_account_id=? AND tcp_proxy=?",
		accountID, tcpProxy,
	)
	return scanSession(row)
}

func (db *DB) PutSession(ctx context.Context, accountID int64, uin *int64, sessionBlob map[string]any, expiresAt int64, tcpProxy string) error {
	now := time.Now().Unix()
	blob, err := json.Marshal(sessionBlob)
	if err != nil {
		return err
	}
	_, err = db.sql.ExecContext(ctx,
		`INSERT INTO sessions
		(wechat_account_id, uin, tcp_proxy, session_blob, expires_at, created_at, updated_at)
		VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(wechat_account_id, tcp_proxy) DO UPDATE SET
		uin=excluded.uin, session_blob=excluded.session_blob,
		expires_at=excluded.expires_at, updated_at=excluded.updated_at`,
		accountID, nullableInt(uin), tcpProxy, string(blob), expiresAt, now, now,
	)
	return err
}

func (db *DB) InvalidateSession(ctx context.Context, accountID int64, tcpProxy string) error {
	_, err := db.sql.ExecContext(ctx, "DELETE FROM sessions WHERE wechat_account_id=? AND tcp_proxy=?", accountID, tcpProxy)
	return err
}

func (db *DB) InvalidateAccountSessions(ctx context.Context, accountID int64) error {
	_, err := db.sql.ExecContext(ctx, "DELETE FROM sessions WHERE wechat_account_id=?", accountID)
	return err
}

func (db *DB) PurgeExpiredSessions(ctx context.Context) (int64, error) {
	res, err := db.sql.ExecContext(ctx, "DELETE FROM sessions WHERE expires_at<=?", time.Now().Unix())
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (db *DB) ListFeatures(ctx context.Context, onlyEnabled bool) ([]Feature, error) {
	sqlText := "SELECT code, name, description, enabled FROM features"
	if onlyEnabled {
		sqlText += " WHERE enabled=1"
	}
	sqlText += " ORDER BY code"
	rows, err := db.sql.QueryContext(ctx, sqlText)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Feature
	for rows.Next() {
		f, err := scanFeature(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (db *DB) ResolveFeature(ctx context.Context, ref any) (*Feature, error) {
	switch v := ref.(type) {
	case float64:
		return db.GetFeature(ctx, int(v))
	case int:
		return db.GetFeature(ctx, v)
	case string:
		if isDigits(v) {
			n, _ := strconv.Atoi(v)
			return db.GetFeature(ctx, n)
		}
		return db.GetFeatureByName(ctx, v)
	default:
		return nil, sql.ErrNoRows
	}
}

func (db *DB) GetFeature(ctx context.Context, code int) (*Feature, error) {
	row := db.sql.QueryRowContext(ctx, "SELECT code, name, description, enabled FROM features WHERE code=?", code)
	f, err := scanFeature(row)
	if err != nil {
		return nil, err
	}
	return &f, nil
}

func (db *DB) GetFeatureByName(ctx context.Context, name string) (*Feature, error) {
	row := db.sql.QueryRowContext(ctx, "SELECT code, name, description, enabled FROM features WHERE name=? COLLATE NOCASE", name)
	f, err := scanFeature(row)
	if err != nil {
		return nil, err
	}
	return &f, nil
}

// ScanProduct identifies the channel even for historical records whose secrets
// and provider marker were wiped. Only explicit identity namespaces can recover
// a missing marker; native OpenIDs alone cannot distinguish GameAssist from YYB.
func (a *WechatAccount) ScanProduct() string {
	if a == nil {
		return "appstore"
	}
	for _, provider := range []string{"pcmgr", "qbbrowser", "ldplayer"} {
		if strings.HasPrefix(a.OpenID, provider+":") {
			return provider
		}
	}
	switch provider := stringCredential(a.Credentials, "provider"); provider {
	case "pcmgr", "gameassist", "qbbrowser", "ldplayer":
		return provider
	}
	return "appstore"
}

func (a *WechatAccount) Public() AccountPublic {
	product := a.ScanProduct()
	var channelOpenID string
	var refreshTokenObservedAt *int64
	rescanRecommended := a.SessionOnly()
	var credentialExpiresAt *int64
	credentialExpiresIn := int64(0)
	credentialExpiresAtValue := int64Credential(a.Credentials, "expires_at")
	credentialExpiresIn = int64Credential(a.Credentials, "expires_in")
	if credentialExpiresIn <= 0 {
		credentialExpiresIn = 7200
	}
	if stringCredential(a.Credentials, "refreshtoken") != "" || a.SessionOnly() {
		if observedAt := int64Credential(a.Credentials, "refresh_token_observed_at"); observedAt > 0 {
			refreshTokenObservedAt = &observedAt
			rescanRecommended = rescanRecommended || time.Now().Unix()-observedAt >= int64((25*24*time.Hour)/time.Second)
		}
	}
	if credentialExpiresAtValue <= 0 {
		if refreshedAt := int64Credential(a.Credentials, "refresh_refreshed_at"); refreshedAt > 0 {
			credentialExpiresAtValue = refreshedAt + credentialExpiresIn
		}
	}
	if product == "gameassist" && stringCredential(a.Credentials, "expiry_source") == "" && credentialExpiresIn == 30*86400 && credentialExpiresAtValue > 0 {
		credentialExpiresAtValue = credentialExpiresAtValue - credentialExpiresIn + 7200
		credentialExpiresIn = 7200
	}
	if product == "qbbrowser" {
		var qb qbbrowser.Credentials
		raw, _ := json.Marshal(a.Credentials["qbbrowser"])
		// Old imports can use a machine ID after the prefix. Only show an
		// actual channel OpenID that belongs to this account reference.
		if json.Unmarshal(raw, &qb) == nil && strings.TrimSpace(qb.OpenID) != "" && qb.Identity() == a.OpenID {
			channelOpenID = qb.OpenID
		}
		// Native WXAuth has an upstream expiry; historical ctk-only imports
		// do not. Neither has a verified 30-day authorization lifetime.
		credentialExpiresAtValue, credentialExpiresIn = int64Credential(a.Credentials, "expires_at"), int64Credential(a.Credentials, "expires_in")
		if !qb.CanRefresh() {
			credentialExpiresAtValue, credentialExpiresIn = 0, 0
		}
		refreshTokenObservedAt, rescanRecommended = nil, a.SessionOnly()
	}
	if product == "ldplayer" {
		// Previous versions stored fabricated one/seven-day placeholders.
		credentialExpiresAtValue, credentialExpiresIn = 0, 0
		refreshTokenObservedAt = nil
	}
	if credentialExpiresAtValue > 0 {
		expiresAt := credentialExpiresAtValue
		credentialExpiresAt = &expiresAt
		// A transient refresh failure is kept as unknown for retry purposes, but
		// once the cached credential is past its expiry the UI should still guide
		// the operator to rescan instead of leaving the account looking healthy.
		if product != "pcmgr" && !rescanRecommended && (a.Status == nil || strings.EqualFold(strings.TrimSpace(*a.Status), "unknown")) && expiresAt <= time.Now().Unix() {
			rescanRecommended = true
		}
	}
	return AccountPublic{
		ScanProduct:            product,
		FleetPrimaryID:         a.FleetPrimaryID,
		ID:                     a.ID,
		OpenID:                 a.OpenID,
		ChannelOpenID:          channelOpenID,
		UIN:                    a.UIN,
		Alias:                  a.Alias,
		Nickname:               a.Nickname,
		Remark:                 a.Remark,
		Avatar:                 a.Avatar,
		Status:                 a.Status,
		RefreshTokenObservedAt: refreshTokenObservedAt,
		CredentialExpiresAt:    credentialExpiresAt,
		CredentialExpiresIn:    credentialExpiresIn,
		RescanRecommended:      rescanRecommended,
		LastCheckedAt:          a.LastCheckedAt,
		CreatedAt:              a.CreatedAt,
		UpdatedAt:              a.UpdatedAt,
	}
}

func stringCredential(values map[string]any, key string) string {
	value, _ := values[key].(string)
	return value
}

// keepChannelMarkers retains only known, non-secret channel and device
// identity fields when a rejected authorization is wiped. Channel and device
// identity must outlive secrets so subscriptions can be released accurately
// and rescans can reuse the account's original device identifier.
func keepChannelMarkers(credentials map[string]any) map[string]any {
	var out map[string]any
	ensure := func() map[string]any {
		if out == nil {
			out = map[string]any{}
		}
		return out
	}
	switch provider := stringCredential(credentials, "provider"); provider {
	case "pcmgr", "gameassist", "qbbrowser", "ldplayer":
		ensure()["provider"] = provider
	}
	if guid := stringCredential(credentials, "device_guid"); guid != "" {
		ensure()["device_guid"] = guid
	}
	if qimei := stringCredential(credentials, "device_qimei36"); qimei != "" {
		ensure()["device_qimei36"] = qimei
	}
	return out
}

func int64Credential(values map[string]any, key string) int64 {
	switch value := values[key].(type) {
	case int64:
		return value
	case int:
		return int64(value)
	case float64:
		return int64(value)
	case json.Number:
		result, _ := value.Int64()
		return result
	default:
		return 0
	}
}

const selectAccountSQL = `SELECT id, openid, uin, alias, nickname, remark, avatar, user_info, login_buffer, credentials, status, last_checked_at, created_at, updated_at, fleet_primary_id FROM wechat_accounts`

type accountScanner interface {
	Scan(dest ...any) error
}

type featureScanner interface {
	Scan(dest ...any) error
}

func (db *DB) scanAccount(row accountScanner) (*WechatAccount, error) {
	return scanAccountRows(row)
}

func scanAccountRows(row accountScanner) (*WechatAccount, error) {
	var (
		a                               WechatAccount
		uin, lastChecked, fleetPrimary  sql.NullInt64
		alias, nickname, remark, avatar sql.NullString
		userJSON, credJSON              sql.NullString
		status                          sql.NullString
	)
	err := row.Scan(
		&a.ID, &a.OpenID, &uin, &alias, &nickname, &remark, &avatar, &userJSON,
		&a.LoginBuffer, &credJSON, &status, &lastChecked, &a.CreatedAt, &a.UpdatedAt, &fleetPrimary,
	)
	if err != nil {
		return nil, err
	}
	if uin.Valid {
		a.UIN = &uin.Int64
	}
	a.Alias = stringPtrFromNull(alias)
	a.Nickname = stringPtrFromNull(nickname)
	a.Remark = stringPtrFromNull(remark)
	a.Avatar = stringPtrFromNull(avatar)
	a.Status = stringPtrFromNull(status)
	if lastChecked.Valid {
		a.LastCheckedAt = &lastChecked.Int64
	}
	if fleetPrimary.Valid {
		a.FleetPrimaryID = &fleetPrimary.Int64
	}
	if userJSON.Valid && userJSON.String != "" {
		_ = json.Unmarshal([]byte(userJSON.String), &a.UserInfo)
	}
	if credJSON.Valid && credJSON.String != "" {
		_ = json.Unmarshal([]byte(credJSON.String), &a.Credentials)
	}
	a.credentialJSON = credJSON
	return &a, nil
}

func scanSession(row accountScanner) (*SessionRow, error) {
	var s SessionRow
	var uin sql.NullInt64
	var blob string
	if err := row.Scan(&s.ID, &s.WechatAccountID, &uin, &s.TCPProxy, &blob, &s.ExpiresAt, &s.CreatedAt, &s.UpdatedAt); err != nil {
		return nil, err
	}
	if uin.Valid {
		s.UIN = &uin.Int64
	}
	// Session identities are int64, often beyond float64's exact integer
	// range. A rounded UIN makes every request after the fresh login carry a
	// different identity. Keep the JSON number until protocol conversion.
	decoder := json.NewDecoder(strings.NewReader(blob))
	decoder.UseNumber()
	if err := decoder.Decode(&s.SessionBlob); err != nil {
		return nil, fmt.Errorf("decode session_blob: %w", err)
	}
	if decoder.Decode(new(any)) != io.EOF {
		return nil, fmt.Errorf("decode session_blob: trailing data")
	}
	s.blobJSON = blob
	return &s, nil
}

func scanFeature(row featureScanner) (Feature, error) {
	var f Feature
	var desc sql.NullString
	var enabled int
	if err := row.Scan(&f.Code, &f.Name, &desc, &enabled); err != nil {
		return Feature{}, err
	}
	f.Description = stringPtrFromNull(desc)
	f.Enabled = enabled != 0
	return f, nil
}

func marshalNullable(v map[string]any) (sql.NullString, error) {
	if v == nil {
		return sql.NullString{}, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return sql.NullString{}, err
	}
	return sql.NullString{String: string(b), Valid: true}, nil
}

func nullableString(s *string) sql.NullString {
	if s == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *s, Valid: true}
}

func nullableInt(v *int64) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *v, Valid: true}
}

func stringPtrFromNull(v sql.NullString) *string {
	if !v.Valid {
		return nil
	}
	return &v.String
}

func stringPtr(s string) *string { return &s }

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
