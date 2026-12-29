package core

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	"conduit/internal/principal"
	toolargs "conduit/internal/tools/args"
	"conduit/internal/tools/types"
)

// A household member's MemorySearch (multi-user design 5.3, phase 2): the
// member's notes, the member's Brain and the messages of the member's own
// sessions, all reached through ToolServices.For(p). Nothing here touches
// t.services, the workspace directory, the FTS or vector index, or any
// session store query that is not scoped to the principal in SQL. Every
// argument but the query and the limits is ignored, so no path, session
// key or filter can widen it.

// memberSearchMax bounds results per source.
const memberSearchMax = 20

// memberSearchResult is one hit, labelled with its source.
type memberSearchResult struct {
	Source     string  `json:"source"` // note, memory, conversation
	Name       string  `json:"name,omitempty"`
	Key        string  `json:"key,omitempty"`
	Content    string  `json:"content"`
	SessionKey string  `json:"session_key,omitempty"`
	Role       string  `json:"role,omitempty"`
	Timestamp  string  `json:"timestamp,omitempty"`
	Score      float64 `json:"score,omitempty"`
}

func (t *MemorySearchTool) executeMember(ctx context.Context, p principal.Principal, args map[string]interface{}) (*types.ToolResult, error) {
	query := strings.TrimSpace(toolargs.GetString(args, "query", ""))
	if query == "" {
		return &types.ToolResult{Success: false, Error: "query parameter is required and must be a string"}, nil
	}
	limit := toolargs.GetInt(args, "maxResults", 10)
	if limit <= 0 || limit > memberSearchMax {
		limit = memberSearchMax
	}
	svc := t.services.For(p)
	// Without it, or when it fails, the word search answers alone.
	var near types.MemberMeaningHits
	if svc.MemberMeaning != nil {
		near, _ = svc.MemberMeaning.SearchByMeaning(ctx, query, limit)
	}
	merge := func(words, meaning []memberSearchResult) []memberSearchResult {
		return mergeMemberResults(words, meaning, near.WordWeight, near.MeaningWeight, limit)
	}
	var out []memberSearchResult
	var failed []string

	if svc.Notes != nil {
		hits, err := svc.Notes.Search(ctx, query, limit)
		if err != nil {
			failed = append(failed, "notes")
		}
		var words, meaning []memberSearchResult
		for _, h := range hits {
			words = append(words, memberSearchResult{Source: "note", Name: h.Name, Content: h.Snippet, Score: float64(h.Matches)})
		}
		for _, h := range near.Notes {
			meaning = append(meaning, memberSearchResult{Source: "note", Name: h.Name, Content: h.Text})
		}
		out = append(out, merge(words, meaning)...)
	}
	if svc.Brain != nil {
		entries, err := svc.Brain.Recall(ctx, query, limit)
		if err != nil {
			failed = append(failed, "memory")
		}
		facts := func(entries []*types.BrainEntry) (res []memberSearchResult) {
			for _, e := range entries {
				if e != nil {
					res = append(res, memberSearchResult{Source: "memory", Key: e.Key, Content: e.Value, Score: e.Salience})
				}
			}
			return res
		}
		out = append(out, merge(facts(entries), facts(near.Facts))...)
	}
	if svc.MemberMessages != nil && toolargs.GetBool(args, "searchSessions", true) {
		msgs, err := svc.MemberMessages.SearchOwnMessages(ctx, query, limit)
		if err != nil {
			failed = append(failed, "conversations")
		}
		messages := func(msgs []types.MemberMessage) (res []memberSearchResult) {
			for _, m := range msgs {
				res = append(res, memberSearchResult{Source: "conversation", SessionKey: m.SessionKey, Role: m.Role,
					Content: m.Content, Timestamp: m.Timestamp, Score: m.Score})
			}
			return res
		}
		out = append(out, merge(messages(msgs), messages(near.Messages))...)
	}
	if svc.Notes == nil && svc.Brain == nil && svc.MemberMessages == nil {
		return &types.ToolResult{Success: false, Error: "memory search is not available for this account right now"}, nil
	}
	resp := map[string]interface{}{"query": query, "results": out, "count": len(out)}
	if len(failed) > 0 {
		resp["unavailable"] = failed
	}
	raw, _ := json.Marshal(resp)
	return &types.ToolResult{Success: true, Content: string(raw)}, nil
}

// mergeMemberResults merges the results of the word search and the search
// by meaning over one source by their ranks (as reciprocalRankFusion does
// for the owner). With nothing from the second it returns words unchanged.
func mergeMemberResults(words, meaning []memberSearchResult, wordWeight, meaningWeight float64, limit int) []memberSearchResult {
	if len(meaning) == 0 {
		return words
	}
	type id struct{ name, key, session, role, at, content string }
	at := map[id]int{}
	var out []memberSearchResult
	for i, list := range [][]memberSearchResult{words, meaning} {
		weight := []float64{wordWeight, meaningWeight}[i]
		for rank, r := range list {
			k := id{name: r.Name, key: r.Key, session: r.SessionKey, role: r.Role, at: r.Timestamp}
			if r.SessionKey != "" {
				k.content = r.Content
			}
			n, ok := at[k]
			if !ok {
				n = len(out)
				at[k] = n
				r.Score = 0
				out = append(out, r)
			}
			out[n].Score += weight / float64(rrfK+rank+1)
		}
	}
	best := (wordWeight + meaningWeight) / float64(rrfK+1)
	for i := range out {
		out[i].Score /= best
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	return out[:min(len(out), limit)]
}

// MemberDescription implements types.MemberToolDefinition.
func (t *MemorySearchTool) MemberDescription() string {
	return "Search what you know about the person you are talking with: their notes, their long-term memory (Brain) and their earlier conversations with you. Nothing of anyone else's is searched."
}

// MemberParameters implements types.MemberToolDefinition.
func (t *MemorySearchTool) MemberParameters() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"query":          map[string]interface{}{"type": "string", "description": "Words to search for"},
			"maxResults":     map[string]interface{}{"type": "integer", "description": "Maximum results per source (default 10, at most 20)"},
			"searchSessions": map[string]interface{}{"type": "boolean", "description": "Also search earlier conversations (default true)"},
		},
		"required": []string{"query"},
	}
}
