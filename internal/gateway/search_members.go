package gateway

import (
	"context"
	"sort"

	"conduit/internal/fts"
	"conduit/internal/tools/types"
)

// ownerSearcher is the SearchService the owner's tools (MemorySearch, Find)
// get: the FTS searcher with members' messages left out in SQL, before
// ranking and LIMIT, so the owner still gets up to limit hits (multi-user
// design AUTO-1). Members have no search tool in phase 1. Embedding the
// searcher keeps its other methods, including the document metadata
// extension.
//
// An install that has never had a member runs exactly the old queries:
// no member-session lookup, no extra predicate.
type ownerSearcher struct {
	*fts.Searcher
	// hasMembers reports whether the install has, or had, members.
	hasMembers func() bool
	// memberSessions lists the keys of members' sessions.
	memberSessions func() (map[string]bool, error)
}

// newOwnerSearcher wraps s; a nil s stays a nil interface.
func (g *Gateway) newOwnerSearcher(s *fts.Searcher) types.SearchService {
	if s == nil {
		return nil
	}
	return &ownerSearcher{Searcher: s, hasMembers: g.hasMembers, memberSessions: func() (map[string]bool, error) {
		if g.sessions == nil {
			return nil, nil
		}
		return g.sessions.MemberSessionKeys()
	}}
}

// exclusions returns the member session keys to leave out; ok is false
// when they cannot be listed (the caller then returns no message hits).
func (o *ownerSearcher) exclusions() (keys []string, ok bool) {
	if o.hasMembers == nil || !o.hasMembers() {
		return nil, true
	}
	hide, err := o.memberSessions()
	if err != nil {
		return nil, false
	}
	for k := range hide {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys, true
}

// SearchMessages leaves members' sessions out (fail closed: no hits when
// they cannot be listed).
func (o *ownerSearcher) SearchMessages(ctx context.Context, query string, limit int) ([]fts.MessageResult, error) {
	keys, ok := o.exclusions()
	if !ok {
		return nil, nil
	}
	return o.Searcher.SearchMessagesExcluding(ctx, query, limit, keys)
}

// Search leaves members' sessions out of the message hits.
func (o *ownerSearcher) Search(ctx context.Context, query string, limit int) ([]fts.SearchResult, error) {
	keys, ok := o.exclusions()
	if !ok {
		res, err := o.Searcher.Search(ctx, query, limit)
		out := res[:0:0]
		for _, r := range res {
			if r.Message == nil {
				out = append(out, r)
			}
		}
		return out, err
	}
	return o.Searcher.SearchExcluding(ctx, query, limit, keys)
}
