// Package members is the household member registry of the multi-user
// design (phase 1): who the members are, whether they are enabled, and the
// limits the gateway applies to their turns. It is stdlib only.
//
// The registry is one file, <data_dir>/members/members.json (mode 0600 in a
// 0700 directory), written only by the `conduit member` CLI. It does not
// exist until the first `conduit member add`, and nothing in this package
// creates it on read, so an install without members is unchanged (NULL-1).
// It lives outside the workspace, so no indexer, search or file tool sees
// it, and the agent has no tool that writes it.
//
// The gateway reads it through Store, which re-reads the file when its
// modification time or size changes. A `conduit member disable` in another
// process therefore takes effect on the next ingress check without a
// restart.
package members

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"conduit/internal/principal"
)

// DirName is the members directory under the data directory, and FileName
// the registry file inside it.
const (
	DirName  = "members"
	FileName = "members.json"
)

// Kinds of member. A guest is a member with an expiry (design 6.4).
const (
	KindMember = "member"
	KindGuest  = "guest"
)

// Limits caps what a member's turns may spend (design 5.7). Zero values
// mean the defaults below; there is no "unlimited".
type Limits struct {
	DailyUSD   float64 `json:"daily_usd,omitempty"`
	MonthlyUSD float64 `json:"monthly_usd,omitempty"`
	// Model ("provider/model") is what the member's turns run on; ""
	// follows the gateway's default model. The gateway refuses the turn
	// when it cannot be used (unknown provider, no price, not in Models)
	// and never answers on another model instead.
	Model           string   `json:"model,omitempty"`
	Models          []string `json:"models,omitempty"`
	MaxTurnsPerHour int      `json:"max_turns_per_hour,omitempty"`
	MaxToolRounds   int      `json:"max_tool_rounds,omitempty"`
	WebSearchPerDay int      `json:"web_search_per_day,omitempty"`
	// TurnReserveUSD is set aside for each turn at admission: a turn is
	// refused when recorded spend plus this reserve exceeds a cap.
	TurnReserveUSD float64 `json:"turn_reserve_usd,omitempty"`

	// Memory turns on the member's own memory (phase 2): notes, profile,
	// Brain and search over their own conversations. `conduit member add`
	// sets it unless --no-memory; an entry written before phase 2 has no
	// field and so no memory until `conduit member set <name> --memory on`.
	// Turning it off hides the tools and the prompt sections and opens no
	// store; it deletes nothing.
	Memory bool `json:"memory,omitempty"`

	// Member memory (phase 2): caps on the member's own stores under
	// <data_dir>/members/<id>/. A write past a cap is refused with an
	// error that says which; nothing is evicted silently.
	MaxNotes        int   `json:"max_notes,omitempty"`
	MaxNoteBytes    int   `json:"max_note_bytes,omitempty"`
	MaxProfileBytes int   `json:"max_profile_bytes,omitempty"`
	MaxBrainEntries int   `json:"max_brain_entries,omitempty"`
	MaxStoreBytes   int64 `json:"max_store_bytes,omitempty"`

	// Sharing turns on the household tools for the member (phase 3):
	// Shared (the household space) and Relay (confirmed messages to the
	// owner and, when the household settings allow, to other members).
	// `conduit member add` sets it unless --no-sharing; an entry written
	// before phase 3 has no field and so no sharing until `conduit member
	// set <name> --sharing on`. It is separate from Memory. Turning it off
	// hides both tools, the published household notes and the member's
	// shared items from their turns, and makes them neither an audience
	// nor a relay target; it deletes nothing.
	Sharing bool `json:"sharing,omitempty"`

	// Caps on what the member writes to the household space: items
	// (notes, lists and list entries) they authored, one item's size, and
	// the bytes of all their items.
	MaxSharedItems     int   `json:"max_shared_items,omitempty"`
	MaxSharedItemBytes int   `json:"max_shared_item_bytes,omitempty"`
	MaxSharedBytes     int64 `json:"max_shared_bytes,omitempty"`

	// Home turns on the member's own home screen and the home devices the
	// owner granted them (phase 4, home.go). `conduit member add` leaves
	// it off (grants are needed anyway); `conduit member set <name> --home
	// on` turns it on. Off hides the Home tool, the member's home screen
	// and every device, and deletes nothing.
	Home bool `json:"home,omitempty"`
	// EntityCommandsPerHour caps the member's device commands (taps and
	// the agent's), on top of the gateway's per-device and global limits.
	EntityCommandsPerHour int `json:"entity_commands_per_hour,omitempty"`

	// Cameras lets the member see the owner's cameras through the camera
	// relay (config `cameras`): the list, stills and the live view. Off
	// unless `conduit member set <name> --cameras on`; never for a guest
	// (CamerasOn). It is its own switch: a home area grant never covers a
	// camera. Off refuses the member's very next camera request, a
	// running live view included, and deletes nothing.
	Cameras bool `json:"cameras,omitempty"`

	// Plugins names the plugins the member may use, of those whose config
	// entry lets members in (plugins.entries[].members). None unless
	// `conduit member set <name> --plugins a,b`; never for a guest
	// (PluginsOn). Taking a name off stops the member's instance and
	// refuses its tools from their next call; it deletes nothing.
	Plugins []string `json:"plugins,omitempty"`

	// Recordings lets a member who has the cameras also look back: the
	// stored detections and their stills. Off unless `conduit member set
	// <name> --recordings on`; it means nothing without Cameras
	// (RecordingsOn).
	Recordings bool `json:"recordings,omitempty"`

	// MaxReminders caps the member's reminders and scheduled tasks
	// (reminders.go); below 0 they have none. Never for a guest.
	MaxReminders int `json:"max_reminders,omitempty"`
}

// Default limits, applied to every zero field (design 5.7 proposal).
const (
	DefaultDailyUSD        = 2.00
	DefaultMonthlyUSD      = 30.00
	DefaultMaxTurnsPerHour = 60
	DefaultMaxToolRounds   = 12
	DefaultWebSearchPerDay = 100
	DefaultTurnReserveUSD  = 0.10

	DefaultMaxNotes        = 200
	DefaultMaxNoteBytes    = 16 << 10
	DefaultMaxProfileBytes = 4 << 10
	DefaultMaxBrainEntries = 1000
	DefaultMaxStoreBytes   = 32 << 20

	DefaultMaxSharedItems     = 200
	DefaultMaxSharedItemBytes = 8 << 10
	DefaultMaxSharedBytes     = 1 << 20

	DefaultEntityCommandsPerHour = 60

	DefaultMaxReminders = 20
)

// Effective returns l with defaults filled in.
func (l Limits) Effective() Limits {
	if l.DailyUSD <= 0 {
		l.DailyUSD = DefaultDailyUSD
	}
	if l.MonthlyUSD <= 0 {
		l.MonthlyUSD = DefaultMonthlyUSD
	}
	if l.MaxTurnsPerHour <= 0 {
		l.MaxTurnsPerHour = DefaultMaxTurnsPerHour
	}
	if l.MaxToolRounds <= 0 {
		l.MaxToolRounds = DefaultMaxToolRounds
	}
	if l.WebSearchPerDay <= 0 {
		l.WebSearchPerDay = DefaultWebSearchPerDay
	}
	if l.TurnReserveUSD <= 0 {
		l.TurnReserveUSD = DefaultTurnReserveUSD
	}
	if l.MaxReminders == 0 {
		l.MaxReminders = DefaultMaxReminders
	}
	if l.MaxNotes <= 0 {
		l.MaxNotes = DefaultMaxNotes
	}
	if l.MaxNoteBytes <= 0 {
		l.MaxNoteBytes = DefaultMaxNoteBytes
	}
	if l.MaxProfileBytes <= 0 {
		l.MaxProfileBytes = DefaultMaxProfileBytes
	}
	if l.MaxBrainEntries <= 0 {
		l.MaxBrainEntries = DefaultMaxBrainEntries
	}
	if l.MaxStoreBytes <= 0 {
		l.MaxStoreBytes = DefaultMaxStoreBytes
	}
	if l.MaxSharedItems <= 0 {
		l.MaxSharedItems = DefaultMaxSharedItems
	}
	if l.MaxSharedItemBytes <= 0 {
		l.MaxSharedItemBytes = DefaultMaxSharedItemBytes
	}
	if l.MaxSharedBytes <= 0 {
		l.MaxSharedBytes = DefaultMaxSharedBytes
	}
	if l.EntityCommandsPerHour <= 0 {
		l.EntityCommandsPerHour = DefaultEntityCommandsPerHour
	}
	return l
}

// ModelAllowed reports whether model may serve a member's turn. An empty
// Models list allows any priced model; otherwise an entry must equal the
// model or be a case-insensitive substring of it ("sonnet" allows
// "claude-sonnet-4-6").
func (l Limits) ModelAllowed(model string) bool {
	if len(l.Models) == 0 {
		return true
	}
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return false
	}
	for _, e := range l.Models {
		e = strings.ToLower(strings.TrimSpace(e))
		if e != "" && strings.Contains(m, e) {
			return true
		}
	}
	return false
}

// SplitModel splits a member's own model ("provider/model") at its first
// slash. The provider is lower case, as the router matches it.
func SplitModel(s string) (provider, model string, err error) {
	provider, model, ok := strings.Cut(strings.TrimSpace(s), "/")
	if !ok || provider == "" || model == "" || strings.ContainsAny(s, " \t\r\n") {
		return "", "", fmt.Errorf("model %q is not of the form provider/model", s)
	}
	return strings.ToLower(provider), model, nil
}

// Member is one registry entry.
type Member struct {
	ID          string     `json:"id"`
	DisplayName string     `json:"display_name"`
	Kind        string     `json:"kind"`
	CreatedAt   time.Time  `json:"created_at"`
	DisabledAt  *time.Time `json:"disabled_at,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	Limits      Limits     `json:"limits,omitempty"`
	// HomeGrants are the home devices the owner granted (phase 4).
	HomeGrants *HomeGrants `json:"home_grants,omitempty"`
}

// Active reports whether m may act at now: not disabled, not expired.
func (m Member) Active(now time.Time) bool {
	if m.DisabledAt != nil {
		return false
	}
	return m.ExpiresAt == nil || now.Before(*m.ExpiresAt)
}

// Principal returns m's principal.
func (m Member) Principal() principal.Principal {
	p, err := principal.Member(m.ID)
	if err != nil {
		return principal.System
	}
	return p
}

// Tombstone records a removed member. Its ID is never given to anyone
// again, so a later member can never reach the removed member's sessions
// (which stay stamped with that ID).
type Tombstone struct {
	ID        string    `json:"id"`
	RemovedAt time.Time `json:"removed_at"`
}

// File is the on-disk registry.
type File struct {
	Version int         `json:"version"`
	Members []Member    `json:"members"`
	Removed []Tombstone `json:"removed,omitempty"`
	// Household holds the owner's sharing choices (phase 3, household.go).
	// Absent means the defaults.
	Household *Household `json:"household,omitempty"`
}

const fileVersion = 1

// maxDisplayName bounds a display name (it is shown in the member prompt).
const maxDisplayName = 64

// Errors.
var (
	ErrNotFound = errors.New("no such member")
	ErrExists   = errors.New("member already exists")
	ErrRemoved  = errors.New("member id was used by a removed member and is never reused; pick another name")
)

// Dir returns the members directory under dataRoot.
func Dir(dataRoot string) string { return filepath.Join(dataRoot, DirName) }

// Path returns the registry path under dataRoot.
func Path(dataRoot string) string { return filepath.Join(Dir(dataRoot), FileName) }

// IDFromSlug turns a CLI name ("ana") into a member ID ("m_ana"). A name
// already carrying the prefix is kept.
func IDFromSlug(name string) (string, error) {
	name = strings.TrimSpace(name)
	if !strings.HasPrefix(name, principal.MemberPrefix) {
		name = principal.MemberPrefix + name
	}
	if _, err := principal.Member(name); err != nil {
		return "", err
	}
	return name, nil
}

// cleanDisplayName refuses control characters (the name is rendered into
// the member's system prompt) and bounds its length.
func cleanDisplayName(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("display name is required")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || unicode.Is(unicode.Cf, r) || r == ' ' || r == ' ' {
			return "", errors.New("display name must not contain control or invisible format characters")
		}
	}
	if len([]rune(s)) > maxDisplayName {
		return "", fmt.Errorf("display name is longer than %d characters", maxDisplayName)
	}
	return s, nil
}

// Load reads the registry at path. A missing file is an empty registry and
// is not created.
func Load(path string) (*File, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &File{Version: fileVersion}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read members registry: %w", err)
	}
	return parse(raw)
}

func parse(raw []byte) (*File, error) {
	var f File
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("members registry is not valid JSON: %w", err)
	}
	seen := make(map[string]bool, len(f.Members))
	for _, m := range f.Members {
		if _, err := principal.Member(m.ID); err != nil {
			return nil, fmt.Errorf("members registry: %w", err)
		}
		if seen[m.ID] {
			return nil, fmt.Errorf("members registry: duplicate member %s", m.ID)
		}
		seen[m.ID] = true
		if _, err := cleanDisplayName(m.DisplayName); err != nil {
			return nil, fmt.Errorf("members registry: member %s: %w", m.ID, err)
		}
		if m.Kind != KindMember && m.Kind != KindGuest {
			return nil, fmt.Errorf("members registry: member %s: kind %q (want %q or %q)", m.ID, m.Kind, KindMember, KindGuest)
		}
		// A lock, alarm panel, scene or script in a grant refuses the
		// whole registry (fail closed): it is a code rule, not a setting.
		if err := m.HomeGrants.validate(); err != nil {
			return nil, fmt.Errorf("members registry: member %s: home_grants: %w", m.ID, err)
		}
	}
	for _, r := range f.Removed {
		if seen[r.ID] {
			return nil, fmt.Errorf("members registry: removed member %s is also listed as a member", r.ID)
		}
	}
	if f.Household != nil {
		if err := f.Household.validate(); err != nil {
			return nil, fmt.Errorf("members registry: household: %w", err)
		}
	}
	if f.Version == 0 {
		f.Version = fileVersion
	}
	return &f, nil
}

// Save writes f to path atomically (temp file, fsync, rename) with mode
// 0600, creating the directory with mode 0700.
func Save(path string, f *File) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create members directory: %w", err)
	}
	sort.Slice(f.Members, func(i, j int) bool { return f.Members[i].ID < f.Members[j].ID })
	f.Version = fileVersion
	raw, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(path, raw); err != nil {
		return fmt.Errorf("write members registry: %w", err)
	}
	return nil
}

// writeFileAtomic replaces path with raw and a newline (temp file, fsync,
// rename), mode 0600.
func writeFileAtomic(path string, raw []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".members-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// Get returns the member with id.
func (f *File) Get(id string) (Member, bool) {
	for _, m := range f.Members {
		if m.ID == id {
			return m, true
		}
	}
	return Member{}, false
}

// Add appends a new member.
func (f *File) Add(id, displayName, kind string, now time.Time, expires *time.Time) (Member, error) {
	if _, err := principal.Member(id); err != nil {
		return Member{}, err
	}
	if _, ok := f.Get(id); ok {
		return Member{}, fmt.Errorf("%w: %s", ErrExists, id)
	}
	if f.WasRemoved(id) {
		return Member{}, fmt.Errorf("%w: %s", ErrRemoved, id)
	}
	name, err := cleanDisplayName(displayName)
	if err != nil {
		return Member{}, err
	}
	if kind == "" {
		kind = KindMember
	}
	if kind != KindMember && kind != KindGuest {
		return Member{}, fmt.Errorf("kind %q (want %q or %q)", kind, KindMember, KindGuest)
	}
	if kind == KindGuest && expires == nil {
		return Member{}, errors.New("a guest needs an expiry")
	}
	m := Member{ID: id, DisplayName: name, Kind: kind, CreatedAt: now.UTC(), ExpiresAt: expires}
	f.Members = append(f.Members, m)
	return m, nil
}

// SetSharing turns member id's household tools on or off (Limits.Sharing).
func (f *File) SetSharing(id string, on bool) error {
	for i := range f.Members {
		if f.Members[i].ID == id {
			f.Members[i].Limits.Sharing = on
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrNotFound, id)
}

// ErrGuestCameras refuses turning cameras on for a guest.
var ErrGuestCameras = errors.New("a guest never sees the cameras")

// SetCameras turns member id's camera access on or off (Limits.Cameras).
// A guest never has it.
func (f *File) SetCameras(id string, on bool) error {
	for i := range f.Members {
		if f.Members[i].ID == id {
			if on && f.Members[i].Kind == KindGuest {
				return fmt.Errorf("%w: %s", ErrGuestCameras, id)
			}
			f.Members[i].Limits.Cameras = on
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrNotFound, id)
}

// ErrGuestPlugins refuses giving a guest a plugin.
var ErrGuestPlugins = errors.New("a guest never has plugins")

// SetPlugins replaces the plugins member id may use (Limits.Plugins); the
// caller has checked the names against the config. A guest has none.
func (f *File) SetPlugins(id string, names []string) error {
	for i := range f.Members {
		if f.Members[i].ID == id {
			if len(names) > 0 && f.Members[i].Kind == KindGuest {
				return fmt.Errorf("%w: %s", ErrGuestPlugins, id)
			}
			f.Members[i].Limits.Plugins = append([]string(nil), names...)
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrNotFound, id)
}

// SetRecordings turns member id's look back at the cameras on or off
// (Limits.Recordings). A guest never has it.
func (f *File) SetRecordings(id string, on bool) error {
	for i := range f.Members {
		if f.Members[i].ID == id {
			if on && f.Members[i].Kind == KindGuest {
				return fmt.Errorf("%w: %s", ErrGuestCameras, id)
			}
			f.Members[i].Limits.Recordings = on
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrNotFound, id)
}

// PluginsOn is the plugins m is switched on for; a guest has none,
// whatever the entry says.
func (m Member) PluginsOn() []string {
	if m.Kind == KindGuest {
		return nil
	}
	return m.Limits.Plugins
}

// ErrGuestMemory refuses turning memory on for a guest.
var ErrGuestMemory = errors.New("a guest has no memory")

// SetMemory turns member id's memory on or off (Limits.Memory). A guest
// never has memory.
func (f *File) SetMemory(id string, on bool) error {
	for i := range f.Members {
		if f.Members[i].ID == id {
			if on && f.Members[i].Kind == KindGuest {
				return fmt.Errorf("%w: %s", ErrGuestMemory, id)
			}
			f.Members[i].Limits.Memory = on
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrNotFound, id)
}

// SetDisabled disables (at now) or re-enables the member with id.
func (f *File) SetDisabled(id string, disabled bool, now time.Time) error {
	for i := range f.Members {
		if f.Members[i].ID != id {
			continue
		}
		if disabled {
			if f.Members[i].DisabledAt == nil {
				t := now.UTC()
				f.Members[i].DisabledAt = &t
			}
		} else {
			f.Members[i].DisabledAt = nil
		}
		return nil
	}
	return fmt.Errorf("%w: %s", ErrNotFound, id)
}

// UpdateLimits applies change to member id's limits; an error from it
// leaves them as they were.
func (f *File) UpdateLimits(id string, change func(*Limits) error) (Member, error) {
	for i := range f.Members {
		if f.Members[i].ID == id {
			lim := f.Members[i].Limits
			if err := change(&lim); err != nil {
				return f.Members[i], err
			}
			f.Members[i].Limits = lim
			return f.Members[i], nil
		}
	}
	return Member{}, fmt.Errorf("%w: %s", ErrNotFound, id)
}

// WasRemoved reports whether id belongs to a removed member.
func (f *File) WasRemoved(id string) bool {
	for _, r := range f.Removed {
		if r.ID == id {
			return true
		}
	}
	return false
}

// Remove deletes the member with id from the registry and leaves a
// tombstone, so the id is never reused.
func (f *File) Remove(id string, now time.Time) error {
	for i := range f.Members {
		if f.Members[i].ID == id {
			f.Members = append(f.Members[:i], f.Members[i+1:]...)
			f.Removed = append(f.Removed, Tombstone{ID: id, RemovedAt: now.UTC()})
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ErrNotFound, id)
}
