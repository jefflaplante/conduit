// Package statedir decides which files under the gateway's data directory
// (internal/datadir: CONDUIT_DATA_DIR, then config data_dir, then
// ~/.conduit) go into a backup archive, and with which file modes they are
// restored.
//
// The rule is include-by-default: everything under the data directory is
// archived except the documented exclusions below, so state that a later
// change adds there (a new subdirectory, a new key file) is backed up without
// anyone remembering to list it. Exclusions are transient files (pidfile,
// restart breadcrumb, logs unless asked for), derived data the gateway
// rebuilds (search and vector indexes), files that a backup archives in their
// own section (the gateway and brain databases, the config file, the
// workspace), SQLite sidecars (the database itself is snapshotted), earlier
// backups, and anything that is not a regular file or directory (symlinks
// are not followed).
//
// The package is stdlib-only; the SQLite snapshot itself is done by the
// caller (internal/backup), which knows the driver.
package statedir

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Exclusion reasons, shown in the manifest and by `conduit backup list`.
const (
	ReasonPidfile    = "transient: process id file"
	ReasonBreadcrumb = "transient: restart breadcrumb"
	ReasonLogs       = "transient: logs (use --include-logs to keep)"
	ReasonPluginData = "plugins' private data (use --include-plugin-data, or `backup` in the plugin's config entry, to keep)"
	ReasonSidecar    = "SQLite sidecar: the database is snapshotted consistently instead"
	ReasonLock       = "transient: a plugin's lock file"
	ReasonInvite     = "transient: a member's invite, good for hours"
	ReasonElsewhere  = "archived in its own section of the backup"
	ReasonStills     = "camera stills: large, private and kept for weeks only"
	ReasonDerived    = "derived: index rebuilt by the gateway"
	ReasonArchive    = "backup archive"
	ReasonDBBackup   = "maintenance database backup (a redundant copy)"
	ReasonSecret     = "credential left out by --no-secrets"
	ReasonSymlink    = "symlink: not followed"
	ReasonIrregular  = "not a regular file or directory"
)

// Rules is the exclusion policy in words, for `conduit backup list` and the
// docs. Keep it in step with Scan.
var Rules = []string{
	"conduit.pid, *.pid.port: " + ReasonPidfile,
	".conduit-restart.json: " + ReasonBreadcrumb,
	"logs/: " + ReasonLogs,
	"plugin-data/ and members/<id>/plugin-data/: " + ReasonPluginData,
	"camera-stills/: " + ReasonStills,
	"*-wal, *-shm, *-journal beside a database: " + ReasonSidecar,
	"plugin-data/<name>/**/*.lock, for members too: " + ReasonLock,
	"members/invites/: " + ReasonInvite,
	"gateway.db, brain.db, config file, workspace, skills: " + ReasonElsewhere,
	"search.db, vector index and members/<id>/search-index.db: " + ReasonDerived,
	"*.tar.gz, *.tgz, their .tar.gz.sha256 verification files, .conduit-backup-*.partial and the archive being written: " + ReasonArchive,
	"<db>.backup.<timestamp>: " + ReasonDBBackup,
	"symlinks, sockets, devices: " + ReasonIrregular,
}

// secretDirs and secretFiles are the credential locations under the data
// directory: the token-signing key and MCP token (auth/), the TLS private key
// and ACME account (tls/), the tailnet node key (tailnet/), SSH server keys
// and the default authorized_keys (ssh/, ssh_host_key, authorized_keys: the
// latter is not secret but grants access, so it is handled like one), the
// OAuth store (auth.json), the environment file (.env) and the TUI client's
// token (tui.json). Names compare case-insensitively, so a case-insensitive
// file system cannot sneak a variant past the check.
var (
	secretDirs  = map[string]bool{"auth": true, "tls": true, "tailnet": true, "ssh": true}
	secretFiles = map[string]bool{
		"auth.json": true, ".env": true, "tui.json": true,
		"ssh_host_key": true, "ssh_host_key.pub": true, "authorized_keys": true,
	}
)

// IsSecret reports whether rel (slash-separated, relative to the data
// directory) holds credentials.
func IsSecret(rel string) bool {
	rel = strings.ToLower(strings.TrimPrefix(filepath.ToSlash(filepath.Clean(rel)), "./"))
	top, _, nested := strings.Cut(rel, "/")
	if nested || secretDirs[top] {
		return secretDirs[top]
	}
	return secretFiles[rel]
}

// GrantsAccess reports whether restoring rel would grant someone access
// (an SSH authorized_keys file, at any depth).
func GrantsAccess(rel string) bool {
	return strings.EqualFold(path.Base(filepath.ToSlash(rel)), "authorized_keys")
}

// IsPartialArchive reports whether name is a backup archive being written
// (CreateBackup's temporary file).
func IsPartialArchive(name string) bool {
	return strings.HasPrefix(name, ".conduit-backup-") && strings.HasSuffix(name, ".partial")
}

// PluginDataDir is the data directory's subdirectory that holds plugins'
// private data (config.PluginDataDirName; this package is stdlib only).
const PluginDataDir = "plugin-data"

// splitPluginData splits a path in a plugin-data directory, the owner's or
// a member's (members/<id>/plugin-data), into that directory and the rest
// ("" for the directory itself). ok is false elsewhere.
func splitPluginData(rel string) (dir, rest string, ok bool) {
	parts := strings.Split(rel, "/")
	n := 0
	switch {
	case parts[0] == PluginDataDir:
		n = 1
	case len(parts) > 2 && parts[0] == "members" && parts[2] == PluginDataDir:
		n = 3
	default:
		return "", "", false
	}
	return strings.Join(parts[:n], "/"), strings.Join(parts[n:], "/"), true
}

// StillsDir holds the pictures of camera detections
// (camera/detections.DirName).
const StillsDir = "camera-stills"

// Options configures Scan. Paths may be relative or contain symlinks; they
// are resolved before comparison.
type Options struct {
	// Root is the data directory.
	Root string
	// Elsewhere are files or directories the backup archives in their own
	// section (databases, config file and snapshot, workspace, skills).
	// A database listed here also has its -wal/-shm/-journal excluded.
	Elsewhere []string
	// Derived are index databases (search, vector) that the gateway rebuilds.
	Derived []string
	// Archives are the output archive and its temporary file.
	Archives []string
	// IncludeLogs keeps logs/.
	IncludeLogs bool
	// IncludePluginData keeps plugin-data/, the private directories of
	// plugins (config plugins.entries[].private_data).
	IncludePluginData bool
	// PluginData names the plugins whose own directory,
	// plugin-data/<name>, is kept without IncludePluginData (config
	// plugins.entries[] with private_data and backup). The rest of
	// plugin-data/ stays out. Both hold for members' own instances too
	// (members/<id>/plugin-data).
	PluginData []string
	// IncludeSecrets keeps credential files (IsSecret and SecretPaths).
	IncludeSecrets bool
	// SecretPaths are further credential files or directories (named by the
	// config: secrets_file, key files, ...). Anything at or under them is a
	// secret wherever it lies in the data directory.
	SecretPaths []string
}

// Entry is one file or directory to archive.
type Entry struct {
	// Rel is the slash-separated path relative to the data directory.
	Rel  string
	Path string
	Mode fs.FileMode // permission bits
	Dir  bool
	// SQLite marks a database file: snapshot it, never copy it raw.
	SQLite bool
	Secret bool
	// Info is what the scan saw (Lstat): the archiver checks that the file
	// it opens is still this one.
	Info fs.FileInfo
}

// Exclusion is a path under the data directory that is not archived.
type Exclusion struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Plan is the result of Scan.
type Plan struct {
	Root     string
	Entries  []Entry
	Excluded []Exclusion
}

// ContainsSecrets reports whether any planned file holds credentials.
func (p *Plan) ContainsSecrets() bool {
	for _, e := range p.Entries {
		if e.Secret && !e.Dir {
			return true
		}
	}
	return false
}

// ErrNoDataDir is returned by Scan when the data directory does not exist.
var ErrNoDataDir = errors.New("data directory does not exist")

// Scan walks the data directory and returns what to archive and what is left
// out, in lexical order.
func Scan(opts Options) (*Plan, error) {
	root, err := filepath.Abs(opts.Root)
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	} else if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrNoDataDir, root)
	} else {
		return nil, err
	}
	if fi, err := os.Stat(root); err != nil {
		return nil, err
	} else if !fi.IsDir() {
		return nil, fmt.Errorf("data directory %s is not a directory", root)
	}

	elsewhere := resolveSet(opts.Elsewhere)
	derived := resolveSet(opts.Derived)
	archives := resolveSet(opts.Archives)
	secretPaths := resolveSet(opts.SecretPaths)
	isSecret := func(path, rel string) bool {
		if IsSecret(rel) {
			return true
		}
		for p := range secretPaths {
			if Within(p, path) {
				return true
			}
		}
		return false
	}
	databases := map[string]bool{}
	for p := range elsewhere {
		databases[p] = true
	}
	for p := range derived {
		databases[p] = true
	}

	keptPlugins := map[string]bool{}
	if !opts.IncludePluginData {
		for _, name := range opts.PluginData {
			keptPlugins[name] = true
		}
	}
	// pluginDataLeft: rel is a plugin-data directory of which nothing is
	// kept, or directly inside one and not a directory that is.
	pluginDataLeft := func(rel string, dir bool) bool {
		_, rest, ok := splitPluginData(rel)
		if !ok || opts.IncludePluginData || strings.Contains(rest, "/") {
			return false
		}
		if rest == "" {
			return dir && len(keptPlugins) == 0
		}
		return !dir || !keptPlugins[rest]
	}

	plan := &Plan{Root: root}
	exclude := func(rel string, dir bool, reason string) {
		if dir {
			rel += "/"
		}
		plan.Excluded = append(plan.Excluded, Exclusion{Path: rel, Reason: reason})
	}

	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == root {
			return nil
		}
		relOS, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel := filepath.ToSlash(relOS)
		atTop := !strings.Contains(rel, "/")
		name := d.Name()
		_, _, inPlugin := splitPluginData(rel)

		switch {
		case d.Type()&fs.ModeSymlink != 0:
			exclude(rel, false, ReasonSymlink)
			return nil
		case d.IsDir():
			reason := ""
			switch {
			case elsewhere[path]:
				reason = ReasonElsewhere
			case derived[path]:
				reason = ReasonDerived
			case atTop && name == "logs" && !opts.IncludeLogs:
				reason = ReasonLogs
			case atTop && name == StillsDir:
				reason = ReasonStills
			case pluginDataLeft(rel, true):
				reason = ReasonPluginData
			case !opts.IncludeSecrets && isSecret(path, rel):
				reason = ReasonSecret
			}
			if reason != "" {
				exclude(rel, true, reason)
				return fs.SkipDir
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			plan.Entries = append(plan.Entries, Entry{Rel: rel, Path: path, Mode: info.Mode().Perm(), Dir: true, Secret: isSecret(path, rel), Info: info})
			return nil
		case !d.Type().IsRegular():
			exclude(rel, false, ReasonIrregular)
			return nil
		}

		reason := ""
		switch {
		case elsewhere[path]:
			reason = ReasonElsewhere
		case derived[path], isMemberIndex(rel):
			reason = ReasonDerived
		case strings.HasPrefix(rel, "members/invites/"):
			// Good for hours at most: one restored could be used again.
			reason = ReasonInvite
		case pluginDataLeft(rel, false):
			// A loose file beside the plugins' directories is nobody's.
			reason = ReasonPluginData
		case archives[path] || IsPartialArchive(name) || strings.HasSuffix(name, ".tar.gz") || strings.HasSuffix(name, ".tgz") || strings.HasSuffix(name, ".tar.gz.sha256"):
			reason = ReasonArchive
		case atTop && (name == "conduit.pid" || strings.HasSuffix(name, ".pid") || strings.HasSuffix(name, ".pid.port")):
			reason = ReasonPidfile
		case atTop && name == ".conduit-restart.json":
			reason = ReasonBreadcrumb
		case isSidecar(path, databases):
			reason = ReasonSidecar
		case inPlugin && strings.HasSuffix(name, ".lock"):
			// Held while the plugin runs; it says nothing once restored.
			reason = ReasonLock
		case !opts.IncludeSecrets && isSecret(path, rel):
			reason = ReasonSecret
		}
		sqlite := false
		if reason == "" {
			// An unreadable file is still planned: the archiver skips it
			// with a warning instead of failing the whole backup.
			sqlite, _ = IsSQLite(path)
			if sqlite && strings.Contains(name, ".backup.") {
				reason = ReasonDBBackup
			}
		}
		if reason != "" {
			exclude(rel, false, reason)
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		plan.Entries = append(plan.Entries, Entry{Rel: rel, Path: path, Mode: info.Mode().Perm(), SQLite: sqlite, Secret: isSecret(path, rel), Info: info})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return plan, nil
}

// sqliteSidecars are the files SQLite keeps beside a database.
var sqliteSidecars = []string{"-wal", "-shm", "-journal"}

// isSidecar reports whether path is a -wal/-shm/-journal file of a known
// database or of an existing SQLite file next to it.
func isSidecar(path string, databases map[string]bool) bool {
	for _, sfx := range sqliteSidecars {
		if !strings.HasSuffix(path, sfx) {
			continue
		}
		db := strings.TrimSuffix(path, sfx)
		if databases[db] {
			return true
		}
		if ok, err := IsSQLite(db); err == nil && ok {
			return true
		}
	}
	return false
}

// sqliteMagic is the first 16 bytes of every SQLite 3 database file.
var sqliteMagic = []byte("SQLite format 3\x00")

// IsSQLite reports whether path is a SQLite database (by its header). A
// missing file is not an error: it reports false.
func IsSQLite(path string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer f.Close()
	head := make([]byte, len(sqliteMagic))
	if _, err := io.ReadFull(f, head); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false, nil
		}
		return false, err
	}
	return bytes.Equal(head, sqliteMagic), nil
}

// resolveSet returns the absolute, symlink-resolved forms of paths.
func resolveSet(paths []string) map[string]bool {
	out := make(map[string]bool, len(paths))
	for _, p := range paths {
		if p == "" {
			continue
		}
		out[Resolve(p)] = true
	}
	return out
}

// Resolve returns p made absolute with symlinks resolved in its longest
// existing prefix (the rest is appended unchanged).
func Resolve(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	var rest []string
	cur := abs
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(append([]string{resolved}, rest...)...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		rest = append([]string{filepath.Base(cur)}, rest...)
		cur = parent
	}
}

// Within reports whether p is root or lies under it. Both are compared as
// given (clean them or Resolve them first).
func Within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

// Relocate maps p from under oldRoot to the same place under newRoot. A path
// outside oldRoot, or an empty newRoot, is returned unchanged.
func Relocate(p, oldRoot, newRoot string) string {
	if p == "" || oldRoot == "" || newRoot == "" {
		return p
	}
	cp, co := filepath.Clean(p), filepath.Clean(oldRoot)
	if !Within(co, cp) {
		return p
	}
	rel, _ := filepath.Rel(co, cp)
	return filepath.Join(newRoot, rel)
}

// FileMode is the mode a restored file gets: the archived permission bits
// with owner read/write set and group/other write cleared; exactly 0600
// when the file holds credentials.
func FileMode(secret bool, archived fs.FileMode) fs.FileMode {
	if secret {
		return 0o600
	}
	return (archived.Perm() | 0o600) &^ 0o022
}

// DirMode is the mode a restored directory gets: the archived permission
// bits with owner rwx set and group/other write cleared; exactly 0700 for
// credential directories.
func DirMode(secret bool, archived fs.FileMode) fs.FileMode {
	if secret {
		return 0o700
	}
	return (archived.Perm() | 0o700) &^ 0o022
}

// isMemberIndex: rel is a member's search index (internal/memberindex) or a
// sidecar of it. The gateway builds it again.
func isMemberIndex(rel string) bool {
	parts := strings.Split(rel, "/")
	return len(parts) == 3 && parts[0] == "members" && strings.HasPrefix(parts[2], "search-index.db")
}
