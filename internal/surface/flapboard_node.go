package surface

import "fmt"

// The built-in "flapboard" node: a split-flap message board, drawn flap by
// flap. Display only.
//
//	{"type": "flapboard", "rows": 3, "cols": 15, "device": "note",
//	 "cells": [[8, 5, 12, 12, 15, 0, ...], [...], [...]],
//	 "caption": "You · since 9:41 AM", "detail": "Markdown for the sheet a tap opens."}
//
// `cells` is the board as the hardware addresses it: `rows` arrays of
// `cols` character codes. The codes are the board maker's: 0 blank, 1-26
// A-Z, 27-36 the digits 1-9 then 0, 37-60 punctuation, 62 a heart (device
// "note") or a degree sign ("flagship"), 63-69 a flap filled red, orange,
// yellow, green, blue, violet or white, 70 black, 71 filled. The scene
// carries codes and never text, so what a client draws is exactly what the
// board shows, and every client draws the same.
//
// A client that declared surface.flap.v1 animates a change: each cell
// flips through the codes to its new one. The others are sent the rows as
// monospaced text (flapboard_legacy.go).

// Flapboard bounds: the largest board made is 6 rows of 22.
const (
	FlapMaxRows = 6
	FlapMaxCols = 22
	FlapMaxCode = 71
)

// Flapboard devices: what code 62 draws.
const (
	FlapDeviceNote     = "note"
	FlapDeviceFlagship = "flagship"
)

// FlapDevices are the values of a flapboard's `device`.
var FlapDevices = []string{FlapDeviceNote, FlapDeviceFlagship}

// flapboardNodeSpec is the built-in "flapboard" node (listed in specs).
var flapboardNodeSpec = nodeSpec{props: map[string]propSpec{
	"rows":    reqIntRng(1, FlapMaxRows),
	"cols":    reqIntRng(1, FlapMaxCols),
	"cells":   {kind: kindFlapCells, required: true},
	"device":  enum(FlapDevices...),
	"caption": str(false),
	"detail":  longText(false),
	// In a plugin's tile: a field to write a message in, and the buttons
	// that give it to the plugin (flapboard_compose.go).
	"compose": {kind: kindFlapCompose},
}}

func reqIntRng(lo, hi int) propSpec {
	p := intRng(lo, hi)
	p.required = true
	return p
}

// validateFlapCells checks the shape of `cells` alone: rows of whole
// numbers 0-71, within the largest board. validateFlapboard checks it
// against the node's rows and cols.
func validateFlapCells(val interface{}, path string) error {
	rows, ok := val.([]interface{})
	if !ok || len(rows) == 0 || len(rows) > FlapMaxRows {
		return verr(path, "must be 1 to %d rows, each an array of character codes", FlapMaxRows)
	}
	for i, raw := range rows {
		rpath := fmt.Sprintf("%s[%d]", path, i)
		row, ok := raw.([]interface{})
		if !ok || len(row) == 0 || len(row) > FlapMaxCols {
			return verr(rpath, "must be an array of 1 to %d character codes", FlapMaxCols)
		}
		for j, c := range row {
			if _, ok := flapCode(c); !ok {
				return verr(fmt.Sprintf("%s[%d]", rpath, j), "must be a whole number from 0 to %d (a character code)", FlapMaxCode)
			}
		}
	}
	return nil
}

// flapCode reads one cell.
func flapCode(v interface{}) (int, bool) {
	f, ok := asNumber(v)
	if !ok || f != float64(int(f)) || f < 0 || f > FlapMaxCode {
		return 0, false
	}
	return int(f), true
}

// validateFlapboard checks that cells is rows x cols.
func validateFlapboard(n Node, path string) error {
	rows, _ := asNumber(n["rows"])
	cols, _ := asNumber(n["cols"])
	cells, _ := n["cells"].([]interface{})
	if len(cells) != int(rows) {
		return verr(path+".cells", "has %d rows, expected %d (`rows`)", len(cells), int(rows))
	}
	for i, raw := range cells {
		if row, _ := raw.([]interface{}); len(row) != int(cols) {
			return verr(fmt.Sprintf("%s.cells[%d]", path, i), "has %d cells, expected %d (`cols`)", len(row), int(cols))
		}
	}
	if _, has := n["compose"]; has {
		if id, _ := n["id"].(string); id == "" {
			return verr(path+".id", "is required on a flapboard with `compose`: the client names the board when it sends what was typed")
		}
	}
	return nil
}
