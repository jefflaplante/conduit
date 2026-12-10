package gateway

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/housekeeping"
	"conduit/internal/media"
	"conduit/internal/scheduler"
	"conduit/internal/threads"
)

// media_sweep keeps images a chat message refers to (thread history shows
// them), deletes old unreferenced ones, and names them for the audit.
func TestSweepMedia_KeepsMessageMedia(t *testing.T) {
	g := newHousekeepingGateway(t, false)
	store, err := media.NewStore(filepath.Join(t.TempDir(), "media"), 0)
	if err != nil {
		t.Fatal(err)
	}
	g.media = store
	inChat, err := store.Put(mediaTestPNG(t, 2, 2), "", false)
	if err != nil {
		t.Fatal(err)
	}
	orphan, err := store.Put(mediaTestPNG(t, 3, 3), "", false)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-30 * 24 * time.Hour)
	for _, id := range []string{inChat.ID, orphan.ID} {
		if err := os.Chtimes(filepath.Join(store.Dir(), id), old, old); err != nil {
			t.Fatal(err)
		}
	}
	sess, err := g.sessions.GetOrCreateSession("ws", "ws_owner_sweep")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.sessions.AddMessage(sess.Key, "user", "look", map[string]string{threads.MetadataMediaIDs: inChat.ID}); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if res := g.sweepMedia(ctx, true); !res.OK || len(res.Deleted) != 0 || !strings.Contains(res.Summary, "would delete 1 ") {
		t.Fatalf("dry = %+v", res)
	}
	res := g.sweepMedia(ctx, false)
	if !res.OK || len(res.Deleted) != 1 || res.Deleted[0].IDs[0] != orphan.ID {
		t.Fatalf("sweep = %+v", res)
	}
	if _, err := store.Stat(inChat.ID); err != nil {
		t.Fatal("an image a message refers to was deleted")
	}
}

func TestGatewayTasks_SpecsAndREMRouting(t *testing.T) {
	g := newHousekeepingGateway(t, false)
	reg := housekeeping.NewRegistry()
	for _, task := range g.gatewayTasks() {
		if err := reg.Register(task); err != nil {
			t.Fatal(err)
		}
	}
	if !isREMJob(&scheduler.Job{Metadata: map[string]interface{}{"rem_sleep": true}}) || isREMJob(&scheduler.Job{}) {
		t.Fatal("isREMJob")
	}
	// Without housekeeping or REM the job keeps its old path.
	if handled, err := g.runREMJob(context.Background()); handled || err != nil {
		t.Fatalf("handled=%v err=%v", handled, err)
	}
}
