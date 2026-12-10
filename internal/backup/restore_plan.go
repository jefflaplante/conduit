package backup

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"

	"conduit/internal/backup/statedir"
)

// Archive bounds. Restore and list read at most maxManifestSize of
// manifest.json; restore refuses archives with more entries or more bytes
// to write than its limits (RestoreOptions.MaxEntries / MaxTotalBytes).
const (
	maxManifestSize            = 16 << 20
	DefaultMaxEntries          = 1_000_000
	DefaultMaxTotalBytes int64 = 256 << 30
)

// PlanAction is what restore does with one archive entry.
type PlanAction string

const (
	ActWrite  PlanAction = "WRITE"  // write a file (replacing any existing one)
	ActMkdir  PlanAction = "MKDIR"  // create a directory that does not exist
	ActChmod  PlanAction = "CHMOD"  // set an existing directory's mode (inside a section only)
	ActKeep   PlanAction = "KEEP"   // existing directory left as it is
	ActSkip   PlanAction = "SKIP"   // left out by an option or a rule
	ActReject PlanAction = "REJECT" // unsafe entry, never written
)

// PlanStep is one archive entry's planned action.
type PlanStep struct {
	Entry  string      `json:"entry"`
	Action PlanAction  `json:"action"`
	Dest   string      `json:"dest,omitempty"`
	Mode   os.FileMode `json:"mode,omitempty"`
	Reason string      `json:"reason,omitempty"`

	target entryTarget
}

// PlanDestination is a place outside the archive's own sections that the
// restore writes: the data directory itself, the config, the databases,
// SSH keys, external credentials.
type PlanDestination struct {
	What string `json:"what"`
	Path string `json:"path"`
	// Outside is true when Path is not under --data-dir or
	// --workspace-path (always true when neither is given).
	Outside bool `json:"outside"`
}

// RestorePlan is everything a restore will do, built before anything is
// written: --dry-run prints it, a real restore prints it (and asks, unless
// --force) and then follows it.
type RestorePlan struct {
	Manifest     *BackupManifest   `json:"manifest"`
	Steps        []PlanStep        `json:"steps"`
	Destinations []PlanDestination `json:"destinations"`
	// Removals are stale SQLite sidecars (-wal, -shm, -journal) deleted
	// next to restored databases.
	Removals   []string `json:"removals,omitempty"`
	Writes     int      `json:"writes"`
	Skipped    int      `json:"skipped"`
	Rejected   int      `json:"rejected"`
	TotalBytes int64    `json:"total_bytes"`

	entries  []plannedEntry
	maxTotal int64
}

// plannedEntry is one tar header as planned; step is nil for entries that
// restore ignores (manifest.json, unknown sections).
type plannedEntry struct {
	name     string
	typeflag byte
	size     int64
	step     *PlanStep
}

func (p plannedEntry) matches(h *tar.Header) bool {
	return p.name == h.Name && p.typeflag == h.Typeflag && p.size == h.Size
}

// archiveHeader is what planning keeps of a tar header.
type archiveHeader struct {
	hdr tar.Header
}

// readArchiveManifest reads every header of the archive (at most
// maxEntries) and its one manifest.json (at most maxManifestSize bytes).
func readArchiveManifest(path string, maxEntries int) (*BackupManifest, []archiveHeader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open archive: %w", err)
	}
	defer f.Close()
	gr, err := gzip.NewReader(f)
	if err != nil {
		return nil, nil, fmt.Errorf("open gzip: %w", err)
	}
	defer gr.Close()
	tr := tar.NewReader(gr)

	var m *BackupManifest
	var headers []archiveHeader
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("read tar entry: %w", err)
		}
		if len(headers) >= maxEntries {
			return nil, nil, fmt.Errorf("archive has more than %d entries; raise --max-entries if this is expected", maxEntries)
		}
		headers = append(headers, archiveHeader{hdr: *hdr})
		if hdr.Name != "manifest.json" {
			continue
		}
		if m != nil {
			return nil, nil, errors.New("archive has more than one manifest.json")
		}
		data, err := io.ReadAll(io.LimitReader(tr, maxManifestSize+1))
		if err != nil {
			return nil, nil, fmt.Errorf("read manifest: %w", err)
		}
		if len(data) > maxManifestSize {
			return nil, nil, fmt.Errorf("manifest.json is larger than %d bytes", maxManifestSize)
		}
		if m, err = UnmarshalManifest(data); err != nil {
			return nil, nil, err
		}
	}
	if m == nil {
		return nil, nil, errors.New("manifest.json not found in archive")
	}
	return m, headers, nil
}

// PlanRestore reads the archive and decides, for every entry, what a
// restore with opts will do. It writes nothing.
func PlanRestore(opts RestoreOptions) (*RestorePlan, error) {
	maxEntries := opts.MaxEntries
	if maxEntries <= 0 {
		maxEntries = DefaultMaxEntries
	}
	maxTotal := opts.MaxTotalBytes
	if maxTotal <= 0 {
		maxTotal = DefaultMaxTotalBytes
	}
	manifest, headers, err := readArchiveManifest(opts.BackupPath, maxEntries)
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	if err := ValidateManifest(manifest); err != nil {
		return nil, fmt.Errorf("invalid backup: %w", err)
	}
	mapper := newRestoreMapper(manifest, opts)
	if err := checkRoots(mapper); err != nil {
		return nil, err
	}

	plan := &RestorePlan{Manifest: manifest, maxTotal: maxTotal}
	dests := map[PlanDestination]bool{}
	removals := map[string]bool{}
	for _, ah := range headers {
		hdr := ah.hdr
		pe := plannedEntry{name: hdr.Name, typeflag: hdr.Typeflag, size: hdr.Size}
		tgt := mapper.target(hdr.Name)
		if tgt.skip || tgt.dest != "" {
			step := planStep(&hdr, tgt)
			pe.step = &step
			switch step.Action {
			case ActSkip:
				plan.Skipped++
			case ActReject:
				plan.Rejected++
			case ActWrite:
				plan.Writes++
				plan.TotalBytes += hdr.Size
				if isSQLiteDBPath(step.Dest) {
					for _, sfx := range []string{"-wal", "-shm", "-journal"} {
						if _, err := os.Lstat(step.Dest + sfx); err == nil {
							removals[step.Dest+sfx] = true
						}
					}
				}
			}
			if step.Action != ActSkip && step.Action != ActReject && tgt.where != "" {
				dests[PlanDestination{What: tgt.what, Path: tgt.where, Outside: outside(tgt.where, opts)}] = true
			}
			plan.Steps = append(plan.Steps, step)
		}
		plan.entries = append(plan.entries, pe)
	}
	if plan.TotalBytes > maxTotal {
		return nil, fmt.Errorf("archive would write %d bytes, more than the limit of %d; raise --max-total-size if this is expected", plan.TotalBytes, maxTotal)
	}
	// entries hold pointers into Steps' copies; re-point them at Steps.
	si := 0
	for i := range plan.entries {
		if plan.entries[i].step != nil {
			plan.entries[i].step = &plan.Steps[si]
			si++
		}
	}
	for d := range dests {
		plan.Destinations = append(plan.Destinations, d)
	}
	sort.Slice(plan.Destinations, func(i, j int) bool {
		a, b := plan.Destinations[i], plan.Destinations[j]
		if a.What != b.What {
			return a.What < b.What
		}
		return a.Path < b.Path
	})
	for r := range removals {
		plan.Removals = append(plan.Removals, r)
	}
	sort.Strings(plan.Removals)
	return plan, nil
}

// planStep decides one entry's action.
func planStep(hdr *tar.Header, tgt entryTarget) PlanStep {
	step := PlanStep{Entry: hdr.Name, Dest: tgt.dest, target: tgt}
	if tgt.skip {
		step.Action, step.Reason, step.Dest = ActSkip, tgt.reason, ""
		return step
	}
	reject := func(reason string) PlanStep {
		step.Action, step.Reason = ActReject, reason
		return step
	}
	if tgt.isRoot {
		if hdr.Typeflag != tar.TypeDir {
			return reject("not a directory")
		}
		return dirStep(step, tgt, hdr, true)
	}
	if err := validateTarEntry(hdr, tgt.root, tgt.dest); err != nil {
		return reject(err.Error())
	}
	if hdr.Typeflag == tar.TypeDir {
		return dirStep(step, tgt, hdr, false)
	}
	if fi, err := os.Lstat(tgt.dest); err == nil && fi.IsDir() {
		return reject("destination is an existing directory")
	}
	step.Action, step.Mode = ActWrite, tgt.fileMode(hdr.Mode)
	return step
}

// dirStep plans a directory entry: create it when missing; an existing
// section root or manifest-named directory is kept as it is, an existing
// directory inside a section gets the restored mode.
func dirStep(step PlanStep, tgt entryTarget, hdr *tar.Header, root bool) PlanStep {
	step.Mode = tgt.dirMode(hdr.Mode)
	fi, err := os.Lstat(tgt.dest)
	switch {
	case err != nil:
		step.Action = ActMkdir
	case !fi.IsDir():
		step.Action, step.Reason = ActReject, "exists and is not a directory"
	case root || !tgt.private:
		step.Action, step.Reason = ActKeep, fmt.Sprintf("exists, mode %04o left as it is", fi.Mode().Perm())
	case fi.Mode().Perm() != step.Mode:
		step.Action, step.Reason = ActChmod, fmt.Sprintf("exists with mode %04o", fi.Mode().Perm())
	default:
		step.Action = ActKeep
	}
	return step
}

// outside reports whether p is outside --data-dir and --workspace-path.
func outside(p string, opts RestoreOptions) bool {
	for _, root := range []string{opts.DataDirPath, opts.WorkspacePath} {
		if root != "" && statedir.Within(statedir.Resolve(root), statedir.Resolve(p)) {
			return false
		}
	}
	return true
}

// Print writes the plan for a person to read before anything is written.
func (p *RestorePlan) Print(w io.Writer) {
	m := p.Manifest
	fmt.Fprintf(w, "Backup from: %s (gateway %s, format %s)\n", m.Timestamp.Format("2006-01-02 15:04:05 UTC"), m.GatewayVersion, m.Version)
	fmt.Fprintf(w, "Components: %s\n", m.Components)
	if m.ContainsSecrets {
		fmt.Fprintln(w, "This archive contains credentials (token-signing key, OAuth tokens and/or private keys).")
	}
	if len(p.Destinations) > 0 {
		fmt.Fprintln(w, "\nDestinations:")
		for _, d := range p.Destinations {
			mark := ""
			if d.Outside {
				mark = "  [outside --data-dir/--workspace-path]"
			}
			fmt.Fprintf(w, "  %-26s %s%s\n", d.What, d.Path, mark)
		}
	}
	fmt.Fprintln(w, "\nEntries:")
	for _, s := range p.Steps {
		switch s.Action {
		case ActSkip:
			fmt.Fprintf(w, "  SKIP   %s (%s)\n", s.Entry, s.Reason)
		case ActReject:
			fmt.Fprintf(w, "  REJECT %s: %s\n", s.Entry, s.Reason)
		case ActKeep:
			fmt.Fprintf(w, "  KEEP   %s -> %s (%s)\n", s.Entry, s.Dest, keepReason(s.Reason))
		case ActChmod:
			fmt.Fprintf(w, "  CHMOD  %s -> %s (%04o; %s)\n", s.Entry, s.Dest, s.Mode, s.Reason)
		default:
			fmt.Fprintf(w, "  %s %s -> %s (%04o)\n", s.Action, s.Entry, s.Dest, s.Mode)
		}
	}
	if len(p.Removals) > 0 {
		fmt.Fprintln(w, "\nStale SQLite files deleted beside restored databases:")
		for _, r := range p.Removals {
			fmt.Fprintf(w, "  DELETE %s\n", r)
		}
	}
	fmt.Fprintf(w, "\nPlan: write %d files (%s), skip %d, reject %d\n", p.Writes, formatBytes(p.TotalBytes), p.Skipped, p.Rejected)
}

func keepReason(r string) string {
	if r == "" {
		return "exists"
	}
	return r
}
