package agent

import (
	"context"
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

// buildToolingSection lists tool availability. Skill-derived tools are
// compressed to one line each — their full descriptions and action catalogs
// are duplicated in the Skills section, so restating them here only inflates
// the prompt.
func (pb *PromptBuilder) buildToolingSection() string {
	return pb.buildToolingSectionFor(context.Background())
}

// buildToolingSectionFor is buildToolingSection for the turn in ctx.
//
// The section deliberately does NOT enumerate tool names: every tool the
// model may call is already sent, with its name, description and schema,
// in the tools array of the API request itself. Restating the names here
// duplicated that array in the prompt (~5 KB on a full owner session) and
// went stale whenever the catalog changed. The section keeps only the
// policy lines and the skill-tool count (skill tools are compressed to one
// line each; their descriptions live in the Skills section).
func (pb *PromptBuilder) buildToolingSectionFor(ctx context.Context) string {
	var builder strings.Builder

	builder.WriteString("## Tooling\n")
	builder.WriteString("Tool names are case-sensitive; the full catalog (names, descriptions, schemas) is sent with every request in the tools array — call tools exactly as that array names them.\n")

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
