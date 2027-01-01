package agent

import (
	"context"

	"conduit/internal/taskrun"
)

// buildOpenWorkSection tells the turn what earlier turns of this session
// left undone: an open task list, and the record of a run that was cut off.
func buildOpenWorkSection(ctx context.Context) string {
	if work := taskrun.From(ctx).OpenWork(); work != "" {
		return "## Open Work\n" + work
	}
	return ""
}
