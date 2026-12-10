package surface

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/principal"
)

type lookupImporter struct{ looked bool }

func (l *lookupImporter) ImportPath(context.Context, string) (*ImageRef, error) { return nil, nil }
func (l *lookupImporter) ImportURL(context.Context, string) (*ImageRef, error)  { return nil, nil }
func (l *lookupImporter) Lookup(id string) (*ImageRef, bool) {
	l.looked = true
	return &ImageRef{ID: id, MediaType: "image/png"}, true
}

// Low(2): a member's scene cannot reuse a stored image id.
func TestResolveImage_MemberCannotReuseMediaID(t *testing.T) {
	ana, _ := principal.Member("m_ana")
	imp := &lookupImporter{}
	node := Node{"type": "image", "id": "pic", "media": "abc123"}
	err := resolveImage(principal.With(context.Background(), ana), imp, node)
	if err == nil || !strings.Contains(err.Error(), "url") || imp.looked {
		t.Fatalf("member reuse: err=%v looked=%v", err, imp.looked)
	}
	if err := resolveImage(principal.With(context.Background(), principal.Owner), imp, Node{"type": "image", "media": "abc123"}); err != nil || !imp.looked {
		t.Fatalf("owner reuse: err=%v looked=%v", err, imp.looked)
	}
}

// ownerIndexImporter answers LookupFor from an ownership table.
type ownerIndexImporter struct {
	lookupImporter
	owned map[string]string // id -> principal
}

func (o *ownerIndexImporter) LookupFor(ctx context.Context, id string) (*ImageRef, bool) {
	p, _ := principal.From(ctx)
	if o.owned[id] != p.ID {
		return nil, false
	}
	return &ImageRef{ID: id, MediaType: "image/png"}, true
}

// Phase 4: with the ownership index a member may reuse only the ids
// recorded for them; someone else's id and a missing one get the same
// answer, and the owner's plain Lookup is never asked.
func TestResolveImage_MemberReusesOwnMediaOnly(t *testing.T) {
	ana, _ := principal.Member("m_ana")
	imp := &ownerIndexImporter{owned: map[string]string{"mine": "m_ana", "bos": "m_bo"}}
	ctx := principal.With(context.Background(), ana)
	node := Node{"type": "image", "media": "mine"}
	if err := resolveImage(ctx, imp, node); err != nil || node["media"] != "mine" {
		t.Fatalf("own id: %v %v", err, node)
	}
	var msgs []string
	for _, id := range []string{"bos", "missing"} {
		err := resolveImage(ctx, imp, Node{"type": "image", "media": id})
		if err == nil {
			t.Fatalf("%s accepted", id)
		}
		msgs = append(msgs, strings.ReplaceAll(err.Error(), id, ""))
	}
	if msgs[0] != msgs[1] || imp.looked {
		t.Fatalf("answers differ or owner lookup used: %q looked=%v", msgs, imp.looked)
	}
}
