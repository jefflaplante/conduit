package config

import (
	"fmt"
	"reflect"
	"regexp"
	"strings"
)

// PushConfig is the `push` section: Apple push notifications to Aegis on
// a person's devices (internal/push, docs/push.md). It decides where data
// about conversations goes and which Apple credential is used, so
// update_config refuses every key under it (IsPushKey, PushChanged) and
// the owner edits it in the config file.
type PushConfig struct {
	Enabled bool           `json:"enabled"`
	APNs    PushAPNsConfig `json:"apns,omitempty"`
	// EscalateAfterSeconds is how long an approval prompt waits while
	// the person has an app in front before their other devices are
	// pushed anyway (default 20, 5-300).
	EscalateAfterSeconds int `json:"escalate_after_seconds,omitempty"`
	// Kinds turns notification kinds off for everyone: approval,
	// question, reply, notify, relay, reminder (missing = on).
	Kinds map[string]bool `json:"kinds,omitempty"`
	// MaxDevicesPerPrincipal caps registrations (default 8, 1-32).
	MaxDevicesPerPrincipal int `json:"max_devices_per_principal,omitempty"`
	// ReplyAfterSeconds: a finished reply that is not a question is
	// pushed only when the turn ran at least this long or the connection
	// that started it has gone (default 30, 0 = always).
	ReplyAfterSeconds *int `json:"reply_after_seconds,omitempty"`
}

// PushAPNsConfig is push.apns: the team, the apps' bundle ids, and a
// token-based (.p8) key per environment. One key made for "Sandbox &
// Production" may be named in both.
type PushAPNsConfig struct {
	// TeamID is the Apple Developer Team ID, e.g. "${APNS_TEAM_ID}".
	TeamID string `json:"team_id,omitempty" cfg:"env"`
	// Topics are the bundle ids a device may register, e.g.
	// ["${AEGIS_IOS_BUNDLE_ID}"].
	Topics     []string     `json:"topics,omitempty" cfg:"env"`
	Sandbox    *PushAPNsKey `json:"sandbox,omitempty"`
	Production *PushAPNsKey `json:"production,omitempty"`
}

// PushAPNsKey is one environment's provider key.
type PushAPNsKey struct {
	KeyID   string `json:"key_id,omitempty" cfg:"env"`
	KeyFile string `json:"key_file,omitempty" cfg:"env,path"`
}

var (
	pushIDPattern     = regexp.MustCompile(`^[A-Z0-9]{10}$`)
	pushBundlePattern = regexp.MustCompile(`^[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$`)
	pushKinds         = []string{"approval", "question", "reply", "notify", "relay", "reminder"}
)

// Defaults.
const (
	DefaultPushEscalateSeconds = 20
	DefaultPushMaxDevices      = 8
	DefaultPushReplyAfter      = 30
)

// Escalate returns escalate_after_seconds with its default.
func (c PushConfig) Escalate() int {
	if c.EscalateAfterSeconds == 0 {
		return DefaultPushEscalateSeconds
	}
	return c.EscalateAfterSeconds
}

// MaxDevices returns max_devices_per_principal with its default.
func (c PushConfig) MaxDevices() int {
	if c.MaxDevicesPerPrincipal == 0 {
		return DefaultPushMaxDevices
	}
	return c.MaxDevicesPerPrincipal
}

// ReplyAfter returns reply_after_seconds with its default.
func (c PushConfig) ReplyAfter() int {
	if c.ReplyAfterSeconds == nil {
		return DefaultPushReplyAfter
	}
	return *c.ReplyAfterSeconds
}

// HasTopic reports whether topic is configured.
func (c PushConfig) HasTopic(topic string) bool {
	for _, t := range c.APNs.Topics {
		if t == topic {
			return true
		}
	}
	return false
}

// Validate checks the section. Ranges are checked always; the Apple
// values only when enabled (an unexpanded ${VAR} is refused there).
func (c *PushConfig) Validate() error {
	if c.EscalateAfterSeconds != 0 && (c.EscalateAfterSeconds < 5 || c.EscalateAfterSeconds > 300) {
		return fmt.Errorf("push: escalate_after_seconds must be between 5 and 300")
	}
	if c.MaxDevicesPerPrincipal != 0 && (c.MaxDevicesPerPrincipal < 1 || c.MaxDevicesPerPrincipal > 32) {
		return fmt.Errorf("push: max_devices_per_principal must be between 1 and 32")
	}
	if c.ReplyAfterSeconds != nil && (*c.ReplyAfterSeconds < 0 || *c.ReplyAfterSeconds > 3600) {
		return fmt.Errorf("push: reply_after_seconds must be between 0 and 3600")
	}
	for k := range c.Kinds {
		ok := false
		for _, known := range pushKinds {
			ok = ok || k == known
		}
		if !ok {
			return fmt.Errorf("push: kinds: unknown kind %q (known: %s)", k, strings.Join(pushKinds, ", "))
		}
	}
	if !c.Enabled {
		return nil
	}
	if !pushIDPattern.MatchString(c.APNs.TeamID) {
		return fmt.Errorf("push: apns.team_id must be the 10-character Team ID (e.g. \"${APNS_TEAM_ID}\")")
	}
	if len(c.APNs.Topics) == 0 {
		return fmt.Errorf("push: apns.topics must name at least one app bundle id")
	}
	for _, t := range c.APNs.Topics {
		if !pushBundlePattern.MatchString(t) || strings.HasSuffix(t, ".voip") || strings.HasSuffix(t, ".complication") {
			return fmt.Errorf("push: apns.topics: %q is not an app bundle id", t)
		}
	}
	if c.APNs.Sandbox == nil && c.APNs.Production == nil {
		return fmt.Errorf("push: apns needs a sandbox or production key")
	}
	for name, k := range map[string]*PushAPNsKey{"sandbox": c.APNs.Sandbox, "production": c.APNs.Production} {
		if k == nil {
			continue
		}
		if !pushIDPattern.MatchString(k.KeyID) {
			return fmt.Errorf("push: apns.%s.key_id must be the 10-character Key ID", name)
		}
		if strings.TrimSpace(k.KeyFile) == "" {
			return fmt.Errorf("push: apns.%s.key_file is required", name)
		}
	}
	return nil
}

// expandPushTopics expands ${VAR} in push.apns.topics (a string list, which
// the struct-tag expansion does not reach).
func (c *Config) expandPushTopics() {
	for i, t := range c.Push.APNs.Topics {
		c.Push.APNs.Topics[i] = expandEnvBraced(t)
	}
}

// IsPushKey reports whether a config key path is under push: the whole
// section is the owner's to edit by hand.
func IsPushKey(path []string) bool {
	return len(path) > 0 && strings.EqualFold(path[0], "push")
}

// PushChanged reports whether the push section differs between two
// parsed configs.
func PushChanged(old, next *Config) bool {
	if old == nil || next == nil {
		return old != next
	}
	return !reflect.DeepEqual(old.Push, next.Push)
}
