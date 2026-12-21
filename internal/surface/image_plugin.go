package surface

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Images in a scene a plugin drew (docs/plugins.md, "Images"). A plugin's
// tile is resolved like the agent's scene (image.go), with three
// differences that follow from who wrote it:
//
//   - only `url` names a picture. A `path` would read the owner's
//     workspace on a plugin's word, and a `media` id would show any stored
//     image, so neither is taken: `media`, `media_type`, `w` and `h` are
//     the gateway's to write;
//   - a picture that cannot be shown never fails the tile. Its node is
//     replaced by its `alt` text, or left out, and the rest is drawn;
//   - the importer is the caller's, so the gateway can remember what each
//     address gave and not fetch it again at every redraw.

// ResolvePluginImages prepares every image node under root, every picture
// of an html node, every list row's thumbnail and every button's picture, for delivery. It changes root in place and
// returns the scene to store (root, or what stands in for a root that is
// itself a picture that could not be shown) with the reason for each
// picture left out.
func ResolvePluginImages(ctx context.Context, importer ImageImporter, root Node) (Node, []error) {
	r := &pluginImages{ctx: ctx, importer: importer}
	out := r.node(root, 0)
	if out == nil {
		out = Node{"type": "spacer"}
	}
	return out, r.errs
}

type pluginImages struct {
	ctx      context.Context
	importer ImageImporter
	count    int
	errs     []error
}

// node resolves the pictures under n and returns what stands in its
// place: n itself, the text of a picture that could not be shown, or nil
// for one without text.
func (r *pluginImages) node(n Node, depth int) Node {
	if n == nil || depth > 64 {
		return n
	}
	switch t, _ := n["type"].(string); t {
	case "image":
		if err := r.image(n, "image"); err != nil {
			r.errs = append(r.errs, err)
			return imageAlt(n)
		}
		return n
	case "html":
		r.htmlImages(n)
		return n
	case "action":
		// A button drawn as a picture (rich_nodes.go). Without the
		// picture it is still a button with its label.
		if img, ok := n["image"].(map[string]interface{}); ok {
			if err := r.image(img, "action image"); err != nil {
				r.errs = append(r.errs, err)
				delete(n, "image")
				delete(n, "badge")
				smallCoverStandIn(n)
			}
		}
		return n
	case "list":
		// A row's thumbnail (rich_nodes.go). One that cannot be shown is
		// left out; the row is drawn without it.
		for _, it := range asObjects(n["items"]) {
			img, ok := it["image"].(map[string]interface{})
			if !ok {
				continue
			}
			if err := r.image(img, "list item image"); err != nil {
				r.errs = append(r.errs, err)
				delete(it, "image")
			}
		}
		return n
	}
	kids, ok := n["children"].([]interface{})
	if !ok {
		return n
	}
	kept := make([]interface{}, 0, len(kids))
	for _, k := range kids {
		child, ok := k.(map[string]interface{})
		if !ok {
			kept = append(kept, k) // not a node: the validator says so
			continue
		}
		if rep := r.node(child, depth+1); rep != nil {
			kept = append(kept, map[string]interface{}(rep))
		}
	}
	n["children"] = kept
	return n
}

// htmlImages resolves an html node's `images`; an entry that cannot be
// shown is left out, and the markup's <img> for it shows nothing.
func (r *pluginImages) htmlImages(n Node) {
	entries, ok := n["images"].([]interface{})
	if !ok {
		return
	}
	kept := make([]interface{}, 0, len(entries))
	seen := map[string]bool{}
	for _, entry := range entries {
		img, ok := entry.(map[string]interface{})
		if !ok {
			kept = append(kept, entry)
			continue
		}
		name, _ := img["name"].(string)
		var err error
		switch {
		case !ValidID(name):
			err = fmt.Errorf("html image: name %q is not an id", name)
		case seen[name]:
			err = fmt.Errorf("html image %s: the name is used twice", name)
		default:
			err = r.image(img, "html image "+name)
		}
		if err != nil {
			r.errs = append(r.errs, err)
			continue
		}
		seen[name] = true
		kept = append(kept, entry)
	}
	if len(kept) == 0 {
		delete(n, "images")
		return
	}
	n["images"] = kept
}

// image imports one picture by its url and writes what the client needs
// into img.
func (r *pluginImages) image(img Node, label string) error {
	r.count++
	if id, _ := img["id"].(string); id != "" {
		label += " " + id
	}
	// What only the gateway writes.
	for _, k := range []string{"media", "media_type", "w", "h"} {
		delete(img, k)
	}
	if _, has := img["path"]; has {
		return fmt.Errorf("%s: a plugin names a picture by url, never by path", label)
	}
	url, _ := img["url"].(string)
	url = strings.TrimSpace(url)
	switch {
	case url == "":
		return fmt.Errorf("%s: needs url", label)
	case r.count > maxImagesPerScene:
		return fmt.Errorf("%s: more than %d images in one scene", label, maxImagesPerScene)
	case r.importer == nil:
		return errors.New("images are not available: this gateway has no media store")
	}
	ref, err := r.importer.ImportURL(r.ctx, url)
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	img["media"] = ref.ID
	img["media_type"] = ref.MediaType
	if ref.Width > 0 && ref.Height > 0 {
		img["w"] = float64(ref.Width)
		img["h"] = float64(ref.Height)
	}
	return nil
}

// imageAlt is what stands in for an image node that cannot be shown: its
// `alt` as a caption, in the same place, or nothing.
func imageAlt(img Node) Node {
	alt, _ := img["alt"].(string)
	if alt = strings.TrimSpace(alt); alt == "" {
		return nil
	}
	out := Node{"type": "text", "style": "caption", "value": alt}
	for _, k := range []string{"id", "slot", "span", "grow"} {
		if v, ok := img[k]; ok {
			out[k] = v
		}
	}
	return out
}

// smallCoverStandIn turns a small cover (compact_nodes.go) whose picture
// could not be shown into a small round play button: a generic cover that
// keeps to its cell, where a plain button would be as wide as its label
// and push a grid of covers apart. The label stays the hover help and
// what assistive technology reads; the badge went with the picture.
func smallCoverStandIn(n Node) {
	if size, _ := n["size"].(string); size != ActionSizeSmall {
		return
	}
	if style, _ := n["style"].(string); style != "" {
		return
	}
	n["style"] = ActionStyleRound
	if icon, _ := n["icon"].(string); icon == "" {
		n["icon"] = "play"
	}
}
