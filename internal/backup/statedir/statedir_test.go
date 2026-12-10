package statedir

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, data string, mode fs.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

// fakeSQLite writes a file that carries the SQLite header.
func fakeSQLite(t *testing.T, path string) {
	t.Helper()
	write(t, path, "SQLite format 3\x00rest-of-page", 0o600)
}

// syntheticDataDir lays out a data directory like a running gateway's.
func syntheticDataDir(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write(t, filepath.Join(root, "auth", "token_secret"), "0123abcd", 0o600)
	write(t, filepath.Join(root, "auth", "mcp_token"), "feedface", 0o600)
	write(t, filepath.Join(root, "auth.json"), `{"version":1}`, 0o600)
	write(t, filepath.Join(root, ".env"), "EXAMPLE=1", 0o600)
	write(t, filepath.Join(root, "tls", "cert.pem"), "CERT", 0o644)
	write(t, filepath.Join(root, "tls", "key.pem"), "KEY", 0o600)
	write(t, filepath.Join(root, "tailnet", "tailscaled.state"), "{}", 0o600)
	write(t, filepath.Join(root, "config", "approved-config-abc.sha256"), "deadbeef", 0o600)
	write(t, filepath.Join(root, "media", "aa11.png"), "PNG", 0o644)
	write(t, filepath.Join(root, "media", "aa11.json"), "{}", 0o644)
	write(t, filepath.Join(root, "surface", "client-nodes.json"), "{}", 0o600)
	write(t, filepath.Join(root, "surface", "client-queue.json"), "{}", 0o600)
	write(t, filepath.Join(root, "members", "m_rex.json"), "{}", 0o600)
	write(t, filepath.Join(root, "authorized_keys"), "ssh-ed25519 AAAA test", 0o600)
	write(t, filepath.Join(root, "ssh_host_key"), "HOSTKEY", 0o600)
	write(t, filepath.Join(root, "logs", "policy-decisions.jsonl"), "{}\n", 0o600)
	write(t, filepath.Join(root, "conduit.pid"), "123", 0o644)
	write(t, filepath.Join(root, "conduit.pid.port"), "19999", 0o644)
	write(t, filepath.Join(root, ".conduit-restart.json"), "{}", 0o600)
	write(t, filepath.Join(root, "old-backup.tar.gz"), "\x1f\x8b", 0o600)
	fakeSQLite(t, filepath.Join(root, "gateway.db"))
	write(t, filepath.Join(root, "gateway.db-wal"), "WAL", 0o600)
	write(t, filepath.Join(root, "gateway.db-shm"), "SHM", 0o600)
	fakeSQLite(t, filepath.Join(root, "gateway.search.db"))
	fakeSQLite(t, filepath.Join(root, "gateway.db.backup.20260101T000000.000Z"))
	fakeSQLite(t, filepath.Join(root, "members.db"))
	write(t, filepath.Join(root, "members.db-wal"), "WAL", 0o600)
	return root
}

func rels(p *Plan) map[string]Entry {
	out := map[string]Entry{}
	for _, e := range p.Entries {
		out[e.Rel] = e
	}
	return out
}

func excluded(p *Plan) map[string]string {
	out := map[string]string{}
	for _, x := range p.Excluded {
		out[x.Path] = x.Reason
	}
	return out
}

func TestScan_IncludesEverythingButTheExclusions(t *testing.T) {
	root := syntheticDataDir(t)
	plan, err := Scan(Options{
		Root:           root,
		Elsewhere:      []string{filepath.Join(root, "gateway.db")},
		Derived:        []string{filepath.Join(root, "gateway.search.db")},
		IncludeSecrets: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	got := rels(plan)
	for _, want := range []string{
		"auth", "auth/token_secret", "auth/mcp_token", "auth.json", ".env",
		"tls/cert.pem", "tls/key.pem", "tailnet/tailscaled.state",
		"config/approved-config-abc.sha256", "media/aa11.png", "media/aa11.json",
		"surface/client-nodes.json", "surface/client-queue.json",
		"members", "members/m_rex.json", "authorized_keys", "ssh_host_key", "members.db",
	} {
		if _, ok := got[want]; !ok {
			t.Errorf("%s not planned", want)
		}
	}
	if !got["members.db"].SQLite {
		t.Error("members.db not marked SQLite")
	}
	if !got["auth"].Dir || !got["auth/token_secret"].Secret || got["media/aa11.png"].Secret {
		t.Error("dir/secret flags wrong")
	}
	if got["auth/token_secret"].Mode != 0o600 || got["media/aa11.png"].Mode != 0o644 {
		t.Errorf("modes not recorded: %v %v", got["auth/token_secret"].Mode, got["media/aa11.png"].Mode)
	}
	ex := excluded(plan)
	wantEx := map[string]string{
		"logs/":                                  ReasonLogs,
		"conduit.pid":                            ReasonPidfile,
		"conduit.pid.port":                       ReasonPidfile,
		".conduit-restart.json":                  ReasonBreadcrumb,
		"old-backup.tar.gz":                      ReasonArchive,
		"gateway.db":                             ReasonElsewhere,
		"gateway.db-wal":                         ReasonSidecar,
		"gateway.db-shm":                         ReasonSidecar,
		"gateway.search.db":                      ReasonDerived,
		"members.db-wal":                         ReasonSidecar,
		"gateway.db.backup.20260101T000000.000Z": ReasonDBBackup,
	}
	for p, r := range wantEx {
		if ex[p] != r {
			t.Errorf("exclusion %s = %q, want %q", p, ex[p], r)
		}
		if _, ok := got[strings.TrimSuffix(p, "/")]; ok {
			t.Errorf("%s both planned and excluded", p)
		}
	}
	if !plan.ContainsSecrets() {
		t.Error("plan with token_secret does not report secrets")
	}
	// Walk order, so two scans of the same tree archive in the same order.
	again, err := Scan(Options{
		Root:           root,
		Elsewhere:      []string{filepath.Join(root, "gateway.db")},
		Derived:        []string{filepath.Join(root, "gateway.search.db")},
		IncludeSecrets: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := range plan.Entries {
		if plan.Entries[i].Rel != again.Entries[i].Rel {
			t.Fatalf("scan order not stable at %d: %s vs %s", i, plan.Entries[i].Rel, again.Entries[i].Rel)
		}
	}
}

func TestScan_NoSecrets(t *testing.T) {
	root := syntheticDataDir(t)
	plan, err := Scan(Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	got := rels(plan)
	for _, secret := range []string{"auth", "auth/token_secret", "auth.json", ".env", "tls/key.pem", "tailnet/tailscaled.state", "ssh_host_key"} {
		if _, ok := got[secret]; ok {
			t.Errorf("%s planned without IncludeSecrets", secret)
		}
	}
	ex := excluded(plan)
	for _, p := range []string{"auth/", "tls/", "tailnet/", "auth.json", ".env", "ssh_host_key"} {
		if ex[p] != ReasonSecret {
			t.Errorf("%s: reason %q, want secret", p, ex[p])
		}
	}
	for _, keep := range []string{"config/approved-config-abc.sha256", "media/aa11.png", "authorized_keys", "members/m_rex.json"} {
		if _, ok := got[keep]; !ok {
			t.Errorf("%s dropped by no-secrets", keep)
		}
	}
	if plan.ContainsSecrets() {
		t.Error("no-secrets plan reports secrets")
	}
}

func TestScan_IncludeLogs(t *testing.T) {
	root := syntheticDataDir(t)
	plan, err := Scan(Options{Root: root, IncludeLogs: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rels(plan)["logs/policy-decisions.jsonl"]; !ok {
		t.Error("IncludeLogs did not keep logs/")
	}
}

func TestScan_ElsewhereDirAndArchiveAndSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	write(t, filepath.Join(root, "workspace", "SOUL.md"), "x", 0o600)
	write(t, filepath.Join(root, "out.partial"), "x", 0o600)
	write(t, filepath.Join(outside, "secret.txt"), "x", 0o600)
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skip("symlinks unsupported")
	}
	plan, err := Scan(Options{
		Root:      root,
		Elsewhere: []string{filepath.Join(root, "workspace")},
		Archives:  []string{filepath.Join(root, "out.partial")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Entries) != 0 {
		t.Fatalf("unexpected entries: %+v", plan.Entries)
	}
	ex := excluded(plan)
	if ex["workspace/"] != ReasonElsewhere || ex["out.partial"] != ReasonArchive || ex["link"] != ReasonSymlink {
		t.Fatalf("exclusions: %v", ex)
	}
}

func TestScan_SymlinkedRootIsResolved(t *testing.T) {
	real := t.TempDir()
	write(t, filepath.Join(real, "auth", "token_secret"), "k", 0o600)
	link := filepath.Join(t.TempDir(), "conduit")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("symlinks unsupported")
	}
	plan, err := Scan(Options{Root: link, IncludeSecrets: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rels(plan)["auth/token_secret"]; !ok {
		t.Fatal("symlinked data dir not walked")
	}
}

func TestScan_MissingRoot(t *testing.T) {
	_, err := Scan(Options{Root: filepath.Join(t.TempDir(), "nope")})
	if err == nil || !strings.Contains(err.Error(), ErrNoDataDir.Error()) {
		t.Fatalf("want ErrNoDataDir, got %v", err)
	}
}

func TestIsSecret(t *testing.T) {
	for rel, want := range map[string]bool{
		"auth":              true,
		"auth/token_secret": true,
		"auth/mcp_token":    true,
		"auth.json":         true,
		"tls/key.pem":       true,
		"tailnet/x":         true,
		"ssh/key":           true,
		".env":              true,
		"tui.json":          true,
		"ssh_host_key":      true,
		"media/auth.json":   false,
		"config/x.sha256":   false,
		"authorized_keys":   false,
		"members/x.json":    false,
	} {
		if got := IsSecret(rel); got != want {
			t.Errorf("IsSecret(%q) = %v, want %v", rel, got, want)
		}
	}
}

func TestModes(t *testing.T) {
	if m := FileMode("auth/token_secret", 0o644); m != 0o600 {
		t.Errorf("secret file mode %o", m)
	}
	if m := FileMode("media/a.png", 0o644); m != 0o644 {
		t.Errorf("plain file mode %o", m)
	}
	if m := FileMode("media/a.png", 0o000); m != 0o600 {
		t.Errorf("unreadable file mode %o", m)
	}
	if m := DirMode("tls", 0o755); m != 0o700 {
		t.Errorf("secret dir mode %o", m)
	}
	if m := DirMode("media", 0o500); m != 0o700 {
		t.Errorf("dir mode %o", m)
	}
}

func TestRelocateAndWithin(t *testing.T) {
	if got := Relocate("/old/data/gateway.db", "/old/data", "/new"); got != "/new/gateway.db" {
		t.Errorf("relocate: %s", got)
	}
	if got := Relocate("/elsewhere/gateway.db", "/old/data", "/new"); got != "/elsewhere/gateway.db" {
		t.Errorf("relocate outside: %s", got)
	}
	if got := Relocate("/old/datax/gateway.db", "/old/data", "/new"); got != "/old/datax/gateway.db" {
		t.Errorf("relocate sibling prefix: %s", got)
	}
	if Within("/a/b", "/a/bc") || !Within("/a/b", "/a/b/c") || !Within("/a/b", "/a/b") || Within("/a/b", "/a") {
		t.Error("Within wrong")
	}
}

func TestValidExternalName(t *testing.T) {
	for name, want := range map[string]bool{"oauth": true, "mcp_token": true, "": false, ".": false, "..": false, "a/b": false, `a\b`: false} {
		if ValidExternalName(name) != want {
			t.Errorf("ValidExternalName(%q) != %v", name, want)
		}
	}
}

func TestIsSQLite(t *testing.T) {
	dir := t.TempDir()
	fakeSQLite(t, filepath.Join(dir, "a.db"))
	write(t, filepath.Join(dir, "b.db"), "short", 0o600)
	if ok, err := IsSQLite(filepath.Join(dir, "a.db")); !ok || err != nil {
		t.Errorf("a.db: %v %v", ok, err)
	}
	if ok, err := IsSQLite(filepath.Join(dir, "b.db")); ok || err != nil {
		t.Errorf("b.db: %v %v", ok, err)
	}
	if ok, err := IsSQLite(filepath.Join(dir, "missing.db")); ok || err != nil {
		t.Errorf("missing: %v %v", ok, err)
	}
}
