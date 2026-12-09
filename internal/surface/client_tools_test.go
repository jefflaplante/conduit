package surface

import (
	"context"
	"errors"
	"os"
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
		clientTools.perClient = map[string]map[string]clientToolInfo{}
		clientTools.path = ""
		clientTools.Unlock()
		clientQueue.Lock()
		clientQueue.byClient = map[string][]queuedCall{}
		clientQueue.path = ""
		clientQueue.Unlock()
		SetClientLiveness(nil)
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
	sent    []string        // "client:tool"
	down    map[string]bool // connection keys that cannot be sent to
	calls   []OutgoingCall  // every call offered to Send
	answer  func(target ClientTarget, callID string)
}

func (f *fakeDispatcher) Targets(tool, sessionKey string) []ClientTarget { return f.targets }

func (f *fakeDispatcher) Send(target ClientTarget, call OutgoingCall) bool {
	callID, tool := call.ID, call.Tool
	f.mu.Lock()
	f.calls = append(f.calls, call)
	f.mu.Unlock()
	f.mu.Lock()
	down := f.down[target.Key]
	if !down {
		f.sent = append(f.sent, target.Name+":"+tool)
	}
	f.mu.Unlock()
	if down {
		return false
	}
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
	clientTools.perClient = map[string]map[string]clientToolInfo{}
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
	both := []ClientTool{notifyTool(), {Name: "speak", Summary: "say something aloud", Params: []ClientProp{{Name: "text", Kind: "text", Required: true}}}}
	DeclareClientTools("mac", both)
	DeclareClientTools("phone", both)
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

// Two clients declare the same tool differently (two versions of an app).
// Each is called only with arguments its own declaration takes.
func TestCallClientsChecksEachClientsOwnDeclaration(t *testing.T) {
	resetClientTools(t)
	DeclareClientTools("old-app", []ClientTool{{Name: "notify", Summary: "notify", Deliver: "one",
		Params: []ClientProp{{Name: "title", Kind: "string", Required: true}}}})
	DeclareClientTools("new-app", []ClientTool{{Name: "notify", Summary: "notify", Deliver: "all",
		Params: []ClientProp{{Name: "message", Kind: "string", Required: true}}}})
	hub := NewHub(NewStore(DefaultLimits(), 4))
	fake := &fakeDispatcher{hub: hub, targets: []ClientTarget{{Key: "c1", Name: "old-app"}, {Key: "c2", Name: "new-app"}}}
	fake.answer = func(target ClientTarget, callID string) { hub.ResolveClientCall(target.Key, callID, true, "shown", "") }
	hub.SetClientDispatcher(fake)
	ctx := context.Background()

	results, err := hub.CallClients(ctx, "", "notify", map[string]interface{}{"message": "x"})
	if err != nil || len(results) != 2 {
		t.Fatalf("new shape: %v %v", results, err)
	}
	if results[0].Client != "new-app" || !results[0].OK {
		t.Errorf("new-app = %+v", results[0])
	}
	if results[1].Client != "old-app" || results[1].OK || !strings.Contains(results[1].Error, "does not take these arguments") {
		t.Errorf("old-app = %+v", results[1])
	}
	if strings.Join(fake.sent, ",") != "new-app:notify" {
		t.Errorf("old-app was sent arguments it never declared: %v", fake.sent)
	}

	// The older shape is not rejected just because a newer one exists.
	fake.sent = nil
	results, err = hub.CallClients(ctx, "", "notify", map[string]interface{}{"title": "x"})
	if err != nil || len(results) != 1 || results[0].Client != "old-app" || !results[0].OK {
		t.Fatalf("old shape: %v %v", results, err)
	}
	// Arguments no connected client takes are a validation error.
	if _, err := hub.CallClients(ctx, "", "notify", map[string]interface{}{"body": "x"}); err == nil || errors.Is(err, ErrNoClient) {
		t.Errorf("no declaration fits: %v", err)
	}
	// A connection whose client withdrew the tool is not a target.
	DeclareClientTools("new-app", nil)
	DeclareClientTools("old-app", nil)
	DeclareClientTools("third", []ClientTool{notifyTool()})
	if _, err := hub.CallClients(ctx, "", "notify", map[string]interface{}{"title": "x"}); !errors.Is(err, ErrNoClient) {
		t.Errorf("stale connections: %v", err)
	}
}

func TestCallClientsFallsBackAndFailsFastOnDisconnect(t *testing.T) {
	resetClientTools(t)
	speak := []ClientTool{{Name: "speak", Summary: "say something aloud", Params: []ClientProp{{Name: "text", Kind: "text", Required: true}}}}
	DeclareClientTools("mac", speak)
	DeclareClientTools("phone", speak)
	hub := NewHub(NewStore(DefaultLimits(), 4))
	args := map[string]interface{}{"text": "hello"}
	ctx := context.Background()
	// The wait is long: only failing fast gets these done in time.
	old := ClientCallTimeout
	ClientCallTimeout = 30 * time.Second
	defer func() { ClientCallTimeout = old }()

	// The preferred client cannot be sent to: the other one is used.
	fake := &fakeDispatcher{hub: hub, down: map[string]bool{"c1": true},
		targets: []ClientTarget{{Key: "c1", Name: "mac", Watches: true}, {Key: "c2", Name: "phone"}}}
	fake.answer = func(target ClientTarget, callID string) { hub.ResolveClientCall(target.Key, callID, true, "said", "") }
	hub.SetClientDispatcher(fake)
	start := time.Now()
	results, err := hub.CallClients(ctx, "s1", "speak", args)
	if err != nil || len(results) != 1 || results[0].Client != "phone" || !results[0].OK {
		t.Fatalf("fallback: %v %v", results, err)
	}

	// The preferred client disconnects before answering: its call ends at
	// once and the other one is used.
	fake.down = nil
	fake.answer = func(target ClientTarget, callID string) {
		if target.Key == "c1" {
			if hub.FailClientCalls("c1") != 1 {
				t.Error("the waiting call was not ended")
			}
			return
		}
		hub.ResolveClientCall(target.Key, callID, true, "said", "")
	}
	results, err = hub.CallClients(ctx, "s1", "speak", args)
	if err != nil || len(results) != 1 || results[0].Client != "phone" || !results[0].OK {
		t.Fatalf("after a disconnect: %v %v", results, err)
	}

	// Nobody can be reached: one clear failure, still without waiting.
	fake.down = map[string]bool{"c1": true, "c2": true}
	results, err = hub.CallClients(ctx, "s1", "speak", args)
	if err != nil || len(results) != 1 || results[0].OK || results[0].Error != "could not be reached" {
		t.Fatalf("all down: %v %v", results, err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("took %v: something waited for the timeout", time.Since(start))
	}
	if hub.FailClientCalls("c9") != 0 {
		t.Error("ended calls on a connection that has none")
	}
}

func TestConnectedClientsAreNotEvicted(t *testing.T) {
	resetClientTools(t)
	live := map[string]bool{}
	SetClientLiveness(func(name string) bool { return live[name] })
	names := []string{"c1", "c2", "c3", "c4", "c5", "c6", "c7", "c8"}
	for _, name := range names {
		live[name] = true
		DeclareClientTools(name, []ClientTool{notifyTool()})
	}
	// Full, and every client is connected: the newcomer is refused and
	// nobody loses their tools.
	accepted, rejected, changed := DeclareClientTools("c9", []ClientTool{notifyTool()})
	if len(accepted) != 0 || len(rejected) == 0 || changed {
		t.Fatalf("declare into a full registry = %v / %v / %v", accepted, rejected, changed)
	}
	if _, ok := clientToolOf("c1", "notify"); !ok {
		t.Fatal("a connected client lost its tools")
	}
	// One of them has gone: it is the one dropped, not the oldest.
	live["c5"] = false
	if accepted, _, changed := DeclareClientTools("c9", []ClientTool{notifyTool()}); len(accepted) != 1 || !changed {
		t.Fatalf("declare after a client left = %v / %v", accepted, changed)
	}
	if _, ok := clientToolOf("c5", "notify"); ok {
		t.Error("the disconnected client was kept")
	}
	if _, ok := clientToolOf("c1", "notify"); !ok {
		t.Error("the oldest connected client was dropped")
	}
	// An existing client can always update its own declaration.
	changedTool := notifyTool()
	changedTool.Summary = "new words"
	if _, _, changed := DeclareClientTools("c1", []ClientTool{changedTool}); !changed {
		t.Error("an existing client could not update while the registry is full")
	}
	if lines := ClientToolLines([]string{"c1"}); len(lines) != 1 || lines[0] != "notify: new words" {
		t.Errorf("ClientToolLines = %v", lines)
	}
	if lines := ClientToolLines([]string{"nobody"}); len(lines) != 0 {
		t.Errorf("lines for a client that declared nothing = %v", lines)
	}
}

// The index is read while clients connect; an entry is never half there.
func TestClientToolIndexIsConsistentWhileDeclaring(t *testing.T) {
	resetClientTools(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 300; i++ {
			DeclareClientTools("flapper", []ClientTool{notifyTool()})
			DeclareClientTools("flapper", nil)
		}
	}()
	for i := 0; i < 300; i++ {
		index := ClientToolIndex()
		if index != "" && index != "- notify: show the user a notification (flapper)\n" {
			t.Fatalf("half-built index: %q", index)
		}
		if desc := DescribeClientTools(nil); strings.Contains(desc, "Offered by ;") {
			t.Fatalf("half-built description: %q", desc)
		}
	}
	<-done
}

// A tool declared with queue is kept for a client that is not connected
// and sent when it next connects, marked with when it was made.
func TestQueuedCallsReachAClientWhenItConnects(t *testing.T) {
	resetClientTools(t)
	path := filepath.Join(t.TempDir(), "surface", "client-queue.json")
	if err := UseClientQueueFile(path); err != nil {
		t.Fatal(err)
	}
	queuing := notifyTool()
	queuing.Queue = true
	DeclareClientTools("mac", []ClientTool{queuing})
	DeclareClientTools("phone", []ClientTool{queuing})
	DeclareClientTools("wall", []ClientTool{notifyTool()}) // offers notify, does not ask for it to be kept
	hub := NewHub(NewStore(DefaultLimits(), 4))
	fake := &fakeDispatcher{hub: hub, targets: []ClientTarget{{Key: "c1", Name: "mac"}}}
	fake.answer = func(target ClientTarget, callID string) { hub.ResolveClientCall(target.Key, callID, true, "shown", "") }
	hub.SetClientDispatcher(fake)
	ctx := context.Background()
	args := map[string]interface{}{"title": "Disk is nearly full"}

	// The Mac is connected, the phone is not.
	results, err := hub.CallClients(ctx, "", "notify", args)
	if err != nil || len(results) != 2 {
		t.Fatalf("call: %v %v", results, err)
	}
	if !results[0].OK || results[0].Client != "mac" || results[0].Queued {
		t.Errorf("mac = %+v", results[0])
	}
	if results[1].Client != "phone" || !results[1].Queued || results[1].OK {
		t.Errorf("phone = %+v", results[1])
	}
	if QueuedClientCalls("phone") != 1 || QueuedClientCalls("mac") != 0 || QueuedClientCalls("wall") != 0 {
		t.Fatalf("queue: phone %d, mac %d, wall %d", QueuedClientCalls("phone"), QueuedClientCalls("mac"), QueuedClientCalls("wall"))
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("queue file: %v %v", st, err)
	}

	// Nobody connected: queued for both, and that is the whole result.
	fake.targets = nil
	results, err = hub.CallClients(ctx, "", "notify", map[string]interface{}{"title": "Second"})
	if err != nil || len(results) != 2 || !results[0].Queued || !results[1].Queued {
		t.Fatalf("nobody connected: %v %v", results, err)
	}

	// A gateway restart keeps the queue.
	clientQueue.Lock()
	clientQueue.byClient = map[string][]queuedCall{}
	clientQueue.Unlock()
	if err := UseClientQueueFile(path); err != nil {
		t.Fatal(err)
	}
	if QueuedClientCalls("phone") != 2 {
		t.Fatalf("after reload the phone has %d", QueuedClientCalls("phone"))
	}

	// The phone connects: both arrive, oldest first, marked as late.
	fake.mu.Lock()
	fake.calls = nil
	fake.mu.Unlock()
	if sent := hub.DeliverQueued(ClientTarget{Key: "c2", Name: "phone"}); sent != 2 {
		t.Fatalf("delivered %d", sent)
	}
	if len(fake.calls) != 2 || fake.calls[0].Args["title"] != "Disk is nearly full" || fake.calls[1].Args["title"] != "Second" {
		t.Fatalf("delivered calls = %+v", fake.calls)
	}
	if fake.calls[0].QueuedAt.IsZero() || fake.calls[0].ID == "" {
		t.Errorf("a queued call must carry when it was made: %+v", fake.calls[0])
	}
	if QueuedClientCalls("phone") != 0 || hub.DeliverQueued(ClientTarget{Key: "c2", Name: "phone"}) != 0 {
		t.Error("delivered calls are still queued")
	}

	// A connection that drops during delivery keeps what was not sent.
	fake.down = map[string]bool{"c3": true}
	if sent := hub.DeliverQueued(ClientTarget{Key: "c3", Name: "mac"}); sent != 0 || QueuedClientCalls("mac") != 1 {
		t.Errorf("after a failed delivery: sent %d, still queued %d", sent, QueuedClientCalls("mac"))
	}

	// Old calls are not delivered, and the queue is bounded.
	clientQueue.Lock()
	clientQueue.byClient["phone"] = []queuedCall{{Tool: "notify", Args: args, QueuedAt: time.Now().Add(-8 * 24 * time.Hour)}}
	clientQueue.Unlock()
	if QueuedClientCalls("phone") != 0 {
		t.Error("an expired call is still counted")
	}
	for i := 0; i < maxQueuedPerClient+5; i++ {
		enqueueClientCall("phone", "", "notify", args, time.Now())
	}
	if got := QueuedClientCalls("phone"); got != maxQueuedPerClient {
		t.Errorf("queue holds %d, limit is %d", got, maxQueuedPerClient)
	}

	// A one-at-a-time tool with a client there to take it queues nothing.
	speak := ClientTool{Name: "speak", Summary: "say it", Queue: true, Params: []ClientProp{{Name: "text", Kind: "text", Required: true}}}
	DeclareClientTools("mac", []ClientTool{queuing, speak})
	DeclareClientTools("phone", []ClientTool{queuing, speak})
	fake.down = nil
	fake.targets = []ClientTarget{{Key: "c1", Name: "mac"}}
	fake.answer = func(target ClientTarget, callID string) { hub.ResolveClientCall(target.Key, callID, true, "said", "") }
	takeQueuedCalls("phone", time.Now())
	if results, err := hub.CallClients(ctx, "", "speak", map[string]interface{}{"text": "hi"}); err != nil || len(results) != 1 || results[0].Queued {
		t.Errorf("speak: %v %v", results, err)
	}
	if QueuedClientCalls("phone") != 0 {
		t.Error("a call that one connected client took was also queued for another")
	}
}

// A client the gateway still counts as connected but that does not answer
// (a suspended phone) gets the call again when it next connects, under the
// same call id, so a client that did act on it can skip the repeat.
func TestACallNobodyAnsweredIsKept(t *testing.T) {
	resetClientTools(t)
	old := ClientCallTimeout
	ClientCallTimeout = 30 * time.Millisecond
	t.Cleanup(func() { ClientCallTimeout = old })

	queuing := notifyTool()
	queuing.Queue = true
	DeclareClientTools("mac", []ClientTool{queuing})
	DeclareClientTools("phone", []ClientTool{queuing})
	DeclareClientTools("wall", []ClientTool{notifyTool()})
	hub := NewHub(NewStore(DefaultLimits(), 4))
	fake := &fakeDispatcher{hub: hub, targets: []ClientTarget{
		{Key: "c1", Name: "mac"}, {Key: "c2", Name: "phone"}, {Key: "c3", Name: "wall"},
	}}
	fake.answer = func(target ClientTarget, callID string) {
		if target.Name == "mac" {
			hub.ResolveClientCall(target.Key, callID, true, "shown", "")
		}
	}
	hub.SetClientDispatcher(fake)

	results, err := hub.CallClients(context.Background(), "", "notify", map[string]interface{}{"title": "Disk is nearly full"})
	if err != nil || len(results) != 3 {
		t.Fatalf("call: %v %v", results, err)
	}
	byClient := map[string]ClientCallResult{}
	for _, r := range results {
		byClient[r.Client] = r
	}
	if !byClient["mac"].OK || byClient["mac"].Queued {
		t.Errorf("mac = %+v", byClient["mac"])
	}
	if !byClient["phone"].Queued || byClient["phone"].Error != "" {
		t.Errorf("a silent client that asked for queueing must be queued: %+v", byClient["phone"])
	}
	if byClient["wall"].Queued || byClient["wall"].Error != "no answer" {
		t.Errorf("a silent client that did not ask stays a failure: %+v", byClient["wall"])
	}
	if QueuedClientCalls("phone") != 1 || QueuedClientCalls("mac") != 0 || QueuedClientCalls("wall") != 0 {
		t.Fatalf("queue: phone %d, mac %d, wall %d", QueuedClientCalls("phone"), QueuedClientCalls("mac"), QueuedClientCalls("wall"))
	}

	// The id the phone was first sent is the id it gets again.
	fake.mu.Lock()
	sentBefore := append([]OutgoingCall(nil), fake.calls...)
	fake.calls = nil
	fake.mu.Unlock()
	if sent := hub.DeliverQueued(ClientTarget{Key: "c4", Name: "phone"}); sent != 1 {
		t.Fatalf("delivered %d", sent)
	}
	again := fake.calls[0]
	found := false
	for _, c := range sentBefore {
		if c.ID == again.ID {
			found = true
		}
	}
	if !found || again.QueuedAt.IsZero() {
		t.Errorf("the repeat must reuse the first id and say when it was made: %+v (first round %+v)", again, sentBefore)
	}

	// A connection that closes before answering is kept the same way.
	fake.answer = func(target ClientTarget, callID string) {
		if target.Name == "phone" {
			hub.FailClientCalls(target.Key)
			return
		}
		hub.ResolveClientCall(target.Key, callID, true, "shown", "")
	}
	results, err = hub.CallClients(context.Background(), "", "notify", map[string]interface{}{"title": "Second"})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range results {
		if r.Client == "phone" && !r.Queued {
			t.Errorf("phone after a disconnect = %+v", r)
		}
	}
	if QueuedClientCalls("phone") != 1 {
		t.Errorf("phone has %d queued", QueuedClientCalls("phone"))
	}
}

// Saving drops what has expired for every client, not only the one touched.
func TestSavingTheQueueDropsExpiredCalls(t *testing.T) {
	resetClientTools(t)
	args := map[string]interface{}{"title": "x"}
	clientQueue.Lock()
	clientQueue.byClient["gone"] = []queuedCall{{Tool: "notify", Args: args, QueuedAt: time.Now().Add(-8 * 24 * time.Hour)}}
	clientQueue.Unlock()
	enqueueClientCall("phone", "", "notify", args, time.Now())
	clientQueue.Lock()
	_, kept := clientQueue.byClient["gone"]
	clientQueue.Unlock()
	if kept {
		t.Error("an expired client's calls were kept")
	}
}
