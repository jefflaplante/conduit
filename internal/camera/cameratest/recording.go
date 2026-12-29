//go:build with_unifi

package cameratest

import (
	"bytes"
	"encoding/binary"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/pmp4"
)

// Recording makes exports parts of one recording that runs on the clock: the
// picture at a moment is the same in every export that has it, and says which
// moment it is (FrameTime). Like a real console's, a file starts at the
// keyframe before the time asked for, has its index at the end and says
// nowhere when it begins.
type Recording struct {
	// Missing are the periods without a recording.
	Missing []Period
	// OneSize refuses every channel but 0.
	OneSize bool
	// EndsLate: files begin exactly where asked, to a keyframe of its own,
	// and run on to the keyframe after the end.
	EndsLate bool
}

// Period is [From, To).
type Period struct{ From, To time.Time }

// frameTag starts the user data of the SEI message that numbers a picture.
var frameTag = []byte("conduit-fake-nvr")

// FrameTime is the moment a sample of a recording shows.
func FrameTime(sample []byte) (time.Time, bool) {
	i := bytes.Index(sample, frameTag)
	if i < 0 || i+len(frameTag)+16 > len(sample) {
		return time.Time{}, false
	}
	// Two digits a byte would be too clever: hex, so no start code appears.
	var v int64
	for _, c := range sample[i+len(frameTag) : i+len(frameTag)+16] {
		v = v<<4 | int64(c-'A')
	}
	return time.UnixMicro(v), true
}

func frameSEI(at time.Time) []byte {
	b := append([]byte{6, 5, byte(len(frameTag) + 16)}, frameTag...)
	v := at.UnixMicro()
	for shift := 60; shift >= 0; shift -= 4 {
		b = append(b, 'A'+byte(v>>shift&15))
	}
	return append(b, 0x80)
}

func (r Recording) has(at time.Time) bool {
	for _, p := range r.Missing {
		if !at.Before(p.From) && at.Before(p.To) {
			return false
		}
	}
	return true
}

// export is the recording of [from, to), nil when there is none.
func (n *NVR) export(r Recording, from, to time.Time) ([]byte, error) {
	aus, err := accessUnits(n.opt.H264)
	if err != nil {
		return nil, err
	}
	fps := int64(n.opt.FPS)
	number := func(t time.Time) int64 { return (t.UnixMicro()*fps + 999_999) / 1_000_000 } // the first at t or later
	moment := func(i int64) time.Time { return time.UnixMicro((i*1_000_000 + fps - 1) / fps) }
	au := func(i int64) [][]byte { return aus[i%int64(len(aus))] }
	isKey := func(i int64) bool {
		for _, nalu := range au(i) {
			if h264.NALUType(nalu[0]&0x1f) == h264.NALUTypeIDR {
				return true
			}
		}
		return false
	}
	first, end := number(from), number(to)
	for first < end && !r.has(moment(first)) {
		first++
	}
	if first >= end {
		return nil, nil
	}
	for !isKey(first) && r.has(moment(first-1)) {
		first--
	}
	for !isKey(first) {
		first++ // the recording begins between two keyframes
	}
	if r.EndsLate {
		for first < number(from) {
			first++
		}
		for !isKey(first) {
			first++
		}
		for !isKey(end) {
			end++
		}
	}
	if first >= end {
		return nil, nil
	}
	const scale = 90000
	video := &codecs.H264{}
	pictures := &pmp4.Track{ID: 1, TimeScale: scale, Codec: video}
	for _, nalu := range firstKey(aus) {
		switch h264.NALUType(nalu[0] & 0x1f) {
		case h264.NALUTypeSPS:
			video.SPS = nalu
		case h264.NALUTypePPS:
			video.PPS = nalu
		}
	}
	for i := first; i < end; i++ {
		if !r.has(moment(i)) {
			continue // the file goes on without a word
		}
		units := [][]byte{frameSEI(moment(i))}
		for _, nalu := range au(i) {
			if t := h264.NALUType(nalu[0] & 0x1f); t != h264.NALUTypeSPS && t != h264.NALUTypePPS {
				units = append(units, nalu)
			}
		}
		data, err := h264.AVCC(units).Marshal()
		if err != nil {
			return nil, err
		}
		pictures.Samples = append(pictures.Samples, &pmp4.Sample{
			Duration: uint32(scale / fps), IsNonSyncSample: !isKey(i), PayloadSize: uint32(len(data)),
			GetPayload: func() ([]byte, error) { return data, nil },
		})
	}
	tracks := []*pmp4.Track{pictures}
	if n.opt.Audio == "" || n.opt.Audio == AudioAAC {
		sound, err := soundOf(moment(first), moment(end))
		if err != nil {
			return nil, err
		}
		tracks = append(tracks, sound)
	}
	var buf bytes.Buffer
	if err := (pmp4.Presentation{Tracks: tracks}).Marshal(&buf); err != nil {
		return nil, err
	}
	return indexLast(buf.Bytes()), nil
}

func firstKey(aus [][][]byte) [][]byte {
	for _, au := range aus {
		for _, nalu := range au {
			if h264.NALUType(nalu[0]&0x1f) == h264.NALUTypeSPS {
				return au
			}
		}
	}
	return nil
}

// soundOf is the beep track of [from, to), its frames on the same clock.
func soundOf(from, to time.Time) (*pmp4.Track, error) {
	var pkts mpeg4audio.ADTSPackets
	if err := pkts.Unmarshal(sampleAAC); err != nil {
		return nil, err
	}
	rate := int64(pkts[0].SampleRate)
	units := func(t time.Time) int64 { return t.UnixMicro()/1_000_000*rate + t.UnixMicro()%1_000_000*rate/1_000_000 }
	t := &pmp4.Track{ID: 2, TimeScale: uint32(rate), Codec: &codecs.MPEG4Audio{
		Config: mpeg4audio.AudioSpecificConfig{Type: pkts[0].Type, SampleRate: pkts[0].SampleRate, ChannelConfig: pkts[0].ChannelConfig}}}
	first := (units(from) + 1023) / 1024
	t.TimeOffset = int32(first*1024 - units(from))
	for i := first; i*1024 < units(to); i++ {
		au := pkts[i%int64(len(pkts))].AU
		t.Samples = append(t.Samples, &pmp4.Sample{Duration: 1024, PayloadSize: uint32(len(au)), GetPayload: func() ([]byte, error) { return au, nil }})
	}
	return t, nil
}

// indexLast moves the index behind the pictures.
func indexLast(file []byte) []byte {
	var head, moov, rest []byte
	for at := 0; at+8 <= len(file); {
		size := int(binary.BigEndian.Uint32(file[at:]))
		switch part := file[at : at+size]; string(file[at+4 : at+8]) {
		case "ftyp":
			head = part
		case "moov":
			moov = append([]byte(nil), part...)
		default:
			rest = append(rest, part...)
		}
		at += size
	}
	for at := 0; ; {
		i := bytes.Index(moov[at:], []byte("stco"))
		if i < 0 {
			break
		}
		at += i + 4
		for k := range int(binary.BigEndian.Uint32(moov[at+4:])) {
			p := moov[at+8+4*k:]
			binary.BigEndian.PutUint32(p, binary.BigEndian.Uint32(p)-uint32(len(moov)))
		}
	}
	return append(append(append([]byte(nil), head...), rest...), moov...)
}

// ExpireSession ends the session of the unofficial API: the next request is
// answered 401 until somebody signs in again.
func (n *NVR) ExpireSession() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.signIns++
}
