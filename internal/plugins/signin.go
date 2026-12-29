package plugins

import "fmt"

// Signing in to an outside service (docs/plugins.md "Signing in from a
// chat"). The tool a manifest names in `sign_in` is run by the gateway for
// a member's `/plugins signin` and by nothing else: it is never registered
// as a tool of the agent's, so the model neither calls it nor learns of it.

func (m *Manifest) checkSignIn() error {
	if m.SignIn == "" {
		return nil
	}
	for _, t := range m.Tools {
		if t.Name != m.SignIn {
			continue
		}
		if t.Effect != "write" || len(t.Origins) != 1 || t.Origins[0] != OriginCLI || t.Share {
			return fmt.Errorf("sign_in: %s must be a write tool with the one origin %q", t.Name, OriginCLI)
		}
		return nil
	}
	return fmt.Errorf("sign_in names unknown tool %q", m.SignIn)
}

// SignInTool is the plugin's sign-in tool, "" without one or when the
// entry's tools leave it out.
func (p *Plugin) SignInTool() string {
	if p.Manifest == nil || p.Manifest.SignIn == "" {
		return ""
	}
	if _, ok := p.EnabledTool(p.Manifest.SignIn); !ok {
		return ""
	}
	return p.Manifest.SignIn
}

func (p *Plugin) isSignIn(tool string) bool {
	return p.Manifest != nil && p.Manifest.SignIn != "" && p.Manifest.SignIn == tool
}

// Shareable reports whether household_views may share view: the manifest
// is known and does not call the view personal.
func (p *Plugin) Shareable(view string) bool {
	if p.Manifest == nil {
		return false
	}
	for _, v := range p.Manifest.Views {
		if v.Name == view {
			return !v.Personal
		}
	}
	return false
}
