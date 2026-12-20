package surface

// The layout additions (tile_size.go, page_layout.go, home_rules.go) for
// a client that did not declare surface.layout.v1: its tiles carry no
// width, max_width, max_height, compact or overridden and its pages no
// layout, so it is sent exactly the frames it was sent before they
// existed.

// LegacyLayoutOp returns op as a client without surface.layout.v1 is sent
// it. It is op itself when nothing in it needs changing.
func LegacyLayoutOp(op *Op) *Op {
	if op == nil {
		return nil
	}
	changed := false
	out := *op
	if w := legacyLayoutWidget(op.Widget); w != op.Widget {
		out.Widget, changed = w, true
	}
	if len(op.Widgets) > 0 {
		var ws []*Widget
		for i, w := range op.Widgets {
			c := legacyLayoutWidget(w)
			if c != w && ws == nil {
				ws = make([]*Widget, len(op.Widgets))
				copy(ws, op.Widgets[:i])
			}
			if ws != nil {
				ws[i] = c
			}
		}
		if ws != nil {
			out.Widgets, changed = ws, true
		}
	}
	copied := false
	for i, p := range op.Pages {
		if p.Layout == nil {
			continue
		}
		if !copied {
			out.Pages, copied = append([]Page(nil), op.Pages...), true
		}
		out.Pages[i].Layout = nil
		changed = true
	}
	if !changed {
		return op
	}
	return &out
}

// hasLayout reports whether w carries anything only a layout client is
// sent.
func hasLayout(w *Widget) bool {
	return w != nil && (!w.EffectiveSize().IsZero() || len(w.Overridden) > 0)
}

func legacyLayoutWidget(w *Widget) *Widget {
	if !hasLayout(w) {
		return w
	}
	c := *w
	setEffectiveSize(&c, TileSize{})
	c.Overridden = nil
	return &c
}
