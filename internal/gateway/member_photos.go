package gateway

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"time"

	"conduit/internal/auth"
	"conduit/internal/database"
	"conduit/internal/media"
	"conduit/internal/members"
	"conduit/internal/middleware"
	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

// Members' photos (docs/household-setup.md). A member sends pictures from
// Aegis like the owner: POST /api/media, then the ids on a chat message.
// They are kept in the media store under the member's name
// (rich_client_media_owner.go) and nowhere else: no copy goes to the
// workspace, which is the owner's. The model gets the picture or its
// description once, with the message; the Image tool looks again.

// memberUploadsPerDay is how many pictures a member may store in 24 hours.
const memberUploadsPerDay = 200

// photosFor reports whether p may send pictures: the owner, and an active
// member who is not a guest.
func (g *Gateway) photosFor(p principal.Principal) bool {
	if !p.IsMember() {
		return p.IsOwner()
	}
	return g.media != nil && g.gatewayDB() != nil && g.ownDevices(p)
}

// acceptMemberUpload lets a member's token through to acceptUpload as that
// member, and everyone else to the owner's check.
func (g *Gateway) acceptMemberUpload(w http.ResponseWriter, r *http.Request) {
	var p principal.Principal
	if info := middleware.GetAuthInfo(r.Context()); info != nil {
		p = auth.TokenPrincipal(info.Metadata)
	}
	if !p.IsMember() {
		g.requireOwnerRole(http.HandlerFunc(g.acceptUpload)).ServeHTTP(w, r)
		return
	}
	if !g.photosFor(p) {
		writeJSONError(w, http.StatusForbidden, "this account cannot send pictures")
		return
	}
	n, err := database.MediaStoredSince(r.Context(), g.gatewayDB(), p.ID, time.Now().Add(-24*time.Hour))
	if err != nil {
		g.logger.Error("member upload refused", "principal", p.ID, "error", err)
		writeJSONError(w, http.StatusInternalServerError, "could not store the image")
		return
	}
	if n >= memberUploadsPerDay {
		writeJSONError(w, http.StatusTooManyRequests, "too many pictures today; try again tomorrow")
		return
	}
	g.acceptUpload(w, r.WithContext(principal.With(r.Context(), p)))
}

// memberPhotos implements types.PhotoService for one member.
type memberPhotos struct {
	g *Gateway
	p principal.Principal
}

// photosService gives the member view its pictures (nil: none).
func (g *Gateway) photosService(p principal.Principal) types.PhotoService {
	if !p.IsMember() || !g.photosFor(p) {
		return nil
	}
	return memberPhotos{g: g, p: p}
}

// photoIDRe is a picture's id, or the start of one as a message names it.
var photoIDRe = regexp.MustCompile(`^[0-9a-f]{12,64}$`)

var errNoSuchPhoto = errors.New("there is no such picture; use the id from the message it came with")

// Photo reads one of the member's own pictures.
func (m memberPhotos) Photo(ctx context.Context, id string) ([]byte, string, error) {
	if !photoIDRe.MatchString(id) || !m.g.photosFor(m.p) {
		return nil, "", errNoSuchPhoto
	}
	ids, err := database.MediaOwnedWithPrefix(ctx, m.g.gatewayDB(), m.p.ID, id)
	if err != nil || len(ids) != 1 {
		return nil, "", errNoSuchPhoto
	}
	item, data, err := m.g.media.Read(ids[0])
	if err != nil {
		return nil, "", errNoSuchPhoto
	}
	if !media.ModelReadable(item.MediaType) {
		return nil, "", errors.New("this kind of picture cannot be looked at; a JPEG or PNG can")
	}
	return data, item.MediaType, nil
}

// photosOn says at a turn's admission whether m has the Image tool.
func photosOn(m members.Member) bool { return m.Kind != members.KindGuest }
