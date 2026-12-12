package settings

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"conduit/internal/database"
)

// SealPurpose names the key derived from the gateway's token secret
// (auth.TokenStorage.DeriveKey) that seals rows.
const SealPurpose = "settings.row-seal.v1"

// HistoryKeep is how many history rows are kept.
const HistoryKeep = 1000

// SchemaStatements returns the statements that create the settings tables
// (gateway.db migration 27, database.SettingsSchemaStatements).
func SchemaStatements() []string { return database.SettingsSchemaStatements() }

// HasSchema reports whether the settings table exists.
func HasSchema(ctx context.Context, db *sql.DB) bool {
	var n int
	err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'settings'`).Scan(&n)
	return err == nil && n == 1
}

// Row is one stored setting.
type Row struct {
	Path    []string
	Value   interface{} // decoded JSON; nil for a tombstone
	Raw     string      // the JSON text
	Deleted bool        // a tombstone: the key is removed from the config
	Rev     int64
	At      string
	By      string
	Source  string
	// Valid is false when the seal does not match: the row was not written
	// by a holder of the gateway's secret and is ignored.
	Valid bool
}

// Key returns the row's key in its display form.
func (r Row) Key() string { return FormatKey(r.Path) }

// Change is one write: set Path to Value, remove the key (Delete), or drop
// the row so the config file's value applies again (Unset).
type Change struct {
	Path   []string
	Value  interface{}
	Delete bool
	Unset  bool
}

// Actor says who made a change, for the row and the history.
type Actor struct {
	By     string // "owner", "agent"
	Source string // "cli", "tui-config-editor", "update_config", "client:<name>"
}

// Store reads and writes the settings tables of gateway.db.
type Store struct {
	db  *sql.DB
	key []byte
	now func() time.Time
}

// ErrNoSealKey is returned for a write without a seal key.
var ErrNoSealKey = errors.New("settings: no token secret to seal rows with")

// NewStore returns a store over db. sealKey is the derived key for
// SealPurpose; without one nothing can be written and no row is valid.
func NewStore(db *sql.DB, sealKey []byte) *Store {
	return &Store{db: db, key: sealKey, now: time.Now}
}

// EnsureSchema creates the tables if they are missing (a database opened
// without migrating).
func (s *Store) EnsureSchema(ctx context.Context) error {
	for _, stmt := range SchemaStatements() {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("settings schema: %w", err)
		}
	}
	return nil
}

func encodeKey(path []string) string {
	b, _ := json.Marshal(path)
	return string(b)
}

func decodeKey(s string) ([]string, error) {
	var p []string
	if err := json.Unmarshal([]byte(s), &p); err != nil || len(p) == 0 {
		return nil, fmt.Errorf("settings: bad key %q", s)
	}
	return p, nil
}

func (s *Store) seal(key, value string, deleted bool, rev int64) string {
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(key))
	mac.Write([]byte{0})
	mac.Write([]byte(value))
	mac.Write([]byte{0})
	mac.Write([]byte(strconv.FormatBool(deleted)))
	mac.Write([]byte{0})
	mac.Write([]byte(strconv.FormatInt(rev, 10)))
	return hex.EncodeToString(mac.Sum(nil))
}

// Rev returns the store's revision: it grows with every change. 0 when the
// tables are missing or empty.
func (s *Store) Rev(ctx context.Context) int64 {
	var rev int64
	if err := s.db.QueryRowContext(ctx, `SELECT rev FROM settings_meta WHERE id = 1`).Scan(&rev); err != nil {
		return 0
	}
	return rev
}

// List returns every row in the order it was written (oldest first), which
// is the order an overlay applies them in. A missing table is an empty
// list.
func (s *Store) List(ctx context.Context) ([]Row, error) {
	if !HasSchema(ctx, s.db) {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT key, value, deleted, rev, updated_at, updated_by, source, seal FROM settings ORDER BY rev, key`)
	if err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}
	defer rows.Close()
	var out []Row
	for rows.Next() {
		var key, seal string
		var del int
		var r Row
		if err := rows.Scan(&key, &r.Raw, &del, &r.Rev, &r.At, &r.By, &r.Source, &seal); err != nil {
			return nil, fmt.Errorf("settings: %w", err)
		}
		r.Deleted = del != 0
		path, err := decodeKey(key)
		if err != nil {
			continue
		}
		r.Path = path
		r.Valid = len(s.key) > 0 && hmac.Equal([]byte(seal), []byte(s.seal(key, r.Raw, r.Deleted, r.Rev)))
		if !r.Deleted {
			if err := json.Unmarshal([]byte(r.Raw), &r.Value); err != nil {
				r.Valid = false
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func hasPrefix(path, prefix []string) bool {
	if len(prefix) > len(path) {
		return false
	}
	for i := range prefix {
		if path[i] != prefix[i] {
			return false
		}
	}
	return true
}

// Apply writes changes in one transaction and returns the new revision.
// Setting or removing a key drops the rows below it, which it replaces; an
// Unset drops the key's row and those below it. Every path must be a
// registered runtime key.
func (s *Store) Apply(ctx context.Context, changes []Change, who Actor) (int64, error) {
	if len(changes) == 0 {
		return s.Rev(ctx), nil
	}
	if len(s.key) == 0 {
		return 0, ErrNoSealKey
	}
	for _, c := range changes {
		if _, ok := Classify(c.Path); !ok {
			return 0, fmt.Errorf("settings: %s is not a runtime key", FormatKey(c.Path))
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("settings: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `INSERT INTO settings_meta (id, rev) VALUES (1, 0) ON CONFLICT(id) DO NOTHING`); err != nil {
		return 0, fmt.Errorf("settings: %w", err)
	}
	var rev int64
	if err := tx.QueryRowContext(ctx, `SELECT rev FROM settings_meta WHERE id = 1`).Scan(&rev); err != nil {
		return 0, fmt.Errorf("settings: %w", err)
	}
	existing := map[string]string{} // key -> value text ("" for a tombstone)
	rows, err := tx.QueryContext(ctx, `SELECT key, value FROM settings`)
	if err != nil {
		return 0, fmt.Errorf("settings: %w", err)
	}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			rows.Close()
			return 0, fmt.Errorf("settings: %w", err)
		}
		existing[k] = v
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("settings: %w", err)
	}

	at := s.now().UTC().Format("2006-01-02 15:04:05.000000000")
	for _, c := range changes {
		rev++
		key := encodeKey(c.Path)
		// Rows at or below the key are replaced.
		var below []string
		for k := range existing {
			if p, err := decodeKey(k); err == nil && hasPrefix(p, c.Path) {
				below = append(below, k)
			}
		}
		sort.Strings(below)
		for _, k := range below {
			if _, err := tx.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, k); err != nil {
				return 0, fmt.Errorf("settings: %w", err)
			}
		}
		old := existing[key]
		for _, k := range below {
			delete(existing, k)
		}
		action, value := "set", ""
		switch {
		case c.Unset:
			action = "unset"
		case c.Delete:
			action = "delete"
		default:
			b, err := json.Marshal(c.Value)
			if err != nil {
				return 0, fmt.Errorf("settings: %s: %w", FormatKey(c.Path), err)
			}
			value = string(b)
		}
		if !c.Unset {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO settings (key, value, deleted, rev, updated_at, updated_by, source, seal) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				key, value, boolInt(c.Delete), rev, at, who.By, who.Source, s.seal(key, value, c.Delete, rev)); err != nil {
				return 0, fmt.Errorf("settings: %w", err)
			}
			existing[key] = value
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO settings_history (key, action, old_value, new_value, rev, at, by, source) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			key, action, old, value, rev, at, who.By, who.Source); err != nil {
			return 0, fmt.Errorf("settings: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE settings_meta SET rev = ? WHERE id = 1`, rev); err != nil {
		return 0, fmt.Errorf("settings: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM settings_history WHERE id <= (SELECT MAX(id) FROM settings_history) - ?`, HistoryKeep); err != nil {
		return 0, fmt.Errorf("settings: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("settings: %w", err)
	}
	return rev, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// HistoryEntry is one recorded change, newest first from History.
type HistoryEntry struct {
	Path     []string
	Action   string // set, delete, unset
	OldValue string
	NewValue string
	Rev      int64
	At       string
	By       string
	Source   string
}

// History returns the newest limit changes.
func (s *Store) History(ctx context.Context, limit int) ([]HistoryEntry, error) {
	if !HasSchema(ctx, s.db) {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT key, action, old_value, new_value, rev, at, by, source FROM settings_history ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}
	defer rows.Close()
	var out []HistoryEntry
	for rows.Next() {
		var key string
		var h HistoryEntry
		if err := rows.Scan(&key, &h.Action, &h.OldValue, &h.NewValue, &h.Rev, &h.At, &h.By, &h.Source); err != nil {
			return nil, fmt.Errorf("settings: %w", err)
		}
		if h.Path, err = decodeKey(key); err != nil {
			continue
		}
		out = append(out, h)
	}
	return out, rows.Err()
}
