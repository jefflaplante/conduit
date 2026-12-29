package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"conduit/internal/ai"
	"conduit/internal/auth"
	"conduit/internal/config"
	"conduit/internal/datadir"
	"conduit/internal/httpsafe"
	"conduit/internal/media"
	"conduit/internal/middleware"
	"conduit/internal/monitoring"
	"conduit/internal/principal"
	"conduit/internal/sandbox"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
	"conduit/internal/tools/web"
)

// Images for rich clients (docs/rich-client.md, "Images"):
//
//   - the agent shows a picture with a canvas `image` node; the bytes are
//     copied into the media store and the client fetches them from
//     GET /api/media/<id>;
//   - the user sends pictures with POST /api/media and names the returned
//     ids in a chat message's `attachments`.
//
// The store lives under <data_dir>/media. Ids are content hashes, so
// fetching one needs a valid token and the id.

const (
	// mediaPruneAge is how long a stored file nothing refers to is kept.
	mediaPruneAge = 7 * 24 * time.Hour
	// mediaFetchTimeout bounds fetching an image the agent named by URL.
	mediaFetchTimeout = 20 * time.Second
	// maxChatAttachments bounds the images on one chat message.
	maxChatAttachments = 6
	// uploadsDirName is where uploads are copied inside the workspace, so
	// the agent's file tools can open them.
	uploadsDirName = "uploads"
)

// initMedia opens the media store. A failure leaves images off (the
// endpoints answer 503 and image nodes are refused) without stopping the
// gateway.
func (g *Gateway) initMedia(cfg *config.Config) {
	dd, err := datadir.New(cfg.DataDir)
	if err != nil {
		g.logger.Error("media store disabled: cannot resolve the data directory", "error", err)
		return
	}
	store, err := media.NewStore(filepath.Join(dd.Root(), "media"), 0)
	if err != nil {
		g.logger.Error("media store disabled", "error", err)
		return
	}
	g.media = store
}

// mediaPruneInterval is how often a running gateway prunes.
const mediaPruneInterval = 24 * time.Hour

// mediaKeepSet is every stored image something still refers to: saved
// session surfaces, home tiles, members' homes, saved views (canvas, tile
// and page), chat messages (the media_ids a rich client sent with a
// message; thread history shows them) and thread memos. media_sweep and
// uploads_sweep keep these whatever their age. Any source that cannot be
// read fails the whole set: the sweeps then delete nothing.
func (g *Gateway) mediaKeepSet(ctx context.Context) (map[string]bool, error) {
	keep := map[string]bool{}
	add := func(what string, ids []string, err error) error {
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		for _, id := range ids {
			keep[id] = true
		}
		return nil
	}
	if g.surface != nil {
		ids, err := g.surfaceStore().mediaIDs()
		if err := add("saved surfaces", ids, err); err != nil {
			return nil, err
		}
		ids, err = g.surface.HomeMediaIDsErr()
		if err := add("home tiles", ids, err); err != nil {
			return nil, err
		}
		ids, err = g.memberHomeMediaIDs()
		if err := add("member homes", ids, err); err != nil {
			return nil, err
		}
		_ = add("members' plugin tiles", g.surface.MemberPluginMediaIDs(), nil)
	}
	if db := g.gatewayDB(); db != nil {
		ids, err := savedViewMediaIDs(ctx, db)
		if err := add("saved views", ids, err); err != nil {
			return nil, err
		}
	}
	// Queued client calls (surface/client-queue.json) carry a client tool's
	// own arguments: opaque data the client interprets, not scene nodes. No
	// field there names a stored image the gateway serves, so nothing in
	// the queue is a media reference to keep.
	if db := g.gatewayDB(); db != nil {
		ids, err := messageMediaIDs(ctx, db)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			keep[id] = true
		}
	}
	// Images a memo of a deleted (or due) thread still refers to (#68).
	if svc := g.threadSvc(); svc != nil {
		memoIDs, err := svc.store.MemoMediaIDs(ctx)
		if err != nil {
			return nil, fmt.Errorf("memo media unavailable: %w", err)
		}
		for _, id := range memoIDs {
			keep[id] = true
		}
	}
	return keep, nil
}

// pruneMedia drops session surfaces nobody has changed for a month, then
// stored files that are old and that nothing refers to (mediaKeepSet). It
// runs at start and once a day after that, only when the housekeeping
// runner is unavailable; otherwise surface_sessions_prune and media_sweep
// do the same through the runner (housekeeping_sweeps.go).
func (g *Gateway) pruneMedia() {
	if g.media == nil {
		return
	}
	if g.surface != nil {
		if n, err := g.surfaceStore().prune(); err != nil {
			g.logger.Warn("saved surfaces not pruned", "error", err)
		} else if n > 0 {
			g.logger.Info("saved surfaces pruned", "removed", n)
		}
	}
	keep, err := g.mediaKeepSet(context.Background())
	if err != nil {
		g.logger.Warn("media prune skipped: keep set incomplete", "error", err)
		return
	}
	n, err := g.media.Prune(mediaPruneAge, func(id string) bool { return keep[id] })
	if err != nil {
		g.logger.Warn("media prune failed", "error", err)
		return
	}
	if n > 0 {
		g.logger.Info("media store pruned", "removed", n, "kept_for_home_tiles", len(keep))
	}
	g.pruneMediaOwners()
}

// pruneMediaDaily prunes until ctx ends.
func (g *Gateway) pruneMediaDaily(ctx context.Context) {
	ticker := time.NewTicker(mediaPruneInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			g.pruneMedia()
		}
	}
}

// mediaImporter is the surface's way into the media store.
type mediaImporter struct{ g *Gateway }

func imageRef(item *media.Item) *surface.ImageRef {
	return &surface.ImageRef{ID: item.ID, MediaType: item.MediaType, Width: item.Width, Height: item.Height}
}

func (m mediaImporter) Lookup(id string) (*surface.ImageRef, bool) {
	if m.g.media == nil {
		return nil, false
	}
	item, err := m.g.media.Stat(id)
	if err != nil {
		return nil, false
	}
	return imageRef(item), true
}

// ImportPath stores a file the agent named. The path goes through the
// same sandbox as the Read tool: relative paths resolve from the
// workspace, symlinks are followed before the check, and anything outside
// the allowed roots is refused.
func (m mediaImporter) ImportPath(ctx context.Context, path string) (*surface.ImageRef, error) {
	g := m.g
	if g.media == nil {
		return nil, errors.New("the media store is not available")
	}
	// A member's turn may not name a file: the sandbox is the owner's
	// workspace (multi-user design 5.3).
	if p, _ := principal.From(ctx); p.IsMember() {
		return nil, errors.New("images from files are not available in this conversation; give a url")
	}
	resolved := path
	if !filepath.IsAbs(resolved) {
		base := g.config.Workspace.ContextDir
		if base == "" {
			base = g.config.Tools.Sandbox.WorkspaceDir
		}
		resolved = filepath.Join(base, path)
	}
	real, err := sandbox.FromConfig(g.config.Tools.Sandbox).Resolve(resolved)
	if err != nil {
		return nil, fmt.Errorf("path %q is not readable from the sandbox", path)
	}
	info, err := os.Stat(real)
	if err != nil || info.IsDir() {
		return nil, fmt.Errorf("no file at %q", path)
	}
	if info.Size() > g.media.MaxBytes() {
		return nil, fmt.Errorf("%q is %d bytes; the limit for an image is %d", path, info.Size(), g.media.MaxBytes())
	}
	data, err := os.ReadFile(real)
	if err != nil {
		return nil, fmt.Errorf("cannot read %q", path)
	}
	item, err := g.putMedia(ctx, data, filepath.Base(real), false)
	if err != nil {
		return nil, mediaPutError(path, err)
	}
	return imageRef(item), nil
}

// ImportURL fetches an image the agent named by address. The gateway
// fetches it, not the client, so the client is never sent to an address
// the agent chose; the fetch goes through the same SSRF guard as WebFetch.
func (m mediaImporter) ImportURL(ctx context.Context, rawURL string) (*surface.ImageRef, error) {
	g := m.g
	if g.media == nil {
		return nil, errors.New("the media store is not available")
	}
	if !strings.HasPrefix(rawURL, "https://") && !strings.HasPrefix(rawURL, "http://") {
		return nil, fmt.Errorf("url must start with http:// or https://")
	}
	policy := httpsafe.Policy{
		BlockPrivate: g.config.Tools.Web.BlockPrivateNetworks,
		AllowedHosts: append([]string(nil), g.config.Tools.Web.AllowedHosts...),
	}
	client := g.mediaHTTPClient
	// A member's image fetch never reaches private or loopback addresses,
	// whatever tools.web allows the owner (and never uses a test client).
	if p, _ := principal.From(ctx); p.IsMember() {
		policy, client = web.MemberSSRFPolicy(&types.ToolServices{ConfigMgr: g.config}), nil
	}
	if client == nil {
		client = httpsafe.NewClient(policy, mediaFetchTimeout, nil)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("url is not valid")
	}
	req.Header.Set("Accept", "image/*")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not fetch the image: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the image address answered %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, g.media.MaxBytes()+1))
	if err != nil {
		return nil, fmt.Errorf("could not read the image: %v", err)
	}
	item, err := g.putMedia(ctx, data, "", false)
	if err != nil {
		return nil, mediaPutError(rawURL, err)
	}
	return imageRef(item), nil
}

func mediaPutError(source string, err error) error {
	switch {
	case errors.Is(err, media.ErrUnsupported):
		return fmt.Errorf("%q is not a PNG, JPEG, GIF, WebP, TIFF or SVG image", source)
	case errors.Is(err, media.ErrTooLarge):
		return fmt.Errorf("%q is too large for an image (limit %d MB)", source, media.DefaultMaxBytes>>20)
	case errors.Is(err, media.ErrEmpty):
		return fmt.Errorf("%q is empty", source)
	}
	return fmt.Errorf("could not store %q", source)
}

// handleMedia serves GET /api/media/<id> and accepts POST /api/media.
func (g *Gateway) handleMedia(w http.ResponseWriter, r *http.Request) {
	if g.media == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "the media store is not available")
		return
	}
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/media"), "/")
	switch {
	case r.Method == http.MethodGet && id != "":
		// A member's token reads only the images recorded for it and,
		// with home on, those on tiles the owner shares (phase 4,
		// rich_client_media_owner.go); one answer for "missing" and "not
		// yours".
		if info := middleware.GetAuthInfo(r.Context()); info != nil {
			if p := auth.TokenPrincipal(info.Metadata); p.IsMember() && !g.memberMayReadMedia(p, id) {
				writeJSONError(w, http.StatusNotFound, "no such image")
				return
			}
			if role, _ := auth.TokenRole(info.Metadata); role == auth.RoleMember && !auth.TokenPrincipal(info.Metadata).IsMember() {
				writeJSONError(w, http.StatusNotFound, "no such image")
				return
			}
		}
		start := time.Now()
		n, err := g.serveMedia(w, r, id)
		perf := monitoring.Perf()
		perf.MediaGetDuration.At(monitoring.OutcomeOf(err)).ObserveSince(start)
		perf.MediaGetBytes.Add(int64(n))
	case r.Method == http.MethodPost && id == "":
		g.acceptMemberUpload(w, r)
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// serveMedia writes the stored image id. It returns the image bytes it
// wrote (0 for a 304) and the store's error when there is no such image.
func (g *Gateway) serveMedia(w http.ResponseWriter, r *http.Request, id string) (int, error) {
	item, data, err := g.media.Read(id)
	if err != nil {
		writeJSONError(w, http.StatusNotFound, "no such image")
		return 0, err
	}
	h := w.Header()
	h.Set("Content-Type", item.MediaType)
	// The bytes are a picture and nothing else: no sniffing, and an SVG
	// opened directly gets no scripts, no plugins and no network.
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	h.Set("Content-Disposition", "inline")
	// The id is the hash of the content, so it never changes.
	h.Set("Cache-Control", "private, max-age=31536000, immutable")
	h.Set("ETag", `"`+item.ID+`"`)
	if match := r.Header.Get("If-None-Match"); match == `"`+item.ID+`"` {
		w.WriteHeader(http.StatusNotModified)
		return 0, nil
	}
	h.Set("Content-Length", fmt.Sprint(len(data)))
	w.WriteHeader(http.StatusOK)
	n, _ := w.Write(data)
	return n, nil
}

// acceptUpload stores one image sent as the raw request body. The type is
// read from the bytes; Content-Type is not trusted. The file is also
// copied into the workspace so the agent's tools can open it.
func (g *Gateway) acceptUpload(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "the image exceeds the upload limit")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "could not read the upload")
		return
	}
	item, err := g.putMedia(r.Context(), data, r.Header.Get("X-Filename"), true)
	switch {
	case errors.Is(err, media.ErrUnsupported):
		writeJSONError(w, http.StatusUnsupportedMediaType, "not a PNG, JPEG, GIF, WebP, TIFF or SVG image")
		return
	case errors.Is(err, media.ErrTooLarge):
		writeJSONError(w, http.StatusRequestEntityTooLarge, "the image exceeds the upload limit")
		return
	case errors.Is(err, media.ErrEmpty):
		writeJSONError(w, http.StatusBadRequest, "empty upload")
		return
	case err != nil:
		g.logger.Error("media upload failed", "error", err)
		writeJSONError(w, http.StatusInternalServerError, "could not store the image")
		return
	}
	// The workspace is the owner's: a member's picture is not copied there.
	rel := ""
	if p, _ := principal.From(r.Context()); !p.IsMember() {
		rel, err = g.saveUploadToWorkspace(item, data)
	}
	if err != nil {
		// The model can still see the picture; only file tools cannot.
		g.logger.Warn("upload not copied to the workspace", "error", err)
	}
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"id": item.ID, "media_type": item.MediaType, "bytes": item.Bytes,
		"width": item.Width, "height": item.Height, "path": rel,
	})
}

// uploadRelPath is where an upload is copied inside the workspace:
// uploads/<day>/<short id><ext>. It depends only on the item, so the chat
// path can name the file without having saved it itself.
func uploadRelPath(item *media.Item) string {
	day := "undated"
	if len(item.CreatedAt) >= 10 {
		day = item.CreatedAt[:10]
	}
	return filepath.ToSlash(filepath.Join(uploadsDirName, day, item.ID[:12]+media.Extension(item.MediaType)))
}

func (g *Gateway) workspaceDir() string {
	if dir := g.config.Workspace.ContextDir; dir != "" {
		return dir
	}
	return g.config.Tools.Sandbox.WorkspaceDir
}

func (g *Gateway) saveUploadToWorkspace(item *media.Item, data []byte) (string, error) {
	root := g.workspaceDir()
	if root == "" {
		return "", errors.New("no workspace directory is configured")
	}
	rel := uploadRelPath(item)
	full := filepath.Join(root, filepath.FromSlash(rel))
	if _, err := os.Stat(full); err == nil {
		return rel, nil
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(full, data, 0o600); err != nil {
		return "", err
	}
	return rel, nil
}

// chatAttachments turns the media ids on a chat message into what a turn
// needs: the images the model can look at, a note naming the files for
// the agent's tools, and the transcript form of the message.
//
// Only ids that were uploaded are accepted: an id of a picture the agent
// showed cannot be replayed as if the user had sent it. A member may name
// only their own, and is told neither a file nor the name it is stored
// under (the same picture may have been sent by someone else first).
func (g *Gateway) chatAttachments(p principal.Principal, ids []string, text string) (attachments []ai.Attachment, textForAI, storeText string, err error) {
	if len(ids) > maxChatAttachments {
		return nil, "", "", fmt.Errorf("at most %d images can be attached to one message", maxChatAttachments)
	}
	if g.media == nil {
		return nil, "", "", errors.New("the media store is not available")
	}
	var notes []string
	for _, id := range ids {
		if p.IsMember() && !g.memberOwnsMedia(p, id) {
			return nil, "", "", errors.New("an attached image is not on the gateway; upload it again")
		}
		item, data, readErr := g.media.Read(id)
		if readErr != nil || !item.Upload {
			return nil, "", "", errors.New("an attached image is not on the gateway; upload it again")
		}
		rel := uploadRelPath(item)
		if p.IsMember() {
			rel = ""
		} else if _, statErr := os.Stat(filepath.Join(g.workspaceDir(), filepath.FromSlash(rel))); statErr != nil {
			rel = ""
		}
		name := item.Name
		if name == "" || p.IsMember() {
			name = "image" + media.Extension(item.MediaType)
		}
		note := fmt.Sprintf("[Attached image: %s, %s", name, item.MediaType)
		if rel != "" {
			note += ", saved at " + rel
		} else if p.IsMember() {
			note += ", id " + item.ID[:12]
		}
		if media.ModelReadable(item.MediaType) {
			attachments = append(attachments, ai.Attachment{Type: "image", MediaType: item.MediaType, Data: data})
		} else if p.IsMember() {
			note += "; this kind of picture cannot be looked at"
		} else {
			// TIFF and SVG are not vision input: the file is what the
			// agent has.
			note += "; not shown to you directly, open the file with your tools"
		}
		notes = append(notes, note+"]")
	}
	block := strings.Join(notes, "\n")
	textForAI = block
	if text != "" {
		textForAI = text + "\n\n" + block
	}
	if text == "" {
		storeText = "[Sent a photo]"
	} else {
		storeText = "[Photo] " + text
	}
	storeText += "\n" + block
	return attachments, textForAI, storeText, nil
}

// savedViewMediaIDs returns the images the saved views' scenes show
// (the owner's surface_views and every member's surface_member_views).
func savedViewMediaIDs(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT body FROM surface_views UNION ALL SELECT body FROM surface_member_views`)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") {
			return nil, nil // a database from before migration 20
		}
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		var v any
		if err := json.Unmarshal([]byte(body), &v); err != nil {
			return nil, fmt.Errorf("saved view: %w", err)
		}
		ids = jsonImageMediaIDs(v, ids)
	}
	return ids, rows.Err()
}

// jsonImageMediaIDs walks decoded JSON and collects the "media" of every
// object whose "type" is "image" (an image node, wherever it is nested).
func jsonImageMediaIDs(v any, ids []string) []string {
	switch t := v.(type) {
	case map[string]any:
		if typ, _ := t["type"].(string); typ == "image" {
			if id, _ := t["media"].(string); id != "" {
				ids = append(ids, id)
			}
		}
		for _, sub := range t {
			ids = jsonImageMediaIDs(sub, ids)
		}
	case []any:
		for _, sub := range t {
			ids = jsonImageMediaIDs(sub, ids)
		}
	}
	return ids
}
