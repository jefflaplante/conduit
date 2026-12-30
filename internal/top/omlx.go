package top

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"conduit/internal/activity"
)

// oMLX, the model server on the owner's own machine, says how far each
// request is. GET /admin/api/activity lists the models in memory and every
// request with its progress and speed; it takes the server's main key. Any
// other key gets the totals from GET /api/status and the models in memory
// from GET /v1/models/status.

// ServerConfig names one server to ask.
type ServerConfig struct {
	// Name is the provider's name. URL is its base_url; only the scheme
	// and host are used.
	Name, URL string
	// Key opens the activity feed when it is the server's main key.
	Key string
}

const (
	omlxEvery   = 2 * time.Second
	omlxTimeout = 3 * time.Second
	// omlxRetry spaces the questions to a server that is not oMLX or
	// does not answer.
	omlxRetry   = 30 * time.Second
	omlxMaxBody = 1 << 20
	omlxMaxRows = 100
	// omlxModelsEvery spaces the reads of the model list with an ordinary
	// key: it is long, holds every model on the disk and changes rarely.
	omlxModelsEvery = 10 * time.Second
)

// errNotOMLX: something else answers there.
var errNotOMLX = errors.New("not an oMLX server")

// omlxPoller asks one server while somebody watches. Ask never blocks.
type omlxPoller struct {
	cfg    ServerConfig
	root   string
	client *http.Client

	mu      sync.Mutex
	asking  bool
	next    time.Time
	last    Server
	at      time.Time // of last
	limited bool      // the key does not open the activity feed
	tryFull time.Time
	version string
	hidden  bool // not oMLX: not shown

	// The model list as an ordinary key gets it. Only fetch uses these,
	// and only one runs at a time.
	models     []ServerModel
	modelsNext time.Time
}

func newOMLXPoller(cfg ServerConfig) (*omlxPoller, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("server %s: no usable base_url", cfg.Name)
	}
	return &omlxPoller{
		cfg:  cfg,
		root: u.Scheme + "://" + u.Host,
		client: &http.Client{
			Timeout: omlxTimeout,
			// The key goes to the configured host and nowhere else.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// Ask starts a question when one is due.
func (p *omlxPoller) Ask(ctx context.Context, now time.Time) {
	p.mu.Lock()
	if p.asking || now.Before(p.next) {
		p.mu.Unlock()
		return
	}
	p.asking = true
	full := !p.limited || now.After(p.tryFull)
	p.mu.Unlock()
	go func() {
		s, limited, err := p.fetch(ctx, full)
		p.mu.Lock()
		defer p.mu.Unlock()
		p.asking = false
		p.next = time.Now().Add(omlxEvery)
		p.hidden = errors.Is(err, errNotOMLX)
		if err != nil {
			p.next = time.Now().Add(omlxRetry)
			if ctx.Err() == nil {
				p.last = Server{Name: p.cfg.Name, Kind: "oMLX", Error: err.Error()}
				p.at = time.Now()
			}
			return
		}
		if limited && full {
			p.tryFull = time.Now().Add(10 * time.Minute) // the key may be changed on the server
		}
		p.limited = limited
		p.last, p.at = s, time.Now()
	}()
}

// omlxStale is how old an answer may be and still count.
const omlxStale = 10 * time.Second

// Latest returns the last answer; false before the first, for a server
// that is not oMLX, and once a good answer is too old to mean anything.
func (p *omlxPoller) Latest(now time.Time) (Server, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.at.IsZero() || p.hidden {
		return Server{}, false
	}
	s := p.last
	s.Age = max(now.Sub(p.at).Seconds(), 0)
	if s.Error == "" && now.Sub(p.at) > omlxStale {
		return Server{}, false
	}
	s.Requests = append([]ServerRequest(nil), s.Requests...)
	return s, true
}

// get asks path and decodes the answer into out. status is 0 when there
// was no answer. The error never holds the key or the body.
func (p *omlxPoller) get(ctx context.Context, path string, out any) (status int, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.root+path, nil)
	if err != nil {
		return 0, errors.New("bad address")
	}
	req.Header.Set("Accept", "application/json")
	if p.cfg.Key != "" {
		req.Header.Set("Authorization", "Bearer "+p.cfg.Key)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, errors.New("does not answer")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, fmt.Errorf("answered HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, omlxMaxBody)).Decode(out); err != nil {
		return resp.StatusCode, errNotOMLX
	}
	return resp.StatusCode, nil
}

type omlxStatus struct {
	Version string  `json:"version"`
	Active  *int    `json:"active_requests"`
	Waiting int     `json:"waiting_requests"`
	MemUsed float64 `json:"model_memory_used"`
	MemMax  float64 `json:"model_memory_max"`
}

type omlxActivity struct {
	Active *struct {
		Models []omlxModel `json:"models"`
		Used   float64     `json:"model_memory_used"`
		Max    float64     `json:"model_memory_max"`
		Press  struct {
			Level string `json:"pressure_level"`
		} `json:"memory_pressure"`
		TotalActive  int `json:"total_active_requests"`
		TotalWaiting int `json:"total_waiting_requests"`
	} `json:"active_models"`
}

type omlxModel struct {
	ID        string  `json:"id"`
	Estimated float64 `json:"estimated_size"`
	Actual    float64 `json:"actual_size"`
	Pinned    bool    `json:"pinned"`
	Loading   bool    `json:"is_loading"`
	TTL       float64 `json:"ttl_remaining_seconds"`
	Waiting   []struct {
		ID      string  `json:"request_id"`
		Elapsed float64 `json:"elapsed_seconds"`
		Prompt  int     `json:"prompt_tokens"`
	} `json:"waiting"`
	Prefilling []struct {
		ID        string  `json:"request_id"`
		Processed int     `json:"processed"`
		Total     int     `json:"total"`
		Speed     float64 `json:"speed"`
		Elapsed   float64 `json:"elapsed"`
	} `json:"prefilling"`
	Generating []struct {
		ID        string  `json:"request_id"`
		Elapsed   float64 `json:"elapsed_seconds"`
		Generated int     `json:"generated_tokens"`
		Speed     float64 `json:"tokens_per_second"`
		Max       int     `json:"max_tokens"`
	} `json:"generating"`
}

// fetch asks the server. limited reports that the key opens only the
// totals.
func (p *omlxPoller) fetch(ctx context.Context, full bool) (s Server, limited bool, err error) {
	s = Server{Name: p.cfg.Name, Kind: "oMLX"}
	p.mu.Lock()
	s.Version = p.version
	p.mu.Unlock()

	if full {
		var a omlxActivity
		status, err := p.get(ctx, "/admin/api/activity", &a)
		switch {
		case err == nil && a.Active == nil:
			return s, false, errNotOMLX
		case err == nil:
			fillOMLX(&s, a)
			if s.Version == "" {
				s.Version = p.askVersion(ctx)
			}
			return s, false, nil
		case status != http.StatusUnauthorized && status != http.StatusForbidden && status != http.StatusNotFound:
			return s, false, err
		}
	}
	var st omlxStatus
	status, err := p.get(ctx, "/api/status", &st)
	if err != nil {
		if status == http.StatusNotFound || status == http.StatusMethodNotAllowed {
			err = errNotOMLX
		}
		return s, true, err
	}
	if st.Active == nil {
		return s, true, errNotOMLX
	}
	p.mu.Lock()
	p.version = clip(st.Version, 40)
	p.mu.Unlock()
	s.Version, s.Limited = clip(st.Version, 40), true
	s.Active, s.Waiting = max(*st.Active, 0), max(st.Waiting, 0)
	s.MemoryUsedBytes, s.MemoryMaxBytes = bytesOf(st.MemUsed), bytesOf(st.MemMax)
	s.Models = p.askModels(ctx, time.Now())
	return s, true, nil
}

// askModels lists the models in memory for a key that does not open the
// activity feed. An older server without the list, or one that fails to
// answer, leaves it empty; the totals stand without it. A model offered
// under a second name (a profile) is listed under both, since calls may
// name either.
func (p *omlxPoller) askModels(ctx context.Context, now time.Time) []ServerModel {
	if now.Before(p.modelsNext) {
		return p.models
	}
	var a struct {
		Models []struct {
			omlxModel
			Loaded bool `json:"loaded"`
		} `json:"models"`
	}
	p.models, p.modelsNext = nil, now.Add(omlxModelsEvery)
	if _, err := p.get(ctx, "/v1/models/status", &a); err != nil {
		p.modelsNext = now.Add(omlxRetry)
		return nil
	}
	for _, m := range a.Models {
		if (m.Loaded || m.Loading) && len(p.models) < omlxMaxRows {
			p.models = append(p.models, m.view())
		}
	}
	return p.models
}

// view is the model as a snapshot shows it.
func (m omlxModel) view() ServerModel {
	size := m.Actual
	if size <= 0 {
		size = m.Estimated
	}
	return ServerModel{ID: clip(m.ID, 120), SizeBytes: bytesOf(size), Loading: m.Loading, Pinned: m.Pinned, UnloadSeconds: max(m.TTL, 0)}
}

func (p *omlxPoller) askVersion(ctx context.Context) string {
	var st omlxStatus
	if _, err := p.get(ctx, "/api/status", &st); err != nil {
		return ""
	}
	v := clip(st.Version, 40)
	p.mu.Lock()
	p.version = v
	p.mu.Unlock()
	return v
}

func fillOMLX(s *Server, a omlxActivity) {
	am := a.Active
	s.MemoryUsedBytes, s.MemoryMaxBytes = bytesOf(am.Used), bytesOf(am.Max)
	s.Pressure = clip(am.Press.Level, 20)
	s.Active, s.Waiting = max(am.TotalActive, 0), max(am.TotalWaiting, 0)
	for _, m := range am.Models {
		lm := m.view()
		id := lm.ID
		s.Models = append(s.Models, lm)
		for _, r := range m.Generating {
			s.Requests = append(s.Requests, ServerRequest{ID: clip(r.ID, 80), Model: id, Stage: StateWriting,
				Done: max(r.Generated, 0), Total: max(r.Max, 0), Speed: max(r.Speed, 0), Seconds: max(r.Elapsed, 0)})
		}
		for _, r := range m.Prefilling {
			s.Requests = append(s.Requests, ServerRequest{ID: clip(r.ID, 80), Model: id, Stage: StateReading,
				Done: max(r.Processed, 0), Total: max(r.Total, 0), Speed: max(r.Speed, 0), Seconds: max(r.Elapsed, 0)})
		}
		for _, r := range m.Waiting {
			s.Requests = append(s.Requests, ServerRequest{ID: clip(r.ID, 80), Model: id, Stage: StateWaiting,
				Total: max(r.Prompt, 0), Seconds: max(r.Elapsed, 0)})
		}
		if len(s.Requests) > omlxMaxRows {
			s.Requests = s.Requests[:omlxMaxRows]
			break
		}
	}
}

func bytesOf(v float64) uint64 {
	if v <= 0 || v > 1<<60 {
		return 0
	}
	return uint64(v)
}

// clip bounds text from a server and drops what could move the cursor.
func clip(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < ' ' || (r >= 0x7f && r < 0xa0) {
			return -1
		}
		return r
	}, s)
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// joinServer puts the server's figures on this gateway's running calls and
// the calls' sessions on the server's requests. A streamed call knows the
// server's id for it. One that is not streamed learns it only at its end:
// it is matched to a leftover request of the same model by age, and only
// when there are as many of the one as of the other.
func joinServer(s *Server, calls []activity.CallView) {
	apply := func(r *ServerRequest, c *activity.CallView) {
		r.Session = c.Session
		if r.Session == "" {
			r.Session = "-"
		}
		c.Measured = true
		c.RequestID = r.ID
		switch r.Stage {
		case StateWriting:
			c.Stage = activity.StageWriting
			c.OutputTokens, c.TokensPerSecond, c.StageSeconds = r.Done, r.Speed, r.Seconds
		case StateReading:
			c.Stage = activity.StageReading
			c.PromptDone, c.PromptTotal, c.PromptTokensPerSecond, c.StageSeconds = r.Done, r.Total, r.Speed, r.Seconds
		case StateWaiting:
			c.Stage = activity.StageReading
			c.PromptDone, c.PromptTotal = 0, r.Total
		}
	}
	byID := map[string]*ServerRequest{}
	for i := range s.Requests {
		byID[s.Requests[i].ID] = &s.Requests[i]
	}
	leftCalls := map[string][]*activity.CallView{}
	for i := range calls {
		c := &calls[i]
		if c.Provider != s.Name || c.Stage == activity.StageWaiting {
			continue
		}
		if c.RequestID != "" {
			if r := byID[c.RequestID]; r != nil {
				if !(r.Stage != StateWriting && c.Stage == activity.StageWriting) { // the answer is older than the stream
					apply(r, c)
				} else {
					r.Session = c.Session
				}
			}
			continue
		}
		leftCalls[c.Model] = append(leftCalls[c.Model], c)
	}
	leftReqs := map[string][]*ServerRequest{}
	for i := range s.Requests {
		if r := &s.Requests[i]; r.Session == "" {
			leftReqs[r.Model] = append(leftReqs[r.Model], r)
		}
	}
	for model, cs := range leftCalls {
		rs := leftReqs[model]
		if len(rs) != len(cs) {
			continue
		}
		// Calls are oldest first already. The request that is furthest
		// along is the oldest: writing before reading before waiting,
		// then by time in the stage.
		rank := map[string]int{StateWriting: 0, StateReading: 1, StateWaiting: 2}
		sort.SliceStable(rs, func(i, j int) bool {
			if a, b := rank[rs[i].Stage], rank[rs[j].Stage]; a != b {
				return a < b
			}
			return rs[i].Seconds > rs[j].Seconds
		})
		for i := range cs {
			apply(rs[i], cs[i])
		}
	}
	for i := range s.Requests {
		if s.Requests[i].Session == "-" {
			s.Requests[i].Session = ""
		}
	}
}
