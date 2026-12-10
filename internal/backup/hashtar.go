package backup

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"hash"
)

// hashingTar wraps the archive's tar writer and records the SHA-256 of
// every regular entry's content (manifest EntrySHA256), so a later check
// can tell a damaged member from a good one without trusting the stream.
type hashingTar struct {
	tw   *tar.Writer
	name string
	h    hash.Hash
	sums map[string]string
}

func newHashingTar(tw *tar.Writer) *hashingTar {
	return &hashingTar{tw: tw, sums: map[string]string{}}
}

func (t *hashingTar) finish() {
	if t.h != nil {
		t.sums[t.name] = hex.EncodeToString(t.h.Sum(nil))
		t.h = nil
	}
}

func (t *hashingTar) WriteHeader(hdr *tar.Header) error {
	t.finish()
	if err := t.tw.WriteHeader(hdr); err != nil {
		return err
	}
	if hdr.Typeflag == tar.TypeReg || hdr.Typeflag == 0 {
		t.name, t.h = hdr.Name, sha256.New()
	}
	return nil
}

func (t *hashingTar) Write(p []byte) (int, error) {
	n, err := t.tw.Write(p)
	if t.h != nil {
		t.h.Write(p[:n])
	}
	return n, err
}

// Sums returns the digests of the entries written so far.
func (t *hashingTar) Sums() map[string]string {
	t.finish()
	out := make(map[string]string, len(t.sums))
	for k, v := range t.sums {
		out[k] = v
	}
	return out
}

func (t *hashingTar) Close() error {
	t.finish()
	return t.tw.Close()
}
