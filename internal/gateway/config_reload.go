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
	routable      map[string]bool
	pricing       bool
	callLog       bool
	subagentModel bool
}

func (k liveKind) any() bool {
	return len(k.providers) > 0 || len(k.routable) > 0 || k.pricing || k.callLog || k.subagentModel
}

// configPlan is a validated, not yet applied update.
type configPlan struct {
	result    *toolstypes.ConfigUpdateResult
	path      string
	oldData   []byte
	newData   []byte
	candidate *config.Config
	live      liveKind
}

// PlanConfigUpdate validates patch and classifies its changes without
// changing anything (types.ConfigUpdater).
func (g *Gateway) PlanConfigUpdate(ctx context.Context, patch map[string]interface{}) (*toolstypes.ConfigUpdateResult, error) {
	g.reload.mu.Lock()
	defer g.reload.mu.Unlock()
	plan, err := g.planConfigUpdate(patch)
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
	g.reload.mu.Lock()
	defer g.reload.mu.Unlock()

	res, rebuilt, err := g.applyConfigUpdate(ctx, patch)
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
func (g *Gateway) applyConfigUpdate(ctx context.Context, patch map[string]interface{}) (*toolstypes.ConfigUpdateResult, int, error) {
	plan, err := g.planConfigUpdate(patch)
	if err != nil {
		return nil, 0, err
	}
	res := plan.result
	if len(res.Changes) == 0 {
		return res, 0, nil
	}

	// Phase 1: build everything that can fail.
	running := g.currentConfig()
	next := *running
	next.AI.Providers = append([]config.ProviderConfig(nil), running.AI.Providers...)
	var prep *ai.ProviderReload
	if len(plan.live.providers) > 0 || len(plan.live.routable) > 0 {
		if g.ai == nil {
			return nil, 0, errors.New("config update: no AI router to reload providers on")
		}
		for i, p := range next.AI.Providers {
			if plan.live.providers[p.Name] {
				next.AI.Providers[i] = *findProvider(plan.candidate.AI.Providers, p.Name)
			} else if plan.live.routable[p.Name] {
				// Only routable is applied live; any other change to this
				// entry (e.g. a claude-code provider) waits for the restart.
				next.AI.Providers[i].Routable = findProvider(plan.candidate.AI.Providers, p.Name).Routable
			}
		}
		if prep, err = g.ai.PrepareProviderReload(next.AI); err != nil {
			return nil, 0, fmt.Errorf("config update: %w", err)
		}
	}
	if plan.live.pricing {
		next.AI.PricingOverrides = plan.candidate.AI.PricingOverrides
		next.AI.SmartRouting = plan.candidate.AI.SmartRouting
	}
	var newCallLog *ai.CallLog
	if plan.live.callLog {
		next.AI.CallLog = plan.candidate.AI.CallLog
		if newCallLog, err = ai.OpenCallLog(next.AI.CallLog, running.DataDir); err != nil {
			return nil, 0, fmt.Errorf("config update: %w", err)
		}
	}
	if plan.live.subagentModel {
		next.AI.SubagentDefaultModel = plan.candidate.AI.SubagentDefaultModel
	}

	// Phase 2: persist. The file must still hold what the plan was built on.
	if g.reload.beforePersist != nil {
		g.reload.beforePersist()
	}
	backup, err := config.ReplaceFile(plan.path, plan.newData, plan.oldData)
	if err != nil {
		if newCallLog != nil {
			_ = newCallLog.Close(ctx)
		}
		return nil, 0, fmt.Errorf("config update: save %s: %w", plan.path, err)
	}
	g.recordApprovedConfig(plan.path, plan.newData)

	// Phase 3: commit (cannot fail).
	if prep != nil {
		prep.Commit()
	}
	if g.ai != nil && (plan.live.pricing || len(plan.live.providers) > 0) {
		pr := ai.NewPricingResolverFromConfig(next.AI)
		g.ai.SetPricingResolver(pr)
		ai.SetDefaultPricingResolver(pr)
	}
	if plan.live.callLog && g.ai != nil {
		old := g.ai.CallLog()
		g.ai.SetCallLog(newCallLog)
		if old != nil {
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if err := old.Close(closeCtx); err != nil {
				g.log().Warn("config update: closing previous call log", "error", err)
			}
			cancel()
		}
	}
	if plan.live.any() {
		g.reload.live.Store(&next)
	}

	res.Applied = true
	res.ConfigPath = plan.path
	res.BackupPath = backup
	// Audit: key paths and modes only, never values.
	g.log().Info("config update applied", "component", "config_reload",
		"live_keys", res.LiveKeys(), "restart_keys", res.RestartKeys(),
		"security_keys", res.SecurityKeys(), "providers_rebuilt", prep.Changed(),
		"config_path", plan.path, "backup_path", backup)
	return res, len(prep.Changed()), nil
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
const listAgentRefusal = "surface.list.agent cannot be changed through update_config: its deadlines and turns_per_hour limit what swipes on list rows may cost, so only the owner sets them, by editing the config file and running `conduit config accept`. Tell the user what you would change and why."

const tapChainsRefusal = "surface.list.tap_chains cannot be changed through update_config, and it no longer decides which chains a tap may run: the owner approves a chain's content (the prompt a home tile put raises in their live conversation, or `conduit chain approve <name>`)"

const threadDeletionRefusal = "threads.deletion, threads.summary_review_days and a shorter threads.archive_retention_days cannot be changed through update_config; the owner edits them in the config file and runs `conduit config accept`"

const backupTargetRefusal = "maintenance.backups.dir and maintenance.backups.no_secrets (where archives holding secrets are written, and whether they hold them) cannot be changed through update_config; the owner edits them in the config file and runs `conduit config accept`"

const retentionRefusal = "maintenance.retention.* and the policy of a retention task (brain_archive_retention, alert_history_retention, dlq_retention, session_retention_human) decide what is deleted for good and cannot be changed through update_config; the owner edits them in the config file and runs `conduit config accept`"

const homeSafetyRefusal = "home.enabled, home.control and home.home_assistant cannot be changed through update_config; the owner edits them in the config file"

// planConfigUpdate builds a validated plan. Caller holds g.reload.mu.
func (g *Gateway) planConfigUpdate(patch map[string]interface{}) (*configPlan, error) {
	path := g.reload.path
	if path == "" {
		return nil, errConfigReloadUnavailable
	}
	ops, err := config.FlattenPatch(patch)
	if err != nil {
		return nil, rejectInvalid(err)
	}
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
	oldDoc, err := config.ParseDocument(oldData) // doc is edited in place
	if err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}

	type change struct {
		path []string
		op   config.PatchOp
	}
	var changes []change
	res := &toolstypes.ConfigUpdateResult{Changes: []toolstypes.ConfigChange{}}
	for _, op := range ops {
		// conduit-25lt.2: the agent must not be able to widen its own
		// permissions, even with an approval it talked the owner into. The
		// owner edits tool_policy in the config file directly.
		if len(op.Path) > 0 && strings.EqualFold(op.Path[0], "tool_policy") {
			return nil, rejectInvalid(errors.New("tool_policy cannot be changed through update_config; the owner edits it in the config file"))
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
		// And for deleting data by age (Phase C retention).
		if config.IsRetentionKey(op.Path) {
			return nil, rejectInvalid(errors.New(retentionRefusal))
		}
		canonical, changed, err := doc.Set(op.Path, op.Value, op.Delete)
		if err != nil {
			return nil, rejectInvalid(err)
		}
		if !changed {
			res.Unchanged = append(res.Unchanged, config.JoinPath(canonical))
			continue
		}
		changes = append(changes, change{path: canonical, op: op})
	}
	plan := &configPlan{result: res, path: path, oldData: oldData}
	if len(changes) == 0 {
		return plan, nil
	}

	plan.newData = doc.Bytes()
	candidate, err := config.Parse(plan.newData)
	if err != nil {
		return nil, rejectInvalid(fmt.Errorf("rejected, nothing changed: %w", err))
	}
	plan.candidate = candidate

	running := g.currentConfig()
	// Changes that make tools ask a human less often are allowed (the owner
	// approves every update) but flagged in the prompt. Compare the parsed
	// configs, not key paths, so no spelling, nesting or delete of a parent
	// section hides one.
	base := running
	if prev, perr := config.Parse(oldData); perr == nil {
		base = prev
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
		if config.RetentionChanged(base, candidate) {
			return nil, rejectInvalid(errors.New(retentionRefusal))
		}
		res.Warnings = config.ApprovalWeakenings(base, candidate)
	}
	res.Readback = map[string]interface{}{}
	for _, c := range changes {
		mode := toolstypes.ConfigChangeRestart
		if classifyLive(c.path, running, candidate, &plan.live) {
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
		res.Changes = append(res.Changes, toolstypes.ConfigChange{
			Path:              key,
			Value:             shown,
			OldValue:          was,
			Mode:              mode,
			SecuritySensitive: risk != "",
			Risk:              risk,
		})
		if v, _, found, err := doc.Lookup(c.path); err == nil && found {
			res.Readback[key] = redactedAt(c.path, v)
		}
	}
	return plan, nil
}

// classifyLive reports whether the change at path can be applied to the
// running gateway, recording which subsystem it touches in k.
func classifyLive(path []string, running, candidate *config.Config, k *liveKind) bool {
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
	data, err := g.readConfigFile()
	if err != nil {
		return "", err
	}
	return config.RedactedFile(data)
}

// ConfigPatchFromFile diffs a proposed whole config file against the file
// on disk (types.ConfigFileEditor). It changes nothing.
func (g *Gateway) ConfigPatchFromFile(ctx context.Context, proposed string) (map[string]interface{}, error) {
	data, err := g.readConfigFile()
	if err != nil {
		return nil, err
	}
	patch, err := config.PatchFromFiles(data, []byte(proposed))
	if err != nil {
		return nil, rejectInvalid(err)
	}
	return patch, nil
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
