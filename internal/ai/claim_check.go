package ai

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strings"
	"sync/atomic"
)

// The claim check stops a reply from reporting an action the turn never
// took. Weaker models answer "Deleted ✓" without a tool call, and because
// stored history is text only, a later turn reads that sentence back as
// fact and repeats it. The check has three parts, all decided by the
// gateway from its own record of the turn (ToolRecord), never by the model:
//
//  1. Challenge: a final reply that reports a completed action which no
//     successful tool call of the turn could have done is sent back once
//     with the turn's real tool record. The model may then make the calls
//     or correct its reply.
//  2. Note: when the reply after the challenge still makes the claim, the
//     gateway appends UnverifiedNote, so the reader sees it is unbacked.
//  3. Record: the turn's tool record is stored with the reply and shown to
//     the model in later turns (HistoryRecordLine), so an earlier claim is
//     always read next to what actually ran.
//
// The claim detector is a heuristic over English text. A miss costs
// nothing new; a false alarm costs one extra round trip.

var claimCheckOff atomic.Bool

// SetClaimCheck turns the challenge and the note on or off (config
// `tools.claim_check`). The stored tool record is kept either way.
func SetClaimCheck(on bool) { claimCheckOff.Store(!on) }

// ClaimCheckEnabled reports whether replies are checked.
func ClaimCheckEnabled() bool { return !claimCheckOff.Load() }

// Verbs a reply uses to report a finished change. deleteVerbs need a call
// that could remove something; the others any call that could change
// something.
const (
	deleteVerbs = `deleted|removed|cleaned up|cleared out|cleared|purged|wiped|dismissed|revoked|uninstalled|gone`
	writeVerbs  = `created|written|wrote|saved|updated|edited|modified|renamed|moved|sent|restarted|scheduled|cancell?ed|installed|published|applied|stored|added|fixed|archived|approved|committed|pushed|deployed|enabled|disabled`
)

// claimRe finds "I've deleted", "Deleted the file", "has been removed",
// "is now gone". Group 1 is the verb. A negation between the lead-in and
// the verb ("was not deleted") does not match.
var claimRe = regexp.MustCompile(`(?i)(?:` +
	// first person
	`\bI(?:['’]ve| have|['’]d| had)?\s+(?:(?:just|now|already|also|then|successfully|went ahead and)\s+)*` +
	`|` + // a sentence or list item that opens with the participle
	`(?:^|[\n.!:;✅✓✔•*_—–-]\s*)(?:(?:successfully|all|both|now|also)\s+)*` +
	`|` + // passive and state forms
	`\b(?:has|have|was|were|is|are|been|got)\s+(?:(?:now|been|all|both|also|already|successfully)\s+)*` +
	`)(` + deleteVerbs + `|` + writeVerbs + `)\b`)

var deleteVerbRe = regexp.MustCompile(`(?i)^(?:` + deleteVerbs + `)$`)

// hedgeRe marks a reply that, after the challenge, speaks about an earlier
// turn or about something that did not happen. Such a reply gets no note.
var hedgeRe = regexp.MustCompile(`(?i)\b(?:earlier|previous(?:ly)?|last turn|before|at the time|` +
	`fail(?:ed|s|ure)?|couldn['’]?t|could not|unable|didn['’]?t|did not|wasn['’]?t|was not|` +
	`haven['’]?t|have not|hasn['’]?t|has not|not (?:yet|been|able)|still (?:there|exists?|present)|` +
	`can(?:no|['’])t|refused|denied|blocked|unverified|no tool)\b`)

// codeSpanRe matches fenced blocks and inline code, which quote output
// rather than speak for the model.
var codeSpanRe = regexp.MustCompile("(?s)```.*?```|`[^`\n]*`")

// actionClaim returns the first reported action in content: the matched
// phrase and whether its verb is a removal.
func actionClaim(content string) (phrase string, isDelete, ok bool) {
	text := codeSpanRe.ReplaceAllString(content, " ")
	m := claimRe.FindStringSubmatchIndex(text)
	if m == nil {
		return "", false, false
	}
	verb := text[m[2]:m[3]]
	// Quote the clause around the verb for the challenge.
	start, end := m[0], m[3]
	for end < len(text) && end-m[3] < 60 && !strings.ContainsRune(".!?\n", rune(text[end])) {
		end++
	}
	return OneLine(strings.TrimLeft(text[start:end], "\n.!:;•*_—–- ✅✓✔"), 120), deleteVerbRe.MatchString(verb), true
}

// UnbackedClaim returns the phrase of content that reports a completed
// action no record backs, or "". A removal needs a successful call of
// ToolKindDelete; any other change a successful call that is not
// ToolKindRead.
func UnbackedClaim(content string, recs []ToolRecord) string {
	phrase, isDelete, ok := actionClaim(content)
	if !ok {
		return ""
	}
	for _, r := range recs {
		if !r.OK {
			continue
		}
		if r.Kind == ToolKindDelete || (!isDelete && r.Kind == ToolKindWrite) {
			return ""
		}
	}
	return phrase
}

// StillUnbacked is UnbackedClaim for the reply that follows a challenge:
// a reply that now speaks of an earlier turn, or says the action did not
// happen, is accepted.
func StillUnbacked(content string, recs []ToolRecord) string {
	phrase := UnbackedClaim(content, recs)
	if phrase == "" || hedgeRe.MatchString(codeSpanRe.ReplaceAllString(content, " ")) {
		return ""
	}
	return phrase
}

// ClaimChallenge is the gateway's message to the model when its reply
// reports phrase and the turn's records do not back it.
func ClaimChallenge(phrase string, recs []ToolRecord) string {
	ran := FormatLedger(recs)
	if ran == "" {
		ran = "none"
	}
	return fmt.Sprintf("[Gateway check, not written by the user] Your reply reports a completed action (%q), "+
		"but the gateway's record of this turn has no successful tool call that could have done it.\n"+
		"Tool calls this turn: %s.\n"+
		"Do exactly one of these now:\n"+
		"1. Make the tool call(s) that perform the action, then check the result with a second call "+
		"(list the directory, list the tiles) and report what that output shows.\n"+
		"2. Rewrite your reply so it says plainly what was done and what was not. "+
		"If you meant an earlier turn, say so, and do not call it done unless you re-check it now.\n"+
		"Do not mention this check in your reply.", phrase, ran)
}

// UnverifiedNote is appended to a delivered reply that still reports an
// unbacked action after the challenge.
const UnverifiedNote = "\n\n_Gateway note: this reply reports a completed action, but no tool call in this turn did it. Treat it as unverified._"

// HistoryRecordLine is how a stored reply's tool record is shown to the
// model in a later turn, in front of the user message that follows the
// reply. ledger is FormatLedger's text ("" = no tool ran).
func HistoryRecordLine(ledger string, unverified bool) string {
	switch {
	case ledger == "" && unverified:
		return "[Gateway record of your previous reply: no tool call was made in that turn. Any action that reply reports did NOT happen then.]"
	case ledger == "":
		return ""
	case unverified:
		return "[Gateway record of your previous reply: tool calls actually made: " + ledger +
			". The reply reported an action these calls do not show; treat it as not done.]"
	default:
		return "[Gateway record of your previous reply: tool calls actually made: " + ledger + "]"
	}
}

type claimChallengedKey struct{}

// WithClaimChallenged marks ctx's turn as already challenged, so the tool
// loop does not challenge it a second time.
func WithClaimChallenged(ctx context.Context) context.Context {
	return context.WithValue(ctx, claimChallengedKey{}, true)
}

// ClaimChallenged reports whether the turn was already challenged.
func ClaimChallenged(ctx context.Context) bool {
	v, _ := ctx.Value(claimChallengedKey{}).(bool)
	return v
}

// challengeFirstReply runs the claim check on a turn's first reply when it
// has no tool calls (so the turn ran no tool at all). On a claim it asks the
// model once more with the challenge appended to req.Messages. It returns the
// reply to use and whether a challenge was sent; the returned reply may hold
// tool calls, which the caller runs through the tool loop with req as it now
// stands. A failed second call keeps the first reply.
func challengeFirstReply(ctx context.Context, provider Provider, req *GenerateRequest, resp *GenerateResponse, label string) (*GenerateResponse, bool) {
	if !ClaimCheckEnabled() || resp == nil || len(resp.ToolCalls) > 0 || strings.TrimSpace(resp.Content) == "" {
		return resp, false
	}
	phrase := UnbackedClaim(resp.Content, nil)
	if phrase == "" {
		return resp, false
	}
	log.Printf("[Router] (%s) claim check: reply reports %q with no tool call this turn; challenging once", label, phrase)
	n := len(req.Messages)
	msgs := append(req.Messages[:n:n],
		ChatMessage{Role: "assistant", Content: resp.Content, Reasoning: resp.Reasoning},
		ChatMessage{Role: "user", Content: ClaimChallenge(phrase, nil), Injected: true},
	)
	prev := req.Messages
	req.Messages = msgs
	second, err := provider.GenerateResponse(withCallPhase(ctx, "claim_check"), req)
	if err != nil || second == nil || (strings.TrimSpace(second.Content) == "" && len(second.ToolCalls) == 0) {
		log.Printf("[Router] (%s) claim check: second call gave nothing usable (err=%v); keeping the first reply", label, err)
		req.Messages = prev
		return resp, true
	}
	total := resp.Usage
	total.Add(second.Usage)
	second.Usage = total
	return second, true
}

// unverifiedAfterChallenge is the verdict on the reply of a turn that ran
// no tool: the claim it still makes after a challenge, quoted.
func unverifiedAfterChallenge(challenged bool, content string) string {
	if !challenged || !ClaimCheckEnabled() {
		return ""
	}
	if phrase := StillUnbacked(content, nil); phrase != "" {
		return fmt.Sprintf("%q", phrase)
	}
	return ""
}
