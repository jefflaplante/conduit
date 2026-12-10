package config

import "strings"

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
	// days; after a change to on, no summarised thread for 14 days. The
	// owner's alone: update_config refuses it (edit the file, then
	// `conduit config accept`), and no client can set it.
	Deletion string `json:"deletion,omitempty"`

	// SummaryReviewDays is how long a summary memo is ready before its
	// thread may be deleted, so the owner can read it first (verbatim
	// memos, which hold every user and assistant message, are exempt).
	// Unset means 7; at least 1, at most 365. Refused by update_config.
	SummaryReviewDays *int `json:"summary_review_days,omitempty"`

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
	DefaultSummaryReviewDays  = 7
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

// EffectiveSummaryReviewDays returns summary_review_days or its default.
func (t ThreadsConfig) EffectiveSummaryReviewDays() int {
	if t.SummaryReviewDays == nil {
		return DefaultSummaryReviewDays
	}
	return *t.SummaryReviewDays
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
	if t.SummaryReviewDays != nil && (*t.SummaryReviewDays < 1 || *t.SummaryReviewDays > 365) {
		me.add("threads.summary_review_days must be 1 to 365 (got %d)", *t.SummaryReviewDays)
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

// IsThreadDeletionKey reports whether a config key path is
// threads.deletion or threads.summary_review_days (update_config refuses
// them outright: the owner edits the file and runs `conduit config
// accept`).
func IsThreadDeletionKey(path []string) bool {
	return len(path) > 1 && strings.EqualFold(path[0], "threads") &&
		(strings.EqualFold(path[1], "deletion") || strings.EqualFold(path[1], "summary_review_days"))
}

// ThreadDeletionChanged reports whether next, compared with old, changes
// the deletion mode or the summary review, or shortens the default
// archive retention (raising it is allowed).
func ThreadDeletionChanged(old, next *Config) bool {
	if old == nil || next == nil {
		return old != next
	}
	o, n := old.Threads, next.Threads
	return o.EffectiveDeletion() != n.EffectiveDeletion() ||
		o.EffectiveSummaryReviewDays() != n.EffectiveSummaryReviewDays() ||
		retentionRank(n.EffectiveArchiveRetentionDays()) < retentionRank(o.EffectiveArchiveRetentionDays())
}

// retentionRank orders retention days with 0 (forever) longest.
func retentionRank(d int) int {
	if d == 0 {
		return 1 << 30
	}
	return d
}
