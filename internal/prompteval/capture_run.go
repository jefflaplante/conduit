package prompteval

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"conduit/internal/ai"
	"conduit/internal/plugins"

	"github.com/gorilla/websocket"
)

// captureMark is the user message of the captured turn; what surrounds it in
// the request is the build's own per-turn text.
const captureMark = "PROMPT-CAPTURE-MARK"

// captureModel is the model name of the throwaway config. A prompt that
// names its model gets the model under test in its place.
const captureModel = "prompt-capture-model"

// captureTools are the tools enabled for a synthetic capture: every built-in
// that registers without an outside service.
var captureTools = []string{
	"Read", "Write", "Edit", "Bash", "Glob", "MemorySearch", "Find", "Facts", "Brain", "Context", "Chain",
	"SessionsList", "SessionsSend", "SessionsSpawn", "SessionsCancel", "SessionStatus", "Tasks", "Gateway", "DebugLog",
	"WebSearch", "WebFetch", "Message", "StatusUpdate", "Cron", "Image", "Canvas", "Widget", "google_workspace",
}

// CaptureOptions say which build to capture and with what around it.
type CaptureOptions struct {
	Binary string // the conduit binary to run
	Label  string // name in reports; "" = the file name

	// Workspace, when set, is a workspace whose top-level .md files are
	// copied into the throwaway one; "" uses synthetic files.
	Workspace string
	// Agent and Tools, when set, replace the synthetic agent section and
	// tool list (from the owner's config).
	Agent any
	Tools []string

	// Plugins says which plugins are loaded: "" or "synthetic" the built-in
	// set, "none", or a directory of manifests (<plugin>.json, as
	// `<plugin> conduit manifest` prints them). None is ever called.
	Plugins string
	// OnDemand sets on_demand for them all.
	OnDemand bool

	Timeout time.Duration // 0 = 60 s
	Log     io.Writer     // where the binary's output goes on failure; nil = dropped
}

// RunCapture starts the binary in a throwaway directory with a fake model as
// its only provider, sends one chat message as a client with a screen would,
// and returns the request the model received. The binary gets a clean
// environment and its own home and data directories, so nothing of a real
// install is read or written, and the fake model never asks for a tool.
func RunCapture(ctx context.Context, opts CaptureOptions) (*Capture, error) {
	if opts.Timeout <= 0 {
		opts.Timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	bin, err := filepath.Abs(opts.Binary)
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "conduit-prompt-capture-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return nil, err
	}

	custom, err := writeCaptureWorkspace(filepath.Join(dir, "workspace"), opts.Workspace)
	if err != nil {
		return nil, err
	}
	model := newFakeModel()
	defer model.srv.Close()
	port, err := freePort()
	if err != nil {
		return nil, err
	}
	manifests, err := loadManifests(opts.Plugins)
	if err != nil {
		return nil, err
	}
	entries, err := writePlugins(filepath.Join(dir, "plugins"), manifests, opts.OnDemand)
	if err != nil {
		return nil, err
	}
	cfgPath, err := writeCaptureConfig(dir, port, model.srv.URL+"/v1", opts, entries)
	if err != nil {
		return nil, err
	}

	run := captureRunner{bin: bin, dir: dir, cfg: cfgPath}
	version, err := run.output(ctx, "version")
	if err != nil {
		return nil, fmt.Errorf("%s version: %w", opts.Binary, err)
	}
	created, err := run.output(ctx, "token", "create", "--client-name", "capture", "--role", "owner")
	if err != nil {
		return nil, fmt.Errorf("create a token: %w", err)
	}
	token := tokenRE.FindString(created)
	if token == "" {
		return nil, fmt.Errorf("no token in the output of token create")
	}

	var logs lockedBuffer
	server := run.command(ctx, "server", "--port", fmt.Sprint(port))
	server.Stdout, server.Stderr = &logs, &logs
	server.Cancel = func() error { return server.Process.Signal(os.Interrupt) }
	server.WaitDelay = 5 * time.Second
	if err := server.Start(); err != nil {
		return nil, err
	}
	exited := make(chan struct{})
	go func() { _ = server.Wait(); close(exited) }()
	defer func() { cancel(); <-exited }()

	started := time.Now()
	req, err := captureTurn(ctx, port, token, model, exited)
	if err != nil {
		if opts.Log != nil {
			_, _ = io.WriteString(opts.Log, logs.tail(4000))
		}
		return nil, err
	}

	c, err := req.capture(dir, started)
	if err != nil {
		return nil, err
	}
	c.Label = opts.Label
	if c.Label == "" {
		c.Label = filepath.Base(opts.Binary)
	}
	if opts.OnDemand {
		if c.OnDemand, err = onDemandTools(manifests); err != nil {
			return nil, err
		}
		if len(c.OnDemand) > 0 && !slices.ContainsFunc(c.Tools, func(t ai.Tool) bool { return t.Name == plugins.OnDemandName }) {
			return nil, fmt.Errorf("%s has no on-demand plugins", opts.Binary)
		}
	}
	c.Version = firstLine(version)
	c.Workspace = "synthetic"
	if custom {
		c.Workspace = "custom"
	}
	return c, nil
}

var tokenRE = regexp.MustCompile(`conduit_v1_[1-9A-HJ-NP-Za-km-z]+`)

type captureRunner struct{ bin, dir, cfg string }

func (r captureRunner) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, r.bin, append([]string{"--config", r.cfg}, args...)...)
	cmd.Dir = r.dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + filepath.Join(r.dir, "home"),
		"TMPDIR=" + os.TempDir(),
		"TZ=UTC",
		"CONDUIT_DATA_DIR=" + filepath.Join(r.dir, "data"),
		"CONDUIT_TOKEN_SECRET=" + strings.Repeat("ab", 32),
	}
	return cmd
}

func (r captureRunner) output(ctx context.Context, args ...string) (string, error) {
	out, err := r.command(ctx, args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, lastLine(string(out)))
	}
	return string(out), nil
}

func writeCaptureConfig(dir string, port int, modelURL string, opts CaptureOptions, plugins []any) (string, error) {
	workspace := filepath.Join(dir, "workspace")
	data := filepath.Join(dir, "data")
	for _, d := range []string{data, filepath.Join(dir, "home")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return "", err
		}
	}
	enabled := opts.Tools
	if len(enabled) == 0 {
		enabled = captureTools
	}
	var agent any = map[string]any{
		"name":         "Assistant",
		"capabilities": map[string]any{"memory_recall": true, "tool_chaining": true, "heartbeats": true, "silent_replies": true},
	}
	if opts.Agent != nil {
		agent = opts.Agent
	}
	cfg := map[string]any{
		"port":     port,
		"data_dir": data,
		"timezone": "UTC",
		"database": map[string]any{"path": filepath.Join(data, "gateway.db")},
		"ai": map[string]any{
			"default_provider": "capture",
			"providers": []any{map[string]any{
				"name": "capture", "type": "openai", "api_key": "not-a-key", "model": captureModel, "base_url": modelURL,
			}},
		},
		"agent":     agent,
		"workspace": map[string]any{"context_dir": workspace},
		"brain":     map[string]any{"enabled": true, "db_path": filepath.Join(data, "brain.db")},
		"tools": map[string]any{
			"enabled_tools":   enabled,
			"max_tool_chains": 25,
			"sandbox":         map[string]any{"workspace_dir": workspace, "allowed_paths": []string{workspace}},
			// Never called; WebSearch only registers with a key.
			"services": map[string]any{"brave": map[string]any{"api_key": "not-a-key"}},
		},
		"surface":      map[string]any{"enabled": true},
		"rateLimiting": map[string]any{"enabled": false},
		"channels":     []any{},
	}
	if len(plugins) > 0 {
		cfg["plugins"] = map[string]any{"entries": plugins}
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "config.json")
	return path, os.WriteFile(path, raw, 0o600)
}

// writeCaptureWorkspace fills dst with the .md files at the top of src, or
// with synthetic ones. It reports whether src was used.
func writeCaptureWorkspace(dst, src string) (bool, error) {
	if err := os.MkdirAll(filepath.Join(dst, "memory"), 0o700); err != nil {
		return false, err
	}
	files := map[string][]byte{}
	if src == "" {
		for name, body := range syntheticWorkspace {
			files[name] = []byte(body)
		}
	} else {
		entries, err := os.ReadDir(src)
		if err != nil {
			return false, err
		}
		for _, e := range entries {
			if e.Type().IsRegular() && strings.HasSuffix(e.Name(), ".md") {
				body, err := os.ReadFile(filepath.Join(src, e.Name()))
				if err != nil {
					return false, err
				}
				files[e.Name()] = body
			}
		}
		if len(files) == 0 {
			return false, fmt.Errorf("no .md files in %s", src)
		}
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dst, name), body, 0o600); err != nil {
			return false, err
		}
	}
	return src != "", nil
}

// syntheticWorkspace is a small workspace with nobody's data in it. The
// cases rely on what it says.
var syntheticWorkspace = map[string]string{
	"SOUL.md":   "# Soul\n\nYou are a calm, direct assistant. You say what you know, what you checked and what you did not.\n",
	"USER.md":   "# User\n\n- Name: Alex\n- Timezone: UTC\n- Works as an engineer at Acme.\n- Prefers short answers.\n",
	"AGENTS.md": "# Workspace rules\n\n- Notes live in notes/, one file per project.\n- Ask before sending anything to someone other than Alex.\n",
	"TOOLS.md":  "# Local notes\n\n- The staging service listens on port 19999.\n",
	"MEMORY.md": "# Memory\n\n- Project Alpha ships on January 1.\n- The dog is called Rex.\n",
}

// captureTurn waits for the gateway, sends the marked message and returns
// the model request that carried it.
func captureTurn(ctx context.Context, port int, token string, model *fakeModel, exited <-chan struct{}) (*modelRequest, error) {
	base := fmt.Sprintf("127.0.0.1:%d", port)
	for {
		resp, err := http.Get("http://" + base + "/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		select {
		case <-exited:
			return nil, fmt.Errorf("the gateway exited before it was healthy")
		case <-ctx.Done():
			return nil, fmt.Errorf("the gateway did not become healthy: %w", ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	conn, _, err := websocket.DefaultDialer.DialContext(ctx, "ws://"+base+"/ws", http.Header{"Authorization": {"Bearer " + token}})
	if err != nil {
		return nil, fmt.Errorf("connect: %w", err)
	}
	defer conn.Close()
	conn.SetReadLimit(64 << 20)
	for _, frame := range []map[string]any{
		{"type": "client_hello", "client": "prompt-capture", "version": "1", "capabilities": []string{"surface.v1"}},
		{"type": "session_switch", "action": "create", "request_id": "create"},
	} {
		if err := conn.WriteJSON(frame); err != nil {
			return nil, err
		}
	}
	go func() {
		for {
			var f struct {
				Type       string `json:"type"`
				Action     string `json:"action"`
				SessionKey string `json:"session_key"`
			}
			if err := conn.ReadJSON(&f); err != nil {
				return
			}
			if f.Type == "session_switch" && f.Action == "created" {
				_ = conn.WriteJSON(map[string]any{"type": "chat_message", "session_key": f.SessionKey, "request_id": "r1", "text": captureMark})
			}
		}
	}()
	select {
	case req := <-model.got:
		return req, nil
	case <-exited:
		return nil, fmt.Errorf("the gateway exited during the turn")
	case <-ctx.Done():
		return nil, fmt.Errorf("the turn never reached the model: %w", ctx.Err())
	}
}

// fakeModel is an OpenAI-compatible server that answers everything with "ok"
// and hands over the first request that carries the mark.
type fakeModel struct {
	srv *httptest.Server
	got chan *modelRequest
}

type modelRequest struct {
	MaxTokens int `json:"max_tokens"`
	Messages  []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
	Tools []struct {
		Function struct {
			Name        string         `json:"name"`
			Description string         `json:"description"`
			Parameters  map[string]any `json:"parameters"`
		} `json:"function"`
	} `json:"tools"`
	Stream bool `json:"stream"`
}

func newFakeModel() *fakeModel {
	m := &fakeModel{got: make(chan *modelRequest, 1)}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := &modelRequest{}
		body, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(body, req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if n := len(req.Messages); n > 0 && strings.Contains(req.Messages[n-1].Content, captureMark) {
			select {
			case m.got <- req:
			default:
			}
		}
		const usage = `"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}`
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, `data: {"choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}],`+usage+"}\n\ndata: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],`+usage+"}")
	}))
	return m
}

func (r *modelRequest) capture(dir string, now time.Time) (*Capture, error) {
	host, _ := os.Hostname()
	c := &Capture{Format: CaptureFormat, CapturedAt: now.UTC().Truncate(time.Second), MaxTokens: r.MaxTokens}
	for _, m := range r.Messages {
		if m.Role == "system" {
			c.System = normalize(m.Content, dir, host, now.UTC())
		}
	}
	last := r.Messages[len(r.Messages)-1].Content
	before, after, ok := strings.Cut(last, captureMark)
	if !ok || c.System == "" || len(r.Tools) == 0 {
		return nil, fmt.Errorf("the captured request has no system prompt or no tools")
	}
	c.UserPrefix, c.UserSuffix = normalize(before, dir, host, now.UTC()), normalize(after, dir, host, now.UTC())
	for _, t := range r.Tools {
		c.Tools = append(c.Tools, ai.Tool{
			Name:        t.Function.Name,
			Description: normalize(t.Function.Description, dir, host, now.UTC()),
			Parameters:  t.Function.Parameters,
		})
	}
	return c, nil
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) tail(n int) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := b.buf.String()
	return s[max(0, len(s)-n):]
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	return s[strings.LastIndex(s, "\n")+1:]
}
