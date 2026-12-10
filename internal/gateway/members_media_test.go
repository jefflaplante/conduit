package gateway

import (
	"context"
	"testing"

	"conduit/internal/media"
	"conduit/internal/principal"
	"conduit/internal/surface"
)

// Multi-user phase 4: the media ownership index. A member fetches only the
// images recorded for them and, with home on, those on tiles the owner
// shares; owner images, another member's and anything missing get the same
// answer.
func TestMemberMedia_Ownership(t *testing.T) {
	gw, _, _ := newTestGatewayWithRouter(t)
	store, err := media.NewStore(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	gw.media = store
	hub := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	gw.surface = hub
	ana, _ := principal.Member("m_ana")
	bo, _ := principal.Member("m_bo")
	ownerCtx := principal.With(context.Background(), principal.Owner)

	// Without members nothing is recorded.
	before, err := gw.putMedia(ownerCtx, mediaTestPNG(t, 3, 3), "", false)
	if err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := gw.gatewayDB().QueryRow(`SELECT COUNT(*) FROM media_owner`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("rows without members = %d %v", rows, err)
	}

	root := enableTestMembers(t, gw, "m_ana", "m_bo")
	anaImg, err := gw.putMedia(principal.With(context.Background(), ana), mediaTestPNG(t, 4, 4), "", false)
	if err != nil {
		t.Fatal(err)
	}
	ownerImg, err := gw.putMedia(ownerCtx, mediaTestPNG(t, 5, 5), "", false)
	if err != nil {
		t.Fatal(err)
	}
	// Ana stores the bytes the owner stored before members existed: the
	// owner is recorded too, so purging Ana never deletes the owner's.
	if _, err := gw.putMedia(principal.With(context.Background(), ana), mediaTestPNG(t, 3, 3), "", false); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		p    principal.Principal
		id   string
		want bool
	}{
		{ana, anaImg.ID, true}, {bo, anaImg.ID, false}, {ana, ownerImg.ID, false}, {bo, ownerImg.ID, false},
		{ana, before.ID, true}, {bo, before.ID, false}, {ana, "0123456789abcdef0123456789abcdef", false}, {ana, "../x", false},
	} {
		if got := gw.memberMayReadMedia(c.p, c.id); got != c.want {
			t.Errorf("%s may read %s = %v", c.p, c.id, got)
		}
	}
	// A scene of Ana's may name her own id, not the owner's.
	imp := mediaImporter{g: gw}
	if _, ok := imp.LookupFor(principal.With(context.Background(), ana), anaImg.ID); !ok {
		t.Fatal("ana cannot reuse her own image")
	}
	if _, ok := imp.LookupFor(principal.With(context.Background(), ana), ownerImg.ID); ok {
		t.Fatal("ana reused the owner's image")
	}
	// The owner shares a tile with the owner's image: members with home
	// on may fetch it, others not; unsharing takes it back.
	if _, err := hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "pic",
		Root: surface.Node{"type": "image", "media": ownerImg.ID, "media_type": "image/png"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.ShareHome("pic", true); err != nil {
		t.Fatal(err)
	}
	setMemberHome(t, root, "m_bo", true, nil)
	if !gw.memberMayReadMedia(bo, ownerImg.ID) || gw.memberMayReadMedia(ana, ownerImg.ID) {
		t.Fatal("shared tile media: home on/off not respected")
	}
	if _, err := hub.ShareHome("pic", false); err != nil {
		t.Fatal(err)
	}
	if gw.memberMayReadMedia(bo, ownerImg.ID) {
		t.Fatal("unshared media still readable")
	}
	// A disabled member reads nothing.
	setMemberDisabled(t, root, "m_ana")
	if gw.memberMayReadMedia(ana, anaImg.ID) {
		t.Fatal("disabled member read media")
	}
}
