package backup

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"conduit/internal/backup/statedir"
	"conduit/internal/config"
	"conduit/internal/datadir"
	"conduit/internal/housekeeping"
)

// Trees are the directories an archive of a config includes whole, resolved
// exactly as CreateBackup resolves them (relative to the config's
// directory, "./workspace" when the workspace is unset, ~ expanded by
// config.Load, symlinks resolved).
type Trees struct {
	Workspace string
	// WorkspaceAlt is the workspace with a leading ~ expanded, when the
	// config writes it that way (CreateBackup reads it relative to the
	// config's directory; other code may expand it): both are checked.
	WorkspaceAlt string
	DataDir      string
	Skills       []string
}

// ResolveTrees loads configPath and resolves its archived trees.
func ResolveTrees(configPath string) (*Trees, error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	return resolveTrees(cfg, configPath, true)
}

func configResolver(configPath string) (func(string) string, error) {
	configDir, err := filepath.Abs(filepath.Dir(configPath))
	if err != nil {
		return nil, fmt.Errorf("resolve config dir: %w", err)
	}
	return func(p string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(configDir, p)
	}, nil
}

func resolveTrees(cfg *config.Config, configPath string, allSkills bool) (*Trees, error) {
	resolve, err := configResolver(configPath)
	if err != nil {
		return nil, err
	}
	ws := cfg.Workspace.ContextDir
	if ws == "" {
		ws = "./workspace"
	}
	t := &Trees{Workspace: statedir.Resolve(resolve(ws))}
	if ws == "~" || strings.HasPrefix(ws, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			t.WorkspaceAlt = statedir.Resolve(filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(ws, "~"), "/")))
		}
	}
	if dd, err := datadir.New(cfg.DataDir); err == nil {
		t.DataDir = statedir.Resolve(dd.Root())
	}
	if allSkills || cfg.Skills.Enabled {
		for _, sp := range cfg.Skills.SearchPaths {
			t.Skills = append(t.Skills, statedir.Resolve(resolve(sp)))
		}
	}
	return t, nil
}

// CheckOutput refuses an archive path inside a tree the archive includes
// whole (the workspace and skills: an archive there would be archived by
// the next backup and readable by the agent's file tools). With dataDir
// the data directory counts too (scheduled backups); `conduit backup
// create` may still write into the data directory, whose walk leaves
// archives out by name. Symlinks in the existing part of every path are
// resolved first.
func (t *Trees) CheckOutput(out string, dataDir bool) error {
	p := statedir.Resolve(out)
	check := func(what, root string) error {
		if root != "" && statedir.Within(root, p) {
			return fmt.Errorf("backup output %s is inside the %s (%s), which the archive includes; choose a directory outside it", out, what, root)
		}
		return nil
	}
	if err := check("workspace", t.Workspace); err != nil {
		return err
	}
	if err := check("workspace", t.WorkspaceAlt); err != nil {
		return err
	}
	for _, s := range t.Skills {
		if err := check("skills directory", s); err != nil {
			return err
		}
	}
	if dataDir {
		return check("data directory", t.DataDir)
	}
	return nil
}

// isArchiveArtifact reports whether a file name is a scheduled archive, its
// verification or quarantine file, or a partial archive: never archived
// from a tree (defence in depth behind CheckOutput).
func isArchiveArtifact(name string) bool {
	if statedir.IsPartialArchive(name) {
		return true
	}
	for _, sfx := range []string{"", housekeeping.VerifiedSuffix, housekeeping.FailedSuffix} {
		if _, ok := housekeeping.ParseArchiveName(strings.TrimSuffix(name, sfx)); ok && strings.HasSuffix(name, sfx) {
			return true
		}
	}
	return false
}
