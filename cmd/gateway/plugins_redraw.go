package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"conduit/internal/tui"

	"github.com/spf13/cobra"
)

// `conduit plugins redraw [plugin]`: ask the running gateway to draw its
// plugin tiles again now (docs/plugins.md, "Redraw"). Unlike the other
// plugins commands it needs the gateway, since the gateway holds the home
// screen, and an owner token to ask with.

// pluginsRedrawTimeout bounds the wait for every plugin's view.
const pluginsRedrawTimeout = 2 * time.Minute

func pluginsRedrawCmd() *cobra.Command {
	var token, page string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "redraw [plugin]",
		Short: "Have the running gateway draw plugin tiles again now",
		Long: `Asks the running gateway to run the views behind its plugin home tiles
again and store what changed, without waiting for the five-minute redraw.
With a plugin name only that plugin's tiles are drawn.

The gateway wants an owner token: --token, else $CONDUIT_TOKEN, else the
one the TUI saved (~/.conduit/tui.json). A tile drawn in the last few
seconds is left alone and counted as fresh.`,
		Example: `  conduit plugins redraw
  conduit plugins redraw bujo`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			plugin := ""
			if len(args) == 1 {
				plugin = args[0]
			}
			return runPluginsRedraw(cmd, plugin, page, token, asJSON)
		},
	}
	cmd.Flags().StringVar(&token, "token", "", "owner token (default: $CONDUIT_TOKEN, then the TUI's saved token)")
	cmd.Flags().StringVar(&page, "page", "", "only the tiles on the home page with this id")
	cmd.Flags().Int("port", 0, "gateway port (default: from the config, then the pidfile)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the gateway's answer as JSON")
	return cmd
}

// redrawToken picks the token to ask with.
func redrawToken(flag string) (string, error) {
	if flag != "" {
		return flag, nil
	}
	if t := os.Getenv("CONDUIT_TOKEN"); t != "" {
		return t, nil
	}
	if t, ok := tui.LoadSavedToken(); ok {
		return t, nil
	}
	return "", fmt.Errorf("no token: pass --token or set CONDUIT_TOKEN (make one with `conduit token create`)")
}

type pluginsRedrawAnswer struct {
	Drawn  int      `json:"drawn"`
	Fresh  int      `json:"fresh"`
	Failed []string `json:"failed,omitempty"`
	Error  string   `json:"error,omitempty"`
	Code   string   `json:"code,omitempty"`
}

func runPluginsRedraw(cmd *cobra.Command, plugin, page, tokenFlag string, asJSON bool) error {
	token, err := redrawToken(tokenFlag)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{"plugin": plugin, "page": page})
	url := fmt.Sprintf("http://localhost:%d/api/plugins/redraw", resolveStatusPort(cmd))
	ans, status, err := postPluginsRedraw(url, token, body)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		msg := ans.Error
		if msg == "" {
			msg = http.StatusText(status)
		}
		return fmt.Errorf("the gateway refused (%d %s): %s", status, ans.Code, msg)
	}
	if asJSON {
		return printJSON(os.Stdout, ans)
	}
	fmt.Println(redrawSummary(ans))
	if len(ans.Failed) > 0 {
		return fmt.Errorf("%d tiles show an error; see the gateway log", len(ans.Failed))
	}
	return nil
}

func postPluginsRedraw(url, token string, body []byte) (pluginsRedrawAnswer, int, error) {
	var ans pluginsRedrawAnswer
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return ans, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: pluginsRedrawTimeout}).Do(req)
	if err != nil {
		return ans, 0, fmt.Errorf("the gateway did not answer at %s (is it running?): %w", url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err := json.Unmarshal(raw, &ans); err != nil {
		// Not this endpoint's JSON: an older gateway, or the auth
		// middleware's own answer.
		ans.Error = strings.TrimSpace(string(raw))
		if len(ans.Error) > 200 {
			ans.Error = ans.Error[:200]
		}
	}
	return ans, resp.StatusCode, nil
}

// redrawSummary is the one line a redraw prints.
func redrawSummary(a pluginsRedrawAnswer) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d %s drawn", a.Drawn, plural(a.Drawn, "tile", "tiles"))
	if a.Fresh > 0 {
		fmt.Fprintf(&b, ", %d already fresh", a.Fresh)
	}
	if len(a.Failed) > 0 {
		fmt.Fprintf(&b, ", %d showing an error: %s", len(a.Failed), strings.Join(a.Failed, ", "))
	}
	if a.Drawn == 0 && a.Fresh == 0 {
		return "No plugin tiles to draw."
	}
	return b.String()
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
