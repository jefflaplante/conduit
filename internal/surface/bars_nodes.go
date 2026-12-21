package surface

import "fmt"

// The bar additions (docs/rich-client.md, "Bars and limits"): amounts
// against what they are measured by.
//
//   - on a list item: `bar`, a thin bar under the row's text. Its `parts`
//     fill it one after the other from the left (food, then supplements)
//     and its `marks` are ticks across it (what is recommended, what is too
//     much). All are shares of the bar's width, 0 to 1;
//   - on `chart`: `stacked: true`, the bars of one point on top of each
//     other instead of side by side; and `limit`, a second line across the
//     chart beside `reference`, drawn as a warning.
//
// A client says it draws them by declaring surface.bars.v1. The others are
// sent the scene without them (bars_legacy.go). The stored scene is never
// changed.

const (
	maxBarParts = 4
	maxBarMarks = 3
)

var listBarProp = object(false, map[string]propSpec{
	"parts": objects(true, map[string]propSpec{
		"value": rng(true, 0, 1),
		"tone":  tone(),
	}),
	"marks": objects(false, map[string]propSpec{
		"at":   rng(true, 0, 1),
		"tone": tone(),
	}),
	// What the bar says, for assistive technology.
	"label": str(false),
})

// validateListBar checks a list item's `bar`.
func validateListBar(it map[string]interface{}, ipath string) error {
	bar, ok := it["bar"].(map[string]interface{})
	if !ok {
		return nil
	}
	parts := asObjects(bar["parts"])
	if len(parts) == 0 || len(parts) > maxBarParts {
		return verr(ipath+".bar.parts", "has %d parts, takes 1 to %d", len(parts), maxBarParts)
	}
	sum := 0.0
	for _, p := range parts {
		v, _ := asNumber(p["value"])
		sum += v
	}
	if sum > 1.001 {
		return verr(ipath+".bar.parts", "add up to %.3g: they are shares of the bar's width, at most 1 in all", sum)
	}
	if n := len(asObjects(bar["marks"])); n > maxBarMarks {
		return verr(ipath+".bar.marks", "has %d marks, limit is %d", n, maxBarMarks)
	}
	return nil
}

// validateChartBars checks a chart's `stacked` and `limit`.
func validateChartBars(n Node, path string) error {
	kind, _ := n["kind"].(string)
	if s, _ := n["stacked"].(bool); s {
		if kind != "bar" {
			return verr(path+".stacked", `is for kind "bar"`)
		}
		for i, sr := range asObjects(n["series"]) {
			for j, v := range asValues(sr["values"]) {
				if f, _ := asNumber(v); f < 0 {
					return verr(fmt.Sprintf("%s.series[%d].values[%d]", path, i, j), "is below 0: stacked bars start at 0")
				}
			}
		}
	}
	return nil
}

func asValues(v interface{}) []interface{} {
	list, _ := v.([]interface{})
	return list
}
