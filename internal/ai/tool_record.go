package ai

import (
	"strings"
)

// ToolKind says what a tool call could have changed. It is what the claim
// check (claim_check.go) compares a reply's "I deleted …" against.
type ToolKind string

const (
	// ToolKindRead is a call that cannot change anything (Read, Glob, a
	// `list`/`get`/`status` action).
	ToolKindRead ToolKind = "read"
	// ToolKindWrite is a call that may create or change something.
	ToolKindWrite ToolKind = "write"
	// ToolKindDelete is a call that may remove something: an `rm` command,
	// a `delete`/`remove` action, or a tool whose effect the gateway cannot
	// see into (Code, Chain, a sub-agent).
	ToolKindDelete ToolKind = "delete"
)

// ToolRecord is one tool call of a turn as the gateway saw it: what was
// called and whether it succeeded. The model never writes these.
type ToolRecord struct {
	Tool    string   `json:"tool"`
	Summary string   `json:"summary,omitempty"` // the action and its main argument, shortened
	Kind    ToolKind `json:"kind"`
	OK      bool     `json:"ok"`
	Err     string   `json:"err,omitempty"` // shortened error text of a failed call
}

// ToolLedger is implemented by a ConversationResponse that knows which
// tools the turn ran. A response without it (a reply made silent, a mock)
// says nothing either way.
type ToolLedger interface {
	// ToolRecords returns the turn's calls in order; empty = no tool ran.
	ToolRecords() []ToolRecord
	// UnverifiedClaim is non-empty when the final reply still reports a
	// completed action that no call in ToolRecords backs, after the model
	// was asked once to act or correct itself. It quotes the claim.
	UnverifiedClaim() string
}

// Limits of the stored, replayed form of a ledger.
const (
	ledgerMaxRecords = 12
	ledgerMaxChars   = 900
)

// FormatLedger renders records on one line for the model and for the
// stored message metadata: "Bash `rm a.json` ok; Widget remove id=x FAILED:
// not found". Empty records give "".
func FormatLedger(recs []ToolRecord) string {
	if len(recs) == 0 {
		return ""
	}
	var b strings.Builder
	shown := recs
	if len(shown) > ledgerMaxRecords {
		// The last calls decide what a reply may claim; keep those.
		shown = shown[len(shown)-ledgerMaxRecords:]
		b.WriteString("(earlier calls omitted) ")
	}
	for i, r := range shown {
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(r.Tool)
		if r.Summary != "" {
			b.WriteString(" ")
			b.WriteString(r.Summary)
		}
		if r.OK {
			b.WriteString(" ok")
		} else {
			b.WriteString(" FAILED")
			if r.Err != "" {
				b.WriteString(": ")
				b.WriteString(r.Err)
			}
		}
	}
	out := b.String()
	if len(out) > ledgerMaxChars {
		out = cutRunes(out, ledgerMaxChars) + "…"
	}
	return out
}

// cutRunes shortens s to at most n bytes without splitting a rune.
func cutRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

// OneLine collapses whitespace runs in s to single spaces and cuts it to n
// bytes, so a command or an error fits a ledger entry.
func OneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return cutRunes(s, n) + "…"
	}
	return s
}
