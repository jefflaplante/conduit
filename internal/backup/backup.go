package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"conduit/internal/backup/statedir"
	"conduit/internal/config"
	"conduit/internal/datadir"

	_ "modernc.org/sqlite"
)

// CreateBackup produces a .tar.gz archive with everything needed to restore
// a working install: the gateway and brain databases (consistent snapshots),
// the config file and its approved snapshot, the workspace, the data
// directory (statedir decides what is left out and why), credentials the
// config keeps outside the data directory, SSH keys named by the config and,
// on request, skills. With NoSecrets, credential files are left out.
//
// The archive is written to a 0600 temporary file next to the output and
// renamed into place only when complete. manifest.json is the last entry,
// so it can record every exclusion and warning found while writing; readers
// find it wherever it is.
func CreateBackup(ctx context.Context, opts BackupOptions) (*BackupResult, error) {
	start := time.Now()

	if opts.NoSecrets && opts.IncludeSSHKeys {
		return nil, fmt.Errorf("--include-ssh-keys and --no-secrets contradict each other (SSH private keys are secrets)")
	}

	cfg, err := config.Load(opts.ConfigPath)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}

	configDir, err := filepath.Abs(filepath.Dir(opts.ConfigPath))
	if err != nil {
		return nil, fmt.Errorf("resolve config dir: %w", err)
	}
	resolve := func(p string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(configDir, p)
	}

	// Resolve database path relative to config directory.
	dbPath := resolve(cfg.Database.Path)

	// Resolve workspace dir.
	wsDir := cfg.Workspace.ContextDir
	if wsDir == "" {
		wsDir = "./workspace"
	}
	wsDir = resolve(wsDir)

	absConfigPath, err := filepath.Abs(opts.ConfigPath)
	if err != nil {
		return nil, fmt.Errorf("resolve config path: %w", err)
	}

	// Determine output path.
	outPath := opts.OutputPath
	if outPath == "" {
		outPath = fmt.Sprintf("conduit-backup-%s.tar.gz", time.Now().Format("20060102-150405"))
	}
	outPath, err = filepath.Abs(outPath)
	if err != nil {
		return nil, fmt.Errorf("resolve output path: %w", err)
	}

	cleanStaleSnapshotDirs(os.TempDir(), start)

	// The archive holds credentials: write it 0600 (CreateTemp's mode) under
	// a temporary name and rename it into place when complete, so neither an
	// existing file's looser mode nor a failed run leaves a readable or
	// truncated archive at outPath.
	outFile, err := os.CreateTemp(filepath.Dir(outPath), ".conduit-backup-*.partial")
	if err != nil {
		return nil, fmt.Errorf("create output file: %w", err)
	}
	partial := outFile.Name()
	committed := false
	defer func() {
		if !committed {
			outFile.Close()
			os.Remove(partial)
		}
	}()

	// Snapshots go to a private temp dir (MkdirTemp: 0700).
	tmpDir, err := os.MkdirTemp("", snapshotDirPrefix+"*")
	if err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	components := ComponentDatabase | ComponentConfig | ComponentWorkspace
	result := &BackupResult{ArchivePath: outPath}

	dbSnapshotPath := filepath.Join(tmpDir, "gateway.db")
	dbInfo, err := snapshotDatabase(ctx, dbPath, dbSnapshotPath)
	if err != nil {
		return nil, fmt.Errorf("snapshot database: %w", err)
	}

	// Snapshot brain database if it exists. conduit-31jg.9: honour
	// brain.path (as the gateway does) instead of only the path derived from
	// database.path; relative paths resolve against the config directory like
	// database.path above.
	brainDBPath := cfg.Brain.Path
	if brainDBPath == "" {
		brainDBPath = config.DeriveBrainDBPath(dbPath)
	} else {
		brainDBPath = resolve(brainDBPath)
	}
	var brainSnapshotPath string
	if _, err := os.Stat(brainDBPath); err == nil {
		brainSnapshotPath = filepath.Join(tmpDir, "brain.db")
		if _, snErr := snapshotDatabase(ctx, brainDBPath, brainSnapshotPath); snErr != nil {
			log.Printf("WARNING: failed to snapshot brain database: %v", snErr)
			result.Warnings = append(result.Warnings, fmt.Sprintf("brain database %s not archived: %v", brainDBPath, snErr))
			brainSnapshotPath = ""
		} else {
			components |= ComponentBrainDB
		}
	}

	paths := OriginalPaths{
		Config:       absConfigPath,
		Database:     dbPath,
		WorkspaceDir: wsDir,
	}
	if brainSnapshotPath != "" {
		paths.BrainDatabase = brainDBPath
	}
	if snap := config.ApprovedSnapshotPath(absConfigPath); fileExists(snap) {
		paths.ConfigSnapshot = snap
	}

	var skillsDirs []string
	if opts.IncludeSkills && cfg.Skills.Enabled {
		components |= ComponentSkills
		paths.SkillsPaths = cfg.Skills.SearchPaths
		for _, sp := range cfg.Skills.SearchPaths {
			skillsDirs = append(skillsDirs, resolve(sp))
		}
	}

	// Credential files the config names: secrets wherever they lie.
	credentials := credentialPaths(cfg, resolve)

	// The data directory, as the gateway resolves it.
	dd, err := datadir.New(cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("resolve data directory: %w", err)
	}
	elsewhere := append([]string{dbPath, brainDBPath, absConfigPath, paths.ConfigSnapshot, wsDir}, skillsDirs...)
	plan, err := statedir.Scan(statedir.Options{
		Root:      dd.Root(),
		Elsewhere: elsewhere,
		Derived: []string{
			searchDBPath(cfg, dbPath, resolve),
			vectorDBPath(cfg, dbPath, resolve),
		},
		Archives:          []string{outPath, partial},
		IncludeLogs:       opts.IncludeLogs,
		IncludePluginData: opts.IncludePluginData,
		PluginData:        cfg.Plugins.BackupDataNames(),
		IncludeSecrets:    !opts.NoSecrets,
		SecretPaths:       credentials,
	})
	switch {
	case errors.Is(err, statedir.ErrNoDataDir):
		result.Warnings = append(result.Warnings, fmt.Sprintf("data directory not found: %s", dd.Root()))
		plan = nil
	case err != nil:
		return nil, fmt.Errorf("scan data directory: %w", err)
	default:
		components |= ComponentDataDir
		paths.DataDir = plan.Root
		if abs, absErr := filepath.Abs(dd.Root()); absErr == nil && abs != plan.Root {
			paths.DataDirAlias = abs
		}
		result.DataDir = plan.Root
		result.Excluded = append(result.Excluded, plan.Excluded...)
	}

	dataRoot := ""
	if plan != nil {
		dataRoot = plan.Root
	}
	external, extExcluded := externalPaths(cfg, resolve, dataRoot, !opts.NoSecrets)
	result.Excluded = append(result.Excluded, extExcluded...)
	if len(external) > 0 {
		components |= ComponentExternal
	}

	var sshKeys []sshKey
	if !opts.NoSecrets {
		sshKeys = configuredSSHKeys(cfg, resolve, dataRoot)
		for _, k := range sshKeys {
			components |= ComponentSSHKeys
			switch k.entry {
			case sshHostKeyEntry:
				paths.SSHHostKey = k.path
			case sshAuthKeysEntry:
				paths.SSHAuthKeys = k.path
			}
		}
	}
	result.Components = components

	// Never write the archive into a tree it includes whole.
	trees, err := resolveTrees(cfg, opts.ConfigPath, false)
	if err != nil {
		return nil, err
	}
	trees.Skills = nil
	for _, d := range skillsDirs {
		trees.Skills = append(trees.Skills, statedir.Resolve(d))
	}
	if err := trees.CheckOutput(outPath, false); err != nil {
		return nil, err
	}

	gw := gzip.NewWriter(outFile)
	aw := &archiveWriter{
		tw:          newHashingTar(tar.NewWriter(gw)),
		result:      result,
		credentials: credentials,
		noSecrets:   opts.NoSecrets,
		authKeys:    statedir.Resolve(resolve(cfg.SSH.AuthorizedKeysPath)),
	}

	// 1. Database snapshots.
	if err := aw.file("database/gateway.db", dbSnapshotPath, 0, nil, false); err != nil {
		return nil, fmt.Errorf("write database: %w", err)
	}
	if brainSnapshotPath != "" {
		if err := aw.file("database/brain.db", brainSnapshotPath, 0, nil, false); err != nil {
			return nil, fmt.Errorf("archive brain database: %w", err)
		}
	}

	// 2. Config file and its approved snapshot (without the snapshot a
	// restored hash record refuses the config, config/approved.go).
	if err := aw.file("config/"+filepath.Base(opts.ConfigPath), absConfigPath, 0, nil, false); err != nil {
		return nil, fmt.Errorf("write config: %w", err)
	}
	if paths.ConfigSnapshot != "" {
		if err := aw.file("config/"+filepath.Base(paths.ConfigSnapshot), paths.ConfigSnapshot, 0, nil, false); err != nil {
			return nil, fmt.Errorf("write approved config snapshot: %w", err)
		}
	}

	// 3. Workspace directory.
	if stat, err := os.Stat(wsDir); err == nil && stat.IsDir() {
		if err := aw.tree("workspace", wsDir, false, false); err != nil {
			return nil, fmt.Errorf("write workspace: %w", err)
		}
	} else {
		result.Warnings = append(result.Warnings, fmt.Sprintf("workspace dir not found: %s", wsDir))
	}

	// 4. SSH keys named by the config outside the data directory.
	for _, k := range sshKeys {
		if err := aw.file("ssh/"+k.entry, k.path, 0, nil, true); err != nil {
			return nil, fmt.Errorf("write SSH key %s: %w", k.path, err)
		}
	}

	// 5. Skills (optional).
	for i, absPath := range skillsDirs {
		if stat, err := os.Stat(absPath); err == nil && stat.IsDir() {
			dirName := filepath.Base(cfg.Skills.SearchPaths[i])
			if err := aw.tree("skills/"+dirName, absPath, false, false); err != nil {
				return nil, fmt.Errorf("write skills dir %s: %w", absPath, err)
			}
		} else {
			result.Warnings = append(result.Warnings, fmt.Sprintf("skills dir not found: %s", absPath))
		}
	}

	// 6. Data directory.
	if plan != nil {
		if err := aw.dataDir(ctx, plan, tmpDir); err != nil {
			return nil, err
		}
	}

	// 7. Credentials the config keeps outside the data directory.
	if err := aw.external(external); err != nil {
		return nil, err
	}

	// 8. Manifest, last: it records what the steps above left out.
	result.ContainsSecrets = len(aw.secretEntries) > 0
	result.SecretPaths = len(aw.secretEntries)
	manifest := NewManifest(components, paths, dbInfo)
	manifest.ContainsSecrets = result.ContainsSecrets
	manifest.SecretEntries = aw.secretEntries
	manifest.AccessEntries = aw.accessEntries
	manifest.External = external
	manifest.Excluded = result.Excluded
	manifest.Warnings = result.Warnings
	manifest.EntrySHA256 = aw.tw.Sums()
	manifest.FormatMinor = ManifestFormatMinor
	manifestData, err := MarshalManifest(manifest)
	if err != nil {
		return nil, fmt.Errorf("marshal manifest: %w", err)
	}
	if err := writeTarBytes(aw.tw, "manifest.json", manifestData); err != nil {
		return nil, fmt.Errorf("write manifest: %w", err)
	}
	result.FileCount++

	if err := aw.tw.Close(); err != nil {
		return nil, fmt.Errorf("finish archive: %w", err)
	}
	if err := gw.Close(); err != nil {
		return nil, fmt.Errorf("finish archive: %w", err)
	}
	if err := outFile.Sync(); err != nil {
		return nil, fmt.Errorf("finish archive: %w", err)
	}
	if err := outFile.Close(); err != nil {
		return nil, fmt.Errorf("finish archive: %w", err)
	}
	if err := os.Rename(partial, outPath); err != nil {
		return nil, fmt.Errorf("move archive into place: %w", err)
	}
	committed = true

	if stat, err := os.Stat(outPath); err == nil {
		result.TotalSize = stat.Size()
	}
	result.Duration = time.Since(start)

	return result, nil
}

// snapshotDatabase creates a clean, self-contained snapshot via VACUUM INTO.
//
// conduit-31jg.9: VACUUM INTO reads a consistent snapshot through SQLite, so
// it includes committed pages still in the -wal file. The previous code
// opened "path?mode=ro" — modernc ignores query parameters on non-URI names,
// so that was a read-write open — and on any VACUUM failure fell back to a
// raw copy of the main file, which silently dropped everything not yet
// checkpointed from the WAL. There is no raw-copy fallback any more: a
// failure is returned to the caller.
func snapshotDatabase(ctx context.Context, srcPath, dstPath string) (DatabaseInfo, error) {
	info := DatabaseInfo{}

	stat, err := os.Stat(srcPath)
	if err != nil {
		return info, fmt.Errorf("stat database: %w", err)
	}
	info.Size = stat.Size()

	// Real read-only URI open (file: form so mode=ro is honoured) with a busy
	// timeout so a concurrently-writing gateway does not fail the backup.
	dsn := "file:" + sqliteURIPath(srcPath) + "?mode=ro&_pragma=busy_timeout%3D5000"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return info, fmt.Errorf("open database: %w", err)
	}
	defer db.Close()

	// Count tables.
	var count int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master WHERE type='table'").Scan(&count); err == nil {
		info.TableCount = count
	}

	if _, err := db.ExecContext(ctx, fmt.Sprintf("VACUUM INTO '%s'", strings.ReplaceAll(dstPath, "'", "''"))); err != nil {
		return info, fmt.Errorf("VACUUM INTO snapshot: %w", err)
	}
	// Restrict permissions on the snapshot file created by SQLite.
	if err := os.Chmod(dstPath, 0600); err != nil {
		return info, fmt.Errorf("restrict snapshot permissions: %w", err)
	}
	return info, nil
}

// tarSink is the part of a tar writer the entry helpers use (the archive's
// hashingTar, or a plain *tar.Writer).
type tarSink interface {
	WriteHeader(*tar.Header) error
	Write([]byte) (int, error)
}

// writeTarBytes writes in-memory data as a 0600 tar entry.
func writeTarBytes(tw tarSink, name string, data []byte) error {
	hdr := &tar.Header{
		Name:    name,
		Mode:    0600,
		Size:    int64(len(data)),
		ModTime: time.Now(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err := tw.Write(data)
	return err
}

// sqliteURIPath escapes path for a SQLite "file:" URI, where "?", "#" and
// "%" would otherwise start the query, the fragment or an escape.
func sqliteURIPath(path string) string {
	return (&url.URL{Path: filepath.ToSlash(path)}).EscapedPath()
}

// skipError is a failure before an entry's header was written: the archive
// is still well-formed and the file can be skipped with a warning.
type skipError struct{ err error }

func (e *skipError) Error() string { return e.err.Error() }
func (e *skipError) Unwrap() error { return e.err }

// writeTarFileMode adds a file from disk; mode 0 keeps the file's own
// permission bits. The file is opened without following a final symlink
// and, when want is set, must still be the file a scan saw (same device and
// inode), so a file swapped for a link after the scan is not archived. The
// size is taken from the open file and exactly that many bytes are copied,
// so a file appended to meanwhile still yields a well-formed entry. Errors
// before the header is written are *skipError.
func writeTarFileMode(tw tarSink, archivePath, diskPath string, mode os.FileMode, want fs.FileInfo) error {
	f, err := os.OpenFile(diskPath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return &skipError{err}
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return &skipError{err}
	}
	if !fi.Mode().IsRegular() {
		return &skipError{fmt.Errorf("%s is not a regular file", diskPath)}
	}
	if want != nil && !os.SameFile(want, fi) {
		return &skipError{fmt.Errorf("%s changed since it was scanned", diskPath)}
	}
	if mode == 0 {
		mode = fi.Mode().Perm()
	}
	hdr := &tar.Header{
		Name:     archivePath,
		Typeflag: tar.TypeReg,
		Mode:     int64(mode.Perm()),
		Size:     fi.Size(),
		ModTime:  fi.ModTime(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	if _, err := io.CopyN(tw, f, fi.Size()); err != nil {
		return fmt.Errorf("%s changed while being archived: %w", diskPath, err)
	}
	return nil
}

// writeTarDirHeader adds a directory entry, so restore recreates its mode.
func writeTarDirHeader(tw tarSink, archivePath string, mode os.FileMode, modTime time.Time) error {
	return tw.WriteHeader(&tar.Header{
		Name:     strings.TrimSuffix(archivePath, "/") + "/",
		Typeflag: tar.TypeDir,
		Mode:     int64(mode.Perm()),
		ModTime:  modTime,
	})
}

// fileExists reports whether path names an existing regular file.
func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}
