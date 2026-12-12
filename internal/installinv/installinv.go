// Package installinv builds a read-only inventory of a Conduit install:
// every file under the install directory, the data directory and the
// workspace is put in exactly one class, with the evidence for it.
//
// The caller (cmd/gateway/install.go) supplies what Conduit knows: the
// roots, path claims derived from the loaded config (databases, credentials,
// workspace core files) and the texts that can name a file (config, cron
// jobs, HEARTBEAT.md, the systemd unit). This package walks, classifies and
// folds directories whose contents share one class into one entry.
//
// It never writes, never opens a database with a driver, never follows a
// symlink and never returns file contents: only names, sizes, times, modes
// and the name of the source that mentions a path. Files it reads (the
// first bytes for the kind, small scripts to follow references) are opened
// without updating their access time where the system allows it, so a run
// does not destroy the "last accessed" evidence of the next one.
//
// The package is stdlib-only.
package installinv

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Class says what a file is to the install.
type Class string

const (
	// ClassOwned: Conduit creates and manages it.
	ClassOwned Class = "owned"
	// ClassReferenced: something live names it (the config, a cron job, the
	// heartbeat file, a skill, the systemd unit, a script one of them runs).
	ClassReferenced Class = "referenced"
	// ClassWorkspace: workspace content the prompt or the agent's memory
	// loads (core files, memory/, skills).
	ClassWorkspace Class = "workspace"
	// ClassCruft: matches a known leftover pattern. A candidate, not a
	// verdict.
	ClassCruft Class = "cruft"
	// ClassUnknown: none of the above.
	ClassUnknown Class = "unknown"
)

// Classes lists the classes in report order.
var Classes = []Class{ClassOwned, ClassWorkspace, ClassReferenced, ClassCruft, ClassUnknown}

// Root is one directory tree to inventory.
type Root struct {
	Name string `json:"name"` // install, data, workspace, or a caller's name
	Path string `json:"path"`
}

// Claim says what the caller knows about a path. A directory claim covers
// its subtree. Where claims nest, the longest path wins; among equal paths
// the first.
type Claim struct {
	Path   string
	Class  Class
	Reason string
	Secret bool
}

// Source is a text that can name files. A strong source makes the files it
// names referenced; a weak one (memory notes) is only listed as a mention.
type Source struct {
	Name string
	Text string
	Weak bool
}

// Options configures Build.
type Options struct {
	Roots   []Root
	Claims  []Claim
	Sources []Source
	// ConfigPath is the config file: files named "<base>.<anything>" next
	// to it that no claim covers are config copies.
	ConfigPath string
	// Databases are the live database files. "<db>.backup.<timestamp>"
	// files beside them are maintenance backups: the newest KeepDBBackups
	// are owned, older ones cruft (0 keeps all). A SQLite file elsewhere
	// with one of their names is a stray database.
	Databases     []string
	KeepDBBackups int
	// Home is the home directory, for "~/..." mentions.
	Home string
	// MaxFollowBytes bounds the files read to follow references (a script a
	// cron job runs may name another). Default 256 KiB.
	MaxFollowBytes int64
}

// Entry is one file, or one directory whose contents share a class.
type Entry struct {
	Path string `json:"path"`
	Root string `json:"root"`
	Rel  string `json:"rel"`
	Dir  bool   `json:"dir,omitempty"`
	// Class and Reason: the verdict and why.
	Class  Class  `json:"class"`
	Reason string `json:"reason,omitempty"`
	// Kind is what the file looks like: sqlite, executable, script,
	// git checkout, dependency tree, symlink, empty directory.
	Kind  string `json:"kind,omitempty"`
	Files int    `json:"files"`
	Bytes int64  `json:"bytes"`
	// Modified and Accessed are the newest times in the entry. Accessed is
	// only as good as the file system's atime policy (relatime, noatime).
	Modified *time.Time `json:"modified,omitempty"`
	Accessed *time.Time `json:"accessed,omitempty"`
	Mode     string     `json:"mode,omitempty"`
	Secret   bool       `json:"secret,omitempty"`
	// Mentions names weak sources (memory notes) that mention the path or,
	// marked "(by name)", only its file name.
	Mentions []string `json:"mentions,omitempty"`
}

// ClassTotal sums one class in one root.
type ClassTotal struct {
	Files int   `json:"files"`
	Bytes int64 `json:"bytes"`
}

// RootSummary is one root's totals.
type RootSummary struct {
	Root
	Files   int                  `json:"files"`
	Bytes   int64                `json:"bytes"`
	ByClass map[Class]ClassTotal `json:"by_class"`
}

// Report is the inventory.
type Report struct {
	GeneratedAt time.Time     `json:"generated_at"`
	Roots       []RootSummary `json:"roots"`
	Entries     []Entry       `json:"entries"`
	// Warnings are findings that are not about cruft: credentials readable
	// by group or other, paths that could not be read.
	Warnings []string `json:"warnings,omitempty"`
	// Notes say what was not checked and why.
	Notes []string `json:"notes,omitempty"`
}

// node is one walked path.
type node struct {
	path     string
	rel      string
	root     int
	dir      bool
	opaque   bool // a directory reported as one unit, never looked into
	children []*node

	class  Class
	reason string
	kind   string
	secret bool
	files  int
	bytes  int64
	mod    time.Time
	acc    time.Time
	mode   fs.FileMode
	weak   []string
}

type builder struct {
	opts     Options
	roots    []Root // resolved, in the caller's order
	claims   []Claim
	dbs      map[string]bool
	dbNames  map[string]bool
	rep      *Report
	leaves   []*node
	keepBkp  map[string]bool // maintenance backups that are kept
	maxRead  int64
	warnOnce map[string]bool
}

// Build walks the roots and returns the inventory. A root that does not
// exist is noted and skipped; an unreadable path becomes a warning.
func Build(opts Options, now time.Time) (*Report, error) {
	b := &builder{opts: opts, rep: &Report{GeneratedAt: now.UTC(), Entries: []Entry{}},
		dbs: map[string]bool{}, dbNames: map[string]bool{}, keepBkp: map[string]bool{}, warnOnce: map[string]bool{},
		maxRead: opts.MaxFollowBytes}
	if b.maxRead <= 0 {
		b.maxRead = 256 << 10
	}
	seen := map[string]bool{}
	for _, r := range opts.Roots {
		p := resolve(r.Path)
		fi, err := os.Stat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			b.rep.Notes = append(b.rep.Notes, fmt.Sprintf("%s root %s does not exist", r.Name, r.Path))
			continue
		case err != nil:
			return nil, fmt.Errorf("%s root: %w", r.Name, err)
		case !fi.IsDir():
			return nil, fmt.Errorf("%s root %s is not a directory", r.Name, p)
		case seen[p]:
			b.rep.Notes = append(b.rep.Notes, fmt.Sprintf("%s root %s is the same directory as an earlier root", r.Name, r.Path))
			continue
		}
		seen[p] = true
		b.roots = append(b.roots, Root{Name: r.Name, Path: p})
	}
	if len(b.roots) == 0 {
		return nil, errors.New("no root directory exists")
	}
	for _, c := range opts.Claims {
		if c.Path == "" {
			continue
		}
		c.Path = resolve(c.Path)
		b.claims = append(b.claims, c)
	}
	// Longest path first, so the first match is the most specific.
	sort.SliceStable(b.claims, func(i, j int) bool { return len(b.claims[i].Path) > len(b.claims[j].Path) })
	for _, d := range opts.Databases {
		if d == "" {
			continue
		}
		d = resolve(d)
		b.dbs[d] = true
		b.dbNames[filepath.Base(d)] = true
	}
	b.planDBBackups()

	tops := make([]*node, len(b.roots))
	for i, r := range b.roots {
		tops[i] = &node{path: r.Path, rel: ".", root: i, dir: true}
		b.walk(tops[i])
	}
	b.classify()
	for i, top := range tops {
		sum := RootSummary{Root: b.roots[i], ByClass: map[Class]ClassTotal{}}
		b.emit(top, &sum)
		b.rep.Roots = append(b.rep.Roots, sum)
	}
	sort.SliceStable(b.rep.Entries, func(i, j int) bool {
		a, c := b.rep.Entries[i], b.rep.Entries[j]
		if a.Root != c.Root {
			return rootOrder(b.roots, a.Root) < rootOrder(b.roots, c.Root)
		}
		return a.Rel < c.Rel
	})
	sort.Strings(b.rep.Warnings)
	return b.rep, nil
}

func rootOrder(roots []Root, name string) int {
	for i, r := range roots {
		if r.Name == name {
			return i
		}
	}
	return len(roots)
}

// resolve makes p absolute and resolves the symlinks in its existing part.
func resolve(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	var rest []string
	for cur := abs; ; {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(append([]string{r}, rest...)...)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return abs
		}
		rest = append([]string{filepath.Base(cur)}, rest...)
		cur = parent
	}
}

// within reports whether p is root or lies under it.
func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

func (b *builder) warn(msg string) {
	if !b.warnOnce[msg] {
		b.warnOnce[msg] = true
		b.rep.Warnings = append(b.rep.Warnings, msg)
	}
}

// isRoot reports whether p is another root than idx (walked on its own).
func (b *builder) isOtherRoot(p string, idx int) bool {
	for i, r := range b.roots {
		if i != idx && r.Path == p {
			return true
		}
	}
	return false
}

// holdsSpecial reports whether a root, a claim or a live database lies
// strictly inside dir: such a directory is never treated as one unit.
func (b *builder) holdsSpecial(dir string) bool {
	inside := func(p string) bool { return p != dir && within(dir, p) }
	for _, r := range b.roots {
		if inside(r.Path) {
			return true
		}
	}
	for _, c := range b.claims {
		if inside(c.Path) {
			return true
		}
	}
	for d := range b.dbs {
		if inside(d) {
			return true
		}
	}
	return false
}

// opaqueKind says whether a directory is reported as one unit and what it
// is: version control data, dependency trees, checkouts, and the leftover
// directories of upgrades.
func (b *builder) opaqueKind(n *node, entries []fs.DirEntry) string {
	name := filepath.Base(n.path)
	if b.holdsSpecial(n.path) {
		return ""
	}
	switch {
	case name == ".git":
		return "git data"
	case name == "node_modules" || name == ".venv" || name == "venv" || name == "__pycache__" || name == ".cache":
		return "dependency tree"
	case strings.HasPrefix(name, "conduit-pre-upgrade-") || strings.HasSuffix(name, ".failed-upgrade"):
		return "upgrade leftover"
	case name == QuarantineDir && filepath.Dir(n.path) == b.roots[n.root].Path:
		return quarantineKind
	}
	for _, e := range entries {
		if e.Name() == ".git" {
			return "git checkout"
		}
	}
	return ""
}

func (b *builder) walk(n *node) {
	entries, err := os.ReadDir(n.path)
	if err != nil {
		b.warn(fmt.Sprintf("could not read directory %s: %v", n.path, errText(err)))
		return
	}
	if n.rel != "." {
		if kind := b.opaqueKind(n, entries); kind != "" {
			n.opaque, n.kind = true, kind
			b.measure(n)
			b.leaves = append(b.leaves, n)
			return
		}
	}
	if fi, err := os.Lstat(n.path); err == nil {
		n.mode = fi.Mode()
	}
	for _, e := range entries {
		p := filepath.Join(n.path, e.Name())
		if b.isOtherRoot(p, n.root) {
			continue
		}
		c := &node{path: p, rel: relTo(b.roots[n.root].Path, p), root: n.root}
		n.children = append(n.children, c)
		if e.IsDir() {
			c.dir = true
			b.walk(c)
			continue
		}
		info, err := e.Info()
		if err != nil {
			b.warn(fmt.Sprintf("could not stat %s: %v", p, errText(err)))
			continue
		}
		c.files, c.bytes, c.mod, c.acc, c.mode = 1, info.Size(), info.ModTime(), accessTime(info), info.Mode()
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			c.kind, c.bytes = "symlink", 0
		case !info.Mode().IsRegular():
			c.kind, c.bytes = "special file", 0
		}
		b.leaves = append(b.leaves, c)
	}
	if len(n.children) == 0 && n.rel != "." {
		n.kind = "empty directory"
		if fi, err := os.Lstat(n.path); err == nil {
			n.mod = fi.ModTime()
		}
		b.leaves = append(b.leaves, n)
	}
}

// measure sums an opaque directory without classifying what is in it.
func (b *builder) measure(n *node) {
	_ = filepath.WalkDir(n.path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			b.warn(fmt.Sprintf("could not read %s: %v", p, errText(err)))
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p == n.path {
				n.mode = info.Mode()
			}
			return nil
		}
		n.files++
		if info.Mode().IsRegular() {
			n.bytes += info.Size()
		}
		if info.ModTime().After(n.mod) {
			n.mod = info.ModTime()
		}
		if a := accessTime(info); a.After(n.acc) {
			n.acc = a
		}
		return nil
	})
}

func relTo(root, p string) string {
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return p
	}
	return filepath.ToSlash(rel)
}

// errText keeps an error to its cause: the path is already in the message.
func errText(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

// emit turns the classified tree under n into entries, folding a directory
// whose leaves all share one class and reason into one entry.
func (b *builder) emit(n *node, sum *RootSummary) {
	if n.rel != "." {
		if u, ok := b.uniform(n); ok {
			b.add(u, sum)
			return
		}
	}
	// A mixed directory: its plain files that share class and reason are
	// listed as one "<dir>/*" entry once there are many of them.
	type key struct {
		class  Class
		reason string
	}
	groups := map[key][]*node{}
	for _, c := range n.children {
		if len(c.children) == 0 && !c.dir && c.class != "" && c.class != ClassCruft && c.kind == "" {
			k := key{c.class, c.reason}
			groups[k] = append(groups[k], c)
		}
	}
	grouped := map[*node]bool{}
	for _, members := range groups {
		if len(members) < foldFiles {
			continue
		}
		g := &node{path: filepath.Join(n.path, "*"), root: n.root, class: members[0].class, reason: members[0].reason,
			kind: fmt.Sprintf("%d files directly in this directory", len(members))}
		g.rel = relTo(b.roots[n.root].Path, g.path)
		seenWeak := map[string]bool{}
		for _, m := range members {
			grouped[m] = true
			g.files += m.files
			g.bytes += m.bytes
			g.secret = g.secret || m.secret
			if m.mod.After(g.mod) {
				g.mod = m.mod
			}
			if m.acc.After(g.acc) {
				g.acc = m.acc
			}
			for _, w := range m.weak {
				if !seenWeak[w] && len(g.weak) < maxMentions {
					seenWeak[w] = true
					g.weak = append(g.weak, w)
				}
			}
		}
		b.add(g, sum)
	}
	for _, c := range n.children {
		if !grouped[c] {
			b.emit(c, sum)
		}
	}
}

// foldFiles is how many like files directly in a mixed directory become
// one entry.
const foldFiles = 12

// uniform returns n as one unit when it is a leaf, or a directory whose
// leaves share class and reason.
func (b *builder) uniform(n *node) (*node, bool) {
	if len(n.children) == 0 {
		if n.class == "" { // an unreadable directory
			return nil, false
		}
		return n, true
	}
	// A directory is folded only when it reads the same as its parts: one
	// that holds a unit reported by kind (a checkout, an empty directory)
	// or a leftover is listed by those parts, so each keeps its own line.
	for _, c := range n.children {
		if c.opaque || c.kind == "empty directory" || (len(c.children) == 0 && c.class == ClassCruft) {
			return nil, false
		}
	}
	out := &node{path: n.path, rel: n.rel, root: n.root, dir: true, mode: n.mode}
	seenWeak := map[string]bool{}
	for i, c := range n.children {
		u, ok := b.uniform(c)
		if !ok {
			return nil, false
		}
		if i == 0 {
			out.class, out.reason = u.class, u.reason
		} else if u.class != out.class || u.reason != out.reason {
			return nil, false
		}
		out.files += u.files
		out.bytes += u.bytes
		out.secret = out.secret || u.secret
		if u.mod.After(out.mod) {
			out.mod = u.mod
		}
		if u.acc.After(out.acc) {
			out.acc = u.acc
		}
		for _, w := range u.weak {
			if !seenWeak[w] && len(out.weak) < maxMentions {
				seenWeak[w] = true
				out.weak = append(out.weak, w)
			}
		}
	}
	return out, true
}

const maxMentions = 5

func (b *builder) add(n *node, sum *RootSummary) {
	e := Entry{Path: n.path, Root: b.roots[n.root].Name, Rel: n.rel, Dir: n.dir, Class: n.class, Reason: n.reason,
		Kind: n.kind, Files: n.files, Bytes: n.bytes, Secret: n.secret, Mentions: n.weak}
	if !n.mod.IsZero() {
		t := n.mod.UTC()
		e.Modified = &t
	}
	if !n.acc.IsZero() {
		t := n.acc.UTC()
		e.Accessed = &t
	}
	if n.mode != 0 {
		e.Mode = fmt.Sprintf("%04o", n.mode.Perm())
	}
	b.rep.Entries = append(b.rep.Entries, e)
	sum.Files += n.files
	sum.Bytes += n.bytes
	t := sum.ByClass[n.class]
	t.Files += n.files
	t.Bytes += n.bytes
	sum.ByClass[n.class] = t
}
