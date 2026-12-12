package installinv

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// classify gives every leaf its class, in this order: the caller's claims
// (and what follows from them: sidecars, kept maintenance backups), then
// references from strong sources followed through the scripts they name,
// then the leftover patterns, then unknown.
func (b *builder) classify() {
	var open []*node
	for _, n := range b.leaves {
		switch c, ok := b.claimFor(n.path); {
		case ok && c.Class == ClassWorkspace && c.Path != n.path && !n.dir && copyOfSibling(n.path) != "":
			// A directory of notes does not make a dated copy in it a note.
			n.class, n.reason = ClassCruft, "dated or backup copy of "+copyOfSibling(n.path)
		case ok:
			n.class, n.reason, n.secret = c.Class, c.Reason, c.Secret
		case b.liveSidecar(n.path) != "":
			n.class, n.reason = ClassOwned, "SQLite sidecar of "+b.liveSidecar(n.path)
		case b.keepBkp[n.path]:
			n.class, n.reason = ClassOwned, "maintenance database backup (within keep_backups)"
		default:
			open = append(open, n)
		}
	}

	var weak []Source
	var queue []Source
	for _, s := range b.opts.Sources {
		if s.Weak {
			weak = append(weak, s)
		} else {
			queue = append(queue, s)
		}
	}
	for _, n := range open {
		if n.kind == "" && !n.dir {
			n.kind = b.fileKind(n)
		}
	}
	names := map[string][]string{} // file name → sources that hold it
	inDir := map[*node]string{}    // leaf → "its directory <rel> is named by <source>"
	followed := 0
	for len(queue) > 0 {
		src := queue[0]
		queue = queue[1:]
		set := scanMentions(src.Text, b.opts.Home)
		for name := range set.names {
			names[name] = append(names[name], src.Name)
		}
		for _, n := range open {
			if n.class != "" {
				continue
			}
			exact, dir := b.mentioned(n, set)
			if !exact {
				if dir != "" && inDir[n] == "" {
					inDir[n] = "its directory " + dir + "/ is named by " + src.Name
				}
				continue
			}
			n.class, n.reason = ClassReferenced, "named by "+src.Name
			// A script a live source runs may name further files.
			if text, ok := b.followable(n); ok && followed < maxFollowed {
				followed++
				queue = append(queue, Source{Name: b.roots[n.root].Name + ":" + n.rel, Text: text})
			}
		}
	}
	if followed >= maxFollowed {
		b.rep.Notes = append(b.rep.Notes, fmt.Sprintf("references were followed through %d files only; more were named", maxFollowed))
	}

	weakSets := make([]*mentionSet, len(weak))
	for i, s := range weak {
		weakSets[i] = scanMentions(s.Text, b.opts.Home)
		for name := range weakSets[i].names {
			names[name] = append(names[name], s.Name)
		}
	}
	for _, n := range open {
		if n.class != "" {
			continue
		}
		// A directory being named says little about each file in it (a
		// scripts directory a cron job changes into): that is evidence on
		// an unknown file, and never shelters a leftover.
		if n.kind == "empty directory" && (inDir[n] != "" || strings.HasSuffix(filepath.Base(n.path), ".lock")) {
			// An empty directory inside a tree a live source names is
			// most likely that program's (a metrics store's snapshot
			// directory), and a .lock directory is a lock.
			n.class, n.reason = ClassUnknown, inDir[n]
		} else if reason := b.cruft(n); reason != "" {
			n.class, n.reason = ClassCruft, reason
		} else {
			n.class, n.reason = ClassUnknown, inDir[n]
		}
		seen := map[string]bool{}
		add := func(s string) {
			if !seen[s] && len(n.weak) < maxMentions {
				seen[s] = true
				n.weak = append(n.weak, s)
			}
		}
		for i, set := range weakSets {
			if exact, _ := b.mentioned(n, set); exact {
				add(weak[i].Name)
			}
		}
		if base := filepath.Base(n.path); nameWorthMatching(base) && !commonNames[strings.ToLower(base)] {
			srcs := append([]string(nil), names[base]...)
			sort.Strings(srcs)
			for _, s := range srcs {
				if !seen[s] {
					add(s + " (by name)")
				}
			}
		}
		if !n.dir && !n.secret && looksSecret(filepath.Base(n.path)) {
			n.secret = true
		}
	}

	for _, n := range b.leaves {
		if n.secret && !n.dir && n.mode.IsRegular() && n.mode.Perm()&0o077 != 0 && !publicByNature(filepath.Base(n.path)) {
			b.warn(fmt.Sprintf("credential readable by group or other (mode %04o): %s", n.mode.Perm(), n.path))
		}
	}
}

// maxFollowed bounds how many referenced files are read to follow
// references further.
const maxFollowed = 500

func (b *builder) claimFor(p string) (Claim, bool) {
	for _, c := range b.claims { // longest first
		if within(c.Path, p) {
			return c, true
		}
	}
	return Claim{}, false
}

var sidecarSuffixes = []string{"-wal", "-shm", "-journal"}

// liveSidecar returns the base name of the live database p is a sidecar of.
func (b *builder) liveSidecar(p string) string {
	for _, sfx := range sidecarSuffixes {
		if db := strings.TrimSuffix(p, sfx); db != p && (b.dbs[db] || b.ownedFile(db)) {
			return filepath.Base(db)
		}
	}
	return ""
}

// ownedFile reports whether an owned claim names exactly p.
func (b *builder) ownedFile(p string) bool {
	for _, c := range b.claims {
		if c.Path == p && c.Class == ClassOwned {
			return true
		}
	}
	return false
}

// planDBBackups decides which "<db>.backup.<timestamp>" files are kept.
func (b *builder) planDBBackups() {
	for db := range b.dbs {
		entries, err := os.ReadDir(filepath.Dir(db))
		if err != nil {
			continue
		}
		prefix := filepath.Base(db) + ".backup."
		var found []string
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), prefix) && e.Type().IsRegular() {
				found = append(found, e.Name())
			}
		}
		sort.Sort(sort.Reverse(sort.StringSlice(found))) // timestamps sort newest first
		for i, name := range found {
			if b.opts.KeepDBBackups <= 0 || i < b.opts.KeepDBBackups {
				b.keepBkp[filepath.Join(filepath.Dir(db), name)] = true
			}
		}
	}
}

// mentionSet is what one text names: whole paths, and bare file names.
type mentionSet struct {
	paths map[string]bool
	names map[string]bool
}

// isPathByte reports whether c can be part of a path as written in a
// config, a script or a note. Paths with spaces are not recognised.
func isPathByte(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c >= 0x80:
		return true
	}
	return strings.IndexByte("_-./~+@", c) >= 0
}

// scanMentions collects the paths and file names text holds. An absolute
// path counts as written; a relative one also by its trailing parts of two
// or more segments ("workspace/scripts/x.sh" names "scripts/x.sh" too),
// since the text does not say which directory it is relative to.
func scanMentions(text, home string) *mentionSet {
	set := &mentionSet{paths: map[string]bool{}, names: map[string]bool{}}
	for i := 0; i < len(text); {
		if !isPathByte(text[i]) {
			i++
			continue
		}
		j := i
		for j < len(text) && isPathByte(text[j]) {
			j++
		}
		tok := strings.TrimRight(text[i:j], ".-+@")
		i = j
		if len(tok) < 3 || len(tok) > 1024 {
			continue
		}
		if !strings.Contains(tok, "/") {
			if nameWorthMatching(tok) {
				set.names[tok] = true
			}
			continue
		}
		if home != "" && (tok == "~" || strings.HasPrefix(tok, "~/")) {
			tok = home + strings.TrimPrefix(tok, "~")
		}
		abs := strings.HasPrefix(tok, "/")
		var segs []string
		for _, s := range strings.Split(tok, "/") {
			if s != "" && s != "." {
				segs = append(segs, s)
			}
		}
		if len(segs) == 0 || len(segs) > 32 {
			continue
		}
		if last := segs[len(segs)-1]; nameWorthMatching(last) {
			set.names[last] = true
		}
		if abs {
			set.paths["/"+strings.Join(segs, "/")] = true
			continue
		}
		for k := 0; k+2 <= len(segs); k++ {
			set.paths[strings.Join(segs[k:], "/")] = true
		}
	}
	return set
}

// nameWorthMatching keeps bare-name matches to names that are unlikely to
// be ordinary words: at least five characters with an extension.
func nameWorthMatching(name string) bool {
	dot := strings.LastIndexByte(name, '.')
	return len(name) >= 5 && dot > 0 && dot < len(name)-1
}

// commonNames are file names found in most directories: a text that holds
// one says nothing about a particular file.
var commonNames = map[string]bool{
	"readme.md": true, "license.md": true, "changelog.md": true, "index.html": true, "index.js": true,
	"main.go": true, "main.py": true, "__init__.py": true, "config.json": true, "package.json": true,
	"go.mod": true, "go.sum": true, "skill.md": true, "requirements.txt": true, ".gitignore": true,
}

// publicByNature reports whether a file under a credential directory is
// meant to be readable: certificates, public keys, authorized_keys.
func publicByNature(name string) bool {
	name = strings.ToLower(name)
	return strings.HasSuffix(name, ".crt") || strings.HasSuffix(name, ".pub") || name == "cert.pem" ||
		name == "fullchain.pem" || name == "authorized_keys" || name == "known_hosts"
}

// mentioned reports whether set names n by its own path (exact), and
// otherwise the root-relative directory above it (below the root) that the
// set names, "" when none.
func (b *builder) mentioned(n *node, set *mentionSet) (exact bool, dir string) {
	if set.paths[n.path] || (strings.Contains(n.rel, "/") && set.paths[n.rel]) {
		return true, ""
	}
	root := b.roots[n.root].Path
	for d := filepath.Dir(n.path); d != root && within(root, d); d = filepath.Dir(d) {
		rel := relTo(root, d)
		if set.paths[d] || (strings.Contains(rel, "/") && set.paths[rel]) {
			return false, rel
		}
	}
	return false, ""
}

var copySuffixRe = regexp.MustCompile(`(?i)^(bak|backup|old|orig|pre|copy|save|prev|\d{6,})([^a-z]|$)`)

// copyOfSibling returns the name of the file next to p that p is a dated or
// backup copy of ("x.json.bak-20260101" beside "x.json"), or "".
func copyOfSibling(p string) string {
	name, dir := filepath.Base(p), filepath.Dir(p)
	for i := len(name) - 2; i > 0; i-- {
		if name[i] != '.' && name[i] != '-' && name[i] != '_' {
			continue
		}
		if !copySuffixRe.MatchString(name[i+1:]) {
			continue
		}
		if fi, err := os.Lstat(filepath.Join(dir, name[:i])); err == nil && fi.Mode().IsRegular() {
			return name[:i]
		}
	}
	return ""
}

// ReadQuiet returns a regular file's text when it is at most limit bytes
// and holds no NUL byte, without updating its access time where the system
// allows it. Callers use it for the sources they pass to Build.
func ReadQuiet(path string, limit int64) (string, bool) {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > limit {
		return "", false
	}
	f, err := openQuiet(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(data)) > limit || bytes.IndexByte(data, 0) >= 0 {
		return "", false
	}
	return string(data), true
}

// followable returns the text of a small regular text file.
func (b *builder) followable(n *node) (string, bool) {
	if n.dir || n.bytes == 0 {
		return "", false
	}
	return ReadQuiet(n.path, b.maxRead)
}

// fileKind looks at a file's first bytes.
func (b *builder) fileKind(n *node) string {
	if !n.mode.IsRegular() || n.bytes < 2 {
		return ""
	}
	f, err := openQuiet(n.path)
	if err != nil {
		return ""
	}
	defer f.Close()
	head := make([]byte, 16)
	k, _ := io.ReadFull(f, head)
	head = head[:k]
	switch {
	case bytes.Equal(head, []byte("SQLite format 3\x00")):
		return "sqlite"
	case bytes.HasPrefix(head, []byte("\x7fELF")),
		bytes.HasPrefix(head, []byte{0xcf, 0xfa, 0xed, 0xfe}), bytes.HasPrefix(head, []byte{0xfe, 0xed, 0xfa, 0xcf}),
		bytes.HasPrefix(head, []byte{0xca, 0xfe, 0xba, 0xbe}):
		return "executable"
	case bytes.HasPrefix(head, []byte("#!")):
		return "script"
	}
	return ""
}

var (
	editorLeftoverRe = regexp.MustCompile(`^(.*~|\..*\.sw[a-p]|#.*#|\.DS_Store|Thumbs\.db|.*\.orig|.*\.rej)$`)
	coreDumpRe       = regexp.MustCompile(`^core(\.\d+)?$`)
)

// cruft returns the leftover pattern n matches, or "".
func (b *builder) cruft(n *node) string {
	name, dir := filepath.Base(n.path), filepath.Dir(n.path)
	switch {
	case n.kind == "upgrade leftover" && strings.HasPrefix(name, "conduit-pre-upgrade-"):
		return "pre-upgrade cold backup: a full copy of the state, secrets included"
	case n.kind == "upgrade leftover":
		return "state set aside by a rollback (.failed-upgrade)"
	case n.kind == quarantineKind:
		return "files moved aside by `conduit install quarantine`: delete the directory once nothing is missed"
	case n.kind == "empty directory":
		n.kind = ""
		return "empty directory"
	case n.dir:
		return ""
	}
	if i := strings.Index(name, ".backup."); i > 0 && b.dbs[filepath.Join(dir, name[:i])] {
		return "maintenance database backup beyond keep_backups"
	}
	for _, sfx := range sidecarSuffixes {
		if base := strings.TrimSuffix(n.path, sfx); base != n.path && strings.HasSuffix(base, ".db") {
			if _, err := os.Lstat(base); err != nil {
				return "SQLite sidecar without its database"
			}
			if b.dbNames[filepath.Base(base)] {
				// Live databases' sidecars were claimed before this.
				return "SQLite sidecar of a database with a live database's name in a place no config path names"
			}
		}
	}
	if cp := b.opts.ConfigPath; cp != "" {
		cp = resolve(cp)
		if dir == filepath.Dir(cp) && strings.HasPrefix(name, filepath.Base(cp)+".") {
			return "copy of the config file: it may hold old secrets"
		}
	}
	switch {
	case strings.HasPrefix(name, "conduit-backup-") && (strings.HasSuffix(name, ".tar.gz") || strings.HasSuffix(name, ".tar.gz.sha256")):
		return "backup archive outside a configured backup directory: a full copy of the state, secrets included"
	case strings.HasSuffix(name, ".db") && n.bytes == 0 && n.mode.IsRegular():
		return "empty database file (created by a command run with the wrong directory or config)"
	case strings.HasPrefix(name, ".conduit-backup-") && strings.HasSuffix(name, ".partial"):
		return "backup archive that was never finished"
	case strings.HasPrefix(name, "conduit-backup-") && strings.HasSuffix(name, ".failed"):
		return "backup archive that failed verification"
	case name == "nohup.out":
		return "nohup output"
	case coreDumpRe.MatchString(name) && n.kind == "executable":
		return "core dump"
	case editorLeftoverRe.MatchString(name):
		return "editor or desktop leftover"
	case n.kind == "sqlite" && b.dbNames[name]:
		return "database with a live database's name in a place no config path names"
	case n.kind == "executable" && strings.HasPrefix(name, "conduit") && b.roots[n.root].Name == "install":
		return "conduit binary other than the installed one"
	}
	if of := copyOfSibling(n.path); of != "" {
		if n.secret || looksSecret(of) {
			return "dated or backup copy of " + of + ": it may hold old secrets"
		}
		return "dated or backup copy of " + of
	}
	return ""
}

var secretNameRe = regexp.MustCompile(`(?i)(^\.env$|\.env$|^\.netrc$|^\.pgpass$|\.pem$|\.key$|^id_(rsa|ed25519|ecdsa)$|secret|credential|token)`)

// looksSecret guesses from a file name that it holds a credential.
func looksSecret(name string) bool {
	return secretNameRe.MatchString(name) && !strings.HasSuffix(name, ".pub") &&
		!strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, ".md")
}
