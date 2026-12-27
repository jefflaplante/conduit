package prompteval

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"time"

	"conduit/internal/ai"
)

// ReadCallLog reads the gateway's LLM call log and its rotated files, oldest
// first. Lines that do not parse (a line cut by a crash) are skipped.
func ReadCallLog(path string, keep func(ai.CallRecord) bool) ([]ai.CallRecord, error) {
	paths := []string{path}
	for i := 1; ; i++ {
		p := fmt.Sprintf("%s.%d", path, i)
		if _, err := os.Stat(p); err != nil {
			break
		}
		paths = append([]string{p}, paths...)
	}
	var out []ai.CallRecord
	for _, p := range paths {
		f, err := os.Open(p)
		if errors.Is(err, fs.ErrNotExist) && len(paths) > 1 {
			continue // rotated away under us
		}
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			var rec ai.CallRecord
			if json.Unmarshal(sc.Bytes(), &rec) == nil && keep(rec) {
				out = append(out, rec)
			}
		}
		err = sc.Err()
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
	}
	return out, nil
}

// period is what the owner's own turns cost during one stretch of time.
type period struct {
	calls, errors        int
	turns                map[string]*liveTurn
	prompt, cached, toks int
}

type liveTurn struct {
	calls     int
	latency   float64
	firstText float64 // of the turn's first call; 0 = none
}

// CallsReport compares real traffic before and after a moment, such as the
// install of a new prompt. It reads the main agent's calls only. The two
// sides answered different questions, so it can show that caching or speed
// moved, not that a prompt is better.
func CallsReport(records []ai.CallRecord, split time.Time) string {
	before, after := newPeriod(), newPeriod()
	for _, r := range records {
		ts, err := time.Parse(time.RFC3339, r.TS)
		if err != nil || r.AgentKind == "subagent" || r.TurnID == "" || strings.HasPrefix(r.Phase, "side-call") {
			continue
		}
		p := before
		if !ts.Before(split) {
			p = after
		}
		p.add(r)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "| | before %s | after |\n|---|---|---|\n", split.Format("2006-01-02 15:04 MST"))
	row := func(name, format string, of func(*period) float64) {
		fmt.Fprintf(&b, "| %s | "+format+" | "+format+" |\n", name, of(before), of(after))
	}
	row("turns", "%.0f", func(p *period) float64 { return float64(len(p.turns)) })
	row("model calls per turn", "%.2f", func(p *period) float64 { return ratio(p.calls, len(p.turns)) })
	row("failed calls", "%.0f", func(p *period) float64 { return float64(p.errors) })
	row("prompt tokens per call", "%.0f", func(p *period) float64 { return ratio(p.prompt, p.calls) })
	row("served from cache", "%.0f%%", func(p *period) float64 { return 100 * ratio(p.cached, p.prompt) })
	row("output tokens per turn", "%.0f", func(p *period) float64 { return ratio(p.toks, len(p.turns)) })
	first := func(t *liveTurn) float64 { return t.firstText }
	row("first text, median", "%.2f s", func(p *period) float64 { return percentile(p.values(first), 0.5) })
	row("first text, p90", "%.2f s", func(p *period) float64 { return percentile(p.values(first), 0.9) })
	total := func(t *liveTurn) float64 { return t.latency }
	row("seconds in model calls per turn, median", "%.1f s", func(p *period) float64 { return percentile(p.values(total), 0.5) })
	return b.String()
}

func newPeriod() *period { return &period{turns: map[string]*liveTurn{}} }

func (p *period) add(r ai.CallRecord) {
	if r.ErrorClass != "" && r.ErrorClass != ai.ErrClassNone {
		p.errors++
		return
	}
	t := p.turns[r.TurnID]
	if t == nil {
		t = &liveTurn{}
		p.turns[r.TurnID] = t
	}
	p.calls++
	t.calls++
	t.latency += float64(r.LatencyMs) / 1000
	if t.calls == 1 && r.TTFTMs != nil {
		t.firstText = float64(*r.TTFTMs) / 1000
	}
	p.prompt += r.PromptTokens + r.CacheReadTokens + r.CacheCreationTokens
	p.cached += r.CacheReadTokens
	p.toks += r.CompletionTokens
}

// values are the turns' readings, without those that have none.
func (p *period) values(of func(*liveTurn) float64) []float64 {
	var out []float64
	for _, t := range p.turns {
		if v := of(t); v > 0 {
			out = append(out, v)
		}
	}
	return out
}

func ratio(a, b int) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}
