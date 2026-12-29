package plugins

import (
	"strings"
	"testing"

	"conduit/internal/config"
)

func TestManifestSignIn(t *testing.T) {
	doc := func(tool, extra string) string {
		return `{"protocol":1,"name":"acme","description":"Acme.",` + extra + `
 "tools":[{"name":"look","description":"Look.","input_schema":{"type":"object"},"effect":"read"},
  {"name":"sign_in","description":"Sign in.","input_schema":{"type":"object"},` + tool + `}],
 "views":[{"name":"all","description":"For all."},{"name":"mine","description":"Mine.","personal":true}]}`
	}
	const signIn = `"sign_in":"sign_in",`
	good := `"effect":"write","origins":["cli"]`
	for name, c := range map[string]struct{ tool, extra, want string }{
		"good":      {good, signIn, ""},
		"for all":   {`"effect":"write"`, signIn, "one origin"},
		"for a tap": {`"effect":"write","origins":["cli","tap"]`, signIn, "one origin"},
		"a read":    {`"effect":"read","origins":["cli"]`, signIn, "write tool"},
		"not there": {good, `"sign_in":"login",`, "unknown tool"},
	} {
		_, err := ParseManifest("acme", []byte(doc(c.tool, c.extra)))
		if (err == nil) != (c.want == "") || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v", name, err)
		}
	}

	m, err := ParseManifest("acme", []byte(doc(good, signIn)))
	if err != nil {
		t.Fatal(err)
	}
	p := &Plugin{Entry: config.PluginEntry{Name: "acme"}, Manifest: m}
	if n := len(p.Tools()); n != 1 || p.SignInTool() != "sign_in" {
		t.Errorf("%d tools for the agent, sign-in %q", n, p.SignInTool())
	}
	if !p.Shareable("all") || p.Shareable("mine") || p.Shareable("none") || (&Plugin{}).Shareable("all") {
		t.Error("only a known view that is not personal may be shared")
	}
	p.Entry.Tools = []string{"look"}
	if p.SignInTool() != "" {
		t.Error("the entry leaves the sign-in out")
	}
}
