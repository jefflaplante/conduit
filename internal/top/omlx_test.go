package top

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"conduit/internal/activity"
)

const omlxFeed = `{"active_models":{"model_memory_used":1000,"model_memory_max":4000,"memory_pressure":{"pressure_level":"ok"},
"total_active_requests":2,"total_waiting_requests":1,"models":[{"id":"glm","actual_size":900,"ttl_remaining_seconds":60,
"generating":[{"request_id":"r1","elapsed_seconds":2,"generated_tokens":80,"tokens_per_second":40,"max_tokens":500}],
"prefilling":[{"request_id":"r2","processed":100,"total":400,"speed":900,"elapsed":0.5}],
"waiting":[{"request_id":"r3","elapsed_seconds":1,"prompt_tokens":70}]}]}}`

func omlxServer(t *testing.T, key string, asked *atomic.Int32) *httptest.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/admin/api/activity", func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+key {
			http.Error(w, `{"detail":"no"}`, http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(omlxFeed))
	})
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"version":"0.9","active_requests":2,"waiting_requests":0,"model_memory_used":7,"model_memory_max":9}`))
	})
	mux.HandleFunc("/v1/models/status", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"models":[{"id":"glm","loaded":true,"actual_size":900,"estimated_size":800,"pinned":true},
{"id":"next","loaded":false,"is_loading":true,"actual_size":0,"estimated_size":300},{"id":"disk","loaded":false,"estimated_size":500}]}`))
	})
	s := httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

func askOMLX(t *testing.T, cfg ServerConfig) (Server, bool, *omlxPoller) {
	t.Helper()
	p, err := newOMLXPoller(cfg)
	if err != nil {
		t.Fatal(err)
	}
	p.Ask(context.Background(), time.Now())
	for i := 0; i < 500; i++ {
		p.mu.Lock()
		done := !p.asking
		p.mu.Unlock()
		if done {
			s, ok := p.Latest(time.Now())
			return s, ok, p
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no answer")
	return Server{}, false, nil
}

func TestOMLXFeed(t *testing.T) {
	var asked atomic.Int32
	srv := omlxServer(t, "main", &asked)
	s, ok, p := askOMLX(t, ServerConfig{Name: "studio", URL: srv.URL + "/v1", Key: "main"})
	if !ok || s.Limited || s.Version != "0.9" || s.Active != 2 || len(s.Requests) != 3 || s.Models[0].SizeBytes != 900 {
		t.Fatalf("%v %+v", ok, s)
	}
	if r := s.Requests[0]; r.Stage != StateWriting || r.Speed != 40 || r.Done != 80 {
		t.Errorf("generating: %+v", r)
	}
	p.Ask(context.Background(), time.Now())
	if asked.Load() != 1 {
		t.Error("asked again at once")
	}
	if _, ok := p.Latest(time.Now().Add(time.Minute)); ok {
		t.Error("a minute-old answer still counts")
	}
}

func TestOMLXOtherKeys(t *testing.T) {
	var asked atomic.Int32
	srv := omlxServer(t, "main", &asked)
	s, ok, _ := askOMLX(t, ServerConfig{Name: "studio", URL: srv.URL, Key: "sub"})
	if !ok || !s.Limited || s.Active != 2 || s.MemoryMaxBytes != 9 || len(s.Requests) != 0 {
		t.Fatalf("with another key: %v %+v", ok, s)
	}
	want := []ServerModel{{ID: "glm", SizeBytes: 900, Pinned: true}, {ID: "next", SizeBytes: 300, Loading: true}}
	if !slices.Equal(s.Models, want) {
		t.Errorf("models in memory: %+v", s.Models)
	}

	// A server without the model list still gives its totals.
	mux := http.NewServeMux()
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"version":"0.1","active_requests":1}`))
	})
	old := httptest.NewServer(mux)
	defer old.Close()
	if s, ok, _ := askOMLX(t, ServerConfig{Name: "x", URL: old.URL, Key: "sub"}); !ok || s.Error != "" || s.Active != 1 || s.Models != nil {
		t.Errorf("without a model list: %v %+v", ok, s)
	}

	// Another server at the address is not shown, and one that is down is
	// named without its key.
	other := httptest.NewServer(http.NotFoundHandler())
	if _, ok, _ := askOMLX(t, ServerConfig{Name: "x", URL: other.URL, Key: "k"}); ok {
		t.Error("a server that is not oMLX is shown")
	}
	other.Close()
	s, ok, _ = askOMLX(t, ServerConfig{Name: "x", URL: other.URL, Key: "topsecret"})
	if !ok || s.Error == "" || strings.Contains(s.Error, "topsecret") {
		t.Errorf("down: %v %+v", ok, s)
	}
}

// The key never follows a redirect.
func TestOMLXKeepsItsKey(t *testing.T) {
	var got atomic.Int32
	to := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { got.Add(1) }))
	defer to.Close()
	from := httptest.NewServer(http.RedirectHandler(to.URL, http.StatusFound))
	defer from.Close()
	askOMLX(t, ServerConfig{Name: "x", URL: from.URL, Key: "k"})
	if got.Load() != 0 {
		t.Error("followed a redirect")
	}
}

func TestJoinServer(t *testing.T) {
	req := func() Server {
		return Server{Name: "studio", Requests: []ServerRequest{
			{ID: "r1", Model: "glm", Stage: StateWriting, Done: 80, Speed: 40, Seconds: 2},
			{ID: "r2", Model: "glm", Stage: StateReading, Done: 100, Total: 400, Speed: 900},
		}}
	}
	// By id; the other request is somebody else's.
	s := req()
	calls := []activity.CallView{{Provider: "studio", Model: "glm", Session: "a", RequestID: "r2", Stage: activity.StageReading}}
	joinServer(&s, calls)
	if s.Requests[0].Session != "" || s.Requests[1].Session != "a" || calls[0].PromptTotal != 400 || !calls[0].Measured {
		t.Errorf("by id: %+v %+v", s.Requests, calls)
	}
	// By age: two calls without an id, two requests.
	s = req()
	calls = []activity.CallView{
		{Provider: "studio", Model: "glm", Session: "old", Stage: activity.StageReading},
		{Provider: "studio", Model: "glm", Session: "new", Stage: activity.StageReading},
	}
	joinServer(&s, calls)
	if s.Requests[0].Session != "old" || s.Requests[1].Session != "new" || calls[0].Stage != activity.StageWriting || calls[0].TokensPerSecond != 40 {
		t.Errorf("by age: %+v %+v", s.Requests, calls)
	}
	// One call, two requests: no guess.
	s = req()
	calls = calls[:1]
	calls[0] = activity.CallView{Provider: "studio", Model: "glm", Session: "old", Stage: activity.StageReading}
	joinServer(&s, calls)
	if s.Requests[0].Session != "" || s.Requests[1].Session != "" || calls[0].Measured {
		t.Errorf("guessed: %+v %+v", s.Requests, calls)
	}
	// An answer older than the stream does not turn writing into reading.
	s = req()
	calls = []activity.CallView{{Provider: "studio", Model: "glm", Session: "a", RequestID: "r2", Stage: activity.StageWriting, TokensPerSecond: 5}}
	joinServer(&s, calls)
	if calls[0].Stage != activity.StageWriting || calls[0].TokensPerSecond != 5 || s.Requests[1].Session != "a" {
		t.Errorf("stale answer: %+v", calls)
	}
}
