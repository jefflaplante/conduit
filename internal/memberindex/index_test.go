package memberindex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func open(t *testing.T, path, model string) *Index {
	t.Helper()
	x, err := Open(context.Background(), path, model, true, func(p string) string { return "file:" + p })
	if err != nil {
		t.Fatal(err)
	}
	return x
}

func TestIndex(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), FileName)
	if _, err := Open(ctx, path, "a", false, func(p string) string { return p }); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("opened a missing index: %v", err)
	}
	x := open(t, path, "a")
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", info, err)
	}
	put := func(kind, ref string, vecs ...[]float32) {
		if err := x.Put(ctx, kind, ref, Hash([]string{ref}), vecs); err != nil {
			t.Fatal(err)
		}
	}
	put(KindNote, "tea", []float32{0, 1, 0}, []float32{1, 0.1, 0})
	put(KindNote, "car", []float32{0, 0, 1})
	put(KindNote, "cup", []float32{0.7, 0.7, 0})
	put(KindFact, "tea", []float32{1, 0, 0})
	hits, err := x.Search(ctx, KindNote, []float32{2, 0, 0}, 0.3, 5)
	if err != nil || len(hits) != 2 || hits[0].Ref != "tea" || hits[0].Part != 1 || hits[1].Ref != "cup" ||
		hits[0].Hash != string(Hash([]string{"tea"})) {
		t.Fatalf("%+v %v", hits, err)
	}
	// Fewer parts than before leave no old part behind.
	put(KindNote, "tea", []float32{0, 0, 1})
	if hits, _ := x.Search(ctx, KindNote, []float32{1, 0, 0}, 0.3, 5); len(hits) != 1 {
		t.Fatalf("%+v", hits)
	}
	if err := x.Remove(ctx, KindNote, []string{"cup"}); err != nil {
		t.Fatal(err)
	}
	if got, err := x.Stored(ctx, KindNote); err != nil || len(got) != 2 {
		t.Fatalf("%v %v", got, err)
	}
	x.Close()
	x = open(t, path, "a")
	if got, _ := x.Stored(ctx, KindNote); len(got) != 2 {
		t.Fatal("lost at reopening")
	}
	x.Close()
	x = open(t, path, "b")
	defer x.Close()
	if got, _ := x.Stored(ctx, KindNote); len(got) != 0 {
		t.Fatal("kept another model's numbers")
	}
}
