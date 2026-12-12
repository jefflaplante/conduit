package configui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"conduit/internal/config"
)

// Change modes.
const (
	ModeLive    = "live"
	ModeRestart = "requires_restart"
)

// Change is one changed key of a planned or applied update.
type Change struct {
	Path     string
	Old, New string // display renderings, secrets redacted
	Mode     string // ModeLive or ModeRestart
	// InDatabase: saved as a runtime setting in the gateway database, not
	// in the config file.
	InDatabase bool
	Risk       string // why the key is security-sensitive; "" when it is not
}

// Result describes a planned or applied update.
type Result struct {
	Changes   []Change
	Unchanged []string
	// Warnings say how the update makes tools ask a human less often.
	Warnings   []string
	Applied    bool
	ConfigPath string
	BackupPath string
}

// Backend validates and saves an edit. Plan changes nothing; Apply
// re-validates, so a plan that went stale fails instead of saving.
type Backend interface {
	Snapshot(ctx context.Context) (*Snapshot, error)
	Plan(ctx context.Context, patch map[string]interface{}) (*Result, error)
	Apply(ctx context.Context, patch map[string]interface{}) (*Result, error)
}

// FileBackend edits a config file directly, for `conduit config edit`. It
// is the owner's hand edit and `conduit config accept` in one step: the
// saved file is recorded as the approved config. Every change takes effect
// when the gateway next starts.
type FileBackend struct {
	Path     string
	StateDir string // where the approved-config hash record lives
	// Lock, when set, says why the key at path cannot be edited in the
	// file ("" = it can): a key that a runtime setting in the gateway
	// database overrides, so an edit here would have no effect.
	Lock func(path []string) string
}

// Snapshot reads the file.
func (b *FileBackend) Snapshot(context.Context) (*Snapshot, error) {
	data, err := os.ReadFile(b.Path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	cfg, perr := config.Parse(data)
	s, err := NewSnapshot(b.Path, data, cfg)
	if err != nil {
		return nil, err
	}
	s.Source = "file"
	s.Locked = b.Lock
	if perr != nil {
		s.Notice = "This file does not load as it is: " + perr.Error()
	} else if _, err := os.Stat(b.StateDir); err == nil {
		// Only look when the state directory exists: checking records a
		// first-run file as approved, and reading must not create it.
		s.Notice = b.unapproved()
	}
	return s, nil
}

// unapproved says why the file cannot be saved over: it holds edits the
// owner has not approved, and saving would approve them unseen.
func (b *FileBackend) unapproved() string {
	_, err := config.VerifyApproved(b.Path, b.StateDir)
	var ue *config.UnapprovedConfigError
	if errors.As(err, &ue) {
		return "The file has changes that were not approved. Run `conduit config accept` to review them; until then this editor cannot save."
	}
	if err != nil {
		return "The approved-config record could not be checked, so this editor cannot save: " + err.Error()
	}
	return ""
}

type filePlan struct {
	res              *Result
	oldData, newData []byte
}

func (b *FileBackend) plan(patch map[string]interface{}) (*filePlan, error) {
	ops, err := config.FlattenPatch(patch)
	if err != nil {
		return nil, err
	}
	for _, op := range ops {
		if err := config.CheckPatchSecrets(op); err != nil {
			return nil, err
		}
	}
	oldData, err := os.ReadFile(b.Path)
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
	res := &Result{}
	for _, op := range ops {
		canonical, did, err := doc.Set(op.Path, op.Value, op.Delete)
		if err != nil {
			return nil, err
		}
		key := config.JoinPath(canonical)
		if !did {
			res.Unchanged = append(res.Unchanged, key)
			continue
		}
		leaf := canonical[len(canonical)-1]
		c := Change{Path: key, Old: "(absent)", New: "(removed)", Mode: ModeRestart, Risk: config.KeyRisk(canonical)}
		if v, _, found, err := oldDoc.Lookup(canonical); err == nil && found {
			c.Old = DisplayValue(leaf, v)
		}
		if !op.Delete {
			c.New = DisplayValue(leaf, op.Value)
		}
		res.Changes = append(res.Changes, c)
	}
	p := &filePlan{res: res, oldData: oldData}
	if len(res.Changes) == 0 {
		return p, nil
	}
	p.newData = doc.Bytes()
	candidate, err := config.Parse(p.newData)
	if err != nil {
		return nil, fmt.Errorf("rejected, nothing changed: %w", err)
	}
	if prev, err := config.Parse(oldData); err == nil {
		res.Warnings = config.ApprovalWeakenings(prev, candidate)
	}
	return p, nil
}

// Plan validates the patch against the file.
func (b *FileBackend) Plan(_ context.Context, patch map[string]interface{}) (*Result, error) {
	p, err := b.plan(patch)
	if err != nil {
		return nil, err
	}
	return p.res, nil
}

// Apply saves the patch and records the result as the approved config.
func (b *FileBackend) Apply(_ context.Context, patch map[string]interface{}) (*Result, error) {
	if err := os.MkdirAll(b.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create %s: %w", b.StateDir, err)
	}
	if why := b.unapproved(); why != "" {
		return nil, errors.New(why)
	}
	p, err := b.plan(patch)
	if err != nil {
		return nil, err
	}
	if p.newData == nil {
		return p.res, nil
	}
	backup, err := config.ReplaceFile(b.Path, p.newData, p.oldData)
	if err != nil {
		return nil, fmt.Errorf("save %s: %w", b.Path, err)
	}
	if err := config.RecordApproved(b.Path, b.StateDir, p.newData); err != nil {
		return nil, fmt.Errorf("the file was saved, but recording it as approved failed (run `conduit config accept`): %w", err)
	}
	p.res.Applied, p.res.ConfigPath, p.res.BackupPath = true, b.Path, backup
	return p.res, nil
}

// DisplayValue renders a config value for a change list, redacted by key.
func DisplayValue(key string, v interface{}) string {
	red, err := config.Redacted(map[string]interface{}{key: v})
	if err != nil {
		return "?"
	}
	m, _ := red.(map[string]interface{})
	b, err := json.Marshal(m[key])
	if err != nil {
		return "?"
	}
	return string(b)
}
