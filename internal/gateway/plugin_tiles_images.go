package gateway

import (
	"context"
	"errors"
	"net/url"
	"sync"
	"time"

	"conduit/internal/principal"
	"conduit/internal/surface"
)

// Images in plugin tiles and sheets (docs/plugins.md, "Images"). A view's
// `image` nodes name pictures by url; the gateway fetches each through
// the same rules as the agent's (mediaImporter.ImportURL), keeps it in
// the media store and writes `media`, `media_type`, `w` and `h` into the
// node, so the client only ever fetches from the gateway. A picture that
// cannot be fetched leaves the tile drawn without it
// (surface.ResolvePluginImages), never as an error tile.
//
// A tile is drawn again whenever its plugin reports a change, which for a
// player is every track, so what each address gave is remembered: the
// same address resolves to the same stored image without a fetch, and the
// scene compared with the stored tile (putPluginTile) is then the same
// when nothing changed. A failure is remembered for a short while too, so
// an address that does not answer is not asked at every redraw.

const (
	// pluginImageCacheMax bounds the addresses remembered.
	pluginImageCacheMax = 256
	// pluginImageCacheTTL is how long an address is taken to still give
	// the same picture.
	pluginImageCacheTTL = 24 * time.Hour
	// pluginImageRetry is how long a failed address is left alone.
	pluginImageRetry = time.Minute
	// pluginImageBudget bounds the fetches of one draw: a draw holds up
	// every other draw and the answer to a tap that waits for one.
	pluginImageBudget = 8 * time.Second
)

// pluginImageEntry is what one address last gave.
type pluginImageEntry struct {
	ref surface.ImageRef
	err string // why it could not be fetched; "" when ref is set
	at  time.Time
}

// pluginImageCache remembers, by address, the stored image of each
// picture a plugin's scene named. In memory only: after a restart every
// address is fetched once more, and the store, which is addressed by
// content, already holds the bytes.
type pluginImageCache struct {
	mu      sync.Mutex
	entries map[string]pluginImageEntry
	now     func() time.Time // tests
}

func (c *pluginImageCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// get returns what url last gave, while that still counts.
func (c *pluginImageCache) get(url string) (pluginImageEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[url]
	if !ok {
		return pluginImageEntry{}, false
	}
	ttl := pluginImageCacheTTL
	if e.err != "" {
		ttl = pluginImageRetry
	}
	if c.clock().Sub(e.at) >= ttl {
		delete(c.entries, url)
		return pluginImageEntry{}, false
	}
	return e, true
}

// put remembers e for url, dropping the oldest entry when full.
func (c *pluginImageCache) put(url string, e pluginImageEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = map[string]pluginImageEntry{}
	}
	e.at = c.clock()
	if _, known := c.entries[url]; !known && len(c.entries) >= pluginImageCacheMax {
		oldest, first := "", true
		for k, v := range c.entries {
			if first || v.at.Before(c.entries[oldest].at) {
				oldest, first = k, false
			}
		}
		delete(c.entries, oldest)
	}
	c.entries[url] = e
}

func (c *pluginImageCache) forget(url string) {
	c.mu.Lock()
	delete(c.entries, url)
	c.mu.Unlock()
}

// pluginImageImporter is the importer a plugin's scene is resolved with:
// the gateway's own, by url only, behind the cache.
type pluginImageImporter struct {
	g  *Gateway
	ts *pluginTileSet
	// parent is the draw's context without the image budget: a fetch cut
	// short because the gateway is stopping is not the address's failure.
	parent context.Context
}

func (m pluginImageImporter) ImportPath(context.Context, string) (*surface.ImageRef, error) {
	return nil, errors.New("a plugin names a picture by url, never by path")
}

func (m pluginImageImporter) Lookup(id string) (*surface.ImageRef, bool) {
	return mediaImporter{g: m.g}.Lookup(id)
}

func (m pluginImageImporter) ImportURL(ctx context.Context, rawURL string) (*surface.ImageRef, error) {
	g := m.g
	cache := &m.ts.images
	inner := mediaImporter{g: g}
	if e, ok := cache.get(rawURL); ok {
		if e.err != "" {
			return nil, errors.New(e.err)
		}
		// Still in the store? A sweep may have taken an image no tile
		// showed for a week.
		if ref, ok := inner.Lookup(e.ref.ID); ok {
			return ref, nil
		}
		cache.forget(rawURL)
	}
	ref, err := inner.ImportURL(ctx, rawURL)
	if err != nil {
		if m.parent == nil || m.parent.Err() == nil {
			cache.put(rawURL, pluginImageEntry{err: err.Error()})
			g.logger.Warn("plugin tile: a picture could not be fetched", "component", "plugins",
				"host", urlHost(rawURL), "error", err)
		}
		return nil, err
	}
	cache.put(rawURL, pluginImageEntry{ref: *ref})
	return ref, nil
}

// urlHost is the host of an address, for a log line: the path and query
// of a picture's address may carry a signature.
func urlHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

// resolvePluginImages prepares the pictures of a plugin's scene and
// returns the scene to store. Pictures left out are logged at debug: the
// tile is still drawn.
func (g *Gateway) resolvePluginImages(ctx context.Context, ts *pluginTileSet, t pluginTile, root surface.Node) surface.Node {
	if p, err := principal.Member(ts.who); err == nil {
		// Fetched under a member's rules and recorded as theirs, so that
		// they may read it; what the owner's tiles fetched is not known here.
		ctx = principal.With(ctx, p)
	}
	ictx, cancel := context.WithTimeout(ctx, pluginImageBudget)
	defer cancel()
	out, errs := surface.ResolvePluginImages(ictx, pluginImageImporter{g: g, ts: ts, parent: ctx}, root)
	for _, err := range errs {
		g.logger.Debug("plugin tile: a picture was left out", "component", "plugins", "tile", ts.key(t.id), "error", err)
	}
	return out
}
