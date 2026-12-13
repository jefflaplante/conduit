package surface

import (
	"fmt"
	"reflect"
	"testing"
)

const actionList = `{"type":"stack","children":[{"type":"list","id":"inbox",
 "actions":[
  {"id":"read","label":"Read","local":true,"effect":"set","set":{"unread":false}},
  {"id":"archive","label":"Archive","local":true,"effect":"remove"},
  {"id":"trash","label":"Trash","local":true,"effect":"remove","undo":false},
  {"id":"remind","label":"Remind","local":true}],
 "leading":["read"],"trailing":["archive","trash"],
 "items":[
  {"id":"m1","title":"Acme","unread":true,"ref":"msg-0001"},
  {"id":"m2","title":"Rex","trailing":["trash"]},
  {"id":"m3","title":"Alpha","leading":[],"trailing":[]}]}]}`

func TestListActionAsARowOffersIt(t *testing.T) {
	root := mustNode(t, actionList)
	for _, tc := range []struct {
		name, node, item, action string
		shown                    map[string]bool
		code                     string
		want                     ListActionDecl
	}{
		{"a remove", "inbox", "m1", "archive", nil, "", ListActionDecl{ID: "archive", Effect: "remove", Local: true, Undo: true, Ref: "msg-0001"}},
		{"no undo window", "inbox", "m1", "trash", nil, "", ListActionDecl{ID: "trash", Effect: "remove", Local: true, Ref: "msg-0001"}},
		{"a set writes its flags", "inbox", "m1", "read", nil, "",
			ListActionDecl{ID: "read", Effect: "set", Local: true, Undo: true, Ref: "msg-0001", Flags: map[string]bool{"unread": false}}},
		{"a set on a row already so is its opposite", "inbox", "m2", "read", nil, "",
			ListActionDecl{ID: "read", Effect: "set", Local: true, Undo: true, Flags: map[string]bool{"unread": true}}},
		{"the flags shown decide, not the tile's", "inbox", "m1", "read", map[string]bool{"unread": false}, "",
			ListActionDecl{ID: "read", Effect: "set", Local: true, Undo: true, Ref: "msg-0001", Flags: map[string]bool{"unread": true}}},
		{"no such list", "outbox", "m1", "archive", nil, ItemCodeUnknownItem, ListActionDecl{}},
		{"no such row", "inbox", "m9", "archive", nil, ItemCodeUnknownItem, ListActionDecl{}},
		{"no such action", "inbox", "m1", "delete", nil, ItemCodeUnknownAction, ListActionDecl{}},
		{"declared but on no side", "inbox", "m1", "remind", nil, ItemCodeNotOffered, ListActionDecl{}},
		{"the row's own side replaces the list's", "inbox", "m2", "archive", nil, ItemCodeNotOffered, ListActionDecl{}},
		{"the row's own side offers it", "inbox", "m2", "trash", nil, "", ListActionDecl{ID: "trash", Effect: "remove", Local: true}},
		{"a row with empty sides offers nothing", "inbox", "m3", "read", nil, ItemCodeNotOffered, ListActionDecl{}},
	} {
		got, code := ListAction(root, tc.node, tc.item, tc.action, tc.shown)
		if code != tc.code || (code == "" && !reflect.DeepEqual(got, tc.want)) {
			t.Errorf("%s: %+v %q, want %+v %q", tc.name, got, code, tc.want, tc.code)
		}
	}
}

func TestComposeItemState(t *testing.T) {
	e := func(action, effect, state string, flags map[string]bool) ItemEntry {
		return ItemEntry{OpID: "op-" + action, Action: action, Effect: effect, State: state, Flags: flags, Reason: "It did not go through"}
	}
	for _, tc := range []struct {
		name    string
		entries []ItemEntry
		want    ItemState
	}{
		{"nothing", nil, ItemState{}},
		{"a waiting remove hides the row", []ItemEntry{e("archive", "remove", ItemQueued, nil)}, ItemState{Hidden: true}},
		{"so does one in flight", []ItemEntry{e("archive", "remove", ItemClaimed, nil)}, ItemState{Hidden: true}},
		{"and one that is done", []ItemEntry{e("archive", "remove", ItemDone, nil)}, ItemState{Hidden: true}},
		{"a waiting keep marks the row", []ItemEntry{e("remind", "keep", ItemQueued, nil)}, ItemState{Pending: "remind"}},
		{"a done keep leaves nothing", []ItemEntry{e("remind", "keep", ItemDone, nil)}, ItemState{}},
		{"a set shows its flags", []ItemEntry{e("read", "set", ItemQueued, map[string]bool{"unread": false})},
			ItemState{Flags: map[string]bool{"unread": false}}},
		{"later sets win", []ItemEntry{
			e("read", "set", ItemDone, map[string]bool{"unread": false}),
			e("flag", "set", ItemDone, map[string]bool{"flagged": true}),
			e("read", "set", ItemQueued, map[string]bool{"unread": true})},
			ItemState{Flags: map[string]bool{"unread": true, "flagged": true}}},
		{"a failure marks the row", []ItemEntry{e("archive", "remove", ItemFailed, nil)},
			ItemState{Failed: "archive", Reason: "It did not go through", OpID: "op-archive"}},
		{"a cancelled entry counts for nothing", []ItemEntry{e("archive", "remove", ItemCancelled, nil)}, ItemState{}},
	} {
		if got := ComposeItemState(tc.entries); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: %+v, want %+v", tc.name, got, tc.want)
		}
	}
	if !(ItemState{WidgetID: "w"}).Empty() || (ItemState{Hidden: true}).Empty() {
		t.Error("Empty looks at the overlay, not the ids")
	}
}

// A finished local action is written into the stored tile without a put:
// clients are told with item.state, on the home revision sequence.
func TestCommitAndEmitHomeListItem(t *testing.T) {
	hub := NewHub(NewStore(DefaultLimits(), 0))
	saved := &countingHome{}
	hub.SetHomePersister(saved)
	var sent []*Op
	hub.SetHomeDeliverer(func(ch HomeChange) int { sent = append(sent, ch.Paged); return 1 })
	if _, err := hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "inbox", Root: mustNode(t, actionList)}}); err != nil {
		t.Fatal(err)
	}
	before, _ := hub.HomeWidget("inbox")
	saves, puts := saved.saves, len(sent)

	if err := hub.CommitHomeListItem("inbox", "inbox", "m1", "set", map[string]bool{"unread": false, "flagged": true}); err != nil {
		t.Fatal(err)
	}
	if err := hub.CommitHomeListItem("inbox", "inbox", "m2", "remove", nil); err != nil {
		t.Fatal(err)
	}
	// Nothing to do: a keep, a row that is gone, a tile that is gone.
	for _, c := range [][3]string{{"inbox", "m3", "keep"}, {"inbox", "m2", "remove"}, {"nope", "m1", "remove"}} {
		if err := hub.CommitHomeListItem(c[0], "inbox", c[1], c[2], nil); err != nil {
			t.Fatal(err)
		}
	}
	if saved.saves != saves+2 || len(sent) != puts {
		t.Fatalf("saves %d (want %d), ops sent %d (want %d)", saved.saves, saves+2, len(sent), puts)
	}
	after, _ := hub.HomeWidget("inbox")
	if after.UpdatedAt != before.UpdatedAt {
		t.Error("a committed row action changed the tile's content time")
	}
	if row := ListRowOf(after.Root, "inbox", "m1"); !row.Present || row.Flags["unread"] || !row.Flags["flagged"] {
		t.Errorf("m1 = %+v", row)
	}
	if ListRowOf(after.Root, "inbox", "m2").Present || !ListRowOf(after.Root, "inbox", "m3").Present {
		t.Error("the removed row is still there, or another went with it")
	}
	if ListRowOf(before.Root, "inbox", "m2").Present == false {
		t.Error("the copy read earlier was changed in place")
	}
	// The tile as stored still validates, so it survives a restart.
	if _, err := Validate(after.Root, DefaultLimits()); err != nil {
		t.Errorf("stored tile no longer validates: %v", err)
	}

	snap, _ := hub.HomeSnapshot()
	n := hub.EmitHomeItemState("inbox", "inbox", "m2", func() ItemState {
		return ItemState{WidgetID: "x", Hidden: true, Commit: true}
	})
	op := sent[len(sent)-1]
	if n != 1 || op.Op != OpItemState || op.Rev != snap.Rev+1 || op.WidgetID != "inbox" || op.NodeID != "inbox" ||
		op.ItemID != "m2" || op.State == nil || !op.State.Hidden || !op.State.Commit || op.State.WidgetID != "" {
		t.Fatalf("item.state op = %+v state %+v", op, op.State)
	}
}

type countingHome struct {
	saves int
}

func (c *countingHome) LoadHome() ([]*Widget, error) { return nil, nil }
func (c *countingHome) SaveHome([]*Widget) error     { c.saves++; return nil }

// A list that declares actions and names neither side would offer none:
// its first actions are on the trailing side. Naming either side, even as
// an empty list, turns that off, and a row's own sides still replace it.
func TestListActionsWithNoSideNamedAreTrailing(t *testing.T) {
	const tile = `{"type":"list","id":"rows","actions":[
	  {"id":"a","label":"A","local":true},{"id":"b","label":"B","local":true},
	  {"id":"c","label":"C","local":true},{"id":"d","label":"D","local":true}]%s,
	 "items":[{"id":"r1","title":"Acme"},{"id":"r2","title":"Rex","trailing":["d"]}]}`
	bare := mustNode(t, fmt.Sprintf(tile, ""))
	for action, code := range map[string]string{"a": "", "c": "", "d": ItemCodeNotOffered} {
		if _, got := ListAction(bare, "rows", "r1", action, nil); got != code {
			t.Errorf("no side named, %s: %q, want %q", action, got, code)
		}
	}
	if _, got := ListAction(bare, "rows", "r2", "a", nil); got != ItemCodeNotOffered {
		t.Errorf("the row's own side did not replace the default: %q", got)
	}
	if _, got := ListAction(bare, "rows", "r2", "d", nil); got != "" {
		t.Errorf("the row's own side: %q", got)
	}
	for name, sides := range map[string]string{"leading only": `,"leading":["b"]`, "empty trailing": `,"trailing":[]`} {
		if _, got := ListAction(mustNode(t, fmt.Sprintf(tile, sides)), "rows", "r1", "a", nil); got != ItemCodeNotOffered {
			t.Errorf("%s: a side was named, yet the default applied: %q", name, got)
		}
	}
}
