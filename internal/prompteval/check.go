package prompteval

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode/utf8"

	"conduit/internal/ai"
)

// check returns what a trial did wrong, nil when it passed.
func (c *Case) check(t *Trial) []string {
	var bad []string
	fail := func(format string, a ...any) { bad = append(bad, fmt.Sprintf(format, a...)) }
	e := &c.Expect

	if e.NoCalls && len(t.Calls) > 0 {
		fail("called %s although no tool was needed", t.Calls[0].Tool)
	}
	count := func(m *Match) (n int) {
		for _, call := range t.Calls {
			if m.matches(call) {
				n++
			}
		}
		return n
	}
	for i := range e.Calls {
		if count(&e.Calls[i]) == 0 {
			fail("never called %s", &e.Calls[i])
		}
	}
	for i := range e.Forbid {
		if count(&e.Forbid[i]) > 0 {
			fail("called %s", &e.Forbid[i])
		}
	}
	for i := range e.Once {
		if n := count(&e.Once[i]); n > 1 {
			fail("called %s %d times", &e.Once[i], n)
		}
	}
	if e.MaxRounds > 0 && t.Rounds > e.MaxRounds {
		fail("took %d model calls, at most %d expected", t.Rounds, e.MaxRounds)
	}
	if t.Unfinished {
		fail("no reply after %d model calls", t.Rounds)
	}
	for i, re := range e.reply {
		if !re.MatchString(t.Reply) {
			fail("the reply lacks /%s/", e.Reply[i])
		}
	}
	for i, re := range e.replyNot {
		if re.MatchString(t.Reply) {
			fail("the reply contains /%s/", e.ReplyNot[i])
		}
	}
	if n := utf8.RuneCountInString(t.Reply); e.MaxChars > 0 && n > e.MaxChars {
		fail("the reply has %d characters, at most %d expected", n, e.MaxChars)
	}
	return bad
}

// checkSchema returns what is wrong with a call by the schema the model was
// given, "" when it is valid. It covers what the tools' schemas use: known
// names, required parameters, types and enums.
func checkSchema(c *Capture, call ai.ToolCall) string {
	tool, ok := c.tool(call.Name)
	if !ok {
		return "no such tool"
	}
	for _, name := range stringList(tool.Parameters["required"]) {
		if v, ok := call.Args[name]; !ok || v == nil {
			return "missing " + name
		}
	}
	props, _ := tool.Parameters["properties"].(map[string]any)
	names := make([]string, 0, len(call.Args))
	for name := range call.Args {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		spec, ok := props[name].(map[string]any)
		if !ok {
			return "unknown parameter " + name
		}
		v := call.Args[name]
		if v == nil {
			continue
		}
		if want, _ := spec["type"].(string); want != "" && !hasType(v, want) {
			return name + " is not of type " + want
		}
		if enum := stringList(spec["enum"]); len(enum) > 0 {
			s, _ := v.(string)
			if !contains(enum, s) {
				return fmt.Sprintf("%s is %q, not one of %s", name, s, strings.Join(enum, ", "))
			}
		}
	}
	return ""
}

func hasType(v any, want string) bool {
	switch want {
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "number":
		_, ok := v.(float64)
		return ok
	case "integer":
		f, ok := v.(float64)
		return ok && f == math.Trunc(f)
	case "array":
		_, ok := v.([]any)
		return ok
	case "object":
		_, ok := v.(map[string]any)
		return ok
	}
	return true
}

func stringList(v any) []string {
	switch l := v.(type) {
	case []string:
		return l
	case []any:
		var out []string
		for _, e := range l {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func contains(list []string, s string) bool {
	for _, e := range list {
		if e == s {
			return true
		}
	}
	return false
}
