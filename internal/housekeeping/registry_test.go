package housekeeping

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestValidate_Rules(t *testing.T) {
	ok := Spec{Name: "db_optimize", Description: "d", Policy: PolicyOn, DryRun: true}
	if err := Validate(ok); err != nil {
		t.Fatalf("valid spec refused: %v", err)
	}
	cases := []struct {
		name string
		mut  func(*Spec)
		want string
	}{
		{"bad name", func(s *Spec) { s.Name = "DB-Optimize" }, "lower_snake"},
		{"no description", func(s *Spec) { s.Description = "" }, "no description"},
		{"bad policy", func(s *Spec) { s.Policy = "maybe" }, "policy"},
		{"negative interval", func(s *Spec) { s.Every = -time.Second }, "negative"},
		{"destructive without dry run", func(s *Spec) { s.Destructive, s.DryRun, s.Policy = true, false, PolicyReport }, "dry run"},
		{"new destructive on by default", func(s *Spec) { s.Destructive = true }, "report or off"},
		{"model calls without cap", func(s *Spec) { s.ModelCalls = true }, "cost cap"},
	}
	for _, c := range cases {
		s := ok
		c.mut(&s)
		err := Validate(s)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
	}
	legacy := ok
	legacy.Destructive, legacy.Legacy = true, true
	if err := Validate(legacy); err == nil || !strings.Contains(err.Error(), "cannot be Legacy") {
		t.Errorf("Legacy accepted for %s: %v", legacy.Name, err)
	}
	for _, name := range LegacyTaskNames {
		legacy.Name = name
		if err := Validate(legacy); err != nil {
			t.Errorf("legacy destructive task %s refused: %v", name, err)
		}
	}
	capped := ok
	capped.ModelCalls, capped.CostCapUSD = true, 0.25
	if err := Validate(capped); err != nil {
		t.Errorf("capped model task refused: %v", err)
	}
}

func TestRegistry_OrderAndDuplicates(t *testing.T) {
	r := NewRegistry()
	for _, n := range []string{"b_task", "a_task"} {
		if err := r.Register(newTestTask(n, 0)); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Register(newTestTask("a_task", 0)); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("duplicate: %v", err)
	}
	if got := strings.Join(r.Names(), ","); got != "b_task,a_task" {
		t.Fatalf("order = %s", got)
	}
	if _, ok := r.Get("a_task"); !ok {
		t.Fatal("Get a_task")
	}
}

func TestEffective_Overrides(t *testing.T) {
	yes, no := true, false
	s := Spec{Name: "x_task", Every: time.Hour, Policy: PolicyOn}
	if got := Effective(s, Override{Every: 2 * time.Hour}); got.Every != 2*time.Hour || got.Policy != PolicyOn {
		t.Fatalf("every override: %+v", got)
	}
	if got := Effective(s, Override{Enabled: &no}); got.Policy != PolicyOff {
		t.Fatalf("disable: %+v", got)
	}
	off := Spec{Name: "y_task", Policy: PolicyOff}
	if got := Effective(off, Override{Enabled: &yes}); got.Policy != PolicyOn {
		t.Fatalf("enable: %+v", got)
	}
	if got := Effective(Spec{Name: "p", Policy: PolicyReport, Destructive: true}, Override{Policy: PolicyOn}); got.Policy != PolicyOn {
		t.Fatalf("policy override: %+v", got)
	}
	if got := Effective(Spec{Name: "session_cleanup", Policy: PolicyOn, Legacy: true}, Override{Policy: PolicyOff}); got.Policy != PolicyOn {
		t.Fatalf("policy override applied to a legacy task: %+v", got)
	}
	// Enabling a destructive task never makes it delete: report only.
	d := Spec{Name: "z_task", Policy: PolicyOff, Destructive: true, DryRun: true}
	if got := Effective(d, Override{Enabled: &yes}); got.Policy != PolicyReport {
		t.Fatalf("enable destructive: %+v", got)
	}
}

func TestPhaseATasks_AreNonDestructiveAndValid(t *testing.T) {
	r := NewRegistry()
	care := &DBCare{Targets: func() []DBTarget { return nil }}
	if err := RegisterPhaseA(r, care, &Collector{}); err != nil {
		t.Fatal(err)
	}
	want := strings.Join(PhaseATaskNames, ",")
	if want != "inventory,db_optimize,fts_optimize,db_integrity" {
		t.Fatalf("PhaseATaskNames = %s", want)
	}
	if got := strings.Join(r.Names(), ","); got != want {
		t.Fatalf("phase A order = %s, want %s", got, want)
	}
	for _, task := range r.Tasks() {
		s := task.Spec()
		if s.Destructive || s.ModelCalls || s.Legacy || s.Policy != PolicyOn || s.Every <= 0 {
			t.Errorf("%s: phase A tasks must be non-destructive, model-free, scheduled and on: %+v", s.Name, s)
		}
	}
}
