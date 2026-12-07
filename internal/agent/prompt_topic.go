package agent

import "strings"

// buildTopicSection renders the topic prefix the gateway attached to the
// turn ctx (types.TopicPrompt): stitched context, the "Topic: ..." line and
// the topic persona, in that order (conduit-43vk). Home turns carry no
// prompt and the section vanishes. It is a dynamic section so switching
// topics never invalidates the cached static prompt.
func buildTopicSection(prompt string) string {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return ""
	}
	return "## Topic\n" + prompt
}

// buildDisplaySection renders the note the gateway attaches when a rich
// client is showing the conversation (types.DisplayPrompt): which display
// surfaces the agent can draw on right now. Like the topic section it is
// dynamic and vanishes when there is nothing to say, so the cached static
// prompt is untouched and a turn without a canvas is byte-identical to one
// from before this section existed.
func buildDisplaySection(prompt string) string {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return ""
	}
	return "## Display\n" + prompt
}
