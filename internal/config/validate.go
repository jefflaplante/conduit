package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"conduit/internal/httpsafe"
)

// multiError accumulates multiple validation errors and renders them as a
// single user-facing message.
type multiError struct {
	errs []string
}

func (m *multiError) add(format string, args ...interface{}) {
	m.errs = append(m.errs, fmt.Sprintf(format, args...))
}

func (m *multiError) hasErrors() bool { return len(m.errs) > 0 }

func (m *multiError) toError() error {
	if !m.hasErrors() {
		return nil
	}
	if len(m.errs) == 1 {
		return fmt.Errorf("%s", m.errs[0])
	}
	return fmt.Errorf("configuration has %d errors:\n  - %s",
		len(m.errs), strings.Join(m.errs, "\n  - "))
}

// validatePort checks that the port is in the valid non-privileged range.
func validatePort(me *multiError, port int) {
	if port < 1024 || port > 65535 {
		me.add("port %d is out of range: must be between 1024 and 65535 (got %d; "+
			"use a value ≥ 1024 to avoid requiring root privileges)", port, port)
	}
}

// validateAICredentials checks that each Anthropic provider does not have both
// an API key AND OAuth token configured simultaneously (conflicting credentials).
//
// # Why we allow "neither set"
//
// The original spec (conduit-1jrv) called for "exactly one credential" to be
// present.  That was softened (conduit-l4w0) after examining the real template
// configs in configs/examples/:
//
//	config.example.json uses:  "api_key": "${ANTHROPIC_API_KEY}"
//
// config.Load expands ${NAME} references (expandEnvBraced) in every
// cfg:"env"-tagged field.  When the variable is absent, "${ANTHROPIC_API_KEY}" expands to
// "" — an empty string, not the literal placeholder text.  So by the time
// ValidateSemantic runs, a template config with an unset env var is
// indistinguishable from a config that has no api_key at all.
//
// Requiring exactly-one credential at parse time would therefore:
//   - Reject every templated startup where ANTHROPIC_API_KEY / ANTHROPIC_OAUTH_TOKEN
//     has not been exported yet (common in fresh installs and CI pipelines).
//   - Force users to pre-export credentials before the binary even starts,
//     conflicting with the secrets_file / environment-expansion workflow.
//
// The "neither set" case is intentionally deferred to the first AI call, where
// the Anthropic provider returns a clear "no credentials configured" error.
// This is the right place for that check: it has full context (which provider,
// which request) and fires only when credentials are actually needed.
//
// NOTE: isUnexpandedPlaceholder is kept for direct calls to ValidateSemantic()
// that bypass Load (e.g., unit tests constructing a Config in memory where the
// raw "${...}" string was never expanded).  In the Load path it is always dead.
func validateAICredentials(me *multiError, ai AIConfig) {
	for _, p := range ai.Providers {
		if p.Type != "anthropic" {
			continue
		}
		apiKeySet := p.APIKey != "" && !isUnexpandedPlaceholder(p.APIKey)
		oauthSet := p.Auth != nil &&
			p.Auth.OAuthToken != "" &&
			!isUnexpandedPlaceholder(p.Auth.OAuthToken)

		// Conflict: both real credentials configured at the same time.
		if apiKeySet && oauthSet {
			me.add("AI provider %q (type=anthropic): both api_key and auth.oauth_token are set; "+
				"use exactly one — remove api_key to use OAuth, or remove auth.oauth_token to use an API key",
				p.Name)
		}
		// Neither set: allowed — operator supplies credentials at runtime via
		// environment variables or a secrets file.  See the comment above for the
		// full rationale (conduit-l4w0).
	}
}

// validateProviderConcurrency rejects negative concurrency caps
// (conduit-38cz); 0 means unlimited.
func validateProviderConcurrency(me *multiError, ai AIConfig) {
	for _, p := range ai.Providers {
		if p.MaxConcurrent < 0 {
			me.add("AI provider %q: max_concurrent must be >= 0 (0 = unlimited), got %d", p.Name, p.MaxConcurrent)
		}
		if p.MaxPerPerson < 0 {
			me.add("AI provider %q: max_per_person must be >= 0 (0 = no cap), got %d", p.Name, p.MaxPerPerson)
		}
		for model, n := range p.ModelMaxConcurrent {
			if n < 0 {
				me.add("AI provider %q: model_max_concurrent[%q] must be >= 0 (0 = unlimited), got %d", p.Name, model, n)
			}
		}
	}
}

// isUnexpandedPlaceholder returns true when a value still looks like an
// unexpanded ${ENV_VAR} token.  This only occurs when ValidateSemantic is
// called directly (e.g., in unit tests) without going through config.Load,
// since Load expands all ${NAME} placeholders (expandEnvBraced) before validation.
func isUnexpandedPlaceholder(v string) bool {
	return strings.HasPrefix(v, "${") && strings.HasSuffix(v, "}")
}

// validateChannels checks that each enabled channel has the required fields.
func validateChannels(me *multiError, channels []ChannelConfig) {
	for _, ch := range channels {
		if !ch.Enabled {
			continue
		}
		switch ch.Type {
		case "telegram":
			validateTelegramChannel(me, ch)
		}
	}
}

func validateTelegramChannel(me *multiError, ch ChannelConfig) {
	token, _ := ch.Config["bot_token"].(string)
	if token == "" || isUnexpandedPlaceholder(token) {
		me.add("channel %q (type=telegram): bot_token is required when the channel is enabled; "+
			"set config.bot_token to your Telegram Bot API token or the ${ENV_VAR} that holds it",
			ch.Name)
	}
}

// validateWorkspacePaths verifies that the parent directories of any configured
// workspace file paths exist and are readable. Non-existent files inside a
// valid directory are permitted (they may be created at runtime).
func validateWorkspacePaths(me *multiError, ws WorkspaceConfig) {
	for _, path := range ws.Files.Core {
		if path == "" {
			continue
		}
		checkParentDir(me, "workspace.files.core", path)
	}
	// bd-3ia: the state file is read from inside the context dir.
	validateWorkspaceStateFile(me, ws.Files)
}

// validateWorkspaceStateFile checks workspace.files.state_file (bd-3ia):
// when set it must be non-empty, relative, stay inside the workspace (no
// ".." traversal), and end in .json.
func validateWorkspaceStateFile(me *multiError, files WorkspaceFilesConfig) {
	sf := files.StateFile
	if sf == "" {
		return // default applies (DefaultWorkspaceStateFile)
	}
	if !filepath.IsLocal(sf) {
		me.add("workspace.files.state_file must be a relative path inside the workspace context dir (got %q)", sf)
		return
	}
	for _, elem := range strings.Split(sf, "/") {
		if elem == ".." {
			me.add("workspace.files.state_file must not contain \"..\" path elements (got %q)", sf)
			return
		}
	}
	if !strings.HasSuffix(sf, ".json") {
		me.add("workspace.files.state_file must be a .json file (got %q)", sf)
	}
}

// validateSessionStateConfig checks brain.session_state (bd-8sib): the soft
// cap bounds (when set) and — mirroring validateWorkspaceStateFile exactly —
// a file override that must be relative, stay inside the workspace (no ".."
// traversal) and end in .json.
func validateSessionStateConfig(me *multiError, sc SessionStateConfig) {
	if sc.SoftCapTokens != 0 &&
		(sc.SoftCapTokens < MinSessionStateSoftCapTokens || sc.SoftCapTokens > MaxSessionStateSoftCapTokens) {
		me.add("brain.session_state.soft_cap_tokens must be between %d and %d (got %d)",
			MinSessionStateSoftCapTokens, MaxSessionStateSoftCapTokens, sc.SoftCapTokens)
	}
	if sc.File == "" {
		return // workspace default applies
	}
	if !filepath.IsLocal(sc.File) {
		me.add("brain.session_state.file must be a relative path inside the workspace context dir (got %q)", sc.File)
		return
	}
	for _, elem := range strings.Split(sc.File, "/") {
		if elem == ".." {
			me.add("brain.session_state.file must not contain \"..\" path elements (got %q)", sc.File)
			return
		}
	}
	if !strings.HasSuffix(sc.File, ".json") {
		me.add("brain.session_state.file must be a .json file (got %q)", sc.File)
	}
}

// checkParentDir stats the parent directory of a file path and adds an error
// if it is absent or inaccessible.
func checkParentDir(me *multiError, fieldName, filePath string) {
	dir := filepath.Dir(filePath)
	if dir == "." || dir == "" {
		// Relative path with no directory component — skip; the CWD may vary.
		return
	}
	if _, err := os.Stat(dir); err != nil {
		if os.IsNotExist(err) {
			me.add("%s path %q: parent directory %q does not exist; "+
				"create the directory or update the path", fieldName, filePath, dir)
		} else {
			me.add("%s path %q: cannot access parent directory %q: %v",
				fieldName, filePath, dir, err)
		}
	}
}

// validateRateLimiting checks that enabled rate-limiting tiers have positive
// window and request limits.
func validateRateLimiting(me *multiError, rl RateLimitingConfig) {
	if !rl.Enabled {
		return
	}
	if rl.Anonymous.WindowSeconds <= 0 {
		me.add("rateLimiting.anonymous.windowSeconds must be > 0 (got %d)", rl.Anonymous.WindowSeconds)
	}
	if rl.Anonymous.MaxRequests <= 0 {
		me.add("rateLimiting.anonymous.maxRequests must be > 0 (got %d)", rl.Anonymous.MaxRequests)
	}
	if rl.Authenticated.WindowSeconds <= 0 {
		me.add("rateLimiting.authenticated.windowSeconds must be > 0 (got %d)", rl.Authenticated.WindowSeconds)
	}
	if rl.Authenticated.MaxRequests <= 0 {
		me.add("rateLimiting.authenticated.maxRequests must be > 0 (got %d)", rl.Authenticated.MaxRequests)
	}
}

// validateToolsList checks that at least one tool is enabled.
func validateToolsList(me *multiError, tools ToolsConfig) {
	if len(tools.EnabledTools) == 0 {
		me.add("tools.enabled_tools is empty; at least one tool must be listed " +
			"(e.g. \"read\", \"write\", \"exec\") for the agent to function")
	}
}

// ValidateSemantic runs all semantic checks on the Config and returns a
// combined error listing every problem found.  It is called by Validate()
// after the existing structural/subsystem checks.
func (c *Config) ValidateSemantic() error {
	var me multiError

	validatePort(&me, c.Port)
	validateAICredentials(&me, c.AI)
	validateProviderConcurrency(&me, c.AI) // conduit-38cz
	validateAIRouting(&me, c.AI)           // no-anthropic-routing
	validateChannels(&me, c.Channels)
	validateWorkspacePaths(&me, c.Workspace)
	validateRateLimiting(&me, c.RateLimiting)
	validateToolsList(&me, c.Tools)
	validateWebMemberDeny(&me, c.Tools.Web) // multi-user: phase 1 review
	validateRestartResume(&me, c.RestartResume)
	validateCallLog(&me, c.AI.CallLog)
	validateMaintenance(&me, c.Maintenance) // conduit-2cxu
	validateBackupsDir(&me, c)
	validateThreads(&me, c.Threads)
	for _, problem := range c.Surface.List.Agent.Problems() {
		me.add("%s", problem)
	}
	validateToolPolicy(&me, c.ToolPolicy)                 // conduit-25lt.2
	validateSessionStateConfig(&me, c.Brain.SessionState) // bd-8sib
	validateListenerPorts(&me, c.startupListeners())
	validateLAN(&me, c.LAN)

	return me.toError()
}

// validateCallLog rejects negative ai.call_log sizes (conduit-2lzv).
func validateCallLog(me *multiError, cl CallLogConfig) {
	if cl.MaxSizeMB < 0 {
		me.add("ai.call_log.max_size_mb must be >= 0 (got %d)", cl.MaxSizeMB)
	}
	if cl.MaxFiles < 0 {
		me.add("ai.call_log.max_files must be >= 0 (got %d)", cl.MaxFiles)
	}
}

// validateRestartResume rejects an unknown restart_resume value (conduit-31jg.88).
func validateRestartResume(me *multiError, v string) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", RestartResumeNotice, RestartResumeAuto, RestartResumeOff:
		return
	}
	me.add("restart_resume must be %q, %q or %q (got %q)", RestartResumeNotice, RestartResumeAuto, RestartResumeOff, v)
}

// validateWebMemberDeny refuses tools.web.member_deny entries that are
// neither a network (CIDR or IP literal) nor a host name. WebFetch used to
// drop them silently at use, so a typo left a member able to reach the
// address the owner meant to close.
func validateWebMemberDeny(me *multiError, web WebToolsConfig) {
	if _, _, bad := httpsafe.ParseDenyList(web.MemberDeny); len(bad) > 0 {
		me.add("tools.web.member_deny: %q is not a CIDR, IP address or host name", bad)
	}
}
