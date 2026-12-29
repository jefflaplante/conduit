package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// `conduit config lint`: everything that can be said about a config file
// from its text and this binary alone. It reads the file's bytes, runs the
// same Parse the server runs, and changes nothing. Findings name keys and
// lines, never values: a config holds credentials.

// Lint severities. An error stops the gateway from loading the file or
// makes a setting silently differ from what the file says; a warning is a
// setting that has no effect or will stop working; info is tidiness.
const (
	LintError   = "error"
	LintWarning = "warning"
	LintInfo    = "info"
)

// Lint finding codes.
const (
	LintSyntax       = "syntax"        // not JSON
	LintDuplicateKey = "duplicate_key" // the last one wins silently
	LintType         = "type"          // wrong JSON type for the key
	LintInvalid      = "invalid"       // Parse/Validate refuses the file
	LintUnknownKey   = "unknown_key"   // ignored at load: typo or removed
	LintDeprecated   = "deprecated"    // still accepted, no longer honoured
	LintRouting      = "routing"       // AI routing that the router refuses
	LintEnvUnset     = "env_unset"     // ${VAR} expands to nothing here
	LintEnvLiteral   = "env_literal"   // ${VAR} in a key that is not expanded
	LintInactive     = "inactive"      // settings under enabled:false
	LintPrivacy      = "privacy"       // shows a person's records to others
	LintFormat       = "format"        // not in `config fmt` layout
)

// LintFinding is one thing `conduit config lint` has to say.
type LintFinding struct {
	Severity string `json:"severity"`
	Code     string `json:"code"`
	Path     string `json:"path,omitempty"` // dotted key path
	Line     int    `json:"line,omitempty"`
	Message  string `json:"message"`
	Fix      string `json:"fix,omitempty"`
}

// LintReport is the result of Lint, findings sorted by severity, then line.
type LintReport struct {
	Findings []LintFinding `json:"findings"`
	Errors   int           `json:"errors"`
	Warnings int           `json:"warnings"`
	Infos    int           `json:"infos"`
	// NotChecked names checks that could not run and why (e.g. everything
	// after a syntax error).
	NotChecked []string `json:"not_checked,omitempty"`
}

// Add appends a finding (the CLI adds what only it can see: file mode,
// approval state) and keeps the counts and the order.
func (r *LintReport) Add(f LintFinding) {
	r.Findings = append(r.Findings, f)
	r.finish()
}

func (r *LintReport) finish() {
	rank := map[string]int{LintError: 0, LintWarning: 1, LintInfo: 2}
	sort.SliceStable(r.Findings, func(i, j int) bool {
		a, b := r.Findings[i], r.Findings[j]
		if rank[a.Severity] != rank[b.Severity] {
			return rank[a.Severity] < rank[b.Severity]
		}
		return a.Line < b.Line
	})
	r.Errors, r.Warnings, r.Infos = 0, 0, 0
	for _, f := range r.Findings {
		switch f.Severity {
		case LintError:
			r.Errors++
		case LintWarning:
			r.Warnings++
		default:
			r.Infos++
		}
	}
}

// lintMu serialises Lint: it borrows the package's deprecation sink.
var lintMu sync.Mutex

// Lint checks the raw text of a config file. Like Parse, it loads the
// config's secrets_file into the process environment (that is how ${VAR}
// references are judged) and may print Validate's own warnings.
func Lint(raw []byte) *LintReport {
	rep := &LintReport{Findings: []LintFinding{}}
	defer rep.finish()
	add := func(f LintFinding) { rep.Findings = append(rep.Findings, f) }

	if err := checkSyntax(raw); err != nil {
		f := LintFinding{Severity: LintError, Code: LintSyntax, Message: "not valid JSON: " + err.Error()}
		var se *SyntaxError
		if errors.As(err, &se) {
			f.Line, f.Message = se.Line, fmt.Sprintf("not valid JSON (column %d): %s", se.Column, se.Msg)
		}
		add(f)
		rep.NotChecked = append(rep.NotChecked, "everything else: the file is not valid JSON")
		return rep
	}
	root, err := parseLintTree(raw)
	if err != nil {
		add(LintFinding{Severity: LintError, Code: LintSyntax, Message: err.Error()})
		return rep
	}
	if root.kind != lintObject {
		add(LintFinding{Severity: LintError, Code: LintType, Line: root.line, Message: "the config must be a JSON object, found " + root.kind.String()})
		return rep
	}
	lintDuplicates(root, "", add)

	// Parse exactly as the server does, collecting deprecations instead
	// of logging them.
	lintMu.Lock()
	type dep struct{ key, msg string }
	var deps []dep
	sink := func(key, msg string) { deps = append(deps, dep{key, msg}) }
	deprecationSink.Store(&sink)
	cfg, perr := Parse(raw)
	deprecationSink.Store(nil)
	lintMu.Unlock()

	// Did the file at least decode? Parse does not say which step failed.
	var probe Config
	decodeErr := json.Unmarshal(raw, &probe)

	w := &lintWalker{add: add, lines: map[string]int{}, envKnown: decodeErr == nil, typeErrs: decodeErr != nil}
	w.walk(root, configType, "", "", false)
	if len(w.inactive) > 0 {
		sort.Strings(w.inactive)
		add(LintFinding{Severity: LintInfo, Code: LintInactive, Path: strings.Join(w.inactive, ", "),
			Message: "disabled sections that still carry settings (enabled is false, so none of them apply)",
			Fix:     "remove a section you no longer use; keep one you switch on and off"})
	}
	if !w.envKnown {
		rep.NotChecked = append(rep.NotChecked, "unset ${VAR} references: the file does not decode, so its secrets_file was not loaded")
	}

	switch {
	case decodeErr != nil && w.typeFound == 0:
		f := LintFinding{Severity: LintError, Code: LintType, Message: decodeErr.Error()}
		var te *json.UnmarshalTypeError
		if errors.As(decodeErr, &te) {
			f.Path = te.Field
			f.Line = 1 + bytes.Count(raw[:min(int(te.Offset), len(raw))], []byte("\n"))
			f.Message = fmt.Sprintf("expected %s, found %s", te.Type.String(), te.Value)
		}
		add(f)
	case decodeErr == nil && perr != nil:
		for _, msg := range splitValidation(perr) {
			add(LintFinding{Severity: LintError, Code: LintInvalid, Message: msg,
				Fix: "the gateway refuses to start with this config"})
		}
	}
	if decodeErr != nil {
		rep.NotChecked = append(rep.NotChecked, "validation, deprecated keys and AI routing: the file does not decode")
	}

	for _, d := range deps {
		path, _, _ := strings.Cut(d.key, ".type=")
		add(LintFinding{Severity: LintWarning, Code: LintDeprecated, Path: path, Line: w.lines[path], Message: d.msg})
	}
	if cfg != nil {
		for i, p := range cfg.AI.Providers {
			if p.localWithoutLimit() {
				path := fmt.Sprintf("ai.providers[%d]", i)
				add(LintFinding{Severity: LintWarning, Code: LintRouting, Path: path, Line: w.lines[path],
					Message: fmt.Sprintf("provider %q is a server on your own network with no max_concurrent: every chat, sub-agent and job calls it at once", p.Name),
					Fix:     "set max_concurrent to what it serves well at the same time (docs/household-setup.md); people then take turns and jobs give way"})
			}
		}
		for i, e := range cfg.Plugins.Entries {
			if e.Name != "agenda" {
				continue
			}
			for _, v := range e.HouseholdViews {
				if v != "family" {
					path := fmt.Sprintf("plugins.entries[%d].household_views", i)
					add(LintFinding{Severity: LintWarning, Code: LintPrivacy, Path: path, Line: w.lines[path],
						Message: fmt.Sprintf("agenda's view %q shows your own calendars: the gateway does not share it", v),
						Fix:     `list only "family", which shows the shared family calendar and nothing else`})
				}
			}
		}
		for _, msg := range cfg.AI.RoutingWarnings() {
			add(LintFinding{Severity: LintWarning, Code: LintRouting, Path: "ai", Line: w.lines["ai"], Message: msg})
		}
	}

	if formatted, err := FormatDocument(raw); err == nil && !bytes.Equal(formatted, raw) {
		add(LintFinding{Severity: LintInfo, Code: LintFormat, Message: "not in the canonical layout",
			Fix: "conduit config fmt --write (then `conduit config accept`)"})
	}
	return rep
}

// splitValidation turns Parse's error into one message per problem.
func splitValidation(err error) []string {
	msg := strings.TrimPrefix(err.Error(), "configuration validation failed: ")
	head, rest, many := strings.Cut(msg, "\n")
	if !many || !strings.HasPrefix(head, "configuration has ") {
		return []string{msg}
	}
	var out []string
	for _, l := range strings.Split(rest, "\n") {
		if l = strings.TrimPrefix(strings.TrimSpace(l), "- "); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// lintDuplicates reports keys that appear twice in one object: encoding/json
// keeps the last and says nothing.
func lintDuplicates(n *lintNode, path string, add func(LintFinding)) {
	switch n.kind {
	case lintObject:
		first := map[string]int{}
		for _, k := range n.keys {
			p := lintJoin(path, k.name)
			if l, dup := first[k.name]; dup {
				add(LintFinding{Severity: LintError, Code: LintDuplicateKey, Path: p, Line: k.line,
					Message: fmt.Sprintf("key appears twice in the same object (first on line %d); the last one wins and the other is ignored", l),
					Fix:     "merge the two into one"})
			} else {
				first[k.name] = k.line
			}
			lintDuplicates(k.val, p, add)
		}
	case lintArray:
		for i, it := range n.items {
			lintDuplicates(it, fmt.Sprintf("%s[%d]", path, i), add)
		}
	}
}

func lintJoin(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}
