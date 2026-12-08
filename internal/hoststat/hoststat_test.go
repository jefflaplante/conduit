package hoststat

import (
	"runtime"
	"testing"
)

func f(v float64) *float64 { return &v }

func TestParsers(t *testing.T) {
	l1, l5, l15, ok := parseLoadavg("0.04 0.10 0.09 1/321 12345\n")
	if !ok || l1 != 0.04 || l5 != 0.10 || l15 != 0.09 {
		t.Errorf("loadavg = %v %v %v %v", l1, l5, l15, ok)
	}
	if _, _, _, ok := parseLoadavg("garbage"); ok {
		t.Error("bad loadavg accepted")
	}
	total, avail := parseMeminfo("MemTotal:        7654321 kB\nMemFree:  100 kB\nMemAvailable:    5000000 kB\nBogus\n")
	if total != 7654321*1024 || avail != 5000000*1024 {
		t.Errorf("meminfo = %d %d", total, avail)
	}
	if parseUptime("158400.52 300000.00\n") != 158400 || parseUptime("") != 0 || parseUptime("x") != 0 {
		t.Error("uptime parse")
	}
}

func TestChecks(t *testing.T) {
	const gib = 1 << 30
	healthy := Stats{CPUs: 4, Load5: f(0.5), MemTotalBytes: 8 * gib, MemAvailableBytes: 6 * gib,
		DiskTotalBytes: 100 * gib, DiskFreeBytes: 40 * gib}
	checks := Checks(healthy)
	if len(checks) != 3 || Worst(checks) != OK {
		t.Fatalf("healthy = %+v", checks)
	}
	if checks[2].Detail != "40.0 GiB of 100.0 GiB free" {
		t.Errorf("disk detail = %q", checks[2].Detail)
	}

	tight := healthy
	tight.DiskFreeBytes = 12 * gib // 12%: warn
	tight.Load5 = f(4.2)           // over 1 per CPU: warn
	if got := Checks(tight); got[0].State != Warn || got[2].State != Warn || Worst(got) != Warn {
		t.Errorf("tight = %+v", got)
	}

	bad := healthy
	bad.MemAvailableBytes = gib / 4 // about 3%: crit
	bad.Load5 = f(9)                // over 2 per CPU: crit
	if got := Checks(bad); got[0].State != Crit || got[1].State != Crit || Worst(got) != Crit {
		t.Errorf("bad = %+v", got)
	}

	// Numbers that could not be read produce no check, not a false alarm.
	if got := Checks(Stats{CPUs: 4}); len(got) != 0 || Worst(got) != OK {
		t.Errorf("empty = %+v", got)
	}
}

func TestBytes(t *testing.T) {
	for n, want := range map[uint64]string{0: "0 B", 1023: "1023 B", 1536: "1.5 KiB", 12 << 30: "12.0 GiB"} {
		if got := Bytes(n); got != want {
			t.Errorf("Bytes(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestReadOnThisHost(t *testing.T) {
	s := Read(t.TempDir())
	if s.OS != runtime.GOOS || s.CPUs < 1 {
		t.Fatalf("read = %+v", s)
	}
	if runtime.GOOS == "linux" {
		if s.Load1 == nil || s.MemTotalBytes == 0 || s.DiskTotalBytes == 0 || s.Kernel == "" {
			t.Errorf("linux reading is missing fields: %+v", s)
		}
	}
}
