package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"conduit/internal/auth"
	"conduit/internal/config"
	"conduit/internal/middleware"
	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// age makes every tile's last draw d old, so a redraw does not find it
// fresh.
func (h *pluginTileHarness) age(d time.Duration) {
	ts := &h.gw.pluginTiles
	ts.mu.Lock()
	defer ts.mu.Unlock()
	for id, st := range ts.state {
		st.at = st.at.Add(-d)
		ts.state[id] = st
	}
}

func (h *pluginTileHarness) refresh(c *Client, page, plugin string) map[string]interface{} {
	h.t.Helper()
	drain(c)
	h.gw.handleSurfaceRefresh(context.Background(), c, &protocol.SurfaceRefresh{
		Scope: "home", Page: page, Plugin: plugin, RequestID: "r1",
	})
	res := nextOfType(h.t, c, string(protocol.TypeSurfaceRefreshed))
	if res["request_id"] != "r1" {
		h.t.Fatalf("answer = %v", res)
	}
	return res
}

func wantRefreshed(t *testing.T, res map[string]interface{}, drawn, fresh int) {
	t.Helper()
	ok, _ := res["ok"].(bool)
	d, _ := res["drawn"].(float64)
	f, _ := res["fresh"].(float64)
	if !ok || int(d) != drawn || int(f) != fresh {
		t.Fatalf("refreshed = %v, want ok with %d drawn and %d fresh", res, drawn, fresh)
	}
}

// A refresh draws the tile with what the plugin holds now, without
// waiting for the tick; a tile drawn a moment ago is left alone.
func TestSurfaceRefreshRedrawsPluginTiles(t *testing.T) {
	h := newPluginTileHarness(t, []string{"today"}, nil)
	h.writeTasks("t9 Buy milk\n") // changed outside the gateway

	// Just drawn by the harness: fresh, the plugin is not run again.
	wantRefreshed(t, h.refresh(h.owner, "", ""), 0, 1)
	if h.titles() != "Water plants,Call Rex" {
		t.Fatalf("a fresh tile was drawn again: %q", h.titles())
	}

	h.age(time.Minute)
	wantRefreshed(t, h.refresh(h.owner, "", ""), 1, 0)
	if h.titles() != "Buy milk" {
		t.Fatalf("after the refresh the tile shows %q", h.titles())
	}
}

// A page narrows a refresh to the tiles on it, a plugin to its own.
func TestSurfaceRefreshScope(t *testing.T) {
	h := newPluginTileHarness(t, []string{"today"}, nil)
	if _, _, err := h.hub.SetHomePage("", "Energy", 0); err != nil {
		t.Fatal(err)
	}
	pages, err := h.hub.HomePages()
	if err != nil || len(pages) != 2 {
		t.Fatalf("pages = %v, %v", pages, err)
	}
	first, other := pages[0].ID, pages[1].ID

	h.age(time.Minute)
	wantRefreshed(t, h.refresh(h.owner, other, ""), 0, 0)
	wantRefreshed(t, h.refresh(h.owner, first, ""), 1, 0)

	h.age(time.Minute)
	wantRefreshed(t, h.refresh(h.owner, "", "nosuch"), 0, 0)
	wantRefreshed(t, h.refresh(h.owner, "", "acme"), 1, 0)

	// The tile moved: it is drawn with its new page. (A new bucket: this
	// test asks more often than one connection may.)
	h.gw.pluginRedraw = pluginRedrawState{}
	if _, err := h.hub.PlaceHome(surface.Placement{ID: acmeToday, Page: other, ByUser: true}); err != nil {
		t.Fatal(err)
	}
	h.age(time.Minute)
	wantRefreshed(t, h.refresh(h.owner, first, ""), 0, 0)
	wantRefreshed(t, h.refresh(h.owner, other, ""), 1, 0)
}

// A tile whose view fails is named in the answer.
func TestSurfaceRefreshNamesFailedTiles(t *testing.T) {
	h := newPluginTileHarness(t, []string{"today", "broken"}, nil)
	h.age(time.Minute)
	res := h.refresh(h.owner, "", "")
	wantRefreshed(t, res, 2, 0)
	failed, _ := res["failed"].([]interface{})
	if len(failed) != 1 || failed[0] != "plugin.acme.broken" {
		t.Fatalf("failed = %v", res["failed"])
	}
}

// Only the owner's home connections may refresh, a malformed frame is
// refused, and a connection that keeps asking is told to wait.
func TestSurfaceRefreshRefusals(t *testing.T) {
	h := newPluginTileHarness(t, []string{"today"}, nil)
	code := func(res map[string]interface{}) string {
		if ok, _ := res["ok"].(bool); ok {
			return "ok"
		}
		c, _ := res["code"].(string)
		return c
	}

	member := h.listClient("member")
	member.Owner = false
	if got := code(h.refresh(member, "", "")); got != protocol.ItemCodeForbidden {
		t.Fatalf("a member's refresh = %q", got)
	}
	drain(h.owner)
	h.gw.handleSurfaceRefresh(context.Background(), h.owner, &protocol.SurfaceRefresh{Page: "not an id!", RequestID: "r1"})
	if got := code(nextOfType(t, h.owner, string(protocol.TypeSurfaceRefreshed))); got != protocol.ItemCodeInvalid {
		t.Fatalf("a malformed refresh = %q", got)
	}

	got := ""
	for i := 0; i < pluginRedrawBurst+1; i++ {
		got = code(h.refresh(h.owner, "", ""))
	}
	if got != protocol.ItemCodeRateLimited {
		t.Fatalf("refresh %d in a row = %q, want rate_limited", pluginRedrawBurst+1, got)
	}
}

func redrawRequest(role, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, pluginRedrawPath, strings.NewReader(body))
	if role != "" {
		info := &middleware.AuthInfo{TokenID: "tok-" + role, ClientName: "cli",
			Metadata: map[string]string{auth.MetadataKeyRole: role}}
		r = r.WithContext(context.WithValue(r.Context(), middleware.AuthContextKey, info))
	}
	return r
}

func (h *pluginTileHarness) postRedraw(role, body string) (int, map[string]interface{}) {
	h.t.Helper()
	w := httptest.NewRecorder()
	limitRequestBody(http.HandlerFunc(h.gw.handlePluginPost), config.PluginIngestMaxBytes).ServeHTTP(w, redrawRequest(role, body))
	var out map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		h.t.Fatalf("answer %d %q: %v", w.Code, w.Body.String(), err)
	}
	return w.Code, out
}

// POST /api/plugins/redraw is the CLI's way in: owner tokens only, one
// plugin or all.
func TestPluginRedrawEndpoint(t *testing.T) {
	h := newPluginTileHarness(t, []string{"today"}, nil)
	h.writeTasks("t9 Buy milk\n")
	h.age(time.Minute)

	if status, out := h.postRedraw("", ""); status != http.StatusForbidden || out["code"] != ingestCodeNotAllowed {
		t.Fatalf("no token: %d %v", status, out)
	}
	if status, out := h.postRedraw(auth.RoleAutomation, ""); status != http.StatusForbidden {
		t.Fatalf("automation token: %d %v", status, out)
	}
	if status, out := h.postRedraw(auth.RoleOwner, `{"plugin":"nosuch"}`); status != http.StatusNotFound {
		t.Fatalf("unknown plugin: %d %v", status, out)
	}
	if status, out := h.postRedraw(auth.RoleOwner, `[`); status != http.StatusBadRequest {
		t.Fatalf("bad body: %d %v", status, out)
	}
	if h.titles() != "Water plants,Call Rex" {
		t.Fatalf("a refused request drew the tile: %q", h.titles())
	}

	status, out := h.postRedraw(auth.RoleOwner, `{"plugin":"acme"}`)
	if status != http.StatusOK || out["drawn"] != float64(1) || out["fresh"] != float64(0) {
		t.Fatalf("redraw: %d %v", status, out)
	}
	if h.titles() != "Buy milk" {
		t.Fatalf("after the redraw the tile shows %q", h.titles())
	}
	// An empty body means every tile; this one was just drawn.
	status, out = h.postRedraw(auth.RoleOwner, "")
	if status != http.StatusOK || out["drawn"] != float64(0) || out["fresh"] != float64(1) {
		t.Fatalf("second redraw: %d %v", status, out)
	}
}
