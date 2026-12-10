// Package media is the gateway's store for images that travel between the
// agent and a rich client: pictures the agent shows on the canvas and
// pictures the user uploads for the agent. Files are kept on disk under
// the data directory and named by the hash of their content, so the same
// picture is stored once and an id cannot be guessed without having the
// picture. Nothing here talks HTTP; the gateway serves and accepts the
// bytes (gateway/rich_client_media.go).
package media

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/gif"  // dimensions of GIF files
	_ "image/jpeg" // dimensions of JPEG files
	_ "image/png"  // dimensions of PNG files
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultMaxBytes caps one stored file.
const DefaultMaxBytes = 20 << 20

// idLen is the length of an id: 32 hex characters, 128 bits of the hash.
const idLen = 32

// Errors a caller can tell apart.
var (
	ErrTooLarge    = errors.New("media: file is larger than the limit")
	ErrUnsupported = errors.New("media: not a supported image type")
	ErrNotFound    = errors.New("media: no such item")
	ErrEmpty       = errors.New("media: file is empty")
)

// Item describes one stored file.
type Item struct {
	ID        string `json:"id"`
	MediaType string `json:"media_type"`
	Bytes     int64  `json:"bytes"`
	// Width and Height in pixels (SVG: user units) when they could be
	// read from the file; 0 when not.
	Width  int `json:"width,omitempty"`
	Height int `json:"height,omitempty"`
	// Name is the original file name, when one was given. Display only.
	Name string `json:"name,omitempty"`
	// Upload marks a file the user sent, as opposed to one the agent
	// showed. Only uploads can be attached to a chat message.
	Upload    bool   `json:"upload,omitempty"`
	CreatedAt string `json:"created_at"`
}

// Store keeps items in one directory: "<id>" holds the bytes and
// "<id>.json" the Item.
type Store struct {
	dir      string
	maxBytes int64
	mu       sync.Mutex
	now      func() time.Time
}

// Dir is the store's directory.
func (s *Store) Dir() string { return s.dir }

// NewStore opens (creating if needed) a store in dir. maxBytes <= 0 means
// DefaultMaxBytes.
func NewStore(dir string, maxBytes int64) (*Store, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("media: create store: %w", err)
	}
	return &Store{dir: dir, maxBytes: maxBytes, now: time.Now}, nil
}

// MaxBytes is the largest file the store accepts.
func (s *Store) MaxBytes() int64 { return s.maxBytes }

// ValidID reports whether id has the shape of a store id. It is the guard
// that keeps ids from being used as paths.
func ValidID(id string) bool {
	if len(id) != idLen {
		return false
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// IDOf is the id data is (or would be) stored under: its content hash.
func IDOf(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:idLen]
}

// Put stores data and returns its item. The type comes from the bytes, not
// from what the sender claimed. Storing the same bytes again returns the
// existing item (and marks it an upload if this call is one).
func (s *Store) Put(data []byte, name string, upload bool) (*Item, error) {
	if len(data) == 0 {
		return nil, ErrEmpty
	}
	if int64(len(data)) > s.maxBytes {
		return nil, fmt.Errorf("%w (%d bytes, limit %d)", ErrTooLarge, len(data), s.maxBytes)
	}
	mediaType, ok := Sniff(data)
	if !ok {
		return nil, ErrUnsupported
	}
	id := IDOf(data)

	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, err := s.readMeta(id); err == nil {
		if upload && !existing.Upload {
			existing.Upload = true
			if err := s.writeMeta(existing); err != nil {
				return nil, err
			}
		}
		return existing, nil
	}
	item := &Item{
		ID: id, MediaType: mediaType, Bytes: int64(len(data)),
		Name: cleanName(name), Upload: upload,
		CreatedAt: s.now().UTC().Format(time.RFC3339),
	}
	item.Width, item.Height = Dimensions(data, mediaType)
	if err := writeFileAtomic(filepath.Join(s.dir, id), data); err != nil {
		return nil, fmt.Errorf("media: store file: %w", err)
	}
	if err := s.writeMeta(item); err != nil {
		_ = os.Remove(filepath.Join(s.dir, id))
		return nil, err
	}
	return item, nil
}

// Stat returns the item with this id.
func (s *Store) Stat(id string) (*Item, error) {
	if !ValidID(id) {
		return nil, ErrNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readMeta(id)
}

// Read returns the item and its bytes.
func (s *Store) Read(id string) (*Item, []byte, error) {
	item, err := s.Stat(id)
	if err != nil {
		return nil, nil, err
	}
	data, err := os.ReadFile(filepath.Join(s.dir, id))
	if err != nil {
		return nil, nil, ErrNotFound
	}
	return item, data, nil
}

// Prune deletes items older than maxAge that keep does not claim. It
// returns how many were deleted. Items the agent showed once and nothing
// refers to any more would otherwise accumulate for ever.
func (s *Store) Prune(maxAge time.Duration, keep func(id string) bool) (int, error) {
	ids, err := s.PruneIDs(maxAge, keep, false)
	return len(ids), err
}

// PruneIDs is Prune that names what it removed (housekeeping's deletion
// audit); with dryRun it removes nothing and names what it would remove.
func (s *Store) PruneIDs(maxAge time.Duration, keep func(id string) bool, dryRun bool) ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	cutoff := s.now().Add(-maxAge)
	var removed []string
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range entries {
		id := e.Name()
		if e.IsDir() || !ValidID(id) {
			continue
		}
		if keep != nil && keep(id) {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		if !dryRun {
			// Listed only when the file is gone (its description is
			// best effort: a leftover .json is harmless and pruned with
			// the next sweep of descriptions).
			if err := os.Remove(filepath.Join(s.dir, id)); err != nil && !errors.Is(err, os.ErrNotExist) {
				continue
			}
			_ = os.Remove(filepath.Join(s.dir, id+".json"))
		}
		removed = append(removed, id)
	}
	return removed, nil
}

// Delete removes one stored file and its description. A missing file is
// not an error, so an interrupted purge can be run again.
func (s *Store) Delete(id string) error {
	if !ValidID(id) {
		return ErrNotFound
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, name := range []string{id, id + ".json"} {
		if err := os.Remove(filepath.Join(s.dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func (s *Store) readMeta(id string) (*Item, error) {
	raw, err := os.ReadFile(filepath.Join(s.dir, id+".json"))
	if err != nil {
		return nil, ErrNotFound
	}
	var item Item
	if err := json.Unmarshal(raw, &item); err != nil || item.ID != id {
		return nil, ErrNotFound
	}
	return &item, nil
}

func (s *Store) writeMeta(item *Item) error {
	raw, err := json.Marshal(item)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(filepath.Join(s.dir, item.ID+".json"), raw); err != nil {
		return fmt.Errorf("media: store description: %w", err)
	}
	return nil
}

func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Chmod(name, 0o600); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// cleanName keeps a short, printable base name.
func cleanName(name string) string {
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	if name == "." || name == "/" {
		return ""
	}
	var b strings.Builder
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= 120 {
			break
		}
	}
	return b.String()
}

// Supported media types.
const (
	TypePNG  = "image/png"
	TypeJPEG = "image/jpeg"
	TypeGIF  = "image/gif"
	TypeWebP = "image/webp"
	TypeTIFF = "image/tiff"
	TypeSVG  = "image/svg+xml"
)

// Sniff names the image type of data from its first bytes. ok is false
// for anything that is not one of the supported types.
func Sniff(data []byte) (mediaType string, ok bool) {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return TypePNG, true
	case bytes.HasPrefix(data, []byte("\xff\xd8\xff")):
		return TypeJPEG, true
	case bytes.HasPrefix(data, []byte("GIF87a")), bytes.HasPrefix(data, []byte("GIF89a")):
		return TypeGIF, true
	case len(data) >= 12 && bytes.Equal(data[0:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return TypeWebP, true
	case bytes.HasPrefix(data, []byte("II*\x00")), bytes.HasPrefix(data, []byte("MM\x00*")):
		return TypeTIFF, true
	}
	if looksLikeSVG(data) {
		return TypeSVG, true
	}
	return "", false
}

// looksLikeSVG reports whether data is an XML document whose root element
// is <svg>: after an optional byte-order mark, XML declaration, doctype
// and comments, the first element must be svg.
func looksLikeSVG(data []byte) bool {
	head := data
	if len(head) > 4096 {
		head = head[:4096]
	}
	head = bytes.TrimPrefix(head, []byte("\xef\xbb\xbf"))
	for {
		head = bytes.TrimLeft(head, " \t\r\n")
		switch {
		case bytes.HasPrefix(head, []byte("<?")):
			end := bytes.Index(head, []byte("?>"))
			if end < 0 {
				return false
			}
			head = head[end+2:]
		case bytes.HasPrefix(head, []byte("<!--")):
			end := bytes.Index(head, []byte("-->"))
			if end < 0 {
				return false
			}
			head = head[end+3:]
		case bytes.HasPrefix(head, []byte("<!")):
			end := bytes.IndexByte(head, '>')
			if end < 0 {
				return false
			}
			head = head[end+1:]
		default:
			if len(head) < 5 || !bytes.EqualFold(head[:4], []byte("<svg")) {
				return false
			}
			c := head[4]
			return c == ' ' || c == '>' || c == '\t' || c == '\r' || c == '\n' || c == '/'
		}
	}
}

// ModelReadable reports whether a model's vision input takes this type as
// it is. TIFF and SVG have to reach the model another way.
func ModelReadable(mediaType string) bool {
	switch mediaType {
	case TypePNG, TypeJPEG, TypeGIF, TypeWebP:
		return true
	}
	return false
}

// Extension is the file extension for a media type, with the dot.
func Extension(mediaType string) string {
	switch mediaType {
	case TypePNG:
		return ".png"
	case TypeJPEG:
		return ".jpg"
	case TypeGIF:
		return ".gif"
	case TypeWebP:
		return ".webp"
	case TypeTIFF:
		return ".tiff"
	case TypeSVG:
		return ".svg"
	}
	return ""
}

var (
	svgTagRE     = regexp.MustCompile(`(?is)<svg\b[^>]*>`)
	svgWidthRE   = regexp.MustCompile(`(?i)\bwidth\s*=\s*["']\s*([0-9.]+)\s*(px)?\s*["']`)
	svgHeightRE  = regexp.MustCompile(`(?i)\bheight\s*=\s*["']\s*([0-9.]+)\s*(px)?\s*["']`)
	svgViewBoxRE = regexp.MustCompile(`(?i)\bviewBox\s*=\s*["']\s*[-0-9.eE]+[\s,]+[-0-9.eE]+[\s,]+([0-9.eE]+)[\s,]+([0-9.eE]+)\s*["']`)
)

// Dimensions reads the pixel size of an image without decoding it. It
// returns zeros when the size cannot be told (WebP, TIFF, an SVG that
// states no size), which only costs the client a default aspect ratio.
func Dimensions(data []byte, mediaType string) (width, height int) {
	switch mediaType {
	case TypePNG, TypeJPEG, TypeGIF:
		cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return 0, 0
		}
		return cfg.Width, cfg.Height
	case TypeSVG:
		head := data
		if len(head) > 8192 {
			head = head[:8192]
		}
		tag := svgTagRE.Find(head)
		if tag == nil {
			return 0, 0
		}
		if m := svgViewBoxRE.FindSubmatch(tag); m != nil {
			return roundDim(m[1]), roundDim(m[2])
		}
		w, h := svgWidthRE.FindSubmatch(tag), svgHeightRE.FindSubmatch(tag)
		if w != nil && h != nil {
			return roundDim(w[1]), roundDim(h[1])
		}
	}
	return 0, 0
}

func roundDim(raw []byte) int {
	f, err := strconv.ParseFloat(string(raw), 64)
	if err != nil || f <= 0 || f > 1e6 {
		return 0
	}
	return int(f + 0.5)
}
