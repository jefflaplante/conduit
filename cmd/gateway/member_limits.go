package main

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"conduit/internal/ai"
	"conduit/internal/config"
	"conduit/internal/members"

	"github.com/spf13/cobra"
)

// The limit flags of `conduit member set` and `conduit member show`.

// limitDefault is the flag value that returns a limit to its default.
const limitDefault = "default"

// memberLimitFlags holds the raw flag values; "" = not given.
type memberLimitFlags struct {
	model, models, dailyUSD, monthlyUSD, turnsPerHour, webSearches, reminders string
}

const memberLimitFlagNames = "--model, --models, --daily-usd, --monthly-usd, --turns-per-hour, --web-searches, --reminders"

func (l *memberLimitFlags) register(cmd *cobra.Command) {
	f := cmd.Flags()
	f.StringVar(&l.model, "model", "", "the model their turns run on, as provider/model, or default (the gateway's default model)")
	f.StringVar(&l.models, "models", "", "models they may use, and choose from with /model, comma separated (part of a name is enough), or default (any priced model, no choice)")
	f.StringVar(&l.dailyUSD, "daily-usd", "", fmt.Sprintf("spending cap per day (UTC) in US dollars, or default (%.2f)", members.DefaultDailyUSD))
	f.StringVar(&l.monthlyUSD, "monthly-usd", "", fmt.Sprintf("spending cap per month (UTC) in US dollars, or default (%.2f)", members.DefaultMonthlyUSD))
	f.StringVar(&l.turnsPerHour, "turns-per-hour", "", fmt.Sprintf("messages per hour, or default (%d)", members.DefaultMaxTurnsPerHour))
	f.StringVar(&l.webSearches, "web-searches", "", fmt.Sprintf("web searches per day (UTC), or default (%d)", members.DefaultWebSearchPerDay))
	f.StringVar(&l.reminders, "reminders", "", fmt.Sprintf("how many reminders and scheduled tasks they may have at once, off, or default (%d)", members.DefaultMaxReminders))
}

func (l *memberLimitFlags) given() bool { return *l != memberLimitFlags{} }

// apply writes the given flags into lim. The zero value of a limit means
// its default, so 0 is refused: it would silently mean the opposite.
func (l *memberLimitFlags) apply(lim *members.Limits) error {
	for _, a := range []struct {
		flag, raw string
		to        *float64
	}{{"--daily-usd", l.dailyUSD, &lim.DailyUSD}, {"--monthly-usd", l.monthlyUSD, &lim.MonthlyUSD}} {
		switch a.raw {
		case "":
		case limitDefault:
			*a.to = 0
		default:
			v, err := strconv.ParseFloat(strings.TrimPrefix(a.raw, "$"), 64)
			if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
				return fmt.Errorf("%s must be an amount above 0 or %q (got %q); `member disable` stops a member", a.flag, limitDefault, a.raw)
			}
			// Every turn sets the reserve aside, so none fits below it.
			if reserve := lim.Effective().TurnReserveUSD; v < reserve {
				return fmt.Errorf("%s %s is below the $%.2f set aside for each turn, so every turn would be refused", a.flag, a.raw, reserve)
			}
			*a.to = v
		}
	}
	for _, c := range []struct {
		flag, raw string
		to        *int
	}{{"--turns-per-hour", l.turnsPerHour, &lim.MaxTurnsPerHour}, {"--web-searches", l.webSearches, &lim.WebSearchPerDay}, {"--reminders", l.reminders, &lim.MaxReminders}} {
		if c.flag == "--reminders" && c.raw == "off" {
			*c.to = -1
			continue
		}
		switch c.raw {
		case "":
		case limitDefault:
			*c.to = 0
		default:
			n, err := strconv.Atoi(c.raw)
			if err != nil || n <= 0 {
				return fmt.Errorf("%s must be a whole number above 0 or %q (got %q)", c.flag, limitDefault, c.raw)
			}
			*c.to = n
		}
	}
	switch l.models {
	case "":
	case limitDefault:
		lim.Models = nil
	default:
		var list []string
		for _, m := range strings.Split(l.models, ",") {
			m = strings.TrimSpace(m)
			if m == "" || strings.ContainsAny(m, " \t\r\n") {
				return fmt.Errorf("--models %q: give model names separated by commas, or %q", l.models, limitDefault)
			}
			list = append(list, m)
		}
		lim.Models = list
	}
	switch l.model {
	case "":
	case limitDefault:
		lim.Model = ""
	default:
		if _, _, err := members.SplitModel(l.model); err != nil {
			return fmt.Errorf("--model: %w (or %q)", err, limitDefault)
		}
		lim.Model = l.model
	}
	if lim.Model != "" && !lim.ModelAllowed(lim.Model) {
		return fmt.Errorf("model %s is not in the member's model list (%s), so every turn would be refused; change --model and --models together",
			lim.Model, strings.Join(lim.Models, ", "))
	}
	return nil
}

// memberConfig is the config the gateway runs with (stored runtime settings
// included), or nil when there is no config file.
func memberConfig() (*config.Config, error) {
	if cfgFile == "" {
		return nil, nil
	}
	if _, err := os.Stat(cfgFile); err != nil {
		return nil, nil
	}
	cfg, err := config.Load(cfgFile)
	if err != nil {
		return nil, fmt.Errorf("load gateway config %q: %w", cfgFile, err)
	}
	return overlayRuntimeSettings(cfgFile, cfg, ""), nil
}

// checkConfiguredModel reports why the gateway described by cfg would
// refuse turns on model ("provider/model").
func checkConfiguredModel(cfg *config.Config, model string) error {
	name, bare, err := members.SplitModel(model)
	if err != nil {
		return err
	}
	var names []string
	for _, p := range cfg.AI.Providers {
		names = append(names, p.Name)
		if p.Name != name {
			continue
		}
		if !p.IsRoutable() {
			return fmt.Errorf("provider %q is configured with routable=false", name)
		}
		if _, priced := ai.NewPricingResolverFromConfig(cfg.AI).Resolve(name, bare); !priced {
			return fmt.Errorf("%s has no price, so a member's spending on it could not be capped; add it to ai.pricing_overrides, or mark the provider \"free\": true if it is a model server of your own", model)
		}
		return nil
	}
	return fmt.Errorf("no provider named %q in the config (configured: %s)", name, strings.Join(names, ", "))
}

// defaultModelOf is the gateway's default model under cfg, "" if unknown.
func defaultModelOf(cfg *config.Config) string {
	if cfg == nil {
		return ""
	}
	for _, p := range cfg.AI.Providers {
		if p.Name == cfg.AI.DefaultProvider {
			return p.Model
		}
	}
	return ""
}

// setMemberLimits applies the limit flags to member id in f.
func setMemberLimits(f *members.File, id string, l *memberLimitFlags, out io.Writer) error {
	cfg, err := memberConfig()
	if err != nil {
		return err
	}
	m, err := f.UpdateLimits(id, func(lim *members.Limits) error {
		if err := l.apply(lim); err != nil {
			return err
		}
		if l.model == "" || l.model == limitDefault || cfg == nil {
			return nil
		}
		if err := checkConfiguredModel(cfg, lim.Model); err != nil {
			return fmt.Errorf("--model: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if l.model != "" && l.model != limitDefault && cfg == nil {
		fmt.Fprintln(out, "Note: no gateway config was found, so the model was not checked. The gateway refuses their turns if it cannot use it.")
	}
	if def := defaultModelOf(cfg); m.Limits.Model == "" && def != "" && !m.Limits.ModelAllowed(def) {
		fmt.Fprintf(out, "Note: the gateway's default model (%s) is not in their model list, so their turns are refused until you give them one with --model.\n", def)
	}
	return nil
}

// memberShowCmd is `conduit member show <name>`.
func memberShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show <name>",
		Short: "Show one member's settings, limits and spending so far",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := members.IDFromSlug(args[0])
			if err != nil {
				return err
			}
			root, err := memberDataRoot()
			if err != nil {
				return err
			}
			f, err := members.Load(members.Path(root))
			if err != nil {
				return err
			}
			m, ok := f.Get(id)
			if !ok {
				return fmt.Errorf("%w: %s", members.ErrNotFound, id)
			}
			cfg, err := memberConfig()
			if err != nil {
				return err
			}
			now := time.Now()
			ledger, _, ledgerErr := members.ReadLedger(root, id, now)
			if err := printMember(cmd.OutOrStdout(), m, defaultModelOf(cfg), ledger, ledgerErr == nil, now); err != nil {
				return err
			}
			if ledgerErr != nil {
				return fmt.Errorf("%w; the gateway refuses their turns until it is fixed", ledgerErr)
			}
			return nil
		},
	}
}

func printMember(out io.Writer, m members.Member, defaultModel string, l members.Ledger, spend bool, now time.Time) error {
	lim, set := m.Limits.Effective(), m.Limits
	mark := func(isDefault bool) string {
		if isDefault {
			return " (default)"
		}
		return ""
	}
	model := set.Model
	if model == "" {
		model = strings.TrimSpace(defaultModel + " (the gateway's default)")
	}
	models := strings.Join(set.Models, ", ")
	if models == "" {
		models = "any with a price, and those of a provider marked free (default)"
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	row := func(name, format string, args ...interface{}) {
		fmt.Fprintf(w, "%s:\t%s\n", name, fmt.Sprintf(format, args...))
	}
	row("Member", "%s (%s), %s, %s", m.ID, m.DisplayName, m.Kind, memberStatus(m, now))
	if m.ExpiresAt != nil {
		row("Expires", "%s", m.ExpiresAt.Local().Format("2006-01-02 15:04"))
	}
	row("Settings", "memory %s, sharing %s, home %s, cameras %s, recordings %s, plugins %s", onOff(m.MemoryOn()), onOff(set.Sharing), homeSummary(m), onOff(m.CamerasOn()), onOff(m.RecordingsOn()), pluginSummary(m))
	row("Model", "%s", model)
	row("Models allowed", "%s", models)
	used := func(format string, args ...interface{}) string {
		if !spend {
			return "unknown of "
		}
		return fmt.Sprintf(format, args...) + " of "
	}
	row("Spent today", "%s$%.2f%s", used("$%.2f", l.DayUSD), lim.DailyUSD, mark(set.DailyUSD <= 0))
	row("Spent this month", "%s$%.2f%s", used("$%.2f", l.MonthUSD), lim.MonthlyUSD, mark(set.MonthlyUSD <= 0))
	row("Turns, last hour", "%s%d%s", used("%d", len(l.Turns)), lim.MaxTurnsPerHour, mark(set.MaxTurnsPerHour <= 0))
	row("Web searches today", "%s%d%s", used("%d", l.ToolUses["WebSearch"]), lim.WebSearchPerDay, mark(set.WebSearchPerDay <= 0))
	switch {
	case !m.RemindersOn():
		row("Reminders", "off")
	default:
		row("Reminders", "at most %d%s", lim.MaxReminders, mark(set.MaxReminders == 0))
	}
	if err := w.Flush(); err != nil {
		return err
	}
	fmt.Fprintln(out, "Days and months are UTC. A turn that is still running is not counted yet.")
	return nil
}

func memberStatus(m members.Member, now time.Time) string {
	switch {
	case m.DisabledAt != nil:
		return "disabled"
	case !m.Active(now):
		return "expired"
	}
	return "enabled"
}

var errNoMemberSetting = errors.New("give --memory on|off, --sharing on|off, --home on|off, --cameras on|off, --recordings on|off, --plugins a,b|none and/or a limit (" + memberLimitFlagNames + ")")
