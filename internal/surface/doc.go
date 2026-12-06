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
	b.WriteString("). Container nodes take \"children\". Node types:\n")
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
	b.WriteString("Notes: a `*` marks a required property. path.shapes[].d is SVG path data limited to the commands M L H V C Q Z (absolute or relative), drawn in a width x height box. action emits its action_id back to you as a user turn when the user activates it.\n")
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
	case kindID:
		return "id"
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
