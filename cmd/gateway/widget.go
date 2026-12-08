package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"conduit/internal/protocol"
	"conduit/internal/surface"
	"conduit/internal/tui"

	"github.com/spf13/cobra"
)

// widgetActions are the actions a script can take. list and describe belong
// to an agent turn: a script has no conversation, so its widgets are home
// tiles and the gateway answers every write with a surface_result.
var widgetActions = []string{"put", "patch", "remove", "clear"}

// widgetOpts collects the flags of `conduit widget`: the same arguments the
// Widget tool takes, minus the ones a script cannot answer.
type widgetOpts struct {
	action              string
	id                  string
	title               string
	slot                string
	order               int
	span                int
	hidden              bool
	scene               string
	sceneFile           string
	refreshEvery        string
	refreshInstructions string
	nodeID              string
}

// resolvedSlot defaults to home: a script has no conversation to keep
// session widgets in.
func (o *widgetOpts) resolvedSlot() string {
	if o.slot == "" {
		return surface.HomeScope
	}
	return o.slot
}

// parseScene reads the scene JSON, which must be one node object.
func parseScene(s string) (surface.Node, error) {
	var n surface.Node
	if err := json.Unmarshal([]byte(s), &n); err != nil {
		return nil, fmt.Errorf("the scene is not a JSON node object: %v", err)
	}
	return n, nil
}

// readScene takes the scene from --scene or --scene-file, never both, and
// reads a file when one is given.
func readScene(o *widgetOpts) (surface.Node, error) {
	if o.scene != "" && o.sceneFile != "" {
		return nil, fmt.Errorf("give the scene as --scene or --scene-file, not both")
	}
	if o.sceneFile != "" {
		raw, err := os.ReadFile(o.sceneFile)
		if err != nil {
			return nil, fmt.Errorf("could not read the scene: %w", err)
		}
		return parseScene(string(raw))
	}
	if o.scene != "" {
		return parseScene(o.scene)
	}
	return nil, nil
}

// buildWidgetOp turns the flags into the op the Widget tool would build, so
// it goes through the same door and gets the same validation.
func buildWidgetOp(o *widgetOpts) (*surface.Op, error) {
	slot := o.resolvedSlot()
	valid := false
	for _, s := range surface.WidgetSlots {
		if s == slot {
			valid = true
			break
		}
	}
	if !valid {
		return nil, fmt.Errorf("slot must be one of: %v", surface.WidgetSlots)
	}
	switch o.action {
	case "put":
		if o.id == "" {
			return nil, fmt.Errorf("put needs --id")
		}
		if !surface.ValidID(o.id) {
			return nil, fmt.Errorf("--id %q is not a valid id (letters, digits and dashes)", o.id)
		}
		root, err := readScene(o)
		if err != nil {
			return nil, err
		}
		if root == nil && o.hidden {
			// A hidden tile shows nothing; give it the smallest valid scene.
			root = surface.Node{"type": "spacer", "size": float64(0)}
		}
		if root == nil {
			return nil, fmt.Errorf("put needs a scene (--scene or --scene-file)")
		}
		w := &surface.Widget{
			ID: o.id, Title: o.title, Slot: slot,
			Order: o.order, Hidden: o.hidden, Root: root,
		}
		if slot != surface.HomeScope {
			if o.span != 0 {
				return nil, fmt.Errorf("span applies only to home tiles (slot %q)", surface.HomeScope)
			}
			if o.refreshEvery != "" || o.refreshInstructions != "" {
				return nil, fmt.Errorf("refresh-every and refresh-instructions apply only to home tiles (slot %q)", surface.HomeScope)
			}
			return &surface.Op{Op: surface.OpWidgetPut, Widget: w}, nil
		}
		if o.refreshEvery != "" {
			w.Refresh = &surface.Refresh{Every: o.refreshEvery, Instructions: o.refreshInstructions}
		} else if o.refreshInstructions != "" {
			return nil, fmt.Errorf("refresh-instructions was given without refresh-every")
		}
		if o.span != 0 {
			if o.span < 1 || o.span > surface.MaxHomeSpan {
				return nil, fmt.Errorf("span must be 1 to %d columns", surface.MaxHomeSpan)
			}
			w.Span = o.span
		}
		return &surface.Op{Op: surface.OpWidgetPut, Widget: w}, nil

	case "patch":
		node, err := readScene(o)
		if err != nil {
			return nil, err
		}
		if o.id == "" || o.nodeID == "" || node == nil {
			return nil, fmt.Errorf("patch needs --id, --node-id and the replacement node (--scene or --scene-file)")
		}
		return &surface.Op{Op: surface.OpWidgetPatch, WidgetID: o.id, NodeID: o.nodeID, Node: node}, nil

	case "remove":
		if o.id == "" {
			return nil, fmt.Errorf("remove needs --id")
		}
		return &surface.Op{Op: surface.OpWidgetRemove, WidgetID: o.id}, nil

	case "clear":
		return &surface.Op{Op: surface.OpWidgetClear}, nil

	default:
		return nil, fmt.Errorf("action must be one of: %s", fmt.Sprintf("%q", widgetActions))
	}
}

// widgetMessage wraps the op in the frame the gateway's handler decodes:
// type surface_widget, the home scope, and an id the reply can echo.
func widgetMessage(msg *protocol.SurfaceWidget, op *surface.Op) *protocol.SurfaceWidget {
	msg.Type = protocol.TypeSurfaceWidget
	msg.ID = fmt.Sprintf("cli_%d", time.Now().UnixNano())
	msg.Timestamp = time.Now()
	msg.Scope = surface.HomeScope
	msg.Op = *op
	return msg
}

var (
	widgetURL     string
	widgetToken   string
	widgetTimeout time.Duration
)

// WidgetRootCmd is `conduit widget`: scripts push home tiles over the same
// WebSocket the TUI dials, authenticated the same way. The action is also
// the subcommand (`conduit widget put`), which reads better in a crontab;
// `conduit widget --action put` works too. Every level carries the same
// flags, so both spellings parse identically.
func WidgetRootCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "widget",
		Short: "Pin and update home-screen tiles from a script",
		Long: `Push a widget op to the running gateway's home screen, without an agent
turn. The scene is the same JSON the Widget tool's root takes, and the op
gets the same validation, saving and refresh scheduling as the tool's.

A tile that is on screen but was not saved, or whose refresh job was not
scheduled, is reported on stderr and exits non-zero: a cron job must not
read a partly applied put as success.

The action is given as the subcommand (put, patch, remove, clear) or as
--action.

Examples:
  conduit widget put --id pods --title Pods --scene '{"type":"metric","label":"Up","value":"3"}'
  conduit widget put --id pods --scene-file scene.json --span 2
  conduit widget put --id pods --scene-file scene.json --refresh-every 30m --refresh-instructions "Count the pods"
  conduit widget put --id news --slot home --hidden
  conduit widget patch --id pods --node-id up --scene '{"type":"metric","id":"up","value":"9"}'
  conduit widget remove --id pods
  conduit widget clear`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runWidget(cmd, widgetFlags(cmd))
		},
	}
	addWidgetFlags(cmd, &widgetOpts{})
	// The action is also the subcommand: `conduit widget put`.
	actions := map[string]*widgetOpts{}
	for _, a := range widgetActions {
		sub := &cobra.Command{
			Use:   a,
			Short: "see `conduit widget --help`",
			Args:  cobra.NoArgs,
			RunE: func(c *cobra.Command, args []string) error {
				return runWidget(c, actions[c.CalledAs()])
			},
		}
		o := &widgetOpts{action: a}
		actions[a] = o
		addWidgetFlags(sub, o)
		cmd.AddCommand(sub)
	}
	return cmd
}

// addWidgetFlags binds o's fields to cmd's flags. Every command in the
// widget tree gets the same set, so `conduit widget put --id` and
// `conduit widget --action put --id` parse the same way.
func addWidgetFlags(cmd *cobra.Command, o *widgetOpts) {
	f := cmd.Flags()
	f.StringVar(&o.action, "action", o.action, "put, patch, remove or clear (required)")
	f.StringVar(&o.id, "id", "", "widget id, e.g. deploy-status (put, patch, remove)")
	f.StringVar(&o.title, "title", "", "short widget title (put)")
	f.StringVar(&o.slot, "slot", "", "home (default) or dock, left, right, overlay")
	f.IntVar(&o.order, "order", 0, "position among tiles in the same slot, lowest first (put)")
	f.IntVar(&o.span, "span", 0, "home tiles only: width in columns of the home grid, 1 to 4 (put)")
	f.BoolVar(&o.hidden, "hidden", false, "hide the tile with this id instead of showing it; no scene needed (put)")
	f.StringVar(&o.scene, "scene", "", "scene JSON: the root node (put) or the replacement node (patch)")
	f.StringVar(&o.sceneFile, "scene-file", "", "read the scene JSON from a file")
	f.StringVar(&o.refreshEvery, "refresh-every", "", `home tiles only (put): an interval, a cron expression, or "off"`)
	f.StringVar(&o.refreshInstructions, "refresh-instructions", "", "home tiles only (put): what the refreshing turn should fetch")
	f.StringVar(&o.nodeID, "node-id", "", "id of the node to replace (patch)")
	f.StringVar(&widgetURL, "url", "", "gateway WebSocket URL (default: derived from --config)")
	f.StringVar(&widgetToken, "token", "", "authentication token (default: the saved TUI token)")
	f.DurationVar(&widgetTimeout, "timeout", 15*time.Second, "how long to wait for the gateway's answer")
}

// widgetFlags collects the flags of the command that is running into one
// opts value: the invoked command's own set (a subcommand's --action is
// preset) merged over the parent's, so flags given at either level count.
func widgetFlags(cmd *cobra.Command) *widgetOpts {
	o := &widgetOpts{}
	for _, c := range []*cobra.Command{cmd.Parent(), cmd} {
		if c == nil {
			continue
		}
		if f := c.Flags(); f != nil {
			o.action, _ = f.GetString("action")
			o.id, _ = f.GetString("id")
			o.title, _ = f.GetString("title")
			o.slot, _ = f.GetString("slot")
			o.order, _ = f.GetInt("order")
			o.span, _ = f.GetInt("span")
			o.hidden, _ = f.GetBool("hidden")
			o.scene, _ = f.GetString("scene")
			o.sceneFile, _ = f.GetString("scene-file")
			o.refreshEvery, _ = f.GetString("refresh-every")
			o.refreshInstructions, _ = f.GetString("refresh-instructions")
			o.nodeID, _ = f.GetString("node-id")
		}
	}
	return o
}

// runWidget builds the op, dials the gateway and waits for the receipt.
func runWidget(cmd *cobra.Command, opts *widgetOpts) error {
	op, err := buildWidgetOp(opts)
	if err != nil {
		return err
	}
	wsURL := widgetURL
	if !cmd.Flags().Changed("url") {
		port := 18789
		if cfg, cfgErr := loadGatewayConfigForTUI(cfgFile); cfgErr == nil && cfg.Port != 0 {
			port = cfg.Port
		}
		wsURL = fmt.Sprintf("ws://localhost:%d/ws", port)
	}
	token := widgetToken
	if token == "" {
		if saved, ok := tui.LoadSavedToken(); ok {
			token = saved
		}
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), widgetTimeout)
	defer cancel()
	conn, err := tui.DialGateway(ctx, wsURL, token)
	if err != nil {
		return err
	}
	// The home screen is the owner's: the gateway grants home writes only to
	// connections that have said hello with the home capability, so greet it
	// before the op. The greeting's snapshots also come back as ordinary
	// frames, which CallContext discards while it waits for the receipt.
	hello := map[string]interface{}{
		"type":         "client_hello",
		"client":       "widget-cli",
		"capabilities": []string{protocol.CapabilitySessionInfoV1, protocol.CapabilitySurfaceV1, protocol.CapabilitySurfaceHomeV1},
	}
	if _, err := conn.CallContext(ctx, hello, "session_info"); err != nil {
		conn.Close()
		return fmt.Errorf("the gateway did not answer the greeting: %w", err)
	}
	raw, err := json.Marshal(widgetMessage(&protocol.SurfaceWidget{}, op))
	if err != nil {
		conn.Close()
		return fmt.Errorf("could not encode the request: %w", err)
	}
	var frame map[string]interface{}
	if err := json.Unmarshal(raw, &frame); err != nil {
		conn.Close()
		return fmt.Errorf("could not encode the request: %w", err)
	}
	reply, err := conn.CallContext(ctx, frame, "surface_result")
	if err != nil {
		conn.Close()
		var gerr *tui.GatewayError
		if errors.As(err, &gerr) {
			return fmt.Errorf("the gateway refused the op (%s): %s", gerr.Code, gerr.Message)
		}
		return err
	}
	rev, _ := reply["rev"].(float64)
	delivered, _ := reply["delivered"].(float64)
	fmt.Printf("saved rev=%d delivered=%d\n", uint64(rev), int(delivered))
	if delivered == 0 {
		fmt.Println("no client is connected; the tile will appear when one connects")
	}
	if warnings, ok := reply["warnings"].([]interface{}); ok && len(warnings) > 0 {
		conn.Close()
		for _, w := range warnings {
			fmt.Fprintf(os.Stderr, "warning: %v\n", w)
		}
		os.Exit(1)
	}
	return conn.Close()
}
