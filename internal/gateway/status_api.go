package gateway

import (
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"conduit/internal/datadir"
	"conduit/internal/hoststat"
	"conduit/internal/monitoring"
	"conduit/internal/version"
)

// StatusResponse is what GET /api/status returns: the build, the host and
// the gateway's own activity in one small document, with health checks
// already judged, so a client can show it without knowing the thresholds.
// /metrics and /prometheus stay the detailed, machine-oriented views.
type StatusResponse struct {
	// Status is "healthy", "degraded" (a check is warn or crit, or the
	// gateway's own metrics say so) or "draining" (shutting down).
	Status string    `json:"status"`
	Time   time.Time `json:"time"`

	Build version.BuildInfo `json:"build"`
	// Tools are the optional tools compiled into this binary (build tags
	// without the with_ prefix), sorted as the build recorded them.
	Tools []string `json:"tools,omitempty"`

	// UptimeSeconds is the gateway process's, not the host's.
	UptimeSeconds int64 `json:"uptime_seconds"`

	Host    hoststat.Stats   `json:"host"`
	Checks  []hoststat.Check `json:"checks"`
	Process StatusProcess    `json:"process"`

	Sessions StatusSessions `json:"sessions"`
	Requests StatusRequests `json:"requests"`
	// Tokens is AI token use over the last hour and day.
	Tokens monitoring.TokenUsageSnapshot `json:"tokens"`
}

// StatusProcess is the gateway process itself.
type StatusProcess struct {
	MemoryBytes int64 `json:"memory_bytes"`
	Goroutines  int   `json:"goroutines"`
}

// StatusSessions counts sessions by what they are doing.
type StatusSessions struct {
	Active     int `json:"active"`
	Processing int `json:"processing"`
	Total      int `json:"total"`
}

// StatusRequests counts turns since the gateway started.
type StatusRequests struct {
	Completed  int64 `json:"completed"`
	Failed     int64 `json:"failed"`
	QueueDepth int   `json:"queue_depth"`
}

// buildTools lists the optional tools this binary was built with, from the
// -tags the Go toolchain recorded.
func buildTools() []string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return nil
	}
	var out []string
	for _, setting := range info.Settings {
		if setting.Key != "-tags" {
			continue
		}
		for _, tag := range strings.FieldsFunc(setting.Value, func(r rune) bool { return r == ',' || r == ' ' }) {
			if name := strings.TrimPrefix(tag, "with_"); name != tag && name != "" {
				out = append(out, name)
			}
		}
	}
	return out
}

// handleStatus serves GET /api/status (owner tokens): it names the host and
// its kernel, which is nobody else's business.
func (g *Gateway) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}

	diskPath := ""
	if g.config != nil {
		if dd, err := datadir.New(g.config.DataDir); err == nil {
			diskPath = dd.Root()
		}
	}
	host := hoststat.Read(diskPath)
	checks := hoststat.Checks(host)
	if home, ok := g.homeCheck(time.Now()); ok {
		checks = append(checks, home)
	}
	if items, ok := g.itemActionsCheck(time.Now()); ok {
		checks = append(checks, items)
	}
	if pl, ok := g.pluginsCheck(); ok {
		checks = append(checks, pl)
	}
	if pc, ok := g.pushCheck(); ok {
		checks = append(checks, pc)
	}
	if cc, ok := g.camerasCheck(); ok {
		checks = append(checks, cc)
	}

	if mq, ok := g.modelQueueCheck(); ok {
		checks = append(checks, mq)
	}

	resp := StatusResponse{
		Status: "healthy",
		Time:   time.Now(),
		Build:  version.GetBuildInfo(),
		Tools:  buildTools(),
		Host:   host,
	}

	if g.monitoring != nil {
		if metrics := g.monitoring.GatewayMetrics; metrics != nil {
			metrics.UpdateSystemMetrics()
			snap := metrics.Snapshot()
			resp.UptimeSeconds = snap.UptimeSeconds
			resp.Process = StatusProcess{MemoryBytes: snap.MemoryUsageBytes, Goroutines: snap.GoroutineCount}
			resp.Sessions = StatusSessions{
				Active: snap.ActiveSessions, Processing: snap.ProcessingSessions, Total: snap.TotalSessions,
			}
			resp.Requests = StatusRequests{
				Completed: snap.CompletedRequests, Failed: snap.FailedRequests, QueueDepth: snap.QueueDepth,
			}
			if !metrics.IsHealthy() {
				resp.Status = "degraded"
			}
		}
		if g.monitoring.TokenWindow != nil {
			resp.Tokens = g.monitoring.TokenWindow.Snapshot()
			// AI calls failing in the last hour is the one gateway-side
			// signal worth a check of its own.
			if errors := resp.Tokens.Hour.Errors; errors > 0 {
				state := hoststat.Warn
				if requests := resp.Tokens.Hour.Requests; errors >= 5 && errors*2 >= requests+errors {
					state = hoststat.Crit
				}
				checks = append(checks, hoststat.Check{
					Name: "ai", State: state,
					Detail: pluralCalls(errors) + " failed in the last hour",
				})
			}
		}
	}

	if hoststat.Worst(checks) != hoststat.OK {
		resp.Status = "degraded"
	}
	if g.shutdownMgr != nil && g.shutdownMgr.IsDraining() {
		resp.Status = "draining"
	}
	if checks == nil {
		checks = []hoststat.Check{}
	}
	resp.Checks = checks

	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, resp)
}

func pluralCalls(n int64) string {
	if n == 1 {
		return "1 AI call"
	}
	return strconv.FormatInt(n, 10) + " AI calls"
}
