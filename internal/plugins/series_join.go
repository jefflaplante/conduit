package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"conduit/internal/tools/types"
)

// SeriesJoin (docs/plugins.md, "Figures over time") puts daily figures of
// several plugins in one table by date, with how each pair moves together.
// Plugins offer their figures the same way: a shared read tool `series`
// (and `metrics`, which lists the ids), the convention of the plugin SDK's
// series package. The tool calls each plugin's `series` as the agent, so
// what the owner keeps from the agent stays kept.

// SeriesJoinName is the tool's name.
const SeriesJoinName = "SeriesJoin"

const (
	seriesTool      = "series"
	joinMaxSeries   = 8
	joinMinPairs    = 5 // fewer days than this say nothing about a pair
	joinMaxDays     = 400
	joinDefaultDays = 30
)

// SeriesJoinTool is the gateway's own tool over the loaded plugins.
type SeriesJoinTool struct{ plugins []*Plugin }

// offersSeries reports whether p has the `series` tool of the convention.
func offersSeries(p *Plugin) bool {
	t, ok := p.EnabledTool(seriesTool)
	return ok && t.Share && t.Effect == "read"
}

// NewSeriesJoin returns the tool, or false when no plugin offers series.
func NewSeriesJoin(ps []*Plugin) (*SeriesJoinTool, bool) {
	t := &SeriesJoinTool{}
	for _, p := range ps {
		if p.Loaded() && offersSeries(p) {
			t.plugins = append(t.plugins, p)
		}
	}
	return t, len(t.plugins) > 0
}

// SeriesGuide is the prompt's line on SeriesJoin, "" when no plugin offers
// series.
func SeriesGuide(ps []*Plugin) string {
	t, ok := NewSeriesJoin(ps)
	if !ok {
		return ""
	}
	return "For \"how does X relate to Y\" questions about daily figures (sleep and training, intake and weight), use " +
		SeriesJoinName + ": it lines up the series of " + strings.Join(t.names(), ", ") +
		" by date and gives each pair's correlation. Each plugin's `metrics` tool lists its ids. Say how many days a figure rests on, and that moving together is not a cause."
}

func (t *SeriesJoinTool) names() []string {
	out := make([]string, 0, len(t.plugins))
	for _, p := range t.plugins {
		out = append(out, p.Name())
	}
	sort.Strings(out)
	return out
}

// Name implements types.Tool.
func (t *SeriesJoinTool) Name() string { return SeriesJoinName }

// Description implements types.Tool.
func (t *SeriesJoinTool) Description() string {
	return "Line up daily or weekly figures of different plugins by date, with how each pair moves together (days in common, " +
		"Pearson r, and r with one shifted a step either way). For questions such as how sleep relates to training volume. " +
		"Plugins with series: " + strings.Join(t.names(), ", ") + "; the `metrics` tool of each lists its ids. Reads only, within what the owner lets you read."
}

// Parameters implements types.Tool.
func (t *SeriesJoinTool) Parameters() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"series": map[string]interface{}{
				"type": "array", "minItems": 1, "maxItems": joinMaxSeries,
				"description": "The figures to line up.",
				"items": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"plugin": map[string]interface{}{"type": "string", "enum": t.names()},
						"metric": map[string]interface{}{"type": "string", "description": "An id from the plugin's metrics tool."},
					},
					"required": []string{"plugin", "metric"},
				},
			},
			"from":  map[string]interface{}{"type": "string", "description": "First day, YYYY-MM-DD. Default 30 days ending at to."},
			"to":    map[string]interface{}{"type": "string", "description": "Last day, YYYY-MM-DD. Default today."},
			"grain": map[string]interface{}{"type": "string", "enum": []string{"day", "week"}, "description": "Default day. A week is dated by its Monday."},
		},
		"required": []string{"series"},
	}
}

// Effect, ReadOnly and UntrustedOutput are what PluginTool says of a read:
// the labels and notes come from the plugins.
func (t *SeriesJoinTool) Effect() string { return "read" }

// ReadOnly implements the registry's readOnlyTool.
func (t *SeriesJoinTool) ReadOnly() bool { return true }

// UntrustedOutput implements the registry's untrustedOutputTool.
func (t *SeriesJoinTool) UntrustedOutput() bool { return true }

// CallTimeout lets the engine wait for the slowest plugin's own bound.
func (t *SeriesJoinTool) CallTimeout(map[string]interface{}) (time.Duration, bool) {
	var d time.Duration
	for _, p := range t.plugins {
		d = max(d, p.timeout())
	}
	return d + 5*time.Second, true
}

type joinArgs struct {
	Series []struct {
		Plugin string `json:"plugin"`
		Metric string `json:"metric"`
	} `json:"series"`
	From  string `json:"from"`
	To    string `json:"to"`
	Grain string `json:"grain"`
}

// seriesAnswer is the `series` tool's data.
type seriesAnswer struct {
	Metrics []struct {
		ID     string `json:"id"`
		Label  string `json:"label"`
		Unit   string `json:"unit"`
		Points []struct {
			Date  string  `json:"date"`
			Value float64 `json:"value"`
		} `json:"points"`
	} `json:"metrics"`
	DayEnd   string `json:"day_end"`
	Withheld []struct {
		ID  string `json:"id"`
		Why string `json:"why"`
	} `json:"withheld"`
}

// joinColumn is one series of the table.
type joinColumn struct {
	name, label, unit string
	at                map[string]float64
}

func parseJoinArgs(args map[string]interface{}) (joinArgs, error) {
	var in joinArgs
	raw, err := json.Marshal(args)
	if err == nil {
		err = json.Unmarshal(raw, &in)
	}
	if err != nil {
		return in, errors.New("the arguments do not fit: series is a list of {plugin, metric}")
	}
	if len(in.Series) == 0 || len(in.Series) > joinMaxSeries {
		return in, fmt.Errorf("name 1 to %d series", joinMaxSeries)
	}
	if in.Grain == "" {
		in.Grain = "day"
	}
	if in.Grain != "day" && in.Grain != "week" {
		return in, errors.New("grain is day or week")
	}
	if in.To == "" {
		in.To = time.Now().Format(time.DateOnly)
	}
	to, err := time.Parse(time.DateOnly, in.To)
	if err != nil {
		return in, errors.New("to: use YYYY-MM-DD")
	}
	if in.From == "" {
		in.From = to.AddDate(0, 0, 1-joinDefaultDays).Format(time.DateOnly)
	}
	from, err := time.Parse(time.DateOnly, in.From)
	if err != nil {
		return in, errors.New("from: use YYYY-MM-DD")
	}
	if n := int(to.Sub(from).Hours()/24) + 1; n < 1 || n > joinMaxDays {
		return in, fmt.Errorf("the range is from the first day to the last, at most %d days", joinMaxDays)
	}
	return in, nil
}

// Execute implements types.Tool.
func (t *SeriesJoinTool) Execute(ctx context.Context, args map[string]interface{}) (*types.ToolResult, error) {
	in, err := parseJoinArgs(args)
	if err != nil {
		return &types.ToolResult{Success: false, Error: err.Error()}, nil
	}
	// One call per plugin, in the order first named.
	want := map[string][]string{}
	var order []string
	for _, s := range in.Series {
		p := Find(t.plugins, s.Plugin)
		if p == nil {
			return &types.ToolResult{Success: false, Error: fmt.Sprintf("no plugin %q with series (one of: %s)", s.Plugin, strings.Join(t.names(), ", "))}, nil
		}
		if len(want[s.Plugin]) == 0 {
			order = append(order, s.Plugin)
		}
		if contains(want[s.Plugin], s.Metric) {
			return &types.ToolResult{Success: false, Error: fmt.Sprintf("%s.%s is named twice", s.Plugin, s.Metric)}, nil
		}
		want[s.Plugin] = append(want[s.Plugin], s.Metric)
	}

	cc := callContext(ctx)
	type answer struct {
		plugin string
		data   seriesAnswer
		err    string
	}
	answers := make(chan answer, len(order))
	for _, name := range order {
		go func() {
			a := answer{plugin: name}
			res, err := Find(t.plugins, name).Call(ctx, seriesTool, map[string]any{
				"metrics": want[name], "from": in.From, "to": in.To, "grain": in.Grain}, cc)
			switch {
			case err != nil:
				a.err = err.Error()
			case !res.OK:
				a.err = res.Error
			case json.Unmarshal(res.Data, &a.data) != nil:
				a.err = "its series are not in the expected form"
			}
			answers <- a
		}()
	}
	got := map[string]answer{}
	for range order {
		a := <-answers
		got[a.plugin] = a
	}

	columns := map[string]*joinColumn{}
	var notes []string
	for _, name := range order {
		a := got[name]
		if a.err != "" {
			notes = append(notes, fmt.Sprintf("%s: %s", name, a.err))
			continue
		}
		if a.data.DayEnd != "" {
			notes = append(notes, fmt.Sprintf("%s counts a day until %s.", name, a.data.DayEnd))
		}
		for _, w := range a.data.Withheld {
			notes = append(notes, fmt.Sprintf("%s.%s is not here: %s", name, w.ID, w.Why))
		}
		for _, m := range a.data.Metrics {
			c := &joinColumn{name: name + "." + m.ID, label: m.Label, unit: m.Unit, at: map[string]float64{}}
			for _, pt := range m.Points {
				c.at[pt.Date] = pt.Value
			}
			columns[c.name] = c
		}
	}
	var cols []*joinColumn
	for _, s := range in.Series {
		if c := columns[s.Plugin+"."+s.Metric]; c != nil {
			cols = append(cols, c)
		}
	}
	if len(cols) == 0 {
		return &types.ToolResult{Success: false, Error: "none of the series could be read. " + strings.Join(notes, " ")}, nil
	}
	content, pairs := renderJoin(in, cols, notes)
	return &types.ToolResult{Success: true, Content: content, Data: map[string]interface{}{"pairs": pairs}}, nil
}

// joinPair is how two columns move together. An r is nil when there are
// too few days, or a column does not vary.
type joinPair struct {
	A string `json:"a"`
	B string `json:"b"`
	// N is the dates both have.
	N int      `json:"n"`
	R *float64 `json:"r"`
	// Next is r of A with B one step later, Prev with B one step earlier.
	Next *float64 `json:"r_b_next"`
	Prev *float64 `json:"r_b_previous"`
}

func renderJoin(in joinArgs, cols []*joinColumn, notes []string) (string, []joinPair) {
	dates := map[string]bool{}
	for _, c := range cols {
		for d := range c.at {
			dates[d] = true
		}
	}
	sorted := make([]string, 0, len(dates))
	for d := range dates {
		sorted = append(sorted, d)
	}
	sort.Strings(sorted)

	var b strings.Builder
	fmt.Fprintf(&b, "%s to %s, by %s. An empty cell is a %s with nothing recorded.\n", in.From, in.To, in.Grain, in.Grain)
	for _, n := range notes {
		b.WriteString(n + "\n")
	}
	b.WriteString("\n| date |")
	for _, c := range cols {
		fmt.Fprintf(&b, " %s (%s) |", joinCell(c.name), joinCell(c.unit))
	}
	b.WriteString("\n|---|" + strings.Repeat("---|", len(cols)) + "\n")
	for _, d := range sorted {
		b.WriteString("| " + joinCell(d) + " |")
		for _, c := range cols {
			b.WriteString(" ")
			if v, ok := c.at[d]; ok {
				b.WriteString(joinNumber(v))
			}
			b.WriteString(" |")
		}
		b.WriteString("\n")
	}

	step := 1
	if in.Grain == "week" {
		step = 7
	}
	var pairs []joinPair
	for i, a := range cols {
		for _, c := range cols[i+1:] {
			p := joinPair{A: a.name, B: c.name}
			p.N, p.R = correlate(a.at, c.at, 0)
			_, p.Next = correlate(a.at, c.at, step)
			_, p.Prev = correlate(a.at, c.at, -step)
			pairs = append(pairs, p)
		}
	}
	if len(pairs) > 0 {
		fmt.Fprintf(&b, "\nEach pair, on the %ss both have a figure (r from -1 to 1; none under %d %ss, or when one does not vary):\n", in.Grain, joinMinPairs, in.Grain)
		for _, p := range pairs {
			fmt.Fprintf(&b, "- %s and %s: n=%d, r=%s; %s a %s later r=%s, a %s earlier r=%s\n",
				joinCell(p.A), joinCell(p.B), p.N, joinR(p.R), joinCell(p.B), in.Grain, joinR(p.Next), in.Grain, joinR(p.Prev))
		}
	}
	return b.String(), pairs
}

// correlate is how many dates d have both a[d] and b[d+shift days], and
// Pearson's r over them.
func correlate(a, b map[string]float64, shift int) (int, *float64) {
	// In date order, so the sums round the same way every time.
	dates := make([]string, 0, len(a))
	for d := range a {
		dates = append(dates, d)
	}
	sort.Strings(dates)
	var xs, ys []float64
	for _, d := range dates {
		other := d
		if shift != 0 {
			t, err := time.Parse(time.DateOnly, d)
			if err != nil {
				continue
			}
			other = t.AddDate(0, 0, shift).Format(time.DateOnly)
		}
		if y, ok := b[other]; ok {
			xs, ys = append(xs, a[d]), append(ys, y)
		}
	}
	n := len(xs)
	if n < joinMinPairs {
		return n, nil
	}
	var mx, my float64
	for i := range xs {
		mx += xs[i] / float64(n)
		my += ys[i] / float64(n)
	}
	var sxx, syy, sxy float64
	for i := range xs {
		dx, dy := xs[i]-mx, ys[i]-my
		sxx += dx * dx
		syy += dy * dy
		sxy += dx * dy
	}
	// A column that does not vary has no correlation; what is left of the
	// sums is rounding.
	if sxx <= 1e-12*mx*mx*float64(n) || syy <= 1e-12*my*my*float64(n) {
		return n, nil
	}
	r := math.Max(-1, math.Min(1, sxy/math.Sqrt(sxx*syy)))
	return n, &r
}

func joinR(r *float64) string {
	if r == nil {
		return "none"
	}
	return strconv.FormatFloat(*r, 'f', 2, 64)
}

// joinNumber is a figure without the digits nobody measured: one after the
// point from 100 up, three below.
func joinNumber(v float64) string {
	if math.Abs(v) >= 100 {
		return strconv.FormatFloat(math.Round(v*10)/10, 'f', -1, 64)
	}
	return strconv.FormatFloat(math.Round(v*1000)/1000, 'f', -1, 64)
}

// joinCell keeps a plugin's text inside its cell.
func joinCell(s string) string {
	return clip(strings.NewReplacer("|", "/", "\n", " ", "\r", " ").Replace(s), 80)
}
