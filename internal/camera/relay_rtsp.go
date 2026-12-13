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
	"time"

	"github.com/bluenviron/gohlslib/v2"
	"github.com/bluenviron/gohlslib/v2/pkg/codecs"
	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
	"github.com/pion/rtp"
)

// Available reports whether the live relay is compiled in.
const Available = true

// HLS shape. Segments of about a second with a short list keep a player
// two to five seconds behind the camera: it buffers about three segments,
// and each segment starts at a keyframe, so a camera that sends keyframes
// less often than once a second is as far behind as three of its keyframe
// intervals.
const (
	hlsSegmentCount = 7
	hlsSegmentMin   = 1 * time.Second
	hlsSegmentMax   = 32 << 20
	rtspTimeout     = 10 * time.Second
)

// rtspRelay pulls one RTSP(S) stream and serves it as fMP4 HLS. The video
// is passed through as it is (H.264 or H.265); audio is not relayed.
type rtspRelay struct {
	client *gortsplib.Client
	mux    *gohlslib.Muxer
	once   sync.Once
	done   chan struct{}
	err    error
}

func (r *rtspRelay) ServeHTTP(w http.ResponseWriter, req *http.Request) { r.mux.Handle(w, req) }

func (r *rtspRelay) Wait() error {
	<-r.done
	return r.err
}

func (r *rtspRelay) Close() {
	r.once.Do(func() {
		r.client.Close()
		r.mux.Close()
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
	onPacket, medi, err := r.setupVideo(desc, opt)
	if err != nil {
		c.Close()
		return nil, err
	}
	if _, err := c.Setup(desc.BaseURL, medi, 0, 0); err != nil {
		c.Close()
		return nil, err
	}
	if err := r.mux.Start(); err != nil {
		c.Close()
		return nil, err
	}
	onPacket()
	if _, err := c.Play(nil); err != nil {
		c.Close()
		r.mux.Close()
		return nil, err
	}
	go func() {
		r.err = c.Wait()
		close(r.done)
	}()
	return r, nil
}

// setupVideo picks the stream's H.264 or H.265 video, builds the muxer for
// it and returns a function that installs the packet handler.
func (r *rtspRelay) setupVideo(desc *description.Session, opt relayOptions) (func(), *description.Media, error) {
	c := r.client
	fail := func(err error) {
		// A write error means the muxer cannot go on (a segment over its
		// size bound, timestamps running backwards): end the relay, the
		// next viewer starts a fresh one.
		if opt.Logger != nil {
			opt.Logger.Warn("camera: live stream stopped on a mux error", "camera", opt.Camera, "error", err.Error())
		}
		go r.Close()
	}
	newMux := func(codec codecs.Codec) *gohlslib.Track {
		track := &gohlslib.Track{Codec: codec, ClockRate: 90000}
		r.mux = &gohlslib.Muxer{
			Tracks:             []*gohlslib.Track{track},
			Variant:            gohlslib.MuxerVariantFMP4,
			SegmentCount:       hlsSegmentCount,
			SegmentMinDuration: hlsSegmentMin,
			SegmentMaxSize:     hlsSegmentMax,
			OnEncodeError:      func(error) {},
		}
		return track
	}

	var f264 *format.H264
	if medi := desc.FindFormat(&f264); medi != nil {
		dec, err := f264.CreateDecoder()
		if err != nil {
			return nil, nil, err
		}
		sps, pps := f264.SafeParams()
		track := newMux(&codecs.H264{SPS: sps, PPS: pps})
		return func() {
			synced, failed := false, false
			c.OnPacketRTP(medi, f264, func(pkt *rtp.Packet) {
				pts, ok := c.PacketPTS(medi, pkt)
				if !ok || failed {
					return
				}
				au, err := dec.Decode(pkt)
				if err != nil || len(au) == 0 {
					return
				}
				if !synced {
					if !h264.IsRandomAccess(au) {
						return
					}
					synced = true
				}
				if err := r.mux.WriteH264(track, packetTime(c, medi, pkt), pts, au); err != nil {
					failed = true
					fail(err)
				}
			})
		}, medi, nil
	}

	var f265 *format.H265
	if medi := desc.FindFormat(&f265); medi != nil {
		dec, err := f265.CreateDecoder()
		if err != nil {
			return nil, nil, err
		}
		vps, sps, pps := f265.SafeParams()
		track := newMux(&codecs.H265{VPS: vps, SPS: sps, PPS: pps})
		return func() {
			synced, failed := false, false
			c.OnPacketRTP(medi, f265, func(pkt *rtp.Packet) {
				pts, ok := c.PacketPTS(medi, pkt)
				if !ok || failed {
					return
				}
				au, err := dec.Decode(pkt)
				if err != nil || len(au) == 0 {
					return
				}
				if !synced {
					if !h265.IsRandomAccess(au) {
						return
					}
					synced = true
				}
				if err := r.mux.WriteH265(track, packetTime(c, medi, pkt), pts, au); err != nil {
					failed = true
					fail(err)
				}
			})
		}, medi, nil
	}
	return nil, nil, errors.New("the stream has no H.264 or H.265 video")
}

func packetTime(c *gortsplib.Client, medi *description.Media, pkt *rtp.Packet) time.Time {
	if ntp, ok := c.PacketNTP(medi, pkt); ok {
		return ntp
	}
	return time.Now()
}
