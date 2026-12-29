package house

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// DirName is the directory of the plans in the data directory.
const DirName = "houses"

// MaxPlans is how many plans are kept.
const MaxPlans = 8

// ErrNoPlan: no plan is stored under this id.
var ErrNoPlan = errors.New("no plan is stored for this house")

// Files are the stored plans: <dir>/<id>.json, 0600 in a 0700 directory.
// The CLI writes them; the gateway reads each again when it changed.
type Files struct {
	dir string

	mu    sync.Mutex
	plans map[string]*loaded
}

type loaded struct {
	mod  time.Time
	size int64
	plan *Plan
	zip  []byte
	err  error
}

// NewFiles returns the plans below dataDir. Nothing is created.
func NewFiles(dataDir string) *Files {
	return &Files{dir: filepath.Join(dataDir, DirName), plans: map[string]*loaded{}}
}

// Dir is the plans' directory.
func (f *Files) Dir() string { return f.dir }

func (f *Files) path(id string) string { return filepath.Join(f.dir, id+".json") }

// IDs lists the houses with a plan file, sorted.
func (f *Files) IDs() ([]string, error) {
	entries, err := os.ReadDir(f.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		id, isPlan := strings.CutSuffix(e.Name(), ".json")
		if isPlan && ValidID(id) && e.Type().IsRegular() {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Plan returns a house's plan, and Zipped the same gzipped.
func (f *Files) Plan(id string) (*Plan, error) {
	l, err := f.load(id)
	if err != nil {
		return nil, err
	}
	return l.plan, nil
}

// Zipped returns the plan with its raw text gzipped.
func (f *Files) Zipped(id string) (*Plan, []byte, error) {
	l, err := f.load(id)
	if err != nil {
		return nil, nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if l.zip == nil {
		var b bytes.Buffer
		w := gzip.NewWriter(&b)
		_, _ = w.Write(l.plan.Raw)
		if err := w.Close(); err != nil {
			return nil, nil, err
		}
		l.zip = b.Bytes()
	}
	return l.plan, l.zip, nil
}

func (f *Files) load(id string) (*loaded, error) {
	if !ValidID(id) {
		return nil, ErrNoPlan
	}
	st, err := os.Lstat(f.path(id))
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !st.Mode().IsRegular()) {
		f.mu.Lock()
		delete(f.plans, id)
		f.mu.Unlock()
		return nil, ErrNoPlan
	}
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if l := f.plans[id]; l != nil && l.mod.Equal(st.ModTime()) && l.size == st.Size() {
		return l, l.err
	}
	l := &loaded{mod: st.ModTime(), size: st.Size()}
	raw, err := readBounded(f.path(id))
	if err == nil {
		l.plan, err = Parse(raw)
	}
	l.err = err
	f.plans[id] = l
	return l, err
}

func readBounded(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, MaxPlanBytes+1))
	if err == nil && len(raw) > MaxPlanBytes {
		err = fmt.Errorf("the plan is larger than %d MiB", MaxPlanBytes>>20)
	}
	return raw, err
}

// Import validates the file at path and stores it as id's plan, replacing
// the one there was.
func (f *Files) Import(id, path string) (*Plan, error) {
	if !ValidID(id) {
		return nil, errors.New("a house id is 1 to 40 of a-z, 0-9, _ and -, starting with a letter or digit")
	}
	raw, err := readBounded(path)
	if err != nil {
		return nil, err
	}
	plan, err := Parse(raw)
	if err != nil {
		return nil, err
	}
	ids, err := f.IDs()
	if err != nil {
		return nil, err
	}
	known := false
	for _, have := range ids {
		known = known || have == id
	}
	if !known && len(ids) >= MaxPlans {
		return nil, fmt.Errorf("%d plans are stored already; remove one first", MaxPlans)
	}
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(f.dir, 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(f.dir, ".import-*") // 0600
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(raw)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	return plan, os.Rename(tmp.Name(), f.path(id))
}

// Remove deletes id's plan. Where its devices are is kept.
func (f *Files) Remove(id string) error {
	if !ValidID(id) {
		return ErrNoPlan
	}
	err := os.Remove(f.path(id))
	if errors.Is(err, fs.ErrNotExist) {
		return ErrNoPlan
	}
	return err
}
