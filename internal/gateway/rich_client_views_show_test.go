package gateway

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// showHarness is the views harness with one saved canvas view ("energy"),
// one tile view ("water"), a session the owner may see, and canvas ops
// delivered to the connections watching a session, as in production.
type showHarness struct {
	*pagesHarness
	session string
}

func newShowHarness(t *testing.T) *showHarness {
	t.Helper()
	ph := newViewsHarness(t)
	ph.hub.SetDeliverer(ph.gw.deliverSurfaceOp)
	sess, err := ph.gw.sessions.GetOrCreateSessionByKey("ws_views_a", "user1", "ws_test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ph.hub.Apply("draft", &surface.Op{Op: surface.OpCanvasSet, Canvas: &surface.Canvas{Title: "Energy", Root: energyCanvas()}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ph.hub.SaveCanvasView("draft", surface.ViewInput{Name: "energy"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ph.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "water",
		Root: surface.Node{"type": "metric", "id": "now", "label": "Now", "value": "1"}}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ph.hub.SaveTileView("water", surface.ViewInput{Name: "water"}); err != nil {
		t.Fatal(err)
	}
	return &showHarness{pagesHarness: ph, session: sess.Key}
}

// viewer connects an owner client with surface.views.v1 and drops what the
// harness setup sent it.
func (h *showHarness) viewer(id string) *Client {
	c := h.connect(id, true)
	c.setViewsCapable(true)
	for len(c.Send) > 0 {
		<-c.Send
	}
	return c
}

// frameJSON is a sent frame without its own id and timestamp, so it can be
// compared exactly.
func frameJSON(t *testing.T, data []byte) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	delete(m, "id")
	delete(m, "timestamp")
	return m
}

func sameFrame(t *testing.T, what string, got map[string]interface{}, want string) {
	t.Helper()
	var w map[string]interface{}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	g, _ := json.Marshal(got)
	ws, _ := json.Marshal(w)
	if string(g) != string(ws) {
		t.Fatalf("%s:\n got %s\nwant %s", what, g, ws)
	}
}

// Every refusal is one error_response with the request id echoed and the
// session key as sent; only view_not_found and view_not_shown are followed
// by a fresh surface_views. A refused show changes no canvas.
func TestViewShowErrorCodes(t *testing.T) {
	h := newShowHarness(t)
	missing := "ws_views_missing"
	cases := []struct {
		name     string
		client   func() *Client
		msg      protocol.SurfaceViewShow
		code     string
		echoID   bool
		listNext bool
	}{
		{"no capability", func() *Client { return h.connect("plain", true) },
			protocol.SurfaceViewShow{RequestID: "vs_1", Name: "energy", SessionKey: h.session}, "views_not_allowed", true, false},
		{"automation token", func() *Client {
			c := h.connect("script", true)
			c.Owner = false
			c.setViewsCapable(false)
			return c
		}, protocol.SurfaceViewShow{RequestID: "vs_2", Name: "energy", SessionKey: h.session}, "views_not_allowed", true, false},
		{"malformed name", func() *Client { return h.viewer("v1") },
			protocol.SurfaceViewShow{RequestID: "vs_3", Name: "Not A Name", SessionKey: h.session}, "invalid_request", true, false},
		{"malformed request id", func() *Client { return h.viewer("v2") },
			protocol.SurfaceViewShow{RequestID: "bad id!", Name: "energy", SessionKey: h.session}, "invalid_request", false, false},
		{"request id too long", func() *Client { return h.viewer("v3") },
			protocol.SurfaceViewShow{RequestID: strings.Repeat("a", 65), Name: "energy", SessionKey: h.session}, "invalid_request", false, false},
		{"no session key", func() *Client { return h.viewer("v4") },
			protocol.SurfaceViewShow{RequestID: "vs_4", Name: "energy"}, "no_session", true, false},
		{"unknown session", func() *Client { return h.viewer("v5") },
			protocol.SurfaceViewShow{RequestID: "vs_5", Name: "energy", SessionKey: missing}, "forbidden", true, false},
		{"another user's session", func() *Client {
			c := h.viewer("v6")
			c.Owner = false
			c.UserID = "user2"
			return c
		}, protocol.SurfaceViewShow{RequestID: "vs_6", Name: "energy", SessionKey: h.session}, "forbidden", true, false},
		{"unknown view", func() *Client { return h.viewer("v7") },
			protocol.SurfaceViewShow{RequestID: "vs_7", Name: "ghost", SessionKey: h.session}, "view_not_found", true, true},
		{"tile view", func() *Client { return h.viewer("v8") },
			protocol.SurfaceViewShow{RequestID: "vs_8", Name: "water", SessionKey: h.session}, "view_not_found", true, true},
		{"watch limit", func() *Client {
			c := h.viewer("v9")
			for i := 0; i < maxWatchedSessions; i++ {
				c.Watch(fmt.Sprintf("ws_other_%d", i))
			}
			return c
		}, protocol.SurfaceViewShow{RequestID: "vs_9", Name: "energy", SessionKey: h.session}, "view_not_shown", true, true},
	}
	for _, tc := range cases {
		c := tc.client()
		before := h.hub.Store().Snapshot(h.session).Rev
		h.gw.handleSurfaceViewShow(c, &tc.msg)
		m := frameJSON(t, rawFrame(t, c))
		want := map[string]interface{}{"type": "error_response", "code": tc.code}
		if tc.msg.SessionKey != "" {
			want["session_key"] = tc.msg.SessionKey
		}
		if tc.echoID {
			want["request_id"] = tc.msg.RequestID
		}
		want["message"] = m["message"]
		wb, _ := json.Marshal(want)
		sameFrame(t, tc.name, m, string(wb))
		if tc.listNext {
			if n := drainClientMessage(t, c); n["type"] != "surface_views" {
				t.Fatalf("%s: not followed by the list: %v", tc.name, n)
			}
		}
		noViewFrame(t, c, tc.name)
		if after := h.hub.Store().Snapshot(h.session).Rev; after != before {
			t.Fatalf("%s: a refused show changed the canvas (rev %d -> %d)", tc.name, before, after)
		}
	}
	// The watch limit refuses instead of forgetting a session the client
	// has open.
	if c := h.gw.ws.Clients["v9"]; c.Watches(h.session) || !c.Watches("ws_other_0") {
		t.Fatalf("watch limit changed the watched sessions: %v", c.WatchedSessions())
	}
}

// An empty session_key is refused even when the connection has an active
// session: the view is not shown there.
func TestViewShowNoFallbackToActiveSession(t *testing.T) {
	h := newShowHarness(t)
	c := h.viewer("v")
	c.SetSessionKey(h.session)
	before := h.hub.Store().Snapshot(h.session).Rev
	h.gw.handleSurfaceViewShow(c, &protocol.SurfaceViewShow{RequestID: "vs_1", Name: "energy"})
	sameFrame(t, "empty key", frameJSON(t, rawFrame(t, c)),
		`{"type":"error_response","code":"no_session","message":"A session key is required to show a view","request_id":"vs_1"}`)
	noViewFrame(t, c, "empty key")
	if h.hub.Store().Snapshot(h.session).Rev != before {
		t.Fatal("the active session's canvas changed")
	}
}

// A connection that was not watching the session is made to watch it,
// gets the canvas.set and then surface_view_shown with its request id. A
// legacy client watching the session gets the same canvas.set bytes and
// nothing else. Nothing reaches the transcript: no turn runs.
func TestViewShowReplyFollowsCanvas(t *testing.T) {
	h := newShowHarness(t)
	legacy := h.connect("legacy", false)
	legacy.SetSessionKey(h.session)
	c := h.viewer("v")
	if c.Watches(h.session) {
		t.Fatal("precondition: the viewer already watches the session")
	}
	h.gw.handleSurfaceViewShow(c, &protocol.SurfaceViewShow{RequestID: "vs_1", Name: "energy", SessionKey: h.session})

	setRaw := rawFrame(t, c)
	set := frameJSON(t, setRaw)
	op, _ := set["op"].(string)
	if set["type"] != "surface_op" || set["session_key"] != h.session || op != "canvas.set" {
		t.Fatalf("first frame = %v", set)
	}
	sameFrame(t, "reply", frameJSON(t, rawFrame(t, c)),
		`{"type":"surface_view_shown","request_id":"vs_1","name":"energy","session_key":"`+h.session+`"}`)
	noViewFrame(t, c, "after the reply")
	if !c.Watches(h.session) {
		t.Fatal("the requester does not watch the session")
	}
	if snap := h.hub.Store().Snapshot(h.session); snap.Canvas == nil || snap.Canvas.Title != "Energy" {
		t.Fatalf("canvas after show = %+v", snap.Canvas)
	}

	if got := rawFrame(t, legacy); string(got) != string(setRaw) {
		t.Fatalf("legacy canvas.set:\n got %s\nwant %s", got, setRaw)
	}
	noViewFrame(t, legacy, "legacy after show")
	if msgs, err := h.gw.sessions.GetMessages(h.session, 10); err != nil || len(msgs) != 0 {
		t.Fatalf("messages after opening a view: %d, %v", len(msgs), err)
	}

	// Without a request id the reply has none.
	h.gw.handleSurfaceViewShow(c, &protocol.SurfaceViewShow{Name: "energy", SessionKey: h.session})
	rawFrame(t, c)
	sameFrame(t, "reply without id", frameJSON(t, rawFrame(t, c)),
		`{"type":"surface_view_shown","name":"energy","session_key":"`+h.session+`"}`)
	rawFrame(t, legacy)
}

// Errors of other surface frames are unchanged: no request_id key.
func TestSurfaceErrorFramesUnchanged(t *testing.T) {
	h := newShowHarness(t)
	legacy := h.connect("legacy", false)
	h.gw.handleSurfaceSync(legacy, &protocol.SurfaceSync{SessionKey: "ws_views_missing"})
	got := rawFrame(t, legacy)
	var head struct {
		ID        string          `json:"id"`
		Timestamp json.RawMessage `json:"timestamp"`
	}
	if err := json.Unmarshal(got, &head); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf(`{"type":"error_response","id":%q,"timestamp":%s,"session_key":"ws_views_missing","code":"forbidden","message":"This token cannot access that session"}`,
		head.ID, head.Timestamp)
	if string(got) != want {
		t.Fatalf("error frame:\n got %s\nwant %s", got, want)
	}
}
