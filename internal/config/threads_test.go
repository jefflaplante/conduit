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
