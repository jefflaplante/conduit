// Package hoststat reads a few facts about the machine the gateway runs on
// (load, memory, disk, kernel) and turns them into simple health checks.
// Standard library only. On Linux the numbers come from /proc and statfs;
// elsewhere only the fields the Go runtime knows are filled, and a check
// whose number is missing is left out.
package hoststat

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
)

// Stats is a point-in-time reading. A zero or nil field was not available.
type Stats struct {
	Hostname string `json:"hostname,omitempty"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Kernel   string `json:"kernel,omitempty"`
	CPUs     int    `json:"cpus"`

	// Host uptime, not the gateway's.
	UptimeSeconds int64 `json:"uptime_seconds,omitempty"`

	Load1  *float64 `json:"load1,omitempty"`
	Load5  *float64 `json:"load5,omitempty"`
	Load15 *float64 `json:"load15,omitempty"`

	MemTotalBytes     uint64 `json:"mem_total_bytes,omitempty"`
	MemAvailableBytes uint64 `json:"mem_available_bytes,omitempty"`

	// The filesystem that holds DiskPath (the gateway's data directory).
	DiskPath       string `json:"disk_path,omitempty"`
	DiskTotalBytes uint64 `json:"disk_total_bytes,omitempty"`
	DiskFreeBytes  uint64 `json:"disk_free_bytes,omitempty"`
}

// Read takes a reading. diskPath names a directory on the filesystem to
// report; empty skips the disk.
func Read(diskPath string) Stats {
	s := Stats{OS: runtime.GOOS, Arch: runtime.GOARCH, CPUs: runtime.NumCPU()}
	if name, err := os.Hostname(); err == nil {
		s.Hostname = name
	}
	readPlatform(&s, diskPath)
	return s
}

// Check is one health heuristic.
type Check struct {
	Name   string `json:"name"`   // "load", "memory", "disk" (the gateway adds "ai", "home")
	State  string `json:"state"`  // "ok", "warn" or "crit"
	Detail string `json:"detail"` // the number behind it, for a person
}

// Check states.
const (
	OK   = "ok"
	Warn = "warn"
	Crit = "crit"
)

// Checks judges a reading. The thresholds are rules of thumb for a small
// single-purpose host: load per CPU over 1 (warn) or 2 (crit) for five
// minutes; less than 15% (warn) or 5% (crit) of memory available; less
// than 15% (warn) or 5% (crit) of the data disk free.
func Checks(s Stats) []Check {
	var out []Check
	if s.Load5 != nil && s.CPUs > 0 {
		per := *s.Load5 / float64(s.CPUs)
		state := OK
		switch {
		case per >= 2:
			state = Crit
		case per >= 1:
			state = Warn
		}
		out = append(out, Check{Name: "load", State: state,
			Detail: fmt.Sprintf("%.2f over 5 min on %d CPUs", *s.Load5, s.CPUs)})
	}
	if s.MemTotalBytes > 0 {
		out = append(out, Check{Name: "memory", State: shortage(s.MemAvailableBytes, s.MemTotalBytes),
			Detail: fmt.Sprintf("%s of %s available", Bytes(s.MemAvailableBytes), Bytes(s.MemTotalBytes))})
	}
	if s.DiskTotalBytes > 0 {
		out = append(out, Check{Name: "disk", State: shortage(s.DiskFreeBytes, s.DiskTotalBytes),
			Detail: fmt.Sprintf("%s of %s free", Bytes(s.DiskFreeBytes), Bytes(s.DiskTotalBytes))})
	}
	return out
}

func shortage(free, total uint64) string {
	share := float64(free) / float64(total)
	switch {
	case share < 0.05:
		return Crit
	case share < 0.15:
		return Warn
	}
	return OK
}

// Worst returns the most severe state among checks, OK when there are none.
func Worst(checks []Check) string {
	worst := OK
	for _, c := range checks {
		if c.State == Crit {
			return Crit
		}
		if c.State == Warn {
			worst = Warn
		}
	}
	return worst
}

// Bytes formats a size with a binary unit: "1.6 GiB".
func Bytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return strconv.FormatUint(n, 10) + " B"
	}
	value, suffix := float64(n), ""
	for _, s := range []string{"KiB", "MiB", "GiB", "TiB", "PiB"} {
		value /= unit
		suffix = s
		if value < unit {
			break
		}
	}
	return strconv.FormatFloat(value, 'f', 1, 64) + " " + suffix
}

// parseLoadavg reads the three averages from /proc/loadavg text.
func parseLoadavg(text string) (l1, l5, l15 float64, ok bool) {
	fields := strings.Fields(text)
	if len(fields) < 3 {
		return 0, 0, 0, false
	}
	var vals [3]float64
	for i := 0; i < 3; i++ {
		v, err := strconv.ParseFloat(fields[i], 64)
		if err != nil || v < 0 {
			return 0, 0, 0, false
		}
		vals[i] = v
	}
	return vals[0], vals[1], vals[2], true
}

// parseMeminfo reads MemTotal and MemAvailable (in bytes) from /proc/meminfo
// text.
func parseMeminfo(text string) (total, available uint64) {
	for _, line := range strings.Split(text, "\n") {
		key, rest, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		kb, err := strconv.ParseUint(fields[0], 10, 64)
		if err != nil {
			continue
		}
		switch key {
		case "MemTotal":
			total = kb * 1024
		case "MemAvailable":
			available = kb * 1024
		}
	}
	return total, available
}

// parseUptime reads whole seconds from /proc/uptime text.
func parseUptime(text string) int64 {
	fields := strings.Fields(text)
	if len(fields) == 0 {
		return 0
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || v < 0 {
		return 0
	}
	return int64(v)
}
