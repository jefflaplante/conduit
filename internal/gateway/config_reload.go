package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"conduit/internal/ai"
	"conduit/internal/approval"
	"conduit/internal/config"
	"conduit/internal/monitoring"
	"conduit/internal/settings"
	toolstypes "conduit/internal/tools/types"
)

// Live config reload for the Gateway tool's update_config (conduit-rmho).
//
// Flow: the patch (merge-patch style, see config.FlattenPatch) is applied to
// the raw config.json document — never to the expanded Config struct, which
// holds secrets — and the edited document goes through config.Parse, i.e.
// the exact startup pipeline including Validate. Nothing changes unless it
// passes. Each changed key is then classified:
//
//   - live: applied to the running gateway at once —
//     ai.providers.<name>.* for an existing, non-claude-code provider
//     (instance rebuilt, throttle limits and pricing rebuilt),
//     ai.providers.<name>.routable for ANY existing provider (metadata
//     swap only, no-anthropic-routing),
//     ai.model_aliases,
//     ai.pricing_overrides (and the deprecated
//     ai.smart_routing.pricing_overrides), ai.call_log.* and
//     ai.subagent_default_model;
//   - requires_restart: everything else. It is saved to the file and takes
//     effect at the next restart; the result says so instead of pretending
//     it applied.
//
// Apply is two-phase: everything that can fail (validation, building the
// new provider instances, writing the file) happens before anything is
// swapped in, so a failed update leaves both the file and the running
// gateway unchanged. Updates are serialized by configReloader.mu.
//
// Approval is NOT done here; the Gateway tool gates every model-originated
// update_config through the human approval primitive (see
// internal/tools/core/gateway_config.go).

// configReloader holds the live-reload state of a Gateway.
type configReloader struct {
	mu   sync.Mutex // serializes plan/apply and guards path
	path string     // config file the gateway was loaded from; "" = reload unavailable
	// live is the effective config after live updates; nil = g.config.
	live atomic.Pointer[config.Config]
	// metrics counts plans and applies by outcome (conduit-2qes).
	metrics monitoring.ConfigUpdateMetrics
	// beforePersist, if set, runs just before the file is replaced (tests).
	beforePersist func()
	// settingsRev and settingsRows are the runtime settings (gateway.db)
	// the running config was last built from (settings_runtime.go).
	settingsRev  int64
	settingsRows map[string]string
}

// configRejectedError marks an update rejected because the patch itself is
// invalid (malformed, literal secret, fails validation), as opposed to an
// I/O or build failure. It only classifies; the message is unchanged.
type configRejectedError struct{ err error }

func (e *configRejectedError) Error() string { return e.err.Error() }
func (e *configRejectedError) Unwrap() error { return e.err }

func rejectInvalid(err error) error { return &configRejectedError{err: err} }

// configUpdateOutcome classifies a failed plan or apply for the metrics.
func configUpdateOutcome(err error) monitoring.ConfigUpdateOutcome {
	var rej *configRejectedError
	switch {
	case errors.As(err, &rej):
		return monitoring.ConfigUpdateRejectedInvalid
	case errors.Is(err, config.ErrConfigChangedOnDisk):
		return monitoring.ConfigUpdateRejectedConflict
	default:
		return monitoring.ConfigUpdateFailed
	}
}

// appliedOutcome classifies a successful apply for the metrics.
func appliedOutcome(res *toolstypes.ConfigUpdateResult) monitoring.ConfigUpdateOutcome {
	switch {
	case len(res.Changes) == 0:
		return monitoring.ConfigUpdateUnchanged
	case len(res.RestartKeys()) > 0:
		return monitoring.ConfigUpdateAppliedRestartRequired
	default:
		return monitoring.ConfigUpdateAppliedLive
	}
}

// ConfigUpdateMetrics returns the update_config counters (conduit-2qes).
func (g *Gateway) ConfigUpdateMetrics() monitoring.ConfigUpdateSnapshot {
	return g.reload.metrics.Snapshot()
}

// recordConfigApproval counts a denied or expired update_config approval.
// Approved ones are counted by the apply they trigger.
func (g *Gateway) recordConfigApproval(r approval.Resolution) {
	if r.Action.Kind != toolstypes.ConfigUpdateApprovalKind {
		return
	}
	switch r.Decision {
	case approval.DecisionDenied:
		g.reload.metrics.Record(monitoring.ConfigUpdateApprovalDenied)
	case approval.DecisionExpired:
		g.reload.metrics.Record(monitoring.ConfigUpdateApprovalExpired)
	}
}

// errConfigReloadUnavailable is returned when the gateway does not know its
// config file (tests, embedded use).
var errConfigReloadUnavailable = errors.New("config update unavailable: the gateway was not started from a config file")

// SetConfigPath records the config file the gateway was loaded from; it
// enables update_config (conduit-rmho). It also protects the file and its
// approval records from the Write, Edit and Bash tools (config_snapshot.go).
// The server checks the file against the approved snapshot before it builds
// the gateway (config.VerifyApproved).
func (g *Gateway) SetConfigPath(path string) {
	g.reload.mu.Lock()
	defer g.reload.mu.Unlock()
	g.reload.path = path
	if path == "" {
		return
	}
	protectConfigFiles(path, approvedStateDir(g.currentConfig().DataDir))
}

// currentConfig returns the effective configuration: the startup config
// with every live update applied. Callers must treat it as read-only; an
// update swaps in a new *Config instead of mutating the current one.
func (g *Gateway) currentConfig() *config.Config {
	if c := g.reload.live.Load(); c != nil {
		return c
	}
	return g.config
}

// liveKind records which live subsystems a plan touches.
type liveKind struct {
	providers map[string]bool
	// routable: providers whose ai.providers.<name>.routable changed
	// (metadata-only swap, any provider type). no-anthropic-routing
	routable map[string]bool
	// aliases: ai.model_aliases changed (looked up at every use; the
	// prompt's list is rebuilt).
	aliases       bool
	pricing       bool
	callLog       bool
	subagentModel bool
	// toolPolicy: the class table, default or recipient lists changed
	// (runtime settings; the engine's table is swapped).
	toolPolicy bool
	// agentHeartbeat: a field of agent_heartbeat that the agent heartbeat
	// job mirrors changed (alert_targets, interval_minutes, model). Applied
	// by reconciling the running job in place.
	agentHeartbeat bool
}

func (k liveKind) any() bool {
	return len(k.providers) > 0 || len(k.routable) > 0 || k.aliases || k.pricing || k.callLog || k.subagentModel || k.toolPolicy || k.agentHeartbeat
}

// configPlan is a validated, not yet applied update.
type configPlan struct {
	result    *toolstypes.ConfigUpdateResult
	path      string
	oldData   []byte
	newData   []byte
	candidate *config.Config
	live      liveKind
	// fileChanged: the config file is rewritten (newData). dbChanges go to
	// the settings table instead.
	fileChanged bool
	dbChanges   []settings.Change
}

// PlanConfigUpdate validates patch and classifies its changes without
// changing anything (types.ConfigUpdater).
func (g *Gateway) PlanConfigUpdate(ctx context.Context, patch map[string]interface{}) (*toolstypes.ConfigUpdateResult, error) {
	g.reload.mu.Lock()
	defer g.reload.mu.Unlock()
	plan, err := g.planConfigUpdate(ctx, patch)
	if err != nil {
		g.reload.metrics.Record(configUpdateOutcome(err))
		return nil, err
	}
	if len(plan.result.Changes) == 0 {
		g.reload.metrics.Record(monitoring.ConfigUpdateUnchanged)
	} else {
		g.reload.metrics.Record(monitoring.ConfigUpdatePlanned)
	}
	o, _ := approval.OriginFrom(ctx)
	g.log().Info("config update planned", "component", "config_reload",
		"live_keys", plan.result.LiveKeys(), "restart_keys", plan.result.RestartKeys(),
		"security_keys", plan.result.SecurityKeys(), "session", o.SessionKey, "source", o.Source)
	return plan.result, nil
}

// UpdateConfiguration applies patch (types.GatewayService). It performs no
// approval; the Gateway tool uses PlanConfigUpdate + human approval +
// ApplyConfigUpdate instead.
func (g *Gateway) UpdateConfiguration(ctx context.Context, patch map[string]interface{}) error {
	_, err := g.ApplyConfigUpdate(ctx, patch)
	return err
}

// ApplyConfigUpdate validates patch, saves it to the config file and applies
// its live part (types.ConfigUpdater). On error nothing changed. Every call
// counts exactly one outcome in the config update metrics.
func (g *Gateway) ApplyConfigUpdate(ctx context.Context, patch map[string]interface{}) (*toolstypes.ConfigUpdateResult, error) {
	ops, err := config.FlattenPatch(patch)
	if err != nil {
		g.reload.metrics.Record(monitoring.ConfigUpdateRejectedInvalid)
		return nil, rejectInvalid(err)
	}
	return g.applyConfigOps(ctx, ops)
}

// applyConfigOps is ApplyConfigUpdate for single assignments.
func (g *Gateway) applyConfigOps(ctx context.Context, ops []config.PatchOp) (*toolstypes.ConfigUpdateResult, error) {
	g.reload.mu.Lock()
	defer g.reload.mu.Unlock()

	res, rebuilt, err := g.applyConfigUpdate(ctx, ops)
	if err != nil {
		g.reload.metrics.Record(configUpdateOutcome(err))
		return nil, err
	}
	if o := appliedOutcome(res); o == monitoring.ConfigUpdateUnchanged {
		g.reload.metrics.Record(o)
	} else {
		g.reload.metrics.RecordApplied(o, rebuilt, time.Now())
	}
	return res, nil
}

// applyConfigUpdate does the work of ApplyConfigUpdate and also returns the
// number of provider instances rebuilt. Caller holds g.reload.mu.
func (g *Gateway) applyConfigUpdate(ctx context.Context, ops []config.PatchOp) (*toolstypes.ConfigUpdateResult, int, error) {
	plan, err := g.planConfigOps(ctx, ops)
	if err != nil {
		return nil, 0, err
	}
	res := plan.result
	if len(res.Changes) == 0 {
		return res, 0, nil
	}

	// Phase 1: build everything that can fail.
	prep, err := g.prepareLive(plan.live, plan.candidate)
	if err != nil {
		return nil, 0, err
	}

	// Phase 2: persist. The file must still hold what the plan was built on.
	if g.reload.beforePersist != nil {
		g.reload.beforePersist()
	}
	backup := ""
	if plan.fileChanged {
		backup, err = config.ReplaceFile(plan.path, plan.newData, plan.oldData)
		if err != nil {
			prep.discard(ctx)
			return nil, 0, fmt.Errorf("config update: save %s: %w", plan.path, err)
		}
		g.recordApprovedConfig(plan.path, plan.newData)
		res.ConfigPath = plan.path
		res.BackupPath = backup
	}
	if len(plan.dbChanges) > 0 {
		rev, err := g.saveSettings(ctx, plan.dbChanges)
		if err != nil {
			prep.discard(ctx)
			if plan.fileChanged {
				return nil, 0, fmt.Errorf("config update: the config file was saved (%s), but the runtime settings were not: %w", plan.path, err)
			}
			return nil, 0, fmt.Errorf("config update: save runtime settings: %w", err)
		}
		g.noteSettings(ctx, rev)
	}

	// Phase 3: commit (cannot fail).
	prep.commit(g)

	res.Applied = true
	// Audit: key paths and modes only, never values.
	g.log().Info("config update applied", "component", "config_reload",
		"live_keys", res.LiveKeys(), "restart_keys", res.RestartKeys(),
		"security_keys", res.SecurityKeys(), "providers_rebuilt", prep.providers.Changed(),
		"database_keys", res.DatabaseKeys(),
		"config_path", res.ConfigPath, "backup_path", backup)
	return res, len(prep.providers.Changed()), nil
}

// livePrep is the built, not yet committed live part of an update.
type livePrep struct {
	live       liveKind
	next       *config.Config
	providers  *ai.ProviderReload
	newCallLog *ai.CallLog
}

// prepareLive builds what applying live to the running gateway needs, from
// the validated candidate config. Nothing is swapped in. Caller holds
// g.reload.mu.
func (g *Gateway) prepareLive(live liveKind, candidate *config.Config) (*livePrep, error) {
	running := g.currentConfig()
	next := *running
	next.AI.Providers = append([]config.ProviderConfig(nil), running.AI.Providers...)
	prep := &livePrep{live: live, next: &next}
	var err error
	if len(live.providers) > 0 || len(live.routable) > 0 {
		if g.ai == nil {
			return nil, errors.New("config update: no AI router to reload providers on")
		}
		for i, p := range next.AI.Providers {
			if live.providers[p.Name] {
				next.AI.Providers[i] = *findProvider(candidate.AI.Providers, p.Name)
			} else if live.routable[p.Name] {
				// Only routable is applied live; any other change to this
				// entry (e.g. a claude-code provider) waits for the restart.
				next.AI.Providers[i].Routable = findProvider(candidate.AI.Providers, p.Name).Routable
			}
		}
		if prep.providers, err = g.ai.PrepareProviderReload(next.AI); err != nil {
			return nil, fmt.Errorf("config update: %w", err)
		}
	}
	if live.aliases {
		next.AI.ModelAliases = candidate.AI.ModelAliases
	}
	if live.pricing {
		next.AI.PricingOverrides = candidate.AI.PricingOverrides
		next.AI.SmartRouting = candidate.AI.SmartRouting
	}
	if live.callLog {
		next.AI.CallLog = candidate.AI.CallLog
		if prep.newCallLog, err = ai.OpenCallLog(next.AI.CallLog, running.DataDir); err != nil {
			return nil, fmt.Errorf("config update: %w", err)
		}
	}
	if live.subagentModel {
		next.AI.SubagentDefaultModel = candidate.AI.SubagentDefaultModel
	}
	if live.toolPolicy {
		// Only the table moves; mode and owner targets are startup keys.
		next.ToolPolicy.Classes = candidate.ToolPolicy.Classes
		next.ToolPolicy.Default = candidate.ToolPolicy.Default
		next.ToolPolicy.Recipients = candidate.ToolPolicy.Recipients
	}
	if live.agentHeartbeat {
		// The agent heartbeat job mirrors these fields; it is reconciled
		// against them after the change is persisted (commit).
		next.AgentHeartbeat = candidate.AgentHeartbeat
	}
	return prep, nil
}

// discard releases what a prepared update opened when it is not committed.
func (p *livePrep) discard(ctx context.Context) {
	if p != nil && p.newCallLog != nil {
		_ = p.newCallLog.Close(ctx)
	}
}

// commit swaps the prepared state in. It cannot fail.
func (p *livePrep) commit(g *Gateway) {
	live := p.live
	if p.providers != nil {
		p.providers.Commit()
	}
	if g.ai != nil && (live.pricing || len(live.providers) > 0) {
		pr := ai.NewPricingResolverFromConfig(p.next.AI)
		g.ai.SetPricingResolver(pr)
		ai.SetDefaultPricingResolver(pr)
	}
	if live.callLog && g.ai != nil {
		old := g.ai.CallLog()
		g.ai.SetCallLog(p.newCallLog)
		if old != nil {
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := old.Close(closeCtx); err != nil {
				g.log().Warn("config update: closing previous call log", "error", err)
			}
			cancel()
		}
	}
	if live.toolPolicy && g.policyEng != nil {
		g.policyEng.Reload(p.next.ToolPolicy.Resolve(p.next.AgentHeartbeat.AlertTargets))
		// Owner clients showing the table get the new one (after the
		// caller releases the reload lock).
		go g.pushToolPolicy()
	}
	if live.agentHeartbeat {
		// Reconcile the running job against the config just applied. Failure
		// is logged, not fatal: the change is already persisted, so the next
		// startup reconciles it anyway (initializeAgentHeartbeat).
		if err := g.reconcileAgentHeartbeat(&p.next.AgentHeartbeat); err != nil {
			g.log().Warn("config update: reconciling agent heartbeat job", "error", err)
		}
	}
	if live.any() {
		g.reload.live.Store(p.next)
	}
	if live.aliases && g.agentSystem != nil {
		g.agentSystem.SetModelAliases(p.next.AI.ModelAliases)
	}
}

func (g *Gateway) log() *slog.Logger {
	if g.logger != nil {
		return g.logger
	}
	return slog.Default()
}

// homeSafetyRefusal is update_config's answer to a change of home.enabled,
// home.control or home.home_assistant.
// listAgentRefusal: surface.list.agent bounds what swipes on list rows may
// spend on agent turns.
const listAgentRefusal = "surface.list.agent cannot be changed through update_config: its deadlines and turns_per_hour limit what swipes on list rows may cost, so only the owner sets them, by editing the config file and running `conduit config accept`. Tell the user what you would change and why"

const tapChainsRefusal = "surface.list.tap_chains cannot be changed through update_config, and it no longer decides which chains a tap may run: the owner approves a chain's content (the prompt a home tile put raises in their live conversation, or `conduit chain approve <name>`)"

const threadDeletionRefusal = "threads.deletion, threads.summary_review_days and a shorter threads.archive_retention_days cannot be changed through update_config; the owner edits them in the config file and runs `conduit config accept`"

const backupTargetRefusal = "maintenance.backups.dir and maintenance.backups.no_secrets (where archives holding secrets are written, and whether they hold them) cannot be changed through update_config; the owner edits them in the config file and runs `conduit config accept`"

const retentionRefusal = "maintenance.retention.* and the policy of a retention task (brain_archive_retention, alert_history_retention, dlq_retention, session_retention_human) decide what is deleted for good and cannot be changed through update_config; the owner edits them in the config file and runs `conduit config accept`"

// pluginsRefusal: a plugin entry names a program the gateway runs.
const pluginsRefusal = "plugins cannot be changed through update_config: each entry names a program the gateway runs as agent tools, so only the owner adds, changes or removes one, by editing the config file and running `conduit config accept`. Tell the user what you would change and why"

const pushRefusal = "push cannot be changed through update_config: it decides where notifications about conversations are sent and which Apple key signs them, so only the owner changes it, by editing the config file and running `conduit config accept`. Tell the user what you would change and why"

const homeSafetyRefusal = "home.enabled, home.control and home.home_assistant cannot be changed through update_config; the owner edits them in the config file"

// toolPolicyRefusal is update_config's answer to a tool_policy change.
const toolPolicyRefusal = "tool_policy cannot be changed through update_config; the owner changes the class table with `conduit settings set`, the config editor or an owner client, and the rest in the config file"

// planConfigUpdate builds a validated plan. Caller holds g.reload.mu.
//
// A registered runtime key (settings.Classify) is planned for the settings
// table when rows can be written; every other key for the config file. The
// candidate is always the file with the settings laid over it, so both are
// validated together.
func (g *Gateway) planConfigUpdate(ctx context.Context, patch map[string]interface{}) (*configPlan, error) {
	if g.reload.path == "" {
		return nil, errConfigReloadUnavailable
	}
	ops, err := config.FlattenPatch(patch)
	if err != nil {
		return nil, rejectInvalid(err)
	}
	return g.planConfigOps(ctx, ops)
}

func (g *Gateway) planConfigOps(ctx context.Context, ops []config.PatchOp) (*configPlan, error) {
	path := g.reload.path
	if path == "" {
		return nil, errConfigReloadUnavailable
	}
	owner := ownerSettings(ctx)
	for _, op := range ops {
		if err := config.CheckPatchSecrets(op); err != nil {
			return nil, rejectInvalid(err)
		}
	}
	oldData, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	doc, err := config.ParseDocument(oldData)
	if err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	// The effective document before the update: the file with the stored
	// settings over it. An unusable file or store leaves the file alone.
	effData := oldData
	var base *config.Config
	useDB := g.settingsUsable()
	if useDB {
		if eff, eerr := g.effectiveConfig(ctx, oldData); eerr == nil {
			effData, base = eff.Data, eff.Config
		}
	}
	effDoc, err := config.ParseDocument(effData) // edited in place
	if err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	oldDoc, err := config.ParseDocument(effData)
	if err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	type change struct {
		path []string
		op   config.PatchOp
		db   bool
	}
	var changes []change
	res := &toolstypes.ConfigUpdateResult{Changes: []toolstypes.ConfigChange{}}
	plan := &configPlan{result: res, path: path, oldData: oldData}
	for _, op := range ops {
		_, canonical, _, lerr := effDoc.Lookup(op.Path)
		if op.Append {
			canonical, lerr = op.Path, nil // it is not there yet
		}
		if lerr != nil {
			return nil, rejectInvalid(lerr)
		}
		tier, runtime := settings.Classify(canonical)
		toDB := runtime && useDB
		// conduit-25lt.2: the agent must not be able to widen its own
		// permissions, even with an approval it talked the owner into. The
		// class table is a runtime setting only the owner changes; the
		// rest of the block stays in the config file.
		if len(op.Path) > 0 && strings.EqualFold(op.Path[0], "tool_policy") {
			if !(toDB && tier == settings.TierOwner && owner) {
				return nil, rejectInvalid(errors.New(toolPolicyRefusal))
			}
		} else if toDB && tier == settings.TierOwner && !owner {
			return nil, rejectInvalid(fmt.Errorf("%s is changed by the owner only", config.JoinPath(canonical)))
		}
		// The same for the home device safety policy: which devices may be
		// switched without asking, and whether home control is on at all.
		if config.IsHomeSafetyKey(op.Path) {
			return nil, rejectInvalid(errors.New(homeSafetyRefusal))
		}
		// And for thread deletion (PR #68 review): whether, and how soon,
		// archived conversations are deleted for good.
		if config.IsThreadDeletionKey(op.Path) {
			return nil, rejectInvalid(errors.New(threadDeletionRefusal))
		}
		// And for the chains a swipe on a list row may run with no turn and
		// no prompt: the agent must not be able to add one.
		if len(op.Path) >= 3 && config.IsTapChainsKey(op.Path) {
			return nil, rejectInvalid(errors.New(tapChainsRefusal))
		}
		// And for how soon and how often swipes on list rows run the
		// agent: the hourly cap is what a storm of swipes may cost.
		if len(op.Path) >= 3 && config.IsListAgentKey(op.Path) {
			return nil, rejectInvalid(errors.New(listAgentRefusal))
		}
		if config.IsBackupTargetKey(op.Path) {
			return nil, rejectInvalid(errors.New(backupTargetRefusal))
		}
		if config.IsPluginsKey(op.Path) {
			return nil, rejectInvalid(errors.New(pluginsRefusal))
		}
		// Push notifications: where news of conversations goes and with
		// which Apple key.
		if config.IsPushKey(op.Path) {
			return nil, rejectInvalid(errors.New(pushRefusal))
		}
		// And for deleting data by age (Phase C retention).
		if config.IsRetentionKey(op.Path) {
			return nil, rejectInvalid(errors.New(retentionRefusal))
		}
		_, changed, err := setConfigOp(effDoc, op)
		if err != nil {
			return nil, rejectInvalid(err)
		}
		if !toDB {
			// A file key: the file changes when its own value does.
			if _, changed, err = setConfigOp(doc, op); err != nil {
				return nil, rejectInvalid(err)
			}
			if changed {
				plan.fileChanged = true
				if useDB && (op.Delete || op.Append) && len(canonical) == 3 && canonical[0] == "ai" && canonical[1] == "providers" {
					// Settings stored for a provider that went must not
					// come to life with the next one of its name.
					plan.dbChanges = append(plan.dbChanges, g.settingsBelow(ctx, canonical)...)
				}
			}
		} else if changed {
			plan.dbChanges = append(plan.dbChanges, settings.Change{Path: canonical, Value: op.Value, Delete: op.Delete})
		}
		if !changed {
			res.Unchanged = append(res.Unchanged, config.JoinPath(canonical))
			continue
		}
		changes = append(changes, change{path: canonical, op: op, db: toDB})
	}
	if len(changes) == 0 {
		return plan, nil
	}

	if plan.fileChanged {
		plan.newData = doc.Bytes()
		// The file must stand on its own too: it is what starts the
		// gateway when the settings cannot be read.
		if _, err := config.Parse(plan.newData); err != nil {
			return nil, rejectInvalid(fmt.Errorf("rejected, nothing changed: %w", err))
		}
	}
	candidate, err := config.Parse(effDoc.Bytes())
	if err != nil {
		return nil, rejectInvalid(fmt.Errorf("rejected, nothing changed: %w", err))
	}
	plan.candidate = candidate

	running := g.currentConfig()
	// Changes that make tools ask a human less often are allowed (the owner
	// approves every update) but flagged in the prompt. Compare the parsed
	// configs, not key paths, so no spelling, nesting or delete of a parent
	// section hides one.
	if base == nil {
		base = running
		if prev, perr := config.Parse(oldData); perr == nil {
			base = prev
		}
	}
	if base != nil {
		// Belt and braces for the key check above, on the parsed configs:
		// a change that reaches home.enabled or home.control any other
		// way is refused too.
		if config.HomeSafetyChanged(base, candidate) {
			return nil, rejectInvalid(errors.New(homeSafetyRefusal))
		}
		if config.ThreadDeletionChanged(base, candidate) {
			return nil, rejectInvalid(errors.New(threadDeletionRefusal))
		}
		// However the update was spelled (the key, or the object above it).
		if config.TapChainsChanged(base, candidate) {
			return nil, rejectInvalid(errors.New(tapChainsRefusal))
		}
		if config.ListAgentChanged(base, candidate) {
			return nil, rejectInvalid(errors.New(listAgentRefusal))
		}
		if config.BackupTargetChanged(base, candidate) {
			return nil, rejectInvalid(errors.New(backupTargetRefusal))
		}
		if config.PluginsChanged(base, candidate) {
			return nil, rejectInvalid(errors.New(pluginsRefusal))
		}
		if config.PushChanged(base, candidate) {
			return nil, rejectInvalid(errors.New(pushRefusal))
		}
		if config.RetentionChanged(base, candidate) {
			return nil, rejectInvalid(errors.New(retentionRefusal))
		}
		res.Warnings = config.ApprovalWeakenings(base, candidate)
	}
	res.Readback = map[string]interface{}{}
	for _, c := range changes {
		mode := toolstypes.ConfigChangeRestart
		if g.classifyLive(c.path, running, candidate, &plan.live) {
			mode = toolstypes.ConfigChangeLive
		}
		key := config.JoinPath(c.path)
		shown := "(removed)"
		if !c.op.Delete {
			shown = displayValue(c.path, c.op.Value)
		}
		was := "(absent)"
		if v, _, found, err := oldDoc.Lookup(c.path); err == nil && found {
			was = displayValue(c.path, v)
		}
		risk := config.KeyRisk(c.path)
		store := toolstypes.ConfigStoreFile
		if c.db {
			store = toolstypes.ConfigStoreDatabase
		}
		res.Changes = append(res.Changes, toolstypes.ConfigChange{
			Path:              key,
			Value:             shown,
			OldValue:          was,
			Mode:              mode,
			Store:             store,
			SecuritySensitive: risk != "",
			Risk:              risk,
		})
		if v, _, found, err := effDoc.Lookup(c.path); err == nil && found {
			res.Readback[key] = redactedAt(c.path, v)
		}
	}
	return plan, nil
}

func setConfigOp(doc *config.Document, op config.PatchOp) ([]string, bool, error) {
	if op.Append {
		return op.Path, true, doc.Append(op.Path, op.Value)
	}
	return doc.Set(op.Path, op.Value, op.Delete)
}

// classifyLive is classifyLive plus the keys whose live apply depends on
// the gateway's state (the tool policy engine).
func (g *Gateway) classifyLive(path []string, running, candidate *config.Config, k *liveKind) bool {
	if len(path) >= 2 && path[0] == "tool_policy" {
		if tier, ok := settings.Classify(path); ok && tier == settings.TierOwner && g.policyEng != nil {
			k.toolPolicy = true
			return true
		}
		return false
	}
	return classifyLive(path, running, candidate, k)
}

// classifyLive reports whether the change at path can be applied to the
// running gateway, recording which subsystem it touches in k.
func classifyLive(path []string, running, candidate *config.Config, k *liveKind) bool {
	if classifyLiveAgentHeartbeat(path, k) {
		return true
	}
	if len(path) < 2 || path[0] != "ai" {
		return false
	}
	switch path[1] {
	case "providers":
		if len(path) < 4 {
			return false // the list or a whole entry: add/remove/replace
		}
		switch path[3] {
		case "name", "type", "claude_code":
			return false
		}
		rp := findProvider(running.AI.Providers, path[2])
		cp := findProvider(candidate.AI.Providers, path[2])
		// no-anthropic-routing: routable is a routing decision, live for
		// every existing provider (claude-code included) — the router swaps
		// the provider's metadata and keeps its instance.
		if path[3] == "routable" && len(path) == 4 && rp != nil && cp != nil &&
			rp.Type == cp.Type && len(running.AI.Providers) == len(candidate.AI.Providers) {
			if k.routable == nil {
				k.routable = map[string]bool{}
			}
			k.routable[path[2]] = true
			return true
		}
		if rp == nil || cp == nil || rp.Type != cp.Type || rp.Type == "claude-code" {
			return false
		}
		if len(running.AI.Providers) != len(candidate.AI.Providers) {
			return false
		}
		if k.providers == nil {
			k.providers = map[string]bool{}
		}
		k.providers[path[2]] = true
		return true
	case "model_aliases":
		k.aliases = true
		return true
	case "pricing_overrides":
		k.pricing = true
		return true
	case "smart_routing":
		if len(path) >= 3 && path[2] == "pricing_overrides" {
			k.pricing = true
			return true
		}
	case "call_log":
		k.callLog = true
		return true
	case "vision":
		// no-anthropic-routing: ai.vision is read once when the vision
		// adapter is built at startup — restart-required, explicitly.
		return false
	case "subagent_default_model":
		if len(path) == 2 {
			k.subagentModel = true
			return true
		}
	}
	return false
}

// classifyLiveAgentHeartbeat reports whether a change under agent_heartbeat
// can be applied live. Only the fields the agent heartbeat job mirrors
// in place qualify: alert_targets (the job's target), interval_minutes
// (schedule) and model. Everything else there — enabled, which toggles the
// job's existence, and the settings other components read once at startup
// (quiet hours, retry policy, timeouts) — stays restart-required.
func classifyLiveAgentHeartbeat(path []string, k *liveKind) bool {
	if len(path) < 2 || path[0] != "agent_heartbeat" {
		return false
	}
	switch path[1] {
	case "alert_targets", "interval_minutes", "model":
		k.agentHeartbeat = true
		return true
	}
	return false
}

func findProvider(ps []config.ProviderConfig, name string) *config.ProviderConfig {
	for i := range ps {
		if ps[i].Name == name {
			return &ps[i]
		}
	}
	return nil
}

// redactedAt redacts v as the value of the last key of path.
func redactedAt(path []string, v interface{}) interface{} {
	key := path[len(path)-1]
	r, err := config.Redacted(map[string]interface{}{key: v})
	if err != nil {
		return config.RedactedValue
	}
	if m, ok := r.(map[string]interface{}); ok {
		return m[key]
	}
	return config.RedactedValue
}

// maxShownValue bounds a rendered value in results and approval prompts.
const maxShownValue = 300

// displayValue renders a new value for the plan (redacted, bounded).
func displayValue(path []string, v interface{}) string {
	b, err := json.Marshal(redactedAt(path, v))
	if err != nil {
		return config.RedactedValue
	}
	s := string(b)
	if r := []rune(s); len(r) > maxShownValue {
		s = string(r[:maxShownValue]) + "..."
	}
	return s
}

// RedactedConfigFile returns the config file with secrets redacted
// (types.ConfigFileEditor).
func (g *Gateway) RedactedConfigFile(ctx context.Context) (string, error) {
	data, err := g.effectiveFile(ctx)
	if err != nil {
		return "", err
	}
	return config.RedactedFile(data)
}

// ConfigPatchFromFile diffs a proposed whole config file against the file
// on disk (types.ConfigFileEditor). It changes nothing.
func (g *Gateway) ConfigPatchFromFile(ctx context.Context, proposed string) (map[string]interface{}, error) {
	data, err := g.effectiveFile(ctx)
	if err != nil {
		return nil, err
	}
	patch, err := config.PatchFromFiles(data, []byte(proposed))
	if err != nil {
		return nil, rejectInvalid(err)
	}
	return patch, nil
}

// effectiveFile returns the config file with the runtime settings laid
// over it: the document the agent and the editor read and change. Without
// usable settings it is the file itself.
func (g *Gateway) effectiveFile(ctx context.Context) ([]byte, error) {
	data, err := g.readConfigFile()
	if err != nil {
		return nil, err
	}
	if g.settingsUsable() {
		if eff, err := g.effectiveConfig(ctx, data); err == nil {
			return eff.Data, nil
		}
	}
	return data, nil
}

func (g *Gateway) readConfigFile() ([]byte, error) {
	g.reload.mu.Lock()
	path := g.reload.path
	g.reload.mu.Unlock()
	if path == "" {
		return nil, errConfigReloadUnavailable
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return data, nil
}
