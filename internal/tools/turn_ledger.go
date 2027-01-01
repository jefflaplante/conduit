package tools

import (
	"fmt"
	"log"
	"regexp"
	"strings"

	"conduit/internal/ai"
	"conduit/internal/redact"
	"conduit/internal/tools/types"
)

// The turn ledger is the gateway's own record of the tool calls a turn made
// (ai.ToolRecord). The tool loop fills it from execution results, checks the
// final reply against it (ai.UnbackedClaim) and hands it to the turn
// pipeline, which stores it with the reply.

// readOnlyTools never change anything, whatever their arguments.
var readOnlyTools = map[string]bool{
	"Read": true, "Glob": true, "List": true, "Find": true, "MemorySearch": true,
	"WebSearch": true, "WebFetch": true, "SessionStatus": true, "SessionsList": true,
	"Context": true, "DebugLog": true, "Image": true, "Datadog": true, "Sre": true,
	tasksToolName: true, // its list is the turn's own: it backs no claim of an action
}

// opaqueTools run work the gateway cannot see into from the call alone, so
// a successful call may have changed or removed anything.
var opaqueTools = map[string]bool{
	codeToolName: true, chainToolName: true, "SessionsSpawn": true, "SessionsSend": true,
	"Ssh": true, "K8s": true, "Kubernetes": true, "Cron": true, "Gateway": true,
}

// actionKeys are the arguments that name what an action-style tool does.
var actionKeys = []string{"action", "operation", "op", "mode", "command"}

// subjectKeys are the arguments worth showing next to the action, in order.
var subjectKeys = []string{"path", "file_path", "id", "widget_id", "name", "key", "slug", "topic", "target", "entity", "url", "query", "pattern", "label"}

var (
	readActionRe   = regexp.MustCompile(`^(?:list|get|show|status|describe|pending|views|search|recall|peek|recent|history|topics|read|info|schema|examples|check|validate|usage|audit)$`)
	deleteActionRe = regexp.MustCompile(`(?i)\b(?:delete|remove|dismiss|forget|clear|archive|revoke|cancel|unset|prune|purge|drop|destroy|uninstall|rm)\b`)
	// bashDeleteRe: commands that can remove a file. Interpreters count,
	// since a one-liner can unlink anything.
	bashDeleteRe = regexp.MustCompile(`(?:^|[\s;&|(])(?:sudo\s+)?(?:rm|rmdir|unlink|shred|trash|truncate|mv|git\s+(?:rm|clean|reset|checkout|stash)|python3?|perl|node|ruby|xargs|conduit)\b|-delete\b|-exec\b`)
	// bashReadRe: a command made only of these never changes anything.
	bashReadRe  = regexp.MustCompile(`^\s*(?:ls|ll|cat|head|tail|stat|file|wc|grep|rg|find|pwd|echo|date|whoami|df|du|ps|test|\[|which|env|printenv|uname|id|tree|diff|jq|sort|uniq|cut|true)\b`)
	bashSplitRe = regexp.MustCompile(`&&|\|\||[;|\n]`)
)

// classifyCall says what a call could have changed.
func classifyCall(name string, args map[string]interface{}) ai.ToolKind {
	if readOnlyTools[name] || isDeclaredReadOnly(name) {
		return ai.ToolKindRead
	}
	if name == "Bash" {
		cmd, _ := args["command"].(string)
		return classifyBash(cmd)
	}
	if opaqueTools[name] || strings.HasPrefix(name, "skill_") {
		return ai.ToolKindDelete
	}
	for _, k := range actionKeys {
		v, _ := args[k].(string)
		if v == "" {
			continue
		}
		switch {
		case deleteActionRe.MatchString(v):
			return ai.ToolKindDelete
		case readActionRe.MatchString(strings.ToLower(v)):
			return ai.ToolKindRead
		}
		return ai.ToolKindWrite
	}
	return ai.ToolKindWrite
}

// classifyBash reads a shell command: delete when any part can remove a
// file, read when every part is a plain read with no redirect, else write.
func classifyBash(cmd string) ai.ToolKind {
	if bashDeleteRe.MatchString(cmd) {
		return ai.ToolKindDelete
	}
	if strings.ContainsAny(cmd, ">") || strings.Contains(cmd, "$(") || strings.Contains(cmd, "`") {
		return ai.ToolKindWrite
	}
	for _, part := range bashSplitRe.Split(cmd, -1) {
		if strings.TrimSpace(part) == "" {
			continue
		}
		if !bashReadRe.MatchString(part) {
			return ai.ToolKindWrite
		}
	}
	return ai.ToolKindRead
}

// callSummary is the action and main argument of a call, short enough for
// one ledger entry and scrubbed of credentials.
func callSummary(name string, args map[string]interface{}) string {
	if name == "Bash" {
		cmd, _ := args["command"].(string)
		return "`" + ai.OneLine(redact.String(cmd), 140) + "`"
	}
	var parts []string
	for _, k := range actionKeys {
		if v, _ := args[k].(string); v != "" {
			parts = append(parts, ai.OneLine(v, 40))
			break
		}
	}
	for _, k := range subjectKeys {
		if v, _ := args[k].(string); v != "" {
			parts = append(parts, k+"="+ai.OneLine(redact.String(v), 80))
			break
		}
	}
	return strings.Join(parts, " ")
}

// ledgerRecord turns one execution result into a ledger entry.
func ledgerRecord(r *ExecutionResult) (ai.ToolRecord, bool) {
	if r == nil || r.ToolCall == nil {
		return ai.ToolRecord{}, false
	}
	rec := ai.ToolRecord{
		Tool:    r.ToolCall.Name,
		Summary: callSummary(r.ToolCall.Name, r.ToolCall.Args),
		Kind:    classifyCall(r.ToolCall.Name, r.ToolCall.Args),
	}
	switch {
	case r.Error != nil:
		rec.Err = ai.OneLine(redact.String(r.Error.Error()), 120)
	case r.Result == nil:
		rec.Err = "no result"
	case !r.Result.Success:
		rec.Err = ai.OneLine(redact.String(r.Result.Error), 120)
		if rec.Err == "" {
			rec.Err = "failed"
		}
	case awaitingApproval(r.Result):
		// Nothing has happened yet, so it backs no "I deleted it".
		rec.Err = "not run yet, awaiting the owner's approval"
	default:
		rec.OK = true
	}
	return rec, true
}

// awaitingApproval reports a call that only registered a request with
// approvalgate: the operation itself has not run.
func awaitingApproval(res *types.ToolResult) bool {
	return res.Data["approval_status"] == "pending" && strings.HasPrefix(res.Content, "NOT RUN YET")
}

// appendLedger adds a round's results to the turn's ledger.
func appendLedger(ledger []ai.ToolRecord, results []*ExecutionResult) []ai.ToolRecord {
	for _, r := range results {
		if rec, ok := ledgerRecord(r); ok {
			ledger = append(ledger, rec)
		}
	}
	return ledger
}

// ToolRecords implements ai.ToolLedger.
func (a *ConversationResponseAdapter) ToolRecords() []ai.ToolRecord { return a.response.Ledger }

// UnverifiedClaim implements ai.ToolLedger.
func (a *ConversationResponseAdapter) UnverifiedClaim() string { return a.response.Unverified }

var _ ai.ToolLedger = (*ConversationResponseAdapter)(nil)

// claimVerdict is the claim check on a final reply (resp has no tool
// calls). It returns the phrase to challenge, or "" to accept the reply.
func (ts *turnState) claimVerdict(content string) string {
	if !ai.ClaimCheckEnabled() || ts.claimChallenged {
		return ""
	}
	return ai.UnbackedClaim(content, ts.ledger)
}

// challengeFor returns the gateway's message that sends the final reply
// content back to the model, "" to accept it.
func (ts *turnState) challengeFor(content string) string {
	if phrase := ts.claimVerdict(content); phrase != "" {
		log.Printf("[ExecutionEngine] claim check: final reply reports %q, not backed by this turn's %d tool calls; challenging once", phrase, len(ts.ledger))
		ts.claimChallenged = true
		return ai.ClaimChallenge(phrase, ts.ledger)
	}
	gap := ts.run.finishGap(content, ts.ledger)
	if gap != "" {
		log.Printf("[RunControl] finish check %d at depth %d: work left, sending the reply back", ts.run.checks, ts.depth)
	}
	return gap
}

// unverified is the final verdict for the ConversationResponse: the claim a
// challenged turn still makes without a call that backs it.
func (ts *turnState) unverified(content string) string {
	if !ai.ClaimCheckEnabled() || !ts.claimChallenged {
		return ""
	}
	if phrase := ai.StillUnbacked(content, ts.ledger); phrase != "" {
		return fmt.Sprintf("%q", phrase)
	}
	return ""
}
