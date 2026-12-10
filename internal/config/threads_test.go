package config

import "testing"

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
