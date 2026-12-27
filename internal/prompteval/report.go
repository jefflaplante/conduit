package prompteval

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// Report is the comparison of the trials, as text for a person.
//
// With two captures the first is the reference. "Clear" means the 95% range
// of the difference excludes zero; anything else is not shown to differ,
// which is not the same as shown to be equal.
func Report(captures []*Capture, trials []*Trial, speed []SpeedSample) string {
	var b strings.Builder
	sizes(&b, captures)
	if len(trials) > 0 {
		quality(&b, captures, trials)
	}
	if len(speed) > 0 {
		speedReport(&b, captures, speed)
	}
	return b.String()
}

func sizes(b *strings.Builder, captures []*Capture) {
	fmt.Fprintf(b, "## What is sent\n\n| | system | per turn | tools | tools' text | clock in the system prompt |\n|---|---|---|---|---|---|\n")
	for _, c := range captures {
		clock := "no"
		if c.ClockInSystem() {
			clock = "yes: a new minute loses the cached conversation"
		}
		fmt.Fprintf(b, "| %s (%s) | %d | %d | %d | %d | %s |\n", c.Label, c.Hash(),
			utf8.RuneCountInString(c.System), utf8.RuneCountInString(c.UserPrefix+c.UserSuffix), len(c.Tools), c.ToolChars(), clock)
	}
	b.WriteString("\nSizes are characters.\n")
}

// measure is one number read off a trial.
type measure struct {
	name   string
	format string
	scale  float64
	of     func(*Trial) float64
}

var measures = []measure{
	{"passed", "%.0f%%", 100, func(t *Trial) float64 {
		if t.Passed {
			return 1
		}
		return 0
	}},
	{"model calls per turn", "%.2f", 1, func(t *Trial) float64 { return float64(t.Rounds) }},
	{"tool calls per turn", "%.2f", 1, func(t *Trial) float64 { return float64(len(t.Calls)) }},
	{"calls that break the schema, per turn", "%.3f", 1, func(t *Trial) float64 {
		n := 0.0
		for _, c := range t.Calls {
			if c.Invalid != "" {
				n++
			}
		}
		return n
	}},
	{"prompt tokens per turn", "%.0f", 1, func(t *Trial) float64 {
		return float64(t.Usage.PromptTokens + t.Usage.CacheReadInputTokens + t.Usage.CacheCreationInputTokens)
	}},
	{"output tokens per turn", "%.0f", 1, func(t *Trial) float64 { return float64(t.Usage.CompletionTokens) }},
	{"reply characters", "%.0f", 1, func(t *Trial) float64 { return float64(utf8.RuneCountInString(t.Reply)) }},
	{"seconds in model calls", "%.1f", 1, func(t *Trial) float64 { return t.Seconds }},
}

func quality(b *strings.Builder, captures []*Capture, trials []*Trial) {
	// case -> capture label -> usable trials
	byCase := map[string]map[string][]*Trial{}
	category := map[string]string{}
	errs := map[string]int{}
	for _, t := range trials {
		if t.Error != "" {
			errs[t.Capture]++
			continue
		}
		if byCase[t.Case] == nil {
			byCase[t.Case] = map[string][]*Trial{}
		}
		byCase[t.Case][t.Capture] = append(byCase[t.Case][t.Capture], t)
		category[t.Case] = t.Category
	}
	// Only cases every capture answered count, so that they all sat the
	// same test.
	var ids []string
	for id, per := range byCase {
		if len(per) == len(captures) {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := ids[i], ids[j]
		if category[a] != category[b] {
			return category[a] < category[b]
		}
		return a < b
	})
	fmt.Fprintf(b, "\n## Cases\n\n%d cases, %d trials, model %s", len(ids), len(trials), trials[0].Model)
	if left := len(byCase) - len(ids); left > 0 {
		fmt.Fprintf(b, "; %d cases left out because a capture has no answer to them", left)
	}
	b.WriteString(".\n\n")
	if len(ids) == 0 {
		b.WriteString("Nothing to compare.\n")
		return
	}

	values := func(id, label string, m measure) []float64 {
		var v []float64
		for _, t := range byCase[id][label] {
			v = append(v, m.of(t)*m.scale)
		}
		return v
	}
	average := func(ids []string, label string, m measure) float64 {
		var v []float64
		for _, id := range ids {
			v = append(v, mean(values(id, label, m)))
		}
		return mean(v)
	}

	b.WriteString("| |")
	for _, c := range captures {
		fmt.Fprintf(b, " %s |", c.Label)
	}
	two := len(captures) == 2
	if two {
		b.WriteString(" difference | 95% range | |")
	}
	b.WriteString("\n|---|" + strings.Repeat("---|", len(captures)))
	if two {
		b.WriteString("---|---|---|")
	}
	b.WriteString("\n")
	for _, m := range measures {
		fmt.Fprintf(b, "| %s |", m.name)
		for _, c := range captures {
			fmt.Fprintf(b, " "+m.format+" |", average(ids, c.Label, m))
		}
		if two {
			var pairs []pair
			for _, id := range ids {
				pairs = append(pairs, pair{values(id, captures[0].Label, m), values(id, captures[1].Label, m)})
			}
			iv := compare(pairs)
			verdict := "not clear"
			if iv.clear() {
				verdict = "clear"
			}
			signed := strings.Replace(strings.TrimSuffix(m.format, "%%"), "%", "%+", 1)
			fmt.Fprintf(b, " "+signed+" | "+signed+" to "+signed+" | %s |", iv.diff, iv.low, iv.high, verdict)
		}
		b.WriteString("\n")
	}
	for _, c := range captures {
		if n := errs[c.Label]; n > 0 {
			fmt.Fprintf(b, "\n%d trials of %s failed at the provider and are not counted.\n", n, c.Label)
		}
	}

	byCategory := map[string][]string{}
	var categories []string
	for _, id := range ids {
		if byCategory[category[id]] == nil {
			categories = append(categories, category[id])
		}
		byCategory[category[id]] = append(byCategory[category[id]], id)
	}
	fmt.Fprintf(b, "\n| passed by category | cases |")
	for _, c := range captures {
		fmt.Fprintf(b, " %s |", c.Label)
	}
	b.WriteString("\n|---|---|" + strings.Repeat("---|", len(captures)) + "\n")
	for _, cat := range categories {
		fmt.Fprintf(b, "| %s | %d |", cat, len(byCategory[cat]))
		for _, c := range captures {
			fmt.Fprintf(b, " %.0f%% |", average(byCategory[cat], c.Label, measures[0]))
		}
		b.WriteString("\n")
	}

	b.WriteString("\nCases with a failure (passed/trials, then the most common reason):\n\n")
	any := false
	for _, id := range ids {
		var cells []string
		failed := false
		for _, c := range captures {
			ts := byCase[id][c.Label]
			passed := 0
			reasons := map[string]int{}
			for _, t := range ts {
				if t.Passed {
					passed++
				} else {
					reasons[t.Failures[0]]++
				}
			}
			cell := fmt.Sprintf("%s %d/%d", c.Label, passed, len(ts))
			if passed < len(ts) {
				failed = true
				cell += " (" + mostCommon(reasons) + ")"
			}
			cells = append(cells, cell)
		}
		if failed {
			any = true
			fmt.Fprintf(b, "- %s: %s\n", id, strings.Join(cells, "; "))
		}
	}
	if !any {
		b.WriteString("None.\n")
	}
}

func mostCommon(reasons map[string]int) string {
	best := ""
	for r, n := range reasons {
		if n > reasons[best] || (n == reasons[best] && r < best) {
			best = r
		}
	}
	return best
}

func speedReport(b *strings.Builder, captures []*Capture, samples []SpeedSample) {
	fmt.Fprintf(b, "\n## Speed\n\nThe same %d turns, a minute apart, in a conversation that already holds about 20,000 tokens. The first turn is left out: nothing of the conversation is cached yet. A model that thinks first does so before its first text.\n\n", speedTurns)
	b.WriteString("| | turns | prompt tokens | served from cache | read anew per turn | first text, median | first text, p90 |\n|---|---|---|---|---|---|---|\n")
	reported := false
	for _, c := range captures {
		var prompt, cached int
		var first []float64
		n := 0
		for _, s := range samples {
			if s.Capture != c.Label || s.Turn == 1 {
				continue
			}
			n++
			prompt += s.PromptTokens
			cached += s.CachedTokens
			if s.FirstText > 0 {
				first = append(first, s.FirstText)
			}
		}
		if n == 0 {
			continue
		}
		reported = reported || cached > 0
		share := 0.0
		if prompt > 0 {
			share = 100 * float64(cached) / float64(prompt)
		}
		fmt.Fprintf(b, "| %s | %d | %d | %.0f%% | %d | %.2f s | %.2f s |\n", c.Label, n, prompt/n, share, (prompt-cached)/n, percentile(first, 0.5), percentile(first, 0.9))
	}
	if !reported {
		b.WriteString("\nThe provider reported no cached tokens. It may cache without saying so; then the time to first text is what counts.\n")
	}
}

// Diff lists what changed between two captures: sizes, tools and parameters.
func Diff(a, z *Capture) string {
	var b strings.Builder
	sizes(&b, []*Capture{a, z})
	b.WriteString("\n## Tools\n\n")
	names := map[string]bool{}
	for _, c := range []*Capture{a, z} {
		for _, t := range c.Tools {
			names[t.Name] = true
		}
	}
	for _, name := range sortedKeys(names) {
		was, inA := a.tool(name)
		is, inZ := z.tool(name)
		switch {
		case !inA:
			fmt.Fprintf(&b, "- %s: new, %d characters\n", name, toolChars(is))
		case !inZ:
			fmt.Fprintf(&b, "- %s: gone, was %d characters\n", name, toolChars(was))
		case toolChars(was) != toolChars(is) || was.Description != is.Description:
			fmt.Fprintf(&b, "- %s: %d to %d characters", name, toolChars(was), toolChars(is))
			before, after := paramNames(was.Parameters), paramNames(is.Parameters)
			if gone := minus(before, after); len(gone) > 0 {
				fmt.Fprintf(&b, "; without %s", strings.Join(gone, ", "))
			}
			if added := minus(after, before); len(added) > 0 {
				fmt.Fprintf(&b, "; with %s", strings.Join(added, ", "))
			}
			b.WriteString("\n")
		}
	}
	return b.String()
}

func paramNames(params map[string]any) map[string]bool {
	out := map[string]bool{}
	props, _ := params["properties"].(map[string]any)
	for name := range props {
		out[name] = true
	}
	return out
}

func minus(a, b map[string]bool) []string {
	var out []string
	for _, name := range sortedKeys(a) {
		if !b[name] {
			out = append(out, name)
		}
	}
	return out
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
