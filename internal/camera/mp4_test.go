package camera

import (
	"encoding/binary"
	"testing"
	"time"
)

func mp4Box(kind string, parts ...[]byte) []byte {
	b := make([]byte, 8)
	copy(b[4:], kind)
	for _, p := range parts {
		b = append(b, p...)
	}
	binary.BigEndian.PutUint32(b, uint32(len(b)))
	return b
}

func be32(v ...uint32) []byte {
	var b []byte
	for _, x := range v {
		b = binary.BigEndian.AppendUint32(b, x)
	}
	return b
}

func TestReadClip(t *testing.T) {
	track := func(handler string, entry []byte) []byte {
		return mp4Box("trak", mp4Box("mdia",
			mp4Box("hdlr", be32(0, 0), []byte(handler), make([]byte, 12)),
			mp4Box("minf", mp4Box("stbl", mp4Box("stsd", be32(0, 1), entry)))))
	}
	picture := make([]byte, visualEntry)
	binary.BigEndian.PutUint16(picture[24:], 3840)
	binary.BigEndian.PutUint16(picture[26:], 2160)
	made := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	mvhd := mp4Box("mvhd", be32(0, uint32(made.Sub(mp4Epoch)/time.Second), 0, 1000, 10500))
	moov := mp4Box("moov", mvhd, track("soun", mp4Box("mp4a", make([]byte, 28))), track("vide", mp4Box("hvc1", picture)))
	file := append(mp4Box("ftyp", []byte("isom")), append(mp4Box("mdat", make([]byte, 64)), moov...)...)

	got, err := readClip(file)
	want := clipInfo{Codec: "hvc1", Audio: "mp4a", Width: 3840, Height: 2160, Length: 10500 * time.Millisecond, Made: made}
	if err != nil || got != want {
		t.Fatalf("got %+v, %v\nwant %+v", got, err, want)
	}
	if _, err := readClip([]byte("<html>not a clip</html>")); err == nil {
		t.Error("a page was read as a clip")
	}
	// Any cut or damaged file is refused or read in part, never a crash.
	for i := range file {
		_, _ = readClip(file[:i])
		bad := append([]byte(nil), file...)
		bad[i] ^= 0xff
		_, _ = readClip(bad)
	}
}
