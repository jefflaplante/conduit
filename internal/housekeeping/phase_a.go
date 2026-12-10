package housekeeping

import (
	"context"

	"conduit/internal/hoststat"
)

// FuncTask adapts a function to Task (the CLI wraps its existing
// maintenance tasks this way).
type FuncTask struct {
	S Spec
	F func(ctx context.Context, dryRun bool) Result
}

func (t *FuncTask) Spec() Spec                                  { return t.S }
func (t *FuncTask) Run(ctx context.Context, dryRun bool) Result { return t.F(ctx, dryRun) }

// PhaseATaskNames are the tasks RegisterPhaseA registers, in order: the
// names config maintenance.scheduler.tasks may name.
var PhaseATaskNames = []string{"inventory", "db_optimize", "fts_optimize", "db_integrity"}

// RegisterPhaseA registers the non-destructive tasks in their run order:
// inventory first (so a report sees sizes before optimisation), then
// db_optimize, fts_optimize and db_integrity.
func RegisterPhaseA(reg *Registry, care *DBCare, coll *Collector) error {
	for _, t := range []Task{
		&InventoryTask{Collector: coll},
		&OptimizeTask{Care: care},
		&FTSOptimizeTask{Care: care},
		&IntegrityTask{Care: care},
	} {
		if err := reg.Register(t); err != nil {
			return err
		}
	}
	return nil
}

// DiskOf reads the filesystem holding path.
func DiskOf(path string) Disk {
	st := hoststat.Read(path)
	d := Disk{Path: st.DiskPath, TotalBytes: st.DiskTotalBytes, FreeBytes: st.DiskFreeBytes}
	if d.TotalBytes > 0 {
		d.FreePct = float64(d.FreeBytes) * 100 / float64(d.TotalBytes)
	}
	return d
}
