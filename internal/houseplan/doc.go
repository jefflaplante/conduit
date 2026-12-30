// Package houseplan turns Polycam floor plan exports into the plan file of
// the house view (docs/house-plan.md): `houseplan convert`, cmd/houseplan.
//
// A Polycam floor plan export is a zip with a layered DXF drawing and a CSV
// table of measurements. The drawing has the rooms, walls, doors, windows and
// furniture outlines of each floor; the table has the heights. Polycam knows
// nothing of how floors lie over each other when they were scanned apart, of
// where stairs lead, or of the owner's names, so what is worked out here can
// be overruled by a small fixes file.
//
// An export also holds the home's street address and coordinates. They are
// never read into the result, and errors do not quote the files.
package houseplan
