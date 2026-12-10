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

	// Deletion says whether retention may delete archived threads at all:
	// "off" (the default: nothing is deleted; verbatim memos may still be
	// prepared, no model calls are made), "verbatim" (only threads whose
	// whole transcript is their memo may be deleted) or "on" (summarised
	// threads too). After a change from off, nothing is deleted for 14
	// days. Risky: changed only by the owner in the config (update_config
	// approval), never from a client.
	Deletion string `json:"deletion,omitempty"`

	// MemoMaxCallsPerRun bounds the summariser's model calls in one
	// retention run (the start run, the daily run); a summary that needs
	// more continues at the next run from where it stopped. Unset or 0
	// means 200; at most 10000.
	MemoMaxCallsPerRun int `json:"memo_max_calls_per_run,omitempty"`

	// MemoDailyUSD caps what the owner's memo model calls may cost per UTC
	// day, checked before every call. Unset means 1.00; 0 turns the owner's
	// model memos off (archived threads past retention then stay, unless
	// their transcript is short enough to be its own memo). A member's
	// memos are charged to the member's own budget instead.
	MemoDailyUSD *float64 `json:"memo_daily_usd,omitempty"`

	// MemoModel is the model memos use; empty means the default model. It
	// must be priced, on a provider that only generates text (not the
	// claude-code provider).
	MemoModel string `json:"memo_model,omitempty"`
}

// Memo defaults.
const (
	DefaultMemoMaxCallsPerRun = 200
	DefaultMemoDailyUSD       = 1.0
)

// EffectiveMemoMaxCallsPerRun returns memo_max_calls_per_run or its default.
func (t ThreadsConfig) EffectiveMemoMaxCallsPerRun() int {
	if t.MemoMaxCallsPerRun <= 0 {
		return DefaultMemoMaxCallsPerRun
	}
	return t.MemoMaxCallsPerRun
}

// Deletion modes.
const (
	DeletionOff      = "off"
	DeletionVerbatim = "verbatim"
	DeletionOn       = "on"
)

// EffectiveDeletion returns the deletion mode ("off" when unset).
func (t ThreadsConfig) EffectiveDeletion() string {
	switch t.Deletion {
	case DeletionVerbatim, DeletionOn:
		return t.Deletion
	}
	return DeletionOff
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
	switch t.Deletion {
	case "", DeletionOff, DeletionVerbatim, DeletionOn:
	default:
		me.add("threads.deletion must be off, verbatim or on (got %q)", t.Deletion)
	}
	if t.MemoMaxCallsPerRun < 0 || t.MemoMaxCallsPerRun > 10000 {
		me.add("threads.memo_max_calls_per_run must be 0 (default 200) to 10000 (got %d)", t.MemoMaxCallsPerRun)
	}
	if t.MemoDailyUSD != nil && (*t.MemoDailyUSD < 0 || *t.MemoDailyUSD > 1000) {
		me.add("threads.memo_daily_usd must be 0 to 1000 (got %v)", *t.MemoDailyUSD)
	}
	if !validRetentionChoice(t.MemberMaxRetentionDays) {
		me.add("threads.member_max_retention_days must be one of 7, 30, 90, 180, 365 or 0 (no bound) (got %d)", t.MemberMaxRetentionDays)
	}
}
