package logrotate

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestShift(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "x.log")
	write := func(name, body string) {
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(p, "0")
	write(p+".1", "1")
	write(p+".2", "2")
	if err := Shift(p, 2); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{p + ".1": "0", p + ".2": "1"} {
		b, err := os.ReadFile(name)
		if err != nil || string(b) != want {
			t.Errorf("%s = %q, %v; want %q", name, b, err, want)
		}
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Error("live file still there")
	}
	if _, err := os.Stat(p + ".3"); !os.IsNotExist(err) {
		t.Error("kept more than 2 generations")
	}
	if got := Generations(p, 2); len(got) != 2 || got[0] != p+".2" {
		t.Errorf("Generations = %v", got)
	}
	// Missing files are fine.
	if err := Shift(filepath.Join(dir, "none.log"), 3); err != nil {
		t.Fatal(err)
	}
}

// Concurrent appenders through one Writer: every line lands whole, the
// total stays bounded, and nothing beyond the generations is kept.
func TestWriter_ConcurrentAppendersRotateSafely(t *testing.T) {
	p := filepath.Join(t.TempDir(), "logs", "a.jsonl")
	w := New(p, 4096, 3)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				if err := w.Append([]byte(fmt.Sprintf("{\"g\":%d,\"i\":%d,\"pad\":%q}\n", g, i, strings.Repeat("x", 20)))); err != nil {
					t.Error(err)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	files := Generations(p, 3)
	if len(files) != 4 {
		t.Fatalf("files = %v", files)
	}
	for _, f := range files {
		st, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		if st.Size() > 4096 {
			t.Errorf("%s is %d bytes, over the bound", f, st.Size())
		}
		if st.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %v", f, st.Mode().Perm())
		}
		fh, _ := os.Open(f)
		sc := bufio.NewScanner(fh)
		for sc.Scan() {
			if line := sc.Text(); !strings.HasPrefix(line, "{") || !strings.HasSuffix(line, "}") {
				t.Errorf("torn line in %s: %q", f, line)
			}
		}
		fh.Close()
	}
	if _, err := os.Stat(p + ".4"); !os.IsNotExist(err) {
		t.Error("kept a fourth generation")
	}
	if st, _ := os.Stat(filepath.Dir(p)); st.Mode().Perm() != 0o700 {
		t.Errorf("dir mode %v", st.Mode().Perm())
	}
}

// A failed shift still appends the entry to the live file.
func TestWriter_ShiftFailureStillAppends(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.jsonl")
	w := New(path, 10, 2)
	if err := w.Append([]byte("0123456789\n")); err != nil {
		t.Fatal(err)
	}
	// A non-empty directory where the oldest generation is dropped makes the shift fail.
	if err := os.Mkdir(path+".2", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path+".2", "x"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := w.Append([]byte("next\n")); err == nil {
		t.Fatal("shift error not reported")
	}
	b, _ := os.ReadFile(path)
	if string(b) != "0123456789\nnext\n" {
		t.Fatalf("live file = %q", b)
	}
}
