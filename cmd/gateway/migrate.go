package main

import (
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"

	"conduit/internal/backup"
	"conduit/internal/backup/statedir"
	"conduit/internal/config"
	"conduit/internal/installinv"

	"github.com/spf13/cobra"
)

var (
	migrateTo        string
	migrateInstall   string
	migrateData      string
	migrateWorkspace string
	migrateJSON      bool
	migrateAll       bool
)

var migrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Move this install to another host, another directory or a container",
}

var migrateCheckCmd = &cobra.Command{
	Use:   "check",
	Short: "Report what a move of this install needs (read-only)",
	Long: `Compare this install with a target layout and report what a move needs:

  --to host       the same layout style on another machine (systemd)
  --to clone      a second install in other directories on this machine (systemd)
  --to container  the image's layout: /etc/conduit/config.json, /data, /workspace

It lists every config path with its value in the target, the old-layout paths that cron jobs, the
heartbeat file, skills, the unit and the crontab still name, the files in the install directory that
` + "`conduit backup create`" + ` does not carry, and what would collide when two gateways run at once.

It changes nothing and contacts nothing. It prints paths, never file contents.`,
	Args: cobra.NoArgs,
	RunE: runMigrateCheck,
}

func init() {
	f := migrateCheckCmd.Flags()
	f.StringVar(&migrateTo, "to", "", "target: host, clone or container (required)")
	f.StringVar(&migrateInstall, "install-dir", "", "target install directory (host, clone; default: the same path)")
	f.StringVar(&migrateData, "data-dir", "", "target data directory (host, clone; default: the same path)")
	f.StringVar(&migrateWorkspace, "workspace-dir", "", "target workspace (host, clone; default: the same place relative to the install directory)")
	f.BoolVar(&migrateJSON, "json", false, "print the report as JSON")
	f.BoolVar(&migrateAll, "all", false, "list every file that is not carried (default: the 25 largest)")
	f.StringArrayVar(&installUnitFiles, "unit-file", nil, "systemd unit file to read for paths")
	f.BoolVar(&installNoCrontab, "no-crontab", false, "do not run `crontab -l`")
	migrateCmd.AddCommand(migrateCheckCmd)
	rootCmd.AddCommand(migrateCmd)
}

// migrateLayout is three directories: where the config is, the data
// directory and the workspace.
type migrateLayout struct {
	Install   string `json:"install_dir"`
	Data      string `json:"data_dir"`
	Workspace string `json:"workspace_dir"`
}

type migratePath struct {
	Key  string `json:"key"`
	From string `json:"from"`
	// To is the value in the target, "" when the move does not carry it.
	To   string `json:"to,omitempty"`
	Note string `json:"note,omitempty"`
}

type migrateRef struct {
	Source string `json:"source"`
	Root   string `json:"names"`
	Count  int    `json:"count"`
}

type migrateLeft struct {
	Path   string `json:"path"`
	Class  string `json:"class"`
	Reason string `json:"reason,omitempty"`
	Kind   string `json:"kind,omitempty"`
	Files  int    `json:"files"`
	Bytes  int64  `json:"bytes"`
}

type migrateReport struct {
	To     string        `json:"to"`
	From   migrateLayout `json:"from"`
	Target migrateLayout `json:"target"`
	// Paths: every path the config names and what it becomes.
	Paths []migratePath `json:"config_paths"`
	// Refs: texts that still name the old layout after the move.
	Refs []migrateRef `json:"old_layout_references"`
	// Left: files in the install directory a backup does not carry.
	Left      []migrateLeft `json:"not_carried"`
	LeftFiles int           `json:"not_carried_files"`
	LeftBytes int64         `json:"not_carried_bytes"`
	CruftSize int64         `json:"cruft_bytes"`
	// Collisions: what two gateways running at once would fight over.
	Collisions []string `json:"collisions,omitempty"`
	Notes      []string `json:"notes,omitempty"`
}

func runMigrateCheck(cmd *cobra.Command, _ []string) error {
	switch migrateTo {
	case "host", "clone", "container":
	default:
		return fmt.Errorf("--to must be host, clone or container")
	}
	env, err := loadMaintenanceEnv()
	if err != nil {
		return err
	}
	if env.cfg == nil {
		return fmt.Errorf("this needs the gateway's config file (use --config)")
	}
	rep, opts, err := installReport()
	if err != nil {
		return err
	}
	from := migrateLayout{}
	for _, r := range rep.Roots {
		switch r.Name {
		case "install":
			from.Install = r.Path
		case "data":
			from.Data = r.Path
		case "workspace":
			from.Workspace = r.Path
		}
	}
	if from.Install == "" {
		from.Install = filepath.Dir(opts.ConfigPath)
	}
	target, err := migrateTarget(migrateTo, from, migrateInstall, migrateData, migrateWorkspace)
	if err != nil {
		return err
	}
	creds := map[string]bool{}
	credPaths, err := backup.CredentialPaths(env.cfg, env.configPath)
	if err != nil {
		return err
	}
	for _, c := range credPaths {
		creds[statedir.Resolve(c)] = true
	}
	out := buildMigrateReport(migrateTo, from, target, env.cfg, configPathValues(env.cfg, env.configPath), creds, rep, opts)
	if migrateJSON {
		return printJSON(cmd.OutOrStdout(), out)
	}
	printMigrateReport(cmd.OutOrStdout(), out, migrateAll)
	return nil
}

// migrateTarget fills the target layout from the flags.
func migrateTarget(to string, from migrateLayout, install, data, ws string) (migrateLayout, error) {
	if to == "container" {
		if install != "" || data != "" || ws != "" {
			return migrateLayout{}, fmt.Errorf("the container layout is fixed: --install-dir, --data-dir and --workspace-dir do not apply")
		}
		return migrateLayout{Install: "/etc/conduit", Data: "/data", Workspace: "/workspace"}, nil
	}
	t := from
	abs := func(p string) (string, error) {
		if !filepath.IsAbs(p) {
			return "", fmt.Errorf("%s: target directories must be absolute paths", p)
		}
		return filepath.Clean(p), nil
	}
	var err error
	if install != "" {
		if t.Install, err = abs(install); err != nil {
			return t, err
		}
		// A workspace or data directory inside the install directory
		// moves with it unless named.
		if rel, ok := relInside(from.Install, from.Workspace); ok {
			t.Workspace = filepath.Join(t.Install, rel)
		}
		if rel, ok := relInside(from.Install, from.Data); ok {
			t.Data = filepath.Join(t.Install, rel)
		}
	}
	if data != "" {
		if t.Data, err = abs(data); err != nil {
			return t, err
		}
	}
	if ws != "" {
		if t.Workspace, err = abs(ws); err != nil {
			return t, err
		}
	}
	if to == "clone" {
		if t.Install == from.Install {
			return t, fmt.Errorf("a clone needs its own --install-dir")
		}
		if t.Data == from.Data {
			return t, fmt.Errorf("a clone needs its own --data-dir: two gateways cannot share %s", from.Data)
		}
		if t.Workspace == from.Workspace {
			return t, fmt.Errorf("a clone needs its own --workspace-dir: two agents would write the same memory files")
		}
	}
	return t, nil
}

// relInside returns p relative to dir when p is dir or below it.
func relInside(dir, p string) (string, bool) {
	if dir == "" || p == "" {
		return "", false
	}
	rel, err := filepath.Rel(dir, p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

func buildMigrateReport(to string, from, target migrateLayout, cfg *config.Config, paths []configPathValue, creds map[string]bool,
	inv *installinv.Report, opts installinv.Options) *migrateReport {
	r := &migrateReport{To: to, From: from, Target: target, Paths: []migratePath{}, Refs: []migrateRef{}, Left: []migrateLeft{}}

	// Config paths. The workspace is tried first: it is often inside the
	// install directory.
	dbs := map[string]bool{}
	for _, d := range opts.Databases {
		dbs[d] = true
	}
	for _, v := range paths {
		p := migratePath{Key: v.Key, From: v.Path}
		if v.Path == "/tmp" || v.Path == "/var/tmp" {
			continue // every target has them
		}
		switch {
		case creds[v.Path] && inLayout(from.Data, v.Path) == "" && inLayout(from.Workspace, v.Path) == "":
			// A credential the config keeps outside the data directory:
			// a backup carries it, a restore writes it only when asked.
			switch {
			case to == "container":
				p.To = filepath.Join(target.Data, filepath.Base(v.Path))
				p.Note = "a credential outside the data directory: in the backup, but copy it into the data directory yourself and point the key there"
			case inLayout(from.Install, v.Path) != "":
				p.To = filepath.Join(target.Install, strings.TrimPrefix(inLayout(from.Install, v.Path), "/"))
				p.Note = "a credential outside the data directory: in the backup, restored to its old path only with --restore-external; copy it to the new place"
			default:
				p.To, p.Note = v.Path, "a credential outside the install: in the backup, restored only with --restore-external"
			}
		case inLayout(from.Workspace, v.Path) != "":
			p.To = filepath.Join(target.Workspace, strings.TrimPrefix(inLayout(from.Workspace, v.Path), "/"))
		case inLayout(from.Data, v.Path) != "":
			p.To = filepath.Join(target.Data, strings.TrimPrefix(inLayout(from.Data, v.Path), "/"))
		case inLayout(from.Install, v.Path) != "":
			rel := strings.TrimPrefix(inLayout(from.Install, v.Path), "/")
			switch {
			case to != "container":
				p.To = filepath.Join(target.Install, rel)
				if !dbs[v.Path] {
					p.Note = "in the install directory: copy it yourself, a backup does not carry it"
				}
			case dbs[v.Path]:
				p.To = filepath.Join(target.Data, filepath.Base(v.Path))
				p.Note = "databases live in /data in the image"
			default:
				p.Note = "in the install directory: the image has no such place; move it into the data directory or the workspace first"
			}
		default:
			switch to {
			case "clone":
				p.To, p.Note = v.Path, "outside the install: the clone would share it with this install"
			case "host":
				p.To, p.Note = v.Path, "outside the install: copy it to the same path on the new host"
			default:
				p.Note = "outside the install: not in the image; mount it or move it into the data directory"
			}
		}
		if p.To == p.From && p.Note == "" {
			continue // unchanged and carried: nothing to do
		}
		r.Paths = append(r.Paths, p)
	}
	sort.Slice(r.Paths, func(i, j int) bool { return r.Paths[i].Key < r.Paths[j].Key })

	// Texts that name the old layout. A layout directory that does not
	// change in the target is no finding.
	old := map[string]string{}
	if from.Install != target.Install {
		old[from.Install] = "the install directory"
	}
	if from.Data != target.Data {
		old[from.Data] = "the data directory"
	}
	if from.Workspace != target.Workspace {
		old[from.Workspace] = "the workspace"
	}
	if to != "clone" && opts.Home != "" && opts.Home != "/" {
		if _, known := old[opts.Home]; !known {
			old[opts.Home] = "the service user's home"
		}
	}
	for _, s := range opts.Sources {
		if s.Weak || s.Name == "the config file" {
			continue
		}
		text, counted := s.Text, map[string]int{}
		// Longest first, each occurrence counted once for its
		// deepest layout directory.
		dirs := make([]string, 0, len(old))
		for d := range old {
			dirs = append(dirs, d)
		}
		sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
		for _, d := range dirs {
			n := strings.Count(text, d+"/")
			if n > 0 {
				counted[old[d]] += n
				text = strings.ReplaceAll(text, d+"/", "\x00")
			}
		}
		for what, n := range counted {
			r.Refs = append(r.Refs, migrateRef{Source: s.Name, Root: what, Count: n})
		}
	}
	sort.Slice(r.Refs, func(i, j int) bool {
		if r.Refs[i].Count != r.Refs[j].Count {
			return r.Refs[i].Count > r.Refs[j].Count
		}
		return r.Refs[i].Source+r.Refs[i].Root < r.Refs[j].Source+r.Refs[j].Root
	})

	// What a backup does not carry: everything in the install directory
	// that is not the config, a database, the data directory or the
	// workspace. Leftovers are counted, not listed: clean up first.
	for _, e := range inv.Entries {
		if e.Root != "install" {
			continue
		}
		switch e.Class {
		case installinv.ClassCruft:
			r.CruftSize += e.Bytes
		case installinv.ClassReferenced, installinv.ClassUnknown:
			r.Left = append(r.Left, migrateLeft{Path: e.Path, Class: string(e.Class), Reason: e.Reason, Kind: e.Kind, Files: e.Files, Bytes: e.Bytes})
			r.LeftFiles += e.Files
			r.LeftBytes += e.Bytes
		}
	}
	sort.SliceStable(r.Left, func(i, j int) bool {
		if (r.Left[i].Class == "referenced") != (r.Left[j].Class == "referenced") {
			return r.Left[i].Class == "referenced" // what something live names comes first
		}
		return r.Left[i].Bytes > r.Left[j].Bytes
	})

	// Two gateways at once: a clone always, a move until the old one is
	// stopped for good.
	add := func(format string, a ...any) { r.Collisions = append(r.Collisions, fmt.Sprintf(format, a...)) }
	if to == "clone" {
		add("port %d: give the clone its own `port`", cfg.Port)
		if cfg.TLS.Enabled {
			add("tls.port: give the clone its own HTTPS port")
		}
		if cfg.SSH.Enabled {
			add("ssh.listen_addr: give the clone its own SSH/TUI port")
		}
		for _, p := range cfg.AI.Providers {
			if p.Type == "claude-code" {
				add("the claude-code provider's mcp_port: give the clone its own")
				break
			}
		}
		add("the systemd unit: install the clone's under another name (for example conduit-clone.service), with its own WorkingDirectory, --config, CONDUIT_DATA_DIR and EnvironmentFile")
	}
	for _, ch := range cfg.Channels {
		if ch.Enabled && ch.Type == "telegram" {
			add("Telegram channel %q: one bot token can be polled by one gateway only; the second needs its own bot or the channel disabled", ch.Name)
		}
	}
	if cfg.MQTT.Enabled && cfg.MQTT.ClientID != "" {
		add("mqtt.client_id is fixed: two gateways with the same id disconnect each other")
	}
	if cfg.Tailnet.Enabled {
		add("tailnet: the node state moves with the data directory; two gateways cannot be the same node")
	}
	if len(r.Collisions) > 0 {
		add("scheduled jobs (cron_jobs.json) and the heartbeat run in every gateway that has them: each job would run, and alert, twice")
	}

	switch to {
	case "container":
		r.Notes = append(r.Notes,
			"scheduler jobs of type system and crontab entries do not run in the image",
			"programs in the install directory that jobs or skills run are not in the image: use the toolbox image, bake them into your own image, or keep them in the workspace",
			"the image must have the same optional tools as this binary (`conduit tools list`)",
			"the steps are in deploy/MIGRATION.md")
	case "host":
		r.Notes = append(r.Notes, "the EnvironmentFile the unit names is not in a backup unless the config names it as secrets_file: copy it yourself (mode 0600)")
	}
	r.Notes = append(r.Notes, "only the config, cron_jobs.json, HEARTBEAT.md, skills, the unit and the crontab were searched for old paths; scripts, saved chains, Brain entries and stored messages were not")
	return r
}

// inLayout returns p relative to dir with a leading slash ("/" for dir
// itself), or "" when p is not dir or below it.
func inLayout(dir, p string) string {
	rel, ok := relInside(dir, p)
	if !ok {
		return ""
	}
	if rel == "." {
		return "/"
	}
	return "/" + rel
}

func printMigrateReport(out io.Writer, r *migrateReport, all bool) {
	fmt.Fprintf(out, "Move to: %s\n\n", r.To)
	fmt.Fprintf(out, "  %-10s %s\n             -> %s\n", "install", r.From.Install, r.Target.Install)
	fmt.Fprintf(out, "  %-10s %s\n             -> %s\n", "data", r.From.Data, r.Target.Data)
	fmt.Fprintf(out, "  %-10s %s\n             -> %s\n", "workspace", r.From.Workspace, r.Target.Workspace)

	fmt.Fprintf(out, "\nConfig paths to change or look at (%d)\n", len(r.Paths))
	for _, p := range r.Paths {
		to := p.To
		if to == "" {
			to = "(not carried)"
		}
		fmt.Fprintf(out, "  %s\n      %s\n   -> %s\n", p.Key, p.From, to)
		if p.Note != "" {
			fmt.Fprintf(out, "      %s\n", p.Note)
		}
	}

	fmt.Fprintf(out, "\nOld-layout paths still named after the move (%d sources)\n", len(r.Refs))
	for _, ref := range r.Refs {
		fmt.Fprintf(out, "  %4d x %-26s in %s\n", ref.Count, ref.Root, ref.Source)
	}

	fmt.Fprintf(out, "\nIn the install directory and not carried by a backup: %d files, %s\n", r.LeftFiles, humanBytes(r.LeftBytes))
	shown := r.Left
	if !all && len(shown) > 25 {
		shown = shown[:25]
	}
	for _, l := range shown {
		why := l.Reason
		if why == "" {
			why = l.Kind
		}
		fmt.Fprintf(out, "  %9s  %-10s %s\n", humanBytes(l.Bytes), l.Class, l.Path)
		if why != "" {
			fmt.Fprintf(out, "                        %s\n", why)
		}
	}
	if len(shown) < len(r.Left) {
		fmt.Fprintf(out, "  ... and %d more (--all)\n", len(r.Left)-len(shown))
	}
	if r.CruftSize > 0 {
		fmt.Fprintf(out, "  Leftovers there (%s) are not listed: see `conduit install quarantine`.\n", humanBytes(r.CruftSize))
	}

	if len(r.Collisions) > 0 {
		fmt.Fprintln(out, "\nWould collide while two gateways run")
		for _, c := range r.Collisions {
			fmt.Fprintf(out, "  - %s\n", c)
		}
	}
	fmt.Fprintln(out, "\nNotes")
	for _, n := range r.Notes {
		fmt.Fprintf(out, "  - %s\n", n)
	}
}
