package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// tarEntry is one entry for writeEntries.
type tarEntry struct {
	name     string
	data     string
	typeflag byte
	linkname string
	mode     int64
}

// writeEntries builds an archive with exactly these entries, in order.
func writeEntries(t *testing.T, path string, m *BackupManifest, entries []tarEntry) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	md, err := MarshalManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	all := append([]tarEntry{{name: "manifest.json", data: string(md)}}, entries...)
	for _, e := range all {
		if e.typeflag == 0 {
			e.typeflag = tar.TypeReg
		}
		if e.mode == 0 {
			e.mode = 0o644
		}
		hdr := &tar.Header{Name: e.name, Typeflag: e.typeflag, Linkname: e.linkname, Mode: e.mode, ModTime: time.Now()}
		if e.typeflag == tar.TypeReg {
			hdr.Size = int64(len(e.data))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if e.typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(e.data)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
}

func v2Manifest(root string) *BackupManifest {
	m := testManifest(root)
	m.Components |= ComponentDataDir | ComponentExternal
	m.OriginalPaths.DataDir = filepath.Join(root, "data")
	m.External = []ExternalPath{
		{Name: "oauth", Path: filepath.Join(root, "ext", "auth.json")},
		{Name: "tailnet", Path: filepath.Join(root, "tailnet"), Dir: true},
	}
	return m
}

// Data-directory and external entries cannot leave their roots: ../,
// absolute names, symlink and hard-link entries, a symlinked directory
// already inside the target, unknown external names.
func TestRestore_DataDirTraversalRefused(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	m := v2Manifest(root)
	dd := m.OriginalPaths.DataDir
	if err := os.MkdirAll(dd, 0o700); err != nil {
		t.Fatal(err)
	}
	symlinks := true
	if err := os.Symlink(outside, filepath.Join(dd, "sl")); err != nil {
		symlinks = false
	}
	archive := filepath.Join(root, "evil.tar.gz")
	writeEntries(t, archive, m, []tarEntry{
		{name: "datadir/", typeflag: tar.TypeDir, mode: 0o755},
		{name: "datadir/../escape1.txt", data: "PWNED"},
		{name: "datadir/a/../../escape2.txt", data: "PWNED"},
		{name: "/datadir/abs.txt", data: "PWNED"},
		{name: "/etc/escape3.txt", data: "PWNED"},
		{name: "datadir/link", typeflag: tar.TypeSymlink, linkname: outside},
		{name: "datadir/hard", typeflag: tar.TypeLink, linkname: "/etc/passwd"},
		{name: "datadir/sl/pwn.txt", data: "PWNED"},
		{name: "external/tailnet/../../escape4.txt", data: "PWNED"},
		{name: "external/../escape5.txt", data: "PWNED"},
		{name: "external/unknown", data: "PWNED"},
		{name: "external/oauth/nested", data: "PWNED"},
		{name: "datadir/ok.txt", data: "fine"},
	})
	res, err := RestoreBackup(RestoreOptions{BackupPath: archive, Force: true, SkipConfig: true, RestoreExternal: true, PlanOutput: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		filepath.Join(root, "escape1.txt"),
		filepath.Join(root, "escape2.txt"),
		filepath.Join(root, "escape4.txt"),
		filepath.Join(root, "escape5.txt"),
		filepath.Join(filepath.Dir(root), "escape4.txt"),
		filepath.Join(dd, "abs.txt"),
		filepath.Join(outside, "pwn.txt"),
		filepath.Join(dd, "hard"),
		filepath.Join(root, "ext", "auth.json", "nested"),
	} {
		if _, err := os.Lstat(p); err == nil {
			t.Errorf("escaped write landed at %s", p)
		}
	}
	if fi, err := os.Lstat(filepath.Join(dd, "link")); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		t.Error("symlink entry was created")
	}
	if got, _ := os.ReadFile(filepath.Join(dd, "ok.txt")); string(got) != "fine" {
		t.Error("legitimate data-dir file not restored")
	}
	if p := perm(t, dd); p != 0o700 {
		t.Errorf("data dir mode %o, want 0700 whatever the archive says", p)
	}
	rejected := 0
	for _, w := range res.Warnings {
		if strings.HasPrefix(w, "rejected ") {
			rejected++
		}
	}
	want := 4 // ../ (2), symlink, hard link
	if symlinks {
		want++ // symlinked directory
	}
	if rejected < want {
		t.Errorf("rejections %d, want >= %d: %v", rejected, want, res.Warnings)
	}
}

// A manifest whose external entry is not one plain name or not absolute is
// refused before anything is written.
func TestRestore_RejectsBadExternalManifest(t *testing.T) {
	root := t.TempDir()
	for _, ext := range []ExternalPath{
		{Name: "../x", Path: filepath.Join(root, "x")},
		{Name: "a/b", Path: filepath.Join(root, "x")},
		{Name: "cron", Path: filepath.Join(root, "etc", "cron.d", "x")},
		{Name: "oauth", Path: "relative/path"},
		{Name: "tailnet", Path: filepath.Join(root, "t")},          // must be a directory
		{Name: "oauth", Path: filepath.Join(root, "o"), Dir: true}, // must be a file
	} {
		m := v2Manifest(root)
		m.External = []ExternalPath{ext}
		archive := filepath.Join(root, "bad.tar.gz")
		writeEntries(t, archive, m, []tarEntry{{name: "external/" + ext.Name, data: "x"}})
		if _, err := RestoreBackup(RestoreOptions{BackupPath: archive, Force: true, SkipConfig: true, RestoreExternal: true, PlanOutput: io.Discard}); err == nil {
			t.Errorf("manifest with external %+v accepted", ext)
		}
		if _, err := os.Lstat(filepath.Join(root, "x")); err == nil {
			t.Fatal("refused manifest still wrote")
		}
	}
}

// Format 1.0 archives (no data directory) still restore as before.
func TestRestore_OldFormatArchive(t *testing.T) {
	root := t.TempDir()
	m := testManifest(root)
	m.Version = ManifestVersionV1
	m.Components |= ComponentSSHKeys
	m.OriginalPaths.SSHHostKey = filepath.Join(root, "keys", "ssh_host_key")
	archive := filepath.Join(root, "v1.tar.gz")
	writeEntries(t, archive, m, []tarEntry{
		{name: "database/gateway.db", data: "DB", mode: 0o600},
		{name: "config/config.json", data: `{"port":19999}`, mode: 0o600},
		{name: "workspace/SOUL.md", data: "# Soul"},
		{name: "ssh/ssh_host_key", data: "HOSTKEY", mode: 0o600},
	})
	if err := ValidateManifest(m); err != nil {
		t.Fatalf("1.0 manifest refused: %v", err)
	}
	if _, err := RestoreBackup(RestoreOptions{BackupPath: archive, Force: true}); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		m.OriginalPaths.Database:                               "DB",
		m.OriginalPaths.Config:                                 `{"port":19999}`,
		filepath.Join(m.OriginalPaths.WorkspaceDir, "SOUL.md"): "# Soul",
	} {
		if got, _ := os.ReadFile(path); string(got) != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	if _, err := os.Stat(m.OriginalPaths.SSHHostKey); err == nil {
		t.Error("SSH key restored without --restore-ssh-keys")
	}
	if _, err := RestoreBackup(RestoreOptions{BackupPath: archive, Force: true, RestoreSSHKeys: true}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(m.OriginalPaths.SSHHostKey); string(got) != "HOSTKEY" {
		t.Error("SSH key not restored with --restore-ssh-keys")
	}

	m.Version = "3.0"
	if err := ValidateManifest(m); err == nil {
		t.Error("unknown manifest version accepted")
	}
}

// Dry run lists the data-directory entries with their destinations and
// modes, and writes nothing.
func TestRestore_DryRunListsDataDir(t *testing.T) {
	root := t.TempDir()
	m := v2Manifest(root)
	m.ContainsSecrets = true
	archive := filepath.Join(root, "a.tar.gz")
	writeEntries(t, archive, m, []tarEntry{
		{name: "datadir/", typeflag: tar.TypeDir, mode: 0o700},
		{name: "datadir/auth/", typeflag: tar.TypeDir, mode: 0o755},
		{name: "datadir/auth/token_secret", data: "k", mode: 0o644},
		{name: "datadir/media/a.png", data: "png", mode: 0o644},
		{name: "external/oauth", data: "{}", mode: 0o644},
	})
	newDD := filepath.Join(root, "elsewhere")

	out := captureStdout(t, func() {
		res, err := RestoreBackup(RestoreOptions{BackupPath: archive, DryRun: true, DataDirPath: newDD, RestoreExternal: true})
		if err != nil {
			t.Fatal(err)
		}
		if res.FilesRestored != 3 {
			t.Errorf("would restore %d files, want 3", res.FilesRestored)
		}
	})
	for _, want := range []string{
		"contains credentials",
		"MKDIR datadir/ -> " + newDD + " (0700)",
		"MKDIR datadir/auth/ -> " + filepath.Join(newDD, "auth") + " (0700)",
		"WRITE datadir/auth/token_secret -> " + filepath.Join(newDD, "auth", "token_secret") + " (0600)",
		"WRITE datadir/media/a.png -> " + filepath.Join(newDD, "media", "a.png") + " (0644)",
		"WRITE external/oauth -> " + filepath.Join(root, "ext", "auth.json") + " (0600)",
		filepath.Join(root, "ext", "auth.json") + "  [outside --data-dir/--workspace-path]",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("dry run output lacks %q:\n%s", want, out)
		}
	}
	if _, err := os.Stat(newDD); err == nil {
		t.Error("dry run created the data directory")
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() {
		var buf bytes.Buffer
		io.Copy(&buf, r)
		done <- buf.String()
	}()
	defer func() { os.Stdout = old }()
	fn()
	w.Close()
	os.Stdout = old
	return <-done
}
