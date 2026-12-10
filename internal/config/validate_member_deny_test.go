package config

import "testing"

// tools.web.member_deny entries are checked at load: a typo is an error,
// never silently ignored (multi-user phase 1 review).
func TestValidateSemantic_WebMemberDeny(t *testing.T) {
	cfg := minimalValidConfig()
	cfg.Tools.Web.MemberDeny = []string{"203.0.113.7", "198.51.100.0/24", "home.example.com", ".example.net", "2001:db8::/48", " "}
	if err := cfg.ValidateSemantic(); err != nil {
		t.Fatalf("valid entries refused: %v", err)
	}
	for _, bad := range []string{"203.0.113.300", "10.0.0.0/33", "http://x.example.com", "host name", "a_b.example"} {
		cfg := minimalValidConfig()
		cfg.Tools.Web.MemberDeny = []string{"192.0.2.1", bad}
		assertSemanticError(t, cfg, "tools.web.member_deny")
	}
}
