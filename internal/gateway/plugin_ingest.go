package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"conduit/internal/approval"
	"conduit/internal/auth"
	"conduit/internal/middleware"
	"conduit/internal/monitoring"
	"conduit/internal/plugins"
	"conduit/internal/policy"
	"conduit/internal/principal"
	"conduit/internal/ratelimit"
)

// Plugin ingest (docs/plugins.md, "Ingest"): POST /api/plugins/<name>/ingest
// hands the request body to one tool of the plugin, the one its entry names
// in `ingest`, with no agent turn. It is how one of the owner's devices
// uploads data a plugin keeps (a phone's health figures, say).
//
// The body is the tool's arguments, a JSON object. The call is made once,
// with origin "device", principal owner and the token's client name. Only
// owner tokens may post: a member or automation token is refused. The tool
// policy table judges the call as class plugin.<name>.<tool> from a
// non-interactive origin, so `ask` refuses like `deny`. Each token has its
// own bucket (30 at once, then one a second).
//
// The answer is the plugin's `data` with 200, or {"error", "code"} with:
//
//	400 invalid_request  not a JSON object
//	403 not_allowed      not an owner token, or the policy refuses
//	404 not_found        no such plugin, or it has no ingest tool
//	413 too_large        the body is over the entry's max_bytes
//	429 rate_limited     the token's bucket is empty (Retry-After)
//	422 plugin_failed    the plugin refused the body (ok false); its reason
//	                     is the error, and sending the same body again
//	                     will not help
//	502 plugin_failed    the plugin did not answer properly (this includes
//	                     an answer whose data is over 1 MiB: nothing of it
//	                     is returned, and the plugin has already run)
//	504 plugin_timeout   the plugin ran longer than the entry's
//	                     timeout_seconds and was stopped
//	503 draining         the gateway is shutting down
//
// POST /api/plugins/<name>/call/<tool> is the same endpoint for the tools
// an entry lists in `device_tools`, with the same bound, answers and
// records, and a bucket of its own (60 at once, then 10 a second). It is for work a device drives in several steps (merging
// the phone's own store into this one). What differs: the path names the
// tool, one that is not listed is 404 not_found, and a read tool has no
// action class, so the policy is not asked for it, as for a query.
//
// What a body holds is the plugin's business and none of the gateway's:
// the log line and the policy record carry the plugin, the tool, the
// client name, the size and the outcome, never a value from the body or
// from the plugin's answer.

const (
	// pluginIngestOrigin is the policy origin of an ingest call.
	pluginIngestOrigin = plugins.OriginDevice
	// pluginIngestTool names ingest calls in the policy log.
	pluginIngestTool = "plugin_ingest"

	pluginIngestBurst     = 30
	pluginIngestPerSecond = 1.0
	pluginIngestMaxTokens = 256

	// Device tools have a bucket of their own: one job is dozens of short
	// calls, one after the other, and at an upload's pace most of its time
	// would be waiting.
	pluginCallBurst     = 60
	pluginCallPerSecond = 10.0
)

// Ingest refusal codes.
const (
	ingestCodeInvalid       = "invalid_request"
	ingestCodeNotAllowed    = "not_allowed"
	ingestCodeNotFound      = "not_found"
	ingestCodeTooLarge      = "too_large"
	ingestCodeRateLimited   = "rate_limited"
	ingestCodePluginFailed  = "plugin_failed"
	ingestCodePluginTimeout = "plugin_timeout"
	ingestCodeDraining      = "draining"
)

// pluginIngestState is the endpoint's per-token rate limiter.
type pluginIngestState struct {
	once    sync.Once
	buckets *ratelimit.TokenBuckets
}

func (s *pluginIngestState) limiter() *ratelimit.TokenBuckets {
	s.once.Do(func() {
		s.buckets = ratelimit.NewTokenBuckets(pluginIngestBurst, pluginIngestPerSecond, pluginIngestMaxTokens)
	})
	return s.buckets
}

// pluginCallState is the same for device tools.
type pluginCallState struct {
	once    sync.Once
	buckets *ratelimit.TokenBuckets
}

func (s *pluginCallState) limiter() *ratelimit.TokenBuckets {
	s.once.Do(func() {
		s.buckets = ratelimit.NewTokenBuckets(pluginCallBurst, pluginCallPerSecond, pluginIngestMaxTokens)
	})
	return s.buckets
}

// pluginCallPath takes the plugin and the tool out of
// /api/plugins/<name>/call/<tool>.
func pluginCallPath(path string) (name, tool string, ok bool) {
	rest, ok := strings.CutPrefix(path, "/api/plugins/")
	if !ok {
		return "", "", false
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 3 || parts[0] == "" || parts[1] != "call" || parts[2] == "" {
		return "", "", false
	}
	return parts[0], parts[2], true
}

// pluginPostName takes the plugin name out of /api/plugins/<name><verb>,
// where verb is "/ingest" or "/query".
func pluginPostName(path, verb string) (string, bool) {
	rest, ok := strings.CutPrefix(path, "/api/plugins/")
	if !ok {
		return "", false
	}
	name, ok := strings.CutSuffix(rest, verb)
	if !ok || name == "" || strings.Contains(name, "/") {
		return "", false
	}
	return name, true
}

// readPluginArgs reads a posted body of at most limit bytes as a tool's
// arguments, a JSON object. code is "" when args holds them; otherwise it
// is ingestCodeTooLarge, or ingestCodeInvalid with msg saying why. size is
// the body's size as far as it was read.
func readPluginArgs(r *http.Request, limit int) (args map[string]any, size int, code, msg string) {
	if r.ContentLength > int64(limit) {
		return nil, int(r.ContentLength), ingestCodeTooLarge, ""
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, int64(limit)+1))
	size = len(body)
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) || size > limit {
		return nil, size, ingestCodeTooLarge, ""
	}
	if err != nil {
		return nil, size, ingestCodeInvalid, "the body could not be read"
	}
	if err := json.Unmarshal(body, &args); err != nil || args == nil {
		return nil, size, ingestCodeInvalid, "the body must be a JSON object"
	}
	return args, size, "", ""
}

// handlePluginIngest serves POST /api/plugins/<name>/ingest.
func (g *Gateway) handlePluginIngest(w http.ResponseWriter, r *http.Request) {
	name, ok := pluginPostName(r.URL.Path, "/ingest")
	if !ok {
		http.NotFound(w, r)
		return
	}
	g.servePluginUpload(w, r, name, "the plugin takes no ingest", true, g.pluginIngest.limiter(), (*plugins.Plugin).IngestTool)
}

// handlePluginCall serves POST /api/plugins/<name>/call/<tool>.
func (g *Gateway) handlePluginCall(w http.ResponseWriter, r *http.Request) {
	name, tool, ok := pluginCallPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	g.servePluginUpload(w, r, name, "the plugin's entry does not list this tool in device_tools", false, g.pluginCall.limiter(),
		func(p *plugins.Plugin) (plugins.Tool, bool) { return p.DeviceTool(tool) })
}

// servePluginUpload hands the body to the tool that pick chooses, for the
// ingest and the call endpoint. noTool says why there is none; judgeReads
// has the policy judge a read tool as well, bucket is the endpoint's.
func (g *Gateway) servePluginUpload(w http.ResponseWriter, r *http.Request, name, noTool string, judgeReads bool, bucket *ratelimit.TokenBuckets, pick func(*plugins.Plugin) (plugins.Tool, bool)) {
	start := time.Now()
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	client, tool, size := "", "", 0
	refuse := func(status, outcome int, code, msg string) {
		monitoring.Perf().PluginIngest.At(outcome).Inc()
		g.logger.Warn("plugin ingest refused", "component", "plugins", "plugin", name, "tool", tool,
			"client", client, "code", code, "bytes", size, "duration_ms", time.Since(start).Milliseconds())
		writeJSON(w, status, map[string]string{"error": msg, "code": code})
	}

	// Owner tokens only. A request with no token at all (a path the auth
	// middleware was told to skip) is refused too: there is no device to
	// name and no bucket to charge.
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
		refuse(http.StatusServiceUnavailable, monitoring.IngestDraining, ingestCodeDraining, "the gateway is shutting down; send it again later")
		return
	}
	p := plugins.Find(g.pluginList(), name)
	if p == nil || p.Entry.Disabled || !p.Loaded() {
		refuse(http.StatusNotFound, monitoring.IngestInvalid, ingestCodeNotFound, "no such plugin is loaded")
		return
	}
	t, ok := pick(p)
	if !ok {
		refuse(http.StatusNotFound, monitoring.IngestInvalid, ingestCodeNotFound, noTool)
		return
	}
	tool = t.Name
	if !bucket.Allow(info.TokenID) {
		w.Header().Set("Retry-After", "1")
		refuse(http.StatusTooManyRequests, monitoring.IngestRateLimited, ingestCodeRateLimited, "too many uploads; wait a second and send it again")
		return
	}

	limit := p.Entry.Ingest.Limit()
	args, size, code, msg := readPluginArgs(r, limit)
	switch code {
	case ingestCodeTooLarge:
		refuse(http.StatusRequestEntityTooLarge, monitoring.IngestTooLarge, ingestCodeTooLarge,
			"the body is larger than "+strconv.Itoa(limit)+" bytes; send smaller batches")
		return
	case ingestCodeInvalid:
		refuse(http.StatusBadRequest, monitoring.IngestInvalid, ingestCodeInvalid, msg)
		return
	}

	// The upload outlives the connection that brought it: a phone that
	// goes to sleep mid-request has still delivered its batch.
	base := principal.With(approval.WithNonInteractive(context.WithoutCancel(r.Context()), pluginIngestOrigin), principal.Owner)
	if eng := g.actionMQTT.audit; eng != nil && (judgeReads || t.Effect != "read") {
		actions := []policy.Action{{Class: plugins.ClassPrefix + "." + p.Name() + "." + t.Name, Target: p.Name()}}
		res := eng.Evaluate(base, actions)
		eng.Observe(base, pluginIngestTool, "plugin "+p.Name()+" "+t.Name+" bytes="+strconv.Itoa(size)+" client="+strconv.Quote(client), actions)
		if len(res) > 0 && res[0].Decision != policy.Allow {
			refuse(http.StatusForbidden, monitoring.IngestNotAllowed, ingestCodeNotAllowed,
				"the tool policy does not allow "+plugins.ToolName(p.Name(), t.Name)+" from a device")
			return
		}
	}

	ctx, cancel := context.WithTimeout(base, time.Duration(p.Entry.Timeout())*time.Second+5*time.Second)
	defer cancel()
	// CallIngest: the answer's data may be a whole megabyte
	// (plugins.MaxIngestDataBytes); a larger one is a protocol failure.
	res, err := p.CallIngest(ctx, t.Name, args, plugins.CallContext{Origin: plugins.OriginDevice, Principal: principal.Owner.String(), Client: client})
	if plugins.TimedOut(err) {
		refuse(http.StatusGatewayTimeout, monitoring.IngestPluginFailed, ingestCodePluginTimeout,
			"the plugin was stopped after "+strconv.Itoa(p.Entry.Timeout())+" seconds, the timeout_seconds of its entry")
		return
	}
	if err != nil {
		// The reason (a stderr tail) stays in the plugin's own hands: it
		// may quote the body.
		refuse(http.StatusBadGateway, monitoring.IngestPluginFailed, ingestCodePluginFailed, "the plugin did not answer properly")
		return
	}
	if !res.OK {
		// The plugin's reason goes back to the device that sent the body,
		// and nowhere else.
		refuse(http.StatusUnprocessableEntity, monitoring.IngestPluginFailed, ingestCodePluginFailed, res.Error)
		return
	}
	monitoring.Perf().PluginIngest.At(monitoring.IngestOK).Inc()
	monitoring.Perf().PluginIngestBytes.Add(int64(size))
	g.logger.Info("plugin ingest", "component", "plugins", "plugin", p.Name(), "tool", t.Name, "client", client,
		"bytes", size, "changed", len(res.Changed), "duration_ms", time.Since(start).Milliseconds())
	out := []byte(res.Data)
	if len(out) == 0 {
		out = []byte("{}")
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(out)
}
