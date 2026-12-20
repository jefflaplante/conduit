package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// `conduit plugins reload`: ask the running gateway to read the plugins
// section of its (approved) config file and every plugin's manifest again
// and put them in use, without a restart (docs/plugins.md, "Reloading
// plugins"). `conduit config accept` asks the same after a change confined
// to the plugins section.

// pluginsReloadTimeout bounds the wait: manifests (10 s each, in
// parallel), the stop of the tile loop and timers (30 s at most), the swap.
const pluginsReloadTimeout = 2 * time.Minute

func pluginsReloadCmd() *cobra.Command {
	var token string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "reload",
		Short: "Have the running gateway load its plugins again, without a restart",
		Long: `Asks the running gateway to read the plugins section of its config file and
every plugin's manifest again, and to use them at once: a plugin added to the
config, removed from it or changed, or a plugin program upgraded with new
tools or views, is in use without restarting the gateway.

The config file must be the approved one (run ` + "`conduit config accept`" + ` after
editing it; accept asks for this reload itself when only plugins changed).
Only the plugins section is taken from it: other sections that differ from
what the gateway runs are named and apply at the next restart.

Run as the user the gateway runs as, no token is needed: the CLI asks over
the gateway's control socket (<pidfile>.sock, beside conduit.pid), which
answers only that user. Otherwise, or with --token, it asks the HTTP
endpoint with an owner token: --token, else $CONDUIT_TOKEN, else the one
the TUI saved (~/.conduit/tui.json).`,
		Example: `  conduit plugins reload
  conduit plugins reload --json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ans, err := requestPluginsReload(cmd, token)
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(os.Stdout, ans)
			}
			fmt.Print(reloadSummary(ans))
			if len(ans.Failed) > 0 {
				return fmt.Errorf("%d %s did not load", len(ans.Failed), plural(len(ans.Failed), "plugin", "plugins"))
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&token, "token", "", "owner token: ask over HTTP instead of the control socket")
	cmd.Flags().Int("port", 0, "gateway port (default: from the config, then the pidfile)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the gateway's answer as JSON")
	return cmd
}

// pluginsReloadAnswer mirrors gateway.PluginReloadResult, plus the error
// form.
type pluginsReloadAnswer struct {
	Loaded []string `json:"loaded"`
	Failed []struct {
		Plugin string `json:"plugin"`
		Error  string `json:"error"`
	} `json:"failed,omitempty"`
	Disabled []string `json:"disabled,omitempty"`
	Added    []string `json:"added,omitempty"`
	Removed  []string `json:"removed,omitempty"`
	Changed  []string `json:"changed,omitempty"`
	Tools    int      `json:"tools"`
	Rejected []string `json:"rejected,omitempty"`
	Restart  []string `json:"restart,omitempty"`
	Error    string   `json:"error,omitempty"`
	Code     string   `json:"code,omitempty"`
}

// errGatewayNotAnswering: nothing listens where the gateway should.
var errGatewayNotAnswering = errors.New("the gateway did not answer")

// askPluginsReload posts the reload and returns the gateway's answer, or
// an error saying why it was refused.
func askPluginsReload(cmd *cobra.Command, token string) (pluginsReloadAnswer, error) {
	url := fmt.Sprintf("http://localhost:%d/api/plugins/reload", resolveStatusPort(cmd))
	var ans pluginsReloadAnswer
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(nil))
	if err != nil {
		return ans, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := (&http.Client{Timeout: pluginsReloadTimeout}).Do(req)
	if err != nil {
		return ans, fmt.Errorf("%w at %s (is it running?): %v", errGatewayNotAnswering, url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return decodeReloadAnswer(resp.StatusCode, raw)
}

// decodeReloadAnswer reads the gateway's answer (the same from the HTTP
// endpoint and the control socket).
func decodeReloadAnswer(status int, raw []byte) (pluginsReloadAnswer, error) {
	var ans pluginsReloadAnswer
	if err := json.Unmarshal(raw, &ans); err != nil {
		// An older gateway (no such endpoint) or the auth middleware.
		ans.Error = strings.TrimSpace(string(raw))
		if len(ans.Error) > 200 {
			ans.Error = ans.Error[:200]
		}
	}
	if status != http.StatusOK {
		msg := ans.Error
		if msg == "" {
			msg = http.StatusText(status)
		}
		return ans, fmt.Errorf("the gateway refused (%d %s): %s", status, ans.Code, msg)
	}
	return ans, nil
}

// reloadSummary is what a reload prints.
func reloadSummary(a pluginsReloadAnswer) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Plugins reloaded: %d loaded, %d %s registered.\n", len(a.Loaded), a.Tools, plural(a.Tools, "tool", "tools"))
	for _, l := range []struct {
		what  string
		names []string
	}{{"Added", a.Added}, {"Removed", a.Removed}, {"Changed", a.Changed}, {"Disabled", a.Disabled}} {
		if len(l.names) > 0 {
			fmt.Fprintf(&b, "  %s: %s\n", l.what, strings.Join(l.names, ", "))
		}
	}
	for _, f := range a.Failed {
		fmt.Fprintf(&b, "  Not loaded: %s: %s\n", f.Plugin, f.Error)
	}
	for _, r := range a.Rejected {
		fmt.Fprintf(&b, "  Refused: %s\n", r)
	}
	if len(a.Restart) > 0 {
		fmt.Fprintf(&b, "Other changes need a restart to apply (conduit restart): %s\n", strings.Join(a.Restart, ", "))
	}
	return b.String()
}
