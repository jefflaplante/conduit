package members

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestInviteIsGoodOnce(t *testing.T) {
	root, now := t.TempDir(), time.Now()
	code, inv, err := NewInvite(root, "m_alice", time.Hour, 48*time.Hour, now)
	if err != nil || len(code) != 22 || inv.Principal != "m_alice" {
		t.Fatalf("%q %+v %v", code, inv, err)
	}
	files, _ := os.ReadDir(filepath.Join(Dir(root), invitesDir))
	if len(files) != 1 || strings.Contains(files[0].Name(), code) {
		t.Fatalf("files %v", files)
	}
	path := filepath.Join(Dir(root), invitesDir, files[0].Name())
	info, _ := files[0].Info()
	if data, _ := os.ReadFile(path); strings.Contains(string(data), code) || info.Mode().Perm() != 0o600 {
		t.Errorf("%s %v", data, info.Mode())
	}
	if _, err := TakeInvite(root, code+"x", now); !errors.Is(err, ErrInvite) {
		t.Errorf("another code: %v", err)
	}
	// Many devices at once: one gets in.
	var won atomic.Int32
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if inv, err := TakeInvite(root, code, now); err == nil && inv.TokenLifetime == 48*time.Hour {
				won.Add(1)
			}
		}()
	}
	wg.Wait()
	if won.Load() != 1 {
		t.Errorf("%d got in", won.Load())
	}
}

func TestInviteEnds(t *testing.T) {
	root, now := t.TempDir(), time.Now()
	if _, _, err := NewInvite(root, "m_alice", MaxInviteValid+1, 0, now); err == nil {
		t.Error("a week-long invite")
	}
	code, _, err := NewInvite(root, "m_alice", time.Hour, 0, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := TakeInvite(root, code, now.Add(time.Hour)); !errors.Is(err, ErrInvite) {
		t.Errorf("late: %v", err)
	}
	if _, err := TakeInvite(root, code, now); !errors.Is(err, ErrInvite) {
		t.Errorf("a late try did not end it: %v", err)
	}
	alice, _, _ := NewInvite(root, "m_alice", time.Hour, 0, now)
	bob, _, _ := NewInvite(root, "m_bob", time.Hour, 0, now)
	if n, err := DropInvites(root, "m_alice"); n != 1 || err != nil {
		t.Errorf("dropped %d %v", n, err)
	}
	if _, err := TakeInvite(root, alice, now); !errors.Is(err, ErrInvite) {
		t.Errorf("withdrawn: %v", err)
	}
	if inv, err := TakeInvite(root, bob, now); err != nil || inv.Principal != "m_bob" {
		t.Errorf("bob's: %+v %v", inv, err)
	}
}
