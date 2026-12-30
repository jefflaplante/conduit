package top

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// procReader reads process figures from a /proc tree. root is /proc, or a
// made-up tree in tests.
type procReader struct {
	root     string
	pageSize uint64
}

// clockTick is USER_HZ, which Linux fixes at 100 for user space on every
// architecture Go runs on.
const clockTick = 100

// procStat is what /proc/<pid>/stat says.
type procStat struct {
	pid, ppid int
	comm      string
	cpu       float64 // seconds used, user and system
	threads   int
	start     float64 // seconds after boot
	rss       uint64
}

func (p procReader) read(parts ...string) (string, bool) {
	raw, err := os.ReadFile(filepath.Join(append([]string{p.root}, parts...)...))
	return string(raw), err == nil
}

func (p procReader) stat(pid int) (procStat, bool) {
	text, ok := p.read(strconv.Itoa(pid), "stat")
	if !ok {
		return procStat{}, false
	}
	return parseStat(text, p.pageSize)
}

// parseStat reads a stat line. The command name stands in parentheses and
// may itself hold spaces and parentheses, so the fields are counted from
// the last one.
func parseStat(text string, pageSize uint64) (procStat, bool) {
	open, end := strings.IndexByte(text, '('), strings.LastIndexByte(text, ')')
	if open < 0 || end < open {
		return procStat{}, false
	}
	var s procStat
	var err error
	if s.pid, err = strconv.Atoi(strings.TrimSpace(text[:open])); err != nil {
		return procStat{}, false
	}
	s.comm = text[open+1 : end]
	f := strings.Fields(text[end+1:]) // f[0] is field 3, the state
	if len(f) < 22 {
		return procStat{}, false
	}
	num := func(field int) float64 {
		v, _ := strconv.ParseFloat(f[field-3], 64)
		return max(v, 0)
	}
	s.ppid = int(num(4))
	s.cpu = (num(14) + num(15)) / clockTick
	s.threads = int(num(20))
	s.start = num(22) / clockTick
	s.rss = uint64(num(24)) * pageSize
	return s, true
}

// tree returns pid and everything below it, each parent before its
// children, with the distance from pid.
func (p procReader) tree(pid int) ([]procStat, []int) {
	root, ok := p.stat(pid)
	if !ok {
		return nil, nil
	}
	var out []procStat
	var depth []int
	kids := p.childLister()
	var walk func(s procStat, d int)
	walk = func(s procStat, d int) {
		out, depth = append(out, s), append(depth, d)
		if d > 16 || len(out) > maxProcs {
			return
		}
		for _, k := range kids(s.pid) {
			// A pid that was handed to another process since is not
			// ours.
			if c, ok := p.stat(k); ok && c.ppid == s.pid {
				walk(c, d+1)
			}
		}
	}
	walk(root, 0)
	return out, depth
}

// maxProcs bounds the process list.
const maxProcs = 200

// childLister uses the kernel's own children lists, and reads every
// process's parent once where the kernel has none.
func (p procReader) childLister() func(int) []int {
	self := strconv.Itoa(os.Getpid())
	if _, err := os.Stat(filepath.Join(p.root, self, "task", self, "children")); err == nil {
		return func(pid int) []int {
			var out []int
			dir := strconv.Itoa(pid)
			tasks, _ := os.ReadDir(filepath.Join(p.root, dir, "task"))
			for _, t := range tasks {
				text, _ := p.read(dir, "task", t.Name(), "children")
				for _, f := range strings.Fields(text) {
					if k, err := strconv.Atoi(f); err == nil {
						out = append(out, k)
					}
				}
			}
			return out
		}
	}
	byParent := map[int][]int{}
	entries, _ := os.ReadDir(p.root)
	for _, e := range entries {
		if pid, err := strconv.Atoi(e.Name()); err == nil {
			if s, ok := p.stat(pid); ok {
				byParent[s.ppid] = append(byParent[s.ppid], pid)
			}
		}
	}
	return func(pid int) []int { return byParent[pid] }
}

// command is the process's command line on one line.
func (p procReader) command(s procStat) string {
	text, _ := p.read(strconv.Itoa(s.pid), "cmdline")
	text = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f {
			return ' '
		}
		return r
	}, text))
	if text == "" {
		return "[" + s.comm + "]"
	}
	return text
}

func (p procReader) openFiles(pid int) int {
	d, err := os.Open(filepath.Join(p.root, strconv.Itoa(pid), "fd"))
	if err != nil {
		return 0
	}
	defer d.Close()
	names, _ := d.Readdirnames(-1)
	return len(names)
}

func (p procReader) fileLimit(pid int) int {
	text, _ := p.read(strconv.Itoa(pid), "limits")
	for _, line := range strings.Split(text, "\n") {
		if rest, ok := strings.CutPrefix(line, "Max open files"); ok {
			if f := strings.Fields(rest); len(f) > 0 {
				n, _ := strconv.Atoi(f[0])
				return n
			}
		}
	}
	return 0
}

// cpuTimes are the machine's CPU seconds: all of them, and the ones spent
// on nothing.
func (p procReader) cpuTimes() (total, idle float64, ok bool) {
	text, ok := p.read("stat")
	if !ok {
		return 0, 0, false
	}
	line, _, _ := strings.Cut(text, "\n")
	f := strings.Fields(line)
	if len(f) < 5 || f[0] != "cpu" {
		return 0, 0, false
	}
	// guest time (fields 9 and 10) is already inside user time.
	for i := 1; i < len(f) && i <= 8; i++ {
		v, _ := strconv.ParseFloat(f[i], 64)
		total += v
		if i == 4 || i == 5 { // idle, iowait
			idle += v
		}
	}
	return total / clockTick, idle / clockTick, true
}

func (p procReader) uptime() float64 {
	text, _ := p.read("uptime")
	if f := strings.Fields(text); len(f) > 0 {
		v, _ := strconv.ParseFloat(f[0], 64)
		return v
	}
	return 0
}
