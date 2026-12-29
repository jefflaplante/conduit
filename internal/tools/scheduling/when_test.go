package scheduling

import (
	"strings"
	"testing"
	"time"
)

func TestWhen(t *testing.T) {
	paris, err := time.LoadLocation("Europe/Paris")
	if err != nil {
		t.Skip(err)
	}
	now := time.Date(2026, 4, 1, 10, 30, 0, 0, paris) // a Wednesday
	for _, c := range []struct {
		w              When
		schedule, next string
	}{
		{When{InMinutes: 20}, "", "2026-04-01 10:50"},
		{When{At: "18:30"}, "", "2026-04-01 18:30"},
		{When{At: "9:00"}, "", "2026-04-02 09:00"},
		{When{At: "9 am", Repeat: "once"}, "", "2026-04-02 09:00"},
		{When{At: "tomorrow 7:15pm"}, "", "2026-04-02 19:15"},
		{When{At: "2026-05-01T09:00"}, "", "2026-05-01 09:00"},
		{When{At: "Wednesday 9:00"}, "", "2026-04-08 09:00"},
		{When{At: "friday at 9:00"}, "", "2026-04-03 09:00"},
		{When{At: "9:00", Repeat: "daily"}, "0 9 * * *", "2026-04-02 09:00"},
		{When{At: "18:30", Repeat: "Mon,Thu"}, "30 18 * * 1,4", "2026-04-02 18:30"},
		{When{At: "18:30", Repeat: "weekdays"}, "30 18 * * 1-5", "2026-04-01 18:30"},
		{When{At: "2026-05-04 08:00", Repeat: "weekly"}, "0 8 * * 1", "2026-05-04 08:00"},
		{When{At: "2026-05-15 08:00", Repeat: "monthly"}, "0 8 15 * *", "2026-05-15 08:00"},
		{When{Repeat: "hourly"}, "0 * * * *", "2026-04-01 11:00"},
		{When{Repeat: "15 6 * * 0"}, "15 6 * * 0", "2026-04-05 06:15"},
	} {
		schedule, at, err := c.w.Resolve(now)
		if err != nil || schedule != c.schedule || at.In(paris).Format("2006-01-02 15:04") != c.next {
			// Schedules without a zone run in the server's: compare those
			// only when it is the same.
			if err == nil && schedule == c.schedule && schedule != "" && time.Local.String() != paris.String() {
				continue
			}
			t.Errorf("%+v = %q %s %v, want %q %s", c.w, schedule, at, err, c.schedule, c.next)
		}
	}
	schedule, at, err := When{At: "8:00", Repeat: "daily", Zone: "Asia/Tokyo"}.Resolve(now)
	if err != nil || schedule != "CRON_TZ=Asia/Tokyo 0 8 * * *" || !at.Equal(time.Date(2026, 4, 1, 23, 0, 0, 0, time.UTC)) {
		t.Errorf("zone: %q %s %v", schedule, at, err)
	}
	for _, w := range []When{{}, {At: "soon"}, {At: "2026-03-01 09:00"}, {At: "9:00", Repeat: "sometimes"}, {InMinutes: 5, At: "9:00"},
		{At: "9:00", Zone: "Nowhere"}, {InMinutes: -1}, {At: "25:00"}} {
		if _, at, err := w.Resolve(now); err == nil {
			t.Errorf("%+v accepted: %s", w, at)
		}
	}
}

func TestShortestGapAndDescribe(t *testing.T) {
	now := time.Now()
	if gap, err := ShortestGap("0 9,10 * * *", now); err != nil || gap != time.Hour {
		t.Fatalf("gap %s %v", gap, err)
	}
	nine := time.Date(2026, 4, 1, 9, 0, 0, 0, time.UTC)
	for schedule, want := range map[string]string{
		"": "once", "0 9 * * *": "every day at 09:00", "0 9 * * 1-5": "on weekdays at 09:00", "0 9 * * 1,4": "every Monday, Thursday at 09:00",
		"0 9 5 * *": "every month on day 5 at 09:00", "0 * * * *": "every hour", "*/20 9 * * *": "schedule */20 9",
		"CRON_TZ=Asia/Tokyo 0 9 * * *": "every day at 09:00 (Asia/Tokyo)", "0 9 1 5 *": "schedule 0 9 1 5",
	} {
		if got := Describe(schedule, nine); !strings.Contains(got, want) {
			t.Errorf("%q = %q, want %q", schedule, got, want)
		}
	}
}
