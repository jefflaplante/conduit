package gateway

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"conduit/internal/hoststat"
	"conduit/internal/housekeeping"
)

// More of the Services view of `conduit top` (top_services.go): the models,
// the databases, housekeeping and the host.

// ---- the models ----

func (g *Gateway) aiParts(time.Time) []*servicePart {
	var out []*servicePart
	if g.monitoring != nil && g.monitoring.TokenWindow != nil {
		h := g.monitoring.TokenWindow.Snapshot().Hour
		p := newService("ai", hoststat.OK, fmt.Sprintf("%d calls in the last hour, %d failed", h.Requests, h.Errors))
		if h.Errors > 0 {
			state := hoststat.Warn
			if h.Requests > 0 && h.Errors*2 >= h.Requests && h.Errors >= 5 {
				state = hoststat.Crit
			}
			p.v.State = state
			p.problem(state, fmt.Sprintf("%d of %d model calls failed in the last hour.", h.Errors, h.Requests),
				"View 3 shows which model, view 8 its address and key.")
		}
		p.fact("Last hour", "%d tokens in, %d out", h.InputTokens+h.CacheRead+h.CacheWrite, h.OutputTokens)
		if g.ai != nil {
			var down []string
			for _, n := range nonRoutableProviders(g.ai) {
				down = append(down, fmt.Sprint(n))
			}
			p.fact("Not routable", "%s", strings.Join(down, ", "))
		}
		out = append(out, p)
	}
	c, ok := g.modelQueueCheck()
	if !ok {
		return out
	}
	p := newService(c.Name, c.State, c.Detail)
	for _, s := range g.ai.ProviderSlots() {
		if s.Limit == 0 {
			continue
		}
		name := s.Provider
		if s.Model != "" {
			name += "/" + s.Model
		}
		t := fmt.Sprintf("%s: %d of %d running, %d waiting; %d of %d calls had to wait, the longest %s", name, s.InFlight, s.Limit,
			s.Waiting+s.WaitingBackground, s.Queued, s.Acquired+s.Abandoned, (time.Duration(s.MaxWaitMs) * time.Millisecond).Round(time.Second))
		p.fact("Slots", "%s", t)
	}
	if c.State != hoststat.OK {
		p.problem(c.State, fmt.Sprintf("Somebody waited %d seconds or more for a model within the last hour.", int(modelWaitWarn.Seconds())),
			"View 1 shows who runs now, and x stops a turn. More calls at once is the limit in view 8, if the model server has the memory.")
	}
	return append(out, p)
}

// ---- brain, search, databases ----

func (g *Gateway) brainParts(time.Time) []*servicePart {
	if !g.cognition.BrainEnabled() {
		return nil
	}
	p := newService("brain", hoststat.OK, "open")
	for _, d := range g.topDatabases() {
		if d.Name != "brain.db" {
			continue
		}
		p.fact("File", "%s", d.Path)
		if fi, err := os.Stat(d.Path); err == nil {
			p.fact("Size", "%s, last written %s", hoststat.Bytes(uint64(fi.Size())), fi.ModTime().Local().Format("Jan 2 15:04"))
		}
	}
	return one(p)
}

func (g *Gateway) searchParts(now time.Time) []*servicePart {
	s, cfg := g.search, g.currentConfig()
	if s == nil || cfg == nil {
		return nil
	}
	p := newService("search", hoststat.OK, "by words")
	p.fact("Workspace", "%s", s.WorkspaceDir)
	if s.SearchDB != nil {
		p.fact("Index", "%s", s.SearchDB.Path())
	} else if cfg.Search.IsEnabled() {
		p.v.State, p.v.Detail = hoststat.Warn, "search.db did not open; gateway.db stands in"
		p.problem(hoststat.Warn, "search.db could not be opened, so only the workspace and the messages are searched, in gateway.db.",
			"It holds nothing of its own: with the gateway stopped, move the file away and it is made anew at the start.")
	}
	if s.VectorService != nil {
		p.v.Detail += " and by meaning"
		p.fact("By meaning", "with %s", s.EmbedProvider)
		if s.VectorIndexer != nil {
			st := s.VectorIndexer.Status()
			p.fact("Files", "%d indexed by meaning", st.TrackedFiles)
			if st.Unavailable != "" {
				if p.v.State == hoststat.OK {
					p.v.State, p.v.Detail = hoststat.Warn, "by words only: the embedding server does not answer"
				}
				p.problem(hoststat.Warn, "The embedding server does not answer: "+st.Unavailable,
					"It is asked again every 30 seconds and search by meaning resumes by itself. Is it running, with the model loaded?")
			}
		}
	} else if cfg.Vector.Enabled {
		if p.v.State == hoststat.OK {
			p.v.State, p.v.Detail = hoststat.Warn, "by words only: no embedding model"
		}
		p.problem(hoststat.Warn, "Search by meaning is on in the config but found no embedding model at the start.",
			"Is the provider under vector running, with the model loaded? Then restart the gateway.")
	}
	if s.FTSWatcher == nil && s.WorkspaceDir != "" {
		p.fact("Changes", "found every 30 minutes only: the file watcher did not start")
	}
	if r := s.reindexed.Load(); r != nil {
		p.fact("Last pass", "%s", r.at.Local().Format("Jan 2 15:04"))
		if r.err != nil {
			if p.v.State == hoststat.OK {
				p.v.State, p.v.Detail = hoststat.Warn, "the last pass over the index failed"
			}
			p.problem(hoststat.Warn, "The last pass over the index failed: "+r.err.Error(), "")
		}
	}
	last := s.reindexed.Load()
	p.fix(last != nil && last.err != nil, "reindex", "Bring the index up to date", "", func(ctx context.Context) (string, error) {
		start := time.Now()
		if err := s.Reindex(ctx); err != nil {
			return "", err
		}
		return "Done in " + time.Since(start).Round(100*time.Millisecond).String() + ".", nil
	})
	p.fixes[len(p.fixes)-1].limit = 10 * time.Minute
	return one(p)
}

// housekeepingStale is how old the report may be before a look has it
// measured again: that counts every row of every table.
const housekeepingStale = 6 * time.Hour

func (g *Gateway) housekeepingParts(now time.Time) []*servicePart {
	svc := g.housekeepingSvc
	if svc == nil {
		return nil
	}
	svc.mu.Lock()
	rep, at, building := svc.cached, svc.cachedAt, svc.building != nil
	svc.mu.Unlock()
	measure := func(ctx context.Context) *housekeeping.Report {
		svc.invalidate()
		return svc.report(ctx, true)
	}
	if now.Sub(at) > housekeepingStale && !building {
		go func() {
			ctx, cancel := context.WithTimeout(g.lifecycleCtx(), time.Minute)
			defer cancel()
			svc.report(ctx, false)
		}()
	}
	if rep == nil {
		return one(newService("housekeeping", hoststat.OK, "being measured"))
	}
	p := newService("housekeeping", hoststat.OK, "nothing to do")
	p.fact("Measured", "%s", at.Local().Format("Jan 2 15:04"))
	if rep.Inventory != nil {
		for _, d := range rep.Inventory.Databases {
			if d.Present && d.Member == "" {
				t := hoststat.Bytes(uint64(max(d.Bytes, 0))) + ", " + hoststat.Bytes(uint64(max(d.WALBytes, 0))) + " not merged yet"
				if d.Reclaimable > 1<<20 {
					t += ", " + hoststat.Bytes(uint64(d.Reclaimable)) + " free inside"
				}
				p.fact(d.Name, "%s", t)
			}
		}
	}
	big := false // tidying merges what the databases have not merged
	for _, w := range rep.Warnings {
		big = big || w.Code == "wal_large"
		state := hoststat.Warn
		if w.Severity == housekeeping.SevCrit {
			state = hoststat.Crit
		}
		if p.v.State != hoststat.Crit {
			p.v.State = state
		}
		p.problem(state, w.Subject+": "+w.Detail, housekeepingAdvice(w.Code))
	}
	if n := len(rep.Warnings); n == 1 {
		p.v.Detail = p.v.Problems[0].Text
	} else if n > 1 {
		p.v.Detail = fmt.Sprintf("%d warnings: %s", n, p.v.Problems[0].Text)
	}
	p.fix(big, "tidy", "Tidy the databases now", "", func(ctx context.Context) (string, error) {
		r, err := svc.runner.Run(ctx, housekeeping.Request{Trigger: housekeeping.TriggerScheduler, Host: housekeeping.HostGateway,
			Tasks: []string{"db_optimize", "fts_optimize"}, LeaseWait: 10 * time.Second})
		if err != nil {
			return "", err
		}
		measure(ctx)
		var said []string
		for _, t := range r.Runs {
			said = append(said, t.Spec.Name+": "+t.Run.Summary)
		}
		text := strings.Join(said, "; ")
		if r.Failed() > 0 {
			return "", errors.New(text)
		}
		return orText(text, orText(r.Stopped, "Nothing was run.")), nil
	})
	p.fix(false, "measure", "Measure again", "", func(ctx context.Context) (string, error) {
		r := measure(ctx)
		if len(r.Warnings) == 0 {
			return "Nothing to do.", nil
		}
		return fmt.Sprintf("%d warnings.", len(r.Warnings)), nil
	})
	for i := range p.fixes {
		p.fixes[i].limit = 10 * time.Minute
	}
	return one(p)
}

func housekeepingAdvice(code string) string {
	switch code {
	case "wal_large":
		return "Tidying merges it. When it grows again at once, a program holds the database open: `conduit maintenance report` names the file."
	case "free_pages":
		return "`conduit maintenance run-task database_maintenance` gives it back to the disk; it needs as much free space as the database has."
	case "maintenance_not_running", "scheduler_stale":
		return "The nightly run is a systemd timer (deploy/conduit-maintenance.timer): `systemctl list-timers` shows whether it is on. `conduit maintenance run` does it once."
	case "backup_old", "backup_missing", "backup_not_running":
		return "`conduit maintenance run-task backup_create` makes one now; maintenance.backups in the config sets where and how often."
	case "backup_unverified", "backup_failed", "backup_mode", "backup_clock", "backup_max_total", "backup_archives_unreadable":
		return "`conduit maintenance report` has the archives; docs/housekeeping.md says what to do with each kind."
	case "disk_free":
		return "`conduit maintenance report` shows what takes the space."
	case "task_failed", "task_warning":
		return "`conduit maintenance run-task` with the task's name runs it again and prints what is wrong."
	case "media_large":
		return "`conduit maintenance report` has the figures; maintenance.retention in the config sets how long old things are kept."
	case "audit_retention_short":
		return "The oldest lines of this log are gone sooner than 90 days. Copy it away if you need it longer."
	}
	return "`conduit maintenance report` says more."
}

func (g *Gateway) hostParts(time.Time) []*servicePart {
	disk := ""
	for _, d := range g.topDatabases() {
		disk = d.Path
	}
	host := hoststat.Read(disk)
	var out []*servicePart
	for _, c := range hoststat.Checks(host) {
		if c.State == hoststat.OK {
			continue // the meters above show it
		}
		p := newService(c.Name, c.State, c.Detail)
		do := map[string]string{
			"load":   "View 2 sorted by CPU shows what the gateway started. Other programs are not listed there.",
			"memory": "View 2 sorted by memory shows the gateway's own processes; view 3 what a model server on this machine holds.",
			"disk":   "`conduit maintenance report` shows what the gateway keeps, `conduit install inventory` what lies about unused.",
		}[c.Name]
		p.problem(c.State, c.Name+": "+c.Detail, do)
		out = append(out, p)
	}
	return out
}
