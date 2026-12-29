package ssh

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	charmssh "github.com/charmbracelet/ssh"
	gossh "golang.org/x/crypto/ssh"

	"conduit/internal/principal"
)

// SSH keys of household members. They are kept in a file of their own,
// <data_dir>/members/authorized_keys, never in the owner's
// authorized_keys: every key there is the owner's, to this gateway, to one
// from before members had keys (a rollback must not turn a member into the
// owner) and to an sshd that may share the file. A line is an
// authorized_keys line whose one option names the member:
//
//	principal="m_alice" ssh-ed25519 AAAA... alice@laptop

// MemberKeysFile is the file's name in the members directory. It is called
// authorized_keys so that backups treat it as the owner's: a secret,
// restored only with --restore-ssh-keys.
const MemberKeysFile = "authorized_keys"

const principalOption = "principal="

// MemberKey is a member's key.
type MemberKey struct {
	Principal string // m_<name>
	KeyEntry
}

// optionPrincipal is the member named by a line's options: "" when they
// name none, ok false when they name one badly or more than one.
func optionPrincipal(options []string) (id string, ok bool) {
	for _, o := range options {
		v, found := strings.CutPrefix(o, principalOption)
		if !found {
			continue
		}
		v = strings.Trim(v, `"`)
		if p, err := principal.Parse(v); err != nil || !p.IsMember() || id != "" {
			return "", false
		}
		id = v
	}
	return id, true
}

// LoadMemberKeys reads the members' keys. A missing file is no keys; a line
// that does not name exactly one member is skipped, so it lets nobody in.
func LoadMemberKeys(path string) ([]MemberKey, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read members' SSH keys: %w", err)
	}
	var out []MemberKey
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, comment, options, _, err := gossh.ParseAuthorizedKey([]byte(line))
		if err != nil {
			continue
		}
		id, ok := optionPrincipal(options)
		if !ok || id == "" {
			continue
		}
		out = append(out, MemberKey{Principal: id, KeyEntry: KeyEntry{PublicKey: key, Comment: comment, Fingerprint: gossh.FingerprintSHA256(key)}})
	}
	return out, nil
}

// AddMemberKey ties a public key to member id. One key is one person: a key
// that is the owner's (ownerPath) or another member's is refused. It
// returns the key's fingerprint.
func AddMemberKey(path, ownerPath, id, keyData string) (string, error) {
	if p, err := principal.Parse(id); err != nil || !p.IsMember() {
		return "", fmt.Errorf("%q is not a member id (m_<name>)", id)
	}
	key, comment, _, _, err := gossh.ParseAuthorizedKey([]byte(strings.TrimSpace(keyData)))
	if err != nil {
		return "", fmt.Errorf("invalid public key: %w", err)
	}
	if _, err := os.Stat(ownerPath); err == nil {
		owned, err := LoadAuthorizedKeys(ownerPath)
		if err != nil {
			return "", err
		}
		for _, k := range owned {
			if charmssh.KeysEqual(key, k) {
				return "", errors.New("that key is one of the owner's; a member needs a key of their own")
			}
		}
	}
	keys, err := LoadMemberKeys(path)
	if err != nil {
		return "", err
	}
	fp := gossh.FingerprintSHA256(key)
	for _, k := range keys {
		if k.Fingerprint != fp {
			continue
		}
		if k.Principal == id {
			return fp, nil
		}
		return "", fmt.Errorf("that key is already %s's", k.Principal)
	}
	return fp, saveMemberKeys(path, append(keys, MemberKey{Principal: id, KeyEntry: KeyEntry{PublicKey: key, Comment: comment}}))
}

// OwnerKeysPath is path, or where the owner's keys are when it is empty.
func OwnerKeysPath(path string) string {
	if path == "" {
		return defaultAuthorizedKeysPath()
	}
	return path
}

// MemberOfKey is the member keyData is tied to in path, "" for none.
func MemberOfKey(path, keyData string) (string, error) {
	key, _, _, _, err := gossh.ParseAuthorizedKey([]byte(strings.TrimSpace(keyData)))
	if err != nil {
		return "", fmt.Errorf("invalid public key: %w", err)
	}
	keys, err := LoadMemberKeys(path)
	if err != nil {
		return "", err
	}
	for _, k := range keys {
		if charmssh.KeysEqual(key, k.PublicKey) {
			return k.Principal, nil
		}
	}
	return "", nil
}

// RemoveMemberKeys removes the members' keys that drop picks and returns
// how many there were.
func RemoveMemberKeys(path string, drop func(MemberKey) bool) (int, error) {
	keys, err := LoadMemberKeys(path)
	if err != nil {
		return 0, err
	}
	var keep []MemberKey
	for _, k := range keys {
		if !drop(k) {
			keep = append(keep, k)
		}
	}
	n := len(keys) - len(keep)
	if n == 0 {
		return 0, nil
	}
	return n, saveMemberKeys(path, keep)
}

func saveMemberKeys(path string, keys []MemberKey) error {
	var b bytes.Buffer
	b.WriteString("# SSH keys of household members, written by `conduit ssh-keys add --principal`.\n")
	for _, k := range keys {
		line := strings.TrimSpace(string(gossh.MarshalAuthorizedKey(k.PublicKey)))
		comment := strings.Map(func(r rune) rune {
			if r < ' ' || r == 0x7f {
				return -1
			}
			return r
		}, k.Comment)
		fmt.Fprintf(&b, "%s%q %s %s\n", principalOption, k.Principal, line, comment)
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".authorized_keys-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b.Bytes()); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// memberKeyStore caches the members' keys, re-read when the file changes.
// A file that cannot be read is no keys.
type memberKeyStore struct {
	path string

	mu      sync.Mutex
	modTime time.Time
	size    int64
	cached  []MemberKey
}

func (s *memberKeyStore) keys() []MemberKey {
	if s == nil || s.path == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	info, err := os.Stat(s.path)
	if err != nil {
		s.cached, s.modTime = nil, time.Time{}
		return nil
	}
	if !s.modTime.IsZero() && info.ModTime().Equal(s.modTime) && info.Size() == s.size {
		return s.cached
	}
	keys, err := LoadMemberKeys(s.path)
	if err != nil {
		log.Printf("[SSH] Failed to load members' keys, refusing them all: %v", err)
		s.cached, s.modTime = nil, time.Time{}
		return nil
	}
	s.cached, s.modTime, s.size = keys, info.ModTime(), info.Size()
	return keys
}

// member returns whose key it is. listed is true for every key in the
// members' file, also with id "" when a hand edit gave one key to two
// people: such a key is nobody's, and never the owner's.
func (s *memberKeyStore) member(key charmssh.PublicKey) (id string, listed bool) {
	if key == nil {
		return "", false
	}
	for _, k := range s.keys() {
		if !charmssh.KeysEqual(key, k.PublicKey) {
			continue
		}
		if listed && id != k.Principal {
			return "", true
		}
		id, listed = k.Principal, true
	}
	return id, listed
}
