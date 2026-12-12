package installinv

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestQuarantineRoundTrip(t *testing.T) {
	opts, base := synthetic(t)
	inst := filepath.Join(base, "inst")
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	rep, err := Build(opts, now)
	if err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, base)

	plan, err := PlanQuarantine(rep, nil, Stamp(now))
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Moves) == 0 {
		t.Fatal("no cruft selected")
	}
	for _, m := range plan.Moves {
		e := find(rep, m.From)
		if e == nil || e.Class != ClassCruft {
			t.Errorf("%s selected, entry %+v", m.From, e)
		}
		if !strings.Contains(m.To, string(filepath.Separator)+QuarantineDir+string(filepath.Separator)+"20260102T030405Z"+string(filepath.Separator)) {
			t.Errorf("destination %s", m.To)
		}
	}
	if after := snapshot(t, base); len(after) != len(before) {
		t.Fatal("planning changed the tree")
	}

	done, err := plan.Apply(rep, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range done.Moves {
		if m.Error != "" {
			t.Errorf("%s: %s", m.From, m.Error)
		}
		if _, err := os.Lstat(m.From); err == nil {
			t.Errorf("%s still there", m.From)
		}
		if _, err := os.Lstat(m.To); err != nil {
			t.Errorf("%s: %v", m.To, err)
		}
	}
	// Owned files stay.
	for _, p := range []string{"config.json", "gateway.db", "gateway.db-wal", "scripts/flush.sh"} {
		if _, err := os.Lstat(filepath.Join(inst, p)); err != nil {
			t.Errorf("%s moved: %v", p, err)
		}
	}

	// The next inventory reports the quarantine as one cruft entry and
	// never selects it again.
	rep2, err := Build(opts, now)
	if err != nil {
		t.Fatal(err)
	}
	q := find(rep2, filepath.Join(inst, QuarantineDir))
	if q == nil || q.Class != ClassCruft || q.Kind != quarantineKind {
		t.Fatalf("quarantine entry %+v", q)
	}
	plan2, err := PlanQuarantine(rep2, nil, "20260103T000000Z")
	if err != nil {
		t.Fatal(err)
	}
	// (A directory the first run emptied is a fair candidate.)
	for _, m := range plan2.Moves {
		if strings.Contains(m.From, QuarantineDir) || find(rep2, m.From).Kind != "" {
			t.Errorf("second run would move %s", m.From)
		}
	}

	manifests, err := FindManifests(opts.Roots, Stamp(now))
	if err != nil || len(manifests) == 0 {
		t.Fatalf("manifests %v %v", manifests, err)
	}
	for _, p := range manifests {
		moves, err := Restore(p, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range moves {
			if m.Error != "" {
				t.Errorf("restore %s: %s", m.From, m.Error)
			}
		}
	}
	after := snapshot(t, base)
	for p, v := range before {
		if strings.Contains(p, QuarantineDir) {
			continue
		}
		if got, ok := after[p]; !ok {
			t.Errorf("%s not restored", p)
		} else if got != v && !isDir(p) {
			t.Errorf("%s changed", p)
		}
	}
}

func TestQuarantineRefusals(t *testing.T) {
	opts, base := synthetic(t)
	inst := filepath.Join(base, "inst")
	rep, err := Build(opts, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PlanQuarantine(rep, []string{filepath.Join(inst, "nope")}, "s"); err == nil {
		t.Error("a path that is no entry should be an error")
	}
	plan, err := PlanQuarantine(rep, []string{
		filepath.Join(inst, "config.json"),         // owned
		filepath.Join(inst, "scripts", "flush.sh"), // referenced
		filepath.Join(inst, "env.sh"),              // unknown: allowed when named
	}, "s")
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Moves) != 1 || plan.Moves[0].From != filepath.Join(inst, "env.sh") || len(plan.Skips) != 2 {
		t.Errorf("moves %v skips %v", plan.Moves, plan.Skips)
	}

	// A manifest that names a path outside its run is refused.
	run := filepath.Join(inst, QuarantineDir, "s")
	if err := os.MkdirAll(run, 0o700); err != nil {
		t.Fatal(err)
	}
	bad := `{"stamp":"s","root":"install","root_path":"` + inst + `","moves":[{"from":"/etc/passwd","to":"` + run + `/x","rel":"../../etc/passwd"}]}`
	write(t, filepath.Join(run, ManifestName), bad)
	if _, err := Restore(filepath.Join(run, ManifestName), false); err == nil {
		t.Error("a manifest entry outside its root should be refused")
	}
}

func find(rep *Report, path string) *Entry {
	for i := range rep.Entries {
		if rep.Entries[i].Path == path {
			return &rep.Entries[i]
		}
	}
	return nil
}

func isDir(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.IsDir()
}
