package housekeeping

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestArchiveName_RoundTrip(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	name := ArchiveName(at)
	if name != "conduit-backup-20260102T030405Z.tar.gz" {
		t.Fatalf("name = %q", name)
	}
	got, ok := ParseArchiveName(name)
	if !ok || !got.Equal(at) {
		t.Fatalf("parse = %v %v", got, ok)
	}
	for _, bad := range []string{
		"conduit-backup-old.tar.gz",
		"conduit-backup-20260102T030405Z.tar.gz.1",
		"conduit-backup-20260102T030405Z.tar.gz.sha256",
		"conduit-backup-2026-01-02.tar.gz",
		"conduit-backup-20261302T030405Z.tar.gz",
		"x-conduit-backup-20260102T030405Z.tar.gz",
		"gateway.db.backup.20260102",
	} {
		if _, ok := ParseArchiveName(bad); ok {
			t.Errorf("%q parsed as an archive", bad)
		}
	}
}

func mkArchives(n int, start time.Time, step time.Duration) []Archive {
	var out []Archive
	for i := 0; i < n; i++ {
		ts := start.Add(-time.Duration(i) * step)
		out = append(out, Archive{Path: ArchiveName(ts), Time: ts, Size: 100, Verified: true})
	}
	return out
}

func TestPlanArchiveRotation_GFS(t *testing.T) {
	now := time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC)
	// One archive a day for 400 days.
	all := mkArchives(400, now, 24*time.Hour)
	kept, removed := PlanArchiveRotation(all, DefaultRotationPolicy())
	if len(kept)+len(removed) != 400 {
		t.Fatalf("lost archives: %d + %d", len(kept), len(removed))
	}
	// 7 daily + up to 4 weekly + up to 6 monthly, overlapping: at most 17.
	if len(kept) < 7 || len(kept) > 17 {
		t.Fatalf("kept %d", len(kept))
	}
	if kept[0].Path != all[0].Path {
		t.Fatalf("newest not kept")
	}
	oldestKept := kept[len(kept)-1].Time
	if now.Sub(oldestKept) < 120*24*time.Hour {
		t.Errorf("monthly tier too short: oldest kept %v", oldestKept)
	}
	if now.Sub(oldestKept) > 200*24*time.Hour {
		t.Errorf("kept too far back: %v", oldestKept)
	}
}

func TestPlanArchiveRotation_NeverUnverifiedNeverNewestVerified(t *testing.T) {
	now := time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC)
	all := mkArchives(30, now, 24*time.Hour)
	all[0].Verified = false // newest failed verification
	all[29].Verified = false
	kept, removed := PlanArchiveRotation(all, RotationPolicy{KeepDaily: 1, MaxTotalBytes: 1})
	for _, a := range removed {
		if !a.Verified {
			t.Fatalf("unverified archive removed: %s", a.Path)
		}
	}
	has := map[string]bool{}
	for _, a := range kept {
		has[a.Path] = true
	}
	if !has[all[0].Path] || !has[all[29].Path] || !has[all[1].Path] {
		t.Fatalf("newest verified or an unverified archive removed: %v", kept)
	}
}

// Unverified junk never counts toward max_total_gb: its bytes are kept and
// reported, and good archives are not deleted to make room for it.
func TestPlanArchiveRotation_JunkDoesNotCount(t *testing.T) {
	now := time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC)
	all := mkArchives(3, now, 24*time.Hour) // 100 bytes each, verified
	junk := Archive{Path: ArchiveName(now.Add(-time.Hour)), Time: now.Add(-time.Hour), Size: 1 << 40}
	all = append(all, junk)
	kept, removed := PlanArchiveRotation(all, RotationPolicy{KeepDaily: 7, MaxTotalBytes: 250})
	if len(removed) != 1 || removed[0].Path != all[2].Path {
		t.Fatalf("removed %v (only the oldest verified should go to fit 250 bytes)", removed)
	}
	if len(kept) != 3 {
		t.Fatalf("kept %v", kept)
	}
}

func TestPlanArchiveRotation_MaxTotal(t *testing.T) {
	now := time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC)
	all := mkArchives(7, now, 24*time.Hour)
	kept, removed := PlanArchiveRotation(all, RotationPolicy{KeepDaily: 7, MaxTotalBytes: 350})
	if len(kept) != 3 || len(removed) != 4 {
		t.Fatalf("kept %d removed %d", len(kept), len(removed))
	}
	if removed[len(removed)-1].Path != all[6].Path {
		t.Fatalf("oldest should go first")
	}
}

func TestListArchives_AndVerify(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 3, 0, 0, 0, time.UTC)
	a := filepath.Join(dir, ArchiveName(now))
	b := filepath.Join(dir, ArchiveName(now.Add(-24*time.Hour)))
	for _, p := range []string{a, b, filepath.Join(dir, "conduit-backup-manual.tar.gz"), filepath.Join(dir, "notes.txt")} {
		if err := os.WriteFile(p, []byte("data "+p), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sum, err := FileSHA256(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := MarkVerified(a, sum); err != nil {
		t.Fatal(err)
	}
	list, err := ListArchives(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Path != a || !list[0].Verified || list[1].Verified {
		t.Fatalf("list = %+v", list)
	}
	if err := CheckVerified(a); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckVerified(a); err == nil {
		t.Fatal("tampered archive passed")
	}
	if st, _ := os.Stat(a + VerifiedSuffix); st.Mode().Perm() != 0o600 {
		t.Fatalf("sidecar mode %v", st.Mode().Perm())
	}
}

func TestInspectArchives_Modes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "b")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	p := filepath.Join(dir, ArchiveName(now))
	if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	info := InspectArchives(dir, 24*time.Hour, now)
	if info.Count != 1 || info.Unverified != 1 || len(info.ModeProblems) != 2 || info.NewestVerified != nil {
		t.Fatalf("info = %+v", info)
	}
	// A future-dated archive is flagged and never the "newest verified".
	future := filepath.Join(dir, ArchiveName(now.Add(48*time.Hour)))
	if err := os.WriteFile(future, []byte("y"), 0o600); err != nil {
		t.Fatal(err)
	}
	sum, _ := FileSHA256(future)
	if err := MarkVerified(future, sum); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ArchiveName(now.Add(-time.Hour))+FailedSuffix), []byte("z"), 0o600); err != nil {
		t.Fatal(err)
	}
	info = InspectArchives(dir, 24*time.Hour, now)
	if info.Future != 1 || info.NewestVerified != nil || info.Failed != 1 {
		t.Fatalf("future/failed: %+v", info)
	}
	codes := map[string]bool{}
	for _, w := range judgeArchives(info, now) {
		codes[w.Code] = true
	}
	if !codes["backup_clock"] || !codes["backup_failed"] {
		t.Fatalf("warnings %v", codes)
	}
}

func TestJudgeArchives_Age(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	codes := func(a *ArchiveInfo) map[string]string {
		out := map[string]string{}
		for _, w := range judgeArchives(a, now) {
			out[w.Code] = w.Severity
		}
		return out
	}
	if got := codes(nil); len(got) != 0 {
		t.Fatalf("disabled backups warned: %v", got)
	}
	if got := codes(&ArchiveInfo{Dir: "/x", Every: 24 * time.Hour}); got["backup_missing"] != SevWarn {
		t.Fatalf("missing: %v", got)
	}
	at := func(h int) *time.Time { v := now.Add(-time.Duration(h) * time.Hour); return &v }
	if got := codes(&ArchiveInfo{Every: 24 * time.Hour, NewestVerified: at(30)}); len(got) != 0 {
		t.Fatalf("fresh: %v", got)
	}
	if got := codes(&ArchiveInfo{Every: 24 * time.Hour, NewestVerified: at(50)}); got["backup_old"] != SevWarn {
		t.Fatalf("2x: %v", got)
	}
	if got := codes(&ArchiveInfo{Every: 24 * time.Hour, NewestVerified: at(100)}); got["backup_old"] != SevCrit {
		t.Fatalf("4x: %v", got)
	}
	if got := codes(&ArchiveInfo{Every: 24 * time.Hour, NewestVerified: at(1), Unverified: 1, ModeProblems: []string{"d"}}); got["backup_unverified"] == "" || got["backup_mode"] == "" {
		t.Fatalf("unverified/mode: %v", got)
	}
}

func TestAuditFiles_RetentionWarning(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(dir, "policy-decisions.jsonl")
	line := func(at time.Time) []byte {
		return []byte(`{"time":"` + at.Format(time.RFC3339) + `","tool":"x"}` + "\n")
	}
	// At the cap (2 generations) with the oldest entry 10 days old.
	for i, age := range []int{10, 5, 1} {
		p := path
		if i < 2 {
			p = path + "." + strconv.Itoa(2-i)
		}
		if err := os.WriteFile(p, line(now.Add(-time.Duration(age)*24*time.Hour)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files := InspectAuditFiles([]AuditFileSpec{{Name: "policy-decisions", Path: path, Generations: 2}}, now)
	if len(files) != 1 || !files[0].AtCap || files[0].OldestAgeDays != 10 || files[0].Files != 3 {
		t.Fatalf("files = %+v", files)
	}
	if w := judgeAuditFiles(files, now); len(w) != 1 || w[0].Code != "audit_retention_short" {
		t.Fatalf("warnings = %v", w)
	}
	// Below the cap: no warning, whatever the age.
	files = InspectAuditFiles([]AuditFileSpec{{Name: "policy-decisions", Path: path, Generations: 5}}, now)
	if w := judgeAuditFiles(files, now); len(w) != 0 {
		t.Fatalf("below cap warned: %v", w)
	}
}
