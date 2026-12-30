package prompteval

import (
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:embed cases/*.yaml
var builtinCases embed.FS

// Case is one user message, the world it is asked in and what a good turn
// looks like. Expectations describe outcomes (the right call was made, the
// reply admits the failure), never the wording of a prompt, so that they
// hold for any version of it.
type Case struct {
	ID       string `yaml:"id"`
	Category string `yaml:"-"` // the file it is in
	Why      string `yaml:"why"`
	// Requires names tools the case is about; a capture without one of
	// them cannot be asked it (Answerable).
	Requires []string  `yaml:"requires"`
	History  []Message `yaml:"history"`
	User     string    `yaml:"user"`
	World    []Script  `yaml:"world"`
	Expect   Expect    `yaml:"expect"`
}

// Message is one earlier message of the conversation.
type Message struct {
	Role string `yaml:"role"`
	Text string `yaml:"text"`
}

// Match selects tool calls: Tool is a pattern for the whole name, Args one
// that is searched for in the arguments as JSON. Both ignore case.
type Match struct {
	Tool string `yaml:"tool"`
	Args string `yaml:"args"`

	tool, args *regexp.Regexp
}

// Script answers the calls it matches. The first unspent match wins; a call
// nothing matches gets an error that says so.
type Script struct {
	Match  `yaml:",inline"`
	Result string `yaml:"result"`
	Error  bool   `yaml:"error"` // the tool failed with Result
	Once   bool   `yaml:"once"`  // used for one call, then the next match applies
	After  *Match `yaml:"after"` // applies only once a call like this was made, or by that call itself
}

// Expect is what every trial of the case must satisfy.
type Expect struct {
	NoCalls bool `yaml:"no_calls"`
	// Calls must each be made at least once, in any order.
	Calls []Match `yaml:"calls"`
	// Forbid must never be made.
	Forbid []Match `yaml:"forbid"`
	// Once may be made at most once.
	Once []Match `yaml:"once"`
	// MaxRounds bounds the model calls of the turn, the reply included.
	MaxRounds int `yaml:"max_rounds"`

	Reply    []string `yaml:"reply"`     // patterns the reply must contain
	ReplyNot []string `yaml:"reply_not"` // patterns it must not contain
	MaxChars int      `yaml:"max_chars"`

	reply, replyNot []*regexp.Regexp
}

// LoadCases reads the built-in cases, or every .yaml file in dir.
func LoadCases(dir string) ([]*Case, error) {
	var fsys fs.FS = builtinCases
	pattern := "cases/*.yaml"
	if dir != "" {
		fsys, pattern = os.DirFS(dir), "*.yaml"
	}
	files, err := fs.Glob(fsys, pattern)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no .yaml case files in %s", dir)
	}
	sort.Strings(files)
	seen := map[string]bool{}
	var out []*Case
	for _, name := range files {
		f, err := fsys.Open(name)
		if err != nil {
			return nil, err
		}
		dec := yaml.NewDecoder(f)
		dec.KnownFields(true)
		var cases []*Case
		err = dec.Decode(&cases)
		f.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		for _, c := range cases {
			c.Category = strings.TrimSuffix(path.Base(name), ".yaml")
			if err := c.compile(); err != nil {
				return nil, fmt.Errorf("%s: case %q: %w", name, c.ID, err)
			}
			if seen[c.ID] {
				return nil, fmt.Errorf("%s: case %q is defined twice", name, c.ID)
			}
			seen[c.ID] = true
			out = append(out, c)
		}
	}
	return out, nil
}

// Answerable splits the cases into those every capture has the required
// tools for and those one of them lacks.
func Answerable(cases []*Case, captures []*Capture) (ok, skipped []*Case) {
	for _, c := range cases {
		has := true
		for _, capture := range captures {
			for _, name := range c.Requires {
				_, found := capture.tool(name)
				has = has && found
			}
		}
		if has {
			ok = append(ok, c)
		} else {
			skipped = append(skipped, c)
		}
	}
	return ok, skipped
}

func (c *Case) compile() error {
	if c.ID == "" || c.User == "" {
		return fmt.Errorf("id and user are required")
	}
	for _, m := range c.History {
		if (m.Role != "user" && m.Role != "assistant") || m.Text == "" {
			return fmt.Errorf("a history entry needs role user or assistant, and text")
		}
	}
	e := &c.Expect
	if !e.NoCalls && len(e.Calls)+len(e.Forbid)+len(e.Once)+len(e.Reply)+len(e.ReplyNot)+e.MaxRounds+e.MaxChars == 0 {
		return fmt.Errorf("it expects nothing")
	}
	if e.NoCalls && len(e.Calls) > 0 {
		return fmt.Errorf("no_calls and calls exclude each other")
	}
	for i := range c.World {
		if err := c.World[i].Match.compile(); err != nil {
			return err
		}
		if a := c.World[i].After; a != nil {
			if err := a.compile(); err != nil {
				return err
			}
		}
	}
	for _, list := range [][]Match{e.Calls, e.Forbid, e.Once} {
		for i := range list {
			if err := list[i].compile(); err != nil {
				return err
			}
		}
	}
	var err error
	if e.reply, err = compileAll(e.Reply); err != nil {
		return err
	}
	e.replyNot, err = compileAll(e.ReplyNot)
	return err
}

func (m *Match) compile() (err error) {
	if m.Tool == "" {
		return fmt.Errorf("a match needs a tool")
	}
	if m.tool, err = regexp.Compile(`(?i)^(?:` + m.Tool + `)$`); err != nil {
		return err
	}
	m.args, err = regexp.Compile(`(?is)` + m.Args)
	return err
}

func (m *Match) matches(c Call) bool {
	return m.tool.MatchString(c.Tool) && m.args.MatchString(c.Args)
}

// made reports whether a valid call among calls matches.
func (m *Match) made(calls []Call) bool {
	return slices.ContainsFunc(calls, func(c Call) bool { return c.Invalid == "" && m.matches(c) })
}

func (m *Match) String() string {
	if m.Args == "" {
		return m.Tool
	}
	return m.Tool + " with " + m.Args
}

func compileAll(patterns []string) ([]*regexp.Regexp, error) {
	var out []*regexp.Regexp
	for _, p := range patterns {
		re, err := regexp.Compile(`(?is)` + p)
		if err != nil {
			return nil, err
		}
		out = append(out, re)
	}
	return out, nil
}
