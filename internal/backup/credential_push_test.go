package backup

import (
	"testing"

	"conduit/internal/config"
)

// APNs key files are secrets wherever they lie.
func TestCredentialPathsIncludeAPNsKeys(t *testing.T) {
	cfg := &config.Config{}
	cfg.Push.APNs.Sandbox = &config.PushAPNsKey{KeyID: "KEY1234567", KeyFile: "apns/AuthKey_KEY1234567.p8"}
	cfg.Push.APNs.Production = &config.PushAPNsKey{KeyID: "KEY7654321", KeyFile: "/etc/conduit/apns/AuthKey_KEY7654321.p8"}
	got := map[string]bool{}
	for _, p := range credentialPaths(cfg, func(p string) string { return p }) {
		got[p] = true
	}
	if !got["apns/AuthKey_KEY1234567.p8"] || !got["/etc/conduit/apns/AuthKey_KEY7654321.p8"] {
		t.Fatalf("credential paths = %v", got)
	}
}
