//go:build with_unifi

package camera

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"conduit/internal/camera/cameratest"
	"conduit/internal/camera/detections"
	"conduit/internal/database"
)

// From the console's feed to the store: updates that name only what is new,
// a still through the shared queue, none while the console limits requests,
// and the gap a dropped feed leaves.
func TestDetectionsAreStoredFromTheFeed(t *testing.T) {
	nvr, err := cameratest.Start(cameratest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer nvr.Close()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "g.db")+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := database.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	svc, err := New(Options{URL: nvr.URL, APIKey: nvr.APIKey, InsecureTLS: true})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	rec, err := detections.Start(ctx, detections.Options{DB: db, Dir: filepath.Join(t.TempDir(), "s"), Take: svc.Still})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Record(ctx, rec); err != nil {
		t.Fatal(err)
	}
	svc.WatchDetections()
	wait := func(what string, ok func([]detections.Detection) bool) []detections.Detection {
		t.Helper()
		var p detections.Page
		for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if p, _ = rec.List(ctx, detections.Query{}); ok(p.Detections) {
				return p.Detections
			}
		}
		t.Fatalf("never: %s; have %+v", what, p.Detections)
		return nil
	}
	wait("the feed", func([]detections.Detection) bool { return rec.IsListening() && nvr.Feeds() == 1 })

	const cam = "cam0000000000000000000001"
	ev := nvr.Detect(cam, "vehicle", time.Now(), false)
	wait("a still", func(l []detections.Detection) bool { return len(l) == 1 && l[0].Still && l[0].End == 0 })
	nvr.AlsoDetected(ev, "person")
	nvr.EndDetection(ev, time.Now())
	l := wait("its end", func(l []detections.Detection) bool { return l[0].End > 0 && len(l[0].Kinds) == 2 })
	if l[0].Kind != "person" || l[0].EndUnknown {
		t.Fatalf("%+v", l[0])
	}

	nvr.SetRateLimit(0.01, 0)
	_, _ = svc.Still(ctx, cam, time.Now()) // finds the limit
	nvr.Detect(cam, "animal", time.Now(), false)
	wait("the event without a still", func(l []detections.Detection) bool { return len(l) == 2 })
	nvr.SetRateLimit(0, 0)
	nvr.DropFeeds()
	l = wait("cut short", func(l []detections.Detection) bool { return l[0].End > 0 })
	if !l[0].EndUnknown || l[0].Still {
		t.Fatalf("after a break: %+v", l[0])
	}
	svc.Close()
	rec.Close()

	// The last detection is known again after a restart.
	svc, err = New(Options{URL: nvr.URL, APIKey: nvr.APIKey, InsecureTLS: true})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close()
	rec, err = detections.Start(ctx, detections.Options{DB: db})
	if err != nil {
		t.Fatal(err)
	}
	defer rec.Close()
	if err := svc.Record(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if d := svc.events.last(cam); d == nil || d.Kind != "animal" || d.Active {
		t.Fatalf("last after a restart: %+v", d)
	}
}
