package rem

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"time"

	"conduit/internal/brain"
)

// REMConfig holds configuration for the REM sleep cycle
type REMConfig struct {
	PruneAgeDays         int
	SalienceDecayRate    float64
	ConsolidateThreshold float64 // Salience threshold for WM→LTM promotion (default 0.6)
	IntegrationDay       int     // 0 = Sunday
	GroomWithLLM         bool
	LogPath              string // Relative to WorkspaceDir if not absolute
	WorkspaceDir         string // Absolute path to workspace root (e.g. /path/to/workspace)
	MaxLTMEntries        int    // When LTM count is below this, skip pruning/decay (default 10000)

	// NoFiles is for a brain with no workspace of its own (a household
	// member's): no daily log is read and no fact's source is looked up on
	// disk, so nothing outside the database is touched.
	NoFiles bool
	// Admit, when set, is asked before the cycle writes a fact the brain
	// does not hold yet or changes one; an error skips that fact.
	Admit func(ctx context.Context, key, value string) error
}

// admits asks Admit.
func (r *REMCycle) admits(ctx context.Context, key, value string) bool {
	return r.config.Admit == nil || r.config.Admit(ctx, key, value) == nil
}

// REMCycle orchestrates offline memory consolidation
type REMCycle struct {
	brain  *brain.Brain
	config REMConfig
	db     *sql.DB // direct DB access for archive/relationships
}

// NewREMCycle creates a new REM cycle orchestrator
func NewREMCycle(b *brain.Brain, db *sql.DB, config REMConfig) *REMCycle {
	return &REMCycle{
		brain:  b,
		config: config,
		db:     db,
	}
}

// Run executes the full REM cycle and returns a report.
//
// A non-empty phases slice signals an explicit caller-driven invocation
// (e.g. "run integrate now"); an empty slice is the default cron sweep. The
// distinction matters for phases like integration that have a weekday gate
// in the auto path but should fire immediately when explicitly requested.
func (r *REMCycle) Run(ctx context.Context, phases []string, dryRun bool) (*REMReport, error) {
	manual := len(phases) > 0
	if len(phases) == 0 {
		phases = []string{"triage", "reflect", "consolidation", "pruning", "integration", "grooming"}
	}

	report := &REMReport{
		Date:   time.Now(),
		DryRun: dryRun,
	}

	// Execute requested phases in order
	for _, phase := range phases {
		select {
		case <-ctx.Done():
			return report, ctx.Err()
		default:
		}

		var err error
		switch phase {
		case "triage":
			report.Triage, err = r.runTriage(ctx, dryRun)
		case "reflect":
			report.Reflect, err = r.runReflect(ctx, dryRun)
		case "consolidation":
			report.Consolidation, err = r.runConsolidation(ctx, dryRun)
		case "pruning":
			report.Pruning, err = r.runPruning(ctx, dryRun)
		case "integration":
			report.Integration, err = r.runIntegration(ctx, dryRun, manual)
		case "grooming":
			report.Grooming, err = r.runGrooming(ctx, dryRun)
		default:
			return report, fmt.Errorf("unknown phase: %s", phase)
		}

		if err != nil {
			return report, fmt.Errorf("phase %s failed: %w", phase, err)
		}
	}

	// Write log if configured
	if r.config.LogPath != "" && !dryRun {
		logPath := r.resolvePath(r.config.LogPath)
		if err := report.WriteLog(logPath); err != nil {
			return report, fmt.Errorf("failed to write log: %w", err)
		}
	}

	return report, nil
}

// Individual phase methods delegate to the full implementations in their respective files.

func (r *REMCycle) runTriage(ctx context.Context, dryRun bool) (*TriageResult, error) {
	return r.Triage(ctx, dryRun)
}

func (r *REMCycle) runReflect(ctx context.Context, dryRun bool) (*ReflectResult, error) {
	return r.Reflect(ctx, dryRun)
}

func (r *REMCycle) runConsolidation(ctx context.Context, dryRun bool) (*ConsolidationResult, error) {
	return r.Consolidate(ctx, dryRun)
}

func (r *REMCycle) runPruning(ctx context.Context, dryRun bool) (*PruneResult, error) {
	return r.Prune(ctx, dryRun)
}

func (r *REMCycle) runIntegration(ctx context.Context, dryRun, manual bool) (*IntegrationResult, error) {
	return r.Integrate(ctx, dryRun, manual)
}

func (r *REMCycle) runGrooming(ctx context.Context, dryRun bool) (*GroomResult, error) {
	return r.Groom(ctx, dryRun)
}

// peakSalienceSQL is the SQL expression REM compares against its absolute
// salience thresholds: base salience + recency weight, i.e. the value a row
// has at the moment it is accessed. brain_ltm.salience stores base salience
// only (conduit-31jg.53); before that it stored exactly this peak value, so
// REM thresholds keep their historical meaning.
func (r *REMCycle) peakSalienceSQL() string {
	if r.brain == nil {
		return "salience"
	}
	return r.brain.PeakSalienceSQL()
}

// recencyWeight is the gap between stored base salience and peak salience.
func (r *REMCycle) recencyWeight() float64 {
	if r.brain == nil {
		return 0
	}
	return r.brain.RecencyWeight()
}

// resolvePath resolves a path against WorkspaceDir if it's not absolute.
func (r *REMCycle) resolvePath(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	if r.config.WorkspaceDir != "" {
		return filepath.Join(r.config.WorkspaceDir, p)
	}
	return p
}
