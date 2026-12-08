package surface

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func resetClientTools(t *testing.T) {
	t.Helper()
	reset := func() {
		clientTools.Lock()
		clientTools.byClient = map[string][]ClientTool{}
		clientTools.order = nil
		clientTools.tools = map[string]clientToolInfo{}
		clientTools.path = ""
		clientTools.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

func notifyTool() ClientTool {
	return ClientTool{
		Name:    "notify",
		Summary: "show the user a notification",
		Notes:   "For things that cannot wait.",
		Deliver: "all",
		Params: []ClientProp{
			{Name: "title", Kind: "string", Required: true},
			{Name: "body", Kind: "text"},
			{Name: "level", Kind: "enum", Values: []string{"info", "important", "critical"}},
		},
	}
}

// fakeDispatcher answers calls the way connected clients would.
type fakeDispatcher struct {
	hub     *Hub
	targets []ClientTarget
	mu      sync.Mutex
	sent    []string // "client:tool"
	answer  func(target ClientTarget, callID string)
}

func (f *fakeDispatcher) Targets(tool, sessionKey string) []ClientTarget { return f.targets }

func (f *fakeDispatcher) Send(target ClientTarget, callID, tool string, args map[string]interface{}) bool {
	f.mu.Lock()
	f.sent = append(f.sent, target.Name+":"+tool)
	f.mu.Unlock()
	if f.answer != nil {
		go f.answer(target, callID)
	}
	return true
}

func TestClientToolDeclareDescribeAndPersist(t *testing.T) {
	resetClientTools(t)
	path := filepath.Join(t.TempDir(), "surface", "client-tools.json")
	if err := UseClientToolFile(path); err != nil {
		t.Fatal(err)
	}
	bad := []ClientTool{
		notifyTool(),
		{Name: "Bad Name", Summary: "x"},
		{Name: "nosummary"},
		{Name: "oddly", Summary: "x", Deliver: "some"},
		{Name: "linky", Summary: "x", Params: []ClientProp{{Name: "to", Kind: "link"}}},
		{Name: "notify", Summary: "twice"},
	}
	accepted, rejected, changed := DeclareClientTools("client-a", bad)
	if len(accepted) != 1 || len(rejected) != len(bad)-1 || !changed {
		t.Fatalf("declare = %v / %v / %v", accepted, rejected, changed)
	}
	if _, _, again := DeclareClientTools("client-a", []ClientTool{notifyTool()}); again {
		t.Error("an identical declaration reported a change")
	}
	if got := ClientToolIndex(); got != "- notify: show the user a notification (client-a)\n" {
		t.Errorf("index = %q", got)
	}
	desc := DescribeClientTools([]string{"notify", "nope"})
	for _, want := range []string{"title*=string", "level=info|important|critical", "For things that cannot wait.", "every connected one", "Not device tools: nope"} {
		if !strings.Contains(desc, want) {
			t.Errorf("describe is missing %q:\n%s", want, desc)
		}
	}

	// A restart.
	clientTools.Lock()
	clientTools.byClient, clientTools.order, clientTools.tools = map[string][]ClientTool{}, nil, map[string]clientToolInfo{}
	clientTools.Unlock()
	if err := UseClientToolFile(path); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(ClientToolNames(), ","); got != "notify" {
		t.Errorf("after reload: %q", got)
	}
	if _, _, changed := DeclareClientTools("client-a", nil); !changed || len(ClientToolNames()) != 0 {
		t.Error("an empty declaration did not withdraw the tools")
	}
}

func TestCallClients(t *testing.T) {
	resetClientTools(t)
	DeclareClientTools("client-a", []ClientTool{notifyTool(), {Name: "speak", Summary: "say something aloud", Params: []ClientProp{{Name: "text", Kind: "text", Required: true}}}})
	hub := NewHub(NewStore(DefaultLimits(), 4))
	ctx := context.Background()
	ok := map[string]interface{}{"title": "Disk is nearly full", "level": "critical"}

	// Checked against the declaration before anything is sent.
	for name, args := range map[string]map[string]interface{}{
		"missing required": {"body": "x"},
		"unknown":          {"title": "x", "extra": true},
		"bad enum":         {"title": "x", "level": "loud"},
		"wrong type":       {"title": 7},
	} {
		if _, err := hub.CallClients(ctx, "", "notify", args); err == nil || errors.Is(err, ErrNoClient) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if _, err := hub.CallClients(ctx, "", "launch", nil); err == nil || !strings.Contains(err.Error(), "not a device tool") {
		t.Errorf("unknown tool: %v", err)
	}

	// Nobody connected: a clean, distinct failure.
	if _, err := hub.CallClients(ctx, "", "notify", ok); !errors.Is(err, ErrNoClient) {
		t.Fatalf("no dispatcher: %v", err)
	}
	fake := &fakeDispatcher{hub: hub}
	hub.SetClientDispatcher(fake)
	if _, err := hub.CallClients(ctx, "", "notify", ok); !errors.Is(err, ErrNoClient) {
		t.Fatalf("no targets: %v", err)
	}

	// deliver "all": every connected client gets it; one answers, one
	// refuses, and an answer from the wrong connection is ignored.
	fake.targets = []ClientTarget{{Key: "c1", Name: "mac"}, {Key: "c2", Name: "phone"}}
	fake.answer = func(target ClientTarget, callID string) {
		if hub.ResolveClientCall("someone-else", callID, true, "forged", "") {
			t.Error("an answer from another connection was accepted")
		}
		if target.Key == "c1" {
			hub.ResolveClientCall(target.Key, callID, true, "shown", "")
		} else {
			hub.ResolveClientCall(target.Key, callID, false, "", "notifications are off")
		}
	}
	results, err := hub.CallClients(ctx, "", "notify", ok)
	if err != nil || len(results) != 2 {
		t.Fatalf("all: %v %v", results, err)
	}
	if !results[0].OK || results[0].Client != "mac" || results[0].Text != "shown" {
		t.Errorf("mac = %+v", results[0])
	}
	if results[1].OK || results[1].Error != "notifications are off" {
		t.Errorf("phone = %+v", results[1])
	}

	// deliver "one": the client showing the calling session is preferred.
	fake.mu.Lock()
	fake.sent = nil
	fake.mu.Unlock()
	fake.targets = []ClientTarget{{Key: "c1", Name: "mac"}, {Key: "c2", Name: "phone", Watches: true}}
	fake.answer = func(target ClientTarget, callID string) { hub.ResolveClientCall(target.Key, callID, true, "said", "") }
	results, err = hub.CallClients(ctx, "s1", "speak", map[string]interface{}{"text": "hello"})
	if err != nil || len(results) != 1 || results[0].Client != "phone" {
		t.Fatalf("one: %v %v", results, err)
	}
	if strings.Join(fake.sent, ",") != "phone:speak" {
		t.Errorf("sent = %v", fake.sent)
	}

	// A client that never answers does not hang the turn.
	old := ClientCallTimeout
	ClientCallTimeout = 30 * time.Millisecond
	defer func() { ClientCallTimeout = old }()
	fake.answer = nil
	results, err = hub.CallClients(ctx, "", "speak", map[string]interface{}{"text": "hello"})
	if err != nil || len(results) != 1 || results[0].OK || results[0].Error != "no answer" {
		t.Fatalf("timeout: %v %v", results, err)
	}
	if hub.ResolveClientCall("c1", "cc_gone", true, "", "") {
		t.Error("an answer for a call that is not waiting was accepted")
	}
}
