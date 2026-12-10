package threads

import (
	"context"
	"encoding/json"
	"errors"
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
	Cov        Coverage `json:"cov"`
	Level      int      `json:"level"`
	Next       int      `json:"next"`             // next input of this level
	Inputs     []string `json:"inputs,omitempty"` // this level's inputs (levels ≥ 1)
	Notes      []string `json:"notes,omitempty"`  // this level's notes so far
	Evidence   []string `json:"evidence,omitempty"`
	Chunks     int      `json:"chunks"` // level-0 chunks
	ChunksRead int      `json:"chunks_read"`
	CharsRead  int      `json:"chars_read"`
	TotalChars int      `json:"total_chars"`
	Calls      int      `json:"calls"`
}

// EvidenceChars bounds the first-level notes kept on a memo as evidence
// of what was read.
const EvidenceChars = 256 << 10

// NewProgress starts a summary of the thread state cov, whose transcript
// has chunks chunks and total characters.
func NewProgress(cov Coverage, chunks, total int) *Progress {
	return &Progress{Cov: cov, Chunks: chunks, TotalChars: total}
}

// Matches reports whether p is a summary of the thread state cov.
func (p *Progress) Matches(cov Coverage) bool { return p != nil && p.Cov.Equal(cov) }

// EvidenceText is the kept first-level notes, in order.
func (p *Progress) EvidenceText() string {
	var b strings.Builder
	for i, n := range p.Evidence {
		fmt.Fprintf(&b, "Part %d: %s\n\n", i+1, n)
	}
	if len(p.Evidence) < p.ChunksRead {
		fmt.Fprintf(&b, "[notes of parts %d to %d not kept: over the evidence bound]\n", len(p.Evidence)+1, p.ChunksRead)
	}
	return b.String()
}

func (p *Progress) keepEvidence(note string) {
	n := 0
	for _, e := range p.Evidence {
		n += len(e)
	}
	if len(p.Evidence) == p.ChunksRead-1 && n+len(note) <= EvidenceChars {
		p.Evidence = append(p.Evidence, note)
	}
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

// ChunkSource streams the level-0 chunks of the transcript in order to fn;
// fn returns ErrStopChunks to stop early.
type ChunkSource func(ctx context.Context, fn func(i int, c Chunk) error) error

// ErrStopChunks stops a ChunkSource early without an error.
var ErrStopChunks = errors.New("stop")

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
// save is called after every successful call. src streams the level-0
// chunks of the transcript p belongs to (only the chunks from p.Next on
// are used; one is held at a time).
func Advance(ctx context.Context, p *Progress, src ChunkSource, call ModelCall, save func(*Progress) error) (string, bool, error) {
	note := func(prompt string, input int) (string, error) {
		a, err := call(ctx, prompt)
		if err != nil {
			return "", err
		}
		p.Calls++
		n, err := CheckNote(a, input)
		if err != nil {
			return "", err
		}
		n, _ = CutChars(n, NoteChars)
		return n, nil
	}
	if p.Level == 0 && p.Next < p.Chunks {
		seen := 0
		err := src(ctx, func(i int, c Chunk) error {
			seen = i + 1
			if i < p.Next {
				return nil
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			n, err := note(mapPrompt(i+1, p.Chunks, c.Text), utf8.RuneCountInString(c.Text))
			if err != nil {
				return err
			}
			p.Notes = append(p.Notes, n)
			p.Next++
			p.ChunksRead++
			p.CharsRead += c.Chars
			p.keepEvidence(n)
			return save(p)
		})
		if err != nil && !errors.Is(err, ErrStopChunks) {
			return "", false, err
		}
		if p.Next < p.Chunks || seen != p.Chunks {
			return "", false, fmt.Errorf("%w: the transcript has %d chunks, progress expects %d", ErrInvalid, seen, p.Chunks)
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return "", false, err
		}
		if p.Level > 0 && p.Next < len(p.Inputs) {
			i := p.Next
			n, err := note(combinePrompt(i+1, len(p.Inputs), p.Inputs[i]), utf8.RuneCountInString(p.Inputs[i]))
			if err != nil {
				return "", false, err
			}
			p.Notes = append(p.Notes, n)
			p.Next++
			if err := save(p); err != nil {
				return "", false, err
			}
			continue
		}
		inputs := p.Chunks
		if p.Level > 0 {
			inputs = len(p.Inputs)
		}
		groups := packNotes(p.Notes)
		if len(groups) <= 1 {
			a, err := call(ctx, reducePrompt(strings.Join(groups, ""), p.TotalChars))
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
		if len(groups) >= inputs {
			return "", false, fmt.Errorf("%w: notes do not shrink", ErrBadOutput)
		}
		p.Level++
		p.Inputs, p.Notes, p.Next = groups, nil, 0
		if err := save(p); err != nil {
			return "", false, err
		}
	}
}
