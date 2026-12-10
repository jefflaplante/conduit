package threads

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"
)

// Paged history (Phase 2). A page is cut by message count and by bytes, so
// a frame stays far below what a client socket accepts even when single
// messages are huge (tool-heavy replies, pasted logs).

// History limits. Every byte figure is the size of the JSON as sent
// (encoded with HTML escaping off), not of the stored text: a page of
// quote-heavy or control-character text costs more on the wire than in the
// database.
const (
	DefaultPageLimit = 50
	MaxPageLimit     = 100
	DefaultPageBytes = 256 << 10
	// MaxPageBytes caps a thread_history frame.
	MaxPageBytes = 1 << 20
	// MaxMessageBytes is the encoded size a message's content is cut to
	// in a page; the rest is read with thread_message_get.
	MaxMessageBytes = 64 << 10
	// MaxGetBytes caps a thread_message_get frame; a longer message is
	// read in ranges (offset).
	MaxGetBytes = 1 << 20
	// FrameReserve is what a frame's envelope and other fields may take
	// beyond its messages.
	FrameReserve = 4 << 10
	// MaxFrameBytes is the hard limit no thread frame may exceed.
	MaxFrameBytes = 2 << 20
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
	Offset    int // byte offset of Content in the full text (ranged reads)

	rowid int64  // insertion order (cursor for "after")
	ts    string // stored timestamp (display order, cursor for "before")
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
	if r.MaxBytes < 2*FrameReserve {
		r.MaxBytes = 2 * FrameReserve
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

// runeJSONLen is how many bytes r takes inside a JSON string encoded by
// encoding/json with HTML escaping off.
func runeJSONLen(r rune, size int) int {
	switch {
	case r == '"' || r == '\\':
		return 2
	case r == '\n' || r == '\r' || r == '\t':
		return 2
	case r < 0x20:
		return 6
	case r == '\u2028' || r == '\u2029':
		return 6
	case r == utf8.RuneError && size == 1:
		return 3 // invalid byte, written as U+FFFD (3 bytes)
	}
	return size
}

// JSONStringLen is the size of s encoded as a JSON string (quotes
// included) by encoding/json with HTML escaping off.
func JSONStringLen(s string) int {
	n := 2
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		n += runeJSONLen(r, size)
		i += size
	}
	return n
}

// CutEncoded returns the longest prefix of s (on a rune boundary) whose
// JSON string encoding is at most max bytes, and whether it cut.
func CutEncoded(s string, max int) (string, bool) {
	n := 2
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		w := runeJSONLen(r, size)
		if n+w > max {
			return s[:i], true
		}
		n += w
		i += size
	}
	return s, false
}

// wireMessage mirrors protocol.ThreadMessage, field for field, so the size
// of a message as sent is measured here without importing the protocol.
type wireMessage struct {
	ID        string      `json:"id"`
	Role      string      `json:"role"`
	Content   string      `json:"content"`
	Timestamp string      `json:"timestamp"`
	Kind      string      `json:"kind,omitempty"`
	Media     []wireMedia `json:"media,omitempty"`
	Truncated bool        `json:"truncated,omitempty"`
	Length    int         `json:"length,omitempty"`
	Offset    int         `json:"offset,omitempty"`
}

type wireMedia struct {
	ID string `json:"id"`
}

// EncodedSize is the size of m as one element of a messages array (its
// JSON with HTML escaping off, plus the separating comma).
func EncodedSize(m Message) int {
	w := wireMessage{ID: m.ID, Role: m.Role, Content: m.Content, Kind: m.Kind,
		Truncated: m.Truncated, Length: m.Length, Offset: m.Offset}
	if !m.Timestamp.IsZero() {
		w.Timestamp = m.Timestamp.UTC().Format(time.RFC3339)
	}
	for _, id := range m.Media {
		w.Media = append(w.Media, wireMedia{ID: id})
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(w); err != nil {
		return len(m.Content)*6 + 512
	}
	return b.Len() // the encoder's newline stands for the comma
}

// cutMessage cuts m's content so its encoded content is at most max.
func cutMessage(m Message, max int) Message {
	if c, cut := CutEncoded(m.Content, max); cut {
		m.Length = len(m.Content)
		m.Content = c
		m.Truncated = true
	}
	return m
}

// FitPage cuts every message to MaxMessageBytes (encoded; less when the
// budget is smaller, so even a lone message fits) and keeps
// messages, in the order given (walk order: outward from the anchor), while
// their encoded size fits in maxBytes less FrameReserve. The first message
// is always kept, so a page always advances. more reports whether messages
// were left out by the budget.
func FitPage(walk []Message, maxBytes int) (kept []Message, more bool) {
	budget := maxBytes - FrameReserve
	// One message alone must fit the budget too.
	contentCap := MaxMessageBytes
	if c := budget - 512; c < contentCap {
		contentCap = c
	}
	total := 0
	for i, m := range walk {
		m = cutMessage(m, contentCap)
		cost := EncodedSize(m)
		if i > 0 && total+cost > budget {
			return kept, true
		}
		total += cost
		kept = append(kept, m)
	}
	return kept, false
}

// ClientText is content as a client decodes it from JSON: every invalid
// byte becomes U+FFFD, as encoding/json writes it.
func ClientText(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			b.WriteRune(utf8.RuneError)
		} else {
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

// Range returns the part of content that starts at byte offset (moved
// forward to a rune start) and whose encoded size is at most maxBytes less
// FrameReserve. Content that is not valid UTF-8 is read as the text the
// client receives (invalid bytes as U+FFFD), so offsets agree with it.
func Range(content string, offset, maxBytes int) (part string, start, length int, more bool) {
	content = ClientText(content)
	length = len(content)
	if offset < 0 {
		offset = 0
	}
	if offset > length {
		offset = length
	}
	for offset < length && !utf8.RuneStart(content[offset]) {
		offset++
	}
	if maxBytes <= 0 || maxBytes > MaxGetBytes {
		maxBytes = MaxGetBytes
	}
	if maxBytes < 2*FrameReserve {
		maxBytes = 2 * FrameReserve
	}
	part, more = CutEncoded(content[offset:], maxBytes-FrameReserve)
	return part, offset, length, more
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
