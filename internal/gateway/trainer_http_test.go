package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/auth"
	"conduit/internal/config"
	"conduit/internal/middleware"
	"conduit/internal/plugins"
	"conduit/internal/sandbox"
	"conduit/internal/trainer"
)

// A reps that keeps one invented client, as a shell script. Every call is
// appended to $REPS_LOG.
const trainerPluginScript = `#!/bin/sh
case "$2" in
manifest) cat <<'JSON'
{"protocol":1,"name":"reps","version":"9","description":"Training.",
 "tools":[{"name":"history","description":"The owner's sessions.","input_schema":{"type":"object"},"effect":"read"},
          {"name":"trainer_sync","description":"Clients.","input_schema":{"type":"object"},"effect":"write","origins":["device"]},
          {"name":"trainer_brief","description":"One.","input_schema":{"type":"object"},"effect":"read","origins":["device"]},
          {"name":"trainer_read","description":"One.","input_schema":{"type":"object"},"effect":"read","origins":["device"]},
          {"name":"trainer_propose","description":"One.","input_schema":{"type":"object"},"effect":"read","origins":["device"]},
          {"name":"trainer_wipe","description":"All.","input_schema":{"type":"object"},"effect":"write","origins":["device"]}]}
JSON
;;
call)
  req=$(cat); echo "$req" >> "$REPS_LOG"
  case "$req" in
  *'"tool":"trainer_brief"'*) echo '{"ok":true,"content":"Ready.","data":{"name":"Robin Example","item_schema":{"type":"object"},"tools":[{"name":"history","description":"Sessions.","input_schema":{"type":"object"}}]}}';;
  *'"tool":"trainer_read"'*) echo '{"ok":true,"content":"Robin: squat 3 x 5"}';;
  *nobody*) echo '{"ok":false,"error":"no such client"}';;
  *) echo '{"ok":true,"content":"Stored.","data":{"store":"s-1","acked":[]}}';;
  esac
;;
*) exit 2;;
esac
`

type trainerHarness struct {
	*listHarness
	dir, log string
	model    *ai.MockProvider
}

func newTrainerHarness(t *testing.T, edit func(*config.PluginEntry)) *trainerHarness {
	t.Helper()
	h := &trainerHarness{listHarness: newListHarness(t), dir: t.TempDir(), model: ai.NewMockProvider("quiet")}
	h.log = filepath.Join(h.dir, "calls")
	path := filepath.Join(h.dir, "reps")
	if err := os.WriteFile(path, []byte(trainerPluginScript), 0o700); err != nil {
		t.Fatal(err)
	}
	e := config.PluginEntry{Name: "reps", Path: path, Env: map[string]string{"REPS_LOG": h.log}, PrivateData: true, Backup: true}
	if edit != nil {
		edit(&e)
	}
	h.gw.plugins = plugins.Load(context.Background(), config.PluginsConfig{Entries: []config.PluginEntry{e}}, filepath.Join(h.dir, "data"), nil)
	if !h.gw.plugins[0].Loaded() {
		t.Fatalf("plugin not loaded: %v", h.gw.plugins[0].Err)
	}
	h.gw.config.DataDir = filepath.Join(h.dir, "data")
	h.gw.config.AI.Providers = []config.ProviderConfig{{Name: "quiet", Type: "ollama", Model: "small-1"}}
	h.gw.config.AI.DefaultProvider = "quiet"
	router, err := ai.NewRouter(h.gw.config.AI, nil)
	if err != nil {
		t.Fatal(err)
	}
	router.RegisterProvider("quiet", h.model)
	h.gw.ai = router
	return h
}

func (h *trainerHarness) do(role, method, path, body string) *httptest.ResponseRecorder {
	h.t.Helper()
	r := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	if role != "" {
		info := &middleware.AuthInfo{TokenID: "tok-" + role, ClientName: "Mac one", Metadata: map[string]string{auth.MetadataKeyRole: role}}
		r = r.WithContext(context.WithValue(r.Context(), middleware.AuthContextKey, info))
	}
	w := httptest.NewRecorder()
	h.gw.handleTrainer(w, r)
	return w
}

func (h *trainerHarness) owner(method, path, body string, into any) {
	h.t.Helper()
	w := h.do(auth.RoleOwner, method, path, body)
	if w.Code != http.StatusOK {
		h.t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
	}
	if into != nil {
		if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
			h.t.Fatal(err)
		}
	}
}

const robinTalks = "/api/trainer/clients/c-robin/talks"

func (h *trainerHarness) ask(text string) trainer.View {
	h.t.Helper()
	var v trainer.View
	h.owner(http.MethodPost, robinTalks, `{"text":"`+text+`","about":"Week 2","now":"Friday"}`, &v)
	for range 20 {
		if v.State != trainer.StateThinking {
			h.owner(http.MethodGet, robinTalks+"/"+v.ID, "", &v)
			return v
		}
		h.owner(http.MethodGet, robinTalks+"/"+v.ID+"?wait=5&since="+jsonInt(v.Rev), "", &v)
	}
	h.t.Fatal("no answer")
	return v
}

func jsonInt(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestTrainerIsTheOwnersAlone(t *testing.T) {
	h := newTrainerHarness(t, nil)
	for _, role := range []string{"", auth.RoleMember, auth.RoleAutomation} {
		for _, c := range [][2]string{{http.MethodGet, trainerPath}, {http.MethodPost, trainerPath + "/sync"}, {http.MethodPost, trainerPath + "/wipe"},
			{http.MethodGet, robinTalks}, {http.MethodPost, robinTalks}} {
			if w := h.do(role, c[0], c[1], `{}`); w.Code != http.StatusForbidden {
				t.Errorf("%q %s %s: %d", role, c[0], c[1], w.Code)
			}
		}
	}
	if _, err := os.Stat(h.log); err == nil {
		t.Error("the plugin was called")
	}
	var there map[string]any
	h.owner(http.MethodGet, trainerPath, "", &there)
	if there["available"] != true || there["talks"] != true || there["backed_up"] != true || there["provider"] != "quiet" {
		t.Errorf("what there is: %v", there)
	}
	// Nothing was made by asking.
	if _, err := os.Stat(trainer.Dir(h.gw.config.DataDir)); !os.IsNotExist(err) {
		t.Errorf("a folder was made: %v", err)
	}
}

func TestTrainerNeedsAClosedFolder(t *testing.T) {
	h := newTrainerHarness(t, func(e *config.PluginEntry) { e.PrivateData, e.Backup = false, false })
	var there map[string]any
	h.owner(http.MethodGet, trainerPath, "", &there)
	if there["available"] != false || !strings.Contains(there["why"].(string), "private_data") {
		t.Errorf("without private_data: %v", there)
	}
	if w := h.do(auth.RoleOwner, http.MethodPost, trainerPath+"/sync", `{}`); w.Code != http.StatusNotFound {
		t.Errorf("sync: %d", w.Code)
	}
}

// A conversation about a client leaves nothing where the owner's agent
// looks: no session, no message, nothing to search, no tool, no file it
// can read; and the model is sent nothing of the owner's.
func TestTrainerTalkIsApart(t *testing.T) {
	h := newTrainerHarness(t, nil)
	denyTrainerTree(h.gw.config)
	tables := func() map[string]int {
		out := map[string]int{}
		db := h.gw.sessions.DB()
		rows, err := db.Query(`SELECT name FROM sqlite_master WHERE type = 'table'`)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				t.Fatal(err)
			}
			names = append(names, n)
		}
		rows.Close()
		for _, n := range names {
			out[n] = countRows(t, db, n)
		}
		return out
	}
	before := tables()
	h.model.AddResponse("", []ai.ToolCall{{ID: "1", Name: "reps_history", Args: map[string]any{}}})
	h.model.AddResponse("The client squats 3 x 5.", nil)
	v := h.ask("How is Robin?")
	if v.State != trainer.StateIdle || v.Items[len(v.Items)-1].Text != "The client squats 3 x 5." {
		t.Fatalf("the answer: %+v", v)
	}
	after := tables()
	for name, n := range after {
		if before[name] != n {
			t.Errorf("table %s went from %d to %d rows", name, before[name], n)
		}
	}
	for _, c := range h.model.GetCalls() {
		raw, _ := json.Marshal(c.Request)
		if strings.Contains(string(raw), "Robin") || len(c.Request.Tools) != 2 || c.Request.Model != "small-1" {
			t.Errorf("the model was sent: %s", raw)
		}
	}
	// It is no turn: no run or sub-agent comes of it, and it cannot reach
	// the owner's, by a tool or by a command.
	turns := h.gw.turns()
	turns.mu.Lock()
	if len(turns.runs) != 0 || len(turns.told) != 0 {
		t.Errorf("the conversation is a run: %v, %v", turns.runs, turns.told)
	}
	turns.mu.Unlock()
	if subs := turns.SubAgents(v.ID); len(subs) != 0 {
		t.Errorf("the conversation has sub-agents: %v", subs)
	}
	for _, name := range []string{"SessionsSpawn", "SessionsSend", "SessionsCancel", "Tasks", "Bash"} {
		h.model.AddResponse("", []ai.ToolCall{{ID: name, Name: name, Args: map[string]any{"task": "look", "label": "helper"}}})
	}
	h.model.AddResponse("I cannot do that here.", nil)
	said := len(h.model.GetCalls())
	if v := h.ask("/tell helper look at the owner's training"); v.State != trainer.StateIdle {
		t.Errorf("after tools that are not there: %+v", v)
	}
	calls := h.model.GetCalls()[said:]
	if len(calls) != 6 {
		t.Fatalf("%d calls of the model, want 6", len(calls))
	}
	last := calls[len(calls)-1].Request.Messages
	refused := 0
	for _, m := range last {
		if m.Role == "tool" && m.IsError && strings.Contains(m.Content, "There is no tool") {
			refused++
		}
	}
	if refused != 5 {
		t.Errorf("%d of 5 tools were refused: %+v", refused, last)
	}
	for name, n := range tables() {
		if before[name] != n {
			t.Errorf("table %s went from %d to %d rows", name, before[name], n)
		}
	}
	offered := 0
	for _, tool := range allPluginTools(h.gw.plugins) {
		if pt, ok := tool.(*plugins.PluginTool); ok && pt.ForAgent() {
			offered++
			if strings.Contains(pt.Name(), "trainer") {
				t.Errorf("the agent has %s", pt.Name())
			}
		}
	}
	if offered == 0 {
		t.Error("the agent has no tool of reps at all, so this shows nothing")
	}
	file := filepath.Join(trainer.Dir(h.gw.config.DataDir), "c-robin", v.ID+".json")
	if _, err := os.Stat(file); err != nil {
		t.Fatal(err)
	}
	if !sandbox.IsDenied(file) {
		t.Error("the agent's file tools may read the conversation")
	}
}

func countRows(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM "` + table + `"`).Scan(&n); err != nil {
		return -1 // a virtual table of a module that is not loaded
	}
	return n
}

// Claude Code has tools of its own, so it never gets a client.
func TestTrainerNeverGoesToAnAgent(t *testing.T) {
	h := newTrainerHarness(t, nil)
	// A stand-in for the program, which the provider looks for.
	if err := os.WriteFile(filepath.Join(h.dir, "claude"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", h.dir+":"+os.Getenv("PATH"))
	h.gw.config.AI.Providers = []config.ProviderConfig{{Name: "cc", Type: "claude-code"}, {Name: "quiet", Type: "ollama", Model: "small-1"}}
	h.gw.config.AI.DefaultProvider = "cc"
	router, err := ai.NewRouter(h.gw.config.AI, nil)
	if err != nil {
		t.Fatal(err)
	}
	router.RegisterProvider("quiet", h.model)
	h.gw.ai = router
	if router.OnlyGivenTools("cc") || router.OnlyGivenTools("nosuch") {
		t.Fatal("claude-code passes for a closed provider")
	}
	if p, m, ok := h.gw.trainerRoute(); !ok || p != "quiet" || m != "small-1" {
		t.Errorf("the route is %s %s %v", p, m, ok)
	}
	h.gw.config.AI.Providers = h.gw.config.AI.Providers[:1]
	if _, _, ok := h.gw.trainerRoute(); ok {
		t.Error("there is a route without a closed provider")
	}
	if w := h.do(auth.RoleOwner, http.MethodPost, robinTalks, `{"text":"Hi"}`); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("a conversation: %d %s", w.Code, w.Body.String())
	}
}

func TestTrainerSyncAndDelete(t *testing.T) {
	h := newTrainerHarness(t, nil)
	h.ask("Hello")
	folder := filepath.Join(trainer.Dir(h.gw.config.DataDir), "c-robin")
	w := h.do(auth.RoleOwner, http.MethodPost, trainerPath+"/sync", `{"registry":{"since":0,"records":[{"kind":"client","id":"c-sam","body":{"name":"Sam Sample"}}]}}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"store":"s-1"`) {
		t.Fatalf("sync: %d %s", w.Code, w.Body.String())
	}
	if recs := h.audit.records(); len(recs) != 1 || recs[0].Class != "plugin.reps.trainer_sync" || strings.Contains(recs[0].Purpose, "Sam") {
		t.Errorf("policy records: %+v", recs)
	}
	if _, err := os.Stat(folder); err != nil {
		t.Fatal("the other client's conversations went")
	}
	h.owner(http.MethodPost, trainerPath+"/sync", `{"registry":{"since":0,"records":[{"kind":"client","id":"c-robin","deleted":true}]}}`, nil)
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Error("the deleted client's conversations are still there")
	}
	h.ask("Hello")
	h.owner(http.MethodPost, trainerPath+"/wipe", `{"store":"s-1"}`, nil)
	if _, err := os.Stat(trainer.Dir(h.gw.config.DataDir)); !os.IsNotExist(err) {
		t.Error("conversations are left after everything was removed")
	}
}

func TestTrainerRequests(t *testing.T) {
	h := newTrainerHarness(t, nil)
	v := h.ask("Hello")
	for _, c := range []struct {
		method, path, body string
		status             int
	}{
		{http.MethodGet, robinTalks, "", http.StatusOK},
		{http.MethodPut, robinTalks, "", http.StatusMethodNotAllowed},
		{http.MethodPost, robinTalks, "x", http.StatusBadRequest},
		{http.MethodGet, robinTalks + "/0123456789abcdef", "", http.StatusNotFound},
		{http.MethodGet, robinTalks + "/..", "", http.StatusNotFound},
		{http.MethodGet, "/api/trainer/clients/c-sam/talks/" + v.ID, "", http.StatusNotFound},
		{http.MethodPost, robinTalks + "/" + v.ID + "/cards/i9", `{"state":"accepted"}`, http.StatusNotFound},
		{http.MethodGet, "/api/trainer/nothing", "", http.StatusNotFound},
		{http.MethodDelete, robinTalks + "/" + v.ID, "", http.StatusOK},
		{http.MethodGet, robinTalks + "/" + v.ID, "", http.StatusNotFound},
	} {
		if w := h.do(auth.RoleOwner, c.method, c.path, c.body); w.Code != c.status {
			t.Errorf("%s %s: %d %s, want %d", c.method, c.path, w.Code, w.Body.String(), c.status)
		}
	}
	// A wait ends with what there is.
	v = h.ask("Hello")
	start := time.Now()
	h.owner(http.MethodGet, robinTalks+"/"+v.ID+"?wait=1&since="+jsonInt(v.Rev), "", &v)
	if len(v.Items) != 0 || time.Since(start) < 900*time.Millisecond {
		t.Errorf("waited %s: %+v", time.Since(start), v)
	}
}
