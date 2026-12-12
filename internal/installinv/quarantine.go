package installinv

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// QuarantineDir is the directory, directly in a root, that holds what
// `conduit install quarantine` moved aside: one directory per run, named
// by the run's stamp, with the files at their root-relative paths and a
// manifest. Nothing is ever deleted: a move is undone by Restore.
const QuarantineDir = ".conduit-quarantine"

// ManifestName is the manifest's file name in a run's directory.
const ManifestName = "manifest.json"

const quarantineKind = "quarantine"

// Move is one entry to move aside (or one that was).
type Move struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Root   string `json:"root"`
	Rel    string `json:"rel"`
	Reason string `json:"reason,omitempty"`
	Files  int    `json:"files"`
	Bytes  int64  `json:"bytes"`
	Secret bool   `json:"secret,omitempty"`
	// Error is why an applied move did not happen.
	Error string `json:"error,omitempty"`
}

// Skip is a selected path that is not moved, and why.
type Skip struct {
	Path string `json:"path"`
	Why  string `json:"why"`
}

// Plan is what a quarantine run would move.
type Plan struct {
	Stamp string `json:"stamp"`
	Moves []Move `json:"moves"`
	Skips []Skip `json:"skips,omitempty"`
}

// Manifest records the moves one run made in one root.
type Manifest struct {
	Stamp    string    `json:"stamp"`
	Root     string    `json:"root"`
	RootPath string    `json:"root_path"`
	Created  time.Time `json:"created"`
	Moves    []Move    `json:"moves"`
}

// Stamp formats a run's directory name.
func Stamp(now time.Time) string { return now.UTC().Format("20060102T150405Z") }

// PlanQuarantine selects entries of rep to move aside. With no paths it
// takes every cruft entry; with paths, exactly the entries listed under
// those paths. Only cruft and unknown entries can be moved: what Conduit
// owns, what something live names and workspace content never are, and
// neither is an earlier quarantine or a group entry ("<dir>/*").
func PlanQuarantine(rep *Report, paths []string, stamp string) (*Plan, error) {
	roots := map[string]string{}
	for _, r := range rep.Roots {
		roots[r.Name] = r.Path
	}
	byPath := map[string]*Entry{}
	for i := range rep.Entries {
		byPath[rep.Entries[i].Path] = &rep.Entries[i]
	}
	plan := &Plan{Stamp: stamp, Moves: []Move{}}
	var chosen []*Entry
	if len(paths) == 0 {
		for i := range rep.Entries {
			if rep.Entries[i].Class == ClassCruft {
				chosen = append(chosen, &rep.Entries[i])
			}
		}
	} else {
		seen := map[string]bool{}
		for _, p := range paths {
			abs, err := filepath.Abs(p)
			if err != nil {
				return nil, err
			}
			e := byPath[abs]
			if e == nil {
				e = byPath[resolve(abs)]
			}
			if e == nil {
				return nil, fmt.Errorf("%s is not an entry of the inventory: name a path exactly as `conduit install inventory --all` lists it", p)
			}
			if !seen[e.Path] {
				seen[e.Path] = true
				chosen = append(chosen, e)
			}
		}
	}
	for _, e := range chosen {
		rootPath := roots[e.Root]
		why := ""
		switch {
		case e.Class != ClassCruft && e.Class != ClassUnknown:
			why = "class " + string(e.Class) + ": only cruft and unknown entries can be moved"
		case e.Kind == quarantineKind:
			why = "an earlier quarantine"
		case strings.HasSuffix(e.Path, "/*"):
			why = "a group of files: name the files"
		case rootPath == "" || e.Rel == "" || e.Rel == "." || !within(rootPath, e.Path):
			why = "not below a root"
		}
		if why != "" {
			plan.Skips = append(plan.Skips, Skip{Path: e.Path, Why: why})
			continue
		}
		plan.Moves = append(plan.Moves, Move{
			From: e.Path, To: filepath.Join(rootPath, QuarantineDir, stamp, e.Rel),
			Root: e.Root, Rel: e.Rel, Reason: e.Reason, Files: e.Files, Bytes: e.Bytes, Secret: e.Secret,
		})
	}
	sort.SliceStable(plan.Moves, func(i, j int) bool { return plan.Moves[i].From < plan.Moves[j].From })
	return plan, nil
}

// Apply makes the plan's moves, each a rename inside its own root (so a
// move never copies and never crosses a file system), and writes one
// manifest per root. A move that fails is recorded in the returned plan
// with its error and the rest go on. Nothing is deleted or overwritten.
func (p *Plan) Apply(rep *Report, now time.Time) (*Plan, error) {
	rootPaths := map[string]string{}
	for _, r := range rep.Roots {
		rootPaths[r.Name] = r.Path
	}
	done := &Plan{Stamp: p.Stamp, Moves: []Move{}, Skips: p.Skips}
	manifests := map[string]*Manifest{}
	var firstErr error
	for _, m := range p.Moves {
		err := moveAside(m.From, m.To, filepath.Join(rootPaths[m.Root], QuarantineDir))
		if err != nil {
			m.Error = err.Error()
			done.Moves = append(done.Moves, m)
			continue
		}
		done.Moves = append(done.Moves, m)
		mf := manifests[m.Root]
		if mf == nil {
			mf = &Manifest{Stamp: p.Stamp, Root: m.Root, RootPath: rootPaths[m.Root], Created: now.UTC()}
			manifests[m.Root] = mf
		}
		mf.Moves = append(mf.Moves, m)
		// Written after every move, so an interrupted run leaves a
		// manifest that lists everything it moved.
		if err := writeManifest(filepath.Join(rootPaths[m.Root], QuarantineDir, p.Stamp, ManifestName), mf); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("manifest for root %s: %w", m.Root, err)
		}
		if firstErr != nil {
			break
		}
	}
	return done, firstErr
}

func moveAside(from, to, qdir string) error {
	if _, err := os.Lstat(from); err != nil {
		return err
	}
	if _, err := os.Lstat(to); err == nil {
		return fmt.Errorf("%s already exists", to)
	}
	if err := os.MkdirAll(qdir, 0o700); err != nil {
		return err
	}
	if fi, err := os.Lstat(qdir); err != nil || !fi.IsDir() {
		return fmt.Errorf("%s is not a directory", qdir)
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	return os.Rename(from, to)
}

func writeManifest(path string, mf *Manifest) error {
	data, err := json.MarshalIndent(mf, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// FindManifests returns the manifests of the run named stamp in the given
// roots, or of every run when stamp is "".
func FindManifests(roots []Root, stamp string) ([]string, error) {
	var out []string
	for _, r := range roots {
		pat := filepath.Join(r.Path, QuarantineDir, "*", ManifestName)
		if stamp != "" {
			pat = filepath.Join(r.Path, QuarantineDir, stamp, ManifestName)
		}
		found, err := filepath.Glob(pat)
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	sort.Strings(out)
	return out, nil
}

// ReadManifest loads a manifest and checks that every move stays inside
// its root and its run's directory, so a changed manifest cannot make
// Restore move anything else.
func ReadManifest(path string) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var mf Manifest
	if err := json.Unmarshal(data, &mf); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	runDir := filepath.Dir(path)
	if mf.RootPath == "" || runDir != filepath.Join(mf.RootPath, QuarantineDir, mf.Stamp) {
		return nil, fmt.Errorf("%s: not where its root and stamp say it is", path)
	}
	for _, m := range mf.Moves {
		if m.Rel == "" || filepath.IsAbs(m.Rel) || m.Rel != filepath.Clean(m.Rel) || strings.HasPrefix(m.Rel, "..") ||
			m.From != filepath.Join(mf.RootPath, m.Rel) || m.To != filepath.Join(runDir, m.Rel) ||
			m.Rel == QuarantineDir || strings.HasPrefix(m.Rel, QuarantineDir+string(filepath.Separator)) {
			return nil, fmt.Errorf("%s: entry %q does not match its root", path, m.Rel)
		}
	}
	return &mf, nil
}

// Restore plans (apply false) or makes the moves back. A file whose old
// place is taken, or that is no longer in the quarantine, is reported in
// Error and left alone. After a full restore the manifest is renamed to
// manifest.restored.json; the emptied directories are left.
func Restore(path string, apply bool) ([]Move, error) {
	mf, err := ReadManifest(path)
	if err != nil {
		return nil, err
	}
	out := make([]Move, 0, len(mf.Moves))
	failed := false
	for _, m := range mf.Moves {
		m.Error = ""
		switch _, toErr := os.Lstat(m.To); {
		case toErr != nil:
			m.Error = "no longer in the quarantine"
		default:
			if _, err := os.Lstat(m.From); err == nil {
				m.Error = "its old place is taken"
			} else if !errors.Is(err, os.ErrNotExist) {
				m.Error = err.Error()
			}
		}
		if m.Error == "" && apply {
			if err := os.MkdirAll(filepath.Dir(m.From), 0o755); err != nil {
				m.Error = err.Error()
			} else if err := os.Rename(m.To, m.From); err != nil {
				m.Error = err.Error()
			}
		}
		failed = failed || m.Error != ""
		out = append(out, m)
	}
	if apply && !failed {
		if err := os.Rename(path, filepath.Join(filepath.Dir(path), "manifest.restored.json")); err != nil {
			return out, err
		}
	}
	return out, nil
}
