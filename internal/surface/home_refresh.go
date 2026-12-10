package surface

import (
	"fmt"
	"hash/fnv"
	"regexp"
	"strconv"
	"strings"
)

// Refresh schedules of home tiles: turning Refresh.Every into a cron
// expression (moved out of home.go unchanged).

var (
	intervalPattern = regexp.MustCompile(`^([0-9]{1,2})([mhd])$`)
	cronFieldChars  = regexp.MustCompile(`^[0-9*/,\-]+$`)
	everyMinutes    = regexp.MustCompile(`^\*/([0-9]+)$`)
)

// Intervals a refresh may use. Five minutes is the floor: every refresh is
// an agent turn.
var (
	refreshMinutes = []int{5, 10, 15, 20, 30}
	refreshHours   = []int{1, 2, 3, 4, 6, 8, 12}
)

// RefreshSchedule turns a Refresh.Every into a five-field cron expression.
// Interval forms are spread over the hour by a hash of the tile id, so
// tiles on the same interval do not all fire in the same minute.
func RefreshSchedule(every, id string) (string, error) {
	every = strings.ToLower(strings.TrimSpace(every))
	bad := func(msg string) (string, error) {
		return "", verr("widget.refresh.every", "%s (use 5m, 10m, 15m, 20m, 30m, 1h, 2h, 3h, 4h, 6h, 8h, 12h, 1d, a five-field cron expression, or off)", msg)
	}
	if every == "" {
		return bad("is required")
	}
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(id))
	seed := int(hash.Sum32() % 3600)

	if m := intervalPattern.FindStringSubmatch(every); m != nil {
		n, _ := strconv.Atoi(m[1])
		switch m[2] {
		case "m":
			if !containsInt(refreshMinutes, n) {
				return bad("unsupported minute interval")
			}
			var minutes []string
			for at := seed % n; at < 60; at += n {
				minutes = append(minutes, strconv.Itoa(at))
			}
			return strings.Join(minutes, ",") + " * * * *", nil
		case "h":
			if !containsInt(refreshHours, n) {
				return bad("unsupported hour interval")
			}
			if n == 1 {
				return fmt.Sprintf("%d * * * *", seed%60), nil
			}
			return fmt.Sprintf("%d */%d * * *", seed%60, n), nil
		default:
			if n != 1 {
				return bad("only 1d is supported for days")
			}
			return fmt.Sprintf("%d 6 * * *", seed%60), nil
		}
	}

	fields := strings.Fields(every)
	if len(fields) != 5 {
		return bad("is not an interval or a five-field cron expression")
	}
	for _, f := range fields {
		if !cronFieldChars.MatchString(f) {
			return bad("cron fields may use only digits and * / , -")
		}
	}
	minute := fields[0]
	if minute == "*" {
		return bad("runs every minute; the floor is every 5 minutes")
	}
	if m := everyMinutes.FindStringSubmatch(minute); m != nil {
		if n, _ := strconv.Atoi(m[1]); n < 5 {
			return bad("runs more often than every 5 minutes")
		}
	}
	if strings.Count(minute, ",") >= 12 {
		return bad("runs more often than every 5 minutes")
	}
	return strings.Join(fields, " "), nil
}

func containsInt(list []int, n int) bool {
	for _, x := range list {
		if x == n {
			return true
		}
	}
	return false
}
