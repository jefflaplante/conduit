package surface

import "sort"

// Order of home tiles within a page. A tile with no stored order (Order 0)
// is sorted by clients at a default position: the built-in tiles at 10,
// 20, 30, 40 and 50 in the order of HomeBuiltInTiles, any other tile at
// MaxHomeOrder. The gateway uses the same numbers wherever it puts a tile
// "at the end" of a page, so a moved tile never lands before a tile the
// client draws after it.

// MaxHomeOrder is the highest order a home tile may have.
const MaxHomeOrder = 1000

// DefaultHomeOrder is where a client sorts a home tile with id that has
// no stored order.
func DefaultHomeOrder(id string) int {
	for i, b := range HomeBuiltInTiles {
		if b == id {
			return (i + 1) * 10
		}
	}
	// After the built-in tiles, as the client sorts them.
	for i, b := range HomeAddableTiles {
		if b == id {
			return (len(HomeBuiltInTiles) + i + 1) * 10
		}
	}
	return MaxHomeOrder
}

// HomeOrder is the order a client sorts w by: its stored order, else the
// default for its id.
func (w *Widget) HomeOrder() int {
	if w.Order != 0 {
		return w.Order
	}
	return DefaultHomeOrder(w.ID)
}

// sortByHomeOrder sorts tiles by HomeOrder, then id, as clients do.
func sortByHomeOrder(tiles []*Widget) {
	sort.SliceStable(tiles, func(i, j int) bool {
		if a, b := tiles[i].HomeOrder(), tiles[j].HomeOrder(); a != b {
			return a < b
		}
		return tiles[i].ID < tiles[j].ID
	})
}

// endSlotsLocked returns n orders that put n tiles, in that order, after
// every tile on pageID (the tiles in except are left out). On the first
// page the client's built-in tiles that have no home widget count too,
// since that is where the client draws them.
//
// When the orders would pass MaxHomeOrder (a tile with no stored order
// sorts at MaxHomeOrder), the page's tiles are renumbered 10, 20, 30, ...
// in their current order (a smaller step if that does not fit) and the new
// slots follow them; renumber holds the tiles whose stored order changes,
// to be stored and sent before the moved ones. No two tiles on the page
// share an order afterwards.
func (h *Hub) endSlotsLocked(pageID string, except map[string]bool, pages []Page, n int) (orders []int, renumber []*Widget) {
	var tiles []*Widget
	saved := map[string]bool{}
	for _, w := range h.home.store.Snapshot(homeKey).Widgets {
		saved[w.ID] = true
		if !except[w.ID] && effectivePage(w, pages) == pageID {
			tiles = append(tiles, w)
		}
	}
	if pageID == pages[0].ID {
		for _, id := range HomeBuiltInTiles {
			if !saved[id] && !except[id] {
				tiles = append(tiles, &Widget{ID: id, Slot: HomeScope})
			}
		}
	}
	sortByHomeOrder(tiles)
	highest := 0
	if len(tiles) > 0 {
		highest = tiles[len(tiles)-1].HomeOrder()
	}
	if highest < 0 {
		highest = 0
	}
	if highest+n <= MaxHomeOrder {
		for i := 1; i <= n; i++ {
			orders = append(orders, highest+i)
		}
		return orders, nil
	}
	step := 10
	if total := len(tiles) + n; step*total > MaxHomeOrder {
		step = MaxHomeOrder / total
	}
	for i, w := range tiles {
		if want := step * (i + 1); w.Order != want {
			c := *w
			c.Order = want
			renumber = append(renumber, &c)
		}
	}
	for i := 1; i <= n; i++ {
		orders = append(orders, step*(len(tiles)+i))
	}
	return orders, renumber
}
