package topui

import (
	"fmt"
	"strconv"
	"time"
)

// size writes bytes in at most five characters.
func size(b uint64) string {
	v := float64(b)
	for _, u := range []string{"B", "K", "M", "G", "T"} {
		if v < 1000 || u == "T" {
			if v < 10 && u != "B" && u != "K" {
				return fmt.Sprintf("%.1f%s", v, u)
			}
			return fmt.Sprintf("%.0f%s", v, u)
		}
		v /= 1024
	}
	return ""
}

// count writes a number of tokens or calls: 612, 1,120, 38.1k, 5.2M.
func count(n int) string {
	switch {
	case n < 1000:
		return strconv.Itoa(n)
	case n < 10_000:
		return fmt.Sprintf("%d,%03d", n/1000, n%1000)
	case n < 99_950:
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	case n < 999_500:
		return fmt.Sprintf("%.0fk", float64(n)/1000)
	case n < 99_950_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	}
	return fmt.Sprintf("%.0fM", float64(n)/1e6)
}

// orBlank is count without a nought.
func orBlank(n int) string {
	if n == 0 {
		return ""
	}
	return count(n)
}

// speed writes tokens a second; est marks what was worked out from bytes.
func speed(v float64, est bool) string {
	if v <= 0 {
		return ""
	}
	s := fmt.Sprintf("%.1f", v)
	if v >= 1000 {
		s = count(int(v + 0.5))
	}
	if est {
		return "~" + s
	}
	return s
}

// clock writes a duration as 0:19, 1:02:03 or 3d 04:12.
func clock(sec float64) string {
	n := int(sec)
	switch {
	case n < 3600:
		return fmt.Sprintf("%d:%02d", n/60, n%60)
	case n < 86400:
		return fmt.Sprintf("%d:%02d:%02d", n/3600, n/60%60, n%60)
	}
	return fmt.Sprintf("%dd %02d:%02d", n/86400, n/3600%24, n/60%60)
}

// secs writes a short time: 0.4s, 12s, 3:20.
func secs(v float64) string {
	switch {
	case v <= 0:
		return ""
	case v < 9.95:
		return fmt.Sprintf("%.1fs", v)
	case v < 100:
		return fmt.Sprintf("%.0fs", v)
	}
	return clock(v)
}

func percent(part, whole float64) string {
	if whole <= 0 {
		return ""
	}
	return fmt.Sprintf("%.0f%%", 100*part/whole)
}

// ago says how long ago t was.
func ago(now, t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := max(now.Sub(t), 0)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	}
	if d >= 72*time.Hour {
		return fmt.Sprintf("%dd ago", int(d.Hours())/24)
	}
	return fmt.Sprintf("%dh ago", int(d.Hours()))
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return strconv.Itoa(n) + " " + many
}
