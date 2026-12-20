package surface

import (
	"encoding/json"
	"fmt"
	"strings"
)

// How rules and overrides are saved (gateway.db, migration 32). Saved
// data is not trusted to have been written by this version: a value that
// cannot be read is an error, and the caller leaves it out (and says so)
// rather than failing the home screen.

// EncodeOverrides is a tile's overrides as saved: "" for none.
func EncodeOverrides(o *TileOverrides) string {
	if o == nil || o.Set.IsZero() {
		return ""
	}
	raw, err := json.Marshal(o)
	if err != nil {
		return ""
	}
	return string(raw)
}

// DecodeOverrides reads saved overrides ("" is none). Values out of range
// are an error, like JSON that cannot be read.
func DecodeOverrides(raw string) (*TileOverrides, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var o TileOverrides
	if err := json.Unmarshal([]byte(raw), &o); err != nil {
		return nil, err
	}
	for _, v := range []PlaceValues{o.Set, o.Was} {
		if v.Page != nil && *v.Page != "" && !ValidPageID(*v.Page) {
			return nil, fmt.Errorf("page %q is not a page id", *v.Page)
		}
		if v.Order != nil && (*v.Order < -MaxHomeOrder || *v.Order > MaxHomeOrder) {
			return nil, fmt.Errorf("order %d is out of range", *v.Order)
		}
		if v.Column != nil && (*v.Column < 0 || *v.Column > MaxHomeSpan) {
			return nil, fmt.Errorf("column %d is out of range", *v.Column)
		}
		if v.Span != nil && (*v.Span < 0 || *v.Span > MaxHomeSpan) {
			return nil, fmt.Errorf("span %d is out of range", *v.Span)
		}
	}
	return cloneOverrides(&o), nil
}

// ruleMatch and ruleSet are a rule's two saved halves.
type ruleMatch struct {
	Match   []RuleMatcher `json:"match,omitempty"`
	Exclude []RuleMatcher `json:"exclude,omitempty"`
	Page    string        `json:"page,omitempty"`
}

type ruleSetColumn struct {
	Set    *RuleSet    `json:"set,omitempty"`
	Layout *PageLayout `json:"layout,omitempty"`
}

// EncodeHomeRule splits r into the saved match and set columns.
func EncodeHomeRule(r HomeRule) (match, set string, err error) {
	m, err := json.Marshal(ruleMatch{Match: r.Match, Exclude: r.Exclude, Page: r.Page})
	if err != nil {
		return "", "", err
	}
	s, err := json.Marshal(ruleSetColumn{Set: r.Set, Layout: r.Layout})
	if err != nil {
		return "", "", err
	}
	return string(m), string(s), nil
}

// DecodeHomeRule joins the saved columns of rule id and checks the rule
// (CheckStoredHomeRule).
func DecodeHomeRule(id, match, set string) (HomeRule, error) {
	var m ruleMatch
	if err := json.Unmarshal([]byte(match), &m); err != nil {
		return HomeRule{}, fmt.Errorf("match: %w", err)
	}
	var s ruleSetColumn
	if err := json.Unmarshal([]byte(set), &s); err != nil {
		return HomeRule{}, fmt.Errorf("set: %w", err)
	}
	return CheckStoredHomeRule(HomeRule{ID: id, Match: m.Match, Exclude: m.Exclude, Page: m.Page, Set: s.Set, Layout: s.Layout})
}
