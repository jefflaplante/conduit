package camera

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/maphash"
	"io"
	"math"
	"time"
)

// movie is an exported MP4 file, read as far as copying its samples needs:
// H.264 or H.265 pictures and AAC sound, not fragmented, its index anywhere.
type movie struct {
	src   io.ReaderAt
	video *movieTrack
	audio *movieTrack // nil without sound this package can pass on
}

type movieTrack struct {
	scale   int64  // units a second
	entry   string // the sample entry: avc1, hvc1, hev1 or mp4a
	params  [][]byte
	aac     []byte // the AudioSpecificConfig
	width   int
	height  int
	samples []movieSample
}

// movieSample is one picture or sound frame. Times are in the track's units,
// from the start of the file as a player shows it.
type movieSample struct {
	off  int64
	size uint32
	at   int64 // when it is decoded
	show int32 // how much later it is shown
	last int64 // how long it lasts
	key  bool
}

var errBadMovie = errors.New("the export is not a movie this gateway can read")

const (
	maxMovieIndex  = 64 << 20
	maxMovieSample = 1 << 20 // samples in a track
	maxSampleBytes = 32 << 20
)

// readMovie reads the index of a file of size bytes.
func readMovie(src io.ReaderAt, size int64) (*movie, error) {
	var moov []byte
	for at := int64(0); at+8 <= size && moov == nil; {
		var head [16]byte
		n, err := src.ReadAt(head[:], at)
		if n < 8 || (err != nil && err != io.EOF) {
			return nil, errBadMovie
		}
		length, skip := int64(binary.BigEndian.Uint32(head[:])), int64(8)
		switch length {
		case 0:
			length = size - at
		case 1:
			length, skip = int64(binary.BigEndian.Uint64(head[8:])), 16
		}
		if length < skip || length > size-at {
			return nil, errBadMovie
		}
		if string(head[4:8]) == "moov" {
			if length > maxMovieIndex {
				return nil, errBadMovie
			}
			moov = make([]byte, length-skip)
			if _, err := io.ReadFull(io.NewSectionReader(src, at+skip, length-skip), moov); err != nil {
				return nil, errBadMovie
			}
		}
		at += length
	}
	m := &movie{src: src}
	header := movieScale(box(moov, "mvhd"))
	boxes(moov, func(kind string, body []byte) bool {
		if kind != "trak" {
			return true
		}
		t := readTrack(body, header, size)
		switch {
		case t == nil:
		case t.entry == "mp4a" && m.audio == nil:
			m.audio = t
		case t.entry != "mp4a" && m.video == nil:
			m.video = t
		}
		return true
	})
	if m.video == nil {
		return nil, errBadMovie
	}
	return m, nil
}

func movieScale(mvhd []byte) int64 {
	switch {
	case len(mvhd) >= 24 && mvhd[0] == 1:
		return int64(binary.BigEndian.Uint32(mvhd[20:]))
	case len(mvhd) >= 16 && mvhd[0] == 0:
		return int64(binary.BigEndian.Uint32(mvhd[12:]))
	}
	return 0
}

// table reads the rows of a box: a version, a count, then rows of words.
func table(b []byte, words int) [][]uint32 {
	if len(b) < 8 {
		return nil
	}
	n := int(min(uint64(binary.BigEndian.Uint32(b[4:])), uint64((len(b)-8)/(4*words))))
	out := make([][]uint32, n)
	for i := range out {
		row := make([]uint32, words)
		for j := range row {
			row[j] = binary.BigEndian.Uint32(b[8+4*(i*words+j):])
		}
		out[i] = row
	}
	return out
}

func readTrack(trak []byte, header, size int64) *movieTrack {
	mdia := box(trak, "mdia")
	t := &movieTrack{scale: movieScale(box(mdia, "mdhd"))} // the same layout
	stbl := box(mdia, "minf", "stbl")
	stsd := box(stbl, "stsd")
	if t.scale <= 0 || len(stsd) < 8 {
		return nil
	}
	boxes(stsd[8:], func(kind string, body []byte) bool {
		t.readEntry(kind, body)
		return false
	})
	if t.entry == "" || !t.readSamples(stbl, size) {
		return nil
	}
	if shift := editShift(box(trak, "edts", "elst"), header, t.scale); shift != 0 {
		for i := range t.samples {
			t.samples[i].at += shift
		}
	}
	return t
}

// editShift is what an edit list adds to every time: an empty edit delays
// the track, and a media time leaves out its start.
func editShift(b []byte, header, scale int64) int64 {
	if len(b) < 8 || header <= 0 {
		return 0
	}
	wide := b[0] == 1
	row := 12
	if wide {
		row = 20
	}
	var shift int64
	for at, n := 8, binary.BigEndian.Uint32(b[4:]); n > 0 && at+row <= len(b); at, n = at+row, n-1 {
		var length, media int64
		if wide {
			length, media = int64(binary.BigEndian.Uint64(b[at:])), int64(binary.BigEndian.Uint64(b[at+8:]))
		} else {
			length, media = int64(binary.BigEndian.Uint32(b[at:])), int64(int32(binary.BigEndian.Uint32(b[at+4:]))) //nolint:gosec // signed in the file
		}
		if media >= 0 {
			return shift - media
		}
		if length < 0 || length > header*3600 {
			return 0
		}
		shift += length * scale / header
	}
	return 0
}

func (t *movieTrack) readEntry(kind string, b []byte) {
	switch kind {
	case "avc1", "avc3":
		if len(b) < visualEntry {
			return
		}
		c := box(b[visualEntry:], "avcC")
		// The samples are copied as they are: lengths of four bytes only.
		if len(c) < 7 || c[4]&3 != 3 {
			return
		}
		sps, rest, ok := takeNALUs(c[6:], int(c[5]&31))
		if !ok || len(rest) < 1 {
			return
		}
		pps, _, ok := takeNALUs(rest[1:], int(rest[0]))
		if !ok || len(sps) == 0 || len(pps) == 0 {
			return
		}
		t.entry, t.params = "avc1", [][]byte{sps[0], pps[0]}
	case "hvc1", "hev1":
		if len(b) < visualEntry {
			return
		}
		c := box(b[visualEntry:], "hvcC")
		if len(c) < 23 || c[21]&3 != 3 {
			return
		}
		sets := map[byte][]byte{}
		rest := c[23:]
		for range c[22] {
			if len(rest) < 3 {
				return
			}
			kind := rest[0] & 63
			units, after, ok := takeNALUs(rest[3:], int(binary.BigEndian.Uint16(rest[1:])))
			if !ok {
				return
			}
			if len(units) > 0 && sets[kind] == nil {
				sets[kind] = units[0]
			}
			rest = after
		}
		if sets[32] == nil || sets[33] == nil || sets[34] == nil {
			return
		}
		t.entry, t.params = "hvc1", [][]byte{sets[32], sets[33], sets[34]}
	case "mp4a":
		if len(b) < 28 {
			return
		}
		skip := 28
		switch binary.BigEndian.Uint16(b[8:]) { // QuickTime's longer entries
		case 1:
			skip += 16
		case 2:
			skip += 36
		}
		if skip > len(b) {
			return
		}
		if t.aac = audioConfig(box(b[skip:], "esds")); t.aac != nil {
			t.entry = "mp4a"
		}
		return
	default:
		return
	}
	t.width, t.height = int(binary.BigEndian.Uint16(b[24:])), int(binary.BigEndian.Uint16(b[26:]))
}

func takeNALUs(b []byte, n int) (out [][]byte, rest []byte, ok bool) {
	for range n {
		if len(b) < 2 {
			return nil, nil, false
		}
		size := int(binary.BigEndian.Uint16(b))
		if size == 0 || size > len(b)-2 {
			return nil, nil, false
		}
		out, b = append(out, b[2:2+size]), b[2+size:]
	}
	return out, b, true
}

// audioConfig finds the AudioSpecificConfig in an elementary stream
// descriptor: tag 3 holds tag 4, which holds tag 5.
func audioConfig(b []byte) []byte {
	if len(b) < 4 {
		return nil
	}
	b = b[4:]
	for _, step := range []struct {
		tag  byte
		skip int
	}{{3, 3}, {4, 13}, {5, 0}} {
		if len(b) < 2 || b[0] != step.tag {
			return nil
		}
		b = b[1:]
		size := 0
		for i := 0; ; i++ {
			if i == 4 || len(b) == 0 {
				return nil
			}
			c := b[0]
			b = b[1:]
			size = size<<7 | int(c&127)
			if c < 128 {
				break
			}
		}
		if size > len(b) || size < step.skip || size == 0 {
			return nil
		}
		if step.tag == 3 && b[2]&0xe0 != 0 {
			return nil // with optional fields nobody writes here
		}
		b = b[step.skip:size]
	}
	return b
}

func (t *movieTrack) readSamples(stbl []byte, size int64) bool {
	stsz := box(stbl, "stsz")
	if len(stsz) < 12 {
		return false
	}
	same, n := binary.BigEndian.Uint32(stsz[4:]), int(binary.BigEndian.Uint32(stsz[8:]))
	if n == 0 || n > maxMovieSample || (same == 0 && len(stsz)-12 < 4*n) {
		return false
	}
	t.samples = make([]movieSample, n)
	for i := range t.samples {
		t.samples[i].size = same
		if same == 0 {
			t.samples[i].size = binary.BigEndian.Uint32(stsz[12+4*i:])
		}
	}
	// Times.
	i, at := 0, int64(0)
	for _, row := range table(box(stbl, "stts"), 2) {
		for range row[0] {
			if i == n {
				break
			}
			t.samples[i].at, t.samples[i].last = at, int64(row[1])
			at += int64(row[1])
			i++
		}
	}
	if i != n || at > t.scale*24*3600 {
		return false
	}
	i = 0
	for _, row := range table(box(stbl, "ctts"), 2) {
		for range row[0] {
			if i == n {
				break
			}
			t.samples[i].show = int32(row[1]) //nolint:gosec // signed in the file
			i++
		}
	}
	// Without a list every sample can be started from.
	if stss := box(stbl, "stss"); stss == nil {
		for i := range t.samples {
			t.samples[i].key = true
		}
	} else {
		for _, row := range table(stss, 1) {
			if k := int(row[0]); k >= 1 && k <= n {
				t.samples[k-1].key = true
			}
		}
	}
	// Places.
	var chunks []int64
	for _, row := range table(box(stbl, "stco"), 1) {
		chunks = append(chunks, int64(row[0]))
	}
	for _, row := range table(box(stbl, "co64"), 2) {
		if row[0] > math.MaxInt32 {
			return false
		}
		chunks = append(chunks, int64(row[0])<<32|int64(row[1]))
	}
	runs := table(box(stbl, "stsc"), 3)
	i = 0
	for r, run := range runs {
		end := len(chunks)
		if r+1 < len(runs) {
			end = min(end, int(runs[r+1][0])-1)
		}
		for c := int(run[0]) - 1; c >= 0 && c < end && i < n; c++ {
			off := chunks[c]
			for range run[1] {
				if i == n {
					break
				}
				s := &t.samples[i]
				s.off = off
				off += int64(s.size)
				if s.size > maxSampleBytes || off > size {
					return false
				}
				i++
			}
		}
	}
	return i == n
}

// length is how long the pictures run.
func (t *movieTrack) length() time.Duration {
	if len(t.samples) == 0 {
		return 0
	}
	last := t.samples[len(t.samples)-1]
	return t.dur(last.at + last.last - t.samples[0].at)
}

func (t *movieTrack) dur(units int64) time.Duration { return unitsToTime(units, t.scale) }

func unitsToTime(units, scale int64) time.Duration {
	return time.Duration(units/scale)*time.Second + time.Duration(units%scale)*time.Second/time.Duration(scale)
}

func timeToUnits(d time.Duration, scale int64) int64 {
	s := int64(d / time.Second)
	return s*scale + int64(d%time.Second)*scale/int64(time.Second)
}

func (m *movie) read(s movieSample) ([]byte, error) {
	b := make([]byte, s.size)
	if _, err := io.ReadFull(io.NewSectionReader(m.src, s.off, int64(s.size)), b); err != nil {
		return nil, errBadMovie
	}
	return b, nil
}

func sameParams(a, b *movieTrack) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.entry != b.entry || a.scale != b.scale || !bytes.Equal(a.aac, b.aac) || len(a.params) != len(b.params) {
		return false
	}
	for i := range a.params {
		if !bytes.Equal(a.params[i], b.params[i]) {
			return false
		}
	}
	return true
}

var sampleSeed = maphash.MakeSeed()

// sampleSum tells two samples apart.
func sampleSum(b []byte) uint64 { return maphash.Bytes(sampleSeed, b) }
