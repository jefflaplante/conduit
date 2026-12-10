package media

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestSniffRecognizesTheSupportedTypes(t *testing.T) {
	var jpg, gf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 3, 2))
	_ = jpeg.Encode(&jpg, img, nil)
	_ = gif.Encode(&gf, img, nil)

	cases := []struct {
		name string
		data []byte
		want string
	}{
		{"png", pngBytes(t, 4, 3), TypePNG},
		{"jpeg", jpg.Bytes(), TypeJPEG},
		{"gif", gf.Bytes(), TypeGIF},
		{"webp", []byte("RIFF\x10\x00\x00\x00WEBPVP8 "), TypeWebP},
		{"tiff little-endian", []byte("II*\x00\x08\x00\x00\x00"), TypeTIFF},
		{"tiff big-endian", []byte("MM\x00*\x00\x00\x00\x08"), TypeTIFF},
		{"svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 20"/>`), TypeSVG},
		{"svg with declaration", []byte("\xef\xbb\xbf<?xml version=\"1.0\"?>\n<!-- c -->\n<!DOCTYPE svg>\n<SVG width='4'>"), TypeSVG},
	}
	for _, c := range cases {
		if got, ok := Sniff(c.data); !ok || got != c.want {
			t.Errorf("%s: Sniff = %q, %v; want %q", c.name, got, ok, c.want)
		}
	}
	for name, data := range map[string][]byte{
		"html":           []byte("<html><svg></svg></html>"),
		"script":         []byte("<script>alert(1)</script>"),
		"svg-like word":  []byte("<svgx>"),
		"text":           []byte("hello"),
		"pdf":            []byte("%PDF-1.7"),
		"executable":     []byte("\x7fELF\x02\x01\x01"),
		"empty":          nil,
		"unclosed xml":   []byte("<?xml version"),
		"riff not webp":  []byte("RIFF\x10\x00\x00\x00WAVEfmt "),
		"svg after text": []byte("see <svg>"),
	} {
		if got, ok := Sniff(data); ok {
			t.Errorf("%s was accepted as %s", name, got)
		}
	}
}

func TestDimensions(t *testing.T) {
	if w, h := Dimensions(pngBytes(t, 40, 30), TypePNG); w != 40 || h != 30 {
		t.Errorf("png = %dx%d", w, h)
	}
	if w, h := Dimensions([]byte(`<svg viewBox="0 0 120.4 60" width="9999">`), TypeSVG); w != 120 || h != 60 {
		t.Errorf("svg viewBox = %dx%d", w, h)
	}
	if w, h := Dimensions([]byte(`<svg width="32px" height='16'>`), TypeSVG); w != 32 || h != 16 {
		t.Errorf("svg width/height = %dx%d", w, h)
	}
	if w, h := Dimensions([]byte(`<svg>`), TypeSVG); w != 0 || h != 0 {
		t.Errorf("svg without a size = %dx%d", w, h)
	}
	if w, h := Dimensions([]byte("II*\x00"), TypeTIFF); w != 0 || h != 0 {
		t.Errorf("tiff = %dx%d", w, h)
	}
	if w, h := Dimensions([]byte("\x89PNG\r\n\x1a\nbroken"), TypePNG); w != 0 || h != 0 {
		t.Errorf("broken png = %dx%d", w, h)
	}
}

func TestStorePutReadAndDedupe(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStore(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	data := pngBytes(t, 8, 6)
	item, err := s.Put(data, "../../etc/chart one.png", false)
	if err != nil {
		t.Fatal(err)
	}
	if !ValidID(item.ID) || item.MediaType != TypePNG || item.Width != 8 || item.Height != 6 ||
		item.Bytes != int64(len(data)) || item.Name != "chart one.png" || item.Upload {
		t.Fatalf("item = %+v", item)
	}
	got, back, err := s.Read(item.ID)
	if err != nil || !bytes.Equal(back, data) || got.ID != item.ID {
		t.Fatalf("read = %+v, %d bytes, %v", got, len(back), err)
	}
	if info, err := os.Stat(filepath.Join(dir, item.ID)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("stored file mode: %v %v", info, err)
	}

	// The same bytes again: one item, and an upload marks it as one.
	again, err := s.Put(data, "other.png", true)
	if err != nil || again.ID != item.ID || !again.Upload || again.Name != "chart one.png" {
		t.Fatalf("second put = %+v, %v", again, err)
	}
	if st, _ := s.Stat(item.ID); st == nil || !st.Upload {
		t.Fatalf("upload mark was not saved: %+v", st)
	}

	// A store reopened on the same directory still has it.
	reopened, _ := NewStore(dir, 0)
	if st, err := reopened.Stat(item.ID); err != nil || st.MediaType != TypePNG {
		t.Fatalf("after reopen: %+v, %v", st, err)
	}
}

func TestStoreRefusesWhatItShould(t *testing.T) {
	s, _ := NewStore(t.TempDir(), 64)
	if _, err := s.Put(nil, "", false); !errors.Is(err, ErrEmpty) {
		t.Errorf("empty: %v", err)
	}
	if _, err := s.Put([]byte("not an image"), "", false); !errors.Is(err, ErrUnsupported) {
		t.Errorf("text: %v", err)
	}
	if _, err := s.Put(pngBytes(t, 64, 64), "", false); !errors.Is(err, ErrTooLarge) {
		t.Errorf("too large: %v", err)
	}
	// Ids are never paths.
	for _, id := range []string{"", "../x", "../../etc/passwd", "ABCDEF0123456789ABCDEF0123456789", "0123", "0123456789abcdef0123456789abcde/"} {
		if ValidID(id) {
			t.Errorf("ValidID(%q) = true", id)
		}
		if _, _, err := s.Read(id); !errors.Is(err, ErrNotFound) {
			t.Errorf("Read(%q) = %v", id, err)
		}
	}
	if _, err := s.Stat("0123456789abcdef0123456789abcdef"); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown id: %v", err)
	}
}

func TestPruneKeepsRecentAndReferenced(t *testing.T) {
	dir := t.TempDir()
	s, _ := NewStore(dir, 0)
	old, _ := s.Put(pngBytes(t, 1, 1), "", false)
	kept, _ := s.Put(pngBytes(t, 2, 2), "", false)
	fresh, _ := s.Put(pngBytes(t, 3, 3), "", false)
	past := time.Now().Add(-10 * 24 * time.Hour)
	for _, id := range []string{old.ID, kept.ID} {
		if err := os.Chtimes(filepath.Join(dir, id), past, past); err != nil {
			t.Fatal(err)
		}
	}
	// A stray file in the directory is not ours to delete.
	stray := filepath.Join(dir, "notes.txt")
	_ = os.WriteFile(stray, []byte("x"), 0o600)
	_ = os.Chtimes(stray, past, past)

	// A dry run names the same item and removes nothing.
	ids, err := s.PruneIDs(7*24*time.Hour, func(id string) bool { return id == kept.ID }, true)
	if err != nil || len(ids) != 1 || ids[0] != old.ID {
		t.Fatalf("dry run = %v, %v", ids, err)
	}
	if _, err := s.Stat(old.ID); err != nil {
		t.Fatal("a dry run deleted")
	}
	n, err := s.Prune(7*24*time.Hour, func(id string) bool { return id == kept.ID })
	if err != nil || n != 1 {
		t.Fatalf("pruned %d, %v", n, err)
	}
	if _, err := s.Stat(old.ID); !errors.Is(err, ErrNotFound) {
		t.Error("the old unreferenced item survived")
	}
	for _, id := range []string{kept.ID, fresh.ID} {
		if _, _, err := s.Read(id); err != nil {
			t.Errorf("%s was pruned: %v", id, err)
		}
	}
	if _, err := os.Stat(stray); err != nil {
		t.Error("a file that is not a media item was deleted")
	}
}

func TestExtensionsAndModelReadable(t *testing.T) {
	for typ, ext := range map[string]string{TypePNG: ".png", TypeJPEG: ".jpg", TypeGIF: ".gif", TypeWebP: ".webp", TypeTIFF: ".tiff", TypeSVG: ".svg", "text/plain": ""} {
		if got := Extension(typ); got != ext {
			t.Errorf("Extension(%s) = %q", typ, got)
		}
	}
	if !ModelReadable(TypePNG) || !ModelReadable(TypeWebP) || ModelReadable(TypeSVG) || ModelReadable(TypeTIFF) {
		t.Error("ModelReadable is wrong")
	}
}

func TestDelete(t *testing.T) {
	s, err := NewStore(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	item, err := s.Put(pngBytes(t, 2, 2), "a.png", false)
	if err != nil {
		t.Fatal(err)
	}
	if IDOf(pngBytes(t, 2, 2)) != item.ID {
		t.Fatal("IDOf differs from the stored id")
	}
	if err := s.Delete(item.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stat(item.ID); err == nil {
		t.Fatal("still there")
	}
	if err := s.Delete(item.ID); err != nil {
		t.Fatalf("second delete = %v", err)
	}
	if err := s.Delete("../x"); err == nil {
		t.Fatal("invalid id accepted")
	}
}
