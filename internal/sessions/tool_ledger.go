package sessions

// Stored message metadata written by the turn pipeline for an assistant
// reply: what the turn's tools actually did, as the gateway recorded it
// (ai.FormatLedger). The history builder shows it to the model in later
// turns, so a reply's "done" is always read next to what ran.
const (
	// MetaToolLedger is the one-line tool record of the reply's turn.
	// Absent = a reply from before the record existed, or a turn that ran
	// no tool and claimed nothing.
	MetaToolLedger = "tool_ledger"
	// MetaClaimUnverified is "true" when the reply reported a completed
	// action that no tool call of its turn backed.
	MetaClaimUnverified = "claim_unverified"
)

// WithToolLedger adds a turn's tool record to a reply's metadata. Nothing
// is added for a turn that ran no tool and made no unverified claim.
func WithToolLedger(md map[string]string, ledger string, unverified bool) map[string]string {
	if ledger == "" && !unverified {
		return md
	}
	if md == nil {
		md = map[string]string{}
	}
	if ledger != "" {
		md[MetaToolLedger] = ledger
	}
	if unverified {
		md[MetaClaimUnverified] = "true"
	}
	return md
}

// ToolLedgerOf reads a stored reply's tool record: has is false when the
// message carries none.
func ToolLedgerOf(m Message) (ledger string, unverified, has bool) {
	if m.Role != "assistant" || m.Metadata == nil {
		return "", false, false
	}
	ledger = m.Metadata[MetaToolLedger]
	unverified = m.Metadata[MetaClaimUnverified] == "true"
	return ledger, unverified, ledger != "" || unverified
}
