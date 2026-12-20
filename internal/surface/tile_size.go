package surface

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Tile size limits (docs/rich-client.md, "Tile sizes, page layouts and
// rules"). A home tile may say how the client sizes it inside the grid:
//
//   - width "fixed": exactly its span of columns, never stretched to fill
//     a row ("fill", the default, is what every tile did before);
//   - max_width: the widest the tile is drawn, in points;
//   - max_height: the tallest the tile is drawn, in points; content
//     beyond it scrolls inside the tile;
//   - compact "hide": the tile is left out on a phone-width board.
//
// The size a put or a plugin's view gives is the tile's base size, kept in
// Widget.Size and saved (surface_home_widgets.size, migration 30). Rules
// (home_rules.go) are laid over it into the effective values on the
// widget (Width, MaxWidth, MaxHeight, Compact), which is what clients
// that declared surface.layout.v1 are sent. Other clients are sent none of
// it (layout_legacy.go).
//
// A bad value never fails a put or a draw: it is cleaned (an unknown word
// is the default, a number out of range is clamped) and the put's result
// says what was changed.

const (
	// TileWidthFixed keeps a tile at exactly its span of columns.
	TileWidthFixed = "fixed"
	// TileWidthFill lets a tile stretch with its row (the default; stored
	// as "").
	TileWidthFill = "fill"
	// TileCompactHide leaves a tile out on a phone-width board.
	TileCompactHide = "hide"
	// TileCompactShow shows a tile on every board (the default; stored as
	// "").
	TileCompactShow = "show"

	// MinTileMaxWidth and MinTileMaxHeight are the smallest limits a tile
	// may be given, in points; MaxTileLimit the largest either may be.
	MinTileMaxWidth  = 160
	MinTileMaxHeight = 120
	MaxTileLimit     = 4000
)

// TileSize is a tile's size limits. The zero value is no limit at all.
type TileSize struct {
	Width     string `json:"width,omitempty"`
	MaxWidth  int    `json:"max_width,omitempty"`
	MaxHeight int    `json:"max_height,omitempty"`
	Compact   string `json:"compact,omitempty"`
}

// IsZero reports whether s sets nothing.
func (s TileSize) IsZero() bool { return s == TileSize{} }

// SizeInput is the size one write gives a tile: a nil field keeps what the
// tile has. The Widget tool sets the keys the agent passed; the plugin
// drawer sets all four (FullSize), since a view's size is exactly what the
// view says on every draw.
type SizeInput struct {
	Width     *string
	MaxWidth  *int
	MaxHeight *int
	Compact   *string
}

// FullSize is a SizeInput that gives all four values.
func FullSize(s TileSize) *SizeInput {
	return &SizeInput{Width: &s.Width, MaxWidth: &s.MaxWidth, MaxHeight: &s.MaxHeight, Compact: &s.Compact}
}

// Empty reports whether in gives nothing.
func (in *SizeInput) Empty() bool {
	return in == nil || (in.Width == nil && in.MaxWidth == nil && in.MaxHeight == nil && in.Compact == nil)
}

// MergeSize lays in over prev and cleans the result. The warnings name
// every value that was changed to make it usable.
func MergeSize(prev TileSize, in *SizeInput) (TileSize, []string) {
	out := prev
	if in == nil {
		return out, nil
	}
	var warnings []string
	if in.Width != nil {
		w, warn := cleanTileWidth(*in.Width)
		out.Width = w
		warnings = appendWarn(warnings, warn)
	}
	if in.MaxWidth != nil {
		n, warn := clampTileLimit("max_width", *in.MaxWidth, MinTileMaxWidth)
		out.MaxWidth = n
		warnings = appendWarn(warnings, warn)
	}
	if in.MaxHeight != nil {
		n, warn := clampTileLimit("max_height", *in.MaxHeight, MinTileMaxHeight)
		out.MaxHeight = n
		warnings = appendWarn(warnings, warn)
	}
	if in.Compact != nil {
		c, warn := cleanTileCompact(*in.Compact)
		out.Compact = c
		warnings = appendWarn(warnings, warn)
	}
	return out, warnings
}

// CleanSize is s made usable, with what was changed.
func CleanSize(s TileSize) (TileSize, []string) { return MergeSize(TileSize{}, FullSize(s)) }

func appendWarn(warnings []string, w string) []string {
	if w == "" {
		return warnings
	}
	return append(warnings, w)
}

func cleanTileWidth(s string) (string, string) {
	switch v := strings.ToLower(strings.TrimSpace(s)); v {
	case "", TileWidthFill:
		return "", ""
	case TileWidthFixed:
		return TileWidthFixed, ""
	default:
		return "", fmt.Sprintf("width %q is not fill or fixed, so the tile fills its row", s)
	}
}

func cleanTileCompact(s string) (string, string) {
	switch v := strings.ToLower(strings.TrimSpace(s)); v {
	case "", TileCompactShow:
		return "", ""
	case TileCompactHide:
		return TileCompactHide, ""
	default:
		return "", fmt.Sprintf("compact %q is not hide or show, so the tile is shown on every board", s)
	}
}

// clampTileLimit is a max_width or max_height as stored: 0 for none (a
// value of 0 or less), otherwise between least and MaxTileLimit.
func clampTileLimit(name string, n, least int) (int, string) {
	switch {
	case n == 0:
		return 0, ""
	case n < 0:
		return 0, fmt.Sprintf("%s %d is below 0, so the tile has no %s", name, n, name)
	case n < least:
		return least, fmt.Sprintf("%s %d was raised to %d, the smallest allowed", name, n, least)
	case n > MaxTileLimit:
		return MaxTileLimit, fmt.Sprintf("%s %d was lowered to %d, the largest allowed", name, n, MaxTileLimit)
	}
	return n, ""
}

// baseSize is w's base size (the zero size when it has none).
func baseSize(w *Widget) TileSize {
	if w == nil || w.Size == nil {
		return TileSize{}
	}
	return *w.Size
}

// setBaseSize stores s as w's base size (nil for none).
func setBaseSize(w *Widget, s TileSize) {
	if s.IsZero() {
		w.Size = nil
		return
	}
	c := s
	w.Size = &c
}

// setEffectiveSize writes s into the fields clients are sent.
func setEffectiveSize(w *Widget, s TileSize) {
	w.Width, w.MaxWidth, w.MaxHeight, w.Compact = s.Width, s.MaxWidth, s.MaxHeight, s.Compact
}

// EffectiveSize is the size w is drawn with, as clients are sent it.
func (w *Widget) EffectiveSize() TileSize {
	return TileSize{Width: w.Width, MaxWidth: w.MaxWidth, MaxHeight: w.MaxHeight, Compact: w.Compact}
}

// EncodeTileSize is a base size as saved: "" for none, else its JSON.
func EncodeTileSize(s *TileSize) string {
	if s == nil || s.IsZero() {
		return ""
	}
	raw, err := json.Marshal(s)
	if err != nil {
		return ""
	}
	return string(raw)
}

// DecodeTileSize reads a saved base size. "" is none. A value that cannot
// be read is an error; the caller drops it (the tile then has no size)
// rather than the tile. A value that can be read is cleaned, since saved
// data is not trusted to have been written by this version.
func DecodeTileSize(raw string) (*TileSize, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var s TileSize
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return nil, err
	}
	clean, _ := CleanSize(s)
	if clean.IsZero() {
		return nil, nil
	}
	return &clean, nil
}
