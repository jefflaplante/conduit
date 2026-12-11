package housekeeping

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// TableCount is one table's row count. Counts only: never content.
type TableCount struct {
	Name string `json:"name"`
	Rows int64  `json:"rows"`
}

// DBStats is one database's size and shape.
type DBStats struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Path      string `json:"path"`
	Member    string `json:"member,omitempty"`
	Present   bool   `json:"present"`
	Bytes     int64  `json:"bytes"`
	WALBytes  int64  `json:"wal_bytes"`
	PageSize  int64  `json:"page_size,omitempty"`
	PageCount int64  `json:"page_count,omitempty"`
	FreePages int64  `json:"free_pages,omitempty"`
	// Reclaimable is FreePages × PageSize: what a VACUUM would return.
	Reclaimable int64 `json:"reclaimable_bytes,omitempty"`
	// AutoVacuum is the file's auto_vacuum mode: none, full or
	// incremental ("mixed" for folded member databases that differ).
	AutoVacuum string       `json:"auto_vacuum,omitempty"`
	Tables     []TableCount `json:"tables,omitempty"`
	Error      string       `json:"error,omitempty"`
}

// FamilySpec names a file family to measure: every regular file under Path
// (a directory, walked) or Path itself (a file) plus "<Path>.N" rotations
// when Rotations is set.
type FamilySpec struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	Rotations bool   `json:"rotations,omitempty"`
	// Match, when set, keeps only files whose base name it accepts.
	Match func(base string) bool `json:"-"`
}

// FileFamily is a measured file family.
type FileFamily struct {
	Name      string    `json:"name"`
	Path      string    `json:"path"`
	Files     int       `json:"files"`
	Bytes     int64     `json:"bytes"`
	Oldest    time.Time `json:"oldest,omitempty"`
	Newest    time.Time `json:"newest,omitempty"`
	Truncated bool      `json:"truncated,omitempty"`
	Error     string    `json:"error,omitempty"`
}

// Inventory is a snapshot of every store.
type Inventory struct {
	Taken     time.Time    `json:"taken"`
	Databases []DBStats    `json:"databases"`
	Files     []FileFamily `json:"files"`
}

// TotalBytes sums databases (with WAL) and files.
func (inv *Inventory) TotalBytes() int64 {
	var n int64
	for _, d := range inv.Databases {
		n += d.Bytes + d.WALBytes
	}
	for _, f := range inv.Files {
		n += f.Bytes
	}
	return n
}

// Reclaimable sums the databases' free pages.
func (inv *Inventory) Reclaimable() int64 {
	var n int64
	for _, d := range inv.Databases {
		n += d.Reclaimable
	}
	return n
}

// maxTablesCounted and maxFilesWalked bound one inventory.
const (
	maxTablesCounted = 200
	maxFilesWalked   = 200_000
)

// fts5ShadowSuffixes are the tables FTS5 keeps behind a virtual table.
var fts5ShadowSuffixes = []string{"_data", "_idx", "_content", "_docsize", "_config"}

// StatDB measures one database: sizes from the files, page counts from
// PRAGMAs and row counts of ordinary tables (virtual and FTS5 shadow
// tables left out).
func StatDB(ctx context.Context, t DBTarget, open Opener) DBStats {
	st := DBStats{Name: t.Name, Kind: t.Kind, Path: t.Path, Member: t.Member}
	if fi, err := os.Stat(t.Path); err == nil {
		st.Present, st.Bytes = true, fi.Size()
	} else if t.DB == nil {
		if !errors.Is(err, fs.ErrNotExist) {
			st.Error = err.Error()
		}
		return st
	}
	st.WALBytes = fileSize(t.Path + "-wal")
	err := withDB(t, open, func(db *sql.DB) error {
		st.Present = true
		for _, p := range []struct {
			q   string
			dst *int64
		}{{`PRAGMA page_size`, &st.PageSize}, {`PRAGMA page_count`, &st.PageCount}, {`PRAGMA freelist_count`, &st.FreePages}} {
			if err := db.QueryRowContext(ctx, p.q).Scan(p.dst); err != nil {
				return err
			}
		}
		st.Reclaimable = st.FreePages * st.PageSize
		var av int
		if err := db.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&av); err != nil {
			return err
		}
		st.AutoVacuum = AutoVacuumName(av)
		tables, err := countableTables(ctx, db)
		if err != nil {
			return err
		}
		for _, name := range tables {
			var n int64
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(name)).Scan(&n); err != nil {
				return err
			}
			st.Tables = append(st.Tables, TableCount{Name: name, Rows: n})
		}
		return nil
	})
	if err != nil && !errors.Is(err, ErrMissing) {
		st.Error = err.Error()
	}
	return st
}

func countableTables(ctx context.Context, db *sql.DB) ([]string, error) {
	fts, err := FTSTables(ctx, db)
	if err != nil {
		return nil, err
	}
	shadow := map[string]bool{}
	for _, f := range fts {
		for _, s := range fts5ShadowSuffixes {
			shadow[f+s] = true
		}
	}
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master
		WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND lower(sql) NOT LIKE 'create virtual table%'
		ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		if !shadow[n] && len(out) < maxTablesCounted {
			out = append(out, n)
		}
	}
	return out, rows.Err()
}

// StatFamily measures one file family. A missing path is an empty family.
func StatFamily(spec FamilySpec) FileFamily {
	ff := FileFamily{Name: spec.Name, Path: spec.Path}
	add := func(fi fs.FileInfo) {
		if !fi.Mode().IsRegular() || (spec.Match != nil && !spec.Match(fi.Name())) {
			return
		}
		ff.Files++
		ff.Bytes += fi.Size()
		mt := fi.ModTime().UTC()
		if ff.Oldest.IsZero() || mt.Before(ff.Oldest) {
			ff.Oldest = mt
		}
		if mt.After(ff.Newest) {
			ff.Newest = mt
		}
	}
	fi, err := os.Lstat(spec.Path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			ff.Error = err.Error()
		}
		if !spec.Rotations {
			return ff
		}
	}
	if err == nil && !fi.IsDir() {
		add(fi)
	}
	if spec.Rotations {
		for i := 1; i <= 64; i++ {
			rfi, err := os.Lstat(spec.Path + "." + itoa(i))
			if err != nil {
				break
			}
			add(rfi)
		}
	}
	if err != nil || !fi.IsDir() {
		return ff
	}
	seen := 0
	walkErr := filepath.WalkDir(spec.Path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entry: skip, keep counting the rest
		}
		if d.Type()&fs.ModeSymlink != 0 || d.IsDir() {
			return nil
		}
		if seen++; seen > maxFilesWalked {
			ff.Truncated = true
			return fs.SkipAll
		}
		if info, err := d.Info(); err == nil {
			add(info)
		}
		return nil
	})
	if walkErr != nil {
		ff.Error = walkErr.Error()
	}
	return ff
}

func itoa(i int) string { return strconv.Itoa(i) }

// Collector gathers an Inventory.
type Collector struct {
	Targets  func() []DBTarget
	Open     Opener
	Families func() []FamilySpec
	Now      func() time.Time
}

// Collect measures every database and file family.
func (c *Collector) Collect(ctx context.Context) *Inventory {
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	inv := &Inventory{Taken: now().UTC()}
	if c.Targets != nil {
		for _, t := range c.Targets() {
			if ctx.Err() != nil {
				inv.Databases = append(inv.Databases, DBStats{Name: t.Name, Kind: t.Kind, Path: t.Path, Error: ctx.Err().Error()})
				continue
			}
			inv.Databases = append(inv.Databases, StatDB(ctx, t, c.Open))
		}
	}
	if c.Families != nil {
		for _, f := range c.Families() {
			inv.Files = append(inv.Files, StatFamily(f))
		}
	}
	return inv
}

// InventoryTask is `inventory`: it records a snapshot so the report can
// show growth between runs.
type InventoryTask struct{ Collector *Collector }

func (t *InventoryTask) Spec() Spec {
	return Spec{
		Name:        "inventory",
		Description: "Measure every database and file family (sizes, row counts, ages) for the report's growth figures",
		Touches:     []string{"nothing (reads sizes and counts)"},
		Every:       24 * time.Hour, Policy: PolicyOn,
	}
}

func (t *InventoryTask) Run(ctx context.Context, _ bool) Result {
	inv := t.Collector.Collect(ctx)
	// The run history keeps the inventory with members' databases folded
	// into one entry: no member id outlives the member in gateway.db.
	folded := inv.ForHistory()
	var errs []string
	for _, d := range folded.Databases {
		if d.Error != "" {
			errs = append(errs, d.Name+": "+d.Error)
		}
	}
	res := Result{OK: len(errs) == 0, Details: folded}
	res.Summary = "measured " + itoa(len(inv.Databases)) + " database(s) and " + itoa(len(inv.Files)) +
		" file families, " + HumanBytes(inv.TotalBytes()) + " in all, " + HumanBytes(inv.Reclaimable()) + " reclaimable"
	if len(errs) > 0 {
		res.Summary += "; errors: " + strings.Join(errs, "; ")
	}
	return res
}

// HumanBytes formats n with a binary unit.
func HumanBytes(n int64) string {
	if n < 0 {
		return "-" + HumanBytes(-n)
	}
	const unit = 1024
	if n < unit {
		return itoa(int(n)) + " B"
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	whole := n / div
	tenth := (n % div) * 10 / div
	return itoa(int(whole)) + "." + itoa(int(tenth)) + " " + string("KMGTP"[exp]) + "iB"
}

// MemberBrainsName is the one entry members' databases fold into in a
// recorded inventory.
const MemberBrainsName = "member_brains"

// ForHistory returns a copy of inv with every member's database folded into
// one MemberBrainsName entry (sizes and page counts summed, no ids, no
// paths, no table list), for the run history and the report. Folding an
// already folded inventory changes nothing.
func (inv *Inventory) ForHistory() *Inventory {
	out := &Inventory{Taken: inv.Taken, Files: append([]FileFamily(nil), inv.Files...)}
	var agg *DBStats
	for _, d := range inv.Databases {
		if d.Kind != KindMemberBrain {
			out.Databases = append(out.Databases, d)
			continue
		}
		if agg == nil {
			out.Databases = append(out.Databases, DBStats{Name: MemberBrainsName, Kind: KindMemberBrain})
			agg = &out.Databases[len(out.Databases)-1]
		}
		agg.Present = agg.Present || d.Present
		agg.Bytes += d.Bytes
		agg.WALBytes += d.WALBytes
		agg.PageCount += d.PageCount
		agg.FreePages += d.FreePages
		agg.Reclaimable += d.Reclaimable
		switch {
		case agg.AutoVacuum == "":
			agg.AutoVacuum = d.AutoVacuum
		case d.AutoVacuum != "" && d.AutoVacuum != agg.AutoVacuum:
			agg.AutoVacuum = "mixed"
		}
		if d.Error != "" {
			agg.Error = "a member database could not be measured"
		}
	}
	return out
}
