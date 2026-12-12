package configui

import "strings"

// enumOverlay lists the choices of string keys whose struct field carries
// no validate:"enum=" tag. A "*" segment matches any one segment (an array
// element). Values come from each key's validation; a value missing here
// only means the field is edited as free text.
var enumOverlay = map[string][]string{
	"restart_resume":                       {"notice", "auto", "off"},
	"logging.level":                        {"debug", "info", "warn", "error"},
	"logging.format":                       {"text", "json"},
	"ai.providers.*.type":                  {"anthropic", "openai", "ollama", "claude-code"},
	"ai.providers.*.auth.type":             {"oauth", "api_key"},
	"ai.providers.*.thinking.type":         {"enabled", "disabled"},
	"tool_policy.mode":                     {"shadow", "off"},
	"tool_policy.default":                  {"allow", "ask", "deny"},
	"tools.sandbox.denylist_mode":          {"legacy", "command_position"},
	"tls.mode":                             {"self_signed", "files", "acme"},
	"threads.deletion":                     {"off", "verbatim", "on"},
	"voice.speech.format":                  {"mp3", "wav", "opus", "aac", "flac", "pcm"},
	"maintenance.scheduler.tasks.*.policy": {"on", "report", "off"},
	"home.zigbee":                          {"zigbee2mqtt", "home_assistant"},
	"home.home_assistant.zigbee":           {"zigbee2mqtt", "home_assistant"},
	"workspace.security.default_policy":    {"allow", "deny"},
}

func overlayEnum(path []string) []string {
	if v, ok := enumOverlay[strings.Join(path, ".")]; ok {
		return v
	}
	for pat, v := range enumOverlay {
		if matchPattern(strings.Split(pat, "."), path) {
			return v
		}
	}
	return nil
}

func matchPattern(pat, path []string) bool {
	if len(pat) != len(path) {
		return false
	}
	for i := range pat {
		if pat[i] != "*" && pat[i] != path[i] {
			return false
		}
	}
	return true
}
