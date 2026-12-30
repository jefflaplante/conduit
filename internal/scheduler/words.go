package scheduler

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Schedules in plain words, both ways: what a person types when they
// reschedule a job ("every 15 min", "weekdays 7:30") and what a list shows.

const scheduleHelp = "write it like: every 15 min, every 2 hours, daily 7:30, weekdays 7:30, mon,thu 18:00, monthly 1 9:00, or as a cron expression"

var (
	everyRe = regexp.MustCompile(`^(?:every )?(\d+) ?(m|min|mins|minutes|h|hour|hours)$`)
	clockRe = regexp.MustCompile(`^(\d{1,2})(?::(\d{2}))? ?(am|pm)?$`)
	dateRe  = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2}|today|tomorrow)[ t]+(.+)$`)
	inRe    = regexp.MustCompile(`^in (\d+) ?(m|min|mins|minutes?|h|hours?)$`)
	monthRe = regexp.MustCompile(`^(?:monthly|every month)(?: on)?(?: the| day)? (\d{1,2})(?:st|nd|rd|th)? (.+)$`)
)

var (
	errPassed = errors.New("that time has passed")
	errFar    = errors.New("that is more than a year away")
)

var dayNames = []string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

// ParseWords turns what a person typed into a schedule for job: plain words
// or a cron expression. Words keep the job's own zone (CRON_TZ=); an
// expression is taken as it stands. A single time is for a job that runs
// once, and only for that.
func ParseWords(text string, job *Job, now time.Time) (string, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return "", errors.New(scheduleHelp)
	}
	prefix, rest := splitTZPrefix(text)
	if f := strings.Fields(rest); prefix != "" || ((len(f) == 5 || len(f) == 6) && strings.IndexAny(f[0][:1], "*0123456789") == 0 && !dateRe.MatchString(strings.ToLower(text))) {
		_, err := normalizeSchedule(text, job.Type)
		return text, err
	}
	prefix, _ = splitTZPrefix(job.Schedule)
	loc := now.Location()
	if _, zone, ok := strings.Cut(strings.TrimSpace(prefix), "="); ok {
		l, err := time.LoadLocation(zone)
		if err != nil {
			return "", err
		}
		loc = l
	} else if job.Type == JobTypeSystem {
		loc = crontabDaemonLocation()
	}
	s := strings.ToLower(strings.Join(strings.Fields(strings.ReplaceAll(text, ", ", ",")), " "))
	if job.OneShot {
		at, err := onceAt(s, now.In(loc))
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s%d %d %d %d *", prefix, at.Minute(), at.Hour(), at.Day(), at.Month()), nil
	}
	expr, err := repeatExpr(s)
	if err != nil {
		if _, e := onceAt(s, now.In(loc)); e == nil {
			return "", errors.New("that is a single time and this job repeats: say how often, such as daily 7:30")
		}
		return "", err
	}
	return prefix + expr, nil
}

func repeatExpr(s string) (string, error) {
	switch s {
	case "hourly", "every hour", "@hourly":
		return "0 * * * *", nil
	case "every minute":
		return "* * * * *", nil
	case "@daily", "@midnight":
		return "0 0 * * *", nil
	case "@weekly":
		return "0 0 * * 0", nil
	case "@monthly":
		return "0 0 1 * *", nil
	}
	if m := everyRe.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[1])
		if m[2][0] == 'm' {
			switch {
			case n == 60:
				return "0 * * * *", nil
			case n < 1 || n > 60 || 60%n != 0:
				return "", fmt.Errorf("every %d minutes does not divide an hour evenly: use 1, 2, 3, 4, 5, 6, 10, 12, 15, 20, 30 or 60", n)
			}
			return fmt.Sprintf("*/%d * * * *", n), nil
		}
		switch {
		case n == 24:
			return "0 0 * * *", nil
		case n < 1 || n > 24 || 24%n != 0:
			return "", fmt.Errorf("every %d hours does not divide a day evenly: use 1, 2, 3, 4, 6, 8, 12 or 24", n)
		case n == 1:
			return "0 * * * *", nil
		}
		return fmt.Sprintf("0 */%d * * *", n), nil
	}
	if m := monthRe.FindStringSubmatch(s); m != nil {
		day, _ := strconv.Atoi(m[1])
		h, min, ok := clockOf(m[2])
		if !ok || day < 1 || day > 31 {
			return "", errors.New(scheduleHelp)
		}
		return fmt.Sprintf("%d %d %d * *", min, h, day), nil
	}
	s = strings.TrimPrefix(strings.TrimPrefix(s, "every "), "weekly ")
	days, clock, ok := strings.Cut(strings.Replace(s, " at ", " ", 1), " ")
	h, min, okClock := clockOf(clock)
	if !ok || !okClock {
		return "", errors.New(scheduleHelp)
	}
	dow := ""
	switch days {
	case "daily", "day":
		dow = "*"
	case "weekdays", "weekday":
		dow = "1-5"
	case "weekends", "weekend":
		dow = "0,6"
	default:
		var ns []string
		for _, d := range strings.Split(days, ",") {
			n := -1
			for i, name := range dayNames {
				if len(d) >= 3 && strings.HasPrefix(d, name) && strings.HasPrefix(strings.ToLower(time.Weekday(i).String())+"s", d) {
					n = i
				}
			}
			if n < 0 {
				return "", errors.New(scheduleHelp)
			}
			ns = append(ns, strconv.Itoa(n))
		}
		dow = strings.Join(ns, ",")
	}
	return fmt.Sprintf("%d %d * * %s", min, h, dow), nil
}

// clockOf reads 7:30, 07:30, 7am, 7:30 pm.
func clockOf(s string) (h, min int, ok bool) {
	m := clockRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil || (m[2] == "" && m[3] == "") {
		return 0, 0, false
	}
	h, _ = strconv.Atoi(m[1])
	min, _ = strconv.Atoi(m[2])
	if m[3] != "" {
		if h < 1 || h > 12 {
			return 0, 0, false
		}
		h %= 12
		if m[3] == "pm" {
			h += 12
		}
	}
	return h, min, h < 24 && min < 60
}

// onceAt reads a single time after now.
func onceAt(s string, now time.Time) (time.Time, error) {
	help := errors.New("this job runs once: write in 20 min, 18:30, tomorrow 9:00, " + now.AddDate(0, 0, 3).Format("2006-01-02") + " 9:00, or a cron expression")
	if m := inRe.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[1])
		d := time.Duration(n) * time.Minute
		if m[2][0] == 'h' {
			d *= 60
		}
		if n < 1 || n > 500_000 || d > 360*24*time.Hour {
			return time.Time{}, help
		}
		// A cron minute has begun already: round up, never into the past.
		return now.Add(d + time.Minute - time.Nanosecond).Truncate(time.Minute), nil
	}
	day, clock, dated := now, s, false
	if m := dateRe.FindStringSubmatch(s); m != nil {
		dated, clock = true, strings.TrimPrefix(m[2], "at ")
		switch m[1] {
		case "today":
		case "tomorrow":
			day = now.AddDate(0, 0, 1)
		default:
			d, err := time.ParseInLocation("2006-01-02", m[1], now.Location())
			if err != nil {
				return time.Time{}, help
			}
			day = d
		}
	}
	h, min, ok := clockOf(clock)
	if !ok {
		return time.Time{}, help
	}
	at := time.Date(day.Year(), day.Month(), day.Day(), h, min, 0, 0, now.Location())
	if !dated && !at.After(now) {
		at = at.AddDate(0, 0, 1)
	}
	switch {
	case !at.After(now):
		return time.Time{}, errPassed
	case at.After(now.AddDate(0, 0, 360)):
		return time.Time{}, errFar
	}
	return at, nil
}

// Words says a job's schedule the way a person would, or gives the
// expression when no short sentence fits it.
func (j *Job) Words() string {
	prefix, expr := splitTZPrefix(j.Schedule)
	zone := ""
	if _, z, ok := strings.Cut(strings.TrimSpace(prefix), "="); ok {
		zone = " " + z
	}
	f := strings.Fields(expr)
	if len(f) == 6 {
		if f[0] != "0" {
			return expr + zone
		}
		f = f[1:]
	}
	if len(f) != 5 {
		return expr + zone
	}
	if w := words(f, j.OneShot); w != "" {
		return w + zone
	}
	return strings.Join(f, " ") + zone
}

// EditText is the schedule as a person should see it in a field: the words
// when they say exactly the same, else the expression.
func (j *Job) EditText(now time.Time) string {
	if !j.OneShot {
		w := j.Words()
		prefix, _ := splitTZPrefix(j.Schedule)
		if _, z, ok := strings.Cut(strings.TrimSpace(prefix), "="); ok {
			w = strings.TrimSuffix(w, " "+z)
		}
		if s, err := ParseWords(w, j, now); err == nil {
			if n, err := normalizeSchedule(s, j.Type); err == nil {
				if have, err := normalizeSchedule(j.Schedule, j.Type); err == nil && n == have {
					return w
				}
			}
		}
	}
	prefix, expr := splitTZPrefix(j.Schedule)
	if f := strings.Fields(expr); len(f) == 6 && f[0] == "0" {
		expr = strings.Join(f[1:], " ")
	}
	return prefix + expr
}

func words(f []string, once bool) string {
	min, hour, dom, mon, dow := f[0], f[1], f[2], f[3], f[4]
	all := func(v ...string) bool {
		for _, x := range v {
			if x != "*" {
				return false
			}
		}
		return true
	}
	m, errM := strconv.Atoi(min)
	h, errH := strconv.Atoi(hour)
	at := fmt.Sprintf("%d:%02d", h, m)
	timed := errM == nil && errH == nil
	switch {
	case once && timed && dow == "*":
		d, err1 := strconv.Atoi(dom)
		mo, err2 := strconv.Atoi(mon)
		if err1 != nil || err2 != nil || mo < 1 || mo > 12 {
			return ""
		}
		return fmt.Sprintf("once, %s %d %s", time.Month(mo).String()[:3], d, at)
	case all(hour, dom, mon, dow):
		if min == "*" {
			return "every minute"
		}
		if errM == nil {
			if m == 0 {
				return "hourly"
			}
			return fmt.Sprintf("hourly at :%02d", m)
		}
		if n := stepOf(min, 60); n > 0 {
			return fmt.Sprintf("every %d min", n)
		}
	case errM == nil && all(dom, mon, dow):
		if n := stepOf(hour, 24); n > 0 {
			if m == 0 {
				return fmt.Sprintf("every %d hours", n)
			}
			return fmt.Sprintf("every %d hours at :%02d", n, m)
		}
		if timed {
			return "daily " + at
		}
	case timed && all(dom, mon):
		switch dow {
		case "1-5":
			return "weekdays " + at
		case "0,6", "6,0", "6,7":
			return "weekends " + at
		}
		var ds []string
		for _, d := range strings.Split(strings.ToLower(dow), ",") {
			if n, err := strconv.Atoi(d); err == nil && n >= 0 && n <= 7 {
				d = dayNames[n%7]
			} else if !contains(dayNames, d) {
				return ""
			}
			ds = append(ds, d)
		}
		return strings.Join(ds, ",") + " " + at
	case timed && all(mon, dow):
		if d, err := strconv.Atoi(dom); err == nil {
			return fmt.Sprintf("monthly %d %s", d, at)
		}
	}
	return ""
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// stepOf is n when the field comes every n of whole: */15, or 3,18,33,48.
func stepOf(field string, whole int) int {
	if n, ok := strings.CutPrefix(field, "*/"); ok {
		if v, err := strconv.Atoi(n); err == nil && v > 0 && whole%v == 0 {
			return v
		}
		return 0
	}
	list := strings.Split(field, ",")
	if len(list) < 2 || whole%len(list) != 0 {
		return 0
	}
	n := whole / len(list)
	first := -1
	for i, s := range list {
		v, err := strconv.Atoi(s)
		if err != nil {
			return 0
		}
		if i == 0 {
			first = v
		}
		if v != first+i*n {
			return 0
		}
	}
	if first >= n {
		return 0
	}
	return n
}
