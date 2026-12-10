package housekeeping

// BackupTaskNames are the scheduled backup tasks (Phase B): backup_create
// writes and verifies an archive, backup_rotate deletes old verified
// archives (policy report by default).
var BackupTaskNames = []string{"backup_create", "backup_rotate"}

// PruneTaskNames are the Phase B report-first prune tasks.
var PruneTaskNames = []string{"tokens_prune", "pairings_prune"}

// ConfigurableTaskNames are the task names maintenance.scheduler.tasks
// accepts. The existing CLI tasks are not configurable there.
func ConfigurableTaskNames() []string {
	out := append([]string(nil), PhaseATaskNames...)
	out = append(out, BackupTaskNames...)
	return append(out, PruneTaskNames...)
}
