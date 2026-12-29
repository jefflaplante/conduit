package maintenance

import (
	"context"
	"time"

	"conduit/internal/housekeeping"
)

// The gateway's own housekeeping tasks (they need its in-memory state: the
// media store, the surface hub, the REM cycle). The gateway registers the
// real tasks with these specs; the CLI registers GatewayTaskStubs so its
// report lists them with their history. Before Phase B the first two ran
// as an untracked daily timer and REM as an LLM cron turn; they keep
// policy "on" (housekeeping.InheritedDestructive), so an untouched install
// deletes what it deleted before and nothing more.

// Gateway task names.
const (
	TaskSurfaceSessionsPrune = "surface_sessions_prune"
	TaskMediaSweep           = "media_sweep"
	TaskUploadsSweep         = "uploads_sweep"
	TaskREMCycle             = "rem_cycle"
	TaskListActionsRetention = "list_actions_retention"
	TaskCameraDetections     = "camera_detections_retention"
)

// REMTimeout bounds one REM cycle (longer than the 10-minute default task
// timeout: REM reads and rewrites the whole brain).
const REMTimeout = 30 * time.Minute

// GatewaySweepTasks are the daily sweeps the gateway runs whether or not
// the scheduler is on (in this order).
var GatewaySweepTasks = []string{TaskSurfaceSessionsPrune, TaskMediaSweep, TaskUploadsSweep, TaskListActionsRetention, TaskCameraDetections}

// GatewayTaskSpecs returns the specs, in run order.
func GatewayTaskSpecs() []housekeeping.Spec {
	day := 24 * time.Hour
	return []housekeeping.Spec{
		{Name: TaskSurfaceSessionsPrune, Description: "Delete saved session surfaces (canvas and pinned widgets) unchanged for 30 days",
			Touches: []string{"gateway.db surface_sessions"}, Destructive: true, DryRun: true, Every: day,
			Policy: housekeeping.PolicyOn, Host: housekeeping.HostGateway},
		{Name: TaskMediaSweep, Description: "Delete stored images older than 7 days that no saved surface, home tile, member home or chat message refers to",
			Touches: []string{"<data_dir>/media", "gateway.db media_owner"}, Destructive: true, DryRun: true, Every: day,
			Policy: housekeeping.PolicyOn, Host: housekeeping.HostGateway},
		{Name: TaskUploadsSweep, Description: "Delete workspace upload copies older than 90 days whose image is no longer stored or referred to and that no message names (weekly: it scans every message)",
			Touches: []string{"<workspace>/uploads"}, Destructive: true, DryRun: true, Every: 7 * day,
			Policy: housekeeping.PolicyReport, Host: housekeeping.HostGateway},
		{Name: TaskListActionsRetention, Description: "Delete finished list row actions (surface_item_actions: done, failed or cancelled; ids only) older than 7 days",
			Touches: []string{"gateway.db surface_item_actions"}, Destructive: true, DryRun: true, Every: day,
			Policy: housekeeping.PolicyReport, Host: housekeeping.HostGateway},
		{Name: TaskCameraDetections, Description: "Delete camera detections and their stills older than cameras.detection_days (30), and the oldest stills over cameras.stills_mb (1024)",
			Touches: []string{"gateway.db camera_detections", "gateway.db camera_watch", "<data_dir>/camera-stills"}, Destructive: true, DryRun: true, Every: day,
			Policy: housekeeping.PolicyOn, Host: housekeeping.HostGateway},
		{Name: TaskREMCycle, Description: "The owner's brain REM cycle (triage, reflect, consolidate, prune, integrate, groom), run when the REM cron job fires; deterministic, no model call",
			Touches: []string{"brain.db (archive, consolidate, expired entries)", "workspace REM log"}, Destructive: true, DryRun: true, Every: day,
			Policy: housekeeping.PolicyOn, Host: housekeeping.HostGateway, Manual: true, Timeout: REMTimeout},
	}
}

// GatewayTaskStubs are the gateway tasks as the CLI registers them: listed
// in its report, never run there (other-host tasks are skipped and refused).
func GatewayTaskStubs() []housekeeping.Task {
	var out []housekeeping.Task
	for _, s := range GatewayTaskSpecs() {
		out = append(out, &housekeeping.FuncTask{S: s, F: func(context.Context, bool) housekeeping.Result {
			return housekeeping.Result{OK: false, Summary: "runs only in the gateway"}
		}})
	}
	return out
}
