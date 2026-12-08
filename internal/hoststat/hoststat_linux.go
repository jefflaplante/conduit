//go:build linux

package hoststat

import (
	"os"
	"strings"
	"syscall"
)

func readPlatform(s *Stats, diskPath string) {
	if raw, err := os.ReadFile("/proc/sys/kernel/osrelease"); err == nil {
		s.Kernel = strings.TrimSpace(string(raw))
	}
	if raw, err := os.ReadFile("/proc/uptime"); err == nil {
		s.UptimeSeconds = parseUptime(string(raw))
	}
	if raw, err := os.ReadFile("/proc/loadavg"); err == nil {
		if l1, l5, l15, ok := parseLoadavg(string(raw)); ok {
			s.Load1, s.Load5, s.Load15 = &l1, &l5, &l15
		}
	}
	if raw, err := os.ReadFile("/proc/meminfo"); err == nil {
		s.MemTotalBytes, s.MemAvailableBytes = parseMeminfo(string(raw))
	}
	if diskPath != "" {
		var fs syscall.Statfs_t
		if err := syscall.Statfs(diskPath, &fs); err == nil && fs.Blocks > 0 {
			size := uint64(fs.Bsize)
			s.DiskPath = diskPath
			s.DiskTotalBytes = fs.Blocks * size
			// Bavail: what an unprivileged process can still use.
			s.DiskFreeBytes = fs.Bavail * size
		}
	}
}
