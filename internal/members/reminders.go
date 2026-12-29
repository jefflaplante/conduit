package members

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// A member's reminders and scheduled tasks, members/<id>/reminders.json.
// They are the member's own: no job of the owner's is in here, and nothing
// in here can be a shell command.

// RemindersFile is the file's name inside a member's directory.
const RemindersFile = "reminders.json"

// Bounds on one reminder.
const (
	MaxReminderText      = 1000 // characters
	MinReminderInterval  = 15 * time.Minute
	MinTaskInterval      = time.Hour
	maxRemindersFileSize = 1 << 20
)

// Reminder refusals. Their text is shown to the member.
var (
	ErrRemindersOff   = errors.New("reminders are switched off for this account")
	ErrReminderLimit  = errors.New("the limit of reminders is reached; delete one first")
	ErrNoReminder     = errors.New("there is no reminder with that number")
	ErrReminderTooFew = errors.New("say what the reminder is about")
)

// Reminder is one entry. A plain one is a text delivered at its time; a
// task is worked on by the assistant then, and its answer is delivered.
type Reminder struct {
	ID   string `json:"id"` // a small number, never used again
	Text string `json:"text"`
	Task bool   `json:"task,omitempty"`
	// Schedule is a cron expression, with CRON_TZ= when it has a zone of
	// its own; empty runs once.
	Schedule string `json:"schedule,omitempty"`
	// At is when it is due next.
	At time.Time `json:"at"`
	// SessionKey is the conversation it was made in.
	SessionKey string    `json:"session_key,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	// Tries counts the runs begun for At, so a run that ends the gateway
	// is not begun for ever; NotBefore holds the next one back.
	Tries     int        `json:"tries,omitempty"`
	NotBefore *time.Time `json:"not_before,omitempty"`
	LastRun   *time.Time `json:"last_run,omitempty"`
}

// Due reports whether r should run at now.
func (r Reminder) Due(now time.Time) bool {
	return !now.Before(r.At) && (r.NotBefore == nil || !now.Before(*r.NotBefore))
}

// ReminderBook is the content of the file.
type ReminderBook struct {
	Version int        `json:"version"`
	Next    int        `json:"next"`
	Items   []Reminder `json:"items"`
}

// Get returns the entry with id.
func (b *ReminderBook) Get(id string) *Reminder {
	for i := range b.Items {
		if b.Items[i].ID == id {
			return &b.Items[i]
		}
	}
	return nil
}

// Add appends r with the next number and returns it.
func (b *ReminderBook) Add(r Reminder) Reminder {
	b.Next++
	r.ID = strconv.Itoa(b.Next)
	b.Items = append(b.Items, r)
	return r
}

// Remove drops the entry with id.
func (b *ReminderBook) Remove(id string) bool {
	for i := range b.Items {
		if b.Items[i].ID == id {
			b.Items = append(b.Items[:i], b.Items[i+1:]...)
			return true
		}
	}
	return false
}

// RemindersOn reports whether m may have reminders: everyone but a guest,
// unless the owner set the limit to none.
func (m Member) RemindersOn() bool { return m.Kind != KindGuest && m.Limits.MaxReminders >= 0 }

// MaxTileRefreshes caps the tiles on m's home screen that refresh on a
// timer. Each refresh is a turn of the member's, so the least time between
// two of one tile is MinTaskInterval.
const MaxTileRefreshes = 6

// HomeExtrasOn reports whether m may set page layouts, rules, tile sizes
// and refreshes on their home screen: everyone with a home but a guest.
func (m Member) HomeExtrasOn() bool { return m.HomeOn() && m.Kind != KindGuest }

// RefreshOn reports whether m's tiles refresh on a timer. The owner's
// switch for scheduled work (reminders off) covers them.
func (m Member) RefreshOn() bool { return m.HomeExtrasOn() && m.RemindersOn() }

func (s *Store) readReminders(id string) (*ReminderBook, error) {
	path := filepath.Join(s.MemberDir(id), RemindersFile)
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return &ReminderBook{Version: 1}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read reminders: %w", err)
	}
	if !st.Mode().IsRegular() || st.Size() > maxRemindersFileSize {
		return nil, errors.New("read reminders: not a regular file of a sensible size")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read reminders: %w", err)
	}
	var b ReminderBook
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, fmt.Errorf("reminders are not valid JSON: %w", err)
	}
	return &b, nil
}

// Reminders returns member id's reminders.
func (s *Store) Reminders(id string) ([]Reminder, error) {
	s.remindersMu.Lock()
	defer s.remindersMu.Unlock()
	b, err := s.readReminders(id)
	if err != nil {
		return nil, err
	}
	return b.Items, nil
}

// ChangeReminders applies change to member id's reminders and saves them;
// an error from it leaves them as they were.
func (s *Store) ChangeReminders(id string, change func(*ReminderBook) error) error {
	// Not for a member who is gone: a purge must not see its directory
	// come back.
	if _, err := s.Check(id); err != nil {
		return err
	}
	s.remindersMu.Lock()
	defer s.remindersMu.Unlock()
	b, err := s.readReminders(id)
	if err != nil {
		return err
	}
	if err := change(b); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	dir := s.MemberDir(id)
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return fmt.Errorf("save reminders: %w", err)
	}
	return writeFileAtomic(filepath.Join(dir, RemindersFile), raw)
}
