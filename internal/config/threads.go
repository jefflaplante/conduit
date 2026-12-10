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

	// MemoMaxPerRun bounds the memos written with a model call in one
	// retention run (the start run, the daily run, a maintenance run);
	// the rest wait for the next run. Unset or 0 means 10; at most 1000.
	MemoMaxPerRun int `json:"memo_max_per_run,omitempty"`

	// MemoDailyUSD caps what the owner's memo model calls may cost per UTC
	// day. Unset means 1.00; 0 turns the owner's model memos off (archived
	// threads past retention then wait, unless they are short enough for a
	// memo without a model). A member's memos are charged to the member's
	// own budget instead.
	MemoDailyUSD *float64 `json:"memo_daily_usd,omitempty"`

	// MemoModel is the model the owner's memos use; empty means the
	// default model.
	MemoModel string `json:"memo_model,omitempty"`
}

// Memo defaults.
const (
	DefaultMemoMaxPerRun = 10
	DefaultMemoDailyUSD  = 1.0
)

// EffectiveMemoMaxPerRun returns memo_max_per_run or its default.
func (t ThreadsConfig) EffectiveMemoMaxPerRun() int {
	if t.MemoMaxPerRun <= 0 {
		return DefaultMemoMaxPerRun
	}
	return t.MemoMaxPerRun
}

// EffectiveMemoDailyUSD returns memo_daily_usd or its default.
func (t ThreadsConfig) EffectiveMemoDailyUSD() float64 {
	if t.MemoDailyUSD == nil {
		return DefaultMemoDailyUSD
	}
	return *t.MemoDailyUSD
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
	if t.MemoMaxPerRun < 0 || t.MemoMaxPerRun > 1000 {
		me.add("threads.memo_max_per_run must be 0 (default 10) to 1000 (got %d)", t.MemoMaxPerRun)
	}
	if t.MemoDailyUSD != nil && (*t.MemoDailyUSD < 0 || *t.MemoDailyUSD > 1000) {
		me.add("threads.memo_daily_usd must be 0 to 1000 (got %v)", *t.MemoDailyUSD)
	}
	if !validRetentionChoice(t.MemberMaxRetentionDays) {
		me.add("threads.member_max_retention_days must be one of 7, 30, 90, 180, 365 or 0 (no bound) (got %d)", t.MemberMaxRetentionDays)
	}
}
