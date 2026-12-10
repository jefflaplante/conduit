package config

import (
	"strings"
	"testing"
)

func TestThreadsConfig(t *testing.T) {
	if d := (ThreadsConfig{}).EffectiveArchiveRetentionDays(); d != 90 {
		t.Errorf("default = %d", d)
	}
	zero := 0
	if d := (ThreadsConfig{ArchiveRetentionDays: &zero}).EffectiveArchiveRetentionDays(); d != 0 {
		t.Errorf("forever = %d", d)
	}
	var me multiError
	validateThreads(&me, ThreadsConfig{})
	validateThreads(&me, ThreadsConfig{ArchiveRetentionDays: &zero, MemberMaxRetentionDays: 30})
	if me.hasErrors() {
		t.Fatalf("valid config refused: %v", me)
	}
	bad := 45
	validateThreads(&me, ThreadsConfig{ArchiveRetentionDays: &bad, MemberMaxRetentionDays: -1})
	if !me.hasErrors() {
		t.Fatal("invalid values accepted")
	}
}

func TestThreadsMemoConfig(t *testing.T) {
	var c ThreadsConfig
	if c.EffectiveMemoMaxCallsPerRun() != 200 || c.EffectiveMemoDailyUSD() != 1.0 {
		t.Fatal("memo defaults")
	}
	zero := 0.0
	c.MemoDailyUSD = &zero
	if c.EffectiveMemoDailyUSD() != 0 {
		t.Fatal("0 must turn owner model memos off")
	}
	var me multiError
	neg := -1.0
	validateThreads(&me, ThreadsConfig{MemoMaxCallsPerRun: -1, MemoDailyUSD: &neg})
	if len(me.errs) != 2 {
		t.Fatalf("errors = %v", me.errs)
	}
}

func TestThreadsDeletionMode(t *testing.T) {
	var c ThreadsConfig
	if c.EffectiveDeletion() != DeletionOff {
		t.Fatal("deletion must default to off")
	}
	c.Deletion = "on"
	if c.EffectiveDeletion() != DeletionOn {
		t.Fatal("on")
	}
	var me multiError
	validateThreads(&me, ThreadsConfig{Deletion: "yes"})
	if len(me.errs) != 1 {
		t.Fatalf("errors = %v", me.errs)
	}
	if r := KeyRisk([]string{"threads", "deletion"}); !strings.Contains(r, "deleted") {
		t.Fatalf("risk = %q", r)
	}
}

// threads.summary_review_days: default 7, 1 to 365 (review round 4, M4).
func TestThreadsSummaryReviewDays(t *testing.T) {
	var c ThreadsConfig
	if c.EffectiveSummaryReviewDays() != 7 {
		t.Fatal("default must be 7")
	}
	for _, d := range []int{0, -1, 366} {
		var me multiError
		validateThreads(&me, ThreadsConfig{SummaryReviewDays: &d})
		if len(me.errs) != 1 {
			t.Errorf("%d: errors = %v", d, me.errs)
		}
	}
	one := 1
	var me multiError
	validateThreads(&me, ThreadsConfig{SummaryReviewDays: &one})
	if len(me.errs) != 0 {
		t.Fatal(me.errs)
	}
	if r := KeyRisk([]string{"threads", "summary_review_days"}); !strings.Contains(r, "deleted") {
		t.Fatalf("risk = %q", r)
	}
}

// update_config may not change the deletion mode or the review, nor
// shorten the default retention; raising retention is allowed (M5).
func TestThreadDeletionChanged(t *testing.T) {
	days := func(d int) *int { return &d }
	base := &Config{Threads: ThreadsConfig{ArchiveRetentionDays: days(90)}}
	cases := []struct {
		name string
		next ThreadsConfig
		want bool
	}{
		{"same", ThreadsConfig{ArchiveRetentionDays: days(90)}, false},
		{"raise", ThreadsConfig{ArchiveRetentionDays: days(365)}, false},
		{"forever", ThreadsConfig{ArchiveRetentionDays: days(0)}, false},
		{"lower", ThreadsConfig{ArchiveRetentionDays: days(30)}, true},
		{"unset is 90", ThreadsConfig{}, false},
		{"deletion", ThreadsConfig{ArchiveRetentionDays: days(90), Deletion: "verbatim"}, true},
		{"review", ThreadsConfig{ArchiveRetentionDays: days(90), SummaryReviewDays: days(1)}, true},
		{"review default spelled", ThreadsConfig{ArchiveRetentionDays: days(90), SummaryReviewDays: days(7)}, false},
	}
	for _, c := range cases {
		if got := ThreadDeletionChanged(base, &Config{Threads: c.next}); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	from0 := &Config{Threads: ThreadsConfig{ArchiveRetentionDays: days(0)}}
	if !ThreadDeletionChanged(from0, &Config{Threads: ThreadsConfig{ArchiveRetentionDays: days(365)}}) {
		t.Error("forever to 365 is shorter")
	}
	for _, p := range [][]string{{"threads", "deletion"}, {"Threads", "Summary_Review_Days"}} {
		if !IsThreadDeletionKey(p) {
			t.Errorf("%v not refused", p)
		}
	}
	if IsThreadDeletionKey([]string{"threads", "archive_retention_days"}) {
		t.Error("retention key refused outright")
	}
}
