//go:build with_unifi

package camera

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"github.com/pion/rtp"
)

// Available reports whether the live relay is compiled in.
const Available = true

const rtspTimeout = 10 * time.Second

// rtspRelay pulls one RTSP(S) stream and serves it as fMP4 HLS. The video
// is passed through as it is (H.264 or H.265), and so is the audio when it
// is AAC or Opus. Nothing is transcoded.
type rtspRelay struct {
	client *gortsplib.Client
	mux    *liveMux
	audio  bool // the stream's audio is relayed
	once   sync.Once
	played atomic.Int64 // when the console was told to send, Unix nanos
	done   chan struct{}
	err    error
}

func (r *rtspRelay) ServeHTTP(w http.ResponseWriter, req *http.Request) { r.mux.ServeHTTP(w, req) }

// HasAudio reports whether the stream carries sound.
func (r *rtspRelay) HasAudio() bool { return r.audio }

func (r *rtspRelay) Wait() error {
	<-r.done
	return r.err
}

func (r *rtspRelay) Close() {
	r.once.Do(func() {
		r.client.Close()
		r.mux.close()
	})
}

// startRelay opens the stream and returns when the relay is ready to be
// asked for its playlist. A stream address with ?enableSrtp (what Protect
// hands out) is tried as given first and then without the parameter.
func startRelay(ctx context.Context, rawURL string, opt relayOptions) (relay, error) {
	candidates := []string{rawURL}
	if u, err := url.Parse(rawURL); err == nil && u.Query().Has("enableSrtp") {
		q := u.Query()
		q.Del("enableSrtp")
		u.RawQuery = q.Encode()
		candidates = append(candidates, u.String())
	}
	var last error
	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		r, err := openRelay(ctx, c, opt)
		if err == nil {
			return r, nil
		}
		last = err
	}
	return nil, fmt.Errorf("%w: %s", ErrUpstream, scrub(last))
}

// scrub keeps a library error from carrying the stream address, whose
// path is the stream's secret.
func scrub(err error) string {
	if err == nil {
		return "no stream"
	}
	s := err.Error()
	for _, scheme := range []string{"rtsps://", "rtsp://"} {
		for {
			i := strings.Index(s, scheme)
			if i < 0 {
				break
			}
			j := strings.IndexAny(s[i:], " \"'")
			if j < 0 {
				s = s[:i] + "[stream]"
				break
			}
			s = s[:i] + "[stream]" + s[i+j:]
		}
	}
	return s
}

func openRelay(ctx context.Context, rawURL string, opt relayOptions) (*rtspRelay, error) {
	u, err := base.ParseURL(rawURL)
	if err != nil {
		return nil, errors.New("bad stream address")
	}
	// TCP only: the stream then needs no ports of its own and passes
	// through whatever lies between the gateway and the NVR.
	tcp := gortsplib.ProtocolTCP
	c := &gortsplib.Client{
		Scheme:       u.Scheme,
		Host:         u.Host,
		TLSConfig:    opt.TLS,
		Protocol:     &tcp,
		ReadTimeout:  rtspTimeout,
		WriteTimeout: rtspTimeout,
		UserAgent:    "conduit",
	}
	if err := c.Start(); err != nil {
		return nil, err
	}
	// The handshake has no context of its own: closing the client is how
	// a cancelled start ends it.
	started := make(chan struct{})
	defer close(started)
	go func() {
		select {
		case <-ctx.Done():
			c.Close()
		case <-started:
		}
	}()

	desc, _, err := c.Describe(u)
	if err != nil {
		c.Close()
		return nil, err
	}
	r := &rtspRelay{client: c, done: make(chan struct{})}
	medias, onPacket, err := r.setupTracks(desc, opt)
	if err != nil {
		c.Close()
		return nil, err
	}
	if err := c.SetupAll(desc.BaseURL, medias); err != nil {
		c.Close()
		return nil, err
	}
	r.played.Store(time.Now().UnixNano())
	onPacket()
	if _, err := c.Play(nil); err != nil {
		c.Close()
		r.mux.close()
		return nil, err
	}
	go func() {
		r.err = c.Wait()
		close(r.done)
	}()
	return r, nil
}

// trackSetup is one media of the stream on its way into the muxer: its
// codec, and a function that installs the packet handler once the muxer
// and its track exist.
type trackSetup struct {
	medi    *description.Media
	codec   codecs.Codec
	clock   int
	install func()
}

// setupTracks picks the stream's video and, unless turned off, its audio,
// builds the muxer for them and returns the medias to set up and a
// function that installs the packet handlers.
func (r *rtspRelay) setupTracks(desc *description.Session, opt relayOptions) ([]*description.Media, func(), error) {
	fail := func(err error) {
		// A write error means the muxer cannot go on (a segment over its
		// size bound, timestamps running backwards): end the relay, the
		// next viewer starts a fresh one.
		if opt.Logger != nil {
			opt.Logger.Warn("camera: live stream stopped on a mux error", "camera", opt.Camera, "error", err.Error())
		}
		go r.Close()
	}
	// Audio waits for the first video keyframe, so a segment never starts
	// with sound alone.
	var synced atomic.Bool

	video, err := r.setupVideo(desc, &synced, fail)
	if err != nil {
		return nil, nil, err
	}
	setups := []trackSetup{video}
	if !opt.NoAudio {
		if audio, ok := r.setupAudio(desc, &synced, fail); ok {
			setups = append(setups, audio)
		}
	}
	medias := []*description.Media{video.medi}
	var sound codecs.Codec
	clock := 0
	if len(setups) > 1 {
		medias = append(medias, setups[1].medi)
		sound, clock = setups[1].codec, setups[1].clock
	}
	r.mux = newLiveMux(video.codec, video.clock, sound, clock)
	r.audio = sound != nil
	r.mux.first = func() {
		if opt.Logger != nil {
			played := time.Unix(0, r.played.Load())
			opt.Logger.Info("camera: live stream has its first picture", "camera", opt.Camera, "quality", opt.Quality,
				"address_ms", opt.Addressed.Sub(opt.Began).Milliseconds(), "handshake_ms", played.Sub(opt.Addressed).Milliseconds(),
				"keyframe_ms", time.Since(played).Milliseconds())
		}
	}
	return medias, func() {
		for _, s := range setups {
			s.install()
		}
	}, nil
}

// setupVideo picks the stream's H.264 or H.265 video.
func (r *rtspRelay) setupVideo(desc *description.Session, synced *atomic.Bool, fail func(error)) (trackSetup, error) {
	c := r.client
	var f264 *format.H264
	if medi := desc.FindFormat(&f264); medi != nil {
		dec, err := f264.CreateDecoder()
		if err != nil {
			return trackSetup{}, err
		}
		// Read once, before any packet flows: nothing else holds the format yet.
		sps, pps := f264.SPS, f264.PPS
		return trackSetup{medi: medi, codec: &codecs.H264{SPS: sps, PPS: pps}, clock: 90000, install: func() {
			failed := false
			c.OnPacketRTP(medi, f264, func(pkt *rtp.Packet) {
				pts, ok := c.PacketPTS(medi, pkt)
				if !ok || failed {
					return
				}
				au, err := dec.Decode(pkt)
				if err != nil || len(au) == 0 {
					return
				}
				if !synced.Load() {
					if !h264.IsRandomAccess(au) {
						return
					}
					synced.Store(true)
				}
				if err := r.mux.writeVideo(packetTime(c, medi, pkt), pts, au); err != nil {
					failed = true
					fail(err)
				}
			})
		}}, nil
	}

	var f265 *format.H265
	if medi := desc.FindFormat(&f265); medi != nil {
		dec, err := f265.CreateDecoder()
		if err != nil {
			return trackSetup{}, err
		}
		vps, sps, pps := f265.VPS, f265.SPS, f265.PPS
		return trackSetup{medi: medi, codec: &codecs.H265{VPS: vps, SPS: sps, PPS: pps}, clock: 90000, install: func() {
			failed := false
			c.OnPacketRTP(medi, f265, func(pkt *rtp.Packet) {
				pts, ok := c.PacketPTS(medi, pkt)
				if !ok || failed {
					return
				}
				au, err := dec.Decode(pkt)
				if err != nil || len(au) == 0 {
					return
				}
				if !synced.Load() {
					if !h265.IsRandomAccess(au) {
						return
					}
					synced.Store(true)
				}
				if err := r.mux.writeVideo(packetTime(c, medi, pkt), pts, au); err != nil {
					failed = true
					fail(err)
				}
			})
		}}, nil
	}
	return trackSetup{}, errors.New("the stream has no H.264 or H.265 video")
}

// setupAudio picks the stream's audio when it is one fMP4 HLS carries as
// it is: AAC first (every player has it), then Opus. Anything else (G.711,
// say) would need transcoding, so such a stream is relayed without sound.
func (r *rtspRelay) setupAudio(desc *description.Session, synced *atomic.Bool, fail func(error)) (trackSetup, bool) {
	c := r.client
	var aac *format.MPEG4Audio
	if medi := desc.FindFormat(&aac); medi != nil && aac.Config != nil && aac.Config.SampleRate > 0 {
		if dec, err := aac.CreateDecoder(); err == nil {
			return trackSetup{medi: medi, codec: &codecs.MPEG4Audio{Config: *aac.Config}, clock: aac.Config.SampleRate, install: func() {
				c.OnPacketRTP(medi, aac, func(pkt *rtp.Packet) {
					pts, ok := c.PacketPTS(medi, pkt)
					if !ok || !synced.Load() {
						return
					}
					aus, err := dec.Decode(pkt)
					if err != nil || len(aus) == 0 {
						return
					}
					ntp := packetTime(c, medi, pkt)
					for i, au := range aus {
						r.mux.writeAudio(ntp, pts+int64(i)*mpeg4audio.SamplesPerAccessUnit, au)
					}
				})
			}}, true
		}
	}

	var opus *format.Opus
	if medi := desc.FindFormat(&opus); medi != nil && opus.ChannelCount >= 1 && opus.ChannelCount <= 2 {
		if dec, err := opus.CreateDecoder(); err == nil {
			return trackSetup{medi: medi, codec: &codecs.Opus{ChannelCount: opus.ChannelCount}, clock: 48000, install: func() {
				c.OnPacketRTP(medi, opus, func(pkt *rtp.Packet) {
					pts, ok := c.PacketPTS(medi, pkt)
					if !ok || !synced.Load() {
						return
					}
					frame, err := dec.Decode(pkt)
					if err != nil || len(frame) == 0 {
						return
					}
					r.mux.writeAudio(packetTime(c, medi, pkt), pts, frame)
				})
			}}, true
		}
	}
	return trackSetup{}, false
}

func packetTime(c *gortsplib.Client, medi *description.Media, pkt *rtp.Packet) time.Time {
	if ntp, ok := c.PacketNTP(medi, pkt); ok {
		return ntp
	}
	return time.Now()
}
