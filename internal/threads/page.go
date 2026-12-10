package threads

import (
	"strings"
	"time"
	"unicode/utf8"
)

// Paged history (Phase 2). A page is cut by message count and by bytes, so
// a frame stays far below what a client socket accepts even when single
// messages are huge (tool-heavy replies, pasted logs).

// History limits.
const (
	DefaultPageLimit = 50
	MaxPageLimit     = 100
	DefaultPageBytes = 256 << 10
	MaxPageBytes     = 1 << 20
	// MaxMessageBytes is where a message in a page is cut; the whole of it
	// is fetched with thread_message_get.
	MaxMessageBytes = 64 << 10
	// MaxFullMessageBytes bounds thread_message_get.
	MaxFullMessageBytes = 3 << 20
)

// Message kinds.
const (
	KindSummary = "summary" // a compaction summary standing for older messages
)

// Message is one transcript row as a client sees it.
type Message struct {
	ID        string
	Role      string // user or assistant
	Content   string
	Timestamp time.Time
	Kind      string   // "" or KindSummary
	Media     []string // media ids the reader may fetch
	Truncated bool
	Length    int // full content length in bytes, set when Truncated
}

// PageRequest is a normalized thread_history request.
type PageRequest struct {
	Before, After string // anchor message ids; at most one
	Limit         int
	MaxBytes      int
}

// Normalize fills defaults and clamps limits.
func (r PageRequest) Normalize() PageRequest {
	if r.Limit <= 0 {
		r.Limit = DefaultPageLimit
	}
	if r.Limit > MaxPageLimit {
		r.Limit = MaxPageLimit
	}
	if r.MaxBytes <= 0 {
		r.MaxBytes = DefaultPageBytes
	}
	if r.MaxBytes > MaxPageBytes {
		r.MaxBytes = MaxPageBytes
	}
	return r
}

// Cut cuts s to at most max bytes on a rune boundary. It reports whether it
// cut.
func Cut(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	i := max
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i], true
}

// messageCost is what a message adds to a frame, roughly: its content plus
// a fixed allowance for the envelope fields.
func messageCost(m Message) int { return len(m.Content) + 160 + 80*len(m.Media) }

// FitPage cuts every message to MaxMessageBytes and keeps messages, in the
// order given (walk order: outward from the anchor), while they fit in
// maxBytes. The first message is always kept, so a page always advances.
// more reports whether messages were left out by the budget.
func FitPage(walk []Message, maxBytes int) (kept []Message, more bool) {
	total := 0
	for i, m := range walk {
		if c, cut := Cut(m.Content, MaxMessageBytes); cut {
			m.Length = len(m.Content)
			m.Content = c
			m.Truncated = true
		}
		cost := messageCost(m)
		if i > 0 && total+cost > maxBytes {
			return kept, true
		}
		total += cost
		kept = append(kept, m)
	}
	return kept, false
}

// Reverse reverses msgs in place and returns it.
func Reverse(msgs []Message) []Message {
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	return msgs
}

// MediaIDs splits the media_ids metadata value written by the WS chat path
// (comma separated) and keeps only well-formed ids.
func MediaIDs(v string, valid func(string) bool) []string {
	if v == "" {
		return nil
	}
	var out []string
	for _, id := range strings.Split(v, ",") {
		id = strings.TrimSpace(id)
		if id != "" && (valid == nil || valid(id)) {
			out = append(out, id)
		}
	}
	return out
}

// MetadataMediaIDs is the message metadata key holding the ids of the
// images a user sent with the message.
const MetadataMediaIDs = "media_ids"

// MetadataCompactionSummary marks a compaction summary row
// (internal/ai/compaction.go).
const MetadataCompactionSummary = "compaction_summary"

// SnippetRunes bounds a search snippet.
const SnippetRunes = 160

// Snippet returns at most SnippetRunes runes of text around the first
// case-insensitive occurrence of query (the start of text when not found),
// on one line.
func Snippet(text, query string) string {
	text = strings.Join(strings.Fields(text), " ")
	r := []rune(text)
	if len(r) <= SnippetRunes {
		return text
	}
	start := 0
	if q := strings.TrimSpace(query); q != "" {
		lower := []rune(strings.ToLower(text))
		ql := []rune(strings.ToLower(q))
		if i := indexRunes(lower, ql); i >= 0 {
			start = i - SnippetRunes/3
		}
	}
	if start < 0 {
		start = 0
	}
	if start+SnippetRunes > len(r) {
		start = len(r) - SnippetRunes
	}
	out := string(r[start : start+SnippetRunes])
	if start > 0 {
		out = "…" + string(r[start+1:start+SnippetRunes])
	}
	if start+SnippetRunes < len(r) {
		rr := []rune(out)
		out = string(rr[:len(rr)-1]) + "…"
	}
	return out
}

func indexRunes(s, sub []rune) int {
	if len(sub) == 0 || len(sub) > len(s) {
		return -1
	}
outer:
	for i := 0; i+len(sub) <= len(s); i++ {
		for j := range sub {
			if s[i+j] != sub[j] {
				continue outer
			}
		}
		return i
	}
	return -1
}
