package surface

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"conduit/internal/principal"
)

// Images on a surface. A scene is JSON, an image is not, so an `image`
// node carries a reference: the agent names a file in its workspace
// (`path`) or a web address (`url`), the gateway copies the bytes into its
// media store, and the node the client receives has `media` (the store id)
// plus what the client needs to lay it out. The client fetches the bytes
// from the gateway with its own token; it is never sent to an address the
// agent chose.

// ImageRef is a stored image as a scene refers to it.
type ImageRef struct {
	ID        string
	MediaType string
	Width     int
	Height    int
}

// ImageImporter copies an image into the gateway's media store. The
// gateway provides it (gateway/rich_client_media.go); without one, image
// nodes are refused.
type ImageImporter interface {
	// ImportPath stores a file from the agent's workspace or sandbox.
	ImportPath(ctx context.Context, path string) (*ImageRef, error)
	// ImportURL fetches and stores an image from the web.
	ImportURL(ctx context.Context, url string) (*ImageRef, error)
	// Lookup finds an image already in the store.
	Lookup(id string) (*ImageRef, bool)
}

// MemberImageLookup is implemented by an importer that knows who may use a
// stored image (the gateway's media ownership index, phase 4): LookupFor
// finds image id only when the principal on ctx is recorded for it.
type MemberImageLookup interface {
	LookupFor(ctx context.Context, id string) (*ImageRef, bool)
}

// SetImageImporter installs the importer behind image nodes.
func (h *Hub) SetImageImporter(i ImageImporter) {
	h.mu.Lock()
	h.images = i
	h.mu.Unlock()
}

// maxImagesPerScene bounds the imports one tool call can trigger.
const maxImagesPerScene = 24

// ResolveImages also prepares the pictures of html nodes (their `images`
// entries), which count toward the same limit.
//
// ResolveImages prepares every image node under node for delivery: it
// imports `path` or `url` and writes `media`, `media_type` and, when known,
// `w` and `h` into the node. A node that already carries a valid `media`
// id (the agent re-sent what Canvas get returned) is left as it is. It
// changes node in place and returns the number of image nodes.
func (h *Hub) ResolveImages(ctx context.Context, node Node) (int, error) {
	h.mu.RLock()
	importer := h.images
	h.mu.RUnlock()
	count := 0
	err := walkImages(node, 0, func(img Node) error {
		count++
		if count > maxImagesPerScene {
			return verr("image", "more than %d images in one scene", maxImagesPerScene)
		}
		if importer == nil {
			return errors.New("images are not available: this gateway has no media store")
		}
		return resolveImage(ctx, importer, img)
	})
	return count, err
}

func resolveImage(ctx context.Context, importer ImageImporter, img Node) error {
	label := "image"
	if id, _ := img["id"].(string); id != "" {
		label = "image " + id
	}
	_, isNode := img["type"]
	_, named := img["name"]
	if !isNode && !named {
		// A list row's thumbnail (rich_nodes.go): an html node's picture
		// always has a name.
		label = "list item image"
	} else if !isNode {
		// A picture of an html node, shown with <img src="media:NAME">.
		name, _ := img["name"].(string)
		if !ValidID(name) {
			return verr("html image", "name %q must match [A-Za-z0-9][A-Za-z0-9_.-]{0,63}", name)
		}
		label = "html image " + name
	}
	path, _ := img["path"].(string)
	url, _ := img["url"].(string)
	media, _ := img["media"].(string)
	path, url = strings.TrimSpace(path), strings.TrimSpace(url)

	var ref *ImageRef
	var err error
	switch {
	case path != "" && url != "":
		return verr(label, "give path or url, not both")
	case path != "":
		ref, err = importer.ImportPath(ctx, path)
	case url != "":
		ref, err = importer.ImportURL(ctx, url)
	case media != "":
		// A member's turn may name a stored image by id only when the
		// media ownership index records the member for it (phase 4):
		// ids are content hashes shared by every user, so reuse could
		// otherwise show (and make readable to the member) an image
		// someone else stored. Missing and not the member's get the same
		// answer.
		if p, _ := principal.From(ctx); p.IsMember() {
			ml, can := importer.(MemberImageLookup)
			if !can {
				return verr(label, "give the image's url again (stored image ids cannot be reused here)")
			}
			owned, ok := ml.LookupFor(ctx, media)
			if !ok {
				return verr(label, "give the image's url again (stored image ids cannot be reused here)")
			}
			ref = owned
			break
		}
		known, ok := importer.Lookup(media)
		if !ok {
			return verr(label, "media %q is not in the store any more; give path or url again", media)
		}
		ref = known
	default:
		return verr(label, "needs path (a file in the workspace) or url")
	}
	if err != nil {
		return fmt.Errorf("%s: %w", label, err)
	}
	img["media"] = ref.ID
	img["media_type"] = ref.MediaType
	delete(img, "w")
	delete(img, "h")
	if ref.Width > 0 && ref.Height > 0 {
		img["w"] = float64(ref.Width)
		img["h"] = float64(ref.Height)
	}
	return nil
}

// walkImages calls fn for every node of type image under v. Nodes nest
// through arrays and objects of any name (children, template slots), so
// the walk follows all of them; depth is bounded like the validator's.
func walkImages(v interface{}, depth int, fn func(Node) error) error {
	if depth > 64 {
		return nil
	}
	switch t := v.(type) {
	case map[string]interface{}: // Node is an alias of this type
		return walkImageMap(t, depth, fn)
	case []interface{}:
		for _, item := range t {
			if err := walkImages(item, depth+1, fn); err != nil {
				return err
			}
		}
	}
	return nil
}

func walkImageMap(m map[string]interface{}, depth int, fn func(Node) error) error {
	typ, _ := m["type"].(string)
	if typ == "image" {
		return fn(m)
	}
	if typ == "html" {
		// An html node's pictures: entries of `images`, each stored like
		// an image node. Names must be unique within the node.
		entries, _ := m["images"].([]interface{})
		seen := map[string]bool{}
		for _, entry := range entries {
			img, ok := entry.(map[string]interface{})
			if !ok {
				continue
			}
			name, _ := img["name"].(string)
			if seen[name] {
				return verr("html image", "name %q is used twice", name)
			}
			seen[name] = true
			if err := fn(img); err != nil {
				return err
			}
		}
		return nil
	}
	if typ == "action" {
		// A button's picture is stored like an image node.
		if img, ok := m["image"].(map[string]interface{}); ok {
			return fn(img)
		}
		return nil
	}
	if typ == "list" {
		// A row's thumbnail is stored like an image node.
		for _, it := range asObjects(m["items"]) {
			img, ok := it["image"].(map[string]interface{})
			if !ok {
				continue
			}
			if err := fn(img); err != nil {
				return err
			}
		}
	}
	for _, child := range m {
		if err := walkImages(child, depth+1, fn); err != nil {
			return err
		}
	}
	return nil
}

// MediaIDs returns the media ids every image node under node refers to.
// The gateway uses it to know which stored files a saved scene still needs.
func MediaIDs(node Node) []string {
	var ids []string
	_ = walkImages(node, 0, func(img Node) error {
		if id, _ := img["media"].(string); id != "" {
			ids = append(ids, id)
		}
		return nil
	})
	return ids
}

// HomeMediaIDs returns the media ids used by the saved home tiles.
func (h *Hub) HomeMediaIDs() []string {
	ids, _ := h.HomeMediaIDsErr()
	return ids
}

// HomeMediaIDsErr is HomeMediaIDs with the error of reading the home
// (a media sweep must not take a failed read for "no images"). The
// plugin sheets held open count too: they are shown, though no home
// snapshot holds them.
func (h *Hub) HomeMediaIDsErr() ([]string, error) {
	h.home.mu.Lock()
	err := h.loadLocked()
	var snap *Op
	if err == nil {
		snap = h.home.store.Snapshot(homeKey)
	}
	h.home.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if snap == nil {
		return nil, nil
	}
	var ids []string
	for _, w := range snap.Widgets {
		ids = append(ids, MediaIDs(w.Root)...)
	}
	return ids, nil
}
