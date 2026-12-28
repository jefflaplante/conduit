package camera

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

// clipInfo is what an MP4 file says about itself.
type clipInfo struct {
	Codec         string // "avc1.640033", "hvc1", ...; "" without a video track
	Audio         string // the sound track's sample entry, "" for none
	Width, Height int
	Length        time.Duration // 0: not stated, as in a fragmented file
	Made          time.Time     // the movie's creation time, zero when not set
	IndexFirst    bool          // the index comes before the pictures
}

var errNotMP4 = errors.New("not an MP4 file")

// mp4Epoch is where an MP4 file's clock starts.
var mp4Epoch = time.Date(1904, 1, 1, 0, 0, 0, 0, time.UTC)

// boxes calls fn for every box in b until it returns false. A box that
// claims more than there is ends the walk.
func boxes(b []byte, fn func(kind string, body []byte) bool) {
	for len(b) >= 8 {
		size, head := uint64(binary.BigEndian.Uint32(b)), uint64(8)
		switch size {
		case 0:
			size = uint64(len(b))
		case 1:
			if len(b) < 16 {
				return
			}
			size, head = binary.BigEndian.Uint64(b[8:]), 16
		}
		if size < head || size > uint64(len(b)) {
			return
		}
		if !fn(string(b[4:8]), b[head:size]) {
			return
		}
		b = b[size:]
	}
}

// box is the body of the first box at the end of path, or nil.
func box(b []byte, path ...string) []byte {
	for _, want := range path {
		var found []byte
		boxes(b, func(kind string, body []byte) bool {
			if kind == want {
				found = body
			}
			return kind != want
		})
		if found == nil {
			return nil
		}
		b = found
	}
	return b
}

// readClip reads an MP4 file's index.
func readClip(b []byte) (clipInfo, error) {
	var info clipInfo
	var moov []byte
	data := false
	boxes(b, func(kind string, body []byte) bool {
		switch kind {
		case "mdat", "moof":
			data = true
		case "moov":
			moov, info.IndexFirst = body, !data
			return false
		}
		return true
	})
	if moov == nil {
		return info, errNotMP4
	}
	info.readHeader(box(moov, "mvhd"))
	boxes(moov, func(kind string, trak []byte) bool {
		if kind != "trak" {
			return true
		}
		hdlr, stsd := box(trak, "mdia", "hdlr"), box(trak, "mdia", "minf", "stbl", "stsd")
		if len(hdlr) < 12 || len(stsd) < 8 {
			return true
		}
		boxes(stsd[8:], func(entry string, body []byte) bool {
			switch string(hdlr[8:12]) {
			case "vide":
				if info.Codec == "" {
					info.readVideo(entry, body)
				}
			case "soun":
				info.Audio = plainWord(entry)
			}
			return false
		})
		return true
	})
	return info, nil
}

func (c *clipInfo) readHeader(b []byte) {
	var made, length, scale uint64
	switch {
	case len(b) >= 32 && b[0] == 1:
		made, scale, length = binary.BigEndian.Uint64(b[4:]), uint64(binary.BigEndian.Uint32(b[20:])), binary.BigEndian.Uint64(b[24:])
	case len(b) >= 20 && b[0] == 0:
		made, scale, length = uint64(binary.BigEndian.Uint32(b[4:])), uint64(binary.BigEndian.Uint32(b[12:])), uint64(binary.BigEndian.Uint32(b[16:]))
	}
	if scale > 0 && length/scale < 1<<20 {
		c.Length = time.Duration(float64(length) / float64(scale) * float64(time.Second))
	}
	if made > 0 && made < 1<<33 {
		c.Made = mp4Epoch.Add(time.Duration(made) * time.Second)
	}
}

// visualEntry is the size of a video sample entry before its own boxes.
const visualEntry = 78

func (c *clipInfo) readVideo(entry string, b []byte) {
	c.Codec = plainWord(entry)
	if len(b) < visualEntry {
		return
	}
	c.Width, c.Height = int(binary.BigEndian.Uint16(b[24:])), int(binary.BigEndian.Uint16(b[26:]))
	if avcC := box(b[visualEntry:], "avcC"); len(avcC) >= 4 {
		c.Codec += fmt.Sprintf(".%02x%02x%02x", avcC[1], avcC[2], avcC[3])
	}
}

// plainWord keeps the letters, digits, "-" and "_" of a word somebody else
// chose, at most 40 of them.
func plainWord(s string) string {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s) && len(out) < 40; i++ {
		if c := s[i]; c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' {
			out = append(out, c)
		}
	}
	return string(out)
}
