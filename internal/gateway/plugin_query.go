package gateway

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"conduit/internal/auth"
	"conduit/internal/middleware"
	"conduit/internal/monitoring"
	"conduit/internal/plugins"
	"conduit/internal/principal"
	"conduit/internal/ratelimit"
)

// Plugin query (docs/plugins.md, "Query"): POST /api/plugins/<name>/query
// hands the request body to one read tool of the plugin, the one its entry
// names in `query`, and answers with the tool's data, with no agent turn.
// It is how one of the owner's devices asks a plugin a question while a
// person waits (a search as they type, a lookup by code).
//
// It is the ingest endpoint (plugin_ingest.go) for a read: the same gate
// (owner tokens only), the same body (the tool's arguments, a JSON
// object), the same call context (origin "device", principal owner, the
// token's client name), the same answers and refusal codes. What differs:
//
//   - The tool is a read tool: a plugin whose `query` names anything else
//     does not load (plugins.Plugin.QueryTool). A read has no action
//     class, so the tool policy table is not asked and no policy record
//     is written.
//   - Its own bucket per token, sized for typing: 10 at once, then 5 a
//     second.
//   - The call follows the request. A device that hangs up (the next
//     keystroke replaced the question) stops the plugin; nothing is
//     answered or counted for it. An upload is the opposite: it outlives
//     its connection.
//   - Read calls of one plugin run in parallel, with each other and with
//     a write call.
//
// The log line carries the plugin, the tool, the client name, the sizes
// and the outcome, never a value from the question or from the answer.

const (
	pluginQueryBurst     = 10
	pluginQueryPerSecond = 5.0
	pluginQueryMaxTokens = 256
)

// pluginQueryState is the endpoint's per-token rate limiter.
type pluginQueryState struct {
	once    sync.Once
	buckets *ratelimit.TokenBuckets
}

func (s *pluginQueryState) limiter() *ratelimit.TokenBuckets {
	s.once.Do(func() {
		s.buckets = ratelimit.NewTokenBuckets(pluginQueryBurst, pluginQueryPerSecond, pluginQueryMaxTokens)
	})
	return s.buckets
}

// handlePluginPost serves /api/plugins/: the redraw endpoint
// (plugin_redraw.go), the reload endpoint (plugin_reload.go), a plugin's
// call and query endpoints, and its ingest endpoint, which also answers
// every other path under it.
func (g *Gateway) handlePluginPost(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == pluginRedrawPath {
		g.handlePluginRedraw(w, r)
		return
	}
	if r.URL.Path == pluginReloadPath {
		g.handlePluginReload(w, r)
		return
	}
	// Before the suffix below: a tool may be named query or ingest.
	if _, _, ok := pluginCallPath(r.URL.Path); ok {
		g.handlePluginCall(w, r)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/query") {
		g.handlePluginQuery(w, r)
		return
	}
	g.handlePluginIngest(w, r)
}

// handlePluginQuery serves POST /api/plugins/<name>/query.
func (g *Gateway) handlePluginQuery(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	name, ok := pluginPostName(r.URL.Path, "/query")
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	client, tool, size := "", "", 0
	refuse := func(status, outcome int, code, msg string) {
		monitoring.Perf().PluginQuery.At(outcome).Inc()
		g.logger.Warn("plugin query refused", "component", "plugins", "plugin", name, "tool", tool,
			"client", client, "code", code, "bytes", size, "duration_ms", time.Since(start).Milliseconds())
		writeJSON(w, status, map[string]string{"error": msg, "code": code})
	}

	// Owner tokens only, and never a request with no token: as for ingest.
	info := middleware.GetAuthInfo(r.Context())
	if info == nil {
		refuse(http.StatusForbidden, monitoring.IngestNotAllowed, ingestCodeNotAllowed, "this endpoint requires an owner-role token")
		return
	}
	client = info.ClientName
	if role, _ := auth.TokenRole(info.Metadata); !auth.RolePrincipal(role).IsOwner() {
		refuse(http.StatusForbidden, monitoring.IngestNotAllowed, ingestCodeNotAllowed, "this endpoint requires an owner-role token")
		return
	}
	if g.draining() {
		refuse(http.StatusServiceUnavailable, monitoring.IngestDraining, ingestCodeDraining, "the gateway is shutting down; ask again later")
		return
	}
	p := plugins.Find(g.pluginList(), name)
	if p == nil || p.Entry.Disabled || !p.Loaded() {
		refuse(http.StatusNotFound, monitoring.IngestInvalid, ingestCodeNotFound, "no such plugin is loaded")
		return
	}
	t, ok := p.QueryTool()
	if !ok {
		refuse(http.StatusNotFound, monitoring.IngestInvalid, ingestCodeNotFound, "the plugin answers no queries")
		return
	}
	tool = t.Name
	if !g.pluginQuery.limiter().Allow(info.TokenID) {
		w.Header().Set("Retry-After", "1")
		refuse(http.StatusTooManyRequests, monitoring.IngestRateLimited, ingestCodeRateLimited, "too many queries; wait a second and ask again")
		return
	}

	limit := p.Entry.Query.Limit()
	args, size, code, msg := readPluginArgs(r, limit)
	switch code {
	case ingestCodeTooLarge:
		refuse(http.StatusRequestEntityTooLarge, monitoring.IngestTooLarge, ingestCodeTooLarge,
			"the body is larger than "+strconv.Itoa(limit)+" bytes")
		return
	case ingestCodeInvalid:
		refuse(http.StatusBadRequest, monitoring.IngestInvalid, ingestCodeInvalid, msg)
		return
	}

	// The call follows the request: when the device hangs up, the plugin
	// is stopped. The plugin's own timeout bounds it otherwise, and a read
	// waits for no other call.
	res, err := p.Call(r.Context(), t.Name, args, plugins.CallContext{Origin: plugins.OriginDevice, Principal: principal.Owner.String(), Client: client})
	if err != nil && r.Context().Err() != nil {
		g.logger.Debug("plugin query abandoned", "component", "plugins", "plugin", p.Name(), "tool", t.Name,
			"client", client, "bytes", size, "duration_ms", time.Since(start).Milliseconds())
		return
	}
	if err != nil {
		// The reason (a stderr tail) stays in the plugin's own hands: it
		// may quote the question.
		refuse(http.StatusBadGateway, monitoring.IngestPluginFailed, ingestCodePluginFailed, "the plugin did not answer properly")
		return
	}
	if !res.OK {
		// The plugin's reason goes back to the device that asked, and
		// nowhere else.
		refuse(http.StatusUnprocessableEntity, monitoring.IngestPluginFailed, ingestCodePluginFailed, res.Error)
		return
	}
	out := []byte(res.Data)
	if len(out) == 0 {
		out = []byte("{}")
	}
	monitoring.Perf().PluginQuery.At(monitoring.IngestOK).Inc()
	// Debug, not Info: a search box asks several times a second.
	g.logger.Debug("plugin query", "component", "plugins", "plugin", p.Name(), "tool", t.Name, "client", client,
		"bytes", size, "answer_bytes", len(out), "duration_ms", time.Since(start).Milliseconds())
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}
