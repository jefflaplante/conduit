// Package threads is the gateway's registry of a principal's conversations
// for rich clients (docs/rich-client.md, "Threads"): one row per thread in
// the gateway DB (`threads`, migration 22), each mapped to one session, plus
// a per-principal revision and settings row (`threads_meta`). Every device of
// a principal (the owner, or one household member) sees the same list.
//
// The package is standard library only (database/sql with no driver, and
// internal/ftsquery), so its rules are tested without a SQLite driver; the
// SQL is exercised by internal/threads/storetest. It never imports the
// gateway or the session store: the gateway passes in what a thread
// operation needs (a session key it created, a session deleter).
package threads

import (
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Limits.
const (
	// MaxOpen is how many threads a principal may have open, Main
	// included. Every thread-capable connection watches all of them, so it
	// is also the per-connection thread watch cap.
	MaxOpen = 24
	// MaxKept bounds the kept threads of one principal (archived threads
	// with keep set are never pruned, so this bounds what retention can
	// never reclaim).
	MaxKept = 200
	// MaxTitleRunes bounds a title.
	MaxTitleRunes = 80
	// MaxAdoptBatch bounds the threads one adopt frame may carry.
	MaxAdoptBatch = MaxOpen
	// MainID is the id of every principal's Main thread.
	MainID = "main"
	// MainTitle is Main's fixed title.
	MainTitle = "Main"
)

// Errors returned by Store operations. The gateway maps them to wire codes
// (Code).
var (
	ErrNotFound = errors.New("no such thread")
	ErrLimit    = errors.New("too many open threads")
	ErrKeepCap  = errors.New("too many kept threads")
	ErrInvalid  = errors.New("invalid thread request")
	ErrMain     = errors.New("the Main thread cannot be changed that way")
	ErrArchived = errors.New("the thread is archived")
	ErrConflict = errors.New("the session already belongs to another thread")
)

// Code returns the wire error code for err ("" for nil).
func Code(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrNotFound):
		return "not_found"
	case errors.Is(err, ErrLimit):
		return "thread_limit"
	case errors.Is(err, ErrKeepCap):
		return "keep_limit"
	case errors.Is(err, ErrArchived):
		return "archived"
	case errors.Is(err, ErrInvalid), errors.Is(err, ErrMain):
		return "invalid_request"
	case errors.Is(err, ErrConflict):
		return "forbidden"
	}
	return "unavailable"
}

// Thread is one row of the registry.
type Thread struct {
	ID         string
	Principal  string
	SessionKey string
	// HomeSessionKey is, for Main only, the chat's home session: where
	// Main returns on /home. Empty for other threads.
	HomeSessionKey string
	Main           bool
	Title          string
	TitleAuto      bool
	Position       int
	ArchivedAt     time.Time // zero: open
	// ArchivedBy is who archived it: ArchivedByUser, or anything else
	// (ArchivedBySystem, unknown) when the gateway did. Only a user's
	// archive is ever subject to retention.
	ArchivedBy       string
	Keep             bool
	StopOnDisconnect bool
	GraceSeconds     int
	Epoch            int64
	CreatedAt        time.Time
	UpdatedAt        time.Time

	// From the session row (read with the thread, not stored on it).
	LastActivityAt time.Time
	MessageCount   int
	SessionGone    bool // the session no longer exists
	// LastMessageID is the id of the session's last inserted user or
	// assistant message ("" when it has none), read in the statement that
	// read Epoch and MessageCount. Tool and system rows are passed over,
	// as in history, so it is always an id a history page can show; it is
	// what a newest Page returns as AfterCursor.
	LastMessageID string
}

// Who archived a thread.
const (
	ArchivedByUser   = "user"
	ArchivedBySystem = "system"
)

// UserArchived reports whether a user archived the thread (only such a
// thread is ever deleted by retention).
func (t Thread) UserArchived() bool { return t.Archived() && t.ArchivedBy == ArchivedByUser }

// Archived reports whether the thread is archived.
func (t Thread) Archived() bool { return !t.ArchivedAt.IsZero() }

// idRe is a client-made thread id: "t-" and up to 64 of [A-Za-z0-9_-].
var idRe = regexp.MustCompile(`^t-[A-Za-z0-9_-]{1,64}$`)

// ValidID reports whether id is a thread id a client may name: MainID or a
// client-made id.
func ValidID(id string) bool { return id == MainID || idRe.MatchString(id) }

// ValidClientID reports whether id is a client-made id (not Main).
func ValidClientID(id string) bool { return idRe.MatchString(id) }

// CleanTitle trims a title, turns control characters and runs of white
// space into single spaces and cuts it to MaxTitleRunes. ok is false when
// nothing is left.
func CleanTitle(s string) (string, bool) {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "")
	}
	var b strings.Builder
	space := false
	n := 0
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == ' ' || r == ' ' {
			space = b.Len() > 0
			continue
		}
		if !unicode.IsPrint(r) && !unicode.IsGraphic(r) {
			continue
		}
		if n >= MaxTitleRunes {
			break
		}
		if space {
			if n+1 >= MaxTitleRunes {
				break
			}
			b.WriteByte(' ')
			n++
			space = false
		}
		b.WriteRune(r)
		n++
	}
	out := b.String()
	return out, out != ""
}

// AcceptRename applies the auto-title rule: an automatic title (made by a
// client from the first message) replaces the title only while the title
// is still automatic, so two devices naming a fresh thread do not fight
// and never overwrite a name the user chose; a manual rename always
// applies and makes the title manual. It returns the new title and flag
// and whether anything changes.
func AcceptRename(cur Thread, title string, auto bool) (newTitle string, newAuto bool, changed bool) {
	if auto && !cur.TitleAuto {
		return cur.Title, cur.TitleAuto, false
	}
	if title == cur.Title && auto == cur.TitleAuto {
		return cur.Title, cur.TitleAuto, false
	}
	return title, auto, true
}

// OrderOpen returns the open threads' ids in the order given by want,
// Main first: ids in want that are open (and not Main) in that order, then
// every other open thread in its current order. Unknown and repeated ids
// in want are ignored. cur must be in current order.
func OrderOpen(cur []Thread, want []string) []string {
	open := make(map[string]bool, len(cur))
	var out []string
	for _, t := range cur {
		if t.Archived() {
			continue
		}
		if t.Main {
			out = append(out, t.ID)
			continue
		}
		open[t.ID] = true
	}
	placed := map[string]bool{}
	for _, id := range want {
		if open[id] && !placed[id] {
			placed[id] = true
			out = append(out, id)
		}
	}
	for _, t := range cur {
		if !t.Archived() && !t.Main && !placed[t.ID] {
			out = append(out, t.ID)
		}
	}
	return out
}
