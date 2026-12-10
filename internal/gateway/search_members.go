package gateway

import (
	"context"

	"conduit/internal/fts"
	"conduit/internal/tools/types"
)

// ownerSearcher is the SearchService the owner's tools (MemorySearch, Find)
// get: the FTS searcher with members' messages left out (multi-user design
// AUTO-1). Members have no search tool in phase 1. Embedding the searcher
// keeps its other methods, including the document metadata extension.
type ownerSearcher struct {
	*fts.Searcher
	memberSessions func() (map[string]bool, error)
}

// newOwnerSearcher wraps s; a nil s stays a nil interface.
func (g *Gateway) newOwnerSearcher(s *fts.Searcher) types.SearchService {
	if s == nil {
		return nil
	}
	return &ownerSearcher{Searcher: s, memberSessions: func() (map[string]bool, error) {
		if g.sessions == nil {
			return nil, nil
		}
		return g.sessions.MemberSessionKeys()
	}}
}

// SearchMessages drops hits from members' sessions. If the member sessions
// cannot be listed, every message hit is dropped (fail closed).
func (o *ownerSearcher) SearchMessages(ctx context.Context, query string, limit int) ([]fts.MessageResult, error) {
	res, err := o.Searcher.SearchMessages(ctx, query, limit)
	if err != nil || len(res) == 0 {
		return res, err
	}
	hide, herr := o.memberSessions()
	if herr != nil {
		return nil, nil
	}
	if len(hide) == 0 {
		return res, nil
	}
	out := res[:0:0]
	for _, r := range res {
		if !hide[r.SessionKey] {
			out = append(out, r)
		}
	}
	return out, nil
}

// Search drops message hits from members' sessions, like SearchMessages.
func (o *ownerSearcher) Search(ctx context.Context, query string, limit int) ([]fts.SearchResult, error) {
	res, err := o.Searcher.Search(ctx, query, limit)
	if err != nil || len(res) == 0 {
		return res, err
	}
	hasMsg := false
	for _, r := range res {
		if r.Message != nil {
			hasMsg = true
			break
		}
	}
	if !hasMsg {
		return res, nil
	}
	hide, herr := o.memberSessions()
	out := res[:0:0]
	for _, r := range res {
		if r.Message != nil && (herr != nil || hide[r.Message.SessionKey]) {
			continue
		}
		out = append(out, r)
	}
	return out, nil
}
