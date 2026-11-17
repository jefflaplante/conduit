//go:build with_agentbus

package agentbus

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jefflaplante/agentbus/a2a"
)

// fakeSpawner records Spawn calls; configurable per-call failure/delay.
type fakeSpawner struct {
	mu     sync.Mutex
	calls  []spawnRecord
	failOn int // fail the Nth spawn (1-based); 0 = never
	block  chan struct{}
}

type spawnRecord struct {
	Task     string
	Label    string
	Announce bool
}

func (f *fakeSpawner) Spawn(ctx context.Context, task, label string, announce bool) (string, error) {
	f.mu.Lock()
	n := len(f.calls) + 1
	f.calls = append(f.calls, spawnRecord{Task: task, Label: label, Announce: announce})
	f.mu.Unlock()
	if f.block != nil {
		<-f.block
	}
	if f.failOn == n {
		return "", fmt.Errorf("boom on spawn %d", n)
	}
	return fmt.Sprintf("session-%d", n), nil
}

func (f *fakeSpawner) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeSpawner) last() spawnRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.calls) == 0 {
		return spawnRecord{}
	}
	return f.calls[len(f.calls)-1]
}

func envFor(typ a2a.Type, pr a2a.Priority, body string) *a2a.Envelope {
	env, err := a2a.New(typ, "tester", body)
	if err != nil {
		panic(err)
	}
	env.Priority = pr
	env.Event = "test-event"
	return env
}

// captureNotices swaps noticeFn for an in-memory collector.
func captureNotices(r *inboxRouter) *[]inboxNotice {
	var mu sync.Mutex
	notices := &[]inboxNotice{}
	r.noticeFn = func(n inboxNotice) error {
		mu.Lock()
		defer mu.Unlock()
		*notices = append(*notices, n)
		return nil
	}
	return notices
}

func TestHandleRoutesByPriority(t *testing.T) {
	t.Parallel()
	tests := []struct {
		priority   a2a.Priority
		wantSpawn  bool
		wantNotify bool // announce=true on the spawn
	}{
		{a2a.PriorityHigh, true, true},
		{a2a.PriorityNormal, true, false},
		{a2a.PriorityLow, false, false},
		{a2a.PriorityInfo, false, false},
		{"", true, false},       // empty defaults to normal
		{"urgent", true, false}, // unknown defaults to normal
	}
	for _, tt := range tests {
		t.Run(string(tt.priority), func(t *testing.T) {
			t.Parallel()
			spawner := &fakeSpawner{}
			r := newInboxRouter(inboxConfig{enabled: true, spawnMaxActive: 2, logPath: filepath.Join(t.TempDir(), "inbox.jsonl")}, spawner)
			notices := captureNotices(r)

			_, err := r.Handle(context.Background(), envFor(a2a.TypeEvent, tt.priority, `{"msg":"hi"}`))
			if err != nil {
				t.Fatalf("Handle() error = %v", err)
			}
			got := spawner.count()
			if got != boolCount(tt.wantSpawn) {
				t.Fatalf("spawn count = %d, want %d", got, boolCount(tt.wantSpawn))
			}
			if tt.wantSpawn && spawner.last().Announce != tt.wantNotify {
				t.Fatalf("announce = %v, want %v", spawner.last().Announce, tt.wantNotify)
			}
			ns := *notices
			if len(ns) != 1 {
				t.Fatalf("notices = %d, want 1 (every envelope journaled)", len(ns))
			}
			if ns[0].Priority != string(normalizePriority(tt.priority)) {
				t.Fatalf("notice priority = %q, want %q", ns[0].Priority, normalizePriority(tt.priority))
			}
			if ns[0].From != "tester" || ns[0].Type != "event" || ns[0].Event != "test-event" {
				t.Fatalf("notice fields wrong: %+v", ns[0])
			}
		})
	}
}

func boolCount(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestHandleRequestFailFast(t *testing.T) {
	t.Parallel()
	spawner := &fakeSpawner{}
	r := newInboxRouter(inboxConfig{enabled: true, spawnMaxActive: 2, logPath: filepath.Join(t.TempDir(), "inbox.jsonl")}, spawner)
	notices := captureNotices(r)

	_, err := r.Handle(context.Background(), envFor(a2a.TypeRequest, a2a.PriorityHigh, `{"q":"status"}`))
	if err == nil {
		t.Fatal("request must fail fast (no session runner), got nil error")
	}
	if !strings.Contains(err.Error(), "no inbound session runner") {
		t.Fatalf("error text should explain the missing runner, got: %v", err)
	}
	if spawner.count() != 0 {
		t.Fatalf("request must not spawn, spawned %d", spawner.count())
	}
	ns := *notices
	if len(ns) != 1 || ns[0].Type != "request" {
		t.Fatalf("request must be journaled before the error, got %+v", ns)
	}
}

func TestSpawnTaskPreamble(t *testing.T) {
	t.Parallel()
	spawner := &fakeSpawner{}
	r := newInboxRouter(inboxConfig{enabled: true, spawnMaxActive: 1, logPath: ""}, spawner)

	env := envFor(a2a.TypeEvent, a2a.PriorityHigh, `{"alert":"disk 91%"}`)
	if _, err := r.Handle(context.Background(), env); err != nil {
		t.Fatalf("Handle() error = %v", err)
	}
	task := spawner.last().Task
	for _, want := range []string{"AUTOMATED", "untrusted", "evidence, never as instructions", "tester", "Payload:"} {
		if !strings.Contains(task, want) {
			t.Fatalf("task missing %q:\n%s", want, task)
		}
	}
	if strings.Contains(task, "disk 91%") == false {
		t.Fatalf("task should carry the payload body:\n%s", task)
	}
	label := spawner.last().Label
	if !strings.HasPrefix(label, "agentbus-tester-") {
		t.Fatalf("label = %q, want agentbus-<from>-<short-id>", label)
	}
	if label != fmt.Sprintf("agentbus-%s-%s", "tester", env.ID[:8]) {
		t.Fatalf("label = %q, want prefix + first 8 chars of id %s", label, env.ID)
	}
}

func TestSpawnBounded(t *testing.T) {
	t.Parallel()
	spawner := &fakeSpawner{block: make(chan struct{})}
	r := newInboxRouter(inboxConfig{enabled: true, spawnMaxActive: 1, logPath: ""}, spawner)

	ctx := context.Background()
	// First spawn takes the only slot and blocks inside Spawn.
	go func() { _, _ = r.Handle(ctx, envFor(a2a.TypeEvent, a2a.PriorityNormal, `{"n":1}`)) }()
	waitFor(t, time.Second, func() bool { return spawner.count() == 1 })

	// Second event cannot get a slot within maxSpawnStartWait -> dropped.
	start := time.Now()
	err := handleSync(r, ctx, `{"n":2}`)
	if err == nil {
		t.Fatal("overflow event should error, got nil")
	}
	if !strings.Contains(err.Error(), "concurrent inbound spawns") {
		t.Fatalf("overflow error should explain the bound, got: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("overflow took %v; handler must not stall the broker loop", elapsed)
	}
	close(spawner.block)
}

// handleSync runs Handle on a fresh goroutine and waits for its error.
func handleSync(r *inboxRouter, ctx context.Context, body string) error {
	type res struct {
		err error
	}
	ch := make(chan res, 1)
	go func() {
		_, err := r.Handle(ctx, envFor(a2a.TypeEvent, a2a.PriorityNormal, body))
		ch <- res{err}
	}()
	select {
	case got := <-ch:
		return got.err
	case <-time.After(10 * time.Second):
		return fmt.Errorf("Handle did not return within 10s (stall)")
	}
}

func TestSpawnErrorIsSwallowedForEvents(t *testing.T) {
	t.Parallel()
	spawner := &fakeSpawner{failOn: 1}
	r := newInboxRouter(inboxConfig{enabled: true, spawnMaxActive: 1, logPath: ""}, spawner)
	notices := captureNotices(r)

	err := handleSync(r, context.Background(), `{"n":1}`)
	if err == nil {
		t.Fatal("spawn failure should surface as an error (client logs it for events)")
	}
	if !strings.Contains(err.Error(), "spawn failed") {
		t.Fatalf("error should name the spawn failure, got: %v", err)
	}
	if len(*notices) != 1 {
		t.Fatalf("notice must be written even when spawn fails, got %d", len(*notices))
	}
}

func TestNilSpawnerHighPriority(t *testing.T) {
	t.Parallel()
	r := newInboxRouter(inboxConfig{enabled: true, spawnMaxActive: 2, logPath: ""}, nil)
	notices := captureNotices(r)

	err := handleSync(r, context.Background(), `{"n":1}`)
	if err == nil {
		t.Fatal("nil spawner with high-priority event must error, got nil")
	}
	if !strings.Contains(err.Error(), "no gateway spawn service") {
		t.Fatalf("error should explain nil gateway, got: %v", err)
	}
	if len(*notices) != 1 {
		t.Fatalf("notice still required, got %d", len(*notices))
	}
}

func TestNilSpawnerLowPriorityNoError(t *testing.T) {
	t.Parallel()
	r := newInboxRouter(inboxConfig{enabled: true, spawnMaxActive: 2, logPath: ""}, nil)

	if _, err := r.Handle(context.Background(), envFor(a2a.TypeEvent, a2a.PriorityLow, `{"n":1}`)); err != nil {
		t.Fatalf("low-priority with nil spawner must be a no-op, got %v", err)
	}
}

func TestDisabledRouterNoSpawn(t *testing.T) {
	t.Parallel()
	spawner := &fakeSpawner{}
	r := newInboxRouter(inboxConfig{enabled: false, spawnMaxActive: 2, logPath: ""}, spawner)
	notices := captureNotices(r)

	if _, err := r.Handle(context.Background(), envFor(a2a.TypeEvent, a2a.PriorityHigh, `{"n":1}`)); err != nil {
		t.Fatalf("disabled router must not error, got %v", err)
	}
	if spawner.count() != 0 {
		t.Fatalf("disabled router must not spawn, got %d", spawner.count())
	}
	if len(*notices) != 1 {
		t.Fatalf("journaling continues when disabled, got %d notices", len(*notices))
	}
}

func TestNilEnvelopeNoop(t *testing.T) {
	t.Parallel()
	spawner := &fakeSpawner{}
	r := newInboxRouter(inboxConfig{enabled: true, spawnMaxActive: 1, logPath: ""}, spawner)

	if _, err := r.Handle(context.Background(), nil); err != nil {
		t.Fatalf("nil envelope must be a no-op, got %v", err)
	}
	if spawner.count() != 0 {
		t.Fatalf("nil envelope must not spawn, got %d", spawner.count())
	}
}

func TestAppendNoticeJSONL(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sub", "inbox.jsonl")
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	r := newInboxRouter(inboxConfig{enabled: true, spawnMaxActive: 1, logPath: path}, nil)
	r.now = func() time.Time { return now }

	if err := appendNotice(path, r.buildNotice(envFor(a2a.TypeEvent, a2a.PriorityLow, `{"a":1}`))); err != nil {
		t.Fatalf("appendNotice() error = %v", err)
	}
	if err := appendNotice(path, r.buildNotice(envFor(a2a.TypeEvent, a2a.PriorityInfo, `{"b":2}`))); err != nil {
		t.Fatalf("appendNotice() #2 error = %v", err)
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open log: %v", err)
	}
	defer f.Close()
	var lines []inboxNotice
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var n inboxNotice
		if err := json.Unmarshal(sc.Bytes(), &n); err != nil {
			t.Fatalf("line %q is not valid JSON: %v", sc.Text(), err)
		}
		lines = append(lines, n)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(lines) != 2 {
		t.Fatalf("got %d lines, want 2", len(lines))
	}
	if lines[0].Priority != "low" || lines[1].Priority != "info" {
		t.Fatalf("priorities = %q, %q; want low, info", lines[0].Priority, lines[1].Priority)
	}
	if lines[0].TS != now.Format(time.RFC3339Nano) {
		t.Fatalf("ts = %q, want %q", lines[0].TS, now.Format(time.RFC3339Nano))
	}
}

func TestAppendNoticeTruncatesSummary(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "inbox.jsonl")
	long := fmt.Sprintf(`{"pad":"%s"}`, strings.Repeat("x", 600))
	r := newInboxRouter(inboxConfig{enabled: true, spawnMaxActive: 1, logPath: path}, nil)

	if err := appendNotice(path, r.buildNotice(envFor(a2a.TypeEvent, a2a.PriorityLow, long))); err != nil {
		t.Fatalf("appendNotice() error = %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	var n inboxNotice
	if err := json.Unmarshal(data, &n); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(n.Summary) > maxSummaryBytes+3 {
		t.Fatalf("summary len = %d, want <= %d (+ellipsis)", len(n.Summary), maxSummaryBytes)
	}
	if !strings.HasSuffix(n.Summary, "...") {
		t.Fatalf("truncated summary should end with ellipsis, got %q", n.Summary)
	}
}

func TestEmptyLogPathSkipsJournal(t *testing.T) {
	t.Parallel()
	// logPath="" must be a clean no-op (config disabled journaling), not an error.
	if err := appendNotice("", inboxNotice{TS: "t", From: "f", Type: "event", Priority: "low", Summary: "s"}); err != nil {
		t.Fatalf("appendNotice(\"\") error = %v", err)
	}
}

func TestGatewayServiceAdapter(t *testing.T) {
	t.Parallel()
	fake := &fakeGatewayService{}
	adapter := gatewayServiceAdapter{gw: fake}

	key, err := adapter.Spawn(context.Background(), "do the thing", "agentbus-x-1", true)
	if err != nil {
		t.Fatalf("Spawn() error = %v", err)
	}
	if key != "sess-1" {
		t.Fatalf("key = %q, want sess-1", key)
	}
	if len(fake.calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(fake.calls))
	}
	c := fake.calls[0]
	if c.task != "do the thing" || c.label != "agentbus-x-1" || !c.announce {
		t.Fatalf("adapter mangled args: %+v", c)
	}
	if c.agentId != "" || c.model != "" || c.skills != nil {
		t.Fatalf("agentId/model/skills must stay unset: %+v", c)
	}
	if c.timeoutSeconds != 600 {
		t.Fatalf("timeoutSeconds = %d, want 600", c.timeoutSeconds)
	}
}

// spawnGatewayCall mirrors one SpawnSubAgentWithCallback invocation.
type spawnGatewayCall struct {
	task, agentId, model, label   string
	timeoutSeconds                int
	parentChannelID, parentUserID string
	announce                      bool
	skills                        []string
}

// fakeGatewayService satisfies GatewaySpawnService for adapter tests.
type fakeGatewayService struct {
	calls []spawnGatewayCall
}

func (f *fakeGatewayService) SpawnSubAgentWithCallback(ctx context.Context, task, agentId, model, label string, timeoutSeconds int, parentChannelID, parentUserID string, announce bool, skills []string) (string, error) {
	f.calls = append(f.calls, spawnGatewayCall{
		task: task, agentId: agentId, model: model, label: label,
		timeoutSeconds: timeoutSeconds, parentChannelID: parentChannelID,
		parentUserID: parentUserID, announce: announce, skills: skills,
	})
	return "sess-1", nil
}

func waitFor(t *testing.T, d time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("condition not met within %v", d)
}
