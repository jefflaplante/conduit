package entities

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"sync"
	"time"
)

// Confirmation tokens. A token is bound to the connection, the entity, the
// (resolved) action and the canonical JSON of the value, and records the
// step it was issued for (NeedsConfirm or NeedsCode): the commander uses a
// code only with a token issued by a needs "code" step. It is single use
// and expires after tokenTTL. A connection holds at most maxConnTokens
// (issuing one more evicts that connection's oldest), and at most
// maxTokens are outstanding overall (evicting the oldest token of the
// connection that holds the most).
const (
	tokenTTL      = 60 * time.Second
	maxTokens     = 256
	maxConnTokens = 8 // per connection, so one client cannot evict another's
	tokenPrefix   = "ct_"
	tokenEntropy  = 16 // bytes
)

type pendingToken struct {
	conn    string
	token   string
	binding string
	kind    string // NeedsConfirm or NeedsCode
	expires time.Time
}

type tokenStore struct {
	mu   sync.Mutex
	list []pendingToken // oldest first
}

// issue returns a fresh token for binding, issued by a step of kind.
func (s *tokenStore) issue(conn, binding, kind string, now time.Time) (string, error) {
	var b [tokenEntropy]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	tok := tokenPrefix + base64.RawURLEncoding.EncodeToString(b[:])
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(now)
	n, oldest := 0, -1
	for i, p := range s.list {
		if p.conn == conn {
			if oldest < 0 {
				oldest = i
			}
			n++
		}
	}
	if n >= maxConnTokens {
		s.list = append(s.list[:oldest], s.list[oldest+1:]...)
	}
	if len(s.list) >= maxTokens {
		s.evictFromLargest()
	}
	s.list = append(s.list, pendingToken{conn: conn, token: tok, binding: binding, kind: kind, expires: now.Add(tokenTTL)})
	return tok, nil
}

// consume removes the token if it is outstanding, whatever the outcome, and
// reports whether it was valid for binding at now and the kind of step
// that issued it. Every outstanding token is compared in constant time, so
// timing says nothing about which ones exist.
func (s *tokenStore) consume(tok, binding string, now time.Time) (kind string, valid bool) {
	if tok == "" {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	found := -1
	for i := range s.list {
		if subtle.ConstantTimeCompare([]byte(s.list[i].token), []byte(tok)) == 1 {
			found = i
		}
	}
	if found < 0 {
		return "", false
	}
	p := s.list[found]
	s.list = append(s.list[:found], s.list[found+1:]...)
	if now.Before(p.expires) && subtle.ConstantTimeCompare([]byte(p.binding), []byte(binding)) == 1 {
		return p.kind, true
	}
	return "", false
}

// evictFromLargest removes the oldest token of the connection holding the
// most tokens (ties: the one whose oldest token is oldest), so many
// flooding connections cannot push out a quiet connection's token. Caller
// holds s.mu; the list is oldest first.
func (s *tokenStore) evictFromLargest() {
	count := map[string]int{}
	for _, p := range s.list {
		count[p.conn]++
	}
	victim, best := -1, 0
	for i, p := range s.list {
		if n := count[p.conn]; n > best {
			victim, best = i, n
		}
	}
	if victim >= 0 {
		s.list = append(s.list[:victim], s.list[victim+1:]...)
	}
}

// countConn counts conn's unexpired tokens.
func (s *tokenStore) countConn(conn string, now time.Time) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, p := range s.list {
		if p.conn == conn && now.Before(p.expires) {
			n++
		}
	}
	return n
}

// forget drops every token of conn.
func (s *tokenStore) forget(conn string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	keep := s.list[:0]
	for _, p := range s.list {
		if p.conn != conn {
			keep = append(keep, p)
		}
	}
	s.list = keep
}

// prune drops expired tokens. Caller holds s.mu.
func (s *tokenStore) prune(now time.Time) {
	keep := s.list[:0]
	for _, p := range s.list {
		if now.Before(p.expires) {
			keep = append(keep, p)
		}
	}
	s.list = keep
}

func (s *tokenStore) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.list)
}
