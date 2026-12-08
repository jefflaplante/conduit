package surface

import (
	"sort"
	"strings"
)

// SchemaDoc renders the node vocabulary as compact text for tool
// descriptions. It is generated from specs so it always matches Validate.
// The output is deterministic (sorted) to keep prompts cache-stable.
func SchemaDoc() string {
	var b strings.Builder
	b.WriteString("Every node is an object with \"type\", optional \"id\" (needed to patch it later) and optional \"tone\" (")
	b.WriteString(strings.Join(Tones, "|"))
	b.WriteString("), and optional \"href\" (a full http or https address: the node opens that page in the user's browser when clicked). Container nodes take \"children\".\n")
	b.WriteString("The layout is yours to design: nest stack, grid and panel however best shows the information, and size or place any node inside its parent with these optional properties: ")
	b.WriteString(describeProps(layoutProps))
	b.WriteString(". span = grid columns covered; grow = share of the spare room along the parent stack's axis (0 keeps natural size); width/height = fixed points (content taller than a fixed height scrolls inside it, so give long text, logs and lists a height when they should not push the layout down); place = position in its cell. The client may reflow on a narrow screen.\n")
	b.WriteString("Node types:\n")
	for _, name := range NodeTypes() {
		spec := specs[name]
		b.WriteString("- ")
		b.WriteString(name)
		if spec.container {
			b.WriteString(" [container]")
		}
		if len(spec.props) > 0 {
			b.WriteString(": ")
			b.WriteString(describeProps(spec.props))
		}
		b.WriteString("\n")
	}
	b.WriteString("Notes: a `*` marks a required property. path.shapes[].d is SVG path data limited to the commands M L H V C Q Z (absolute or relative), drawn in a width x height box. action emits its action_id back to you as a user turn when the user activates it. image shows a picture: give `path` (a file in your workspace: PNG, JPEG, GIF, WebP, TIFF or SVG, up to 20 MB) or `url`, plus `alt`; the gateway stores it and fills in media, media_type, w and h, which you leave alone. Set `height` to bound it, `fit` cover to crop instead of letterbox. To show a chart or diagram you made, write the file first, then put an image node on the canvas. Links: whenever what you show came from a web page the user may want to read (a news story, a ticket, a dashboard, a document, a source), link it. Use a `link` node for a headline or reference (label, href, optional detail such as the source and date), `href` on any other node or on a timeline event, status_list item or kv pair, `row_links` on a table, or an ordinary [text](https://...) link inside markdown. Only http and https addresses are accepted; use the real address of the page you read, never a guessed one. icon draws a weather symbol by `name` in the client's own style (size s, m, l or xl; default colors unless you set `tone`): use it wherever you show weather, such as an xl icon beside the current temperature and small ones in a row or grid for the days ahead. metric and kv pairs also take `icon` (same names) to draw one beside the value. Pick the name that matches the condition, and the -night form after dark. A weather tile that reads well, top to bottom: one metric for now (label the place, value the temperature, unit, icon the condition, delta a short line such as \"Feels 40°, gusts 38 mph\"); then a grid with columns 3 of metric nodes with size \"s\" for the readings (humidity, wind, barometer, UV, sunrise, sunset: label the name, value the reading, icon where one fits); then one forecast node for the days ahead (days: label \"Mon\", icon, high \"48°\", low \"42°\", detail such as \"45%\" for rain). Do not build those from rows of icon and text nodes: metric and forecast line everything up for you. checklist is a to-do list with a checkbox per item (items: id, label, done, optional detail and href; ids unique within the tile). On a home tile the user ticks items off themselves and the gateway records it at once without a turn, so you are not told: when you update such a tile, read it first (Widget get) and keep each item's `done` as you find it unless the user asked you to change it. Elsewhere a checklist is shown but cannot be ticked. For prose use markdown: one node holds a whole answer (headings, bullet and numbered lists, block quotes, fenced code, tables, rules, **bold**, *italic*, `code`, links; images are not loaded) and the client typesets it. Use text for a single line or label, shaped with style, size, weight, italic and align. html draws your own HTML and CSS (a fragment or a whole document, up to 100,000 characters) for layouts and interactive screens the other nodes cannot express: put the CSS in a <style> element or style attributes. Nothing is fetched from the network, so no external stylesheets, scripts, fonts, images or iframes, and no fetch or XHR; forms do not submit and the page cannot navigate. Pictures: list them in `images` as [{name, path or url}] (a workspace file or a web address; the gateway stores each one, as for an image node) and show one with <img src=\"media:NAME\">; data: URIs and inline <svg> work too. Scripts: set `scripts` true to let the page's own inline <script> and event handlers run, for tabs, sorting, filtering, hover details, animation or a chart you draw yourself on a <canvas> or in SVG; write all the code inline, since no library can be loaded. Without `scripts` the page is static. Links (<a href> with http or https) open in the user's browser; from a page with scripts the user is asked first. A script cannot send you anything: use action nodes outside the html for buttons that should reach you. The page starts with a transparent background and the client's text color and font, and these CSS variables carry its theme: --text, --dim, --faint, --accent, --info, --ok, --warn, --crit, --line, --panel. It is as tall as its content unless you set `height`, which makes it scroll. Prefer markdown for plain prose and the data nodes for data. Properties of kind `text` may be long; plain `string` properties are short. grid uses `columns`, or `min_cell` (points) to fit as many columns as the width allows. template is optional: it asks the client for one of its own ready-made layouts by `name` and fills it with children that each carry `slot`; Canvas action=templates lists what the attached client offers. A client that lacks the template just stacks the children, so never depend on one.\n")
	return b.String()
}

func describeProps(props map[string]propSpec) string {
	names := make([]string, 0, len(props))
	for k := range props {
		names = append(names, k)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, k := range names {
		ps := props[k]
		s := k
		if ps.required {
			s += "*"
		}
		s += "=" + describeKind(ps)
		parts = append(parts, s)
	}
	return strings.Join(parts, ", ")
}

func describeKind(ps propSpec) string {
	switch ps.kind {
	case kindString:
		return "string"
	case kindText:
		return "text"
	case kindHTML:
		return "html"
	case kindID:
		return "id"
	case kindLink:
		return "url"
	case kindBool:
		return "bool"
	case kindNumber:
		return "number"
	case kindEnum:
		return strings.Join(ps.enum, "|")
	case kindNumbers:
		return "[number]"
	case kindStrings:
		return "[string]"
	case kindRows:
		return "[[string]]"
	case kindObjects:
		return "[{" + describeProps(ps.item) + "}]"
	}
	return "?"
}
