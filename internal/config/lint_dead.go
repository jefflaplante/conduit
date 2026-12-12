package config

import "regexp"

// LintDeadKey: a key Config still decodes but no code reads, so setting it
// changes nothing. Unlike a deprecated key there is no load-time warning.
const LintDeadKey = "dead_key"

// deadKeys lists them by path ("[]" for any list element). A parent listed
// here covers its children. TestDeadKeysAreUnread fails when one of these
// is read again, and logs Config fields that look unread but are not
// listed; deprecated keys (deprecated.go) are reported by their own
// warning and are not repeated here.
var deadKeys = map[string]string{
	"ai.providers[].auth.client_secret":       "",
	"workspace.files.memory.max_file_size_kb": "",
	"workspace.security.enforce_access_rules": "no access rules are enforced from this key",
	"workspace.security.memory_main_only":     "memory files are not restricted by this key",
	"workspace.security.default_policy":       "no file policy is applied from this key",
	"workspace.caching":                       "",
	"debug.log_message_content":               "",
	"agent_heartbeat.heartbeat_task_path":     "the heartbeat reads HEARTBEAT.md in the workspace whatever this says",
	"mqtt.tls.ca_cert":                        "the broker certificate is checked against the system roots only",
	"mqtt.tls.client_cert":                    "the MQTT client presents no certificate",
	"mqtt.tls.client_key":                     "the MQTT client presents no certificate",
	"mqtt.events.rules[].action.counter":      "",
	"surface.list.tap_chains":                 "the owner approves a chain a tap may run with `conduit chain approve`",
}

// deadKeysStillNamed are dead keys some code still mentions without acting
// on them (backup archives the files they name), so the source scan in
// TestDeadKeysAreUnread cannot vouch for them.
var deadKeysStillNamed = map[string]bool{
	"mqtt.tls.client_cert": true,
	"mqtt.tls.client_key":  true,
	// TapChainAllowed and TapChainsChanged remain for update_config's refusal.
	"surface.list.tap_chains": true,
}

var lintIndex = regexp.MustCompile(`\[\d+\]`)

func (w *lintWalker) dead(k lintKey, path string) {
	note, ok := deadKeys[lintIndex.ReplaceAllString(path, "[]")]
	if !ok {
		return
	}
	msg := "nothing in this version reads this key: setting it has no effect"
	if note != "" {
		msg += " (" + note + ")"
	}
	w.add(LintFinding{Severity: LintWarning, Code: LintDeadKey, Path: path, Line: k.line, Message: msg, Fix: "remove it"})
}
