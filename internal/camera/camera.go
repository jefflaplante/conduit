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
	// OfflineSince is when the camera was first seen disconnected, in Unix
	// milliseconds; 0 when it is online or the gateway does not know.
	OfflineSince int64 `json:"offline_since,omitempty"`
	// LastDetection is the last thing it recognized since the gateway
	// follows the console's events.
	LastDetection *Detection `json:"last_detection,omitempty"`
}

// Options configures a Service.
type Options struct {
	URL    string // console address, e.g. https://nvr.example.com
	APIKey string
	// Username and Password are a local user of the console for its recorded
	// video (footage.go); without them there is none.
	Username, Password string
	InsecureTLS        bool   // skip certificate verification (self-signed console)
	CAFile             string // PEM bundle that signs the console's certificate
	Quality            string
	MaxStreams         int
	IdleTimeout        time.Duration
	SnapshotCache      time.Duration
	NoAudio            bool // relay the picture only
	Logger             *slog.Logger
}

// Service is the camera relay. Safe for concurrent use.
type Service struct {
	nvr     *protect
	log     *slog.Logger
	quality string
	snapTTL time.Duration
	streams *streams
	tls     *tls.Config
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup // the list request and the event feed
	keep    *keeper
	events  *events
	again   chan struct{} // the event feed is to connect now
	scaleMu sync.Mutex
	addrs   *addresses
	sharp   *sharpStills
	listMu  sync.Mutex
	list    listing
	footage *Footage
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
	tlsCfg, err := consoleTLS(opt.InsecureTLS, opt.CAFile)
	if err != nil {
		return nil, err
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
		tls:     tlsCfg,
		ctx:     ctx,
		cancel:  cancel,
		keep:    newKeeper(ctx),
		events:  newEvents(), again: make(chan struct{}, 1),
	}
	s.addrs = newAddresses(s)
	s.sharp = newSharpStills(s)
	s.keep.fetch, s.keep.offline, s.keep.ended = s.nvr.snapshot, s.listedOffline, s.noteSnapshot
	s.keep.refused = s.noteRefused
	if opt.Username != "" && opt.Password != "" && Available {
		f, err := newFootage(ctx, opt, s.keep, logger)
		if err != nil {
			logger.Warn("cameras: no recorded video", "error", err)
		} else {
			f.scale = func(data []byte, width int) ([]byte, bool) {
				s.scaleMu.Lock()
				defer s.scaleMu.Unlock()
				return scaleJPEG(data, width)
			}
			s.footage = f
		}
	}
	s.streams = newStreams(ctx, maxStreams, idle, logger, func(ctx context.Context, key streamKey) (relay, error) {
		id, quality := key.camera, key.quality
		began := time.Now()
		for {
			url, known, err := s.addrs.get(ctx, id, quality)
			if err != nil {
				return nil, err
			}
			rl, err := start(ctx, url, relayOptions{TLS: tlsCfg.Clone(), Logger: logger, Camera: id, Quality: quality, NoAudio: opt.NoAudio, Began: began, Addressed: time.Now()})
			if err == nil {
				return rl, nil
			}
			// The address may be an old one.
			s.addrs.forget(id)
			if !known || ctx.Err() != nil {
				return nil, err
			}
		}
	})
	return s, nil
}

// consoleTLS is how the console's certificate is checked.
func consoleTLS(insecure bool, caFile string) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	switch {
	case insecure:
		cfg.InsecureSkipVerify = true //nolint:gosec // the owner's choice for a self-signed console
	case caFile != "":
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("cameras: ca_file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("cameras: ca_file holds no certificate")
		}
		cfg.RootCAs = pool
	}
	return cfg, nil
}

func validQuality(q string) bool {
	for _, v := range Qualities {
		if q == v {
			return true
		}
	}
	return false
}

// Snapshot returns a JPEG of the camera's current picture. One fetched
// less than the snapshot cache time ago is reused; otherwise a newer one is
// asked for, and when none comes in time the last one is returned while it
// is less than a minute old.
func (s *Service) Snapshot(ctx context.Context, id string) ([]byte, error) {
	p, err := s.Picture(ctx, id, PictureOptions{})
	return p.Data, err
}

// PictureOptions shapes a Picture request.
type PictureOptions struct {
	// AnyAge: the caller shows a picture's age and state, so it wants the
	// last good one however old it is.
	AnyAge bool
	// Width asks for the picture scaled down to one of Widths, or of
	// SharpWidths for a sharp one. Anything else is the picture as the
	// camera took it.
	Width int
	// Sharp asks for a new picture in the best quality the camera gives,
	// before every other one: somebody opened the camera and waits. It is
	// the ordinary picture when there is no sharp one.
	Sharp bool
}

// Picture is Snapshot with the picture's age and the camera's state.
func (s *Service) Picture(ctx context.Context, id string, opt PictureOptions) (Picture, error) {
	if !ValidID(id) {
		return Picture{}, ErrNotFound
	}
	if opt.Sharp {
		if p, ok := s.sharp.get(ctx, id, opt.Width); ok {
			return p, nil
		}
	}
	p, err := s.keep.get(ctx, id, s.snapTTL, opt.AnyAge)
	if err != nil {
		return Picture{}, err
	}
	// Somebody looks at this camera and may open it.
	s.addrs.ahead(id)
	p.Data = s.scaled(id, p, opt.Width)
	return p, nil
}

// ServeLive answers one HLS request (playlist, init segment or media
// segment) of the camera's live stream in quality (one of Qualities, or ""
// for the configured one), starting the relay when this is its first
// viewer. Each quality is a relay of its own and counts for the cap. It
// stops by itself once no request has arrived for the idle timeout.
func (s *Service) ServeLive(w http.ResponseWriter, r *http.Request, id, quality string) {
	if !ValidID(id) {
		http.Error(w, "camera not found", http.StatusNotFound)
		return
	}
	if quality == "" {
		quality = s.quality
	}
	if !validQuality(quality) {
		http.Error(w, "no such quality", http.StatusNotFound)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	err := s.streams.serve(w, r, streamKey{id, quality})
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
	var f *fault
	if errors.As(err, &f) && publicCauses[f.cause] != "" {
		return publicCauses[f.cause]
	}
	return ErrUpstream.Error()
}

// publicCauses are the sentences for the causes a person can tell apart.
var publicCauses = map[Cause]string{
	CauseRateLimited: "the camera system is limiting requests",
	CauseTimeout:     "the camera system did not answer in time",
	CauseAuth:        "the camera system refused the gateway's API key",
	CauseServerError: "the camera system answered with an error",
	CauseBadPicture:  "the camera system sent no usable picture",
}

// PublicError is publicError for the HTTP layer.
func PublicError(err error) string { return publicError(err) }

// MaxStreams is the cap on concurrent live relays in effect.
func (s *Service) MaxStreams() int { return s.streams.max }

// Quality is the stream quality relayed when a viewer names none.
func (s *Service) Quality() string { return s.quality }

// ActiveStreams is the number of running live relays.
func (s *Service) ActiveStreams() int { return s.streams.count() }

// Close stops every relay, picture request and the event feed, and refuses
// further work.
func (s *Service) Close() {
	s.listMu.Lock() // a list request that starts after this sees the service closed
	s.cancel()
	s.listMu.Unlock()
	s.keep.close()
	s.wg.Wait()
	if s.footage != nil {
		s.footage.close()
	}
	s.streams.closeAll()
	s.nvr.http.CloseIdleConnections()
}
