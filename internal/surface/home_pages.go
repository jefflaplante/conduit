package surface

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// Home pages: the home screen is an ordered list of pages, each holding
// some of the home tiles. A page has a stable id and a display name; its
// number is its 1-based position, which is how people and the agent name
// it ("page 2") and changes when pages are reordered.
//
// There is always at least one page. An install that never made one has
// exactly DefaultHomePage, and nothing is saved for it until the list
// changes. A tile with no page recorded (Widget.Page "") is on the first
// page in the list, whichever that is.
//
// This file holds the page model and its rules on plain slices; the hub's
// operations on the live home screen are in home_pages_hub.go.

const (
	// MaxHomePages is the most pages the home screen may have. The client's
	// digit keys select pages 1 to 9; the pages after those are reached
	// through the page strip, the View menu or the arrow keys.
	MaxHomePages = 16
	// MaxPageIDLen and MaxPageNameLen bound a page's id and name.
	MaxPageIDLen   = 32
	MaxPageNameLen = 24
)

// OpHomePages is the home-scope op that carries the page list after it
// changed. It is sent only to clients that understand pages.
const OpHomePages = "home.pages"

// Page is one page of the home screen.
type Page struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Layout is how clients with surface.layout.v1 arrange the page's
	// tiles, after rules (page_layout.go); nil is the grid. Other clients
	// are never sent it.
	Layout *PageLayout `json:"layout,omitempty"`
	// Base is the layout the agent or a plugin entry gave the page, before
	// rules. Saved, never sent.
	Base *PageLayout `json:"-"`
}

// DefaultHomePage is the only page of a home screen nobody has paged.
var DefaultHomePage = Page{ID: "main", Name: "Home"}

// HomeBuiltInTiles are the ids of the tiles a rich client draws on its own
// home screen until a home widget with that id takes the tile over. A
// placement-only entry (see PlacementOnly) can move one of them to another
// page without replacing its content.
var HomeBuiltInTiles = []string{"weather", "calendar", "markets", "news", "system"}

// HomeAddableTiles are tiles a rich client draws on its own but shows only
// once the user adds one on a device (Aegis's Ridgeline). Like a built-in
// tile, a placement-only entry can move one to another page; unlike one,
// it is not on page 1 until someone adds it.
var HomeAddableTiles = []string{"ridgeline"}

// IsHomeBuiltIn reports whether id names one of the client's own tiles:
// built in, or one the user adds.
func IsHomeBuiltIn(id string) bool {
	return contains(HomeBuiltInTiles, id) || contains(HomeAddableTiles, id)
}

var pageIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// ValidPageID reports whether s is usable as a page id.
func ValidPageID(s string) bool { return pageIDPattern.MatchString(s) }

// CleanPageName returns name as it is stored and shown: control and format
// characters dropped, runs of white space folded into one space, trimmed.
// The name reaches the agent's prompt, so nothing invisible survives.
func CleanPageName(name string) string {
	name = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), r == unicode.ReplacementChar:
			return -1
		}
		return r
	}, name)
	return strings.Join(strings.Fields(name), " ")
}

// checkPageName cleans a name given for a page and reports why it cannot
// be used.
func checkPageName(name string) (string, error) {
	clean := CleanPageName(name)
	if clean == "" {
		return "", verr("name", "is required: a short page name such as \"Energy\"")
	}
	if n := len([]rune(clean)); n > MaxPageNameLen {
		return "", verr("name", "is %d characters, limit is %d", n, MaxPageNameLen)
	}
	if _, err := strconv.Atoi(clean); err == nil {
		return "", verr("name", "%q is a number, and a number always means a page position; give the page a name with a letter in it", clean)
	}
	return clean, nil
}

// nameConflict says why a page other than except cannot be called name:
// another page has that name, or has it as its id (a reference tries ids
// before names, so the page could never be named by it). Compared
// case-insensitively.
func nameConflict(pages []Page, name, except string) error {
	for _, p := range pages {
		if p.ID == except {
			continue
		}
		if strings.EqualFold(p.Name, name) {
			return verr("name", "%q is already a page name; %s", name, DescribePages(pages))
		}
		if strings.EqualFold(p.ID, name) {
			return verr("name", "%q is the id of page %q, so the name would always mean that page; %s", name, p.Name, DescribePages(pages))
		}
	}
	return nil
}

// pageIDFromName derives a page id from a name: lowercase ASCII letters and
// digits kept, anything else turned into one '-', made unique among taken
// by a "-2", "-3", ... suffix. An id of digits alone gets a "page-" prefix,
// so a page id never reads as a page number.
func pageIDFromName(name string, taken func(string) bool) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
			continue
		}
		if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	base := strings.Trim(b.String(), "-")
	if base == "" {
		base = "page"
	}
	if _, err := strconv.Atoi(base); err == nil {
		base = "page-" + base
	}
	if len(base) > MaxPageIDLen {
		base = strings.TrimRight(base[:MaxPageIDLen], "-")
	}
	id := base
	for n := 2; taken(id); n++ {
		suffix := "-" + strconv.Itoa(n)
		stem := base
		if len(stem)+len(suffix) > MaxPageIDLen {
			stem = strings.TrimRight(stem[:MaxPageIDLen-len(suffix)], "-")
		}
		id = stem + suffix
	}
	return id
}

// pageIndex returns the position of the page with id, or -1.
func pageIndex(pages []Page, id string) int {
	for i, p := range pages {
		if p.ID == id {
			return i
		}
	}
	return -1
}

// resolvePage finds the page ref names. A reference is tried, in order, as
// a page id (exact), a page number (1-based position), and a page name
// (exact, case-insensitive). So "2" is page number 2 even when another page
// is named "2"; ids never consist of digits alone (pageIDFromName), so an
// id and a number cannot collide for pages made here.
func resolvePage(pages []Page, ref string) (int, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return -1, verr("page", "is required")
	}
	if i := pageIndex(pages, ref); i >= 0 {
		return i, nil
	}
	if n, err := strconv.Atoi(ref); err == nil {
		if n >= 1 && n <= len(pages) {
			return n - 1, nil
		}
		return -1, verr("page", "%d is not a page number; %s", n, DescribePages(pages))
	}
	clean := CleanPageName(ref)
	for i, p := range pages {
		if strings.EqualFold(p.Name, clean) {
			return i, nil
		}
	}
	return -1, verr("page", "%q is not a page id, number or name; %s", ref, DescribePages(pages))
}

// DescribePages lists the pages for an error message or a prompt line:
// "pages are 1 Home (main), 2 Energy (energy)".
func DescribePages(pages []Page) string {
	parts := make([]string, len(pages))
	for i, p := range pages {
		parts[i] = fmt.Sprintf("%d %s (%s)", i+1, p.Name, p.ID)
	}
	return "pages are " + strings.Join(parts, ", ")
}

// HomePagesLine is the Display prompt's line for a paged home screen:
// "1 Home, 2 Energy, 3 House". It is "" for a single page, so a home screen
// nobody paged changes nothing in the prompt.
func HomePagesLine(pages []Page) string {
	if len(pages) < 2 {
		return ""
	}
	parts := make([]string, len(pages))
	for i, p := range pages {
		parts[i] = strconv.Itoa(i+1) + " " + p.Name
	}
	return strings.Join(parts, ", ")
}

// sanitizePages makes a loaded page list usable: entries with a bad id, a
// repeated id or name, or an empty name are dropped, names are cleaned and
// cut to MaxPageNameLen, and the list is cut to MaxHomePages. An empty
// result is the default single page. Saved data is not trusted to have
// been written by this version.
func sanitizePages(in []Page) []Page {
	var out []Page
	for _, p := range in {
		if len(out) >= MaxHomePages || !ValidPageID(p.ID) || pageIndex(out, p.ID) >= 0 {
			continue
		}
		name := CleanPageName(p.Name)
		if r := []rune(name); len(r) > MaxPageNameLen {
			name = strings.TrimSpace(string(r[:MaxPageNameLen]))
		}
		if name == "" || nameTaken(out, name, "") {
			continue
		}
		base, err := CheckPageLayout(p.Base)
		if err != nil {
			base = nil // a layout this version cannot use is the grid
		}
		out = append(out, Page{ID: p.ID, Name: name, Base: base})
	}
	if len(out) == 0 {
		return []Page{DefaultHomePage}
	}
	return out
}

// nameTaken reports whether a page other than except already has name
// (compared case-insensitively). Names are unique so that a page named in
// a reference is never ambiguous.
func nameTaken(pages []Page, name, except string) bool {
	for _, p := range pages {
		if p.ID != except && strings.EqualFold(p.Name, name) {
			return true
		}
	}
	return false
}

// movePage returns pages with the page at from moved to position to
// (0-based; both in range).
func movePage(pages []Page, from, to int) []Page {
	out := append([]Page(nil), pages...)
	p := out[from]
	out = append(out[:from], out[from+1:]...)
	out = append(out[:to], append([]Page{p}, out[to:]...)...)
	return out
}

// PlacementOnly reports whether w is a placement-only home entry: it has no
// scene and only says where one of the client's built-in tiles goes (page,
// order, span). Clients draw their own content for it; the gateway never
// validates, refreshes or shows it to a client that does not know pages.
func (w *Widget) PlacementOnly() bool { return w != nil && w.Root == nil }
