// Package camera relays UniFi Protect cameras to rich clients: a camera
// list, fresh snapshots and an on-demand live stream. The gateway is the
// only party that talks to the NVR; a client talks to the gateway's own
// routes (gateway/cameras.go) with its device token.
//
// The Protect side is the official integration API
// (<console>/proxy/protect/integration/v1, header X-API-KEY): the camera
// list, a JPEG snapshot and the camera's RTSPS stream address. The live
// relay pulls that RTSPS stream and remuxes it, without transcoding, to
// fMP4 HLS in this process. It is compiled only with the with_unifi build
// tag (relay_rtsp.go); without the tag Available is false and New refuses.
package camera

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Defaults and bounds of the service.
const (
	DefaultQuality       = "medium"
	DefaultMaxStreams    = 3
	MaxStreamsLimit      = 8
	DefaultIdleTimeout   = 30 * time.Second
	DefaultSnapshotCache = 2 * time.Second

	// listCache is how long a camera list from the NVR is reused.
	listCache = 10 * time.Second
	// nvrTimeout bounds one request to the NVR.
	nvrTimeout = 10 * time.Second
	// startTimeout bounds the start of one live relay: the stream address
	// lookup, the RTSP handshake and the first frames.
	startTimeout = 20 * time.Second
	// failureHold is how long a failed start is remembered, so a player
	// retrying its playlist does not hammer an NVR that is down.
	failureHold = 3 * time.Second
	// snapshotLimit bounds one snapshot body.
	snapshotLimit = 8 << 20
)

// Qualities are the stream qualities the integration API names.
var Qualities = []string{"high", "medium", "low"}

// Errors a caller can tell apart.
var (
	// ErrNotBuilt: this binary was built without the with_unifi tag.
	ErrNotBuilt = errors.New("camera support is not built into this binary (build tag with_unifi)")
	// ErrNotFound: the NVR knows no camera with this id.
	ErrNotFound = errors.New("camera not found")
	// ErrOffline: the camera is known but not connected to the NVR.
	ErrOffline = errors.New("camera is offline")
	// ErrBusy: the cap on concurrent live streams is reached.
	ErrBusy = errors.New("too many live streams")
	// ErrUpstream: the NVR did not answer or refused.
	ErrUpstream = errors.New("the camera system did not answer")
	// ErrClosed: the service was stopped.
	ErrClosed = errors.New("camera service is stopped")
)

var idPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ValidID reports whether id has the shape of a camera id. It is what goes
// into a request path to the NVR, so nothing else is ever sent there.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// Camera is one camera as clients and the agent see it.
type Camera struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	State  string `json:"state"`
	Online bool   `json:"online"`
	Model  string `json:"model,omitempty"`
}

// Options configures a Service.
type Options struct {
	URL           string // console address, e.g. https://nvr.example.com
	APIKey        string
	InsecureTLS   bool   // skip certificate verification (self-signed console)
	CAFile        string // PEM bundle that signs the console's certificate
	Quality       string
	MaxStreams    int
	IdleTimeout   time.Duration
	SnapshotCache time.Duration
	NoAudio       bool // relay the picture only
	Logger        *slog.Logger
}

// Service is the camera relay. Safe for concurrent use.
type Service struct {
	nvr     *protect
	log     *slog.Logger
	quality string
	snapTTL time.Duration
	streams *streams
	ctx     context.Context
	cancel  context.CancelFunc
	listMu  sync.Mutex
	list    []Camera
	listAt  time.Time
	snapMu  sync.Mutex
	snaps   map[string]*snapEntry
}

type snapEntry struct {
	mu   sync.Mutex
	data []byte
	at   time.Time
}

// New builds a Service. Nothing is contacted until the first call.
func New(opt Options) (*Service, error) {
	if !Available {
		return nil, ErrNotBuilt
	}
	return newService(opt, startRelay)
}

func newService(opt Options, start relayStarter) (*Service, error) {
	base := strings.TrimRight(strings.TrimSpace(opt.URL), "/")
	if !strings.HasPrefix(base, "https://") && !strings.HasPrefix(base, "http://") {
		return nil, fmt.Errorf("cameras: url must start with https:// or http://")
	}
	if strings.TrimSpace(opt.APIKey) == "" {
		return nil, fmt.Errorf("cameras: api_key is empty")
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if opt.InsecureTLS {
		tlsCfg.InsecureSkipVerify = true //nolint:gosec // the owner's choice for a self-signed console
	} else if opt.CAFile != "" {
		pem, err := os.ReadFile(opt.CAFile)
		if err != nil {
			return nil, fmt.Errorf("cameras: ca_file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("cameras: ca_file holds no certificate")
		}
		tlsCfg.RootCAs = pool
	}
	quality := opt.Quality
	if quality == "" {
		quality = DefaultQuality
	}
	if !validQuality(quality) {
		return nil, fmt.Errorf("cameras: quality must be one of %s", strings.Join(Qualities, ", "))
	}
	maxStreams := opt.MaxStreams
	if maxStreams <= 0 {
		maxStreams = DefaultMaxStreams
	}
	if maxStreams > MaxStreamsLimit {
		maxStreams = MaxStreamsLimit
	}
	idle := opt.IdleTimeout
	if idle <= 0 {
		idle = DefaultIdleTimeout
	}
	snapTTL := opt.SnapshotCache
	if snapTTL <= 0 {
		snapTTL = DefaultSnapshotCache
	}
	logger := opt.Logger
	if logger == nil {
		logger = slog.Default()
	}
	client := &http.Client{
		Timeout:   nvrTimeout,
		Transport: &http.Transport{TLSClientConfig: tlsCfg.Clone(), MaxIdleConnsPerHost: 4, IdleConnTimeout: 60 * time.Second},
		// The console is one fixed host: a redirect elsewhere would carry
		// the API key along.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		nvr:     &protect{base: base + "/proxy/protect/integration/v1", key: opt.APIKey, http: client},
		log:     logger,
		quality: quality,
		snapTTL: snapTTL,
		ctx:     ctx,
		cancel:  cancel,
		snaps:   map[string]*snapEntry{},
	}
	s.streams = newStreams(ctx, maxStreams, idle, logger, func(ctx context.Context, id string) (relay, error) {
		url, created, err := s.nvr.streamURL(ctx, id, quality)
		if err != nil {
			return nil, err
		}
		if created {
			logger.Info("camera: created an RTSPS stream on the NVR", "camera", id, "quality", quality)
		}
		return start(ctx, url, relayOptions{TLS: tlsCfg.Clone(), Logger: logger, Camera: id, NoAudio: opt.NoAudio})
	})
	return s, nil
}

func validQuality(q string) bool {
	for _, v := range Qualities {
		if q == v {
			return true
		}
	}
	return false
}

// Cameras lists the NVR's cameras, by name. A list younger than ten
// seconds is reused.
func (s *Service) Cameras(ctx context.Context) ([]Camera, error) {
	s.listMu.Lock()
	defer s.listMu.Unlock()
	if s.list != nil && time.Since(s.listAt) < listCache {
		return append([]Camera(nil), s.list...), nil
	}
	list, err := s.nvr.cameras(ctx)
	if err != nil {
		return nil, err
	}
	s.list, s.listAt = list, time.Now()
	return append([]Camera(nil), list...), nil
}

// Find resolves a camera by id or, ignoring case, by name.
func (s *Service) Find(ctx context.Context, ref string) (Camera, error) {
	ref = strings.TrimSpace(ref)
	list, err := s.Cameras(ctx)
	if err != nil {
		return Camera{}, err
	}
	for _, c := range list {
		if c.ID == ref {
			return c, nil
		}
	}
	for _, c := range list {
		if strings.EqualFold(c.Name, ref) {
			return c, nil
		}
	}
	return Camera{}, ErrNotFound
}

// Snapshot returns a JPEG of the camera's current picture. One fetched
// less than the snapshot cache time ago is reused, and concurrent callers
// for one camera share a single request to the NVR.
func (s *Service) Snapshot(ctx context.Context, id string) ([]byte, error) {
	if !ValidID(id) {
		return nil, ErrNotFound
	}
	s.snapMu.Lock()
	e := s.snaps[id]
	if e == nil {
		if len(s.snaps) >= 256 {
			// Ids come from authenticated owners only; this is a backstop.
			s.snaps = map[string]*snapEntry{}
		}
		e = &snapEntry{}
		s.snaps[id] = e
	}
	s.snapMu.Unlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.data != nil && time.Since(e.at) < s.snapTTL {
		return e.data, nil
	}
	data, err := s.nvr.snapshot(ctx, id)
	s.noteSnapshot(id, err)
	if err != nil {
		return nil, err
	}
	e.data, e.at = data, time.Now()
	return data, nil
}

// ServeLive answers one HLS request (playlist, init segment or media
// segment) of the camera's live stream, starting the relay when this is
// its first viewer. The relay stops by itself once no request has arrived
// for the idle timeout.
func (s *Service) ServeLive(w http.ResponseWriter, r *http.Request, id string) {
	if !ValidID(id) {
		http.Error(w, "camera not found", http.StatusNotFound)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	err := s.streams.serve(w, r, id)
	if err == nil {
		return
	}
	status := http.StatusBadGateway
	switch {
	case errors.Is(err, ErrBusy):
		status = http.StatusServiceUnavailable
		w.Header().Set("Retry-After", "5")
	case errors.Is(err, ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, ErrOffline):
		status = http.StatusConflict
	case errors.Is(err, ErrClosed), errors.Is(err, context.Canceled):
		status = http.StatusServiceUnavailable
	}
	http.Error(w, publicError(err), status)
}

// publicError is the text a client is shown: one of the package's own
// sentences, never an address or a library's words.
func publicError(err error) string {
	for _, known := range []error{ErrBusy, ErrNotFound, ErrOffline, ErrClosed, ErrNotBuilt} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return ErrUpstream.Error()
}

// PublicError is publicError for the HTTP layer.
func PublicError(err error) string { return publicError(err) }

// MaxStreams is the cap on concurrent live relays in effect.
func (s *Service) MaxStreams() int { return s.streams.max }

// Quality is the stream quality relayed.
func (s *Service) Quality() string { return s.quality }

// ActiveStreams is the number of running live relays.
func (s *Service) ActiveStreams() int { return s.streams.count() }

// Close stops every relay and refuses further work.
func (s *Service) Close() {
	s.cancel()
	s.streams.closeAll()
	s.nvr.http.CloseIdleConnections()
}
