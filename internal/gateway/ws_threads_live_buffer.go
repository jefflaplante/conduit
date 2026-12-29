package gateway

import (
	"encoding/json"
	"unicode/utf8"

	"conduit/internal/monitoring"
	"conduit/internal/protocol"
)

// The catch-up buffer of a live turn (threads.live.v1): what a connection
// that opens the session mid-turn is sent before the live frames. It is
// bounded by one byte budget over the encoded frames; tool events are kept
// with their args and result cut short (the whole result is in history);
// "thinking" ticks are not kept, only the latest one; past the budget the
// oldest frames other than reply text and open approval prompts go first,
// then the oldest reply text, and the catch-up says truncated.

const (
	liveMaxBytes     = 256 << 10 // encoded size of a turn's buffered frames
	liveToolFieldMax = 2 << 10   // a buffered tool event's args, and its result
	liveFrameExtra   = 96        // seq, mirror, by and catchup fields per frame
	livePromptsMax   = 16        // open approval prompts kept for catch-up
	livePromptMax    = 4 << 10   // a buffered prompt's text
)

// liveFrame is one buffered frame of a turn with its sequence number and
// its encoded size.
type liveFrame struct {
	seq  int
	msg  interface{} // a copy: *StreamDelta, *ToolEvent, *CommandResponse (prompt), *ThreadLiveMessage
	size int
	// text is a *StreamDelta frame's reply text: consecutive deltas are
	// appended here (amortised constant per delta; appending to the
	// frame's Delta string copied the whole reply so far on every delta).
	// The frame's own Delta is not kept up to date: read message().
	text []byte
}

// message is the frame as a joiner is sent it: a delta frame with the text
// merged so far.
func (f *liveFrame) message() interface{} {
	if d, ok := f.msg.(*protocol.StreamDelta); ok && f.text != nil {
		cp := *d
		cp.Delta = string(f.text)
		return &cp
	}
	return f.msg
}

// catchUpLocked queues for c the turn so far: its stream_start, the
// buffered frames with their own sequence numbers, and the latest thinking
// tick when nothing came after it. Callers hold lt.mu.
func (lt *wsLiveTurn) catchUpLocked(c *Client) {
	if lt.seen == nil {
		lt.seen = map[*Client]bool{}
	}
	lt.seen[c] = true
	if lt.start == nil {
		return
	}
	monitoring.Perf().LiveCatchups.Inc()
	late := len(lt.frames) > 0 || lt.seq > lt.startSeq
	start := lt.st(lt.start, lt.startSeq, true, late).(*protocol.StreamStart)
	start.Truncated = lt.truncated
	lt.enqueueLocked(c, start)
	last := lt.startSeq
	for i := range lt.frames {
		f := &lt.frames[i]
		lt.enqueueLocked(c, lt.st(f.message(), f.seq, true, true))
		lt.g.approvalAudience().add(promptCode(f.msg), c)
		last = f.seq
	}
	if t := lt.thinking; t != nil && t.seq > last {
		lt.enqueueLocked(c, lt.st(t.msg, t.seq, true, true))
	}
	// Approvals answered "yes" whose action still runs: no longer open.
	for _, f := range lt.resolving {
		lt.enqueueLocked(c, f)
	}
	if lt.wait != nil && c.TurnWaitCapable() {
		lt.enqueueLocked(c, lt.wait)
	}
}

// bufferLocked keeps a frame for catch-up within the budget, merging
// consecutive deltas. Callers hold lt.mu.
func (lt *wsLiveTurn) bufferLocked(msg interface{}, seq int) {
	switch m := msg.(type) {
	case *protocol.StreamDelta:
		if n := len(lt.frames); n > 0 {
			if last, ok := lt.frames[n-1].msg.(*protocol.StreamDelta); ok {
				lt.frames[n-1].text = append(lt.frames[n-1].text, m.Delta...)
				last.TMs = m.TMs // like seq: the merged frame is as new as its last delta
				add := jsonEscLen(m.Delta)
				lt.frames[n-1].seq = seq
				lt.frames[n-1].size += add
				lt.bytes += add
				lt.notePeakLocked()
				lt.trimLocked()
				return
			}
		}
		cp := *m
		lt.appendLocked(seq, &cp)
		lt.frames[len(lt.frames)-1].text = append(make([]byte, 0, 4*len(m.Delta)+64), m.Delta...)
	case *protocol.ToolEvent:
		cp := *m
		if a, cut := cutRunes(cp.Args, liveToolFieldMax); cut {
			cp.Args, cp.Truncated = a, true
		}
		if r, cut := cutRunes(cp.Result, liveToolFieldMax); cut {
			cp.Result, cp.Truncated = r, true
		}
		if cp.EventType == "thinking" {
			lt.thinking = &liveFrame{seq: seq, msg: &cp}
			return
		}
		lt.appendLocked(seq, &cp)
	case *protocol.CommandResponse:
		cp := *m
		if r, cut := cutRunes(cp.Response, livePromptMax); cut {
			cp.Response, cp.Truncated = r, true
		}
		lt.appendLocked(seq, &cp)
		lt.capPromptsLocked()
	case *protocol.ThreadLiveMessage:
		cp := *m
		lt.appendLocked(seq, &cp)
	default:
		return // stream_end, errors: the turn is over when they come
	}
	lt.trimLocked()
}

func (lt *wsLiveTurn) appendLocked(seq int, msg interface{}) {
	size := liveFrameExtra + len(lt.by)
	if b, err := json.Marshal(msg); err == nil {
		size += len(b)
	}
	lt.frames = append(lt.frames, liveFrame{seq: seq, msg: msg, size: size})
	lt.bytes += size
	lt.notePeakLocked()
}

// notePeakLocked remembers the buffer's largest size, before any trim.
// Callers hold lt.mu.
func (lt *wsLiveTurn) notePeakLocked() {
	if lt.bytes > lt.peakBytes {
		lt.peakBytes = lt.bytes
	}
}

// markTruncatedLocked records that the catch-up no longer holds the whole
// turn; the first time for a turn is counted. Callers hold lt.mu.
func (lt *wsLiveTurn) markTruncatedLocked() {
	if !lt.truncated {
		lt.truncated = true
		monitoring.Perf().LiveCatchupTruncations.Inc()
	}
}

// capPromptsLocked keeps at most livePromptsMax open prompts in the
// buffer, dropping the oldest (the catch-up then says truncated). Callers
// hold lt.mu.
func (lt *wsLiveTurn) capPromptsLocked() {
	n := 0
	for _, f := range lt.frames {
		if promptCode(f.msg) != "" {
			n++
		}
	}
	for i := 0; n > livePromptsMax && i < len(lt.frames); {
		if promptCode(lt.frames[i].msg) == "" {
			i++
			continue
		}
		lt.bytes -= lt.frames[i].size
		lt.frames = append(lt.frames[:i:i], lt.frames[i+1:]...)
		lt.markTruncatedLocked()
		n--
	}
}

// trimLocked drops buffered frames until the budget holds: the oldest
// frame that is neither reply text nor an open approval prompt first, then
// the oldest reply text (cut on a rune start when only part must go).
// Callers hold lt.mu.
func (lt *wsLiveTurn) trimLocked() {
	for lt.bytes > liveMaxBytes {
		i := -1
		for j, f := range lt.frames {
			if _, delta := f.msg.(*protocol.StreamDelta); !delta && promptCode(f.msg) == "" {
				i = j
				break
			}
		}
		if i < 0 {
			for j, f := range lt.frames {
				if _, delta := f.msg.(*protocol.StreamDelta); delta {
					i = j
					break
				}
			}
		}
		if i < 0 {
			return // only open prompts left: they stay
		}
		lt.markTruncatedLocked()
		f := &lt.frames[i]
		if _, ok := f.msg.(*protocol.StreamDelta); ok {
			over := lt.bytes - liveMaxBytes
			if cut, removed := escapedPrefixLen(f.text, over); cut < len(f.text) {
				f.text = f.text[cut:]
				f.size -= removed
				lt.bytes -= removed
				continue
			}
		}
		lt.bytes -= f.size
		lt.frames = append(lt.frames[:i:i], lt.frames[i+1:]...)
	}
}

// approvalResolvedLocked removes code's prompt from the catch-up buffer
// (a joiner never sees a prompt that is no longer open) and queues frame
// for the turn's live connections. Callers hold lt.mu.
func (lt *wsLiveTurn) approvalResolvedLocked(code string, frame *protocol.ApprovalResolved) {
	kept := lt.frames[:0]
	for _, f := range lt.frames {
		if promptCode(f.msg) == code {
			lt.bytes -= f.size
			continue
		}
		kept = append(kept, f)
	}
	lt.frames = kept
	if frame.Resolving {
		if lt.resolving == nil {
			lt.resolving = map[string]*protocol.ApprovalResolved{}
		}
		lt.resolving[code] = frame
	} else {
		delete(lt.resolving, code)
	}
	if s := lt.starter; s != nil && !s.Gone() && s.LiveCapable() {
		lt.enqueueLocked(s, frame)
	}
	for _, c := range lt.liveRecipientsLocked() {
		lt.enqueueLocked(c, frame)
	}
}

// stamp returns a copy of a turn frame with the live fields set (seq, and
// for mirrors mirror and by); frames of other types are returned as they
// are.
func stamp(msg interface{}, seq int, mirror bool, by string, catchup bool) interface{} {
	if !mirror {
		by = ""
	}
	switch m := msg.(type) {
	case *protocol.StreamStart:
		cp := *m
		cp.Seq, cp.Mirror, cp.By, cp.Catchup = seq, mirror, by, catchup
		cp.UserMessage = nil
		return &cp
	case *protocol.StreamDelta:
		cp := *m
		cp.Seq, cp.Mirror, cp.By, cp.Catchup = seq, mirror, by, catchup
		return &cp
	case *protocol.ToolEvent:
		cp := *m
		cp.Seq, cp.Mirror, cp.By, cp.Catchup = seq, mirror, by, catchup
		return &cp
	case *protocol.StreamEnd:
		cp := *m
		cp.Seq, cp.Mirror, cp.By = seq, mirror, by
		if m.Cancelled {
			cp.By = m.By // who stopped it, for every live connection
		}
		return &cp
	case *protocol.CommandResponse:
		cp := *m
		cp.Seq, cp.Mirror, cp.By, cp.Catchup = seq, mirror, by, catchup
		return &cp
	case *protocol.ErrorResponse:
		cp := *m
		cp.Seq, cp.Mirror, cp.By = seq, mirror, by
		return &cp
	case *protocol.ThreadLiveMessage:
		cp := *m // By is the sender of the folded message, not the starter
		cp.Seq, cp.Catchup = seq, catchup
		return &cp
	}
	return msg
}

// jsonEscLen is the length of s inside a JSON string as encoding/json
// writes it (HTML escaping on, as sendToClient marshals).
func jsonEscLen(s string) int {
	n := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			switch {
			case c == '"' || c == '\\' || c == '\n' || c == '\r' || c == '\t' || c == '\b' || c == '\f':
				n += 2
			case c < 0x20 || c == '<' || c == '>' || c == '&':
				n += 6
			default:
				n++
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && size == 1, r == ' ', r == ' ':
			n += 6
		default:
			n += size
		}
		i += size
	}
	return n
}

// escapedPrefixLen finds the shortest prefix of b, ending on a rune
// boundary, that holds at least n encoded bytes; it returns the prefix's
// length and its encoded size (len(b) when all of b must go).
func escapedPrefixLen(b []byte, n int) (int, int) {
	removed := 0
	i := 0
	for i < len(b) && removed < n {
		_, size := utf8.DecodeRune(b[i:])
		removed += jsonEscLen(string(b[i : i+size]))
		i += size
	}
	return i, removed
}

// cutRunes shortens s to at most max bytes on a rune start.
func cutRunes(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}
