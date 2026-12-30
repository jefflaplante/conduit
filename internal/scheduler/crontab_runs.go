package scheduler

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// How the gateway learns of the runs of cron scripts, which the system's
// cron starts and not the gateway. Each managed crontab line begins with a
// few shell words that note the run in a file of runDir:
//
//	<hash of the job id>.<start>.<pid>            while it runs; takes its standard error
//	<hash of the job id>.<start>.<pid>.<status>   once it has ended
//
// The command itself is not touched, only preceded, so quoting, comments and
// exits in it work as before, and it runs just the same when the directory
// is gone or not writable. What it wrote to standard error still goes to
// cron at the end. A command that replaces the shell (exec) or is killed
// with it reports no end; that is no failure here.

const (
	runGrace     = 2 * time.Minute    // how late a start may be
	runKeepStart = 7 * 24 * time.Hour // a start without an end
	runPoll      = 10 * time.Second
	maxRunStderr = 1500
)

// WithRunReports makes cron scripts report their runs in dir.
func WithRunReports(dir string) Option {
	return func(s *Scheduler) { s.runDir = dir }
}

var (
	runDirSafe  = regexp.MustCompile(`^/[A-Za-z0-9/._@+ -]*$`)
	runFileName = regexp.MustCompile(`^([0-9a-f]{12})\.([0-9]{1,12})\.[0-9]+(?:\.([0-9]{1,3}))?$`)
	runPrefix   = regexp.MustCompile(`_c='[^']*'\.\$\(date \+\\%s\)\.\$\$; if true .*? 0; fi; `)
)

func runKey(jobID string) string {
	sum := sha256.Sum256([]byte(jobID))
	return hex.EncodeToString(sum[:6])
}

// reportPrefix is what a crontab line begins with to report its runs.
func reportPrefix(dir, jobID string) string {
	return `_c='` + filepath.Join(dir, runKey(jobID)) + `'.$(date +\%s).$$; if true 2>/dev/null >"$_c"; then exec 9>&2 2>"$_c"; ` +
		`trap '_s=$?; cat "$_c" >&9; touch "$_c"; mv "$_c" "$_c.$_s"' 0; fi; `
}

// crontabLine renders the managed crontab line of a system job, and says
// whether it reports its runs: not without a directory, nor when the line
// would get longer than cron takes.
func (s *Scheduler) crontabLine(job *Job) (line string, reports bool, err error) {
	plain, err := CrontabLine(job, s.crontagMarker)
	if err != nil || s.runDir == "" || !runDirSafe.MatchString(s.runDir) {
		return plain, false, err
	}
	if err := os.MkdirAll(s.runDir, 0o700); err != nil {
		return plain, false, nil
	}
	j := *job
	j.Command = reportPrefix(s.runDir, job.ID) + job.Command
	line, err = CrontabLine(&j, s.crontagMarker)
	if err != nil || len(line) > maxCrontabLine {
		return plain, false, nil
	}
	return line, true, nil
}

// syncRunReports gives the lines that are in the crontab already the words
// that report, at start. A line somebody has changed by hand is left alone.
func (s *Scheduler) syncRunReports() {
	s.mu.Lock()
	defer s.mu.Unlock()
	var jobs []*Job
	for _, j := range s.jobs {
		if j.Type == JobTypeSystem && j.Enabled {
			jobs = append(jobs, j)
		}
	}
	if s.runDir == "" || len(jobs) == 0 {
		return
	}
	lines, err := s.readSystemCrontab()
	if err != nil {
		log.Printf("[Scheduler] Cron scripts do not report their runs: %v", err)
		return
	}
	changed := false
	for _, j := range jobs {
		plain, err := CrontabLine(j, s.crontagMarker)
		if err != nil {
			continue
		}
		want, reports, err := s.crontabLine(j)
		if err != nil {
			continue
		}
		for i, l := range lines {
			if !lineHasJobID(l, j.ID) || runPrefix.ReplaceAllLiteralString(strings.TrimSpace(l), "") != plain {
				continue
			}
			if l != want {
				lines[i], changed = want, true
			}
			s.noteReports(j.ID, reports)
		}
	}
	if !changed {
		return
	}
	if err := s.writeSystemCrontab(lines); err != nil {
		log.Printf("[Scheduler] Cron scripts do not report their runs: %v", err)
		s.reporting = nil
	}
}

// noteReports remembers since when a job's line reports. The caller holds
// s.mu. Cron takes up to a minute to see a new line.
func (s *Scheduler) noteReports(jobID string, reports bool) {
	if !reports {
		delete(s.reporting, jobID)
		return
	}
	if s.reporting == nil {
		s.reporting = map[string]time.Time{}
	}
	s.reporting[jobID] = time.Now().Add(time.Minute)
}

// Reports says whether a cron script's runs are known here.
func (s *Scheduler) Reports(jobID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.reporting[jobID]
	return ok
}

type scriptRun struct {
	path   string
	key    string
	start  time.Time
	status int
}

// collectRuns takes in the runs that cron scripts have reported, and finds
// those that should have started and did not.
func (s *Scheduler) collectRuns(now time.Time) {
	if s.runDir == "" {
		return
	}
	entries, err := os.ReadDir(s.runDir)
	if err != nil && !os.IsNotExist(err) {
		log.Printf("[Scheduler] Runs of cron scripts: %v", err)
		return
	}
	started := map[string]time.Time{}
	var ended []scriptRun
	for _, e := range entries {
		m := runFileName.FindStringSubmatch(e.Name())
		if m == nil || !e.Type().IsRegular() {
			continue
		}
		sec, _ := strconv.ParseInt(m[2], 10, 64)
		r := scriptRun{path: filepath.Join(s.runDir, e.Name()), key: m[1], start: time.Unix(sec, 0)}
		if r.start.After(started[r.key]) {
			started[r.key] = r.start
		}
		if m[3] == "" {
			if now.Sub(r.start) > runKeepStart {
				_ = os.Remove(r.path)
			}
			continue
		}
		r.status, _ = strconv.Atoi(m[3])
		ended = append(ended, r)
	}
	sort.Slice(ended, func(i, k int) bool { return ended[i].start.Before(ended[k].start) })
	for _, r := range ended {
		s.takeRun(r)
	}
	s.findMissed(started, now)
}

func (s *Scheduler) takeRun(r scriptRun) {
	end := r.start
	if st, err := os.Stat(r.path); err == nil {
		end = st.ModTime()
	}
	stderr := ""
	if r.status != 0 {
		stderr = fileEnd(r.path, maxRunStderr)
	}
	// Gone first: a run is better lost than counted again and again.
	if err := os.Remove(r.path); err != nil {
		log.Printf("[Scheduler] Runs of cron scripts: %v", err)
		return
	}
	s.mu.Lock()
	var snap *Job
	for id, j := range s.jobs {
		if j.Type == JobTypeSystem && runKey(id) == r.key {
			start := r.start
			j.LastRun = &start
			j.RunCount++
			snap = snapshotJob(j)
		}
	}
	s.mu.Unlock()
	if snap == nil {
		return // removed since
	}
	var err error
	if r.status != 0 {
		err = &ScriptError{r.status, stderr}
	}
	if end.Before(r.start) {
		end = r.start
	}
	s.report(s.finishRun(snap, err, r.start, end))
}

// findMissed looks for scripts that were due and did not start.
func (s *Scheduler) findMissed(started map[string]time.Time, now time.Time) {
	s.mu.Lock()
	var missed []*Job
	for id, since := range s.reporting {
		j := s.jobs[id]
		if j == nil || !j.Enabled {
			continue
		}
		if t := started[runKey(id)]; t.After(since) {
			since = t
			s.reporting[id] = t
		}
		if due := j.NextAfter(since); !due.IsZero() && now.Sub(due) > runGrace {
			s.reporting[id] = now
			missed = append(missed, snapshotJob(j))
		}
	}
	s.mu.Unlock()
	for _, j := range missed {
		s.report(s.finishRun(j, errMissed, now, now))
	}
}

// fileEnd is the last n bytes of a file, from the start of a line where
// there is one.
func fileEnd(path string, n int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	cut := false
	if st, err := f.Stat(); err == nil && st.Size() > n {
		cut = true
		_, _ = f.Seek(-n, io.SeekEnd)
	}
	raw, _ := io.ReadAll(io.LimitReader(f, n))
	text := string(raw)
	if cut {
		if _, rest, ok := strings.Cut(text, "\n"); ok && strings.TrimSpace(rest) != "" {
			text = rest
		}
		text = "… " + text
	}
	return text
}

// watchRuns collects while the scheduler runs.
func (s *Scheduler) watchRuns() {
	defer s.wg.Done()
	t := time.NewTicker(runPoll)
	defer t.Stop()
	for {
		s.collectRuns(time.Now())
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
		}
	}
}
