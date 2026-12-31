package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/cobra"

	"conduit/internal/plugins"
	"conduit/internal/top"
	"conduit/internal/topui"
	"conduit/internal/version"
)

// `conduit top plugin` speaks the plugin protocol (docs/plugins.md): the
// same binary as the gateway draws the System page of Aegis (docs/top.md).
// It asks the gateway that started it over the control socket, whose path
// the gateway passes in plugins.EnvControlSocket.

// topPluginAsk bounds asking the gateway; a tile waits for it.
const topPluginAsk = 5 * time.Second

// Between the entry's timer rounds the plugin asks for another: soon while
// turns run, later while nothing does. While nobody is connected a round
// only looks whether that is still so.
const (
	topPluginBusyTick = 5
	topPluginIdleTick = 10
	// topPluginFull is how often every tile is redrawn; the rounds
	// between redraw only what the turns change.
	topPluginFull = 30 * time.Second
)

type topPlugin struct {
	name    string // the entry's
	ask     func(context.Context) (top.Snapshot, error)
	stop    func(ctx context.Context, session, turn string) (int, error)
	job     func(context.Context, top.JobRequest) (top.Job, error)
	failure func(context.Context, top.FailureRequest) (top.JobFailure, error)
}

func topPluginCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "plugin manifest | call <tool> | view <name>",
		Short: "Speak the plugin protocol: the System page of Aegis",
		Long: `The gateway runs this for a plugin entry whose path is the conduit binary
and whose args are ["top", "plugin"] (docs/top.md). It is not meant to be
run by hand; try "conduit plugins view conduit running" instead.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			name := os.Getenv("CONDUIT_PLUGIN")
			if name == "" {
				name = "conduit"
			}
			if os.Getenv(plugins.EnvMember) != "" {
				return errors.New("the monitor is the owner's: it cannot be a member's plugin")
			}
			c := &topClient{socket: os.Getenv(plugins.EnvControlSocket)}
			p := topPlugin{name: name, ask: c.Snapshot, stop: c.Stop, job: c.Job, failure: c.Failure}
			ctx, cancel := context.WithTimeout(cmd.Context(), topPluginAsk)
			defer cancel()
			out, err := p.run(ctx, args, cmd.InOrStdin())
			if err != nil {
				return err
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(out)
		},
	}
}

func (p topPlugin) run(ctx context.Context, args []string, in io.Reader) (any, error) {
	switch {
	case args[0] == "manifest" && len(args) == 1:
		return p.manifest(), nil
	case args[0] == "view" && len(args) == 2:
		var req plugins.ViewRequest
		if err := readRequest(in, &req); err != nil {
			return nil, err
		}
		return p.view(ctx, args[1], req.Args), nil
	case args[0] == "call" && len(args) == 2:
		var req plugins.CallRequest
		if err := readRequest(in, &req); err != nil {
			return nil, err
		}
		return p.call(ctx, args[1], req), nil
	}
	return nil, errors.New("use: manifest | call <tool> | view <name>")
}

// readRequest reads one JSON document; an empty input is an empty request.
func readRequest(in io.Reader, out any) error {
	raw, err := io.ReadAll(io.LimitReader(in, 1<<20))
	if err != nil || len(raw) == 0 {
		return err
	}
	return json.Unmarshal(raw, out)
}

func (p topPlugin) manifest() plugins.Manifest {
	m := plugins.Manifest{
		Protocol: plugins.ProtocolVersion, Name: p.name, Version: version.Version,
		Description: "Conduit's own monitor: turns, model speed, processes and memory.",
		Tools: []plugins.Tool{
			{Name: "status", Effect: "read", InputSchema: map[string]any{"type": "object"},
				Description: "What the gateway is doing now: turns in flight with their state and tokens a second, memory, CPU, model speeds over the last hour, and services with problems."},
			{Name: "refresh", Effect: "read", InputSchema: map[string]any{"type": "object"}, Origins: []string{plugins.OriginTimer, plugins.OriginCLI},
				Description: "Redraws the System page; the gateway's timer calls it."},
			{Name: topui.StopTool, Effect: "write", Origins: []string{plugins.OriginTap, plugins.OriginCLI}, Changes: []string{"running", topui.TurnView},
				Description: "Stops a running turn and its sub-agents, as /stop does.",
				InputSchema: map[string]any{"type": "object", "required": []any{"turn"}, "properties": map[string]any{
					"turn": map[string]any{"type": "string", "description": "The turn as status and the page name it, such as t12-1798601286."}}}},
		},
	}
	m.Tools = append(append(m.Tools, jobTools()...), failureTools()...)
	for _, v := range topui.TileViews {
		m.Views = append(m.Views, plugins.View{Name: v.Name, Title: v.Title, Description: v.Description, Sheet: v.Sheet})
		if !v.Sheet {
			m.Tools[1].Changes = append(m.Tools[1].Changes, v.Name)
		}
	}
	m.Tools[1].Changes = append(m.Tools[1].Changes, topui.TurnView, topui.JobView, topui.FailureView)
	return m
}

func (p topPlugin) view(ctx context.Context, name string, args map[string]any) plugins.ViewResult {
	s, err := p.snapshot(ctx)
	if err != nil {
		return plugins.ViewResult{Error: err.Error()}
	}
	if id, _ := args["job"].(string); name == topui.JobView && id != "" {
		// The snapshot has only the start of a prompt.
		for i, j := range s.Jobs {
			if j.ID != id && topui.JobRef(j.ID) != id {
				continue
			}
			if whole, err := p.job(ctx, top.JobRequest{ID: j.ID, Action: top.JobGet}); err == nil {
				s.Jobs[i] = whole
			}
		}
	}
	if id, _ := args["failure"].(string); name == topui.FailureView && id != "" {
		for i, f := range s.Failures {
			if f.ID != id {
				continue
			}
			if whole, err := p.failure(ctx, top.FailureRequest{ID: id, Action: top.FailureGet}); err == nil {
				s.Failures[i] = whole
			}
		}
	}
	t, ok := topui.DrawTile(name, args, s)
	if !ok {
		return plugins.ViewResult{Error: fmt.Sprintf("no view called %q", name)}
	}
	root, err := json.Marshal(t.Root)
	if err != nil {
		return plugins.ViewResult{Error: err.Error()}
	}
	return plugins.ViewResult{OK: true, Title: t.Title, Detail: t.Detail, Column: t.Column, Root: root}
}

// snapshot leaves this plugin's own runs out of the processes: every look
// would otherwise show the looking.
func (p topPlugin) snapshot(ctx context.Context) (top.Snapshot, error) {
	s, err := p.ask(ctx)
	if err != nil {
		return s, err
	}
	keep := s.Procs[:0]
	for _, pr := range s.Procs {
		if pr.Owner != "plugin "+p.name {
			keep = append(keep, pr)
		}
	}
	s.Procs = keep
	return s, nil
}

func (p topPlugin) call(ctx context.Context, tool string, req plugins.CallRequest) plugins.CallResult {
	fail := func(err error) plugins.CallResult { return plugins.CallResult{Error: err.Error()} }
	if isJobTool(tool) || isFailureTool(tool) || tool == topui.StopTool {
		if o := req.Context.Origin; o != plugins.OriginTap && o != plugins.OriginCLI {
			return fail(errors.New(plugins.OriginRefusal(tool, o)))
		}
	}
	if isJobTool(tool) {
		content, err := p.callJob(ctx, tool, req.Args)
		if err != nil {
			return fail(err)
		}
		return plugins.CallResult{OK: true, Content: content, Changed: []string{"jobs", topui.JobView, "running"}, NextTickSeconds: topPluginBusyTick}
	}
	if isFailureTool(tool) {
		content, err := p.callFailure(ctx, tool, req.Args)
		if err != nil {
			return fail(err)
		}
		return plugins.CallResult{OK: true, Content: content, Changed: failureChanges, NextTickSeconds: topPluginBusyTick}
	}
	s, err := p.snapshot(ctx)
	if err != nil {
		return fail(err)
	}
	switch tool {
	case "status":
		return plugins.CallResult{OK: true, Content: topui.Summary(s)}
	case "refresh":
		return refreshResult(s, req.Context.Origin == plugins.OriginCLI)
	case topui.StopTool:
		id, _ := req.Args["turn"].(string)
		for _, t := range s.Turns {
			if topui.TurnRef(t) != id {
				continue
			}
			subs, err := p.stop(ctx, t.Session, t.ID)
			if err != nil {
				return fail(err)
			}
			msg := "Stopped " + t.Name + "."
			if subs > 0 {
				msg = fmt.Sprintf("Stopped %s and its sub-agents (%d).", t.Name, subs)
			}
			return plugins.CallResult{OK: true, Content: msg, Changed: []string{"running", topui.TurnView}, NextTickSeconds: topPluginBusyTick}
		}
		return fail(errors.New("that turn is no longer running"))
	}
	return fail(fmt.Errorf("no tool called %q", tool))
}

// refreshResult says which tiles to redraw and when to be asked again.
func refreshResult(s top.Snapshot, all bool) plugins.CallResult {
	r := plugins.CallResult{OK: true, Content: "Redrawing."}
	if s.Gateway.Clients == 0 && !all {
		r.Content, r.NextTickSeconds = "Nobody is connected.", topPluginIdleTick
		return r
	}
	busy := len(s.Turns) > 0
	r.NextTickSeconds = topPluginIdleTick
	if busy {
		r.NextTickSeconds = topPluginBusyTick
	}
	// The plugin keeps no state: the first round of each half minute is
	// the full one.
	if all || s.Time.Sub(s.Time.Truncate(topPluginFull)) < time.Duration(r.NextTickSeconds)*time.Second {
		for _, v := range topui.TileViews {
			r.Changed = append(r.Changed, v.Name)
		}
		return r
	}
	r.Changed = []string{"running"}
	for _, j := range s.Jobs {
		if j.Running {
			r.Changed = append(r.Changed, "jobs", topui.JobView, "failures", topui.FailureView)
			break
		}
	}
	if busy {
		r.Changed = append(r.Changed, "processes", topui.TurnView)
	}
	return r
}
