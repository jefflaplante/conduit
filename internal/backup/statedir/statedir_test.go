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
	write(t, filepath.Join(root, "members", "m_ana", "search-index.db"), "x", 0o600)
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
		"members/m_ana/search-index.db":          ReasonDerived,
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
	for _, p := range []string{"auth/", "tls/", "tailnet/", "auth.json", ".env", "ssh_host_key", "authorized_keys"} {
		if ex[p] != ReasonSecret {
			t.Errorf("%s: reason %q, want secret", p, ex[p])
		}
	}
	for _, keep := range []string{"config/approved-config-abc.sha256", "media/aa11.png", "members/m_rex.json"} {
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

func TestScan_PluginData(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "plugin-data", "acme", "acme.db"), "x", 0o600)
	// Only the top-level directory is the plugins': the name deeper down
	// is ordinary data.
	write(t, filepath.Join(root, "media", "plugin-data", "a.png"), "x", 0o600)
	plan, err := Scan(Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if got := excluded(plan)["plugin-data/"]; got != ReasonPluginData {
		t.Errorf("plugin-data/ excluded as %q", got)
	}
	got := rels(plan)
	if _, ok := got["plugin-data/acme/acme.db"]; ok {
		t.Error("a plugin's private file was planned without IncludePluginData")
	}
	if _, ok := got["media/plugin-data/a.png"]; !ok {
		t.Error("a deeper directory of the same name was left out")
	}
	plan, err = Scan(Options{Root: root, IncludePluginData: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rels(plan)["plugin-data/acme/acme.db"]; !ok {
		t.Error("IncludePluginData did not keep plugin-data/")
	}
}

// PluginData keeps the named plugins' directories and nothing else under
// plugin-data/: other plugins, loose files and a symlink stay out, a
// database inside is marked for a snapshot and its sidecar is left out.
func TestScan_PluginDataByName(t *testing.T) {
	root := t.TempDir()
	fakeSQLite(t, filepath.Join(root, "plugin-data", "acme", "acme.db"))
	write(t, filepath.Join(root, "plugin-data", "acme", "acme.db-wal"), "WAL", 0o600)
	write(t, filepath.Join(root, "plugin-data", "acme", "notes", "a.txt"), "x", 0o600)
	write(t, filepath.Join(root, "plugin-data", "acme", "acme.lock"), "", 0o600)
	write(t, filepath.Join(root, "plugin-data", "other", "other.db"), "x", 0o600)
	write(t, filepath.Join(root, "plugin-data", "acme2", "a.txt"), "x", 0o600)
	write(t, filepath.Join(root, "plugin-data", "loose.txt"), "x", 0o600)
	if err := os.Symlink(filepath.Join(root, "plugin-data", "other"), filepath.Join(root, "plugin-data", "linked")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(root, "media", "a.png"), "x", 0o600)

	plan, err := Scan(Options{Root: root, PluginData: []string{"acme", "linked", "absent"}})
	if err != nil {
		t.Fatal(err)
	}
	got, out := rels(plan), excluded(plan)
	for _, rel := range []string{"plugin-data", "plugin-data/acme", "plugin-data/acme/acme.db", "plugin-data/acme/notes/a.txt", "media/a.png"} {
		if _, ok := got[rel]; !ok {
			t.Errorf("%s not planned", rel)
		}
	}
	if !got["plugin-data/acme/acme.db"].SQLite {
		t.Error("the plugin's database is not marked for a snapshot")
	}
	if out["plugin-data/acme/acme.db-wal"] != ReasonSidecar {
		t.Errorf("sidecar excluded as %q", out["plugin-data/acme/acme.db-wal"])
	}
	if out["plugin-data/acme/acme.lock"] != ReasonLock {
		t.Errorf("lock file excluded as %q", out["plugin-data/acme/acme.lock"])
	}
	for rel := range got {
		if strings.HasPrefix(rel, "plugin-data/") && !strings.HasPrefix(rel, "plugin-data/acme/") && rel != "plugin-data/acme" {
			t.Errorf("%s planned: only acme was named", rel)
		}
	}
	for _, rel := range []string{"plugin-data/other/", "plugin-data/acme2/", "plugin-data/loose.txt"} {
		if out[rel] != ReasonPluginData {
			t.Errorf("%s excluded as %q, want the plugin-data reason", rel, out[rel])
		}
	}
	if out["plugin-data/linked"] != ReasonSymlink {
		t.Errorf("a symlinked plugin directory excluded as %q", out["plugin-data/linked"])
	}
	if _, whole := out["plugin-data/"]; whole {
		t.Error("plugin-data/ excluded whole although a plugin was named")
	}

	// IncludePluginData still keeps everything.
	plan, err = Scan(Options{Root: root, IncludePluginData: true, PluginData: []string{"acme"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"plugin-data/other/other.db", "plugin-data/loose.txt", "plugin-data/acme/acme.db"} {
		if _, ok := rels(plan)[rel]; !ok {
			t.Errorf("IncludePluginData: %s not planned", rel)
		}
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
		"authorized_keys":   true,
		"AUTH/Token_Secret": true,
		"Auth.JSON":         true,
		".ENV":              true,
		"members/x.json":    false,
	} {
		if got := IsSecret(rel); got != want {
			t.Errorf("IsSecret(%q) = %v, want %v", rel, got, want)
		}
	}
}

func TestModes(t *testing.T) {
	for _, c := range []struct {
		secret bool
		in     fs.FileMode
		file   fs.FileMode
		dir    fs.FileMode
	}{
		{true, 0o644, 0o600, 0o700},
		{true, 0o777, 0o600, 0o700},
		{false, 0o644, 0o644, 0o744},
		{false, 0o755, 0o755, 0o755},
		{false, 0o666, 0o644, 0o744},
		{false, 0o777, 0o755, 0o755},
		{false, 0o000, 0o600, 0o700},
		{false, 0o640, 0o640, 0o740},
		{false, 0o750, 0o750, 0o750},
	} {
		if got := FileMode(c.secret, c.in); got != c.file {
			t.Errorf("FileMode(%v, %o) = %o, want %o", c.secret, c.in, got, c.file)
		}
		if got := DirMode(c.secret, c.in); got != c.dir {
			t.Errorf("DirMode(%v, %o) = %o, want %o", c.secret, c.in, got, c.dir)
		}
	}
}

func TestGrantsAccessAndPartial(t *testing.T) {
	if !GrantsAccess("authorized_keys") || !GrantsAccess("ssh/AUTHORIZED_KEYS") || GrantsAccess("authorized_keys.bak") {
		t.Error("GrantsAccess wrong")
	}
	if !IsPartialArchive(".conduit-backup-123.partial") || IsPartialArchive("conduit-backup-123.partial") {
		t.Error("IsPartialArchive wrong")
	}
}

// Credential files named by the config are secrets wherever they lie.
func TestScan_ConfigNamedSecrets(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "keys", "id_tool"), "PRIVATE", 0o600)
	write(t, filepath.Join(root, "kube", "config"), "KUBE", 0o600)
	write(t, filepath.Join(root, "conduit.env"), "X=1", 0o600)
	write(t, filepath.Join(root, "media", "a.png"), "png", 0o644)
	write(t, filepath.Join(root, "sub", ".conduit-backup-42.partial"), "x", 0o600)
	secrets := []string{filepath.Join(root, "keys", "id_tool"), filepath.Join(root, "kube"), filepath.Join(root, "conduit.env")}

	plan, err := Scan(Options{Root: root, SecretPaths: secrets})
	if err != nil {
		t.Fatal(err)
	}
	got := rels(plan)
	for _, rel := range []string{"keys/id_tool", "kube", "kube/config", "conduit.env"} {
		if _, ok := got[rel]; ok {
			t.Errorf("config-named secret %s planned under no-secrets", rel)
		}
	}
	ex := excluded(plan)
	if ex["keys/id_tool"] != ReasonSecret || ex["kube/"] != ReasonSecret || ex["conduit.env"] != ReasonSecret {
		t.Errorf("exclusions: %v", ex)
	}
	if ex["sub/.conduit-backup-42.partial"] != ReasonArchive {
		t.Errorf("partial archive not excluded: %v", ex)
	}

	plan, err = Scan(Options{Root: root, SecretPaths: secrets, IncludeSecrets: true})
	if err != nil {
		t.Fatal(err)
	}
	got = rels(plan)
	if !got["keys/id_tool"].Secret || !got["kube/config"].Secret || got["media/a.png"].Secret {
		t.Errorf("secret flags: %+v", got)
	}
}

// An unreadable file is planned (the archiver skips it with a warning)
// instead of failing the scan.
func TestScan_UnreadableFileDoesNotFail(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	root := t.TempDir()
	write(t, filepath.Join(root, "locked"), "x", 0o000)
	plan, err := Scan(Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := rels(plan)["locked"]; !ok {
		t.Error("unreadable file not planned")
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

// Camera stills stay out, whichever switches are set; a directory of the
// same name further down is ordinary data.
func TestScan_CameraStills(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "camera-stills", "1.jpg"), "x", 0o600)
	write(t, filepath.Join(root, "media", "camera-stills", "a.png"), "x", 0o600)
	plan, err := Scan(Options{Root: root, IncludeLogs: true, IncludePluginData: true})
	if err != nil {
		t.Fatal(err)
	}
	got := rels(plan)
	if _, ok := got["camera-stills/1.jpg"]; ok || excluded(plan)["camera-stills/"] != ReasonStills {
		t.Errorf("stills planned, or no reason given: %v", excluded(plan))
	}
	if _, ok := got["media/camera-stills/a.png"]; !ok {
		t.Error("a deeper directory of the same name was left out")
	}
}
