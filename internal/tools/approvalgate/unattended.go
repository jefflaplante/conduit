package approvalgate

import (
	"context"

	"conduit/internal/approval"
)

// ownerArranged are the non-interactive origins whose work the owner set up
// beforehand: a scheduled job, the heartbeat, and a swipe that runs a chain
// the owner approved. Nobody is there to answer a prompt.
var ownerArranged = map[string]bool{"cron": true, "heartbeat": true, "tap": true}

// OwnerArranged reports whether ctx belongs to unattended work the owner set
// up. The delete and job-cancel gates let it through, because refusing would
// silently break the owner's own cleanup jobs. Every other turn without a
// person (a sub-agent, a wake, MCP, an unknown origin) is not included.
func OwnerArranged(ctx context.Context) bool {
	o, ok := approval.OriginFrom(ctx)
	return ok && !o.Interactive && ownerArranged[o.Source]
}
