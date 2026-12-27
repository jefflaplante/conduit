package apns

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Token lifetimes (Apple: refresh no more than once every 20 minutes and
// no less than once every 60).
const (
	tokenReuse   = 50 * time.Minute
	tokenMinAge  = 20 * time.Minute
	sendTimeout  = 15 * time.Second
	maxRespBytes = 4096
)

// Request is one notification for one device.
type Request struct {
	Token      string // device token, lowercase hex
	Topic      string // the app's bundle id
	PushType   string // "alert" (when empty), "liveactivity" or "background"
	Priority   int    // 10 immediate, 5 power-considerate
	Expiration time.Time
	// ExpireNow sends apns-expiration 0: one attempt, nothing stored.
	ExpireNow  bool
	CollapseID string
	ID         string // apns-id, a UUID; made when empty
	Payload    []byte
}

// Response is APNs' answer. A 200 means accepted, not delivered.
type Response struct {
	Status    int
	Reason    string
	APNsID    string
	Timestamp time.Time // 410 only: when the token stopped being valid
}

// Client sends to one environment with one key. Apple ties a connection to
// the key of its first request, so each environment has its own client and
// transport.
type Client struct {
	env  Environment
	key  *Key
	base string
	http *http.Client
	now  func() time.Time

	mu          sync.Mutex
	jwt         string
	jwtAt       time.Time
	resignAfter time.Time // no new token before this (429 TooManyProviderTokenUpdates)
}

// Option changes a Client (tests).
type Option func(*Client)

// WithBaseURL points the client at another server and trusts roots
// (tests: an httptest HTTP/2 server).
func WithBaseURL(base string, roots *x509.CertPool) Option {
	return func(c *Client) {
		c.base = base
		c.http.Transport.(*http.Transport).TLSClientConfig.RootCAs = roots
	}
}

// WithClock replaces time.Now (tests).
func WithClock(now func() time.Time) Option { return func(c *Client) { c.now = now } }

// NewClient makes a client for env signed with key.
func NewClient(env Environment, key *Key, opts ...Option) *Client {
	tr := &http.Transport{
		Proxy:               nil,
		ForceAttemptHTTP2:   true,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		MaxConnsPerHost:     1,
		IdleConnTimeout:     time.Hour,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	c := &Client{
		env:  env,
		key:  key,
		base: env.Host(),
		http: &http.Client{Transport: tr, Timeout: sendTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		now:  time.Now,
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Environment is the client's environment.
func (c *Client) Environment() Environment { return c.env }

// KeyID is the key's id.
func (c *Client) KeyID() string { return c.key.ID }

// Close drops idle connections (a revoked key's connections must not be
// reused).
func (c *Client) Close() { c.http.CloseIdleConnections() }

// Send posts one notification. err is a transport failure; an APNs refusal
// is a Response with its status and reason.
func (c *Client) Send(ctx context.Context, r Request) (Response, error) {
	if r.ID == "" {
		r.ID = NewUUID()
	}
	resp, err := c.send(ctx, r)
	if err == nil && resp.Status == http.StatusForbidden && resp.Reason == "ExpiredProviderToken" && c.forceResign() {
		resp, err = c.send(ctx, r)
	}
	return resp, err
}

func (c *Client) send(ctx context.Context, r Request) (Response, error) {
	tok, err := c.token()
	if err != nil {
		return Response{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/3/device/"+r.Token, bytes.NewReader(r.Payload))
	if err != nil {
		return Response{}, err
	}
	h := req.Header
	h.Set("authorization", "bearer "+tok)
	h.Set("apns-topic", r.Topic)
	pt := r.PushType
	if pt == "" {
		pt = "alert"
	}
	h.Set("apns-push-type", pt)
	if r.Priority != 0 {
		h.Set("apns-priority", strconv.Itoa(r.Priority))
	}
	switch {
	case r.ExpireNow:
		h.Set("apns-expiration", "0")
	case !r.Expiration.IsZero():
		h.Set("apns-expiration", strconv.FormatInt(r.Expiration.Unix(), 10))
	}
	if r.CollapseID != "" {
		h.Set("apns-collapse-id", r.CollapseID)
	}
	h.Set("apns-id", r.ID)
	h.Set("content-type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return Response{}, err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, maxRespBytes))
	out := Response{Status: res.StatusCode, APNsID: res.Header.Get("apns-id")}
	if res.StatusCode != http.StatusOK {
		var e struct {
			Reason    string `json:"reason"`
			Timestamp int64  `json:"timestamp"`
		}
		if json.Unmarshal(body, &e) == nil {
			out.Reason = e.Reason
			if e.Timestamp > 0 {
				out.Timestamp = time.UnixMilli(e.Timestamp)
			}
		}
	}
	return out, nil
}

// token returns the cached provider token, signing a new one when it is
// 50 minutes old.
func (c *Client) token() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if c.jwt != "" && (now.Sub(c.jwtAt) < tokenReuse || now.Before(c.resignAfter)) {
		return c.jwt, nil
	}
	return c.signLocked(now)
}

// forceResign signs a new token after ExpiredProviderToken, but only when
// the cached one is older than 20 minutes (otherwise the clock is off and
// a new token would not help).
func (c *Client) forceResign() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if now.Sub(c.jwtAt) < tokenMinAge {
		return false
	}
	_, err := c.signLocked(now)
	return err == nil
}

// HoldToken stops re-signing for 20 minutes (429 TooManyProviderTokenUpdates).
func (c *Client) HoldToken() {
	c.mu.Lock()
	c.resignAfter = c.now().Add(tokenMinAge)
	c.mu.Unlock()
}

func (c *Client) signLocked(now time.Time) (string, error) {
	tok, err := SignToken(c.key, now)
	if err != nil {
		return "", err
	}
	c.jwt, c.jwtAt = tok, now
	return tok, nil
}

// SignToken makes an ES256 provider token: header {alg, kid}, claims
// {iss, iat}, signature the raw r||s JWS needs.
func SignToken(k *Key, now time.Time) (string, error) {
	if k == nil || k.priv == nil {
		return "", errors.New("apns: no key")
	}
	enc := base64.RawURLEncoding
	hdr, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": k.ID})
	cl, _ := json.Marshal(map[string]any{"iss": k.TeamID, "iat": now.Unix()})
	signing := enc.EncodeToString(hdr) + "." + enc.EncodeToString(cl)
	sum := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, k.priv, sum[:])
	if err != nil {
		return "", fmt.Errorf("apns: sign: %w", err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signing + "." + enc.EncodeToString(sig), nil
}

// NewUUID returns a random version 4 UUID in canonical form.
func NewUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
