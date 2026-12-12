package display

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/approval"
	"conduit/internal/principal"
)

// The list node goes through the Widget tool like any built-in node: onto
// the owner's home screen and a member's, read back as it was put. An
// action that names a chain the owner has not listed is refused, with the
// path and the config key.
func TestListTileThroughTheWidgetTool(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "surface", "testdata", "list_mail.json"))
	if err != nil {
		t.Fatal(err)
	}
	var root map[string]interface{}
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatal(err)
	}
	_, widget, hub := newTools(t)
	hub.SetHomePersister(&memHome{})
	hub.SetRefreshScheduler(&refreshLog{})

	put := map[string]interface{}{"action": "put", "id": "inbox", "slot": "home", "title": "Inbox", "root": root}
	if res, _ := widget.Execute(ownerCtx(), put); !res.Success {
		t.Fatalf("owner put: %+v", res)
	}
	w, ok := hub.HomeWidget("inbox")
	if !ok || w.Root["type"] != "list" {
		t.Fatalf("home tile = %+v %v", w, ok)
	}
	if items, _ := w.Root["items"].([]interface{}); len(items) != 4 {
		t.Fatalf("stored %d rows, want 4", len(items))
	}

	member, _ := principal.Member("m_rex")
	live := principal.WithHome(principal.With(approval.WithInteractiveOrigin(sessionCtx(), approval.Origin{Source: "test"}), member), true)
	if res, _ := widget.Execute(live, put); !res.Success {
		t.Fatalf("member put: %+v", res)
	}
	if _, ok := hub.MemberHomeWidget("m_rex", "inbox"); !ok {
		t.Fatal("list tile not on the member's home")
	}

	bound := map[string]interface{}{"action": "put", "id": "bound", "slot": "home", "root": map[string]interface{}{
		"type": "list", "id": "inbox",
		"actions": []interface{}{
			map[string]interface{}{"id": "archive", "label": "Archive", "effect": "remove", "chain": "mail_archive"},
		},
		"items": []interface{}{map[string]interface{}{"id": "m1", "title": "Acme"}},
	}}
	res, _ := widget.Execute(ownerCtx(), bound)
	if res.Success || !strings.Contains(res.Error+res.Content, "actions[0].chain") || !strings.Contains(res.Error+res.Content, "may not be run by a tap") {
		t.Fatalf("a chain binding was not refused by name: %+v", res)
	}
	if _, ok := hub.HomeWidget("bound"); ok {
		t.Fatal("the refused tile was stored")
	}

	d, _ := widget.Execute(ownerCtx(), map[string]interface{}{"action": "describe", "nodes": []interface{}{"list"}, "guide": "lists"})
	if !d.Success || !strings.Contains(d.Content, "- list: ") || !strings.Contains(d.Content, "Guide lists: ") {
		t.Fatalf("describe list: %+v", d)
	}
}
