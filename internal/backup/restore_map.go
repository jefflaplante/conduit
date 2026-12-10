package backup

import (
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
	// skip counts the entry as skipped (an option left it out).
	skip bool
	// isRoot marks the directory entry of a section root (datadir/,
	// external/<name>/): created, never validated against itself.
	isRoot bool
	// private sections (data directory, external credentials) create
	// missing parent directories 0700 and apply statedir's modes.
	private bool
	// dataRel is the path relative to the data directory (datadir/ only).
	dataRel string
	// external marks an external/ entry (always a credential).
	external bool
}

// restoreMapper maps archive entries to destinations for one restore.
type restoreMapper struct {
	m    *BackupManifest
	opts RestoreOptions
}

// relocate moves a manifest path that lay inside the archived data
// directory to the same place under --data-dir.
func (r restoreMapper) relocate(p string) string {
	if r.opts.DataDirPath == "" {
		return p
	}
	return statedir.Relocate(p, r.m.OriginalPaths.DataDir, r.opts.DataDirPath)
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

// target maps one entry name.
func (r restoreMapper) target(name string) entryTarget {
	m, opts := r.m, r.opts
	switch {
	case name == "manifest.json":
		return entryTarget{}

	case name == "database/brain.db":
		// conduit-31jg.9: restore to the brain DB path that was backed up
		// (honours brain.path) unless the gateway DB is being relocated.
		if opts.DatabasePath != "" {
			return entryTarget{dest: config.DeriveBrainDBPath(opts.DatabasePath)}
		}
		if m.OriginalPaths.BrainDatabase != "" {
			return entryTarget{dest: r.relocate(m.OriginalPaths.BrainDatabase)}
		}
		return entryTarget{dest: r.relocate(config.DeriveBrainDBPath(m.OriginalPaths.Database))}

	case name == "database/gateway.db":
		if opts.DatabasePath != "" {
			return entryTarget{dest: opts.DatabasePath}
		}
		return entryTarget{dest: r.relocate(m.OriginalPaths.Database)}

	case strings.HasPrefix(name, "database/"):
		relName := strings.TrimPrefix(name, "database/")
		if opts.DatabasePath != "" {
			return entryTarget{dest: opts.DatabasePath}
		}
		root := r.relocate(filepath.Dir(m.OriginalPaths.Database))
		return entryTarget{dest: filepath.Join(root, relName), root: root}

	case strings.HasPrefix(name, "config/"):
		if opts.SkipConfig {
			return entryTarget{skip: true}
		}
		dest := r.configDest()
		if path.Base(name) == "."+filepath.Base(m.OriginalPaths.Config)+".approved" {
			// The approved snapshot goes next to wherever the config goes.
			return entryTarget{dest: config.ApprovedSnapshotPath(dest)}
		}
		return entryTarget{dest: dest}

	case strings.HasPrefix(name, "workspace/"):
		rel := strings.TrimPrefix(name, "workspace/")
		baseDir := r.relocate(m.OriginalPaths.WorkspaceDir)
		if opts.WorkspacePath != "" {
			baseDir = opts.WorkspacePath
		}
		return entryTarget{dest: filepath.Join(baseDir, rel), root: baseDir}

	case strings.HasPrefix(name, "ssh/"):
		if !opts.RestoreSSHKeys {
			return entryTarget{skip: true}
		}
		switch path.Base(name) {
		case sshHostKeyEntry:
			if m.OriginalPaths.SSHHostKey != "" {
				return entryTarget{dest: r.relocate(m.OriginalPaths.SSHHostKey)}
			}
		case sshAuthKeysEntry:
			if m.OriginalPaths.SSHAuthKeys != "" {
				return entryTarget{dest: r.relocate(m.OriginalPaths.SSHAuthKeys)}
			}
		}
		return entryTarget{skip: true}

	case strings.HasPrefix(name, "skills/"):
		// Restore skills to original paths based on directory name.
		parts := strings.SplitN(strings.TrimPrefix(name, "skills/"), "/", 2)
		if len(parts) < 2 {
			return entryTarget{}
		}
		for _, sp := range m.OriginalPaths.SkillsPaths {
			if filepath.Base(sp) == parts[0] {
				return entryTarget{dest: filepath.Join(sp, parts[1]), root: sp}
			}
		}
		return entryTarget{skip: true}

	case strings.HasPrefix(name, dataDirPrefix):
		root := r.dataDirDest()
		if root == "" {
			return entryTarget{skip: true}
		}
		rel := strings.TrimSuffix(strings.TrimPrefix(name, dataDirPrefix), "/")
		if rel == "" {
			return entryTarget{dest: root, root: root, isRoot: true, private: true}
		}
		return entryTarget{dest: filepath.Join(root, filepath.FromSlash(rel)), root: root, private: true, dataRel: rel}

	case strings.HasPrefix(name, externalPrefix):
		extName, rest, _ := strings.Cut(strings.TrimPrefix(name, externalPrefix), "/")
		rest = strings.TrimSuffix(rest, "/")
		for _, e := range m.External {
			if e.Name != extName {
				continue
			}
			switch {
			case !e.Dir && rest == "":
				return entryTarget{dest: e.Path, private: true, external: true}
			case e.Dir && rest == "":
				return entryTarget{dest: e.Path, root: e.Path, isRoot: true, private: true, external: true}
			case e.Dir:
				return entryTarget{dest: filepath.Join(e.Path, filepath.FromSlash(rest)), root: e.Path, private: true, external: true}
			}
		}
		return entryTarget{skip: true}

	default:
		return entryTarget{}
	}
}

// fileMode is the mode a restored file gets; 0 keeps the archived mode.
func (t entryTarget) fileMode(archived int64) os.FileMode {
	mode := os.FileMode(archived).Perm()
	switch {
	case t.dataRel != "":
		return statedir.FileMode(t.dataRel, mode)
	case t.external:
		return (mode | 0o600) &^ 0o077
	}
	return 0
}

// dirMode is the mode a restored directory entry gets.
func (t entryTarget) dirMode(archived int64) os.FileMode {
	mode := os.FileMode(archived).Perm()
	switch {
	case t.isRoot:
		return 0o700
	case t.dataRel != "":
		return statedir.DirMode(t.dataRel, mode)
	case t.external:
		return 0o700
	}
	return mode | 0o700
}

// parentMode is the mode of parent directories created for an entry.
func (t entryTarget) parentMode() os.FileMode {
	if t.private {
		return 0o700
	}
	return 0o755
}
