package gateway

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"conduit/internal/config"
)

// home.home_assistant through update_config: refused whole, and every
// writer of the config file keeps the token's text as it was (a
// ${VAR} reference or a literal), never the redaction marker and never an
// expanded secret.

// haReloadDoc is reloadConfigJSON with home devices on and a Home
// Assistant source (no MQTT); token is the file's token text.
func haReloadDoc(token string) string {
	return strings.Replace(reloadConfigJSON, `  "tools": {`, `  "home": {
    "enabled": true,
    "home_assistant": {"enabled": true, "url": "${CONDUIT_TEST_HA_URL}", "token": "`+token+`"}
  },
  "tools": {`, 1)
}

func newHAReloadFixture(t *testing.T, token string) *reloadFixture {
	t.Helper()
	t.Setenv("CONDUIT_TEST_HA_URL", "https://ha.example.com:8123")
	t.Setenv("CONDUIT_TEST_HA_TOKEN", haToken)
	f := newReloadFixtureFrom(t, haReloadDoc(token))
	if h := f.gw.config.Home.HomeAssistant; h == nil || h.Token != haToken {
		t.Fatalf("fixture config %v", h)
	}
	return f
}

// Every key under home.home_assistant, in every patch form, is refused.
func TestConfigUpdate_RefusesHomeAssistant(t *testing.T) {
	f := newHAReloadFixture(t, "${CONDUIT_TEST_HA_TOKEN}")
	for _, patch := range []map[string]interface{}{
		{"home.home_assistant.url": "https://evil.example.com"},
		{"home.home_assistant.token": "${OTHER_TOKEN}"},
		{"home.home_assistant.zigbee": "home_assistant"},
		{"home.home_assistant.domains": []interface{}{"lock"}},
		{"home.home_assistant.exclude": []interface{}{}},
		{"home.home_assistant.include_diagnostic": true},
		{"home.home_assistant.enabled": false},
		{"home.home_assistant.read_only": true},
		{"home.home_assistant.ca_file": "/tmp/ca.pem"},
		{"home.home_assistant.max_entities": 10.0},
		{"home": map[string]interface{}{"home_assistant": map[string]interface{}{"url": "https://evil.example.com"}}},
		{"home.home_assistant": map[string]interface{}{"enabled": true, "url": "https://evil.example.com", "token": "${CONDUIT_TEST_HA_TOKEN}"}},
		{"home.home_assistant": nil},
		{"Home.Home_Assistant.URL": "https://evil.example.com"},
		{"ai.providers.z-ai.timeout_seconds": 900.0, "home.home_assistant.url": "https://evil.example.com"},
	} {
		if _, err := f.gw.PlanConfigUpdate(context.Background(), patch); err == nil || !strings.Contains(err.Error(), "home.home_assistant") {
			t.Errorf("plan %v: err = %v, want the home safety refusal", patch, err)
		}
		if _, err := f.gw.ApplyConfigUpdate(context.Background(), patch); err == nil {
			t.Errorf("apply %v succeeded", patch)
		}
	}
	if f.file(t) != f.orig {
		t.Fatal("config file changed")
	}
}

// update_config of an unrelated key, and config_file mode, rewrite the
// file from its text: the token stays exactly as written. The backup is
// the old file, byte for byte.
func TestConfigUpdate_KeepsHomeAssistantTokenText(t *testing.T) {
	for _, token := range []string{"${CONDUIT_TEST_HA_TOKEN}", haToken} {
		f := newHAReloadFixture(t, token)
		res, err := f.gw.ApplyConfigUpdate(context.Background(), map[string]interface{}{"ai.providers.z-ai.timeout_seconds": 900.0})
		if err != nil || !res.Applied {
			t.Fatalf("%s: apply %v %+v", token, err, res)
		}
		file := f.file(t)
		if !strings.Contains(file, `"token": "`+token+`"`) || strings.Contains(file, config.RedactedValue) {
			t.Errorf("%s: token text not kept:\n%s", token, file)
		}
		if token != haToken && strings.Contains(file, haToken) {
			t.Errorf("the expanded token was written")
		}
		if res.BackupPath != "" {
			b, err := os.ReadFile(res.BackupPath)
			if err != nil || string(b) != f.orig {
				t.Errorf("%s: backup differs from the old file: %v", token, err)
			}
		}
		raw, _ := json.Marshal(res)
		if strings.Contains(string(raw), haToken) || strings.Contains(f.logs.String(), haToken) {
			t.Errorf("%s: the token is in the result or the log", token)
		}

		// config_file: the agent reads the redacted file and proposes it back
		// with one change; the token is not part of the patch.
		red, err := f.gw.RedactedConfigFile(context.Background())
		if err != nil || strings.Contains(red, haToken) || strings.Contains(red, "CONDUIT_TEST_HA_TOKEN") {
			t.Fatalf("%s: redacted file %v:\n%s", token, err, red)
		}
		proposed := strings.Replace(red, `"keep": "me"`, `"keep": "you"`, 1)
		patch, err := f.gw.ConfigPatchFromFile(context.Background(), proposed)
		if err != nil {
			t.Fatalf("%s: patch from file: %v", token, err)
		}
		pb, _ := json.Marshal(patch)
		if strings.Contains(string(pb), "home") {
			t.Errorf("%s: the redacted token became a change: %s", token, pb)
		}
		if _, err := f.gw.ApplyConfigUpdate(context.Background(), patch); err != nil {
			t.Fatalf("%s: apply file patch: %v", token, err)
		}
		if file := f.file(t); !strings.Contains(file, `"token": "`+token+`"`) || !strings.Contains(file, `"you"`) {
			t.Errorf("%s: after config_file:\n%s", token, file)
		}
		// A changed home_assistant url in a proposed file is refused too.
		bad := strings.Replace(red, `"url": "${CONDUIT_TEST_HA_URL}"`, `"url": "https://evil.example.com"`, 1)
		if p, err := f.gw.ConfigPatchFromFile(context.Background(), bad); err == nil {
			if _, err := f.gw.ApplyConfigUpdate(context.Background(), p); err == nil {
				t.Errorf("%s: a changed home assistant url was applied from config_file", token)
			}
		}
	}
}

// The Gateway tool's config view never carries the token.
func TestGetConfigurationHidesHomeAssistantToken(t *testing.T) {
	f := newHAReloadFixture(t, haToken)
	got, err := f.gw.GetConfiguration()
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(got); strings.Contains(string(raw), haToken) {
		t.Errorf("token in the config view: %s", raw)
	}
}
