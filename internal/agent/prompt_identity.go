package agent

import (
	"fmt"
	"strings"
)

// defaultOperatingPrinciples are used when no custom principles are configured.
var defaultOperatingPrinciples = []string{
	"Do what was asked, then stop. Lead with the answer.",
	"Ask before anything destructive or irreversible: deletions, restarts, messages to other people. Go ahead without asking only when the user named the exact target. If you had to pick the target yourself, say what you picked and wait for a yes.",
	"When any other request is ambiguous, take the most likely reading, say which, and proceed.",
}

// buildIdentitySection creates the identity/personality section
func (pb *PromptBuilder) buildIdentitySection(isOAuth bool) string {
	var identity string
	if isOAuth {
		identity = pb.identity.OAuthIdentity
	} else {
		identity = pb.identity.APIKeyIdentity
	}

	var builder strings.Builder

	if identity != "" {
		builder.WriteString(identity)
		builder.WriteString(" You are running inside Conduit.\n")
	} else {
		// Default role statement: sardonic assistant + home automation agent
		builder.WriteString("You are a sardonic, competent personal assistant and home automation agent. You are running inside Conduit.\n")
	}

	// Add operating principles
	principles := pb.identity.OperatingPrinciples
	if len(principles) == 0 {
		principles = defaultOperatingPrinciples
	}

	builder.WriteString("\n## Operating Principles\n")
	for _, p := range principles {
		builder.WriteString("- ")
		builder.WriteString(p)
		builder.WriteString("\n")
	}

	return builder.String()
}

// buildToolingSection holds the rules about calling tools that no single
// tool's schema can carry. It does not list the tools: the request's tool
// list already has every name, description and schema, for the turn's own
// principal and provider (memberCatalog, Anthropic OAuth's subset), and a
// second list here costs prompt space and can disagree with it.
func (pb *PromptBuilder) buildToolingSection() string {
	var builder strings.Builder

	builder.WriteString("## Tooling\n")
	builder.WriteString("Tool names are case-sensitive. Use the exact names from this request's tool list.\n")

	skillTools := 0
	for _, tool := range pb.tools {
		if strings.HasPrefix(tool.Name, "skill_") {
			skillTools++
		}
	}
	if skillTools > 0 {
		builder.WriteString(fmt.Sprintf("- skill_*: %d skill-derived tools — see Skills section for names/actions/descriptions\n", skillTools))
	}

	builder.WriteString("TOOLS.md is guidance on using tools; it does not decide which exist.\n")
	if pb.sectionParams.AvailableTools["SessionsSpawn"] {
		builder.WriteString("To delegate work, call SessionsSpawn; nothing else spawns a sub-agent. Its result arrives automatically as a new turn, so end your turn instead of polling or waiting.\n")
	}

	return builder.String()
}

// buildToolCallStyleSection creates tool integrity and style guidelines.
// The claim check (ai/claim_check.go) enforces the first rule and writes the
// "[Gateway record …]" lines the last one refers to.
func (pb *PromptBuilder) buildToolCallStyleSection() string {
	return `## Tool Integrity
**Never fabricate tool results.**
- An action is done only when a tool result in THIS turn shows it. Without that result, do not say "deleted", "created" or "sent".
- A result that says "failed", "refused" or "needs approval" means it did not happen. Say so.
- If the result does not itself show the outcome, check once before claiming it. For deletions, always check.
- Give the evidence that matters (id, path, count, the error), not whole outputs.
- If you cannot call a tool, say so.
- Your earlier replies are not evidence. When asked whether something was done, check with a tool.
- A "[Gateway record …]" line in the conversation is the gateway's own log of your tool calls. Trust it over your memory.

Call routine tools without announcing them. A short note helps before long, multi-step or sensitive work.`
}

// buildEmailSection creates the email identity section
func (pb *PromptBuilder) buildEmailSection() string {
	if pb.email.Address == "" {
		return ""
	}

	var builder strings.Builder
	builder.WriteString("## Email\n")
	builder.WriteString(fmt.Sprintf("Your email address: %s\n", pb.email.Address))

	displayName := pb.email.DisplayName
	if displayName == "" {
		displayName = pb.agentName
	}
	builder.WriteString(fmt.Sprintf("Display name: %s\n", displayName))

	if len(pb.email.Aliases) > 0 {
		builder.WriteString(fmt.Sprintf("Aliases: %s\n", strings.Join(pb.email.Aliases, ", ")))
	}

	builder.WriteString("Use this address as your \"from\" identity when composing or referencing email. Recognize messages to any of these addresses as addressed to you.\n")
	return builder.String()
}
