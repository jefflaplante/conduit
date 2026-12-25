package config

import (
	"strings"
	"testing"
)

func validPush() PushConfig {
	return PushConfig{Enabled: true, APNs: PushAPNsConfig{TeamID: "ABCDE12345", Topics: []string{"com.example.aegis.ios"},
		Sandbox: &PushAPNsKey{KeyID: "KEY1234567", KeyFile: "/etc/conduit/apns/AuthKey_KEY1234567.p8"}}}
}

func TestPushConfigValidate(t *testing.T) {
	v := validPush()
	if err := v.Validate(); err != nil {
		t.Fatalf("valid config refused: %v", err)
	}
	off := PushConfig{}
	if err := off.Validate(); err != nil {
		t.Fatalf("an empty section refused: %v", err)
	}
	neg := -1
	for name, tc := range map[string]struct {
		mut  func(*PushConfig)
		want string
	}{
		"team id":      {func(c *PushConfig) { c.APNs.TeamID = "${APNS_TEAM_ID}" }, "team_id"},
		"no topics":    {func(c *PushConfig) { c.APNs.Topics = nil }, "topics"},
		"voip topic":   {func(c *PushConfig) { c.APNs.Topics = []string{"com.example.aegis.voip"} }, "bundle id"},
		"no key":       {func(c *PushConfig) { c.APNs.Sandbox = nil }, "sandbox or production"},
		"key id":       {func(c *PushConfig) { c.APNs.Sandbox.KeyID = "short" }, "key_id"},
		"key file":     {func(c *PushConfig) { c.APNs.Sandbox.KeyFile = " " }, "key_file"},
		"escalate":     {func(c *PushConfig) { c.EscalateAfterSeconds = 2 }, "escalate_after_seconds"},
		"max devices":  {func(c *PushConfig) { c.MaxDevicesPerPrincipal = 64 }, "max_devices"},
		"reply after":  {func(c *PushConfig) { c.ReplyAfterSeconds = &neg }, "reply_after_seconds"},
		"unknown kind": {func(c *PushConfig) { c.Kinds = map[string]bool{"marketing": true} }, "unknown kind"},
	} {
		c := validPush()
		tc.mut(&c)
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// Ranges are checked with push off too.
	c := PushConfig{EscalateAfterSeconds: 1000}
	if c.Validate() == nil {
		t.Fatal("an out-of-range value accepted with push off")
	}
}

func TestPushDefaults(t *testing.T) {
	var c PushConfig
	if c.Escalate() != DefaultPushEscalateSeconds || c.MaxDevices() != DefaultPushMaxDevices || c.ReplyAfter() != DefaultPushReplyAfter {
		t.Fatalf("defaults = %d %d %d", c.Escalate(), c.MaxDevices(), c.ReplyAfter())
	}
	zero := 0
	c.ReplyAfterSeconds = &zero
	if c.ReplyAfter() != 0 {
		t.Fatal("reply_after_seconds 0 not kept")
	}
	if !validPush().HasTopic("com.example.aegis.ios") || validPush().HasTopic("com.example.other") {
		t.Fatal("HasTopic")
	}
}

func TestPushKeyIsRefusedByUpdateConfig(t *testing.T) {
	if !IsPushKey([]string{"push", "apns", "topics"}) || IsPushKey([]string{"pushover"}) {
		t.Fatal("IsPushKey")
	}
	a, b := &Config{}, &Config{}
	b.Push.Enabled = true
	if !PushChanged(a, b) || PushChanged(a, &Config{}) {
		t.Fatal("PushChanged")
	}
}
