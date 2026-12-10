package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// VerifyResult is what VerifyArchive checked.
type VerifyResult struct {
	Manifest *BackupManifest
	Entries  int
	// Hashed is how many entries were checked against the manifest's
	// EntrySHA256 (0 for archives written before format_minor 1).
	Hashed int
	// SHA256 is the digest of the archive file itself.
	SHA256 string
}

// VerifyArchive reads an archive the way only a full restore would and
// fails on anything a restore would trip over:
//
//   - the whole gzip stream to its end, so the trailer's CRC-32 and length
//     are checked (a flipped bit anywhere, a truncated file, a bad trailer);
//   - every tar member read in full (a truncated member fails);
//   - exactly one manifest.json that validates;
//   - database/gateway.db present, and database/brain.db when the manifest
//     lists the brain database;
//   - with format_minor >= 1, every regular member's SHA-256 equal to the
//     manifest's and no member missing from or added to the list;
//   - the gateway database snapshot opens and passes PRAGMA quick_check.
//     Only that member is written to disk, into a fresh 0700 directory under
//     tmpDir (or $TMPDIR) removed before returning; nothing else, and no
//     secret, is extracted.
//
// It does not prove a restore will succeed on a given host (destinations,
// permissions, disk space): planning a restore does that part.
func VerifyArchive(ctx context.Context, path, tmpDir string) (*VerifyResult, error) {
	work, err := os.MkdirTemp(tmpDir, "conduit-backup-verify-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)

	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fileHash := sha256.New()
	gr, err := gzip.NewReader(io.TeeReader(f, fileHash))
	if err != nil {
		return nil, fmt.Errorf("gzip: %w", err)
	}
	tr := tar.NewReader(gr)
	res := &VerifyResult{}
	got := map[string]string{}
	var manifestData []byte
	dbCopy := filepath.Join(work, "gateway.db")
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("read tar entry: %w", err)
		}
		res.Entries++
		if res.Entries > DefaultMaxEntries {
			return nil, fmt.Errorf("archive has more than %d entries", DefaultMaxEntries)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != 0 {
			continue
		}
		h := sha256.New()
		var dst io.Writer = h
		var out *os.File
		switch hdr.Name {
		case "manifest.json":
			if manifestData != nil {
				return nil, errors.New("archive has more than one manifest.json")
			}
			data, err := io.ReadAll(io.LimitReader(tr, maxManifestSize+1))
			if err != nil {
				return nil, fmt.Errorf("read manifest: %w", err)
			}
			if len(data) > maxManifestSize {
				return nil, fmt.Errorf("manifest.json is larger than %d bytes", maxManifestSize)
			}
			manifestData = data
			continue
		case "database/gateway.db":
			out, err = os.OpenFile(dbCopy, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return nil, err
			}
			dst = io.MultiWriter(h, out)
		}
		n, err := io.Copy(dst, tr)
		if out != nil {
			if cerr := out.Close(); err == nil {
				err = cerr
			}
		}
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", hdr.Name, err)
		}
		if n != hdr.Size {
			return nil, fmt.Errorf("read %s: %d of %d bytes", hdr.Name, n, hdr.Size)
		}
		got[hdr.Name] = hex.EncodeToString(h.Sum(nil))
	}
	// The tar end is not the stream end: read the rest so gzip checks its
	// CRC-32 and length trailer.
	if _, err := io.Copy(io.Discard, gr); err != nil {
		return nil, fmt.Errorf("gzip stream: %w", err)
	}
	if err := gr.Close(); err != nil {
		return nil, fmt.Errorf("gzip stream: %w", err)
	}
	if _, err := io.Copy(fileHash, f); err != nil {
		return nil, err
	}
	res.SHA256 = hex.EncodeToString(fileHash.Sum(nil))

	if manifestData == nil {
		return nil, errors.New("manifest.json not found in archive")
	}
	m, err := UnmarshalManifest(manifestData)
	if err != nil {
		return nil, err
	}
	if err := ValidateManifest(m); err != nil {
		return nil, fmt.Errorf("invalid manifest: %w", err)
	}
	res.Manifest = m
	if _, ok := got["database/gateway.db"]; !ok {
		return nil, errors.New("archive has no gateway database (database/gateway.db)")
	}
	if m.Components.Has(ComponentBrainDB) || m.OriginalPaths.BrainDatabase != "" {
		if _, ok := got["database/brain.db"]; !ok {
			return nil, errors.New("manifest lists the brain database but database/brain.db is missing")
		}
	}
	if m.FormatMinor >= 1 {
		var bad []string
		for name, want := range m.EntrySHA256 {
			switch sum, ok := got[name]; {
			case !ok:
				bad = append(bad, name+" missing")
			case sum != want:
				bad = append(bad, name+" checksum differs")
			}
		}
		for name := range got {
			if _, ok := m.EntrySHA256[name]; !ok {
				bad = append(bad, name+" not in the manifest")
			}
		}
		if len(bad) > 0 {
			sort.Strings(bad)
			if len(bad) > 5 {
				bad = append(bad[:5], fmt.Sprintf("and %d more", len(bad)-5))
			}
			return nil, fmt.Errorf("entries do not match the manifest: %s", strings.Join(bad, "; "))
		}
		res.Hashed = len(m.EntrySHA256)
	}
	if err := quickCheck(ctx, dbCopy); err != nil {
		return nil, fmt.Errorf("gateway database snapshot: %w", err)
	}
	return res, nil
}

// quickCheck runs PRAGMA quick_check on a database file, read-only.
func quickCheck(ctx context.Context, path string) error {
	db, err := sql.Open("sqlite", "file:"+sqliteURIPath(path)+"?mode=ro")
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "PRAGMA quick_check")
	if err != nil {
		return err
	}
	defer rows.Close()
	var msgs []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return err
		}
		msgs = append(msgs, s)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(msgs) != 1 || msgs[0] != "ok" {
		if len(msgs) > 3 {
			msgs = msgs[:3]
		}
		return fmt.Errorf("quick_check: %s", strings.Join(msgs, "; "))
	}
	return nil
}
