package members

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// An invite is a code that a member's device exchanges once for their
// token (`conduit member invite`, POST /api/invite). The code is shown to
// the owner and never kept: <data_dir>/members/invites/<sha256 of it>.json
// says who it is for and until when. Taking an invite renames its file, so
// of two devices with the same link one gets in. (Removing it would not do:
// on macOS's APFS several removals of one file at once all succeed.)

const (
	invitesDir = "invites"
	// takenSuffix ends the name of an invite being taken. It is no code's
	// file; one that a crash left goes when it expires.
	takenSuffix = ".taken"
)

// MaxInviteValid is the longest an invite may be good for.
const MaxInviteValid = 24 * time.Hour

// ErrInvite is every reason an invite is not good: unknown, used, expired
// or withdrawn. The caller is not told which.
var ErrInvite = errors.New("this invite has been used or has expired")

// Invite is what is kept of one.
type Invite struct {
	Principal string    `json:"principal"`
	Created   time.Time `json:"created"`
	Expires   time.Time `json:"expires"`
	// TokenLifetime is how long the token it is exchanged for lasts; 0 is
	// until it is revoked.
	TokenLifetime time.Duration `json:"token_lifetime,omitempty"`
}

func invitePath(root, code string) string {
	sum := sha256.Sum256([]byte(code))
	return filepath.Join(Dir(root), invitesDir, hex.EncodeToString(sum[:])+".json")
}

// NewInvite keeps an invite for principal, good for valid, and returns its
// code: 128 random bits.
func NewInvite(root, principal string, valid, tokenLifetime time.Duration, now time.Time) (string, Invite, error) {
	if valid <= 0 || valid > MaxInviteValid {
		return "", Invite{}, fmt.Errorf("an invite is good for at most %s", MaxInviteValid)
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return "", Invite{}, err
	}
	code := base64.RawURLEncoding.EncodeToString(raw)
	inv := Invite{Principal: principal, Created: now.UTC(), Expires: now.Add(valid).UTC(), TokenLifetime: tokenLifetime}
	data, err := json.Marshal(inv)
	if err != nil {
		return "", Invite{}, err
	}
	path := invitePath(root, code)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", Invite{}, err
	}
	if _, err := dropInvites(root, func(i Invite) bool { return !now.Before(i.Expires) }); err != nil {
		return "", Invite{}, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", Invite{}, err
	}
	_, werr := f.Write(data)
	if err := errors.Join(werr, f.Close()); err != nil {
		_ = os.Remove(path)
		return "", Invite{}, err
	}
	return code, inv, nil
}

// TakeInvite uses the invite with this code up, whatever comes of it:
// only the caller whose rename of the file succeeds has it.
func TakeInvite(root, code string, now time.Time) (Invite, error) {
	path := invitePath(root, code)
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		return Invite{}, err
	}
	mine := path + "." + hex.EncodeToString(raw) + takenSuffix
	if err := os.Rename(path, mine); errors.Is(err, os.ErrNotExist) {
		return Invite{}, ErrInvite
	} else if err != nil {
		return Invite{}, err
	}
	inv, err := readInvite(mine)
	_ = os.Remove(mine) // no longer good for anything
	if errors.Is(err, os.ErrNotExist) {
		return Invite{}, ErrInvite // withdrawn at the same moment
	}
	if err != nil {
		return Invite{}, err
	}
	if !now.Before(inv.Expires) || now.Before(inv.Created.Add(-MaxInviteValid)) {
		return Invite{}, ErrInvite
	}
	return inv, nil
}

// DropInvites withdraws a member's unused invites and returns how many.
func DropInvites(root, principal string) (int, error) {
	return dropInvites(root, func(i Invite) bool { return i.Principal == principal })
}

func dropInvites(root string, which func(Invite) bool) (int, error) {
	dir := filepath.Join(Dir(root), invitesDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n := 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") && !strings.HasSuffix(e.Name(), takenSuffix) {
			continue
		}
		path := filepath.Join(dir, e.Name())
		// One that cannot be read is no good to anybody.
		if inv, err := readInvite(path); errors.Is(err, os.ErrNotExist) || (err == nil && !which(inv)) {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return n, err
		}
		n++
	}
	return n, nil
}

func readInvite(path string) (Invite, error) {
	var inv Invite
	data, err := os.ReadFile(path)
	if err != nil {
		return inv, err
	}
	if err := json.Unmarshal(data, &inv); err != nil {
		return inv, fmt.Errorf("invite: %w", err)
	}
	return inv, nil
}

// TakeInvite is TakeInvite on the store's data directory.
func (s *Store) TakeInvite(code string, now time.Time) (Invite, error) {
	return TakeInvite(s.root, code, now)
}
