//go:build with_unifi

// Package cameratest is a fake UniFi Protect NVR for tests and local
// runs: the integration API's camera list, snapshot and RTSPS stream
// routes over HTTPS, and an RTSPS server that plays an H.264 elementary
// stream in a loop, with a beeping AAC (or silent Opus) audio track beside
// it. Everything it serves is synthetic.
package cameratest

import (
	"crypto/tls"
	_ "embed"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/pion/rtp"
)

//go:embed testdata/sample.h264
var sampleH264 []byte

//go:embed testdata/sample.aac
var sampleAAC []byte

//go:embed testdata/snapshot.jpg
var sampleJPEG []byte

// SampleJPEG is the picture the fake serves as a snapshot by default.
func SampleJPEG() []byte { return append([]byte(nil), sampleJPEG...) }

// Camera is one camera of the fake.
type Camera struct {
	ID     string
	Name   string
	Online bool
}

// Options shapes a fake NVR. The zero value serves two cameras with the
// embedded clip at 10 frames a second.
type Options struct {
	Cameras []Camera
	// H264 is an Annex-B H.264 stream with access unit delimiters, played
	// in a loop. Default: a 3 s synthetic test pattern.
	H264 []byte
	// H264High is what the "high" streams play. Default: H264.
	H264High []byte
	// FPS is the frame rate H264 is played at. Default 10.
	FPS int
	// Snapshot returns the JPEG for a camera. Default: one gray frame.
	Snapshot func(id string) []byte
	// SnapshotAt returns the still of a recording. Default: Snapshot.
	SnapshotAt func(id string, at time.Time) []byte
	// SharpSnapshot is the same for highQuality=true. Nil: refused.
	SharpSnapshot func(id string) []byte
	// APIKey the fake accepts. Default "test-key".
	APIKey string
	// HTTPAddr and RTSPAddr are listen addresses. Default: loopback, any port.
	HTTPAddr string
	RTSPAddr string
	// PlainRTSP serves rtsp:// instead of rtsps://.
	PlainRTSP bool
	// Audio is the audio track beside the video: AudioAAC (the default, a
	// beep every second), AudioOpus (silence), AudioG711 (a codec the
	// relay cannot pass on) or AudioNone (a camera without a microphone).
	Audio string
}

// The audio tracks a fake can serve.
const (
	AudioAAC  = "aac"
	AudioOpus = "opus"
	AudioG711 = "g711"
	AudioNone = "none"
)

// NVR is a running fake.
type NVR struct {
	URL    string // base address of the console (https://127.0.0.1:port)
	APIKey string

	opt     Options
	http    *httptest.Server
	rtsp    *gortsplib.Server
	stream  *gortsplib.ServerStream
	media   *description.Media
	audio   *description.Media      // nil without an audio track
	high    *gortsplib.ServerStream // Options.H264High; nil: stream
	highVid *description.Media
	highAud *description.Media
	stop    chan struct{}
	wg      sync.WaitGroup
	mu      sync.Mutex
	cams    []Camera
	streams map[string]map[string]string // camera → quality → alias
	seq     int

	faults faults

	footage Footage  // the unofficial API (footage.go)
	asked   []string // requests to it
	signIns int      // sessions that have expired
	paged   bool     // events were asked for

	Snapshots      atomic.Int64 // snapshot requests answered
	SharpSnapshots atomic.Int64 // snapshot requests with highQuality
	AddressAsks    atomic.Int64 // requests for stream addresses
	Creates        atomic.Int64 // stream creations (POST rtsps-stream)
	Plays          atomic.Int64 // RTSP PLAY requests
	sessions       map[*gortsplib.ServerSession]struct{}
}

// Start runs a fake NVR until Close.
func Start(opt Options) (*NVR, error) {
	if len(opt.Cameras) == 0 {
		opt.Cameras = []Camera{
			{ID: "cam0000000000000000000001", Name: "Front Door", Online: true},
			{ID: "cam0000000000000000000002", Name: "Driveway", Online: true},
		}
	}
	if opt.H264 == nil {
		opt.H264 = sampleH264
	}
	if opt.FPS <= 0 {
		opt.FPS = 10
	}
	if opt.APIKey == "" {
		opt.APIKey = "test-key"
	}
	if opt.Snapshot == nil {
		opt.Snapshot = func(string) []byte { return sampleJPEG }
	}
	if opt.RTSPAddr == "" {
		opt.RTSPAddr = "127.0.0.1:0"
	}
	aus, err := accessUnits(opt.H264)
	if err != nil {
		return nil, err
	}

	n := &NVR{
		APIKey:   opt.APIKey,
		opt:      opt,
		stop:     make(chan struct{}),
		cams:     append([]Camera(nil), opt.Cameras...),
		streams:  map[string]map[string]string{},
		sessions: map[*gortsplib.ServerSession]struct{}{},
	}

	n.http = httptest.NewUnstartedServer(http.HandlerFunc(n.serveAPI))
	if opt.HTTPAddr != "" {
		l, err := net.Listen("tcp", opt.HTTPAddr)
		if err != nil {
			return nil, err
		}
		_ = n.http.Listener.Close()
		n.http.Listener = l
	}
	n.http.StartTLS()
	n.URL = n.http.URL

	n.rtsp = &gortsplib.Server{Handler: n, RTSPAddress: opt.RTSPAddr}
	if !opt.PlainRTSP {
		n.rtsp.TLSConfig = &tls.Config{Certificates: n.http.TLS.Certificates, MinVersion: tls.VersionTLS12}
	}
	if err := n.rtsp.Start(); err != nil {
		n.http.Close()
		return nil, err
	}
	n.media = &description.Media{
		Type:    description.MediaTypeVideo,
		Formats: []format.Format{&format.H264{PayloadTyp: 96, PacketizationMode: 1}},
	}
	medias := []*description.Media{n.media}
	audioPlay, err := n.audioTrack()
	if err != nil {
		n.rtsp.Close()
		n.http.Close()
		return nil, err
	}
	if n.audio != nil {
		medias = append(medias, n.audio)
	}
	n.stream = &gortsplib.ServerStream{Server: n.rtsp, Desc: &description.Session{Medias: medias}}
	if err := n.stream.Initialize(); err != nil {
		n.rtsp.Close()
		n.http.Close()
		return nil, err
	}
	if opt.H264High != nil {
		if err := n.startHigh(); err != nil {
			n.stream.Close()
			n.rtsp.Close()
			n.http.Close()
			return nil, err
		}
	}
	n.wg.Add(1)
	go n.play(aus, n.stream, n.media)
	if audioPlay != nil {
		n.wg.Add(1)
		go audioPlay()
	}
	return n, nil
}

// RTSPAddr is the address the RTSP server listens on.
func (n *NVR) RTSPAddr() string { return n.rtsp.NetListener().Addr().String() }

// Close stops the fake.
func (n *NVR) Close() {
	close(n.stop)
	n.DropFeeds()
	n.wg.Wait()
	n.stream.Close()
	if n.high != nil {
		n.high.Close()
	}
	n.rtsp.Close()
	n.http.Close()
}

// startHigh plays Options.H264High in a stream of its own, with the same
// audio.
func (n *NVR) startHigh() error {
	aus, err := accessUnits(n.opt.H264High)
	if err != nil {
		return err
	}
	n.highVid = &description.Media{Type: description.MediaTypeVideo,
		Formats: []format.Format{&format.H264{PayloadTyp: 96, PacketizationMode: 1}}}
	medias := []*description.Media{n.highVid}
	if n.audio != nil {
		n.highAud = &description.Media{Type: description.MediaTypeAudio, Formats: n.audio.Formats}
		medias = append(medias, n.highAud)
	}
	s := &gortsplib.ServerStream{Server: n.rtsp, Desc: &description.Session{Medias: medias}}
	if err := s.Initialize(); err != nil {
		return err
	}
	n.high = s
	n.wg.Add(1)
	go n.play(aus, n.high, n.highVid)
	return nil
}

// SetOnline changes a camera's connection state.
func (n *NVR) SetOnline(id string, online bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for i := range n.cams {
		if n.cams[i].ID == id {
			n.cams[i].Online = online
		}
	}
}

// DropViewers closes every RTSP session, as an NVR restart would.
func (n *NVR) DropViewers() {
	n.mu.Lock()
	list := make([]*gortsplib.ServerSession, 0, len(n.sessions))
	for s := range n.sessions {
		list = append(list, s)
	}
	n.mu.Unlock()
	for _, s := range list {
		s.Close()
	}
}

// Viewers is the number of open RTSP sessions.
func (n *NVR) Viewers() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.sessions)
}

func (n *NVR) serveAPI(w http.ResponseWriter, r *http.Request) {
	const prefix = "/proxy/protect/integration/v1"
	if n.serveFootage(w, r) {
		return
	}
	if r.Header.Get("X-API-KEY") != n.APIKey {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return
	}
	if n.overRate() {
		http.Error(w, `{"error":"too many requests"}`, http.StatusTooManyRequests)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, prefix)
	if path == r.URL.Path {
		http.NotFound(w, r)
		return
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	if path == "/subscribe/events" {
		n.serveEvents(w, r)
		return
	}
	if parts[0] != "cameras" {
		http.NotFound(w, r)
		return
	}
	n.mu.Lock()
	cams := append([]Camera(nil), n.cams...)
	n.mu.Unlock()

	if len(parts) == 1 {
		out := make([]map[string]any, 0, len(cams))
		for _, c := range cams {
			state := "DISCONNECTED"
			if c.Online {
				state = "CONNECTED"
			}
			out = append(out, map[string]any{"id": c.ID, "name": c.Name, "state": state, "modelKey": "camera"})
		}
		writeJSON(w, out)
		return
	}
	var cam *Camera
	for i := range cams {
		if cams[i].ID == parts[1] {
			cam = &cams[i]
		}
	}
	if cam == nil || len(parts) != 3 {
		http.NotFound(w, r)
		return
	}
	switch parts[2] {
	case "snapshot":
		if n.misbehave(w, r, cam.ID) {
			return
		}
		if !cam.Online {
			http.Error(w, `{"error":"camera offline"}`, http.StatusServiceUnavailable)
			return
		}
		if r.URL.Query().Get("highQuality") == "true" {
			n.SharpSnapshots.Add(1)
			if n.opt.SharpSnapshot == nil {
				http.Error(w, `{"error":"no such picture"}`, http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(n.opt.SharpSnapshot(cam.ID))
			return
		}
		n.Snapshots.Add(1)
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(n.opt.Snapshot(cam.ID))
	case "rtsps-stream":
		n.AddressAsks.Add(1)
		n.mu.Lock()
		have := n.streams[cam.ID]
		if r.Method == http.MethodPost {
			var req struct {
				Qualities []string `json:"qualities"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if have == nil {
				have = map[string]string{}
				n.streams[cam.ID] = have
			}
			for _, q := range req.Qualities {
				if have[q] == "" {
					n.seq++
					have[q] = fmt.Sprintf("alias%04d", n.seq)
				}
			}
			n.Creates.Add(1)
		}
		out := map[string]any{"high": nil, "medium": nil, "low": nil, "package": nil}
		scheme := "rtsps"
		if n.opt.PlainRTSP {
			scheme = "rtsp"
		}
		for q, alias := range have {
			out[q] = fmt.Sprintf("%s://%s/%s?enableSrtp", scheme, n.RTSPAddr(), alias)
		}
		n.mu.Unlock()
		writeJSON(w, out)
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// known returns the stream an RTSP path the API handed out names, or nil
// when there is none or its camera is offline.
func (n *NVR) known(path string) *gortsplib.ServerStream {
	alias := strings.Trim(path, "/")
	n.mu.Lock()
	defer n.mu.Unlock()
	for id, m := range n.streams {
		for q, a := range m {
			if a != alias {
				continue
			}
			for _, c := range n.cams {
				if c.ID != id {
					continue
				}
				switch {
				case !c.Online:
					return nil
				case q == "high" && n.high != nil:
					return n.high
				}
				return n.stream
			}
		}
	}
	return nil
}

// OnSessionOpen and the handlers below implement gortsplib's server
// handler interfaces.
func (n *NVR) OnSessionOpen(ctx *gortsplib.ServerHandlerOnSessionOpenCtx) {
	n.mu.Lock()
	n.sessions[ctx.Session] = struct{}{}
	n.mu.Unlock()
}

// OnSessionClose forgets a session.
func (n *NVR) OnSessionClose(ctx *gortsplib.ServerHandlerOnSessionCloseCtx) {
	n.mu.Lock()
	delete(n.sessions, ctx.Session)
	n.mu.Unlock()
}

// OnDescribe answers DESCRIBE for a known stream path.
func (n *NVR) OnDescribe(ctx *gortsplib.ServerHandlerOnDescribeCtx) (*base.Response, *gortsplib.ServerStream, error) {
	stream := n.known(ctx.Path)
	if stream == nil {
		return &base.Response{StatusCode: base.StatusNotFound}, nil, nil
	}
	return &base.Response{StatusCode: base.StatusOK}, stream, nil
}

// OnSetup answers SETUP for a known stream path.
func (n *NVR) OnSetup(ctx *gortsplib.ServerHandlerOnSetupCtx) (*base.Response, *gortsplib.ServerStream, error) {
	stream := n.known(ctx.Path)
	if stream == nil {
		return &base.Response{StatusCode: base.StatusNotFound}, nil, nil
	}
	return &base.Response{StatusCode: base.StatusOK}, stream, nil
}

// OnPlay answers PLAY.
func (n *NVR) OnPlay(*gortsplib.ServerHandlerOnPlayCtx) (*base.Response, error) {
	n.Plays.Add(1)
	return &base.Response{StatusCode: base.StatusOK}, nil
}

// play sends the clip's access units in a loop at the configured rate,
// with timestamps that keep rising across loops.
func (n *NVR) play(aus [][][]byte, stream *gortsplib.ServerStream, media *description.Media) {
	defer n.wg.Done()
	enc, err := media.Formats[0].(*format.H264).CreateEncoder()
	if err != nil {
		return
	}
	tick := time.NewTicker(time.Second / time.Duration(n.opt.FPS))
	defer tick.Stop()
	step := uint32(90000 / n.opt.FPS)
	var ts uint32
	for i := 0; ; i++ {
		select {
		case <-n.stop:
			return
		case <-tick.C:
		}
		pkts, err := enc.Encode(aus[i%len(aus)])
		if err != nil {
			continue
		}
		for _, p := range pkts {
			p.Timestamp = ts
			_ = stream.WritePacketRTP(media, p)
		}
		ts += step
	}
}

// opusSilence is one 20 ms Opus frame of silence.
var opusSilence = []byte{0xf8, 0xff, 0xfe}

// audioTrack sets n.audio for the configured track and returns the
// function that plays it until the fake stops (nil without a track).
func (n *NVR) audioTrack() (func(), error) {
	switch n.opt.Audio {
	case "", AudioAAC:
		var pkts mpeg4audio.ADTSPackets
		if err := pkts.Unmarshal(sampleAAC); err != nil || len(pkts) == 0 {
			return nil, fmt.Errorf("cameratest: the embedded AAC clip is not ADTS: %v", err)
		}
		f := &format.MPEG4Audio{
			PayloadTyp:       97,
			Config:           &mpeg4audio.AudioSpecificConfig{Type: pkts[0].Type, SampleRate: pkts[0].SampleRate, ChannelConfig: pkts[0].ChannelConfig},
			SizeLength:       13,
			IndexLength:      3,
			IndexDeltaLength: 3,
		}
		enc, err := f.CreateEncoder()
		if err != nil {
			return nil, err
		}
		n.audio = &description.Media{Type: description.MediaTypeAudio, Formats: []format.Format{f}}
		rate := pkts[0].SampleRate
		return func() {
			n.playAudio(time.Second*1024/time.Duration(rate), 1024, func(i int) []*rtp.Packet {
				out, err := enc.Encode([][]byte{pkts[i%len(pkts)].AU})
				if err != nil {
					return nil
				}
				return out
			})
		}, nil
	case AudioOpus:
		f := &format.Opus{PayloadTyp: 97, ChannelCount: 2}
		enc, err := f.CreateEncoder()
		if err != nil {
			return nil, err
		}
		n.audio = &description.Media{Type: description.MediaTypeAudio, Formats: []format.Format{f}}
		return func() {
			n.playAudio(20*time.Millisecond, 960, func(int) []*rtp.Packet {
				p, err := enc.Encode(opusSilence)
				if err != nil {
					return nil
				}
				return []*rtp.Packet{p}
			})
		}, nil
	case AudioG711:
		f := &format.G711{PayloadTyp: 0, MULaw: true, SampleRate: 8000, ChannelCount: 1}
		enc, err := f.CreateEncoder()
		if err != nil {
			return nil, err
		}
		n.audio = &description.Media{Type: description.MediaTypeAudio, Formats: []format.Format{f}}
		quiet := make([]byte, 160)
		for i := range quiet {
			quiet[i] = 0xff
		}
		return func() {
			n.playAudio(20*time.Millisecond, 160, func(int) []*rtp.Packet {
				out, err := enc.Encode(quiet)
				if err != nil {
					return nil
				}
				return out
			})
		}, nil
	case AudioNone:
		return nil, nil
	}
	return nil, fmt.Errorf("cameratest: unknown audio track %q", n.opt.Audio)
}

// playAudio sends one audio frame every interval, `step` clock ticks
// apart, until the fake stops.
func (n *NVR) playAudio(interval time.Duration, step uint32, frame func(i int) []*rtp.Packet) {
	defer n.wg.Done()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	var ts uint32
	for i := 0; ; i++ {
		select {
		case <-n.stop:
			return
		case <-tick.C:
		}
		for _, p := range frame(i) {
			p.Timestamp = ts
			if n.high != nil {
				same := *p
				_ = n.high.WritePacketRTP(n.highAud, &same)
			}
			_ = n.stream.WritePacketRTP(n.audio, p)
		}
		ts += step
	}
}

// accessUnits splits an Annex-B stream at its access unit delimiters.
// A stream without them is one unit per picture NALU.
func accessUnits(buf []byte) ([][][]byte, error) {
	nalus := splitAnnexB(buf)
	if len(nalus) == 0 {
		return nil, fmt.Errorf("cameratest: H264 is not an Annex-B stream")
	}
	var out [][][]byte
	var cur [][]byte
	flush := func() {
		if len(cur) > 0 {
			out = append(out, cur)
			cur = nil
		}
	}
	for _, nalu := range nalus {
		if len(nalu) == 0 {
			continue
		}
		typ := h264.NALUType(nalu[0] & 0x1f)
		if typ == h264.NALUTypeAccessUnitDelimiter {
			flush()
			continue
		}
		cur = append(cur, nalu)
	}
	flush()
	if len(out) == 0 {
		return nil, fmt.Errorf("cameratest: H264 holds no pictures")
	}
	return out, nil
}

// splitAnnexB cuts a byte stream at its 00 00 01 start codes.
func splitAnnexB(buf []byte) [][]byte {
	var out [][]byte
	start := -1
	for i := 0; i+3 <= len(buf); i++ {
		if buf[i] != 0 || buf[i+1] != 0 || buf[i+2] != 1 {
			continue
		}
		if start >= 0 {
			end := i
			for end > start && buf[end-1] == 0 {
				end--
			}
			out = append(out, buf[start:end])
		}
		start = i + 3
		i += 2
	}
	if start >= 0 && start < len(buf) {
		out = append(out, buf[start:])
	}
	return out
}
