package protocol

import "strings"

// AwaitingUserMarker is how the model says its reply ends by waiting on the
// user: an answer or a decision is needed before it can go on. The gateway
// asks for it only when a rich client is showing the conversation, removes
// it from the reply, and reports it as StreamEnd.AwaitingUser, so a client
// can mark a question differently from a plain reply without guessing from
// the wording.
const AwaitingUserMarker = "[[awaiting-user]]"

// SplitAwaitingUser removes the marker from the end of a reply and reports
// whether it was there. The marker anywhere else is left alone: it is only
// a signal as the reply's last thing.
func SplitAwaitingUser(reply string) (string, bool) {
	trimmed := strings.TrimRight(reply, " \t\r\n")
	if !strings.HasSuffix(trimmed, AwaitingUserMarker) {
		return reply, false
	}
	return strings.TrimRight(strings.TrimSuffix(trimmed, AwaitingUserMarker), " \t\r\n"), true
}

// AwaitingUserFilter keeps the marker out of a reply as it streams. Text
// goes in as it arrives; what comes out is everything except a tail that
// could still turn out to be the marker, which is held until more text
// shows it is not, or until Flush at the end of the stream.
type AwaitingUserFilter struct {
	held string
}

// Push takes the next piece of the reply and returns what can be shown.
func (f *AwaitingUserFilter) Push(delta string) string {
	s := f.held + delta
	trimmed := strings.TrimRight(s, " \t\r\n")
	keep := 0
	for k := min(len(AwaitingUserMarker), len(trimmed)); k > 0; k-- {
		if strings.HasSuffix(trimmed, AwaitingUserMarker[:k]) {
			keep = k
			break
		}
	}
	if keep == 0 {
		f.held = ""
		return s
	}
	cut := len(trimmed) - keep
	f.held = s[cut:]
	return s[:cut]
}

// Flush returns what is still held when the stream ends, unless it is the
// marker: a reply that really ends in "[" must not lose it.
func (f *AwaitingUserFilter) Flush() string {
	held := f.held
	f.held = ""
	if strings.TrimRight(held, " \t\r\n") == AwaitingUserMarker {
		return ""
	}
	return held
}
