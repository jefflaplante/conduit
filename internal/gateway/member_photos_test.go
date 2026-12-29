package gateway

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/database"
	"conduit/internal/media"
	"conduit/internal/members"
	"conduit/internal/middleware"
	"conduit/internal/principal"
	"conduit/internal/tools/types"
	"conduit/internal/tools/vision"
)

type photoVision struct{ seen []byte }

func (v *photoVision) AnalyzeImage(_ context.Context, data []byte, _, _ string) (string, error) {
	v.seen = data
	return "a receipt", nil
}

// A member's pictures: theirs alone, never in the owner's workspace, and
// never named after somebody else's file.
func TestMemberPhotos(t *testing.T) {
	gw, _, _ := newTestGatewayWithRouter(t)
	store, err := media.NewStore(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	gw.media = store
	if gw.config == nil {
		gw.config = &config.Config{}
	}
	workspace := t.TempDir()
	gw.config.Workspace.ContextDir = workspace
	root := enableTestMembers(t, gw, "m_ana", "m_bob")
	reg, err := members.Load(members.Path(root))
	if err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(time.Hour)
	if _, err := reg.Add("m_guest", "Guest", members.KindGuest, time.Now(), &until); err != nil {
		t.Fatal(err)
	}
	if err := members.Save(members.Path(root), reg); err != nil {
		t.Fatal(err)
	}
	ana, bob := mustMember(t, "m_ana"), mustMember(t, "m_bob")

	// send posts data as who ("" = the owner) and returns status and id.
	send := func(who string, data []byte, name string) (int, string) {
		t.Helper()
		meta := map[string]string{"role": "owner"}
		if who != "" {
			meta = map[string]string{"role": "member", "principal": who}
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gw.handleMedia(w, r.WithContext(context.WithValue(r.Context(), middleware.AuthContextKey,
				&middleware.AuthInfo{ClientName: "c", Metadata: meta})))
		}))
		defer srv.Close()
		status, out := upload(t, srv, data, name)
		if who != "" && out["path"] != nil && out["path"] != "" {
			t.Fatalf("a member was told of a file: %v", out)
		}
		id, _ := out["id"].(string)
		return status, id
	}

	// The owner sent the same picture first, under a telling name.
	pic := mediaTestPNG(t, 6, 6)
	if status, _ := send("", pic, "salary-letter.png"); status != http.StatusOK {
		t.Fatalf("owner: %d", status)
	}
	if err := os.RemoveAll(filepath.Join(workspace, "uploads")); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := gw.chatAttachments(ana, []string{media.IDOf(pic)}, "x"); err == nil {
		t.Fatal("a member attached the owner's picture")
	}
	status, id := send("m_ana", pic, "receipt.png")
	if status != http.StatusOK {
		t.Fatalf("member: %d", status)
	}
	if _, err := os.Stat(filepath.Join(workspace, "uploads")); !os.IsNotExist(err) {
		t.Fatalf("a member's picture is in the workspace: %v", err)
	}
	atts, forAI, stored, err := gw.chatAttachments(ana, []string{id}, "how much?")
	if err != nil || len(atts) != 1 || !strings.Contains(forAI, "id "+id[:12]) || strings.Contains(forAI+stored, "salary") {
		t.Fatalf("attached %d, %q, %v", len(atts), forAI, err)
	}
	if _, _, _, err := gw.chatAttachments(bob, []string{id}, "x"); err == nil {
		t.Fatal("bob attached ana's picture")
	}
	for _, who := range []string{"m_guest", "m_nobody"} {
		if status, _ := send(who, pic, "a.png"); status != http.StatusForbidden {
			t.Errorf("%s: %d", who, status)
		}
	}

	// Looking again, by the id in the message.
	eye := &photoVision{}
	gw.memberStores = newMemberStores(gw.config, gw.members, gw.sessions, gw.auditMember, gw.logger)
	gw.memberStores.photos = gw.photosService
	tool := vision.NewImageToolWithSandbox(&types.ToolServices{Members: gw.memberStores, Vision: eye}, config.SandboxConfig{WorkspaceDir: workspace})
	look := func(p principal.Principal, image string) *types.ToolResult {
		t.Helper()
		res, err := tool.Execute(principal.With(context.Background(), p), map[string]interface{}{"image": image})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := look(ana, id[:12]); !res.Success || res.Content != "a receipt" || string(eye.seen) != string(pic) {
		t.Fatalf("look: %+v", res)
	}
	if err := os.WriteFile(filepath.Join(workspace, "secret.png"), pic, 0o600); err != nil {
		t.Fatal(err)
	}
	eye.seen = nil
	for _, image := range []string{"secret.png", filepath.Join(workspace, "secret.png"), "https://example.com/a.png", "data:image/png;base64,AAAA", id[:11], "%", ""} {
		if res := look(ana, image); res.Success || eye.seen != nil {
			t.Errorf("%q was looked at", image)
		}
	}
	if res := look(bob, id); res.Success || eye.seen != nil {
		t.Error("bob looked at ana's picture")
	}

	// Removing Ana keeps a picture the owner sent too, and one a message
	// still shows.
	_, own := send("m_ana", mediaTestPNG(t, 7, 7), "b.png")
	if only, err := database.MediaOnlyOwnedBy(context.Background(), gw.gatewayDB(), "m_ana"); err != nil || len(only) != 1 || only[0] != own {
		t.Fatalf("to delete: %v %v", only, err)
	}

	setMemberDisabled(t, root, "m_ana")
	if status, _ := send("m_ana", pic, "a.png"); status != http.StatusForbidden {
		t.Errorf("disabled: %d", status)
	}
	if res := look(ana, id); res.Success {
		t.Error("a disabled member looked")
	}
}
