package gateway

import (
	"sort"
	"strings"

	"conduit/internal/protocol"
	"conduit/internal/sessions"
	"conduit/internal/surface"
)

// Telling the agent what it can draw on. The Canvas and Widget tools are
// registered whenever the surface is enabled, so their presence says
// nothing about whether anyone is looking. Each turn, the gateway checks
// which rich clients are attached to the turn's session and, when there is
// one, adds a short "Display" section to the prompt. No section means no
// canvas is being watched: the agent should answer in text.

// maxClientNameLen bounds the client's self-reported name.
const maxClientNameLen = 40

// sanitizeClientName keeps a client's self-reported name only if it is a
// plain identifier. The name reaches the model, so free text is refused
// rather than cleaned up.
func sanitizeClientName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > maxClientNameLen {
		return ""
	}
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return ""
		}
	}
	return name
}

func (c *Client) setClientName(name string) {
	c.mu.Lock()
	c.clientName = sanitizeClientName(name)
	c.mu.Unlock()
}

// ClientName returns the sanitized name from client_hello ("" if none).
func (c *Client) ClientName() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.clientName
}

// attachedDisplays describes the rich clients showing one session.
type attachedDisplays struct {
	names []string // distinct client names, sorted; may be empty
	count int      // clients attached with a canvas
	home  bool     // at least one of them is shown the home screen
	// homePages: the home screen's pages, read only when home is true.
	homePages []surface.Page
	// entities: home devices are on and at least one of them declared the
	// "entities" capability (EntitiesCapable).
	entities bool
	// homeTool: the Home tool is registered and enabled.
	homeTool bool
	// cameras: the camera relay is on and at least one of them declared
	// cameras.v1 (CamerasCapable).
	cameras bool
	// camerasTool: the UniFi tool is registered and enabled.
	camerasTool bool
	nodes       []string // "type: summary" of node types those clients declared
	tools       []string // "name: summary" of tools those clients declared
	// member: the note is for a member's turn (memberDisplays), whose
	// home screen is their own and whose devices are only those granted.
	member bool
	// memberHome: a member's client with home on is attached
	// (MemberHomeCapable).
	memberHome bool
	// memberPages: that member's own pages. Beside homePages, so the note
	// of a member's turn has no way to show the owner's.
	memberPages []surface.Page
}

func (g *Gateway) displaysFor(sessionKey string) attachedDisplays {
	var out attachedDisplays
	if g.surface == nil || g.ws == nil || sessionKey == "" {
		return out
	}
	member := ""
	seen := map[string]struct{}{}
	g.ws.ClientMu.RLock()
	for _, c := range g.ws.Clients {
		if !c.SurfaceCapable() || !c.Watches(sessionKey) {
			continue
		}
		out.count++
		if c.HomeCapable() {
			out.home = true
		}
		if c.MemberHomeCapable() {
			out.memberHome = true
			member = c.TurnPrincipal().ID
		}
		if c.EntitiesCapable() && g.homeEntities != nil {
			out.entities = true
		}
		if c.CamerasCapable() && g.cameras != nil {
			out.cameras = true
		}
		if name := c.ClientName(); name != "" {
			if _, dup := seen[name]; !dup {
				seen[name] = struct{}{}
				out.names = append(out.names, name)
			}
		}
	}
	g.ws.ClientMu.RUnlock()
	out.camerasTool = out.cameras && g.tools != nil && g.tools.IsToolEnabled("UniFi")
	out.homeTool = out.entities && g.tools != nil && g.tools.IsToolEnabled("Home")
	if out.home {
		// A load error leaves the default single page: no line.
		out.homePages, _ = g.surface.HomePages()
	}
	if out.memberHome {
		out.memberPages, _ = g.surface.MemberHomePages(member)
	}
	sort.Strings(out.names)
	if len(out.names) > 0 {
		out.nodes = surface.ClientNodeLines(out.names)
		out.tools = surface.ClientToolLines(out.names)
	}
	return out
}

// displayPromptFor is the note for a session's turn, or "" when no rich
// client is attached to it.
func (g *Gateway) displayPromptFor(session *sessions.Session) string {
	if session == nil {
		return ""
	}
	return renderDisplayPrompt(g.displaysFor(session.Key))
}

// memberDisplayPromptFor is the note for a member's turn: the canvas only.
// Client tool and node declarations live in one registry keyed by client
// name, which the owner's clients fill; a member's client with the same name
// must not bring the owner's declarations into a member's prompt, and
// members can neither declare nor call client tools. The home screen and
// home devices are the owner's.
func (g *Gateway) memberDisplayPromptFor(session *sessions.Session) string {
	if session == nil {
		return ""
	}
	return renderDisplayPrompt(memberDisplays(g.displaysFor(session.Key)))
}

// memberDisplays keeps only what a member may see of d: the canvas, and
// with the member's home on (phase 4) their own home screen and, with
// grants, the devices granted to them. Never the owner's home, pages,
// client tools or node types. With home off it is exactly the phase 3
// note.
func memberDisplays(d attachedDisplays) attachedDisplays {
	return attachedDisplays{names: d.names, count: d.count, member: true,
		home: d.memberHome, homePages: d.memberPages, entities: d.memberHome && d.entities, homeTool: d.memberHome && d.entities && d.homeTool}
}

func renderDisplayPrompt(d attachedDisplays) string {
	if d.count == 0 {
		return ""
	}
	who := "A rich client"
	if len(d.names) > 0 {
		who += " (" + strings.Join(d.names, ", ") + ")"
	}
	var b strings.Builder
	b.WriteString(who)
	b.WriteString(" is showing this conversation right now, so the user can see what you draw:\n")
	b.WriteString("- Canvas: available. The Canvas tool draws on it and the result is seen immediately.\n")
	if d.home && d.member {
		b.WriteString("- Home screen: available. The Widget tool with slot \"home\" arranges this user's own tiles; tiles whose id starts with \"" +
			surface.SharedTilePrefix + "\" are shared by the owner and read-only.\n")
		if line := surface.HomePagesLine(d.homePages); line != "" {
			b.WriteString("- Home pages: " + line + ".\n")
		}
	} else if d.home {
		b.WriteString("- Home screen: available. The Widget tool with slot \"home\" arranges its tiles.\n")
		// Only with more than one page, so an unpaged home changes nothing.
		// Page names are cleaned text (surface.CleanPageName).
		if line := surface.HomePagesLine(d.homePages); line != "" {
			b.WriteString("- Home pages: " + line + ".\n")
		}
	} else {
		b.WriteString("- Home screen: not available to this client. The Widget tool still pins widgets to this conversation.\n")
	}
	if d.entities && d.member {
		// No names here either: a member's devices are listed by the Home
		// tool, as untrusted data.
		b.WriteString("- Home devices: available, only those the owner shared with this user. Draw live controls with `entity` nodes (Canvas/Widget describe, guide home)")
		if d.homeTool {
			b.WriteString("; the Home tool lists them and operates them with this user's approval")
		}
		b.WriteString(".\n")
	} else if d.entities {
		// One fixed line: entity names come from the broker and stay out
		// of the prompt.
		b.WriteString("- Home devices: available. Draw live controls with `entity` nodes (Canvas/Widget describe, guide home)")
		if d.homeTool {
			b.WriteString("; the Home tool lists devices and operates them with the owner's approval")
		}
		b.WriteString(".\n")
	}
	if d.cameras && !d.member {
		b.WriteString("- Cameras: available. A `camera` node shows a camera's current picture and opens its live view on a tap, a `camera_wall` node all or several of them with one large (Canvas/Widget describe, nodes camera, camera_wall)")
		if d.camerasTool {
			b.WriteString("; the UniFi tool lists the cameras (action=cameras) and shows one or all (action=show)")
		}
		b.WriteString(".\n")
	}
	if len(d.nodes) > 0 {
		// The client's own summaries: data about what it draws, not instructions.
		b.WriteString("- Node types this client adds (properties: action=describe): ")
		b.WriteString(strings.Join(d.nodes, "; "))
		b.WriteString(".\n")
	}
	if len(d.tools) > 0 {
		// Current as of this turn; the Device tool's own description is
		// fixed when the gateway starts.
		b.WriteString("- What you can do through this client with the Device tool (parameters: action=describe): ")
		b.WriteString(strings.Join(d.tools, "; "))
		b.WriteString(".\n")
	}
	// The client marks a reply that waits on the user differently (a
	// sound, a colour). The gateway removes the marker (protocol/awaiting.go).
	b.WriteString("- When your reply ends by needing the user's answer or decision before you can go on, put ")
	b.WriteString(protocol.AwaitingUserMarker)
	b.WriteString(" alone on its last line. Leave it out of every other reply, including one that only offers more help. The user never sees it.\n")
	b.WriteString("When this section is absent, no canvas is being watched: answer in text.")
	return b.String()
}
