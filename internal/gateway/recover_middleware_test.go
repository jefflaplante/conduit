package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "conduit/internal/searchdb" // sqlite driver side-effect import
	"github.com/gorilla/websocket"

	"conduit/internal/ai"
	"conduit/internal/auth"
	"conduit/internal/config"
	"conduit/internal/database"
	"conduit/internal/middleware"
	"conduit/internal/sessions"
)

// captureHandler records every slog record it receives so tests can assert
// on the structured panic logs (bd-gt3d).
type captureHandler struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (h *captureHandler) Enabled(_ context.Context, _ slog.Level) bool { return true }

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	fmt.Fprintf(&h.buf, "%s %s", r.Level, r.Message)
	r.Attrs(func(a slog.Attr) bool {
		fmt.Fprintf(&h.buf, " %s=%v", a.Key, a.Value)
		return true
	})
	h.buf.WriteByte('\n')
	return nil
}

func (h *captureHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(_ string) slog.Handler      { return h }

func (h *captureHandler) String() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.buf.String()
}

// TestRecoverTurnPanics is the table-driven core of bd-gt3d: a recover
// middleware around the turn-running endpoint must
//
//  1. turn a panic before any response bytes into a JSON 500 {code:
//     turn_panic} matching the bd-tgy6 error shape,
//  2. log the panic value and stack,
//  3. leave a response that already started streaming untouched (no JSON
//     error injected mid-body; the connection just closes),
//  4. not change anything for handlers that complete normally.
func TestRecoverTurnPanics(t *testing.T) {
	g := &Gateway{logger: slog.New(&captureHandler{})}

	cases := []struct {
		name             string
		handler          func(w http.ResponseWriter, r *http.Request)
		wantCode         int
		wantBodyContains string   // substring of the final body
		wantBodyEmpty    bool     // final body must be exactly empty
		wantFlushed      bool     // recorder must report Flushed
		wantLogContains  []string // substrings required in the middleware log
		wantNoLog        string   // substring that must NOT appear in the log
	}{
		{
			name: "panic before any write returns JSON turn_panic",
			handler: func(w http.ResponseWriter, r *http.Request) {
				panic("boom before write")
			},
			wantCode:         http.StatusInternalServerError,
			wantBodyContains: "turn_panic",
			wantFlushed:      false,
			wantLogContains: []string{
				"panic recovered in HTTP handler",
				"boom before write",
				"stack=goroutine",
			},
		},
		{
			name: "panic after streaming started does not inject JSON",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(http.StatusOK)
				io.WriteString(w, "partial stream")
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				panic("boom after flush")
			},
			wantCode:         http.StatusOK,
			wantBodyContains: "partial stream",
			wantFlushed:      true,
			wantLogContains: []string{
				"panic recovered in HTTP handler",
				"boom after flush",
			},
			wantNoLog: "turn_panic", // must not try to write a JSON error
		},
		{
			name: "normal completion untouched",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				io.WriteString(w, `{"success":true}`)
			},
			wantCode:         http.StatusOK,
			wantBodyContains: `{"success":true}`,
			wantFlushed:      false,
			wantNoLog:        "panic recovered",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cap := &captureHandler{}
			g.logger = slog.New(cap)
			mw := g.recoverTurnPanics(http.HandlerFunc(tc.handler))

			req := httptest.NewRequest(http.MethodPost, "/api/test/message", strings.NewReader(`{}`))
			rec := httptest.NewRecorder()
			mw.ServeHTTP(rec, req)

			if rec.Code != tc.wantCode {
				t.Errorf("status = %d, want %d (body=%q)", rec.Code, tc.wantCode, rec.Body.String())
			}
			if tc.wantBodyEmpty && rec.Body.Len() != 0 {
				t.Errorf("body = %q, want empty", rec.Body.String())
			}
			if !tc.wantBodyEmpty && !strings.Contains(rec.Body.String(), tc.wantBodyContains) {
				t.Errorf("body %q does not contain %q", rec.Body.String(), tc.wantBodyContains)
			}
			if rec.Flushed != tc.wantFlushed {
				t.Errorf("Flushed = %v, want %v", rec.Flushed, tc.wantFlushed)
			}

			logged := cap.String()
			for _, want := range tc.wantLogContains {
				if !strings.Contains(logged, want) {
					t.Errorf("log missing %q; log:\n%s", want, logged)
				}
			}
			if tc.wantNoLog != "" && strings.Contains(logged, tc.wantNoLog) {
				t.Errorf("log must not contain %q; log:\n%s", tc.wantNoLog, logged)
			}
		})
	}
}

// TestRecoverTurnPanics_PanicJSONShape pins the exact bd-tgy6 JSON error
// shape for the pre-write panic case: {"error","code","details"} with
// code=turn_panic and the panic value in details.
func TestRecoverTurnPanics_PanicJSONShape(t *testing.T) {
	g := &Gateway{logger: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))}
	mw := g.recoverTurnPanics(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic("pin me")
	}))

	req := httptest.NewRequest(http.MethodPost, "/api/test/message", strings.NewReader(`{}`))
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	var parsed struct {
		Error   string `json:"error"`
		Code    string `json:"code"`
		Details string `json:"details"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("body is not valid JSON: %v (body=%q)", err, rec.Body.String())
	}
	if parsed.Code != "turn_panic" {
		t.Errorf("code = %q, want turn_panic", parsed.Code)
	}
	if parsed.Error == "" {
		t.Error("error field must be non-empty")
	}
	if !strings.Contains(parsed.Details, "pin me") {
		t.Errorf("details = %q, want the panic value", parsed.Details)
	}
}

// TestRecoverTurnPanics_ProviderErrorPathUnchanged is the bd-tgy6 regression:
// with the recover middleware mounted, a turn that fails with a provider
// error must still map to 502 {code: provider_error} JSON — the middleware
// must not change non-panicking outcomes (it logs nothing here).
func TestRecoverTurnPanics_ProviderErrorPathUnchanged(t *testing.T) {
	gw, _, _ := newTestGatewayWithFailingProvider(t, 0)
	cap := &captureHandler{}
	gw.logger = slog.New(cap)

	mw := gw.recoverTurnPanics(http.HandlerFunc(gw.handleTestMessage))
	req := httptest.NewRequest(http.MethodPost, "/api/test/message",
		strings.NewReader(`{"message":"wake the agent","user_id":"u1"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mw.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body=%q)", rec.Code, rec.Body.String())
	}
	var parsed struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("body is not valid JSON: %v (body=%q)", err, rec.Body.String())
	}
	if parsed.Code != "provider_error" {
		t.Errorf("code = %q, want provider_error (body=%q)", parsed.Code, rec.Body.String())
	}
	if s := cap.String(); strings.Contains(s, "panic recovered") {
		t.Errorf("middleware logged a panic for a non-panicking turn: %s", s)
	}
}

// TestTurnPanic_RunOnRawGoroutineStillMapped pins where the recover lives
// for turn-body panics: inside TurnRunner.Run (bd-ufx7), not in the HTTP
// layer. An entry point that runs the turn on its own raw goroutine (channel
// ingress, session wakes) gets the same mapped turn_panic response — a
// handler-level middleware alone could never catch these, because Go panics
// do not cross goroutine boundaries.
func TestTurnPanic_RunOnRawGoroutineStillMapped(t *testing.T) {
	gw, store, _ := newTestGatewayWithPanickingProvider(t)
	sess, err := store.GetOrCreateSession("u1", "test")
	if err != nil {
		t.Fatalf("get session: %v", err)
	}

	type outcome struct {
		resp testMessageTurnResponse
	}
	ch := make(chan outcome, 1)
	go func() {
		// The goroutine entry point: run the turn, map it, hand the mapped
		// response to whoever delivers it (here: the test).
		ch <- outcome{resp: gw.runTurnSync(context.Background(), TurnRequest{
			Session:              sess,
			ChannelID:            sess.ChannelID,
			UserID:               "u1",
			Text:                 "wake the agent",
			NonInteractiveSource: "http_test",
		})}
	}()

	var got outcome
	select {
	case got = <-ch:
	case <-time.After(30 * time.Second):
		t.Fatal("turn goroutine did not finish (panic escaped Run and killed the test?)")
	}

	if got.resp.status != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body=%v)", got.resp.status, got.resp.body)
	}
	if code, _ := got.resp.body["code"].(string); code != "turn_panic" {
		t.Errorf("code = %v, want turn_panic (body=%v)", got.resp.body["code"], got.resp.body)
	}
}

// newFullStackTestGateway wires a gateway the way production does — auth,
// rate limiter, search — so gw.buildHTTPServer() mounts the same mux the
// real server runs, including the recover middleware around
// /api/test/message (bd-gt3d).
func newFullStackTestGateway(t *testing.T, provider ai.Provider) (*Gateway, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	store, err := sessions.NewStore(dbPath)
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	cfg := config.AIConfig{
		DefaultProvider: "testprov",
		Providers: []config.ProviderConfig{
			{Name: "testprov", Type: "ollama", Model: "mock-model", ContextWindow: 8000},
		},
	}
	router, err := ai.NewRouter(cfg, nil)
	if err != nil {
		t.Fatalf("ai.NewRouter: %v", err)
	}
	router.RegisterProvider("testprov", provider)

	m := newTestChannelManager(t)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	gw := &Gateway{
		sessions:       store,
		channelManager: m,
		ai:             router,
		logger:         logger,
		ws:             NewWebSocketService(logger, websocket.Upgrader{}, 16),
		config:         &config.Config{AI: cfg},
	}

	authDB, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "auth.db"))
	if err != nil {
		t.Fatalf("open auth db: %v", err)
	}
	t.Cleanup(func() { _ = authDB.Close() })
	if err := database.ConfigureDatabase(authDB); err != nil {
		t.Fatalf("configure auth db: %v", err)
	}
	if err := database.RunMigrations(authDB); err != nil {
		t.Fatalf("migrate auth db: %v", err)
	}
	authSvc, err := NewAuthService(&config.Config{}, logger, authDB)
	if err != nil {
		t.Fatalf("NewAuthService: %v", err)
	}
	gw.auth = authSvc
	gw.rateLimitMiddleware = middleware.NewRateLimitMiddleware(middleware.RateLimitMiddlewareConfig{})
	gw.search = &SearchService{}

	tokenResp, err := authSvc.AuthStorage.CreateToken(auth.CreateTokenRequest{ClientName: "wake-script"})
	if err != nil {
		t.Fatalf("create token: %v", err)
	}
	return gw, tokenResp.Token
}

// TestRecoverTurnPanics_MountedFullStack drives the production mux
// (gw.buildHTTPServer, which mounts the recover middleware around
// /api/test/message) with a provider that panics mid-turn. The turn runs in
// the HTTP handler goroutine; a panic inside the turn body is recovered by
// Run (bd-ufx7) and mapped to JSON, and the middleware is the backstop for
// panics in the handler itself. Either way the client must get a real HTTP
// response, never curl 52.
func TestRecoverTurnPanics_MountedFullStack(t *testing.T) {
	gw, token := newFullStackTestGateway(t, &panickingProvider{name: "testprov"})

	server := gw.buildHTTPServer()
	ts := &httptest.Server{
		Listener: newLocalListener(),
		Config:   server,
	}
	ts.Start()
	defer ts.Close()

	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/test/message",
		strings.NewReader(`{"message":"wake the agent","user_id":"u1"}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request failed (panic killed the connection instead of a JSON 500?): %v", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body=%q)", resp.StatusCode, body)
	}
	var parsed struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("body is not valid JSON: %v (body=%q)", err, body)
	}
	if parsed.Code != "turn_panic" {
		t.Errorf("code = %q, want turn_panic (body=%q)", parsed.Code, body)
	}
}

// TestRecoverTurnPanics_FullStackPanicAfterFlush proves the streaming case
// on the real wire: a handler that flushes part of a response and then
// panics must NOT get a JSON error injected (that would corrupt the
// stream) — the client sees the partial body and a truncated connection.
func TestRecoverTurnPanics_FullStackPanicAfterFlush(t *testing.T) {
	g := &Gateway{logger: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))}
	mw := g.recoverTurnPanics(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, "partial stream")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		panic("boom after flush")
	}))

	ts := httptest.NewServer(mw)
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/test/message")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200 (headers were already flushed)", resp.StatusCode)
	}
	if !strings.Contains(string(body), "partial stream") {
		t.Errorf("body = %q, want the flushed partial stream", body)
	}
	if strings.Contains(string(body), "turn_panic") {
		t.Errorf("JSON error injected into an already-streaming response: %q", body)
	}
}

// TestRecoverTurnPanics_HandlerPanicOutsideTurnBody is the exact bd-gt3d
// residual, driven through the production mux: a panic in HANDLER CODE before
// the turn body ever runs (here: a partially-wired gateway whose session
// store is nil, so g.sessions.GetOrCreateSession nil-derefs) would otherwise
// reach net/http's per-connection recover and close the connection with zero
// bytes written — curl 52, indistinguishable from a dead gateway. The recover
// middleware must turn it into a real JSON 500 {code: turn_panic}.
//
// This is deliberately NOT a turn-body panic: no provider is ever called, so
// TurnRunner.Run's own recover (bd-ufx7) never engages. Only the handler-level
// backstop can answer.
func TestRecoverTurnPanics_HandlerPanicOutsideTurnBody(t *testing.T) {
	gw, token := newFullStackTestGateway(t, &panickingProvider{name: "testprov"})
	// Unwire the session store: the handler dereferences it before the turn.
	gw.sessions = nil

	server := gw.buildHTTPServer()
	ts := &httptest.Server{
		Listener: newLocalListener(),
		Config:   server,
	}
	ts.Start()
	defer ts.Close()

	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/test/message",
		strings.NewReader(`{"message":"wake the agent","user_id":"u1"}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("request failed (handler panic killed the connection with 0 bytes written?): %v", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 (body=%q)", resp.StatusCode, body)
	}
	var parsed struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("body is not valid JSON: %v (body=%q)", err, body)
	}
	if parsed.Code != "turn_panic" {
		t.Errorf("code = %q, want turn_panic (body=%q)", parsed.Code, body)
	}
}
