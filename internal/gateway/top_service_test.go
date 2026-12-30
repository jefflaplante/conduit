package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/principal"
	"conduit/internal/top"
)

// A running turn is in the snapshot with its state and request; the stop
// asked over the control socket names it, and a second one finds nothing.
func TestTopShowsAndStopsATurn(t *testing.T) {
	gw, store, p := newTurnTestGateway(t)
	sess, _ := store.GetOrCreateSession("42", "telegram")
	path := filepath.Join(controlDir(t), "conduit.pid"+ControlSocketSuffix)
	gw.SetControlSocket(path)
	gw.startControlSocket()
	defer gw.stopControlSocket(context.Background())
	p.hold(1)
	done := make(chan struct{})
	go func() { defer close(done); gw.handleIncomingMessage(context.Background(), tgMsg("count to ten")) }()
	waitEntered(t, p, 1)

	read := func() top.Snapshot {
		a := controlAsk(t, path, `{"op":"top.snapshot"}`)
		var s top.Snapshot
		if err := json.Unmarshal(a.Body, &s); a.Status != http.StatusOK || err != nil {
			t.Fatalf("snapshot: %d %v %s", a.Status, err, a.Body)
		}
		return s
	}
	s := read()
	if len(s.Turns) != 1 {
		t.Fatalf("turns: %+v", s.Turns)
	}
	tn := s.Turns[0]
	if tn.Session != sess.Key || tn.Name != "Telegram" || tn.Kind != "chat" || tn.Request != "count to ten" || tn.State != top.StateReading || tn.ID == "" {
		t.Fatalf("turn: %+v", tn)
	}

	stop := func(session, turn string) ControlAnswer {
		raw, _ := json.Marshal(ControlRequest{Op: ControlOpTopStop, Session: session, Turn: turn})
		return controlAsk(t, path, string(raw))
	}
	if a := stop(sess.Key, ""); a.Status != http.StatusBadRequest {
		t.Fatalf("no turn named: %d", a.Status)
	}
	if a := stop(sess.Key, "another"); a.Status != http.StatusConflict {
		t.Fatalf("another turn: %d %s", a.Status, a.Body)
	}
	if !gw.turns().Busy(sess.Key) {
		t.Fatal("a stop that named another turn hit this one")
	}
	if a := stop(sess.Key, tn.ID); a.Status != http.StatusOK {
		t.Fatalf("stop: %d %s", a.Status, a.Body)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("not stopped")
	}
	if a := stop(sess.Key, tn.ID); a.Status != http.StatusConflict {
		t.Fatalf("second stop: %d", a.Status)
	}
	s = read()
	if len(s.Turns) != 0 || len(s.Finished) != 1 || s.Finished[0].State != top.StateStopped {
		t.Fatalf("after: %+v %+v", s.Turns, s.Finished)
	}
}

// A member's turn is there without what it is about.
func TestTopHidesMembersTurns(t *testing.T) {
	gw, _, _ := newTurnTestGateway(t)
	rex, _ := principal.Member("m_rex")
	v := gw.topTurn(liveTurnView{ID: "x", Principal: rex,
		TurnSnapshot: TurnSnapshot{SessionKey: "telegram_7", Preview: "private words", Kind: TurnKindInteractive}})
	if !v.Private || v.Request != "" || v.Name != "(member)" || v.Steps != nil {
		t.Fatalf("%+v", v)
	}
}

// Only local OpenAI-compatible providers are asked, with the admin key
// when there is one.
func TestTopServers(t *testing.T) {
	gw, _, _ := newTurnTestGateway(t)
	cfg := *gw.config
	cfg.AI.Providers = []config.ProviderConfig{
		{Name: "studio", Type: "openai", BaseURL: "http://127.0.0.1:8000/v1", APIKey: "sub", AdminAPIKey: "main"},
		{Name: "studio2", Type: "openai", BaseURL: "http://192.168.0.9:8000/v1", APIKey: "one"},
		{Name: "cloud", Type: "openai", BaseURL: "https://api.example.com/v1", APIKey: "c"},
		{Name: "claude", Type: "anthropic", APIKey: "a"},
	}
	gw.config = &cfg
	got := gw.topServers()
	if len(got) != 2 || got[0].Key != "main" || got[1].Key != "one" {
		t.Fatalf("%+v", got)
	}
}

func TestStopTurnGone(t *testing.T) {
	gw, _, _ := newTurnTestGateway(t)
	if _, err := gw.turns().StopTurn("nobody", "", "x"); !errors.Is(err, errTurnGone) {
		t.Fatal(err)
	}
}
