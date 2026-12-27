package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/push"
	"conduit/internal/push/apns"
)

func TestPushDevicesNeverPrintsTheToken(t *testing.T) {
	tok := strings.Repeat("cd", 32)
	devs := []push.Device{{ID: "pd_1", Principal: "owner", Platform: "ios", Environment: apns.Sandbox, Topic: "com.example.aegis.ios",
		Token: tok, DeviceName: "Phone", AppVersion: "1.0", UpdatedAt: time.Unix(0, 0)}}
	for _, asJSON := range []bool{false, true} {
		var out bytes.Buffer
		if err := writePushDevices(&out, devs, asJSON); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), tok) || !strings.Contains(out.String(), "pd_1") {
			t.Fatalf("json=%v output = %s", asJSON, out.String())
		}
	}
}

func TestPushStatusReportsAKeyThatDoesNotLoad(t *testing.T) {
	cfg := &config.Config{Push: config.PushConfig{Enabled: true, APNs: config.PushAPNsConfig{TeamID: "ABCDE12345",
		Topics: []string{"com.example.aegis.ios"}, Sandbox: &config.PushAPNsKey{KeyID: "KEY1234567", KeyFile: t.TempDir() + "/missing.p8"}}}}
	var out bytes.Buffer
	if err := writePushStatus(&out, cfg, 2, 3, false); err != nil {
		t.Fatal(err)
	}
	s := out.String()
	if !strings.Contains(s, "sandbox key KEY1234567: does not load") || !strings.Contains(s, "Devices: 2") || !strings.Contains(s, "(focus timer): 3") {
		t.Fatalf("status = %s", s)
	}
	if _, err := cliPushDispatcher(cfg, nil); err == nil {
		t.Fatal("a test push was set up with no key that loads")
	}
}
