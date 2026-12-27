package display

import (
	"fmt"

	"conduit/internal/surface"
)

// A home tile's size limits on the Widget tool's put (surface/tile_size.go):
// width, max_width, max_height and compact. Each one given replaces the
// tile's value; the ones not given keep it. A bad value is cleaned by the
// hub and the result warns, so a put never fails over a size.

var sizeKeys = []string{"width", "max_width", "max_height", "compact"}

// sizeParams adds the size parameters to the Widget tool's schema.
func sizeParams(props map[string]interface{}) {
	props["width"] = map[string]interface{}{
		"type":        "string",
		"enum":        []string{surface.TileWidthFill, surface.TileWidthFixed},
		"description": "put, home tiles: fixed never stretches the tile beyond its span, for content that reads badly wide; fill (default) clears it.",
	}
	props["max_width"] = map[string]interface{}{
		"type":        "integer",
		"description": fmt.Sprintf("put, home tiles: greatest width in points (%d to %d; 0 clears).", surface.MinTileMaxWidth, surface.MaxTileLimit),
	}
	props["max_height"] = map[string]interface{}{
		"type":        "integer",
		"description": fmt.Sprintf("put, home tiles: greatest height in points (%d to %d; 0 clears); a longer list scrolls inside.", surface.MinTileMaxHeight, surface.MaxTileLimit),
	}
	props["compact"] = map[string]interface{}{
		"type":        "string",
		"enum":        []string{surface.TileCompactHide, surface.TileCompactShow},
		"description": "put, home tiles: hide leaves the tile out on a phone-width screen; show (default) clears it.",
	}
}

// sizeGiven reports whether args name any size key.
func sizeGiven(args map[string]interface{}) bool {
	for _, k := range sizeKeys {
		if _, ok := args[k]; ok {
			return true
		}
	}
	return false
}

// sizeArg reads the size keys a put gives; nil when it gives none.
func sizeArg(args map[string]interface{}) *surface.SizeInput {
	if !sizeGiven(args) {
		return nil
	}
	in := &surface.SizeInput{}
	if v, ok := args["width"]; ok {
		s := fmt.Sprint(v)
		in.Width = &s
	}
	if _, ok := args["max_width"]; ok {
		n := intArg(args, "max_width")
		in.MaxWidth = &n
	}
	if _, ok := args["max_height"]; ok {
		n := intArg(args, "max_height")
		in.MaxHeight = &n
	}
	if v, ok := args["compact"]; ok {
		s := fmt.Sprint(v)
		in.Compact = &s
	}
	return in
}
