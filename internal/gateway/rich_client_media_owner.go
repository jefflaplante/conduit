package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"conduit/internal/database"
	"conduit/internal/media"
	"conduit/internal/principal"
	"conduit/internal/surface"
)

// Media ownership (multi-user design 5.2 and 7, phase 4). Every image
// stored while the household has members records who stored it
// (media_owner, migration 21): the owner for the owner's and the
// system's imports and uploads, the member for a member's. An image with
// no record is the owner's (stored before there were members). A member
// may fetch an image (GET /api/media/<id>) and name it in a scene only
// when they are recorded for it; besides that a member may fetch the
// images on the owner's shared home tiles while their home is on. Nothing
// is recorded, and nothing changes, in an install without members.

func (g *Gateway) gatewayDB() *sql.DB {
	if g.sessions == nil {
		return nil
	}
	return g.sessions.DB()
}

// mediaOwnerID is the principal recorded for an import by p.
func mediaOwnerID(p principal.Principal) string {
	if p.IsMember() {
		return p.ID
	}
	return database.MediaOwnerOwner
}

// recordMediaOwner records who stored media id (existed: the bytes were
// stored before this import). A member's image that cannot be recorded
// is refused (the member could not fetch it); an owner's record failing
// is only logged, since the owner reads every image anyway, except for one
// they sent: a member who sent the same picture may be removed, and only
// the record keeps the owner's.
func (g *Gateway) recordMediaOwner(ctx context.Context, id string, existed, upload bool) error {
	if !g.hasMembers() {
		return nil
	}
	p, _ := principal.From(ctx)
	err := database.RecordMediaOwner(ctx, g.gatewayDB(), id, mediaOwnerID(p), existed)
	if err == nil {
		return nil
	}
	if p.IsMember() {
		g.logger.Warn("member image not recorded; refused", "principal", p.ID, "error", err)
		return errors.New("could not store the image")
	}
	g.logger.Warn("media owner not recorded", "error", err)
	if upload {
		return errors.New("could not store the image")
	}
	return nil
}

// memberOwnsMedia reports whether image id is recorded for member p.
func (g *Gateway) memberOwnsMedia(p principal.Principal, id string) bool {
	owned, err := database.MediaOwnedBy(context.Background(), g.gatewayDB(), id, p.ID)
	return err == nil && owned
}

// putMedia stores data for the principal on ctx and records it.
func (g *Gateway) putMedia(ctx context.Context, data []byte, name string, upload bool) (*media.Item, error) {
	_, statErr := g.media.Stat(media.IDOf(data))
	item, err := g.media.Put(data, name, upload)
	if err != nil {
		return nil, err
	}
	if err := g.recordMediaOwner(ctx, item.ID, statErr == nil, upload); err != nil {
		return nil, err
	}
	return item, nil
}

// LookupFor implements surface.MemberImageLookup: a member may name a
// stored image in a scene only when recorded for it.
func (m mediaImporter) LookupFor(ctx context.Context, id string) (*surface.ImageRef, bool) {
	p, _ := principal.From(ctx)
	if !p.IsMember() || !media.ValidID(id) || m.g.memberRefusal(p) != nil {
		return nil, false
	}
	if owned, err := database.MediaOwnedBy(ctx, m.g.gatewayDB(), id, p.ID); err != nil || !owned {
		return nil, false
	}
	return m.Lookup(id)
}

// memberMayReadMedia reports whether member p may fetch image id now: the
// member may act, and is recorded for the image or (home on) it is on a
// tile the owner shares. An image with no record at all is read the
// pre-phase-4 way: only when it is shown on one of the member's own
// sessions' surfaces, which the member could only have done by importing
// it themselves (members could never name a stored id before phase 4).
func (g *Gateway) memberMayReadMedia(p principal.Principal, id string) bool {
	if !p.IsMember() || !media.ValidID(id) || g.memberRefusal(p) != nil {
		return false
	}
	ctx := context.Background()
	db := g.gatewayDB()
	if owned, err := database.MediaOwnedBy(ctx, db, id, p.ID); err == nil && owned {
		return true
	}
	if g.surface != nil && g.memberHomeOn(p) {
		for _, shared := range g.surface.SharedHomeMediaIDs(g.memberViewAllowed(p)) {
			if shared == id {
				return true
			}
		}
	}
	return g.legacyMemberMedia(ctx, db, p, id)
}

// legacyMemberMedia is the phase 1 rule, kept for images with no owner
// record: shown on a surface of one of p's own sessions.
func (g *Gateway) legacyMemberMedia(ctx context.Context, db *sql.DB, p principal.Principal, id string) bool {
	if db == nil || g.surface == nil || g.sessions == nil {
		return false
	}
	var rows int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM media_owner WHERE id = ?`, id).Scan(&rows); err != nil || rows > 0 {
		return false
	}
	keys, err := g.sessions.PrincipalSessionKeys(p.ID)
	if err != nil {
		return false
	}
	needle := `"media":"` + id + `"`
	for _, k := range keys {
		raw, err := json.Marshal(g.surface.Store().Snapshot(k))
		if err == nil && strings.Contains(string(raw), needle) {
			return true
		}
	}
	return false
}

// memberHomeMediaIDs lists the images on members' saved home tiles, which
// the daily sweep keeps like the owner's. Any read error is returned: the
// sweep then deletes nothing.
func (g *Gateway) memberHomeMediaIDs() ([]string, error) {
	db := g.gatewayDB()
	if db == nil {
		return nil, nil
	}
	rows, err := db.Query(`SELECT root FROM surface_home_widgets WHERE principal != 'owner'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var raw sql.NullString
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		if !raw.Valid || raw.String == "" || raw.String == "null" {
			continue // a placement-only row has no scene
		}
		var root surface.Node
		if err := json.Unmarshal([]byte(raw.String), &root); err != nil {
			return nil, fmt.Errorf("member home tile: %w", err)
		}
		ids = append(ids, surface.MediaIDs(root)...)
	}
	return ids, rows.Err()
}

// pruneMediaOwners forgets the owner records of images no longer stored.
func (g *Gateway) pruneMediaOwners() {
	db := g.gatewayDB()
	if db == nil || g.media == nil {
		return
	}
	ctx := context.Background()
	ids, err := database.MediaOwnerIDs(ctx, db)
	if err != nil {
		return
	}
	var gone []string
	for _, id := range ids {
		if _, err := g.media.Stat(id); errors.Is(err, media.ErrNotFound) {
			gone = append(gone, id)
		}
	}
	if err := database.DeleteMediaOwnerRows(ctx, db, gone); err != nil {
		g.logger.Warn("media owner records not pruned", "error", err)
	}
}
