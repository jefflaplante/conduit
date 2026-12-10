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
