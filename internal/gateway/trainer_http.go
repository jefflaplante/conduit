package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"conduit/internal/ai"
	"conduit/internal/config"
	"conduit/internal/datadir"
	"conduit/internal/plugins"
	"conduit/internal/principal"
	"conduit/internal/ratelimit"
	"conduit/internal/sandbox"
	"conduit/internal/trainer"
)

// The trainer's side of the app (docs/trainer.md): /api/trainer. The owner
// trains other people, and keeps them on the server, apart from everything
// of the owner's. The clients are in the reps plugin, in stores of their
// own; the conversations about them are in internal/trainer. Owner tokens
// only.
//
//	GET    /api/trainer                                what there is here
//	POST   /api/trainer/sync                           reps' trainer_sync
//	POST   /api/trainer/wipe                           everything of the trainer's goes
//	GET    /api/trainer/clients/<id>/talks             the conversations about a client
//	POST   /api/trainer/clients/<id>/talks             begin one
//	GET    /api/trainer/clients/<id>/talks/<talk>      one; ?since=<rev>&wait=<s> waits for a change
//	POST   /api/trainer/clients/<id>/talks/<talk>      send a message, or go on ("")
//	POST   /api/trainer/clients/<id>/talks/<talk>/stop
//	POST   /api/trainer/clients/<id>/talks/<talk>/cards/<card>
//	DELETE /api/trainer/clients/<id>/talks/<talk>
//
// Nothing here starts a turn of the agent's, writes a session or adds to
// the agent's prompt or tools. A gateway whose owner has no clients makes
// no file and answers as before. Logs carry ids' presence and outcomes,
// never a name or a text.

const (
	trainerPath     = "/api/trainer"
	trainerPlugin   = "reps"
	trainerSyncTool = "trainer_sync"
	trainerWipeTool = "trainer_wipe"
	// trainerMaxWait is the longest a request waits for a change, well
	// under the server's write timeout.
	trainerMaxWait = 25 * time.Second
	trainerMaxBody = 128 << 10
)

type trainerState struct {
	once    sync.Once
	service *trainer.Service
	buckets *ratelimit.TokenBuckets
}

// trainerService opens the conversations, nil when there is no data
// directory. It makes nothing on disk.
func (g *Gateway) trainerService() *trainer.Service {
	g.trainer.once.Do(func() {
		g.trainer.buckets = ratelimit.NewTokenBuckets(pluginCallBurst, pluginCallPerSecond, pluginIngestMaxTokens)
		dd, err := datadir.New(g.config.DataDir)
		if err != nil {
			return
		}
		g.trainer.service = trainer.New(dd.Root(), trainerReps{g}, g.trainerGenerate, g.lifecycleCtx, slog.Default())
	})
	return g.trainer.service
}

// denyTrainerTree keeps the conversations about clients out of the agent's
// file tools and, best effort, its Bash, as members' files are. It only
// records the path.
func denyTrainerTree(cfg *config.Config) {
	if dd, err := datadir.New(cfg.DataDir); err == nil {
		sandbox.DenyTree(trainer.Dir(dd.Root()))
	}
}

// trainerReps is reps as a conversation about a client calls it.
type trainerReps struct{ g *Gateway }

func (r trainerReps) Call(ctx context.Context, tool string, args map[string]any) (*trainer.Answer, error) {
	p, why := r.g.trainerPluginReady()
	if p == nil {
		return nil, &trainer.Refusal{Reason: why}
	}
	ctx, cancel := context.WithTimeout(principal.With(ctx, principal.Owner), time.Duration(p.Entry.Timeout())*time.Second+5*time.Second)
	defer cancel()
	res, err := r.g.callFromDevice(ctx, principal.Owner, p, tool, args, "trainer", (*plugins.Plugin).CallIngest)
	if err != nil {
		return nil, err
	}
	if !res.OK {
		return nil, &trainer.Refusal{Reason: res.Error}
	}
	return &trainer.Answer{Content: res.Content, Data: res.Data}, nil
}

// trainerPluginReady is the reps plugin when it can keep clients, else why
// not. Its directory must be a private one: only that is closed to the
// agent's own file tools.
func (g *Gateway) trainerPluginReady() (*plugins.Plugin, string) {
	p := g.devicePlugin(principal.Owner, trainerPlugin)
	if p == nil {
		return nil, "the reps plugin is not loaded"
	}
	if _, ok := p.EnabledTool(trainerSyncTool); !ok {
		return nil, "the reps plugin on the server is too old to keep clients"
	}
	if !p.Entry.PrivateData {
		return nil, "the reps plugin has no private_data in its entry, so clients would not be closed to the agent"
	}
	return p, ""
}

// trainerRoute is the provider and model of conversations about clients:
// the default ones, unless that provider brings tools of its own; then the
// first in the config that does not. ok is false when there is none.
func (g *Gateway) trainerRoute() (provider, model string, ok bool) {
	if g.ai == nil {
		return "", "", false
	}
	if name := g.ai.DefaultProviderName(); g.ai.OnlyGivenTools(name) {
		provider, model = g.ai.EffectiveRoute(name, g.ai.DefaultModel())
		if g.ai.OnlyGivenTools(provider) && g.ai.CheckRoutable(provider, model) == nil {
			return provider, model, true
		}
	}
	for _, p := range g.config.AI.Providers {
		if !g.ai.OnlyGivenTools(p.Name) {
			continue
		}
		if name, model := g.ai.EffectiveRoute(p.Name, p.Model); name == p.Name && model != "" && g.ai.CheckRoutable(name, model) == nil {
			return name, model, true
		}
	}
	return "", "", false
}

// trainerGenerate makes one model call for a conversation about a client:
// metered like every call, and with no history, prompt or tool but those
// it is given.
func (g *Gateway) trainerGenerate(ctx context.Context, messages []ai.ChatMessage, tools []ai.Tool) (*ai.GenerateResponse, error) {
	provider, model, ok := g.trainerRoute()
	if !ok {
		return nil, errors.New("no provider for conversations about clients")
	}
	return g.ai.GenerateSideCall(ai.WithSideCallLabel(principal.With(ctx, principal.Owner), "trainer"), provider,
		&ai.GenerateRequest{Messages: messages, Model: model, Tools: tools})
}

// handleTrainer serves everything under /api/trainer.
func (g *Gateway) handleTrainer(w http.ResponseWriter, r *http.Request) {
	refuse := func(status int, code, msg string) {
		writeJSON(w, status, map[string]string{"error": msg, "code": code})
	}
	info, who, msg := g.pluginCaller(r)
	if msg == "" && !who.IsOwner() {
		msg = "only the owner keeps clients here"
	}
	if msg != "" {
		refuse(http.StatusForbidden, ingestCodeNotAllowed, msg)
		return
	}
	s := g.trainerService()
	p, why := g.trainerPluginReady()
	if s == nil {
		p, why = nil, "the gateway has no data directory"
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, trainerPath), "/")
	if rest == "" && r.Method == http.MethodGet {
		out := map[string]any{"available": p != nil}
		if p == nil {
			out["why"] = why
		} else {
			out["backed_up"] = p.Entry.Backup
			provider, model, ok := g.trainerRoute()
			out["talks"] = ok
			if ok {
				out["provider"], out["model"] = provider, model
			}
		}
		writeJSON(w, http.StatusOK, out)
		return
	}
	if p == nil {
		refuse(http.StatusNotFound, ingestCodeNotFound, why)
		return
	}
	if g.draining() {
		refuse(http.StatusServiceUnavailable, ingestCodeDraining, "the gateway is shutting down; send it again later")
		return
	}
	switch rest {
	case "sync":
		g.trainerSync(w, r, s)
		return
	case "wipe":
		g.trainerPass(w, r, trainerWipeTool, func() {
			if err := s.ForgetAll(); err != nil {
				g.logger.Error("trainer: conversations could not be removed", "component", "trainer", "error", err)
			}
		})
		return
	}
	parts := strings.Split(rest, "/")
	if len(parts) < 3 || parts[0] != "clients" || parts[2] != "talks" {
		refuse(http.StatusNotFound, ingestCodeNotFound, "there is nothing here")
		return
	}
	if r.Method != http.MethodGet && !g.trainer.buckets.Allow(info.TokenID) {
		w.Header().Set("Retry-After", "1")
		refuse(http.StatusTooManyRequests, ingestCodeRateLimited, "too many requests; wait a second and send it again")
		return
	}
	out, err := g.trainerTalk(w, r, s, parts[1], parts[3:])
	var no *trainer.Refusal
	switch {
	case err == nil:
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, out)
	case errors.Is(err, errTrainerMethod):
		refuse(http.StatusMethodNotAllowed, ingestCodeInvalid, err.Error())
	case errors.Is(err, errTrainerBody), errors.Is(err, trainer.ErrTooLong):
		refuse(http.StatusBadRequest, ingestCodeInvalid, err.Error())
	case errors.Is(err, trainer.ErrNotFound):
		refuse(http.StatusNotFound, ingestCodeNotFound, err.Error())
	case errors.Is(err, trainer.ErrBusy):
		refuse(http.StatusConflict, "busy", err.Error())
	case errors.Is(err, trainer.ErrFull):
		refuse(http.StatusTooManyRequests, ingestCodeRateLimited, err.Error())
	case errors.As(err, &no):
		refuse(http.StatusUnprocessableEntity, ingestCodePluginFailed, no.Reason)
	default:
		g.logger.Warn("trainer: a request failed", "component", "trainer", "error", err)
		refuse(http.StatusBadGateway, ingestCodePluginFailed, "that did not work")
	}
}

var (
	errTrainerMethod = errors.New("method not allowed")
	errTrainerBody   = errors.New("the body must be a JSON object")
)

// trainerTalk serves what is under a client's talks; path is the rest.
func (g *Gateway) trainerTalk(w http.ResponseWriter, r *http.Request, s *trainer.Service, client string, path []string) (any, error) {
	read := func(into any) error {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, trainerMaxBody))
		if err != nil || json.Unmarshal(raw, into) != nil {
			return errTrainerBody
		}
		return nil
	}
	ok := map[string]bool{"ok": true}
	send := func(id string) (any, error) {
		if _, _, routed := g.trainerRoute(); !routed {
			return nil, &trainer.Refusal{Reason: "no AI provider on the server can hold a conversation about a client"}
		}
		var m trainer.Message
		if err := read(&m); err != nil {
			return nil, err
		}
		return s.Send(r.Context(), client, id, m)
	}
	switch {
	case len(path) == 0 && r.Method == http.MethodGet:
		talks, err := s.List(client)
		return map[string]any{"talks": talks}, err
	case len(path) == 0 && r.Method == http.MethodPost:
		return send("")
	case len(path) == 1 && r.Method == http.MethodGet:
		since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		seconds, _ := strconv.Atoi(r.URL.Query().Get("wait"))
		ctx, cancel := context.WithTimeout(r.Context(), min(time.Duration(max(seconds, 0))*time.Second, trainerMaxWait))
		defer cancel()
		return s.Get(ctx, client, path[0], since)
	case len(path) == 1 && r.Method == http.MethodPost:
		return send(path[0])
	case len(path) == 1 && r.Method == http.MethodDelete:
		return ok, s.Delete(client, path[0])
	case len(path) == 2 && path[1] == "stop" && r.Method == http.MethodPost:
		return ok, s.Stop(client, path[0])
	case len(path) == 3 && path[1] == "cards" && r.Method == http.MethodPost:
		var d trainer.Decision
		if err := read(&d); err != nil {
			return nil, err
		}
		return s.Decide(client, path[0], path[2], d)
	case len(path) <= 1:
		return nil, errTrainerMethod
	}
	return nil, trainer.ErrNotFound
}

// trainerSync hands a sync to reps. A client who was deleted in it takes
// the conversations about them along.
func (g *Gateway) trainerSync(w http.ResponseWriter, r *http.Request, s *trainer.Service) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "the body is too large; send smaller batches", "code": ingestCodeTooLarge})
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	var sent struct {
		Registry struct {
			Records []struct {
				Kind    string `json:"kind"`
				ID      string `json:"id"`
				Deleted bool   `json:"deleted"`
			} `json:"records"`
		} `json:"registry"`
	}
	_ = json.Unmarshal(body, &sent) // what is not one is refused below
	forget := func() {
		for _, rec := range sent.Registry.Records {
			if rec.Kind != "client" || !rec.Deleted {
				continue
			}
			if err := s.Forget(rec.ID); err != nil {
				g.logger.Error("trainer: a client's conversations could not be removed", "component", "trainer", "error", err)
			}
		}
	}
	// Before, so that they are gone when the device is told; and after,
	// for one that was begun in between.
	forget()
	g.trainerPass(w, r, trainerSyncTool, forget)
}

// trainerPass hands the body to a tool of reps as the call endpoint does,
// with its checks, limits and records, and runs done when reps took it.
// The entry need not list these tools: this endpoint is what they are for.
func (g *Gateway) trainerPass(w http.ResponseWriter, r *http.Request, tool string, done func()) {
	said := &statusKeeper{ResponseWriter: w}
	g.servePluginUpload(said, r, trainerPlugin, "the reps plugin on the server is too old to keep clients", false, g.trainer.buckets,
		func(p *plugins.Plugin) (plugins.Tool, bool) { return p.EnabledTool(tool) })
	if said.status == http.StatusOK {
		done()
	}
}

// statusKeeper remembers the status that was answered.
type statusKeeper struct {
	http.ResponseWriter
	status int
}

func (s *statusKeeper) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}
