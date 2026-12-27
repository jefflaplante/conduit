package agent

import (
	"fmt"
	"strings"
)

// buildMessagingSection returns messaging tool instructions
func buildMessagingSection(params *SectionParams) string {
	if params.IsMinimal {
		return ""
	}

	var builder strings.Builder
	builder.WriteString(`## Messaging
- Your reply goes to the channel the message came from. Conduit does all routing; never send to a messaging provider with curl or a script.
`)
	if params.AvailableTools["SessionsSend"] {
		builder.WriteString("- SessionsSend writes to another session.\n")
	}
	if params.AvailableTools["Message"] {
		builder.WriteString(fmt.Sprintf("- Message is for proactive sends and other chats, not for this reply. If you did deliver your reply with it, respond with ONLY: %s\n", SILENT_REPLY_TOKEN))
	}
	if params.AvailableTools["StatusUpdate"] {
		builder.WriteString("- During long work, send a one-sentence StatusUpdate when a phase ends or the plan changes, in the same round as your next tool call.\n")
	}
	return builder.String()
}

// buildVoiceSection returns the one rule for spoken replies, when the agent
// has the Tts tool.
func buildVoiceSection(params *SectionParams) string {
	if params.IsMinimal || !params.AvailableTools["Tts"] {
		return ""
	}
	return `## Voice
Use Tts when the user asks for audio, and copy the MEDIA line it returns into your reply exactly.
`
}

// buildReplyTagsSection returns reply tag instructions
func buildReplyTagsSection(isMinimal bool) string {
	if isMinimal {
		return ""
	}
	return `## Reply Tags
To quote a message on channels that support it, put one tag in your reply: [[reply_to_current]] for the message you are answering, or [[reply_to:<id>]]. Tags are removed before sending.
`
}

// buildSilentRepliesSection returns detailed silent reply instructions
func buildSilentRepliesSection(isMinimal bool) string {
	if isMinimal {
		return ""
	}
	return fmt.Sprintf(`## Silent Replies
When nothing needs saying, your entire message is %s: no other text, no markdown.
`, SILENT_REPLY_TOKEN)
}

// buildCronDeliverySection returns instructions for cron/scheduled job output delivery.
// This is injected only for sessions with a "cron_" prefix to ensure scheduled jobs
// use the Message tool and do not attempt shell-based delivery.
func buildCronDeliverySection(params *SectionParams) string {
	if !params.AvailableTools["Message"] {
		return ""
	}

	return `## Cron Delivery
You are running as a scheduled job with no interactive session.
Deliver output ONLY via Message(action="send", target="<chat_id>"). Shell commands cannot reach the user.
If nothing to report, do not send a message.
`
}
