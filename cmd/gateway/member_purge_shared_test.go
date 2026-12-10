package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"conduit/internal/database"
	"conduit/internal/principal"
	"conduit/internal/shared"
)

// Phase 3: `member remove --purge` removes the member from the household
// space, and does nothing (creates nothing) when there is none.
func TestPurgeMemberShared(t *testing.T) {
	membersDir := filepath.Join(t.TempDir(), "members")
	var out bytes.Buffer
	if err := purgeMemberShared(context.Background(), &out, membersDir, "m_ana"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(membersDir); !os.IsNotExist(err) {
		t.Fatal("purge without a household space created files")
	}
	s, err := shared.Open(shared.Dir(membersDir), database.BuildDSN)
	if err != nil {
		t.Fatal(err)
	}
	ana, _ := principal.Member("m_ana")
	caps := shared.Caps{MaxItems: 10, MaxItemBytes: 100, MaxBytes: 1000, MaxStoreBytes: 1000}
	if _, err := s.Create(context.Background(), ana, shared.NewItem{Kind: shared.KindNote, Title: "mine"}, caps, time.Now()); err != nil {
		t.Fatal(err)
	}
	keep, err := s.Create(context.Background(), principal.Owner, shared.NewItem{Kind: shared.KindNote, Title: "for ana", Audience: []string{"m_ana"}}, caps, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if err := purgeMemberShared(context.Background(), &out, membersDir, "m_ana"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "deleted 1 item(s)") {
		t.Fatalf("out = %q", out.String())
	}
	s, _ = shared.Open(shared.Dir(membersDir), database.BuildDSN)
	defer s.Close()
	it, err := s.Get(context.Background(), principal.Owner, keep.ID)
	if err != nil || len(it.Audience) != 0 {
		t.Fatalf("owner's item after purge: %+v %v", it, err)
	}
}
