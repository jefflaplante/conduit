package push

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"conduit/internal/database"
	"conduit/internal/push/apns"
)

// Device is one registered app install (a push_devices row, migration 33).
// Token and DeviceID identify a device; they stay out of logs and the
// audit, which carry ID only.
type Device struct {
	ID          string // "pd_" + 96 random bits
	Principal   string
	AuthTokenID string
	DeviceID    string
	Platform    string // ios | macos
	Topic       string
	Environment apns.Environment
	Token       string
	Client      string
	DeviceName  string
	AppVersion  string
	Kinds       map[string]bool // nil = defaults (all on)
	CreatedAt   time.Time
	UpdatedAt   time.Time
	LastPushAt  time.Time
	LastStatus  string
	FailCount   int
}

// Wants reports whether the device's own switches allow k.
func (d Device) Wants(k Kind) bool {
	if k == KindTest {
		return true
	}
	on, set := d.Kinds[string(switchOf(d.wording(k)))]
	return !set || on
}

// wording is the kind d is told k as: an app from before reminders has no
// words for one, and is told of a note from the assistant.
func (d Device) wording(k Kind) Kind {
	if _, knows := d.Kinds[string(KindReminder)]; k == KindReminder && !knows {
		return KindNotify
	}
	return k
}

// ErrTooManyDevices refuses a registration past the per-principal cap.
var ErrTooManyDevices = errors.New("too many devices")

// ErrNotFound is an unknown device row.
var ErrNotFound = errors.New("device not found")

// Store keeps push_devices in gateway.db.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// NewStore wraps db (migration 33 applied).
func NewStore(db *sql.DB) *Store { return &Store{db: db, now: time.Now} }

const deviceCols = `id, principal, auth_token_id, device_id, platform, topic, environment, token,
	client, device_name, app_version, kinds, created_at, updated_at, last_push_at, last_status, fail_count`

func newRowID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "pd_" + hex.EncodeToString(b[:])
}

// Register upserts d by (principal, device id, topic). The same token held
// by any other row (another principal, an old install) moves here in the
// same transaction: one device shows one principal's notifications. A new
// row past max devices for the principal is refused. It returns the row id.
func (s *Store) Register(ctx context.Context, d Device, max int) (string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	now := database.FormatStoredTime(s.now())
	var kinds any
	if d.Kinds != nil {
		b, _ := json.Marshal(d.Kinds)
		kinds = string(b)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM push_devices WHERE environment = ? AND topic = ? AND token = ?
		AND NOT (principal = ? AND device_id = ? AND topic = ?)`,
		d.Environment, d.Topic, d.Token, d.Principal, d.DeviceID, d.Topic); err != nil {
		return "", err
	}
	var id string
	err = tx.QueryRowContext(ctx, `SELECT id FROM push_devices WHERE principal = ? AND device_id = ? AND topic = ?`,
		d.Principal, d.DeviceID, d.Topic).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM push_devices WHERE principal = ?`, d.Principal).Scan(&n); err != nil {
			return "", err
		}
		if max > 0 && n >= max {
			return "", ErrTooManyDevices
		}
		id = newRowID()
		if _, err := tx.ExecContext(ctx, `INSERT INTO push_devices (id, principal, auth_token_id, device_id, platform, topic,
			environment, token, client, device_name, app_version, kinds, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, d.Principal, d.AuthTokenID, d.DeviceID, d.Platform, d.Topic, d.Environment, d.Token,
			d.Client, d.DeviceName, d.AppVersion, kinds, now, now); err != nil {
			return "", err
		}
	case err != nil:
		return "", err
	default:
		if _, err := tx.ExecContext(ctx, `UPDATE push_devices SET auth_token_id = ?, platform = ?, environment = ?, token = ?,
			client = ?, device_name = ?, app_version = ?, kinds = ?, updated_at = ?, fail_count = 0 WHERE id = ?`,
			d.AuthTokenID, d.Platform, d.Environment, d.Token, d.Client, d.DeviceName, d.AppVersion, kinds, now, id); err != nil {
			return "", err
		}
	}
	return id, tx.Commit()
}

// Unregister forgets an install: its rows and its Live Activity tokens. It
// reports whether a row existed.
func (s *Store) Unregister(ctx context.Context, principal, deviceID string) (bool, error) {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM push_activity_tokens WHERE principal = ? AND device_id = ?`, principal, deviceID); err != nil {
		return false, err
	}
	return s.Mute(ctx, principal, deviceID)
}

// Mute removes only the install's device rows: notifications were turned
// off there. Live Activities have a switch of their own on the device.
func (s *Store) Mute(ctx context.Context, principal, deviceID string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM push_devices WHERE principal = ? AND device_id = ?`, principal, deviceID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// ForPrincipal lists the principal's devices.
func (s *Store) ForPrincipal(ctx context.Context, principal string) ([]Device, error) {
	return s.query(ctx, `WHERE principal = ? ORDER BY created_at`, principal)
}

// List lists every device, or one principal's when principal is set.
func (s *Store) List(ctx context.Context, principal string) ([]Device, error) {
	if principal != "" {
		return s.ForPrincipal(ctx, principal)
	}
	return s.query(ctx, `ORDER BY principal, created_at`)
}

// Get returns one row.
func (s *Store) Get(ctx context.Context, id string) (Device, error) {
	list, err := s.query(ctx, `WHERE id = ?`, id)
	if err != nil {
		return Device{}, err
	}
	if len(list) == 0 {
		return Device{}, ErrNotFound
	}
	return list[0], nil
}

// ByInstall returns the principal's row for an install, if any.
func (s *Store) ByInstall(ctx context.Context, principal, deviceID string) (Device, error) {
	list, err := s.query(ctx, `WHERE principal = ? AND device_id = ?`, principal, deviceID)
	if err != nil {
		return Device{}, err
	}
	if len(list) == 0 {
		return Device{}, ErrNotFound
	}
	return list[0], nil
}

// Delete removes one row and the install's Live Activity tokens.
func (s *Store) Delete(ctx context.Context, id string) (bool, error) {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM push_activity_tokens WHERE EXISTS (SELECT 1 FROM push_devices d
		WHERE d.id = ? AND d.principal = push_activity_tokens.principal AND d.device_id = push_activity_tokens.device_id)`, id); err != nil {
		return false, err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM push_devices WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// DeleteGone removes a row APNs called unregistered, unless it registered
// again after at (Apple: stop sending unless the app registers the same
// token again). A zero at deletes it.
func (s *Store) DeleteGone(ctx context.Context, id string, at time.Time) error {
	if at.IsZero() {
		_, err := s.Delete(ctx, id)
		return err
	}
	d, err := s.Get(ctx, id)
	if err != nil {
		return nil
	}
	if d.UpdatedAt.After(at) {
		return nil
	}
	_, err = s.Delete(ctx, id)
	return err
}

// DeleteForAuthToken removes rows registered with a revoked token.
func (s *Store) DeleteForAuthToken(ctx context.Context, tokenID string) (int64, error) {
	if tokenID == "" {
		return 0, nil
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM push_activity_tokens WHERE auth_token_id = ?`, tokenID); err != nil {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM push_devices WHERE auth_token_id = ?`, tokenID)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// DeleteForPrincipal removes a principal's rows (member disabled or purged).
func (s *Store) DeleteForPrincipal(ctx context.Context, principal string) (int64, error) {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM push_activity_tokens WHERE principal = ?`, principal); err != nil {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM push_devices WHERE principal = ?`, principal)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Principals lists the principals that have devices.
func (s *Store) Principals(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT principal FROM push_devices`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// RecordResult notes the last send's status on the row.
func (s *Store) RecordResult(ctx context.Context, id, status string, ok bool) {
	now := database.FormatStoredTime(s.now())
	if ok {
		_, _ = s.db.ExecContext(ctx, `UPDATE push_devices SET last_push_at = ?, last_status = ?, fail_count = 0 WHERE id = ?`, now, status, id)
		return
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE push_devices SET last_status = ?, fail_count = fail_count + 1 WHERE id = ?`, status, id)
}

func (s *Store) query(ctx context.Context, where string, args ...any) ([]Device, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+deviceCols+` FROM push_devices `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		var d Device
		var env string
		var kinds, lastPush, lastStatus sql.NullString
		var created, updated string
		if err := rows.Scan(&d.ID, &d.Principal, &d.AuthTokenID, &d.DeviceID, &d.Platform, &d.Topic, &env, &d.Token,
			&d.Client, &d.DeviceName, &d.AppVersion, &kinds, &created, &updated, &lastPush, &lastStatus, &d.FailCount); err != nil {
			return nil, err
		}
		d.Environment = apns.Environment(env)
		if kinds.Valid && kinds.String != "" {
			if err := json.Unmarshal([]byte(kinds.String), &d.Kinds); err != nil {
				return nil, fmt.Errorf("push_devices %s: kinds: %w", d.ID, err)
			}
		}
		d.CreatedAt, _ = database.ParseStoredTime(created)
		d.UpdatedAt, _ = database.ParseStoredTime(updated)
		if lastPush.Valid {
			d.LastPushAt, _ = database.ParseStoredTime(lastPush.String)
		}
		d.LastStatus = lastStatus.String
		out = append(out, d)
	}
	return out, rows.Err()
}
