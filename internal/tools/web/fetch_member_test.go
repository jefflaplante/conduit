package web

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"conduit/internal/config"
	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

// A member's fetch blocks loopback and private ranges even where the
// owner's tools.web allowlist opens them (multi-user design 5.3).
func TestWebFetch_MemberIgnoresOwnerAllowlist(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, "lan secret")
	}))
	defer srv.Close()

	tool := newLoopbackFetchTool() // the owner allowlists loopback
	owner, err := tool.Execute(principal.With(context.Background(), principal.Owner), map[string]interface{}{"url": srv.URL})
	if err != nil || !owner.Success {
		t.Fatalf("owner fetch: %v %+v", err, owner)
	}

	ana, _ := principal.Member("m_ana")
	res, err := tool.Execute(principal.With(context.Background(), ana), map[string]interface{}{"url": srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if res.Success || res.Content != "" {
		t.Fatalf("member reached a loopback host: %+v", res)
	}
}

func TestMemberSSRFPolicyBlocksPrivate(t *testing.T) {
	cfg := &config.Config{Tools: config.ToolsConfig{Web: config.WebToolsConfig{
		AllowedHosts: []string{"127.0.0.1:*"}, MemberDeny: []string{"198.51.100.0/24", "router.example"},
	}}}
	p := MemberSSRFPolicy(&types.ToolServices{ConfigMgr: cfg})
	if !p.BlockPrivate || len(p.AllowedHosts) != 0 || p.LocalPrefixes == nil ||
		len(p.DenyPrefixes) != 1 || len(p.DenyHosts) != 1 {
		t.Fatalf("policy %+v", p)
	}
}
