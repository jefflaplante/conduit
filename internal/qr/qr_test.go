package qr

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

// The hashes are of codes a phone's own reader (Core Image) read back as
// the text, one for each version.
func TestEncode(t *testing.T) {
	text := strings.Repeat("aegis://invite?u=https%3A%2F%2Fconduit.example.com&c=Xy7", 20)
	for _, c := range []struct {
		n, size int
		sum     string
	}{
		{17, 21, "f6603826"},
		{50, 29, "46597901"},
		{78, 33, "4a67bc5f"},
		{100, 37, "654ae778"},
		{130, 41, "b726018d"},
		{150, 45, "96f91c71"},
		{190, 49, "d8d9fa97"},
		{225, 53, "cb77ef10"},
		{260, 57, "d73cebac"},
		{300, 61, "bc94f640"},
		{360, 65, "b7f3e670"},
		{420, 69, "60badab3"},
		{455, 73, "4a40af58"},
		{518, 77, "4414c211"},
	} {
		code, err := Encode(text[:c.n])
		if err != nil || len(code) != c.size {
			t.Fatalf("%d characters: size %d, %v", c.n, len(code), err)
		}
		var b strings.Builder
		for _, row := range code {
			for _, on := range row {
				if on {
					b.WriteByte('1')
				} else {
					b.WriteByte('0')
				}
			}
		}
		sum := sha256.Sum256([]byte(b.String()))
		if got := hex.EncodeToString(sum[:4]); got != c.sum {
			t.Errorf("{%d, %d, %q},", c.n, len(code), got)
		}
	}
	if _, err := Encode(text[:521]); !errors.Is(err, ErrTooLong) {
		t.Errorf("521 characters: %v", err)
	}
}

func TestTerminal(t *testing.T) {
	code, err := Encode("hello")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(code.Terminal(), "\n"), "\n")
	if len(lines) != 15 { // 21 modules and 4 of quiet each side, two to a line
		t.Errorf("%d lines", len(lines))
	}
}
