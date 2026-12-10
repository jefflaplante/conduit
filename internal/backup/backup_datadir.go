package backup

import (
	"archive/tar"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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

// writeDataDir archives the planned data-directory entries under datadir/.
// SQLite files are snapshotted with VACUUM INTO (never copied raw: their
// WAL may hold committed pages) and archived with the original's mode.
func writeDataDir(ctx context.Context, tw *tar.Writer, plan *statedir.Plan, tmpDir string) (int, error) {
	if err := writeTarDirHeader(tw, dataDirPrefix, 0o700, timeOf(plan.Root)); err != nil {
		return 0, fmt.Errorf("write data directory: %w", err)
	}
	count := 0
	for i, e := range plan.Entries {
		name := dataDirPrefix + e.Rel
		if e.Dir {
			if err := writeTarDirHeader(tw, name, e.Mode, timeOf(e.Path)); err != nil {
				return count, fmt.Errorf("write %s: %w", name, err)
			}
			continue
		}
		if !e.SQLite {
			if err := writeTarFileMode(tw, name, e.Path, e.Mode); err != nil {
				return count, fmt.Errorf("write %s: %w", name, err)
			}
			count++
			continue
		}
		snap := filepath.Join(tmpDir, fmt.Sprintf("datadir-%d.db", i))
		if _, err := snapshotDatabase(ctx, e.Path, snap); err != nil {
			return count, fmt.Errorf("snapshot %s: %w", e.Path, err)
		}
		err := writeTarFileMode(tw, name, snap, e.Mode|0o600)
		os.Remove(snap)
		if err != nil {
			return count, fmt.Errorf("write %s: %w", name, err)
		}
		count++
	}
	return count, nil
}

// externalPaths lists credentials the config keeps outside the data
// directory: the OAuth store, mcp.token_file, tailnet.state_dir and
// secrets_file. Missing paths are skipped. Without includeSecrets they are
// reported as exclusions instead.
func externalPaths(cfg *config.Config, resolve func(string) string, dataRoot string, includeSecrets bool) ([]ExternalPath, []statedir.Exclusion) {
	type candidate struct {
		name, path string
		dir        bool
	}
	var cands []candidate
	if dd, err := datadir.New(""); err == nil {
		cands = append(cands, candidate{"oauth", filepath.Join(dd.Root(), oauthStoreFile), false})
	}
	if cfg.MCP.TokenFile != "" {
		cands = append(cands, candidate{"mcp_token", resolve(cfg.MCP.TokenFile), false})
	}
	if cfg.Tailnet.StateDir != "" {
		cands = append(cands, candidate{"tailnet", resolve(cfg.Tailnet.StateDir), true})
	}
	if cfg.SecretsFile != "" {
		cands = append(cands, candidate{"secrets_file", resolve(cfg.SecretsFile), false})
	}

	var out []ExternalPath
	var excluded []statedir.Exclusion
	for _, c := range cands {
		p := statedir.Resolve(c.path)
		if dataRoot != "" && statedir.Within(dataRoot, p) {
			continue // archived with the data directory
		}
		fi, err := os.Stat(p)
		if err != nil || (c.dir && !fi.IsDir()) || (!c.dir && !fi.Mode().IsRegular()) {
			continue
		}
		if !includeSecrets {
			excluded = append(excluded, statedir.Exclusion{Path: p, Reason: statedir.ReasonSecret})
			continue
		}
		out = append(out, ExternalPath{Name: c.name, Path: p, Dir: c.dir})
	}
	return out, excluded
}

// writeExternal archives external paths under external/<name>.
func writeExternal(tw *tar.Writer, external []ExternalPath) (int, error) {
	count := 0
	for _, e := range external {
		name := externalPrefix + e.Name
		if !e.Dir {
			if err := writeTarFile(tw, name, e.Path); err != nil {
				return count, fmt.Errorf("write %s: %w", name, err)
			}
			count++
			continue
		}
		err := filepath.WalkDir(e.Path, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(e.Path, path)
			if err != nil {
				return err
			}
			entry := name
			if rel != "." {
				entry = name + "/" + filepath.ToSlash(rel)
			}
			switch {
			case d.IsDir():
				info, err := d.Info()
				if err != nil {
					return err
				}
				return writeTarDirHeader(tw, entry, info.Mode().Perm(), info.ModTime())
			case d.Type().IsRegular():
				if err := writeTarFile(tw, entry, path); err != nil {
					return err
				}
				count++
			}
			return nil // symlinks and special files are not followed
		})
		if err != nil {
			return count, fmt.Errorf("write %s: %w", name, err)
		}
	}
	return count, nil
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
