package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"conduit/internal/backup"
	"conduit/internal/backup/statedir"
	"conduit/internal/config"
	"conduit/internal/house"
	"conduit/internal/installinv"
	"conduit/internal/members"
	"conduit/internal/workspace"

	"github.com/spf13/cobra"
)

var (
	installJSON      bool
	installAll       bool
	installClass     string
	installRoots     []string
	installUnitFiles []string
	installNoCrontab bool
)

var installCmd = &cobra.Command{
	Use:   "install",
	Short: "Inspect the files of this install: what Conduit owns, what is referenced, what is left over",
}

var installInventoryCmd = &cobra.Command{
	Use:   "inventory",
	Short: "Classify every file in the install directory, data directory and workspace (read-only)",
	Long: `Walk the install directory (where the config file is), the data directory and the workspace, and
put every file in one class:

  owned       Conduit creates and manages it (databases, credentials, logs, media, the config)
  workspace   workspace content the prompt loads (core files, memory/, skills)
  referenced  named by the config, a cron job, HEARTBEAT.md, a skill, the systemd unit or the crontab,
              or by a script one of those runs
  cruft       matches a known leftover pattern (old backups, config copies, stray databases, ...)
  unknown     none of the above, with the evidence there is: size, age, last access, and which
              workspace notes mention it

It changes nothing: no file is written, moved or deleted, no database is opened, and no file content
is printed. "cruft" is a candidate list, not a verdict, and "unknown" is not "unused": read the
evidence. Last-access times depend on the file system (relatime, noatime).

Run it as the service user, from the service's working directory when database.path is relative.`,
	Args: cobra.NoArgs,
	RunE: runInstallInventory,
}

func init() {
	f := installInventoryCmd.Flags()
	f.BoolVar(&installJSON, "json", false, "print the whole inventory as JSON")
	f.BoolVar(&installAll, "all", false, "list every entry of every class (default: all cruft, the largest of the rest)")
	f.StringVar(&installClass, "class", "", "list only this class (owned, workspace, referenced, cruft, unknown)")
	f.StringArrayVar(&installRoots, "root", nil, "another directory to inventory, as name=path (repeatable)")
	f.StringArrayVar(&installUnitFiles, "unit-file", nil, "systemd unit file to read for paths (default: the usual places for conduit.service)")
	f.BoolVar(&installNoCrontab, "no-crontab", false, "do not run `crontab -l` to find scripts the crontab names")
	installCmd.AddCommand(installInventoryCmd)
	rootCmd.AddCommand(installCmd)
}

func runInstallInventory(cmd *cobra.Command, _ []string) error {
	if installClass != "" {
		ok := false
		for _, c := range installinv.Classes {
			ok = ok || string(c) == installClass
		}
		if !ok {
			return fmt.Errorf("unknown class %q", installClass)
		}
	}
	env, err := loadMaintenanceEnv()
	if err != nil {
		return err
	}
	if env.cfg == nil {
		return fmt.Errorf("the inventory needs the gateway's config file (use --config)")
	}
	opts, notes, err := installOptions(env)
	if err != nil {
		return err
	}
	rep, err := installinv.Build(opts, time.Now())
	if err != nil {
		return err
	}
	rep.Notes = append(notes, rep.Notes...)
	out := cmd.OutOrStdout()
	if installJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		return enc.Encode(rep)
	}
	printInstallInventory(out, rep)
	return nil
}

// tooBroad refuses a root that is not an install's own directory: the file
// system root, a home directory, or a system directory.
// A system directory that is a symlink (/etc, /tmp and /var on macOS) is
// refused under its own name and under the one it points to.
func tooBroad(p, home string) bool {
	return backup.IsDangerousRoot(p, home)
}

// installOptions turns what the config says into the inventory's roots,
// claims and sources. It reads files; it writes nothing.
func installOptions(env *maintenanceEnv) (installinv.Options, []string, error) {
	cfg := env.cfg
	var notes []string
	configPath, err := filepath.Abs(env.configPath)
	if err != nil {
		return installinv.Options{}, nil, err
	}
	trees, err := backup.ResolveTrees(env.configPath)
	if err != nil {
		return installinv.Options{}, nil, err
	}
	home, _ := os.UserHomeDir()
	if home != "" {
		home = statedir.Resolve(home)
	}
	installDir := statedir.Resolve(filepath.Dir(configPath))
	ws := trees.Workspace
	if _, err := os.Stat(ws); err != nil && trees.WorkspaceAlt != "" {
		ws = trees.WorkspaceAlt
	}

	opts := installinv.Options{ConfigPath: configPath, Home: home, KeepDBBackups: cfg.Maintenance.EffectiveKeepBackups()}
	addRoot := func(name, p string) {
		if p == "" {
			return
		}
		if tooBroad(p, home) {
			notes = append(notes, fmt.Sprintf("%s directory %s is not inventoried: it is a home or system directory, not an install's own", name, p))
			return
		}
		opts.Roots = append(opts.Roots, installinv.Root{Name: name, Path: p})
	}
	addRoot("install", installDir)
	addRoot("data", trees.DataDir)
	addRoot("workspace", ws)
	covered := func(p string) bool {
		for _, r := range opts.Roots {
			if statedir.Within(r.Path, p) {
				return true
			}
		}
		return false
	}
	for i, sp := range trees.Skills {
		if !covered(sp) {
			addRoot(fmt.Sprintf("skills%d", i+1), sp)
		}
	}
	for _, r := range installRoots {
		name, p, ok := strings.Cut(r, "=")
		if !ok || name == "" || p == "" {
			return installinv.Options{}, nil, fmt.Errorf("--root wants name=path, got %q", r)
		}
		addRoot(name, statedir.Resolve(p))
	}

	claim := func(class installinv.Class, secret bool, reason string, paths ...string) {
		for _, p := range paths {
			if p != "" {
				opts.Claims = append(opts.Claims, installinv.Claim{Path: p, Class: class, Reason: reason, Secret: secret})
			}
		}
	}
	owned := func(reason string, paths ...string) { claim(installinv.ClassOwned, false, reason, paths...) }
	secret := func(reason string, paths ...string) { claim(installinv.ClassOwned, true, reason, paths...) }

	// The config and its companions.
	owned("the config file", configPath)
	owned("the gateway's backup of the config, rewritten by update_config", configPath+".bak")
	owned("approved-config snapshot", config.ApprovedSnapshotPath(configPath))

	// Databases: the same list housekeeping measures. A relative path is
	// relative to the gateway's working directory, which this command can
	// only assume is its own.
	if !filepath.IsAbs(env.dbPath) {
		notes = append(notes, fmt.Sprintf("database.path %q is relative: resolved against the current directory, so run this from the service's working directory", env.dbPath))
	}
	for _, t := range env.housekeeping(nil).Targets() {
		if t.Path == "" {
			continue
		}
		p := statedir.Resolve(t.Path)
		if t.Member != "" {
			continue // under members/, claimed with the data directory
		}
		owned(t.Name+" database", p)
		opts.Databases = append(opts.Databases, p)
		if _, err := os.Stat(p); err != nil && t.Name == "gateway" {
			notes = append(notes, fmt.Sprintf("the gateway database %s does not exist: is this the config the service runs with?", p))
		}
	}

	// The data directory: what internal/datadir and the gateway create
	// there. Anything else in it is left to the patterns and to "unknown".
	if dd := trees.DataDir; dd != "" {
		for _, name := range []string{"auth", "tls", "tailnet", "ssh"} {
			secret("credentials ("+name+"/)", filepath.Join(dd, name))
		}
		for _, name := range []string{"auth.json", ".env", "tui.json", "ssh_host_key", "authorized_keys"} {
			secret("credential file", filepath.Join(dd, name))
		}
		owned("SSH host public key", filepath.Join(dd, "ssh_host_key.pub"))
		owned("approved-config records", filepath.Join(dd, "config"))
		owned("logs and audit files", filepath.Join(dd, "logs"))
		owned("stored images", filepath.Join(dd, "media"))
		owned("rich-client surface state", filepath.Join(dd, "surface"))
		owned("house plans", filepath.Join(dd, house.DirName))
		owned("household members' data", filepath.Join(dd, "members"))
		owned("failed scheduled jobs", filepath.Join(dd, "cron-failures.json"), filepath.Join(dd, "cron-failures.json.bad"))
		owned("reports of cron scripts' runs", filepath.Join(dd, "cron-runs"))
		owned("plugins' private data", filepath.Join(dd, config.PluginDataDirName))
		owned("data directory layout", filepath.Join(dd, "data"), filepath.Join(dd, "workspace"))
		owned("process id file", filepath.Join(dd, "conduit.pid"), filepath.Join(dd, "conduit.pid.port"), filepath.Join(dd, "conduit.pid.sock"))
		owned("restart breadcrumb", filepath.Join(dd, ".conduit-restart.json"))
	}
	if creds, err := backup.CredentialPaths(cfg, env.configPath); err == nil {
		for _, p := range creds {
			secret("credential the config names", statedir.Resolve(p))
		}
	}

	// Binaries: the one running this report, and install.sh's layout.
	if exe, err := os.Executable(); err == nil {
		owned("the conduit binary running this report", statedir.Resolve(exe))
	}
	owned("installed binary", filepath.Join(installDir, "bin", "conduit"))
	owned("previous binary, kept by install.sh for rollback", filepath.Join(installDir, "bin", "conduit.prev"))

	// Workspace content.
	wsClaim := func(reason string, rel ...string) {
		for _, r := range rel {
			if r != "" && !filepath.IsAbs(r) {
				claim(installinv.ClassWorkspace, false, reason, filepath.Join(ws, r))
			}
		}
	}
	core := cfg.Workspace.Files.Core
	if len(core) == 0 {
		core = workspace.DefaultCoreFiles
	}
	wsClaim("core context file", core...)
	wsClaim("memory notes", "memory")
	wsClaim("version control data of the workspace", ".git", ".gitignore")
	wsClaim("beads issue tracker of the workspace", ".beads")
	wsClaim("vector index ignore list", ".vectorignore")
	stateFile := cfg.Workspace.Files.StateFile
	if stateFile == "" {
		stateFile = workspace.DefaultStateFile
	}
	owned("session state file", filepath.Join(ws, stateFile))
	owned("scheduler job store", filepath.Join(ws, "cron_jobs.json"))
	owned("uploads from rich clients (swept by uploads_sweep)", filepath.Join(ws, "uploads"))
	owned("scheduler failure log", filepath.Join(ws, "memory", "cron-log.jsonl"))
	if d := cfg.Workspace.Summary.CacheDir; d != "" && !filepath.IsAbs(d) {
		owned("workspace summary cache", filepath.Join(ws, d))
	} else if d == "" {
		owned("workspace summary cache", filepath.Join(ws, ".summaries"))
	}
	for _, sp := range trees.Skills {
		claim(installinv.ClassWorkspace, false, "skills tree (skills.search_paths)", sp)
	}

	// Every other path the config names. A value that is a root or holds
	// one (an allowed_paths entry such as the workspace itself) says
	// nothing about single files and is skipped.
	for _, v := range configPathValues(cfg, env.configPath) {
		p := statedir.Resolve(v.Path)
		broad := false
		for _, r := range opts.Roots {
			broad = broad || statedir.Within(p, r.Path)
		}
		if !broad {
			claim(installinv.ClassReferenced, false, "named by config key "+v.Key, p)
		}
	}

	// Sources: texts that can name a file.
	src := func(name, path string, weak bool, limit int64) {
		if text, ok := installinv.ReadQuiet(path, limit); ok {
			opts.Sources = append(opts.Sources, installinv.Source{Name: name, Text: text, Weak: weak})
		}
	}
	const big = 4 << 20
	src("the config file", configPath, false, big)
	src("cron_jobs.json", filepath.Join(ws, "cron_jobs.json"), false, big)
	// The heartbeat reads HEARTBEAT.md in the workspace whatever
	// agent_heartbeat.heartbeat_task_path says (a dead key, config lint).
	hb := filepath.Join(ws, "HEARTBEAT.md")
	src("HEARTBEAT.md", hb, false, big)
	for _, name := range core {
		if p := filepath.Join(ws, name); p != hb {
			src(name, p, true, big) // what the agent is told: a mention, not proof of use
		}
	}
	for _, sp := range trees.Skills {
		for _, p := range findNamed(sp, "SKILL.md", 200) {
			src("skill "+filepath.Base(filepath.Dir(p)), p, false, 1<<20)
		}
	}
	for _, p := range newestFiles(filepath.Join(ws, "memory"), ".md", 90) {
		src("memory/"+filepath.Base(p), p, true, 1<<20)
	}
	units := installUnitFiles
	if len(units) == 0 {
		units = []string{"/etc/systemd/system/conduit.service", "/usr/lib/systemd/system/conduit.service"}
		if home != "" {
			units = append(units, filepath.Join(home, ".config/systemd/user/conduit.service"))
		}
	}
	unitRead := false
	for _, u := range units {
		before := len(opts.Sources)
		src("systemd unit "+u, u, false, 1<<20)
		unitRead = unitRead || len(opts.Sources) > before
	}
	if !unitRead {
		notes = append(notes, "no systemd unit file was read (pass --unit-file): the binary and EnvironmentFile it names are not marked as referenced")
	}
	switch {
	case installNoCrontab:
		notes = append(notes, "the crontab was not read (--no-crontab)")
	default:
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		out, err := exec.CommandContext(ctx, "crontab", "-l").Output()
		cancel()
		if err == nil {
			opts.Sources = append(opts.Sources, installinv.Source{Name: "the crontab", Text: string(out)})
		} else {
			notes = append(notes, "the crontab was not read (`crontab -l` failed or there is none)")
		}
	}

	// Removed members whose directory is still there: a count, never ids.
	if dd := trees.DataDir; dd != "" {
		if f, err := members.Load(members.Path(dd)); err == nil && f != nil {
			left := 0
			for _, r := range f.Removed {
				if _, err := os.Lstat(filepath.Join(members.Dir(dd), r.ID)); err == nil {
					left++
				}
			}
			if left > 0 {
				notes = append(notes, fmt.Sprintf("%d removed member(s) still have a directory under members/: `conduit member remove <name> --purge` finishes the purge", left))
			}
		}
	}
	notes = append(notes, "paths that contain spaces are not recognised as references; saved chains, Brain entries and stored messages are not searched for paths")
	return opts, notes, nil
}

// findNamed returns up to max files called name under root.
func findNamed(root, name string, max int) []string {
	var out []string
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if !d.IsDir() && d.Name() == name {
			out = append(out, p)
			if len(out) >= max {
				return filepath.SkipAll
			}
		}
		return nil
	})
	return out
}

// newestFiles returns the max most recently changed files with suffix
// directly in dir.
func newestFiles(dir, suffix string, max int) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	type item struct {
		path string
		mod  time.Time
	}
	var items []item
	for _, e := range entries {
		if e.Type().IsRegular() && strings.HasSuffix(e.Name(), suffix) {
			if info, err := e.Info(); err == nil {
				items = append(items, item{filepath.Join(dir, e.Name()), info.ModTime()})
			}
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].mod.After(items[j].mod) })
	if len(items) > max {
		items = items[:max]
	}
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.path
	}
	return out
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// installListLimit is how many entries of a class are listed without --all.
var installListLimit = map[installinv.Class]int{
	installinv.ClassOwned: 0, installinv.ClassWorkspace: 0, installinv.ClassReferenced: 25,
	installinv.ClassCruft: -1, installinv.ClassUnknown: 50,
}

func printInstallInventory(out io.Writer, rep *installinv.Report) {
	fmt.Fprintln(out, "Install inventory (read-only)")
	for _, r := range rep.Roots {
		fmt.Fprintf(out, "\n%s: %s  (%d files, %s)\n", r.Name, r.Path, r.Files, humanBytes(r.Bytes))
		for _, c := range installinv.Classes {
			if t := r.ByClass[c]; t.Files > 0 || t.Bytes > 0 {
				fmt.Fprintf(out, "  %-10s %7d files  %10s\n", c, t.Files, humanBytes(t.Bytes))
			}
		}
	}
	date := func(t *time.Time) string {
		if t == nil {
			return "-"
		}
		return t.Format("2006-01-02")
	}
	for _, c := range installinv.Classes {
		if installClass != "" && string(c) != installClass {
			continue
		}
		var list []installinv.Entry
		for _, e := range rep.Entries {
			if e.Class == c {
				list = append(list, e)
			}
		}
		limit := installListLimit[c]
		if installAll || installClass != "" {
			limit = -1
		}
		if len(list) == 0 || limit == 0 {
			continue
		}
		sort.SliceStable(list, func(i, j int) bool { return list[i].Bytes > list[j].Bytes })
		fmt.Fprintf(out, "\n[%s] %d entries, largest first\n", c, len(list))
		fmt.Fprintf(out, "  %10s  %6s  %-10s  %-10s  %s\n", "size", "files", "modified", "accessed", "path")
		for i, e := range list {
			if limit > 0 && i >= limit {
				fmt.Fprintf(out, "  ... and %d more (--class %s, --all or --json lists them)\n", len(list)-limit, c)
				break
			}
			p := e.Root + ":" + e.Rel
			if e.Dir {
				p += "/"
			}
			fmt.Fprintf(out, "  %10s  %6d  %-10s  %-10s  %s\n", humanBytes(e.Bytes), e.Files, date(e.Modified), date(e.Accessed), p)
			var detail []string
			if e.Kind != "" {
				detail = append(detail, e.Kind)
			}
			if e.Reason != "" {
				detail = append(detail, e.Reason)
			}
			if e.Secret {
				detail = append(detail, "looks like a credential")
			}
			if len(e.Mentions) > 0 {
				detail = append(detail, "mentioned in "+strings.Join(e.Mentions, ", "))
			}
			if len(detail) > 0 {
				fmt.Fprintf(out, "  %10s  %s\n", "", strings.Join(detail, "; "))
			}
		}
	}
	if len(rep.Warnings) > 0 {
		fmt.Fprintln(out, "\nWarnings:")
		for _, w := range rep.Warnings {
			fmt.Fprintf(out, "  %s\n", w)
		}
	}
	if len(rep.Notes) > 0 {
		fmt.Fprintln(out, "\nNotes:")
		for _, n := range rep.Notes {
			fmt.Fprintf(out, "  %s\n", n)
		}
	}
	fmt.Fprintln(out, "\nThis report changes nothing. \"cruft\" is a candidate list; \"unknown\" is not \"unused\".")
}
