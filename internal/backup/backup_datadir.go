package backup

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"conduit/internal/backup/statedir"
	"conduit/internal/config"
	"conduit/internal/datadir"
)

// Archive sections added in manifest 2.0.
const (
	dataDirPrefix  = "datadir/"
	externalPrefix = "external/"
)

// SSH key entries of the ssh/ section (unchanged since 1.0).
const (
	sshHostKeyEntry  = "ssh_host_key"
	sshAuthKeysEntry = "authorized_keys"
)

// oauthStoreFile is the OAuth token store's name (oauthflow.StorageFile).
// oauthflow resolves it with an empty data_dir value (CONDUIT_DATA_DIR, else
// ~/.conduit), so it lies outside a data directory set only by config
// data_dir; it is then archived as external/oauth.
const oauthStoreFile = "auth.json"

// externalKinds is the fixed set of external/ names CreateBackup writes and
// whether each is a directory. A manifest naming anything else is refused.
var externalKinds = map[string]bool{
	"oauth":        false,
	"mcp_token":    false,
	"tailnet":      true,
	"secrets_file": false,
}

// Exclusion reasons outside the data directory.
const (
	reasonSymlinkOutside = "symlink to outside the archived tree: not followed"
	reasonUnreadable     = "unreadable or changed while archiving: skipped"
	reasonSnapshotFailed = "SQLite snapshot failed: skipped"
)

// archiveWriter writes entries and records what the manifest must say about
// them: credential entries, entries that grant access, skipped files.
type archiveWriter struct {
	tw     *hashingTar
	result *BackupResult
	// credentials are config-named credential paths (secrets anywhere).
	credentials []string
	noSecrets   bool
	// authKeys is ssh.authorized_keys_path, resolved ("" when unset).
	authKeys string

	secretEntries []string
	accessEntries []string
}

// isCredential reports whether path is at or under a config-named
// credential path.
func (w *archiveWriter) isCredential(path string) bool {
	for _, c := range w.credentials {
		if c != "" && statedir.Within(statedir.Resolve(c), path) {
			return true
		}
	}
	return false
}

// file archives one regular file. A file that cannot be read (or changed
// since the scan) is skipped with a warning and listed as excluded.
func (w *archiveWriter) file(name, path string, mode os.FileMode, want fs.FileInfo, secret bool) error {
	err := writeTarFileMode(w.tw, name, path, mode, want)
	var skip *skipError
	if errors.As(err, &skip) {
		w.warn(path, reasonUnreadable, fmt.Sprintf("%s not archived: %v", path, skip.err))
		return nil
	}
	if err != nil {
		return err
	}
	w.result.FileCount++
	if secret {
		w.secretEntries = append(w.secretEntries, name)
	}
	if statedir.GrantsAccess(name) || (w.authKeys != "" && statedir.Resolve(path) == w.authKeys) {
		w.accessEntries = append(w.accessEntries, name)
	}
	return nil
}

// warn records a skipped path as an exclusion and a warning.
func (w *archiveWriter) warn(path, reason, warning string) {
	w.result.Excluded = append(w.result.Excluded, statedir.Exclusion{Path: path, Reason: reason})
	w.result.Warnings = append(w.result.Warnings, warning)
}

// tree archives the regular files under root as prefix/<rel>. dirs adds
// directory entries (external/ directories, whose modes matter). A symlink
// is archived as its target only when the target is a regular file inside
// root; one that leads out of the tree is never followed (a workspace link
// to the token secret must not become a workspace file). Config-named
// credentials inside the tree are secrets: left out with NoSecrets.
func (w *archiveWriter) tree(prefix, root string, dirs, secret bool) error {
	realRoot := statedir.Resolve(root)
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		name := prefix
		if rel != "." {
			name = prefix + "/" + filepath.ToSlash(rel)
		}
		if d.IsDir() {
			if dirs {
				info, err := d.Info()
				if err != nil {
					return err
				}
				return writeTarDirHeader(w.tw, name, info.Mode().Perm(), info.ModTime())
			}
			return nil
		}
		if isArchiveArtifact(d.Name()) {
			w.result.Excluded = append(w.result.Excluded, statedir.Exclusion{Path: path, Reason: statedir.ReasonArchive})
			return nil
		}
		src := path
		var want fs.FileInfo
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, err := filepath.EvalSymlinks(path)
			if err != nil || !statedir.Within(realRoot, target) {
				w.result.Excluded = append(w.result.Excluded, statedir.Exclusion{Path: path, Reason: reasonSymlinkOutside})
				return nil
			}
			fi, err := os.Lstat(target)
			if err != nil || !fi.Mode().IsRegular() {
				return nil
			}
			src, want = target, fi
		case !d.Type().IsRegular():
			return nil
		default:
			if want, err = d.Info(); err != nil {
				return err
			}
		}
		// Credential paths are compared resolved; a walked path is under
		// root as it was given, which may reach the tree through a symlink.
		real := src
		if src == path {
			real = filepath.Join(realRoot, rel)
		}
		isSecret := secret || w.isCredential(real)
		if isSecret && w.noSecrets {
			w.result.Excluded = append(w.result.Excluded, statedir.Exclusion{Path: path, Reason: statedir.ReasonSecret})
			return nil
		}
		return w.file(name, src, 0, want, isSecret)
	})
}

// dataDir archives the planned data-directory entries under datadir/.
// SQLite files are snapshotted with VACUUM INTO (never copied raw: their
// WAL may hold committed pages) and archived with the original's mode; a
// file that starts like a database but cannot be snapshotted is skipped
// with a warning.
func (w *archiveWriter) dataDir(ctx context.Context, plan *statedir.Plan, tmpDir string) error {
	if err := writeTarDirHeader(w.tw, dataDirPrefix, 0o700, timeOf(plan.Root)); err != nil {
		return fmt.Errorf("write data directory: %w", err)
	}
	for i, e := range plan.Entries {
		name := dataDirPrefix + e.Rel
		if e.Dir {
			if err := writeTarDirHeader(w.tw, name, e.Mode, timeOf(e.Path)); err != nil {
				return fmt.Errorf("write %s: %w", name, err)
			}
			continue
		}
		if !e.SQLite {
			if err := w.file(name, e.Path, e.Mode, e.Info, e.Secret); err != nil {
				return fmt.Errorf("write %s: %w", name, err)
			}
			continue
		}
		if fi, err := os.Lstat(e.Path); err != nil || !os.SameFile(fi, e.Info) {
			w.warn(e.Path, reasonUnreadable, fmt.Sprintf("%s changed since it was scanned: not archived", e.Path))
			continue
		}
		snap := filepath.Join(tmpDir, fmt.Sprintf("datadir-%d.db", i))
		if _, err := snapshotDatabase(ctx, e.Path, snap); err != nil {
			os.Remove(snap)
			w.warn(e.Path, reasonSnapshotFailed, fmt.Sprintf("%s not archived: %v", e.Path, err))
			continue
		}
		err := w.file(name, snap, e.Mode|0o600, nil, e.Secret)
		os.Remove(snap)
		if err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
	}
	return nil
}

// external archives external paths under external/<name>.
func (w *archiveWriter) external(external []ExternalPath) error {
	for _, e := range external {
		name := externalPrefix + e.Name
		var err error
		if e.Dir {
			err = w.tree(name, e.Path, true, true)
		} else {
			err = w.file(name, e.Path, 0, nil, true)
		}
		if err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
	}
	return nil
}

// credentialPaths lists every credential file or directory the config
// names, resolved against the config directory: secrets_file, the MCP token,
// the tailnet state, SSH server keys, TLS files, remote_ssh identity files,
// kubeconfigs, MQTT client certificates and APNs keys. They are secrets wherever they
// lie (data directory, workspace, skills).
func credentialPaths(cfg *config.Config, resolve func(string) string) []string {
	paths := []string{
		cfg.SecretsFile,
		cfg.MCP.TokenFile,
		cfg.Tailnet.StateDir,
		cfg.SSH.HostKeyPath,
		cfg.SSH.AuthorizedKeysPath,
		cfg.TLS.CertFile,
		cfg.TLS.KeyFile,
		cfg.RemoteSSH.Defaults.IdentityFile,
	}
	if cfg.SSH.HostKeyPath != "" {
		paths = append(paths, cfg.SSH.HostKeyPath+".pub")
	}
	for _, h := range cfg.RemoteSSH.Hosts {
		paths = append(paths, h.IdentityFile)
	}
	for _, c := range cfg.Kubernetes.Clusters {
		paths = append(paths, c.KubeconfigPath)
	}
	if t := cfg.MQTT.TLS; t != nil {
		paths = append(paths, t.ClientCert, t.ClientKey)
	}
	for _, k := range []*config.PushAPNsKey{cfg.Push.APNs.Sandbox, cfg.Push.APNs.Production} {
		if k != nil {
			paths = append(paths, k.KeyFile)
		}
	}
	var out []string
	for _, p := range paths {
		if p != "" {
			out = append(out, resolve(p))
		}
	}
	return out
}

// externalPaths lists credentials the config keeps outside the data
// directory: the OAuth store, mcp.token_file, tailnet.state_dir and
// secrets_file. Missing paths are skipped. Without includeSecrets they are
// reported as exclusions instead.
func externalPaths(cfg *config.Config, resolve func(string) string, dataRoot string, includeSecrets bool) ([]ExternalPath, []statedir.Exclusion) {
	type candidate struct{ name, path string }
	var cands []candidate
	if dd, err := datadir.New(""); err == nil {
		cands = append(cands, candidate{"oauth", filepath.Join(dd.Root(), oauthStoreFile)})
	}
	if cfg.MCP.TokenFile != "" {
		cands = append(cands, candidate{"mcp_token", resolve(cfg.MCP.TokenFile)})
	}
	if cfg.Tailnet.StateDir != "" {
		cands = append(cands, candidate{"tailnet", resolve(cfg.Tailnet.StateDir)})
	}
	if cfg.SecretsFile != "" {
		cands = append(cands, candidate{"secrets_file", resolve(cfg.SecretsFile)})
	}

	var out []ExternalPath
	var excluded []statedir.Exclusion
	for _, c := range cands {
		dir := externalKinds[c.name]
		p := statedir.Resolve(c.path)
		if dataRoot != "" && statedir.Within(dataRoot, p) {
			continue // archived with the data directory
		}
		fi, err := os.Stat(p)
		if err != nil || (dir && !fi.IsDir()) || (!dir && !fi.Mode().IsRegular()) {
			continue
		}
		if !includeSecrets {
			excluded = append(excluded, statedir.Exclusion{Path: p, Reason: statedir.ReasonSecret})
			continue
		}
		out = append(out, ExternalPath{Name: c.name, Path: p, Dir: dir})
	}
	return out, excluded
}

// sshKey is an SSH key file named by the config.
type sshKey struct {
	entry string // name under ssh/
	path  string
}

// configuredSSHKeys returns the SSH server key files set in the config that
// exist outside the data directory (the defaults are inside it and are
// archived with it).
func configuredSSHKeys(cfg *config.Config, resolve func(string) string, dataRoot string) []sshKey {
	var out []sshKey
	for _, k := range []sshKey{
		{sshHostKeyEntry, cfg.SSH.HostKeyPath},
		{sshAuthKeysEntry, cfg.SSH.AuthorizedKeysPath},
	} {
		if k.path == "" {
			continue
		}
		p := statedir.Resolve(resolve(k.path))
		if dataRoot != "" && statedir.Within(dataRoot, p) {
			continue
		}
		if fileExists(p) {
			out = append(out, sshKey{entry: k.entry, path: p})
		}
	}
	return out
}

// searchDBPath is search.db as the gateway opens it (searchdb.ResolvePath):
// search.path, else "<db>.search<ext>".
func searchDBPath(cfg *config.Config, dbPath string, resolve func(string) string) string {
	if cfg.Search.Path != "" {
		return resolve(cfg.Search.Path)
	}
	ext := filepath.Ext(dbPath)
	return dbPath[:len(dbPath)-len(ext)] + ".search" + ext
}

// vectorDBPath is the vector index as the gateway opens it.
func vectorDBPath(cfg *config.Config, dbPath string, resolve func(string) string) string {
	if cfg.Vector.Path != "" {
		return resolve(cfg.Vector.Path)
	}
	return config.DeriveVectorDBPath(dbPath)
}

// timeOf returns path's modification time (zero when it cannot be read).
func timeOf(path string) (t time.Time) {
	if fi, err := os.Stat(path); err == nil {
		return fi.ModTime()
	}
	return t
}

// snapshotDirPrefix names the private temp directories that hold database
// snapshots while an archive is written.
const snapshotDirPrefix = "conduit-backup-"

// staleSnapshotAge is how old a leftover snapshot directory must be before
// a later run removes it (a crashed run's; a concurrent run's is younger).
const staleSnapshotAge = 24 * time.Hour

// cleanStaleSnapshotDirs removes snapshot directories that a crashed run
// left in tmp (they hold private database copies). Only directories, not
// symlinks, named conduit-backup-<digits> (os.MkdirTemp's suffix) and older
// than staleSnapshotAge are removed; failures are ignored.
func cleanStaleSnapshotDirs(tmp string, now time.Time) {
	entries, err := os.ReadDir(tmp)
	if err != nil {
		return
	}
	for _, e := range entries {
		suffix, ok := strings.CutPrefix(e.Name(), snapshotDirPrefix)
		if !ok || suffix == "" || strings.Trim(suffix, "0123456789") != "" || !e.IsDir() || e.Type()&fs.ModeSymlink != 0 {
			continue
		}
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) < staleSnapshotAge {
			continue
		}
		os.RemoveAll(filepath.Join(tmp, e.Name()))
	}
}
