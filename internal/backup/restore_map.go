package backup

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"conduit/internal/backup/statedir"
	"conduit/internal/config"
)

// entryTarget is where one archive entry is restored.
type entryTarget struct {
	// dest is the destination path; "" with skip false means ignore.
	dest string
	// root is the directory dest must stay inside when dest is derived from
	// the (untrusted) entry name; "" when the manifest fixes dest.
	root string
	// skip counts the entry as skipped, for reason.
	skip   bool
	reason string
	// isRoot marks the directory entry of a section root (datadir/,
	// external/<name>/): created when missing, never chmodded.
	isRoot bool
	// private sections (data directory, external credentials) create
	// missing parent directories 0700.
	private bool
	// secret: restored 0600 (directories 0700).
	secret bool
	// what/where name the destination for the plan's destination list:
	// the section and its root (or the fixed file).
	what, where string
}

// restoreMapper maps archive entries to destinations for one restore.
type restoreMapper struct {
	m       *BackupManifest
	opts    RestoreOptions
	secrets map[string]bool // lower-cased SecretEntries
	access  map[string]bool // lower-cased AccessEntries
	// approvalRecords are the data-directory names of the archived
	// config's approval records (config/approved-config-<id>.*).
	approvalRecords map[string]bool
}

func newRestoreMapper(m *BackupManifest, opts RestoreOptions) restoreMapper {
	r := restoreMapper{m: m, opts: opts, secrets: map[string]bool{}, access: map[string]bool{}, approvalRecords: map[string]bool{}}
	for _, e := range m.SecretEntries {
		r.secrets[strings.ToLower(e)] = true
	}
	for _, e := range m.AccessEntries {
		r.access[strings.ToLower(e)] = true
	}
	if c := m.OriginalPaths.Config; c != "" {
		for _, p := range []string{config.ApprovedRecordPath(c, "config"), config.ApprovedStateSnapshotPath(c, "config")} {
			r.approvalRecords[strings.ToLower(filepath.ToSlash(p))] = true
		}
	}
	return r
}

// relocate moves a manifest path that lay inside the archived data
// directory to the same place under --data-dir. The manifest holds the data
// directory with symlinks resolved and the other paths as the config named
// them, so a path is also tried against the data directory's configured
// name and, for archives without one, with the symlinks of this host
// resolved.
func (r restoreMapper) relocate(p string) string {
	to := r.opts.DataDirPath
	old := r.m.OriginalPaths.DataDir
	if to == "" || p == "" || old == "" {
		return p
	}
	if statedir.Within(filepath.Clean(old), filepath.Clean(p)) {
		return statedir.Relocate(p, old, to)
	}
	if alias := r.m.OriginalPaths.DataDirAlias; alias != "" && statedir.Within(filepath.Clean(alias), filepath.Clean(p)) {
		return statedir.Relocate(p, alias, to)
	}
	if !filepath.IsAbs(p) {
		return p
	}
	if rp, ro := statedir.Resolve(p), statedir.Resolve(old); statedir.Within(ro, rp) {
		return statedir.Relocate(rp, ro, to)
	}
	return p
}

// configDest is where the config file is restored.
func (r restoreMapper) configDest() string {
	if r.opts.ConfigPath != "" {
		return r.opts.ConfigPath
	}
	return r.relocate(r.m.OriginalPaths.Config)
}

// dataDirDest is where datadir/ entries are restored ("" = nowhere).
func (r restoreMapper) dataDirDest() string {
	if r.opts.DataDirPath != "" {
		return r.opts.DataDirPath
	}
	return r.m.OriginalPaths.DataDir
}

// workspaceDest is where workspace/ entries are restored.
func (r restoreMapper) workspaceDest() string {
	if r.opts.WorkspacePath != "" {
		return r.opts.WorkspacePath
	}
	return r.relocate(r.m.OriginalPaths.WorkspaceDir)
}

func skipped(reason string) entryTarget { return entryTarget{skip: true, reason: reason} }

func fixed(what, dest string, secret bool) entryTarget {
	return entryTarget{dest: dest, secret: secret, what: what, where: dest}
}

// target maps one entry name. Entries the manifest lists as secrets are
// restored owner-only whatever section they are in.
func (r restoreMapper) target(name string) entryTarget {
	t := r.sectionTarget(name)
	if r.secrets[strings.ToLower(name)] {
		t.secret = true
	}
	return t
}

// sectionTarget maps one entry name by its section.
func (r restoreMapper) sectionTarget(name string) entryTarget {
	m, opts := r.m, r.opts
	switch {
	case name == "manifest.json":
		return entryTarget{}

	case name == "database/brain.db":
		// conduit-31jg.9: restore to the brain DB path that was backed up
		// (honours brain.path) unless the gateway DB is being relocated.
		if opts.DatabasePath != "" {
			return fixed("brain database", config.DeriveBrainDBPath(opts.DatabasePath), false)
		}
		if m.OriginalPaths.BrainDatabase != "" {
			return fixed("brain database", r.relocate(m.OriginalPaths.BrainDatabase), false)
		}
		return fixed("brain database", r.relocate(config.DeriveBrainDBPath(m.OriginalPaths.Database)), false)

	case name == "database/gateway.db":
		if opts.DatabasePath != "" {
			return fixed("gateway database", opts.DatabasePath, false)
		}
		return fixed("gateway database", r.relocate(m.OriginalPaths.Database), false)

	case strings.HasPrefix(name, "database/"):
		relName := strings.TrimPrefix(name, "database/")
		if opts.DatabasePath != "" {
			return fixed("database", opts.DatabasePath, false)
		}
		root := r.relocate(filepath.Dir(m.OriginalPaths.Database))
		return entryTarget{dest: filepath.Join(root, relName), root: root, what: "database directory", where: root}

	case strings.HasPrefix(name, "config/"):
		if opts.SkipConfig {
			return skipped("--skip-config")
		}
		dest := r.configDest()
		if path.Base(name) == "."+filepath.Base(m.OriginalPaths.Config)+".approved" {
			// The approved snapshot goes next to wherever the config goes.
			return fixed("approved config snapshot", config.ApprovedSnapshotPath(dest), false)
		}
		return fixed("config file", dest, false)

	case strings.HasPrefix(name, "workspace/"):
		rel := strings.TrimPrefix(name, "workspace/")
		baseDir := r.workspaceDest()
		return entryTarget{dest: filepath.Join(baseDir, rel), root: baseDir, what: "workspace", where: baseDir}

	case strings.HasPrefix(name, "ssh/"):
		if !opts.RestoreSSHKeys {
			return skipped("SSH key: use --restore-ssh-keys")
		}
		switch path.Base(name) {
		case sshHostKeyEntry:
			if m.OriginalPaths.SSHHostKey != "" {
				return fixed("SSH host key", r.relocate(m.OriginalPaths.SSHHostKey), true)
			}
		case sshAuthKeysEntry:
			if m.OriginalPaths.SSHAuthKeys != "" {
				return fixed("SSH authorized keys", r.relocate(m.OriginalPaths.SSHAuthKeys), true)
			}
		}
		return skipped("SSH key without an archived path")

	case strings.HasPrefix(name, "skills/"):
		// Restore skills to original paths based on directory name.
		parts := strings.SplitN(strings.TrimPrefix(name, "skills/"), "/", 2)
		if len(parts) < 2 {
			return entryTarget{}
		}
		for _, sp := range m.OriginalPaths.SkillsPaths {
			if filepath.Base(sp) == parts[0] {
				return entryTarget{dest: filepath.Join(sp, parts[1]), root: sp, what: "skills", where: sp}
			}
		}
		return skipped("skills directory not in the manifest")

	case strings.HasPrefix(name, dataDirPrefix):
		return r.dataDirTarget(name)

	case strings.HasPrefix(name, externalPrefix):
		return r.externalTarget(name)

	default:
		return entryTarget{}
	}
}

// dataDirTarget maps a datadir/ entry.
func (r restoreMapper) dataDirTarget(name string) entryTarget {
	root := r.dataDirDest()
	if root == "" {
		return skipped("archive has no data directory path")
	}
	rel := strings.TrimSuffix(strings.TrimPrefix(name, dataDirPrefix), "/")
	if rel == "" {
		return entryTarget{dest: root, root: root, isRoot: true, private: true, what: "data directory", where: root}
	}
	if r.opts.SkipConfig && r.approvalRecords[strings.ToLower(rel)] {
		return skipped("approval record of the archived config: --skip-config keeps the current one")
	}
	if (statedir.GrantsAccess(rel) || r.access[strings.ToLower(name)]) && !r.opts.RestoreSSHKeys {
		return skipped("grants SSH access: use --restore-ssh-keys")
	}
	return entryTarget{
		dest:    filepath.Join(root, filepath.FromSlash(rel)),
		root:    root,
		private: true,
		secret:  statedir.IsSecret(rel) || r.secrets[strings.ToLower(name)],
		what:    "data directory",
		where:   root,
	}
}

// externalTarget maps an external/ entry: a credential written to a path
// from the manifest, so only with --restore-external.
func (r restoreMapper) externalTarget(name string) entryTarget {
	extName, rest, _ := strings.Cut(strings.TrimPrefix(name, externalPrefix), "/")
	rest = strings.TrimSuffix(rest, "/")
	for _, e := range r.m.External {
		if e.Name != extName {
			continue
		}
		if !r.opts.RestoreExternal {
			return skipped(fmt.Sprintf("external credential for %s: use --restore-external", e.Path))
		}
		what := "external " + e.Name
		switch {
		case !e.Dir && rest == "":
			return entryTarget{dest: e.Path, private: true, secret: true, what: what, where: e.Path}
		case e.Dir && rest == "":
			return entryTarget{dest: e.Path, root: e.Path, isRoot: true, private: true, secret: true, what: what, where: e.Path}
		case e.Dir:
			return entryTarget{dest: filepath.Join(e.Path, filepath.FromSlash(rest)), root: e.Path, private: true, secret: true, what: what, where: e.Path}
		}
	}
	return skipped("not an external entry of this archive")
}

// fileMode is the mode a restored file gets.
func (t entryTarget) fileMode(archived int64) os.FileMode {
	return statedir.FileMode(t.secret, os.FileMode(archived))
}

// dirMode is the mode a restored directory gets.
func (t entryTarget) dirMode(archived int64) os.FileMode {
	if t.isRoot {
		return 0o700
	}
	return statedir.DirMode(t.secret, os.FileMode(archived))
}

// parentMode is the mode of parent directories created for an entry.
func (t entryTarget) parentMode() os.FileMode {
	if t.private || t.secret {
		return 0o700
	}
	return 0o755
}

// dangerousRoots are directories no restore may use as the root it writes
// beneath (a data directory, workspace, skills or external directory from
// the manifest or the command line).
var dangerousRoots = []string{
	"/", "/bin", "/boot", "/dev", "/etc", "/home", "/lib", "/lib64", "/opt", "/proc",
	"/root", "/run", "/sbin", "/srv", "/sys", "/tmp", "/usr", "/usr/local", "/var", "/var/lib",
	// macOS
	"/Applications", "/Library", "/System", "/Users", "/Volumes", "/private",
}

// IsDangerousRoot reports whether p is the home directory or one of
// dangerousRoots. A path and a root are the same directory when they match
// as written or with symlinks resolved, so a root that is itself a symlink
// (/etc, /tmp and /var on macOS point into /private) is refused under
// either name.
func IsDangerousRoot(p, home string) bool {
	forms := func(d string) []string {
		abs, err := filepath.Abs(d)
		if err != nil {
			abs = filepath.Clean(d)
		}
		return []string{abs, filepath.Clean(statedir.Resolve(d))}
	}
	roots := dangerousRoots
	if home != "" {
		roots = append(roots[:len(roots):len(roots)], home)
	}
	for _, got := range forms(p) {
		for _, d := range roots {
			for _, want := range forms(d) {
				if got == want {
					return true
				}
			}
		}
	}
	return false
}

// checkRoots refuses a restore whose directory roots are a system
// directory or the home directory, or whose fixed file destinations are
// "/" or relative.
func checkRoots(r restoreMapper) error {
	home, _ := os.UserHomeDir()
	dirs := map[string]string{
		"data directory": r.dataDirDest(),
		"workspace":      r.workspaceDest(),
	}
	for i, sp := range r.m.OriginalPaths.SkillsPaths {
		dirs[fmt.Sprintf("skills directory %d", i+1)] = sp
	}
	for _, e := range r.m.External {
		if e.Dir {
			dirs["external "+e.Name] = e.Path
		}
	}
	for what, p := range dirs {
		if p == "" {
			continue
		}
		if IsDangerousRoot(p, home) {
			return fmt.Errorf("refusing to restore: the %s would be %s; restore into a dedicated directory (--data-dir, --workspace-path)", what, p)
		}
	}
	files := map[string]string{
		"config file":         r.configDest(),
		"gateway database":    r.m.OriginalPaths.Database,
		"brain database":      r.m.OriginalPaths.BrainDatabase,
		"SSH host key":        r.m.OriginalPaths.SSHHostKey,
		"SSH authorized keys": r.m.OriginalPaths.SSHAuthKeys,
	}
	for _, e := range r.m.External {
		if !e.Dir {
			files["external "+e.Name] = e.Path
		}
	}
	for what, p := range files {
		if p == "" {
			continue
		}
		if !filepath.IsAbs(p) && what != "config file" {
			return fmt.Errorf("refusing to restore: the archived %s path %q is not absolute", what, p)
		}
		if filepath.Clean(p) == "/" {
			return fmt.Errorf("refusing to restore: the %s would be /", what)
		}
	}
	return nil
}
