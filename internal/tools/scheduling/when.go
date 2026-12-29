package scheduling

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// When a member's reminder is due. The words are chosen so that a small
// model gets them right: a time, a day and a plain word for repeating,
// instead of a cron expression.

// When is what the Reminders tool was given.
type When struct {
	InMinutes int
	At        string // 18:30, tomorrow 9:00, 2026-05-01 18:30
	Repeat    string // daily, weekdays, weekly, mon,thu … or a cron expression
	Zone      string // IANA name; "" is the server's
}

var weekdayNames = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

// Resolve returns the first time after now, and the schedule for the
// following ones ("" = once).
func (w When) Resolve(now time.Time) (schedule string, at time.Time, err error) {
	loc := now.Location()
	zone := strings.TrimSpace(w.Zone)
	if zone != "" {
		if loc, err = time.LoadLocation(zone); err != nil {
			return "", at, fmt.Errorf("unknown time zone %q: use a name like Europe/Paris", zone)
		}
	}
	repeat := strings.ToLower(strings.TrimSpace(w.Repeat))
	if repeat == "none" || repeat == "once" || repeat == "never" {
		repeat = ""
	}
	if w.InMinutes != 0 {
		if w.InMinutes < 0 || w.InMinutes > 366*24*60 {
			return "", at, errors.New("in_minutes must be between 1 and a year")
		}
		if repeat != "" || strings.TrimSpace(w.At) != "" {
			return "", at, errors.New("in_minutes stands alone: leave out at and repeat")
		}
		return "", now.Add(time.Duration(w.InMinutes) * time.Minute).In(loc), nil
	}
	if f := strings.Fields(w.Repeat); len(f) == 5 {
		return resolveCron(strings.Join(f, " "), zone, now)
	}
	if repeat == "hourly" && strings.TrimSpace(w.At) == "" {
		return resolveCron("0 * * * *", zone, now)
	}
	if strings.TrimSpace(w.At) == "" {
		return "", at, errors.New("say when: in_minutes, or at (such as 18:30 or 2026-05-01 18:30)")
	}
	at, dated, err := parseAt(w.At, now.In(loc))
	if err != nil {
		return "", time.Time{}, err
	}
	if repeat == "" {
		if !at.After(now) {
			return "", time.Time{}, fmt.Errorf("%s has passed", at.Format("Monday 2006-01-02 15:04"))
		}
		return "", at, nil
	}
	days := ""
	dom := "*"
	hour := fmt.Sprint(at.Hour())
	switch repeat {
	case "hourly":
		hour, days = "*", "*"
	case "daily", "every day":
		days = "*"
	case "weekdays":
		days = "1-5"
	case "weekends":
		days = "0,6"
	case "weekly":
		days = fmt.Sprint(int(at.Weekday()))
	case "monthly":
		days, dom = "*", fmt.Sprint(at.Day())
	default:
		var list []string
		for _, d := range strings.FieldsFunc(repeat, func(r rune) bool { return r == ',' || r == ' ' }) {
			n := -1
			for i, name := range weekdayNames {
				if strings.HasPrefix(d, name) {
					n = i
				}
			}
			if n < 0 {
				return "", time.Time{}, fmt.Errorf("repeat %q: use daily, weekdays, weekends, weekly, monthly, hourly or days such as mon,thu", w.Repeat)
			}
			list = append(list, fmt.Sprint(n))
		}
		days = strings.Join(list, ",")
	}
	from := now
	if dated && at.After(now) {
		from = at.Add(-time.Second) // "from 1 May"
	}
	return resolveCron(fmt.Sprintf("%d %s %s * %s", at.Minute(), hour, dom, days), zone, from)
}

func resolveCron(expr, zone string, from time.Time) (string, time.Time, error) {
	if zone != "" {
		expr = "CRON_TZ=" + zone + " " + expr
	}
	next, err := NextTime(expr, from)
	return expr, next, err
}

// NextTime is the first time of schedule after now. A schedule without a
// zone is in the server's, whatever zone now is written in.
func NextTime(schedule string, now time.Time) (time.Time, error) {
	return nextRunTime(schedule, "go", now.In(time.Local))
}

// ShortestGap is the shortest time between two of the next runs.
func ShortestGap(schedule string, now time.Time) (time.Duration, error) {
	prev, err := NextTime(schedule, now)
	if err != nil {
		return 0, err
	}
	least := time.Duration(1<<63 - 1)
	for i := 0; i < 100; i++ {
		next, err := NextTime(schedule, prev)
		if err != nil {
			break
		}
		least, prev = min(least, next.Sub(prev)), next
	}
	return least, nil
}

// parseAt reads a clock time, with or without a day. dated says a day was
// named; without one it is the next time the clock shows it.
func parseAt(s string, now time.Time) (at time.Time, dated bool, err error) {
	text := strings.ToLower(strings.Join(strings.Fields(strings.Replace(s, "T", " ", 1)), " "))
	bad := fmt.Errorf("at %q: use a time such as 18:30, with a day as in 2026-05-01 18:30 or tomorrow 9:00", s)
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	first, rest, _ := strings.Cut(text, " ")
	switch {
	case first == "today":
		dated, text = true, rest
	case first == "tomorrow":
		day, dated, text = day.AddDate(0, 0, 1), true, rest
	default:
		if d, perr := time.ParseInLocation("2006-01-02", first, now.Location()); perr == nil {
			day, dated, text = d, true, rest
			break
		}
		for i, name := range weekdayNames {
			if strings.HasPrefix(first, name) {
				day = day.AddDate(0, 0, (i-int(now.Weekday())+7)%7)
				text = rest
				if c, ok := clockTime(text); ok && !onDay(day, c).After(now) {
					day = day.AddDate(0, 0, 7)
				}
				dated = true
			}
		}
	}
	c, ok := clockTime(strings.TrimPrefix(text, "at "))
	if !ok {
		return at, false, bad
	}
	at = onDay(day, c)
	if !dated && !at.After(now) {
		at = onDay(day.AddDate(0, 0, 1), c)
	}
	return at, dated, nil
}

func onDay(day, c time.Time) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), c.Hour(), c.Minute(), 0, 0, day.Location())
}

func clockTime(s string) (time.Time, bool) {
	s = strings.ReplaceAll(strings.TrimSpace(s), " ", "")
	for _, layout := range []string{"15:04", "15:04:05", "3:04pm", "3pm"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// Describe says schedule in words, falling back to the expression.
func Describe(schedule string, next time.Time) string {
	if schedule == "" {
		return "once"
	}
	zone, expr := splitScheduleZone(schedule)
	f := strings.Fields(expr)
	if len(f) != 5 {
		return expr
	}
	out := ""
	switch {
	case f[1] == "*" && f[2] == "*" && f[4] == "*":
		out = "every hour"
	case f[2] != "*" && f[3] == "*" && f[4] == "*":
		out = "every month on day " + f[2]
	case f[2] == "*" && f[3] == "*" && f[4] == "*":
		out = "every day"
	case f[2] == "*" && f[3] == "*" && f[4] == "1-5":
		out = "on weekdays"
	case f[2] == "*" && f[3] == "*":
		var names []string
		for _, d := range strings.Split(f[4], ",") {
			if len(d) != 1 || d[0] < '0' || d[0] > '6' {
				return "on the schedule " + expr
			}
			names = append(names, time.Weekday(d[0]-'0').String())
		}
		out = "every " + strings.Join(names, ", ")
	default:
		return "on the schedule " + expr
	}
	if strings.ContainsAny(f[0]+f[1], ",/-") || (f[1] != "*" && f[0] == "*") {
		return "on the schedule " + expr
	}
	if f[1] != "*" {
		out += " at " + next.Format("15:04")
	}
	if zone != "" {
		out += " (" + zone + ")"
	}
	return out
}
