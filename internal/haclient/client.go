package haclient

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"conduit/internal/entities"
	"conduit/internal/entities/ha"

	"github.com/gorilla/websocket"
)

// ErrAuthInvalid is returned by Run when Home Assistant answered the
// WebSocket login with auth_invalid. Retrying with the same token cannot
// help (and HA bans clients that keep failing), so Run stops.
var ErrAuthInvalid = errors.New("home assistant rejected the access token (auth_invalid)")

// Sink receives what the WebSocket session and the REST fallback learn.
// *ha.Source implements it. RegistryChanged is called from the reader as
// soon as a registry event arrives; every other call comes from one
// goroutine at a time.
type Sink interface {
	RegistryGeneration() uint64
	RegistryChanged(entityIDs ...string) error
	DeviceChanged(deviceID string) error
	PendingSince() time.Time
	SetRegistries(r ha.Registries) error
	SetStates(all []ha.StateEvent) error
	HandleStates(evs []ha.StateEvent) error
	SetConnected(up bool) error
	SetUnitSystem(unit string) error
}

// Dropped counts registry list elements that could not be read in the
// last registry fetch.
type Dropped struct {
	Entries int `json:"entries"`
	Devices int `json:"devices"`
	Areas   int `json:"areas"`
}

// Where states currently come from (Health.Via).
const (
	viaWebSocket = "websocket"
	viaREST      = "rest"
)

// Options configures a Client.
type Options struct {
	// Config supplies URL, Token and CAFile; the rest is the source's.
	Config ha.Config
	// Logger receives status lines (paths, statuses, kinds); nil: discard.
	Logger *slog.Logger
}

// timing holds the intervals and limits; tests shorten them.
type timing struct {
	callTimeout      time.Duration // one service call
	slowCallTimeout  time.Duration // one call to a lock, cover, alarm panel or thermostat
	sceneCallTimeout time.Duration // one scene.turn_on (waits for the scene's devices)
	requestTimeout   time.Duration // one WebSocket command during sync
	handshakeTimeout time.Duration
	pingInterval     time.Duration
	readTimeout      time.Duration // no frame (or pong) for this long: the connection is dead
	backoffMin       time.Duration
	backoffMax       time.Duration
	stableAfter      time.Duration // a session this long resets the backoff
	pollInterval     time.Duration // REST fallback while the socket is down
	registryMinGap   time.Duration // registry refreshes at most this often
	registryDebounce time.Duration // wait this long after a registry event for more
	relationsGap     time.Duration // rounds of automations' relations at most this often
	pendingCheck     time.Duration // how often to look for registry marks no refresh clears
	pendingStale     time.Duration // marks older than this are stale
	pendingWarnEvery time.Duration // at most one stale warning per this
	maxMessage       int64
	maxQueued        int // distinct entities waiting for the sink before a resync
}

var defaultTiming = timing{
	callTimeout:      ha.OrdinaryCallTimeout,
	slowCallTimeout:  ha.SlowCallTimeout,
	sceneCallTimeout: ha.SceneCallTimeout,
	requestTimeout:   60 * time.Second,
	handshakeTimeout: 10 * time.Second,
	pingInterval:     30 * time.Second,
	readTimeout:      75 * time.Second,
	backoffMin:       time.Second,
	backoffMax:       60 * time.Second,
	stableAfter:      time.Minute,
	pollInterval:     30 * time.Second,
	registryMinGap:   5 * time.Second,
	registryDebounce: time.Second,
	relationsGap:     10 * time.Second,
	pendingCheck:     10 * time.Second,
	pendingStale:     ha.StalePending,
	pendingWarnEvery: 5 * time.Minute,
	maxMessage:       32 << 20,
	maxQueued:        5000,
}

// Client is the Home Assistant transport: it implements ha.Caller and
// feeds a Sink from the WebSocket API, with a REST fallback.
type Client struct {
	base  string // validated base URL, no trailing slash
	wsURL string
	token entities.Secret
	http  *http.Client
	dial  *websocket.Dialer
	log   *slog.Logger
	t     timing

	running atomic.Bool

	mu  sync.Mutex
	ses *session // the live, synced session; nil while down

	// deliverMu serializes sink calls between the session and the REST
	// poller; gen counts sessions so a poll started before a session came
	// up is discarded.
	deliverMu sync.Mutex
	gen       uint64
	up        bool

	plainHTTP   bool
	connected   atomic.Bool
	via         atomic.Value // string: viaWebSocket, viaREST or ""
	dropped     atomic.Pointer[Dropped]
	stale       atomic.Bool
	authInvalid atomic.Bool
	// relationsRefused: that HA does not tell automations' relations was
	// logged (relations.go).
	relationsRefused atomic.Bool
	reconnects       atomic.Int64
	lastMsg          atomic.Int64
	lastErr          atomic.Value // string
}

// New validates the URL and CA file and builds the client. It does not
// connect: call Run.
func New(opts Options) (*Client, error) { return newClient(opts, defaultTiming) }

func newClient(opts Options, t timing) (*Client, error) {
	base, err := opts.Config.BaseURL()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(opts.Config.Token) == "" {
		return nil, errors.New("home_assistant: token is empty")
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if opts.Config.CAFile != "" {
		pem, err := os.ReadFile(opts.Config.CAFile)
		if err != nil {
			return nil, fmt.Errorf("home_assistant: ca_file: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("home_assistant: ca_file holds no PEM certificate")
		}
		tlsCfg.RootCAs = pool
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsCfg
	// No proxy: Home Assistant is a LAN service, and through an
	// environment proxy an http:// URL would carry the token and alarm
	// codes to the proxy in clear text.
	tr.Proxy = nil
	tr.MaxIdleConnsPerHost = 4
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	c := &Client{
		base:  base,
		wsURL: "ws" + strings.TrimPrefix(base, "http") + "/api/websocket",
		token: opts.Config.TokenSecret(),
		http: &http.Client{
			Transport: tr,
			// Redirects are never followed: Home Assistant does not
			// redirect its API, and a redirect elsewhere would carry the
			// request (and possibly an alarm code) away.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		dial:      &websocket.Dialer{HandshakeTimeout: t.handshakeTimeout, TLSClientConfig: tlsCfg, Proxy: nil},
		log:       log.With("component", "home_assistant"),
		t:         t,
		plainHTTP: strings.HasPrefix(base, "http://"),
	}
	c.lastErr.Store("")
	c.via.Store("")
	c.dropped.Store(&Dropped{})
	if c.plainHTTP {
		c.log.Warn("home assistant url is http: the token and commands are sent unencrypted on the network", "url", base)
	}
	return c, nil
}

// Health is the transport's state for status pages and logs.
type Health struct {
	Connected bool `json:"connected"` // WebSocket authenticated and synced
	// Via is where states come from: "websocket", "rest" (the fallback
	// poll: states up to 30 s old, no commands) or "" (none yet).
	Via       string  `json:"via"`
	PlainHTTP bool    `json:"plain_http"` // the URL is http://: token and commands unencrypted
	Dropped   Dropped `json:"dropped"`    // unreadable registry elements in the last fetch
	// RegistryPendingStale: entities have waited longer than 30 s for a
	// registry refresh that has not landed (they take no commands).
	RegistryPendingStale bool      `json:"registry_pending_stale"`
	AuthInvalid          bool      `json:"auth_invalid"` // Run stopped: the token was rejected
	LastMessage          time.Time `json:"last_message"` // last frame from HA (zero: none)
	Reconnects           int64     `json:"reconnects"`
	LastError            string    `json:"last_error,omitempty"` // never holds the token or request data
}

// Health returns the current health facts.
func (c *Client) Health() Health {
	h := Health{Connected: c.connected.Load(), Via: c.via.Load().(string), PlainHTTP: c.plainHTTP,
		Dropped: *c.dropped.Load(), RegistryPendingStale: c.stale.Load(), AuthInvalid: c.authInvalid.Load(),
		Reconnects: c.reconnects.Load(), LastError: c.lastErr.Load().(string)}
	if n := c.lastMsg.Load(); n != 0 {
		h.LastMessage = time.Unix(0, n)
	}
	return h
}

// Run keeps a WebSocket session to Home Assistant until ctx is done, feeding
// sink: a full resync (registries and states) on every connect, then
// state_changed events and debounced registry refreshes. While the socket
// is down it reconnects with exponential backoff and jitter (1 s to 60 s)
// and polls GET /api/states every 30 s so entities are not blind. It
// returns nil when ctx is done (after every goroutine it started has
// exited) and ErrAuthInvalid when the token is rejected. Run may be called
// again once it has returned: a person asked for another attempt.
func (c *Client) Run(ctx context.Context, sink Sink) error {
	if !c.running.CompareAndSwap(false, true) {
		return errors.New("home_assistant: Run called twice")
	}
	defer c.running.Store(false)
	c.authInvalid.Store(false)
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.poll(ctx, sink)
	}()
	defer func() {
		cancel()
		wg.Wait()
		c.http.CloseIdleConnections()
	}()

	backoff := c.t.backoffMin
	for {
		start := time.Now()
		err := c.session(ctx, sink)
		c.setDown(sink)
		if ctx.Err() != nil {
			return nil
		}
		if errors.Is(err, ErrAuthInvalid) {
			c.authInvalid.Store(true)
			c.lastErr.Store(err.Error())
			c.log.Error("home assistant rejected the access token; not retrying", "path", "/api/websocket")
			return err
		}
		c.lastErr.Store(err.Error())
		if time.Since(start) >= c.t.stableAfter {
			backoff = c.t.backoffMin
		}
		// Full jitter in [backoff/2, backoff].
		delay := backoff/2 + time.Duration(rand.Int64N(int64(backoff/2)+1))
		c.log.Warn("home assistant connection lost; reconnecting", "error", err.Error(), "retry_in", delay.Round(time.Millisecond).String())
		c.reconnects.Add(1)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(delay):
		}
		backoff = min(backoff*2, c.t.backoffMax)
	}
}

// setUp marks the socket synced: the poller stops delivering and any poll
// in flight is discarded. Called with the first full state dump delivered.
func (c *Client) setUp() {
	c.connected.Store(true)
}

// setLive makes s the session CallService uses. Called before the sink
// hears that the socket is up, so no entity is ever available while
// calls are still refused.
func (c *Client) setLive(s *session) {
	c.mu.Lock()
	c.ses = s
	c.mu.Unlock()
}

// setDown tells the sink the socket is gone and lets the poller run.
func (c *Client) setDown(sink Sink) {
	c.mu.Lock()
	c.ses = nil
	c.mu.Unlock()
	c.connected.Store(false)
	c.stale.Store(false)
	c.deliverMu.Lock()
	if c.via.Load() == viaWebSocket {
		c.via.Store("")
	}
	c.up = false
	c.gen++
	if err := sink.SetConnected(false); err != nil {
		c.log.Warn("home assistant: marking entities unavailable", "error", err.Error())
	}
	c.deliverMu.Unlock()
}

func (c *Client) live() *session {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ses
}

func (c *Client) noteMessage() { c.lastMsg.Store(time.Now().UnixNano()) }
