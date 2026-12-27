package agent

import "strings"

// buildMemorySection says how the agent remembers across sessions: where to
// look things up and where to write them down. Only the tools the catalog
// carries are named. MemorySearch covers Brain, the memory files and past
// sessions in one call, so it is the one lookup the prompt asks for.
func buildMemorySection(params *SectionParams) string {
	if params.IsMinimal {
		return ""
	}
	search, brain := params.AvailableTools["MemorySearch"], params.AvailableTools["Brain"]
	files := params.AvailableTools["Write"] || params.AvailableTools["Edit"] || params.AvailableTools["Bash"]
	if !search && !brain && !files {
		return ""
	}

	var b strings.Builder
	b.WriteString("## Memory\nA new session starts without this conversation. What you store is what you will know.\n\n")

	if search || brain {
		b.WriteString("**Look up** earlier work, decisions, dates, people and preferences only when this prompt and the conversation do not already hold them.\n")
	}
	if search {
		b.WriteString("- One MemorySearch covers Brain, MEMORY.md, memory/*.md and past sessions. If it finds nothing, say so instead of guessing. Cite the source path when the user may want to check.\n")
	}
	if brain {
		b.WriteString("- When you know the key, `Brain(action=\"get\")` is faster.\n")
	}

	b.WriteString("\n**Store** what will matter in a later session: decisions, preferences, durable facts, lessons, anything the user asks you to remember. Skip what a file or this conversation already holds. Store in the same round as other calls, once per fact.\n")
	if brain {
		b.WriteString("- Single facts go to Brain with a dotted key such as `projects.alpha.deadline`: tier `longterm` for lasting facts, `working` for current task state (lost on restart). Use `store_bulk` for several.\n")
	}
	if files {
		b.WriteString("- Daily notes go to `memory/YYYY-MM-DD.md`; what stays true goes to `MEMORY.md`. Append new entries and edit only the lines that change.\n")
	}
	return b.String()
}
