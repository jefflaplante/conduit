package gateway

import (
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"conduit/internal/house"
	"conduit/internal/middleware"
)

// GET /api/houses/<id>/plan: a house's plan as it was imported, gzipped
// for a client that takes it, with an ETag (house_state's plan). Owner
// tokens; a member's while the owner shares a home tile with the house and
// their home is on.

const housePathPrefix = "/api/houses/"

func (g *Gateway) handleHousePlan(w http.ResponseWriter, r *http.Request) {
	// No auth info means the auth middleware was told to skip this path: a
	// plan is never public.
	info := middleware.GetAuthInfo(r.Context())
	if info == nil {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	id, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, housePathPrefix), "/plan")
	if !ok || !house.ValidID(id) {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	p := httpPrincipal(info)
	if !p.IsOwner() && !(g.memberHomeOn(p) && g.surface != nil && slices.Contains(g.surface.SharedHouses(), id)) {
		writeJSONError(w, http.StatusForbidden, "house plans are not available to this token")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if g.house == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "the house view is not available on this gateway")
		return
	}
	plan, zipped, err := g.house.files.Zipped(id)
	if errors.Is(err, house.ErrNoPlan) {
		writeJSONError(w, http.StatusNotFound, "no plan is stored for this house")
		return
	}
	if err != nil {
		g.logger.Warn("house: a stored plan is not usable", "error", err)
		writeJSONError(w, http.StatusServiceUnavailable, "the stored plan is not usable")
		return
	}
	h := w.Header()
	h.Set("ETag", `"`+plan.Tag+`"`)
	h.Set("Cache-Control", "private, no-cache")
	h.Set("Vary", "Accept-Encoding, Authorization")
	if etagMatches(r.Header.Get("If-None-Match"), plan.Tag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	body := plan.Raw
	if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		h.Set("Content-Encoding", "gzip")
		body = zipped
	}
	h.Set("Content-Type", "application/json")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method == http.MethodGet {
		_, _ = w.Write(body)
	}
}

func etagMatches(header, tag string) bool {
	for _, t := range strings.Split(header, ",") {
		if t = strings.TrimPrefix(strings.TrimSpace(t), "W/"); t == `"`+tag+`"` || t == "*" {
			return true
		}
	}
	return false
}
