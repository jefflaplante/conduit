package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"conduit/internal/auth"
	"conduit/internal/config"
	"conduit/internal/database"
	"conduit/internal/settings"
)

// `conduit settings`: the runtime settings kept in gateway.db
// (internal/settings). They overlay config.json: for a registered runtime
// key the database wins. A running gateway applies a change within a few
// seconds; no restart, and the config file is not touched.
//
// set and unset are the owner's commands: they refuse to run from the
// agent's shell, like `config accept`.

// settingsEnv is what the subcommands work on.
type settingsEnv struct {
	cfgPath string
	file    []byte
	db      *sql.DB
	store   *settings.Store
}

func (e *settingsEnv) close() {
	if e.db != nil {
		_ = e.db.Close()
	}
}

// openSettings loads the config file and opens its gateway.db. With create
// false a missing database or table is not an error: there are no rows.
func openSettings(path string, create bool) (*settingsEnv, error) {
	cfg, err := loadExistingConfig(path)
	if err != nil {
		return nil, err
	}
	file, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	env := &settingsEnv{cfgPath: path, file: file}
	dbFile := auth.ResolveDatabasePath(cfg)
	if rootCmd.PersistentFlags().Changed("database") && dbPath != "" {
		dbFile = dbPath
	}
	if _, err := os.Stat(dbFile); err != nil {
		if !create {
			env.store = nil
			return env, nil
		}
		return nil, fmt.Errorf("gateway database %s not found; start the gateway once first", dbFile)
	}
	db, err := sql.Open("sqlite", database.BuildDSN(dbFile))
	if err != nil {
		return nil, err
	}
	env.db = db
	env.store = settings.NewStore(db, settingsSealKey(cfg))
	if create {
		if err := env.store.EnsureSchema(context.Background()); err != nil {
			env.close()
			return nil, err
		}
	}
	return env, nil
}

// settingsSealKey derives the row seal key from the gateway's token secret;
// nil when the secret cannot be resolved.
func settingsSealKey(cfg *config.Config) []byte {
	s, err := auth.ResolveTokenStore(cfg)
	if err != nil || s.Secret == "" {
		return nil
	}
	return auth.NewTokenStorage(nil, s.Secret).DeriveKey(settings.SealPurpose)
}

func (e *settingsEnv) rows(ctx context.Context) ([]settings.Row, error) {
	if e.store == nil {
		return nil, nil
	}
	return e.store.List(ctx)
}

// SettingsRootCmd is `conduit settings`.
func SettingsRootCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "settings",
		Short: "Runtime settings kept in the gateway database (no restart)",
		Long: "Runtime settings are config keys that do not need a restart. They are kept in the\n" +
			"gateway database and laid over config.json: for these keys the database wins.\n" +
			"A running gateway applies a change within a few seconds.",
	}
	cmd.AddCommand(settingsKeysCmd(), settingsListCmd(), settingsGetCmd(), settingsSetCmd(), settingsUnsetCmd(), settingsHistoryCmd())
	return cmd
}

func settingsKeysCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "keys",
		Short: "List the config keys that can be runtime settings",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "KEY\tWHO MAY CHANGE IT\tWHAT")
			for _, p := range settings.Patterns() {
				who := "owner, or the agent with approval"
				if p.Tier == settings.TierOwner {
					who = "owner only"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\n", p.Key, who, p.Doc)
			}
			return w.Flush()
		},
	}
}

func settingsListCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "Show the stored runtime settings and whether each is in effect",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			env, err := openSettings(cfgFile, false)
			if err != nil {
				return err
			}
			defer env.close()
			return listSettings(cmd.Context(), cmd.OutOrStdout(), env, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print JSON")
	return cmd
}

type settingLine struct {
	Key       string      `json:"key"`
	Value     interface{} `json:"value,omitempty"`
	Removed   bool        `json:"removed,omitempty"`
	State     string      `json:"state"`
	Reason    string      `json:"reason,omitempty"`
	UpdatedAt string      `json:"updated_at"`
	By        string      `json:"by"`
	Source    string      `json:"source,omitempty"`
}

func listSettings(ctx context.Context, out io.Writer, env *settingsEnv, asJSON bool) error {
	rows, err := env.rows(ctx)
	if err != nil {
		return err
	}
	res, err := settings.Overlay(env.file, rows)
	if err != nil {
		return err
	}
	state := map[string]string{}
	reason := map[string]string{}
	for _, r := range res.Applied {
		state[r.Key()] = "in effect"
	}
	for _, r := range res.Shadowed {
		state[r.Key()] = "in effect, overrides config.json"
	}
	for _, s := range res.Skipped {
		state[s.Row.Key()], reason[s.Row.Key()] = "ignored", s.Reason
	}
	lines := make([]settingLine, 0, len(rows))
	for _, r := range rows {
		lines = append(lines, settingLine{
			Key: r.Key(), Value: redactedSetting(r), Removed: r.Deleted,
			State: state[r.Key()], Reason: reason[r.Key()],
			UpdatedAt: r.At, By: r.By, Source: r.Source,
		})
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(lines)
	}
	if len(lines) == 0 {
		fmt.Fprintln(out, "No runtime settings stored; every key comes from the config file.")
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "KEY\tVALUE\tSTATE\tCHANGED (UTC)\tBY")
	for _, l := range lines {
		v := "(removed)"
		if !l.Removed {
			b, _ := json.Marshal(l.Value)
			v = clipCell(string(b), 48)
		}
		st := l.State
		if l.Reason != "" {
			st += ": " + l.Reason
		}
		by := l.By
		if l.Source != "" {
			by += " (" + l.Source + ")"
		}
		at := l.UpdatedAt
		if len(at) > 19 {
			at = at[:19]
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", l.Key, v, st, at, by)
	}
	return w.Flush()
}

func clipCell(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// redactedSetting is the row's value as it may be printed: secret keys
// hold only ${VAR} references, but redact as the config does anyway.
func redactedSetting(r settings.Row) interface{} {
	if r.Deleted {
		return nil
	}
	key := r.Path[len(r.Path)-1]
	red, err := config.Redacted(map[string]interface{}{key: r.Value})
	if err != nil {
		return config.RedactedValue
	}
	if m, ok := red.(map[string]interface{}); ok {
		return m[key]
	}
	return config.RedactedValue
}

func settingsGetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "get <key>",
		Short: "Show a key's effective value and where it comes from",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			path := settings.ParseKey(args[0])
			if path == nil {
				return fmt.Errorf("bad key %q", args[0])
			}
			env, err := openSettings(cfgFile, false)
			if err != nil {
				return err
			}
			defer env.close()
			rows, err := env.rows(cmd.Context())
			if err != nil {
				return err
			}
			res, err := settings.Overlay(env.file, rows)
			if err != nil {
				return err
			}
			doc, err := config.ParseDocument(res.Data)
			if err != nil {
				return err
			}
			v, canonical, found, err := doc.Lookup(path)
			if err != nil {
				return err
			}
			from := "config.json"
			for _, r := range res.Applied {
				if settings.FormatKey(r.Path) == settings.FormatKey(canonical) || strings.HasPrefix(settings.FormatKey(canonical)+".", r.Key()+".") {
					from = "database"
				}
			}
			out := cmd.OutOrStdout()
			if !found {
				fmt.Fprintf(out, "%s is not set (the built-in default applies)\n", settings.FormatKey(canonical))
				return nil
			}
			key := canonical[len(canonical)-1]
			if red, err := config.Redacted(map[string]interface{}{key: v}); err == nil {
				if m, ok := red.(map[string]interface{}); ok {
					v = m[key]
				}
			}
			b, _ := json.MarshalIndent(v, "", "  ")
			fmt.Fprintf(out, "%s = %s\n(from %s)\n", settings.FormatKey(canonical), b, from)
			return nil
		},
	}
}

func settingsSetCmd() *cobra.Command {
	var remove bool
	cmd := &cobra.Command{
		Use:   "set <key> <value>",
		Short: "Store a runtime setting (applied by a running gateway within seconds)",
		Long: "Stores a runtime setting. The value is JSON (true, 30, \"text\", [..], {..});\n" +
			"anything that is not JSON is taken as a string. A key segment that contains dots is\n" +
			"quoted: tool_policy.classes.\"message.dm\". --remove stores that the key is absent,\n" +
			"whatever config.json says. Secrets are accepted only as ${VAR} references.",
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if (len(args) == 2) == remove {
				return errors.New("give a value, or --remove without one")
			}
			var c settings.Change
			if c.Path = settings.ParseKey(args[0]); c.Path == nil {
				return fmt.Errorf("bad key %q", args[0])
			}
			if remove {
				c.Delete = true
			} else if err := json.Unmarshal([]byte(args[1]), &c.Value); err != nil {
				c.Value = args[1]
			}
			return writeSetting(cmd, c)
		},
	}
	cmd.Flags().BoolVar(&remove, "remove", false, "Store that the key is absent (its built-in default applies)")
	return cmd
}

func settingsUnsetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "unset <key>",
		Short: "Drop a stored setting, so the config file's value applies again",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c := settings.Change{Path: settings.ParseKey(args[0]), Unset: true}
			if c.Path == nil {
				return fmt.Errorf("bad key %q", args[0])
			}
			return writeSetting(cmd, c)
		},
	}
}

// writeSetting validates one change against the config file with every
// stored setting and the change laid over it, then stores it.
func writeSetting(cmd *cobra.Command, c settings.Change) error {
	if why := agentShellReason(); why != "" {
		return fmt.Errorf("refusing to change runtime settings from the agent's shell (%s); the owner runs this", why)
	}
	env, err := openSettings(cfgFile, true)
	if err != nil {
		return err
	}
	defer env.close()
	ctx := cmd.Context()
	rev, key, err := applySetting(ctx, env, c)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	switch {
	case c.Unset:
		fmt.Fprintf(out, "Dropped %s; the config file's value applies again (revision %d).\n", key, rev)
	case c.Delete:
		fmt.Fprintf(out, "Stored %s as removed (revision %d).\n", key, rev)
	default:
		fmt.Fprintf(out, "Stored %s (revision %d).\n", key, rev)
	}
	fmt.Fprintln(out, "A running gateway applies it within a few seconds; `conduit settings list` shows what is in effect.")
	return nil
}

func applySetting(ctx context.Context, env *settingsEnv, c settings.Change) (int64, string, error) {
	// Canonical path (a provider by name) from the effective document.
	rows, err := env.rows(ctx)
	if err != nil {
		return 0, "", err
	}
	cur, err := settings.Overlay(env.file, rows)
	if err != nil {
		return 0, "", fmt.Errorf("the config file does not load: %w", err)
	}
	doc, err := config.ParseDocument(cur.Data)
	if err != nil {
		return 0, "", err
	}
	_, canonical, _, err := doc.Lookup(c.Path)
	if err != nil {
		return 0, "", err
	}
	c.Path = canonical
	key := settings.FormatKey(canonical)
	if _, ok := settings.Classify(canonical); !ok {
		return 0, "", fmt.Errorf("%s is not a runtime key (see `conduit settings keys`); change it in the config file with `conduit config edit`", key)
	}
	if !c.Unset {
		if err := config.CheckPatchSecrets(config.PatchOp{Path: c.Path, Value: c.Value, Delete: c.Delete}); err != nil {
			return 0, "", err
		}
		// Validate: the file, the stored rows and this one must load.
		probe := append(append([]settings.Row(nil), rows...), settings.Row{Path: c.Path, Value: c.Value, Deleted: c.Delete, Valid: true})
		res, err := settings.Overlay(env.file, probe)
		if err != nil {
			return 0, "", err
		}
		for _, s := range res.Skipped {
			if s.Row.Rev == 0 && settings.FormatKey(s.Row.Path) == key {
				return 0, "", fmt.Errorf("rejected, nothing changed: %s", s.Reason)
			}
		}
		for _, w := range config.ApprovalWeakenings(cur.Config, res.Config) {
			log.Printf("WARNING: %s", w)
		}
	}
	rev, err := env.store.Apply(ctx, []settings.Change{c}, settings.Actor{By: "owner", Source: "cli"})
	return rev, key, err
}

func settingsHistoryCmd() *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "history",
		Short: "Show recent changes to runtime settings",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			env, err := openSettings(cfgFile, false)
			if err != nil {
				return err
			}
			defer env.close()
			if env.store == nil {
				return nil
			}
			hist, err := env.store.History(cmd.Context(), limit)
			if err != nil {
				return err
			}
			w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "WHEN (UTC)\tKEY\tCHANGE\tBY")
			for _, h := range hist {
				at := h.At
				if len(at) > 19 {
					at = at[:19]
				}
				change := h.Action
				if h.Action == "set" {
					change = clipCell(orAbsent(h.OldValue), 24) + " → " + clipCell(h.NewValue, 24)
				}
				by := h.By
				if h.Source != "" {
					by += " (" + h.Source + ")"
				}
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", at, settings.FormatKey(h.Path), change, by)
			}
			return w.Flush()
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 50, "How many changes to show")
	return cmd
}

func orAbsent(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

// overlayRuntimeSettings lays the stored runtime settings over the config
// the server just loaded, so the gateway starts with them. A database that
// does not exist yet, has no settings table or cannot be read leaves cfg
// as it is: the config file alone always starts the gateway.
func overlayRuntimeSettings(path string, cfg *config.Config, dbOverride string) *config.Config {
	dbFile := auth.ResolveDatabasePath(cfg)
	if dbOverride != "" {
		dbFile = dbOverride
	}
	if _, err := os.Stat(dbFile); err != nil {
		return cfg
	}
	file, err := os.ReadFile(path)
	if err != nil {
		return cfg
	}
	db, err := sql.Open("sqlite", database.BuildDSN(dbFile))
	if err != nil {
		log.Printf("WARNING: runtime settings not read (%v); starting on the config file alone", err)
		return cfg
	}
	defer db.Close()
	ctx := context.Background()
	if !settings.HasSchema(ctx, db) {
		return cfg
	}
	rows, err := settings.NewStore(db, settingsSealKey(cfg)).List(ctx)
	if err != nil || len(rows) == 0 {
		if err != nil {
			log.Printf("WARNING: runtime settings not read (%v); starting on the config file alone", err)
		}
		return cfg
	}
	res, err := settings.Overlay(file, rows)
	if err != nil {
		log.Printf("WARNING: runtime settings not applied (%v); starting on the config file alone", err)
		return cfg
	}
	for _, s := range res.Skipped {
		log.Printf("WARNING: runtime setting %s ignored: %s", s.Row.Key(), s.Reason)
	}
	for _, r := range res.Shadowed {
		log.Printf("NOTE: runtime setting %s overrides a different value in %s (the database wins; `conduit settings unset` drops it)", r.Key(), path)
	}
	if len(res.Applied) > 0 {
		log.Printf("Applied %d runtime setting(s) from %s over %s", len(res.Applied), dbFile, path)
	}
	return res.Config
}
