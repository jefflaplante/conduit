package scheduler

import (
	"strings"
	"testing"
	"time"
)

func TestExplainCron(t *testing.T) {
	for in, want := range map[string]string{ // the means, or !problem, or ? for missing
		"30 7 * * 1-5":                   "30|7|every day|every month|Monday to Friday",
		"*/15 8-17 1,15 jun-aug sat,sun": "every 15 minutes: 0, 15, 30, 45|8 to 17|1, 15|June to August|Saturday, Sunday",
		"0 30 7 * * *":                   "0|30|7|every day|every month|any day of the week",
		"CRON_TZ=UTC 5/20 * * * *":       "every 20 minutes: 5, 25, 45|every hour|every day|every month|any day of the week",
		"*/5":                            "every 5 minutes: 0, 5, 10, ..., 55|?|?|?|?",
		"60 24 0 13 7":                   "!minute goes from 0 to 59|!hour goes from 0 to 23|!day of month goes from 1 to 31|!month goes from 1 to 12|!Sunday is 0 here, not 7",
		"5- 3,, 9-2 */ */0":              "!a number is missing|!a number is missing|!9-2 starts after it ends|!the step after / is missing|!the step \"0\" is no number above 0",
		"0 0 1 mon *":                    "0|0|1|!\"mon\" is no month|any day of the week",
	} {
		var got []string
		for _, p := range ExplainCron(in) {
			switch {
			case p.Text == "":
				got = append(got, "?")
			case p.Problem != "":
				got = append(got, "!"+p.Problem)
			default:
				got = append(got, p.Means)
			}
		}
		if g := strings.Join(got, "|"); g != want {
			t.Errorf("%q:\n got %s\nwant %s", in, g, want)
		}
	}
	for _, in := range []string{"", "daily 7:30", "18:30", "tomorrow 9:00", "2027-03-04 9:00", "in 20 min", "every 5 min", "mon 9:00", "30 7 1 2 3 4 5", "@daily"} {
		if ExplainCron(in) != nil {
			t.Errorf("%q was taken for cron", in)
		}
	}
	if n := CronNotes(ExplainCron("* 7 1 * 1")); len(n) != 2 {
		t.Errorf("notes: %v", n)
	}
	if n := CronNotes(ExplainCron("0 7 * * 1")); n != nil {
		t.Errorf("notes: %v", n)
	}
}

// The explanation and the parser the jobs use agree on what is allowed.
func TestExplainCronAgreesWithTheParser(t *testing.T) {
	now := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	for _, f := range []string{"*", "0", "1", "7", "12", "13", "24", "31", "32", "60", "1-5", "5-1", "*/2", "*/0", "3/4", "1-9/3", "1,2", "1,", "mon", "JAN", "fri-sun", "-", "1-", "?", "*/70", "1-2-3", "*-3", "1/2/3"} {
		for at := range 5 {
			x := []string{"0", "0", "*", "*", "*"}
			x[at] = f
			s := strings.Join(x, " ")
			parts := ExplainCron(s)
			if parts == nil {
				if at > 0 {
					t.Errorf("%q is not explained", s)
				}
				continue
			}
			fine := parts[at].Problem == ""
			_, _, err := NewSchedule(s, JobTypeGo, now)
			// The parser lets these two pass; they are slips all the same.
			if f == "1," || f == "*-3" {
				fine = err == nil
			}
			if fine != (err == nil) {
				t.Errorf("%q: explained as %+v, the parser says %v", s, parts[at], err)
			}
		}
	}
}

func TestNewSchedule(t *testing.T) {
	now := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	for in, want := range map[string]string{
		"daily 7:30": "30 7 * * *", "weekdays 7:30": "30 7 * * 1-5", "@weekly": "0 0 * * 0", "0 9 1,15 * *": "0 9 1,15 * *",
		"hourly": "0 * * * *", "mon,thu 18:00": "0 18 * * 1,4", "every 15 min": "*/15 * * * *",
		"in 20 min": "once", "18:30": "once", "tomorrow 9:00": "once", "2027-03-04 9:00": "once",
		"2026-03-04 9:00": "passed", "2029-03-04 9:00": "year away", "whenever": "!", "": "!",
	} {
		s, once, err := NewSchedule(in, JobTypeGo, now)
		switch {
		case want == "once":
			if err != nil || !once {
				t.Errorf("%q: %q, once %v, %v", in, s, once, err)
			}
		case strings.Contains(want, "*"):
			if s != want || once || err != nil {
				t.Errorf("%q: %q, once %v, %v", in, s, once, err)
			}
		default:
			if err == nil || !strings.Contains(err.Error(), strings.Trim(want, "!")) {
				t.Errorf("%q: %q, %v", in, s, err)
			}
		}
	}
}
