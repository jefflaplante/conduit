package surface

import "unicode/utf8"

// The compact additions (docs/rich-client.md, "Compact tiles"): what a
// tile needs to say a lot in little room, such as a Rooms tile of one line
// per room or a shelf of eighteen small covers.
//
//   - on `action`: `style: "link"`, inline accent text with no box (with
//     `plugin` or `sheet`, like any button); with `tone: "muted"` it is
//     quieter;
//   - on a round `action`: `size: "s"`, a small round button about 28
//     points across. On it `on` is a ring around the button (where music
//     starts) and `fill` its inside: "solid" in the tone (playing here),
//     "dim" a faint wash of it (playing elsewhere), absent an outline. Its
//     `label` is the hover help, so it says the state and what a click
//     does;
//   - on an `action` with an `image`: `size: "s"`, the picture alone, no
//     label under it (the label is the hover help and what assistive
//     technology reads), with no minimum size, for a grid of six across;
//     and `badge`, a short mark on the picture's corner ("DRAFT");
//   - on a horizontal `stack`: `wrap: true`, the children keep their size
//     and go onto another line when the row is full;
//   - on `text`: `lines`, the most lines it is drawn on, cut with an
//     ellipsis;
//   - on `list`: `image_size: "s"`, smaller row thumbnails (36 points);
//   - a `slider`'s `width` (a layout property every node takes) is the
//     width of the slider with its number, for a mini slider in a row.
//
// A client says it draws them by declaring surface.compact.v1. The others
// are sent the nearest thing they know (compact_legacy.go). The stored
// scene is never changed.

const (
	// ActionStyleLink is the `style` of an action node drawn as inline
	// text.
	ActionStyleLink = "link"
	// ActionSizeSmall is the `size` of a small round button, or of a
	// picture button drawn without its label.
	ActionSizeSmall = "s"
	// ActionFillSolid and ActionFillDim are a small round button's `fill`.
	ActionFillSolid = "solid"
	ActionFillDim   = "dim"
	// ListImageSmall is a list's `image_size` for 36-point thumbnails.
	ListImageSmall = "s"
	// MaxActionBadge bounds a picture button's `badge`, in characters.
	MaxActionBadge = 12
	// MaxTextLines bounds a text's `lines`.
	MaxTextLines = 6
)

// validateCompactAction checks what the compact properties of an action
// node mean together.
func validateCompactAction(n Node, path string) error {
	style, _ := n["style"].(string)
	_, hasImage := n["image"]
	if size, has := n["size"]; has {
		if size != ActionSizeSmall {
			return verr(path+".size", `must be "s"`)
		}
		if style != ActionStyleRound && !hasImage {
			return verr(path+".size", `is for a round button (style "round") or a picture button (image)`)
		}
	}
	if _, has := n["fill"]; has {
		if s, _ := n["size"].(string); style != ActionStyleRound || s != ActionSizeSmall {
			return verr(path+".fill", `is for a small round button: give style "round" and size "s"`)
		}
	}
	if b, has := n["badge"]; has {
		if !hasImage {
			return verr(path+".badge", "is a mark on a picture button: give `image` too")
		}
		if s, _ := b.(string); utf8.RuneCountInString(s) > MaxActionBadge {
			return verr(path+".badge", "is longer than %d characters", MaxActionBadge)
		}
	}
	return nil
}

// validateCompactStack checks a stack's `wrap`: only a row wraps.
func validateCompactStack(n Node, path string) error {
	if w, _ := n["wrap"].(bool); w {
		if axis, _ := n["axis"].(string); axis != "h" {
			return verr(path+".wrap", `is for a row: give axis "h"`)
		}
	}
	return nil
}
