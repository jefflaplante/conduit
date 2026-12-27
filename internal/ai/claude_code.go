package ai

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"conduit/internal/config"
	"conduit/internal/sessions"
	"conduit/internal/tools/types"
)

// appendSystemPrompt controls whether the provider extracts system messages
// from the request and passes them to claude via --append-system-prompt-file.
// Set to false to revert to the previous behavior (system prompt discarded).
// This exists as a kill-switch in case Anthropic gates --append-system-prompt
// for agentic use cases (may manifest as 429 errors).
const appendSystemPrompt = true

// ClaudeCodeProvider routes LLM calls through the `claude` CLI in print mode.
// It implements both Provider and StreamingProvider interfaces.
type ClaudeCodeProvider struct {
	name          string
	config        config.ClaudeCodeConfig
	model         string
	sessionMapper *sessions.ClaudeCodeSessionMapper
}

// Compile-time interface checks.
var _ Provider = (*ClaudeCodeProvider)(nil)
var _ StreamingProvider = (*ClaudeCodeProvider)(nil)

// NewClaudeCodeProvider creates a new claude-code provider.
// The sessionMapper may be nil; session resume is skipped when nil.
func NewClaudeCodeProvider(cfg config.ProviderConfig, sessionMapper *sessions.ClaudeCodeSessionMapper) (*ClaudeCodeProvider, error) {
	ccCfg := cfg.ClaudeCodeOrDefault()

	// Validate that the claude binary is reachable.
	if _, err := exec.LookPath(ccCfg.ClaudePath); err != nil {
		return nil, fmt.Errorf("claude binary not found at %q: %w", ccCfg.ClaudePath, err)
	}

	return &ClaudeCodeProvider{
		name:          cfg.Name,
		config:        ccCfg,
		model:         cfg.Model,
		sessionMapper: sessionMapper,
	}, nil
}

// Name returns the provider name.
func (p *ClaudeCodeProvider) Name() string {
	return p.name
}

// SetSessionMapper sets or replaces the session mapper (called by gateway during wiring).
func (p *ClaudeCodeProvider) SetSessionMapper(mapper *sessions.ClaudeCodeSessionMapper) {
	p.sessionMapper = mapper
}

// GenerateResponse executes `claude -p` synchronously and returns the full response.
func (p *ClaudeCodeProvider) GenerateResponse(ctx context.Context, req *GenerateRequest) (*GenerateResponse, error) {
	userMessage := extractLastUserMessage(req.Messages)
	if userMessage == "" {
		return nil, fmt.Errorf("no user message found in request")
	}

	conduitSessionID := extractSessionID(ctx)
	hadResume := p.hasSessionMapping(conduitSessionID)

	// Create a timeout context.
	timeout := time.Duration(p.config.TimeoutSeconds) * time.Second
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	systemContent := extractSystemContent(req.Messages)
	cmd, cleanup, err := p.buildCommand(execCtx, userMessage, systemContent, conduitSessionID, false)
	if err != nil {
		return nil, fmt.Errorf("failed to build command: %w", err)
	}
	defer cleanup()

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	log.Printf("[ClaudeCode] Executing: %s (session=%s)", p.config.ClaudePath, conduitSessionID)

	if err := cmd.Run(); err != nil {
		// If --resume was used and the session is stale, retry without it.
		if hadResume && isStaleSessionError(stderr.String()) {
			log.Printf("[ClaudeCode] Stale session detected, retrying without --resume")
			p.deleteSessionMapping(conduitSessionID)
			return p.GenerateResponse(ctx, req)
		}
		return nil, classifyClaudeCodeError(stderr.String(), cmd.ProcessState.ExitCode(), err)
	}

	result, err := ParseClaudeCodeJSON(&stdout)
	if err != nil {
		return nil, fmt.Errorf("failed to parse claude response: %w", err)
	}

	// Save session mapping for future resume.
	p.saveSessionMapping(conduitSessionID, result.SessionID)

	return &GenerateResponse{
		Content:   result.Content,
		ToolCalls: nil, // Claude Code handles tool execution internally.
		Usage:     result.Usage,
		Partial:   result.Partial,
	}, nil
}

// GenerateResponseStreaming executes `claude -p` with stream-json output and
// delivers text deltas to the callback as they arrive.
func (p *ClaudeCodeProvider) GenerateResponseStreaming(ctx context.Context, req *GenerateRequest, onDelta StreamCallback) (*GenerateResponse, error) {
	userMessage := extractLastUserMessage(req.Messages)
	if userMessage == "" {
		return nil, fmt.Errorf("no user message found in request")
	}

	conduitSessionID := extractSessionID(ctx)
	hadResume := p.hasSessionMapping(conduitSessionID)

	timeout := time.Duration(p.config.TimeoutSeconds) * time.Second
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	systemContent := extractSystemContent(req.Messages)
	cmd, cleanup, err := p.buildCommand(execCtx, userMessage, systemContent, conduitSessionID, true)
	if err != nil {
		return nil, fmt.Errorf("failed to build command: %w", err)
	}
	defer cleanup()

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("failed to create stdout pipe: %w", err)
	}

	log.Printf("[ClaudeCode] Executing (streaming): %s (session=%s)", p.config.ClaudePath, conduitSessionID)

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("failed to start claude: %w", err)
	}

	result, parseErr := ParseClaudeCodeStream(stdoutPipe, onDelta)

	// Wait for the process to exit.
	waitErr := cmd.Wait()

	// Prefer parse error if we got one; otherwise check process exit.
	if parseErr != nil {
		return &GenerateResponse{
			Content: result.Content,
			Usage:   result.Usage,
			Partial: true,
		}, parseErr
	}
	if waitErr != nil {
		// If --resume was used and the session is stale, retry without it.
		if hadResume && isStaleSessionError(stderr.String()) {
			log.Printf("[ClaudeCode] Stale session detected (streaming), retrying without --resume")
			p.deleteSessionMapping(conduitSessionID)
			return p.GenerateResponseStreaming(ctx, req, onDelta)
		}
		return nil, classifyClaudeCodeError(stderr.String(), cmd.ProcessState.ExitCode(), waitErr)
	}

	// Save session mapping for future resume.
	p.saveSessionMapping(conduitSessionID, result.SessionID)

	return &GenerateResponse{
		Content:   result.Content,
		ToolCalls: nil,
		Usage:     result.Usage,
		Partial:   result.Partial,
	}, nil
}

// buildCommand constructs the `claude -p` exec.Cmd with all configured flags.
// Returns the command, a cleanup function (must be called to remove temp files),
// and any error from temp file creation.
func (p *ClaudeCodeProvider) buildCommand(ctx context.Context, userMessage string, systemContent string, conduitSessionID string, streaming bool) (*exec.Cmd, func(), error) {
	args := []string{"-p"}

	// Output format.
	if streaming {
		args = append(args, "--output-format", "stream-json")
	} else {
		args = append(args, "--output-format", "json")
	}

	// Claude CLI requires --verbose when using --output-format=stream-json in print mode.
	// --include-partial-messages adds stream_event text deltas, so the reply
	// streams as it is generated instead of arriving whole at the end.
	if streaming {
		args = append(args, "--verbose", "--include-partial-messages")
	}

	// Model override.
	if p.model != "" {
		args = append(args, "--model", p.model)
	}

	// Session resume.
	if p.sessionMapper != nil && conduitSessionID != "" {
		ccSessionID, _ := p.sessionMapper.GetClaudeCodeSession(conduitSessionID)
		if ccSessionID != "" {
			args = append(args, "--resume", ccSessionID)
		}
	}

	// Allowed tools.
	if len(p.config.AllowedTools) > 0 {
		args = append(args, "--allowedTools", strings.Join(p.config.AllowedTools, ","))
	}

	// Permission mode.
	if p.config.PermissionMode != "" {
		args = append(args, "--permission-mode", p.config.PermissionMode)
	}

	// Max turns.
	if p.config.MaxTurns > 0 {
		args = append(args, "--max-turns", strconv.Itoa(p.config.MaxTurns))
	}

	// System prompt passthrough via temp file.
	noop := func() {}
	cleanupFn := noop

	if appendSystemPrompt && systemContent != "" {
		tmpFile, err := os.CreateTemp("", "conduit-sysprompt-*.txt")
		if err != nil {
			return nil, noop, fmt.Errorf("failed to create system prompt temp file: %w", err)
		}
		if _, err := tmpFile.WriteString(systemContent); err != nil {
			tmpFile.Close()
			os.Remove(tmpFile.Name())
			return nil, noop, fmt.Errorf("failed to write system prompt temp file: %w", err)
		}
		tmpFile.Close()

		log.Printf("[ClaudeCode] Appending system prompt (%d bytes) via %s", len(systemContent), tmpFile.Name())
		args = append(args, "--append-system-prompt-file", tmpFile.Name())
		cleanupFn = func() { os.Remove(tmpFile.Name()) }
	}

	// The prompt is the final argument.
	args = append(args, userMessage)

	cmd := exec.CommandContext(ctx, p.config.ClaudePath, args...)
	if p.config.WorkingDir != "" {
		cmd.Dir = p.config.WorkingDir
	}
	return cmd, cleanupFn, nil
}

// saveSessionMapping persists the Conduit→CC session mapping if possible.
// If the mapping already exists with the same CC session ID, only the
// last_used_at timestamp is updated (preserving created_at).
func (p *ClaudeCodeProvider) saveSessionMapping(conduitSessionID, ccSessionID string) {
	if p.sessionMapper == nil || conduitSessionID == "" || ccSessionID == "" {
		return
	}
	existing, _ := p.sessionMapper.GetClaudeCodeSession(conduitSessionID)
	if existing == ccSessionID {
		if err := p.sessionMapper.UpdateLastUsed(conduitSessionID); err != nil {
			log.Printf("[ClaudeCode] Warning: failed to update session last_used: %v", err)
		}
		return
	}
	if err := p.sessionMapper.SaveMapping(conduitSessionID, ccSessionID); err != nil {
		log.Printf("[ClaudeCode] Warning: failed to save session mapping: %v", err)
	}
}

// hasSessionMapping returns true if a CC session mapping exists for the given Conduit session.
func (p *ClaudeCodeProvider) hasSessionMapping(conduitSessionID string) bool {
	if p.sessionMapper == nil || conduitSessionID == "" {
		return false
	}
	ccSessionID, _ := p.sessionMapper.GetClaudeCodeSession(conduitSessionID)
	return ccSessionID != ""
}

// deleteSessionMapping removes a stale CC session mapping.
func (p *ClaudeCodeProvider) deleteSessionMapping(conduitSessionID string) {
	if p.sessionMapper == nil || conduitSessionID == "" {
		return
	}
	if err := p.sessionMapper.DeleteMapping(conduitSessionID); err != nil {
		log.Printf("[ClaudeCode] Warning: failed to delete stale session mapping: %v", err)
	}
}

// isStaleSessionError returns true if stderr indicates the --resume session
// could not be found or is no longer valid.
func isStaleSessionError(stderr string) bool {
	lower := strings.ToLower(stderr)
	return strings.Contains(lower, "session not found") ||
		strings.Contains(lower, "invalid session") ||
		strings.Contains(lower, "could not resume") ||
		strings.Contains(lower, "no such session") ||
		strings.Contains(lower, "session_not_found")
}

// extractLastUserMessage returns the prompt text (turn context included) of the last message with Role="user".
func extractLastUserMessage(messages []ChatMessage) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role == "user" {
			return messages[i].PromptText()
		}
	}
	return ""
}

// extractSystemContent concatenates all system-role messages from the request
// into a single string. Returns empty string if no system messages exist.
func extractSystemContent(messages []ChatMessage) string {
	var parts []string
	for _, msg := range messages {
		if msg.Role == "system" && msg.Content != "" {
			parts = append(parts, msg.Content)
		}
	}
	return strings.Join(parts, "\n\n")
}

// extractSessionID retrieves the Conduit session key from the request context.
// The gateway sets this via types.WithRequestContext.
func extractSessionID(ctx context.Context) string {
	return types.RequestSessionKey(ctx)
}

// classifyClaudeCodeError maps stderr output and exit codes from the Claude CLI
// to Conduit's error categories, returning a CategorizedError for direct
// classification without string re-matching.
func classifyClaudeCodeError(stderr string, exitCode int, originalErr error) error {
	lower := strings.ToLower(stderr)

	// Build a descriptive error message.
	msg := fmt.Sprintf("claude process exited with code %d", exitCode)
	if stderr != "" {
		// Trim to a reasonable length for error messages.
		trimmed := stderr
		if len(trimmed) > 500 {
			trimmed = trimmed[:500] + "..."
		}
		msg = fmt.Sprintf("%s: %s", msg, strings.TrimSpace(trimmed))
	}

	// Classify based on stderr content.
	switch {
	case strings.Contains(lower, "authentication") ||
		strings.Contains(lower, "unauthorized") ||
		strings.Contains(lower, "api key") ||
		strings.Contains(lower, "401"):
		return &CategorizedError{Category: CategoryAuthentication, Msg: msg}

	case strings.Contains(lower, "rate_limit") ||
		strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "429") ||
		strings.Contains(lower, "too many requests"):
		return &CategorizedError{Category: CategoryRateLimit, Msg: msg}

	case strings.Contains(lower, "overloaded") ||
		strings.Contains(lower, "503") ||
		strings.Contains(lower, "service unavailable"):
		return &CategorizedError{Category: CategoryServiceUnavailable, Msg: msg}

	case strings.Contains(lower, "timeout") ||
		strings.Contains(lower, "timed out") ||
		strings.Contains(lower, "deadline exceeded"):
		return &CategorizedError{Category: CategoryTimeout, Msg: msg}
	}

	// Check if the original error itself is a context timeout/cancellation.
	if originalErr != nil {
		if ctx := originalErr.Error(); strings.Contains(ctx, "context deadline exceeded") ||
			strings.Contains(ctx, "signal: killed") {
			return &CategorizedError{Category: CategoryTimeout, Msg: msg}
		}
	}

	return &CategorizedError{Category: CategoryUnknown, Msg: msg}
}
