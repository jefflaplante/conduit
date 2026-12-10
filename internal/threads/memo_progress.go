package threads

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// Progress is a summary in the making, saved on the memo row after every
// model call so a run that stops (budget, run limit, restart, error)
// continues where it was. It belongs to one state of the thread (the
// coverage tuple); a thread that changed starts again.
//
// Level 0 reads the transcript chunks in order and keeps a note per chunk.
// Each higher level packs the notes of the level below into groups of at
// most ChunkChars and keeps a note per group. When all the notes of a
// level fit one call, the final call writes the memo from them. Every
// chunk is read exactly once, and every note of a level is an input of
// the level above, so nothing is left out.
type Progress struct {
	Epoch      int64    `json:"epoch"`
	Messages   int      `json:"messages"`
	Activity   string   `json:"activity"`
	ArchivedAt string   `json:"archived_at"`
	Level      int      `json:"level"`
	Next       int      `json:"next"`             // next input of this level
	Inputs     []string `json:"inputs,omitempty"` // this level's inputs (levels ≥ 1)
	Notes      []string `json:"notes,omitempty"`  // this level's notes so far
	Chunks     int      `json:"chunks"`           // level-0 chunks
	ChunksRead int      `json:"chunks_read"`
	CharsRead  int      `json:"chars_read"`
	TotalChars int      `json:"total_chars"`
	Calls      int      `json:"calls"`
}

// NewProgress starts a summary of t's transcript.
func NewProgress(t Thread, chunks []Chunk, total int) *Progress {
	return &Progress{Epoch: t.Epoch, Messages: t.MessageCount, Activity: formatTime(t.LastActivityAt),
		ArchivedAt: formatTime(t.ArchivedAt), Chunks: len(chunks), TotalChars: total}
}

// Matches reports whether p is a summary of t as it is now.
func (p *Progress) Matches(t Thread) bool {
	return p != nil && p.Epoch == t.Epoch && p.Messages == t.MessageCount &&
		p.Activity == formatTime(t.LastActivityAt) && p.ArchivedAt == formatTime(t.ArchivedAt)
}

// Coverage is how much of the transcript the notes cover.
func (p *Progress) Coverage() string {
	switch {
	case p == nil || p.ChunksRead == 0:
		return CoverageNone
	case p.ChunksRead < p.Chunks:
		return CoveragePartial
	}
	return CoverageFull
}

func (p *Progress) encode() string {
	if p == nil {
		return ""
	}
	b, _ := json.Marshal(p)
	return string(b)
}

func decodeProgress(s string) *Progress {
	if s == "" {
		return nil
	}
	var p Progress
	if json.Unmarshal([]byte(s), &p) != nil {
		return nil
	}
	return &p
}

// ModelCall makes one summariser call.
type ModelCall func(ctx context.Context, prompt string) (Answer, error)

// packNotes groups notes in order into groups of at most ChunkChars.
func packNotes(notes []string) []string {
	var out []string
	var cur strings.Builder
	n := 0
	for i, note := range notes {
		line := fmt.Sprintf("Note %d: %s", i+1, note)
		l := utf8.RuneCountInString(line)
		if n > 0 && n+2+l > ChunkChars {
			out = append(out, cur.String())
			cur.Reset()
			n = 0
		}
		if n > 0 {
			cur.WriteString("\n\n")
			n += 2
		}
		cur.WriteString(line)
		n += l
	}
	if n > 0 {
		out = append(out, cur.String())
	}
	return out
}

// Advance continues p with call until the memo is written (returned with
// done true) or call fails (the error; p holds everything done so far).
// save is called after every successful call. chunks are the level-0
// chunks of the transcript p belongs to.
func Advance(ctx context.Context, p *Progress, chunks []Chunk, call ModelCall, save func(*Progress) error) (string, bool, error) {
	if len(chunks) != p.Chunks {
		return "", false, fmt.Errorf("%w: %d chunks, progress of %d", ErrInvalid, len(chunks), p.Chunks)
	}
	for {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		var inputs []string
		if p.Level == 0 {
			inputs = make([]string, len(chunks))
			for i, c := range chunks {
				inputs[i] = c.Text
			}
		} else {
			inputs = p.Inputs
		}
		if p.Next < len(inputs) {
			i := p.Next
			prompt := mapPrompt(i+1, len(inputs), inputs[i])
			if p.Level > 0 {
				prompt = combinePrompt(i+1, len(inputs), inputs[i])
			}
			a, err := call(ctx, prompt)
			if err != nil {
				return "", false, err
			}
			p.Calls++
			note, err := CheckAnswer(a)
			if err != nil {
				return "", false, err
			}
			note, _ = CutChars(note, NoteChars)
			p.Notes = append(p.Notes, note)
			p.Next++
			if p.Level == 0 {
				p.ChunksRead++
				p.CharsRead += chunks[i].Chars
			}
			if err := save(p); err != nil {
				return "", false, err
			}
			continue
		}
		groups := packNotes(p.Notes)
		if len(groups) <= 1 {
			a, err := call(ctx, reducePrompt(strings.Join(groups, "")))
			if err != nil {
				return "", false, err
			}
			p.Calls++
			text, err := CheckAnswer(a)
			if err != nil {
				return "", false, err
			}
			memo, err := CheckSummary(text, p.TotalChars)
			if err != nil {
				return "", false, err
			}
			return memo, true, nil
		}
		if len(groups) >= len(inputs) {
			return "", false, fmt.Errorf("%w: notes do not shrink", ErrBadOutput)
		}
		p.Level++
		p.Inputs, p.Notes, p.Next = groups, nil, 0
		if err := save(p); err != nil {
			return "", false, err
		}
	}
}
