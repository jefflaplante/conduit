//go:build with_unifi

package camera

import (
	"errors"
	"io"
	"math"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/pmp4"
)

const (
	videoTrackID = 1
	audioTrackID = 2
)

func codecOf(t *movieTrack) (codecs.Codec, error) {
	switch t.entry {
	case "avc1":
		return &codecs.H264{SPS: t.params[0], PPS: t.params[1]}, nil
	case "hvc1":
		return &codecs.H265{VPS: t.params[0], SPS: t.params[1], PPS: t.params[2]}, nil
	case "mp4a":
		var c mpeg4audio.AudioSpecificConfig
		if err := c.Unmarshal(t.aac); err != nil {
			return nil, err
		}
		return &codecs.MPEG4Audio{Config: c}, nil
	}
	return nil, errBadMovie
}

// muxInit is the fMP4 header of a stream.
func muxInit(video, audio *movieTrack) ([]byte, error) {
	var init fmp4.Init
	for _, t := range []struct {
		id    int
		track *movieTrack
	}{{videoTrackID, video}, {audioTrackID, audio}} {
		if t.track == nil {
			continue
		}
		c, err := codecOf(t.track)
		if err != nil {
			return nil, err
		}
		init.Tracks = append(init.Tracks, &fmp4.InitTrack{ID: t.id, TimeScale: uint32(t.track.scale), Codec: c}) //nolint:gosec // read from 32 bits
	}
	var buf seekablebuffer.Buffer
	if err := init.Marshal(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// muxPart is one segment.
func muxPart(n int, video, audio []frame) ([]byte, error) {
	part := fmp4.Part{SequenceNumber: uint32(n)} //nolint:gosec // counts segments
	for _, t := range []struct {
		id     int
		frames []frame
	}{{videoTrackID, video}, {audioTrackID, audio}} {
		if len(t.frames) == 0 {
			continue
		}
		pt := &fmp4.PartTrack{ID: t.id, BaseTime: uint64(max(0, t.frames[0].at))}
		for _, f := range t.frames {
			pt.Samples = append(pt.Samples, &fmp4.Sample{Duration: uint32(min(max(0, f.last), math.MaxUint32)), PTSOffset: f.show, IsNonSyncSample: !f.key, Payload: f.data})
		}
		part.Tracks = append(part.Tracks, pt)
	}
	var buf seekablebuffer.Buffer
	if err := part.Marshal(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// muxClip writes the movie again with its index first. The samples are read
// from it as they are written.
func muxClip(w io.Writer, m *movie) error {
	var out pmp4.Presentation
	for i, t := range []*movieTrack{m.video, m.audio} {
		if t == nil {
			continue
		}
		c, err := codecOf(t)
		if err != nil {
			return err
		}
		base := m.video.dur(m.video.samples[0].at)
		off := t.dur(t.samples[0].at) - base
		pt := &pmp4.Track{ID: i + 1, TimeScale: uint32(t.scale), Codec: c, TimeOffset: int32(timeToUnits(off, t.scale))} //nolint:gosec // a moment
		for _, s := range t.samples {
			pt.Samples = append(pt.Samples, &pmp4.Sample{Duration: uint32(s.last), PTSOffset: s.show, IsNonSyncSample: !s.key, PayloadSize: s.size, //nolint:gosec // read from 32 bits
				GetPayload: func() ([]byte, error) { return m.read(s) }})
		}
		out.Tracks = append(out.Tracks, pt)
	}
	if len(out.Tracks) == 0 {
		return errors.New("nothing to write")
	}
	return out.Marshal(w)
}

func timeToUnits(d time.Duration, scale int64) int64 {
	s := int64(d / time.Second)
	return s*scale + int64(d%time.Second)*scale/int64(time.Second)
}
