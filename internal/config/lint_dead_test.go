package config

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"testing"
)

// configFieldPaths maps every key path of Config ("[]" for list elements)
// to the Go field behind it.
func configFieldPaths() map[string]string {
	out := map[string]string{}
	var walk func(t reflect.Type, path string, seen map[reflect.Type]bool)
	walk = func(t reflect.Type, path string, seen map[reflect.Type]bool) {
		for {
			switch t.Kind() {
			case reflect.Pointer:
				t = t.Elem()
				continue
			case reflect.Slice, reflect.Array:
				t = t.Elem()
				path += "[]"
				continue
			}
			break
		}
		if t.Kind() != reflect.Struct || seen[t] || customDecoding(t) {
			return
		}
		seen[t] = true
		defer delete(seen, t)
		for name, f := range lintFields(t) {
			p := lintJoin(path, name)
			out[p] = f.Name
			walk(f.Type, p, seen)
		}
	}
	walk(configType, "", map[reflect.Type]bool{})
	return out
}

// TestDeadKeysAreUnread keeps deadKeys honest against the source tree: a
// listed key's field must not be selected anywhere in non-test code. Fields
// that look unread but are not listed are logged, not failed (a field may
// land a commit before its first reader).
func TestDeadKeysAreUnread(t *testing.T) {
	_, self, _, _ := runtime.Caller(0)
	root := filepath.Join(filepath.Dir(self), "..", "..")
	var src strings.Builder
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == ".git" || n == "vecgo" || n == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			// Generated tables name fields in strings without reading them.
			if bytes.HasPrefix(b, []byte("// Code generated")) {
				return nil
			}
			src.Write(b)
			src.WriteByte('\n')
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	text := src.String()
	selected := func(field string) bool {
		return regexp.MustCompile(`\.` + field + `\b`).MatchString(text)
	}

	paths := configFieldPaths()
	for key := range deadKeys {
		field, ok := paths[key]
		switch {
		case !ok:
			t.Errorf("deadKeys lists %q, which is not a Config key: drop it from the list", key)
		case deadKeysStillNamed[key]:
		case selected(field):
			t.Errorf("deadKeys lists %q but code selects .%s: if the key is read now, drop it from the list", key, field)
		}
	}

	var unlisted []string
	for key, field := range paths {
		covered := false
		for dead := range deadKeys {
			if key == dead || strings.HasPrefix(key, dead+".") {
				covered = true
			}
		}
		if !covered && !strings.HasPrefix(key, "ai.smart_routing") && !selected(field) {
			unlisted = append(unlisted, key)
		}
	}
	sort.Strings(unlisted)
	if len(unlisted) > 0 {
		t.Logf("Config keys no code selects, not in deadKeys: %v", unlisted)
	}
}

func TestLintDeadKeys(t *testing.T) {
	rep := Lint(lintDoc(`,
  "workspace": {"context_dir": "./workspace", "security": {"enforce_access_rules": true}, "caching": {"enabled": true}},
  "ai": {"providers": [{"name": "a", "type": "ollama", "auth": {"client_secret": "x"}}]}`))
	got := map[string]int{}
	for _, f := range findingsOf(rep, LintDeadKey) {
		got[f.Path] = f.Line
	}
	want := map[string]int{"workspace.security.enforce_access_rules": 8, "workspace.caching": 8, "ai.providers[0].auth.client_secret": 9}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("dead key findings = %v, want %v\nall: %+v", got, want, rep.Findings)
	}
}
