package scheduler

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// What a cron expression says, field by field, for a person writing one
// (docs/top.md, "Cron jobs"). It follows the parser the jobs use: seconds
// are optional and first, and Sunday is 0, never 7.

// CronPart is one field of an expression.
type CronPart struct {
	Name    string // minute, hour, ...
	Text    string // as typed; "" when it is still missing
	Means   string
	Range   string // what may stand there
	Problem string // why the text is refused, "" when it is fine
}

type cronField struct {
	name, unit string
	min, max   int
	names      []string // of min and up
}

var cronMonths = []string{"January", "February", "March", "April", "May", "June", "July", "August", "September", "October", "November", "December"}
var cronWeekdays = []string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}

var cronFields = []cronField{
	{"second", "second", 0, 59, nil},
	{"minute", "minute", 0, 59, nil},
	{"hour", "hour", 0, 23, nil},
	{"day of month", "day", 1, 31, nil},
	{"month", "month", 1, 12, cronMonths},
	{"weekday", "day", 0, 6, cronWeekdays},
}

var (
	cronTokenRe = regexp.MustCompile(`^[*0-9][*?0-9/,-]*$`)
	cronWordRe  = regexp.MustCompile(`^(?i:[*?0-9/,-]|jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec|sun|mon|tue|wed|thu|fri|sat)+$`)
	yearRe      = regexp.MustCompile(`^\d{4}(-|$)`)
)

// ExplainCron explains text as a cron expression, whole or half typed; nil
// when it is not one but a schedule in words.
func ExplainCron(text string) []CronPart {
	_, rest := splitTZPrefix(strings.TrimSpace(text))
	f := strings.Fields(rest)
	if len(f) == 0 || len(f) > 6 || !cronTokenRe.MatchString(f[0]) || yearRe.MatchString(f[0]) {
		return nil
	}
	for _, t := range f[1:] {
		if !cronWordRe.MatchString(t) {
			return nil
		}
	}
	fields := cronFields[1:]
	if len(f) == 6 {
		fields = cronFields
	}
	out := make([]CronPart, len(fields))
	for i, c := range fields {
		out[i] = CronPart{Name: c.name, Range: c.span()}
		if i < len(f) {
			out[i].Text = f[i]
			out[i].Means, out[i].Problem = c.explain(f[i])
		}
	}
	return out
}

// CronNotes are the surprises in an expression.
func CronNotes(parts []CronPart) []string {
	if len(parts) < 5 {
		return nil
	}
	p := parts[len(parts)-5:]
	for _, x := range parts {
		if x.Text == "" || x.Problem != "" {
			return nil
		}
	}
	any := func(i int) bool { return p[i].Text == "*" || p[i].Text == "?" }
	var out []string
	if any(0) && !any(1) {
		out = append(out, "It runs every minute of those hours. For once an hour, put 0 in minute.")
	}
	if !any(2) && !any(4) {
		out = append(out, "Day of month and weekday are both set: it runs when either one fits, not only when both do.")
	}
	if p[2].Text == "31" || p[2].Text == "30" || p[2].Text == "29" {
		out = append(out, "Months without day "+p[2].Text+" are skipped.")
	}
	return out
}

func (c cronField) span() string {
	s := fmt.Sprintf("%d-%d", c.min, c.max)
	if c.names != nil {
		s += " or " + strings.ToLower(c.names[0][:3]) + "-" + strings.ToLower(c.names[len(c.names)-1][:3])
	}
	return s
}

func (c cronField) value(s string) (int, string) {
	if n, err := strconv.Atoi(s); err == nil {
		switch {
		case c.name == "weekday" && n == 7:
			return 0, "Sunday is 0 here, not 7"
		case n < c.min || n > c.max:
			return 0, fmt.Sprintf("%s goes from %d to %d", c.name, c.min, c.max)
		}
		return n, ""
	}
	for i, n := range c.names {
		if strings.EqualFold(n[:3], s) {
			return c.min + i, ""
		}
	}
	if s == "" {
		return 0, "a number is missing"
	}
	return 0, fmt.Sprintf("%q is no %s", s, c.name)
}

func (c cronField) say(n int) string {
	if c.names != nil {
		return c.names[n-c.min]
	}
	return strconv.Itoa(n)
}

func (c cronField) explain(text string) (means, problem string) {
	if text == "*" || text == "?" {
		if c.name == "weekday" {
			return "any day of the week", ""
		}
		return "every " + c.unit, ""
	}
	var said []string
	for _, item := range strings.Split(text, ",") {
		s, problem := c.item(item)
		if problem != "" {
			return "", problem
		}
		said = append(said, s)
	}
	return strings.Join(said, ", "), ""
}

func (c cronField) item(s string) (means, problem string) {
	span, step, stepped := strings.Cut(s, "/")
	lo, hi, ranged := c.min, c.max, true
	if span != "*" && span != "?" {
		var from, to string
		from, to, ranged = strings.Cut(span, "-")
		if lo, problem = c.value(from); problem != "" {
			return "", problem
		}
		hi = lo
		if ranged {
			if hi, problem = c.value(to); problem != "" {
				return "", problem
			}
			if hi < lo {
				return "", fmt.Sprintf("%s starts after it ends", span)
			}
		} else if stepped {
			hi = c.max
		}
	}
	if !stepped {
		switch {
		case !ranged:
			return c.say(lo), ""
		case span == "*" || span == "?":
			return "every " + c.unit, ""
		}
		return c.say(lo) + " to " + c.say(hi), ""
	}
	n, err := strconv.Atoi(step)
	switch {
	case step == "":
		return "", "the step after / is missing"
	case err != nil || n < 1:
		return "", fmt.Sprintf("the step %q is no number above 0", step)
	}
	var at []string
	for v := lo; v <= hi; v += n {
		at = append(at, c.say(v))
	}
	if len(at) > 6 {
		at = append(append(at[:3:3], "..."), at[len(at)-1])
	}
	if n == 1 {
		return fmt.Sprintf("every %s from %s to %s", c.unit, c.say(lo), c.say(hi)), ""
	}
	return fmt.Sprintf("every %d %ss: %s", n, c.unit, strings.Join(at, ", ")), ""
}

// NewSchedule reads the schedule of a job that does not exist yet: often,
// or once when the text is a single time. The system's cron knows neither
// single times nor seconds.
func NewSchedule(text string, t JobType, now time.Time) (schedule string, once bool, err error) {
	if t == JobTypeSystem {
		if len(ExplainCron(text)) == 6 {
			return "", false, errors.New("the system's cron has no seconds: write minute, hour, day of month, month, weekday")
		}
		schedule, err = ParseWords(text, &Job{Type: t}, now)
		if err != nil {
			if _, e := ParseWords(text, &Job{Type: t, OneShot: true}, now); e == nil {
				err = errors.New("cron cannot run something once: say how often, such as daily 7:30")
			}
		}
		return schedule, false, err
	}
	often, single := Job{Type: JobTypeGo}, Job{Type: JobTypeGo, OneShot: true}
	if schedule, err = ParseWords(text, &often, now); err == nil {
		return schedule, false, nil
	}
	s, e := ParseWords(text, &single, now)
	switch {
	case e == nil:
		return s, true, nil
	case errors.Is(e, errPassed), errors.Is(e, errFar):
		return "", false, e
	}
	return "", false, err
}
