package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"

	"conduit/internal/config"
	"conduit/internal/datadir"
	"conduit/internal/plugins"

	"github.com/spf13/cobra"
)

// PluginsRootCmd is `conduit plugins`: inspect and try the plugins the
// config declares (docs/plugins.md). It reads the config only; it never
// changes it and does not need the gateway running, but for `redraw`
// (plugins_redraw.go) and `reload` (plugins_reload.go), which ask the
// running gateway.
func PluginsRootCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "plugins",
		Short: "Inspect and try configured plugins",
		Long: `Plugins are external programs, declared in the config's plugins section,
whose tools the agent can call (docs/plugins.md). These commands load the
plugins the way the gateway does, without the gateway; redraw asks the
running gateway to draw its plugin tiles again, and reload asks it to load
its plugins again from the approved config, without a restart.`,
	}
	var asJSON bool
	list := &cobra.Command{
		Use:   "list",
		Short: "List configured plugins and whether they load",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPluginsList(asJSON)
		},
	}
	list.Flags().BoolVar(&asJSON, "json", false, "print JSON")

	describe := &cobra.Command{
		Use:   "describe <plugin>",
		Short: "Show a plugin's tools, views and guide",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPluginsDescribe(args[0], asJSON)
		},
	}
	describe.Flags().BoolVar(&asJSON, "json", false, "print the manifest as JSON")

	call := &cobra.Command{
		Use:   "call <plugin> <tool> [json-args]",
		Short: "Call a plugin tool directly (args as a JSON object)",
		Example: `  conduit plugins call acme list
  conduit plugins call acme add '{"text":"Water plants"}'`,
		Args: cobra.RangeArgs(2, 3),
		RunE: func(cmd *cobra.Command, args []string) error {
			raw := "{}"
			if len(args) == 3 {
				raw = args[2]
			}
			return runPluginsCall(args[0], args[1], raw, asJSON)
		},
	}
	call.Flags().BoolVar(&asJSON, "json", false, "print the plugin's whole result as JSON")

	view := &cobra.Command{
		Use:   "view <plugin> <view>",
		Short: "Print a plugin view's scene as JSON",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPluginsView(args[0], args[1])
		},
	}
	for _, c := range []*cobra.Command{list, describe, call, view, pluginsRedrawCmd(), pluginsReloadCmd()} {
		// A failure is the plugin's message, not a usage mistake.
		c.SilenceUsage = true
		c.SilenceErrors = true
		cmd.AddCommand(c)
	}
	return cmd
}

func init() {
	rootCmd.AddCommand(PluginsRootCmd())
}

// loadPluginsConfig returns the plugins section and the data directory,
// where a plugin with private_data keeps its own directory ("" when the
// data directory cannot be resolved: such a plugin then does not load).
func loadPluginsConfig() (config.PluginsConfig, string, error) {
	cfg, err := loadExistingConfig(cfgFile)
	if err != nil {
		return config.PluginsConfig{}, "", fmt.Errorf("failed to load config: %w", err)
	}
	root := ""
	if dd, err := datadir.New(cfg.DataDir); err == nil {
		root = dd.Root()
	}
	// A plugin that is this binary (`conduit top plugin`) asks the running
	// gateway, whose socket the gateway would have named.
	if sock, err := findControlSocket(controlSocketCandidates()); err == nil {
		plugins.SetControlSocket(sock)
	}
	return cfg.Plugins, root, nil
}

// loadOnePlugin loads the named plugin, disabled or not, with the plugins
// it may read.
func loadOnePlugin(name string) (*plugins.Plugin, error) {
	pc, dataRoot, err := loadPluginsConfig()
	if err != nil {
		return nil, err
	}
	return plugins.LoadWithPeers(context.Background(), pc, dataRoot, name)
}

type pluginListRow struct {
	Name     string   `json:"name"`
	Path     string   `json:"path"`
	Disabled bool     `json:"disabled,omitempty"`
	Loaded   bool     `json:"loaded"`
	Version  string   `json:"version,omitempty"`
	Tools    []string `json:"tools,omitempty"`
	Views    []string `json:"views,omitempty"`
	Error    string   `json:"error,omitempty"`
}

func runPluginsList(asJSON bool) error {
	pc, dataRoot, err := loadPluginsConfig()
	if err != nil {
		return err
	}
	rows := []pluginListRow{}
	for _, p := range plugins.Load(context.Background(), pc, dataRoot, nil) {
		row := pluginListRow{Name: p.Name(), Path: p.Entry.Path, Disabled: p.Entry.Disabled, Loaded: p.Loaded()}
		if p.Err != nil {
			row.Error = p.Err.Error()
		}
		if p.Loaded() {
			row.Version = p.Manifest.Version
			for _, t := range p.EnabledTools() {
				row.Tools = append(row.Tools, plugins.ToolName(p.Name(), t.Name))
			}
			for _, v := range p.Manifest.Views {
				row.Views = append(row.Views, v.Name)
			}
		}
		rows = append(rows, row)
	}
	if asJSON {
		return printJSON(os.Stdout, rows)
	}
	if len(rows) == 0 {
		fmt.Println("No plugins configured (config: plugins.entries).")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 2, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tSTATE\tVERSION\tTOOLS\tVIEWS")
	for _, r := range rows {
		state := "loaded"
		switch {
		case r.Disabled:
			state = "disabled"
		case !r.Loaded:
			state = "error"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%s\n", r.Name, state, r.Version, len(r.Tools), strings.Join(r.Views, ","))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	for _, r := range rows {
		if r.Error != "" {
			fmt.Printf("\n%s: %s\n", r.Name, r.Error)
		}
	}
	return nil
}

func runPluginsDescribe(name string, asJSON bool) error {
	p, err := loadOnePlugin(name)
	if err != nil {
		return err
	}
	m := p.Manifest
	if asJSON {
		return printJSON(os.Stdout, m)
	}
	fmt.Printf("%s %s: %s\n", m.Name, m.Version, m.Description)
	fmt.Printf("Path: %s\n\nTools:\n", p.Entry.Path)
	for _, t := range p.EnabledTools() {
		fmt.Printf("  %-28s %-5s %s\n", plugins.ToolName(m.Name, t.Name), t.Effect, t.Description)
		if props, ok := t.InputSchema["properties"].(map[string]any); ok && len(props) > 0 {
			names := make([]string, 0, len(props))
			for k := range props {
				names = append(names, k)
			}
			sort.Strings(names)
			fmt.Printf("  %-28s       args: %s\n", "", strings.Join(names, ", "))
		}
	}
	if len(m.Views) > 0 {
		fmt.Println("\nViews:")
		for _, v := range m.Views {
			fmt.Printf("  %-28s %s\n", v.Name, v.Description)
		}
	}
	printPluginReads(os.Stdout, p)
	if m.Guide != "" {
		fmt.Printf("\nGuide (in the agent's prompt):\n%s\n", m.Guide)
	}
	return nil
}

// printPluginReads says which tools the plugin shares with other plugins,
// what it asks to read of theirs, and which of that the owner has not
// consented to.
func printPluginReads(w io.Writer, p *plugins.Plugin) {
	var shared []string
	for _, t := range p.EnabledTools() {
		if t.Share {
			shared = append(shared, p.Name()+"."+t.Name)
		}
	}
	if len(shared) > 0 {
		fmt.Fprintf(w, "\nShared with plugins that list them in reads: %s\n", strings.Join(shared, ", "))
	}
	reads := p.Reads()
	if len(reads) == 0 {
		return
	}
	missing := map[string]bool{}
	for _, r := range p.UnreadNeeds() {
		missing[r] = true
	}
	fmt.Fprintln(w, "\nReads from other plugins:")
	for _, r := range reads {
		state := "allowed"
		if missing[r] {
			state = "no consent"
		}
		fmt.Fprintf(w, "  %-28s %s\n", r, state)
	}
	if len(missing) > 0 {
		fmt.Fprintf(w, "  To allow one, add it to this entry's \"reads\" in the config, then run conduit config accept.\n")
	}
}

func runPluginsCall(name, tool, raw string, asJSON bool) error {
	var args map[string]any
	if err := json.Unmarshal([]byte(raw), &args); err != nil {
		return fmt.Errorf("arguments must be a JSON object: %w", err)
	}
	p, err := loadOnePlugin(name)
	if err != nil {
		return err
	}
	declared := false
	for _, t := range p.EnabledTools() {
		declared = declared || t.Name == tool
	}
	if !declared {
		return fmt.Errorf("plugin %s has no enabled tool %q (see conduit plugins describe %s)", name, tool, name)
	}
	res, err := p.Call(context.Background(), tool, args, plugins.CallContext{Origin: plugins.OriginCLI, Principal: "owner"})
	if err != nil {
		return err
	}
	if asJSON {
		return printJSON(os.Stdout, res)
	}
	if !res.OK {
		return fmt.Errorf("%s", res.Error)
	}
	fmt.Println(res.Content)
	if len(res.Changed) > 0 {
		fmt.Printf("\n(changed views: %s)\n", strings.Join(res.Changed, ", "))
	}
	return nil
}

func runPluginsView(name, view string) error {
	p, err := loadOnePlugin(name)
	if err != nil {
		return err
	}
	res, err := p.View(context.Background(), view, nil)
	if err != nil {
		return err
	}
	return printJSON(os.Stdout, res)
}
