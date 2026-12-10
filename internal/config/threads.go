package config

// ThreadsConfig configures thread sync for rich clients (docs/rich-client.md,
// "Threads"). Every field is optional.
type ThreadsConfig struct {
	// ArchiveRetentionDays is how long an archived thread is kept for a
	// principal who has not chosen a value in a client: one of 7, 30, 90,
	// 180, 365, or 0 for forever. Unset means 90. A thread is deleted only
	// once a summary memo of it exists; until then it is kept and shown as
	// waiting for its summary.
	ArchiveRetentionDays *int `json:"archive_retention_days,omitempty"`

	// MemberMaxRetentionDays bounds the retention household members may
	// choose (and the default they get): one of the same values. Unset or
	// 0 allows forever.
	MemberMaxRetentionDays int `json:"member_max_retention_days,omitempty"`
}

// DefaultArchiveRetentionDays is archive_retention_days when unset.
const DefaultArchiveRetentionDays = 90

// threadRetentionChoices are the values a retention setting may take
// (threads.RetentionChoices; 0 = forever).
var threadRetentionChoices = []int{7, 30, 90, 180, 365, 0}

// EffectiveArchiveRetentionDays returns archive_retention_days or its
// default.
func (t ThreadsConfig) EffectiveArchiveRetentionDays() int {
	if t.ArchiveRetentionDays == nil {
		return DefaultArchiveRetentionDays
	}
	return *t.ArchiveRetentionDays
}

func validRetentionChoice(d int) bool {
	for _, c := range threadRetentionChoices {
		if c == d {
			return true
		}
	}
	return false
}

// validateThreads checks the optional threads section.
func validateThreads(me *multiError, t ThreadsConfig) {
	if t.ArchiveRetentionDays != nil && !validRetentionChoice(*t.ArchiveRetentionDays) {
		me.add("threads.archive_retention_days must be one of 7, 30, 90, 180, 365 or 0 (forever) (got %d)", *t.ArchiveRetentionDays)
	}
	if !validRetentionChoice(t.MemberMaxRetentionDays) {
		me.add("threads.member_max_retention_days must be one of 7, 30, 90, 180, 365 or 0 (no bound) (got %d)", t.MemberMaxRetentionDays)
	}
}
