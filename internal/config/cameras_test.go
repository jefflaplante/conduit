package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCamerasConfigValidate(t *testing.T) {
	ok := CamerasConfig{Enabled: true, URL: "https://nvr.example.com", APIKey: "k"}
	cases := []struct {
		name string
		mod  func(*CamerasConfig)
		want string // "" = valid
	}{
		{"enabled with address and key", func(*CamerasConfig) {}, ""},
		{"off needs nothing", func(c *CamerasConfig) { *c = CamerasConfig{} }, ""},
		{"no url", func(c *CamerasConfig) { c.URL = "" }, "url is required"},
		{"bad scheme", func(c *CamerasConfig) { c.URL = "nvr.example.com" }, "must start with"},
		{"no key", func(c *CamerasConfig) { c.APIKey = " " }, "api_key is required"},
		{"bad quality", func(c *CamerasConfig) { c.Quality = "package" }, "quality"},
		{"too many streams", func(c *CamerasConfig) { c.MaxStreams = 9 }, "max_streams"},
		{"idle too long", func(c *CamerasConfig) { c.IdleTimeoutSeconds = 601 }, "idle_timeout_seconds"},
		{"cache too long", func(c *CamerasConfig) { c.SnapshotCacheSeconds = 61 }, "snapshot_cache_seconds"},
		{"both tls settings", func(c *CamerasConfig) { c.InsecureTLS = true; c.CAFile = "/x.pem" }, "not both"},
		{"bad quality while off", func(c *CamerasConfig) { *c = CamerasConfig{Quality: "best"} }, "quality"},
	}
	for _, tc := range cases {
		c := ok
		tc.mod(&c)
		err := c.Validate()
		if tc.want == "" && err != nil {
			t.Errorf("%s: unexpected error %v", tc.name, err)
		}
		if tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: err = %v, want one naming %q", tc.name, err, tc.want)
		}
	}
}

func TestCamerasConfigExpandsEnv(t *testing.T) {
	t.Setenv("TEST_NVR_URL", "https://nvr.example.com")
	t.Setenv("TEST_NVR_KEY", "secret-value")
	cfg, err := Parse([]byte(`{"ai":{},"port":19999,"tools":{"max_tool_chains":25,"enabled_tools":["Read"]},"cameras": {"enabled": true, "url": "${TEST_NVR_URL}", "api_key": "${TEST_NVR_KEY}"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Cameras.URL != "https://nvr.example.com" || cfg.Cameras.APIKey != "secret-value" {
		t.Fatalf("cameras = %+v, want the environment's values", cfg.Cameras)
	}
	if !IsSecretKey("api_key") {
		t.Fatal("cameras.api_key must be treated as a secret key")
	}
}

func TestCamerasPasswordIsAReference(t *testing.T) {
	t.Setenv("TEST_NVR_WORD", "synthetic-word")
	file := func(password string) []byte {
		return []byte(`{"ai":{},"port":19999,"tools":{"max_tool_chains":25,"enabled_tools":["Read"]},"cameras": {"username": "viewer", "password": "` + password + `"}}`)
	}
	cfg, err := Parse(file("${TEST_NVR_WORD}"))
	if err != nil || cfg.Cameras.Password != "synthetic-word" || cfg.Cameras.Username != "viewer" {
		t.Fatalf("err = %v", err)
	}
	if _, err := Parse(file("synthetic-word")); err == nil || !strings.Contains(err.Error(), "environment reference") || strings.Contains(err.Error(), "synthetic-word") {
		t.Fatalf("a written-out password: err = %v", err)
	}
	shown, err := Redacted(cfg.Cameras)
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(shown)
	if err != nil || strings.Contains(string(out), "synthetic-word") || !strings.Contains(string(out), RedactedValue) {
		t.Fatalf("redacted = %s, %v", out, err)
	}
	for value, ok := range map[string]bool{"synthetic-word": false, "${TEST_NVR_WORD}": true} {
		if err := CheckPatchSecrets(PatchOp{Path: []string{"cameras", "password"}, Value: value}); (err == nil) != ok {
			t.Errorf("update_config with %q: err = %v", value, err)
		}
	}
}
