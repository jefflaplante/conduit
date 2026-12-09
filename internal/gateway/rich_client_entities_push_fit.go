package gateway

import (
	"encoding/json"

	"conduit/internal/entities"
)

// Sizing entity_state frames (rich_client_entities_push.go): what fits
// under the cap, and what goes out on the next ticks.

// frameOverhead is room left for a frame's own fields.
const frameOverhead = 256

// size is the encoded size of list's entries and whether it fits the cap.
// The entries are ones fit accepted, so each encodes.
func (p *entityPusher) size(list []entities.Entity) (int, bool) {
	total := 0
	for _, e := range list {
		n, ok := entrySize(e)
		if !ok {
			return 0, false
		}
		total += n
	}
	return total, total <= p.maxBytes-frameOverhead
}

// fit splits list into the leading entries that fit in a frame beside
// used bytes of others (in) and the entries left for later ticks (rest).
// With nothing else in the frame, in holds at least one entry, so a
// sequence always makes progress (a single entry is far below the cap).
// An entry whose history does not fit loses the history and is measured
// again: history never costs an entity its place. An entry that cannot be
// encoded at all is left out of both, with one warning per pusher, so it
// can never hold up the entries behind it.
func (p *entityPusher) fit(list []entities.Entity, used int) (in, rest []entities.Entity) {
	budget := p.maxBytes - frameOverhead - used
	for i := range list {
		size, ok := entrySize(list[i])
		if ok && size > budget && list[i].History != nil {
			list[i].History = nil
			size, ok = entrySize(list[i])
		}
		if !ok {
			p.warnUnencodable(list[i].ID)
			continue
		}
		if size > budget && !(len(in) == 0 && used == 0) {
			return in, list[i:]
		}
		budget -= size
		in = append(in, list[i])
	}
	return in, nil
}

// warnUnencodable logs, once per pusher, that an entity could not be
// encoded and is being skipped. The id is cleaned like a name: it may come
// from a scene. Pusher goroutine only.
func (p *entityPusher) warnUnencodable(id string) {
	if p.encodeWarned {
		return
	}
	p.encodeWarned = true
	p.g.logger.Warn("entity_state: an entity could not be encoded and is left out of frames (logged once)",
		"component", "home", "entity", entities.CleanName(id))
}

// entrySize is the encoded size of one entry, with its separator.
func entrySize(e entities.Entity) (int, bool) {
	b, err := json.Marshal(e)
	if err != nil {
		return 0, false
	}
	return len(b) + 1, true
}

// gainsAny reports whether next holds an id that prev does not.
func gainsAny(next, prev map[string]struct{}) bool {
	for id := range next {
		if _, had := prev[id]; !had {
			return true
		}
	}
	return false
}
