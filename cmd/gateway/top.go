package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/spf13/cobra"

	"conduit/internal/gateway"
	"conduit/internal/top"
	"conduit/internal/topui"
)

// `conduit top` (docs/top.md): the live monitor of the running gateway.

// TopRootCmd returns the `top` command.
func TopRootCmd() *cobra.Command {
	var interval time.Duration
	var once, asJSON bool
	var token string
	cmd := &cobra.Command{
		Use:   "top",
		Short: "Live monitor: turns, processes, memory and model speed",
		Long: `htop for the running gateway: the turns in flight with their tokens a
second, the gateway's processes and memory, the models and their servers,
plugins, services and the scheduled jobs. x stops a turn, after a question;
under Jobs you edit, reschedule, pause, run, stop and remove them. Files
edits the core markdown files, AI the model providers and aliases. Failed
lists what went wrong with the jobs, to look at, retry and resolve.

It asks the gateway over its control socket, as the user the gateway runs
as. With no socket it uses GET /api/top with an owner token.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			if interval < 200*time.Millisecond || interval > time.Hour {
				return errors.New("--interval must be between 200ms and 1h")
			}
			src := &topClient{cmd: cmd, token: token}
			ctx, cancel := context.WithTimeout(cmd.Context(), topAskTimeout)
			defer cancel()
			// Asked once up front whatever the mode: a gateway that does not
			// answer is an error here, not an empty screen.
			if _, err := src.Snapshot(ctx); err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if once || asJSON {
				// CPU shares are differences: the first look since a
				// while has none yet.
				time.Sleep(time.Second)
				snap, err := src.Snapshot(ctx)
				if err != nil {
					return err
				}
				if asJSON {
					enc := json.NewEncoder(out)
					enc.SetIndent("", "  ")
					return enc.Encode(snap)
				}
				return topui.Text(out, snap, 0, 120, 32)
			}
			if !stdinIsTerminal() || !isTerminal(os.Stdout) {
				return errors.New("conduit top needs a terminal; use --once or --json")
			}
			o := topui.Options{Interval: interval}
			if why := agentShellReason(); why != "" {
				o.NoStop = "Nothing is stopped or changed from here: " + why + "."
			}
			if src.token == "" {
				src.candidates()
			}
			src.httpPort()
			p := tea.NewProgram(topScreen{topui.New(src, nil, o)}, tea.WithAltScreen(), tea.WithContext(cmd.Context()))
			_, err := p.Run()
			return err
		},
	}
	cmd.Flags().DurationVarP(&interval, "interval", "i", time.Second, "time between updates")
	cmd.Flags().BoolVar(&once, "once", false, "print the first screen as text and leave")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print one snapshot as JSON and leave")
	cmd.Flags().StringVar(&token, "token", "", "owner token: ask over HTTP instead of the control socket")
	cmd.Flags().Int("port", 0, "gateway port for --token (default: from the config, then the pidfile)")
	cmd.AddCommand(topPluginCmd())
	return cmd
}

const topAskTimeout = 10 * time.Second

// topScreen runs topui.Model as a program.
type topScreen struct{ m topui.Model }

func (t topScreen) Init() tea.Cmd { return t.m.Init() }
func (t topScreen) View() string  { return t.m.View() }
func (t topScreen) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	m, cmd := t.m.Update(msg)
	if m.Done() {
		return topScreen{m}, tea.Quit
	}
	return topScreen{m}, cmd
}

// topClient asks the running gateway: over the control socket, or over
// HTTP with a token.
type topClient struct {
	cmd   *cobra.Command
	token string
	// socket is the control socket to use, "" = look for it.
	socket string

	// Where to look comes from the config, which is read once: reading it
	// may print a warning, and that would land on the screen every second.
	candsOnce, portOnce sync.Once
	cands               []string
	port                int
}

func (c *topClient) candidates() []string {
	c.candsOnce.Do(func() { c.cands = controlSocketCandidates() })
	return c.cands
}

// gatewayAlive is gatewayRunning over the remembered places.
func (c *topClient) gatewayAlive() bool {
	for _, sock := range c.candidates() {
		pid, err := readPidfile(strings.TrimSuffix(sock, gateway.ControlSocketSuffix))
		if err == nil && processAlive(pid) {
			return true
		}
	}
	return false
}

func (c *topClient) httpPort() int {
	c.portOnce.Do(func() { c.port = resolveStatusPort(c.cmd) })
	return c.port
}

func (c *topClient) Snapshot(ctx context.Context) (top.Snapshot, error) {
	var s top.Snapshot
	err := c.ask(ctx, gateway.ControlRequest{Op: gateway.ControlOpTopSnapshot}, http.MethodGet, "/api/top", &s)
	return s, err
}

func (c *topClient) Stop(ctx context.Context, session, turn string) (int, error) {
	var r gateway.TopStopResult
	err := c.ask(ctx, gateway.ControlRequest{Op: gateway.ControlOpTopStop, Session: session, Turn: turn}, http.MethodPost, "/api/top/stop", &r)
	return r.SubAgents, err
}

func (c *topClient) Job(ctx context.Context, req top.JobRequest) (top.Job, error) {
	var j top.Job
	err := c.ask(ctx, gateway.ControlRequest{Op: gateway.ControlOpTopJob, Job: &req}, http.MethodPost, "/api/top/job", &j)
	return j, err
}

func (c *topClient) Failure(ctx context.Context, req top.FailureRequest) (top.JobFailure, error) {
	var f top.JobFailure
	err := c.ask(ctx, gateway.ControlRequest{Op: gateway.ControlOpTopFailure, Failure: &req}, http.MethodPost, "/api/top/failure", &f)
	return f, err
}

func (c *topClient) File(ctx context.Context, req top.FileRequest) ([]top.File, error) {
	var f []top.File
	err := c.ask(ctx, gateway.ControlRequest{Op: gateway.ControlOpTopFile, File: &req}, http.MethodPost, "/api/top/file", &f)
	return f, err
}

func (c *topClient) AI(ctx context.Context, req top.AIRequest) ([]top.AIEntry, error) {
	var e []top.AIEntry
	err := c.ask(ctx, gateway.ControlRequest{Op: gateway.ControlOpTopAI, AI: &req}, http.MethodPost, "/api/top/ai", &e)
	return e, err
}

func (c *topClient) Fix(ctx context.Context, req top.FixRequest) (top.FixResult, error) {
	var r top.FixResult
	err := c.ask(ctx, gateway.ControlRequest{Op: gateway.ControlOpTopFix, Fix: &req}, http.MethodPost, "/api/top/fix", &r)
	return r, err
}

func (c *topClient) Skill(ctx context.Context, req top.SkillRequest) ([]top.Skill, error) {
	var s []top.Skill
	err := c.ask(ctx, gateway.ControlRequest{Op: gateway.ControlOpTopSkill, Skill: &req}, http.MethodPost, "/api/top/skill", &s)
	return s, err
}

func (c *topClient) ask(ctx context.Context, req gateway.ControlRequest, method, path string, out any) error {
	timeout := topAskTimeout
	if d, ok := ctx.Deadline(); ok {
		timeout = max(time.Until(d), time.Millisecond)
	}
	if c.token == "" {
		sock, err := c.socket, error(nil)
		if sock == "" {
			sock, err = findControlSocket(c.candidates())
		}
		if err == nil {
			var ans gateway.ControlAnswer
			if ans, err = askControlFor(sock, req, timeout); err == nil {
				return topAnswer(ans.Status, ans.Body, out)
			}
		}
		if c.cmd == nil {
			return err
		}
		token, tokErr := redrawToken("")
		if tokErr != nil {
			if errors.Is(err, errNoControlSocket) && !c.gatewayAlive() {
				return errors.New("no running gateway found")
			}
			return err
		}
		if herr := c.askHTTP(ctx, token, req, method, path, out); herr != nil {
			return fmt.Errorf("%w; over HTTP: %w", err, herr)
		}
		return nil
	}
	return c.askHTTP(ctx, c.token, req, method, path, out)
}

func (c *topClient) askHTTP(ctx context.Context, token string, creq gateway.ControlRequest, method, path string, out any) error {
	var body io.Reader
	if method == http.MethodPost {
		var raw []byte
		switch {
		case creq.Job != nil:
			raw, _ = json.Marshal(creq.Job)
		case creq.Failure != nil:
			raw, _ = json.Marshal(creq.Failure)
		case creq.File != nil:
			raw, _ = json.Marshal(creq.File)
		case creq.AI != nil:
			raw, _ = json.Marshal(creq.AI)
		case creq.Fix != nil:
			raw, _ = json.Marshal(creq.Fix)
		case creq.Skill != nil:
			raw, _ = json.Marshal(creq.Skill)
		default:
			raw, _ = json.Marshal(gateway.TopStopRequest{Session: creq.Session, Turn: creq.Turn})
		}
		body = bytes.NewReader(raw)
	}
	url := fmt.Sprintf("http://localhost:%d%s", c.httpPort(), path)
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("%w at %s", errGatewayNotAnswering, url)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, controlAnswerMax))
	if err != nil {
		return err
	}
	return topAnswer(resp.StatusCode, raw, out)
}

func topAnswer(status int, raw []byte, out any) error {
	if status == http.StatusOK {
		if err := json.Unmarshal(raw, out); err != nil {
			return errors.New("the gateway's answer is not one this command knows: are both the same version?")
		}
		return nil
	}
	var e struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	_ = json.Unmarshal(raw, &e)
	switch {
	case e.Code == "unknown_op" || status == http.StatusNotFound:
		return errors.New("the running gateway is older than this command: restart it (conduit restart)")
	case e.Error != "":
		return errors.New(e.Error)
	}
	return fmt.Errorf("the gateway refused (HTTP %d)", status)
}
