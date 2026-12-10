package housekeeping

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Scheduled backup archives (backup_create, backup_rotate). An archive is
// "conduit-backup-<UTC 20060102T150405Z>.tar.gz" in the backups directory;
// it is verified once "<archive>.sha256" (written only after a successful
// verification) exists. Rotation considers only files whose name is exactly
// that form: nothing else in the directory is ever deleted.

const (
	archivePrefix  = "conduit-backup-"
	archiveSuffix  = ".tar.gz"
	archiveLayout  = "20060102T150405Z"
	VerifiedSuffix = ".sha256"
	// FailedSuffix marks an archive that failed verification
	// (quarantined): never listed as an archive, never rotated; the newest
	// KeepFailed are kept for inspection.
	FailedSuffix = ".failed"
	KeepFailed   = 2
	// FutureSlack is how far ahead of now an archive's time may be before
	// it counts as future-dated (a clock that went back).
	FutureSlack = 5 * time.Minute
)

// ListFailed returns the quarantined archives in dir, newest first.
func ListFailed(dir string) ([]Archive, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Archive
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() || !strings.HasSuffix(name, FailedSuffix) {
			continue
		}
		t, ok := ParseArchiveName(strings.TrimSuffix(name, FailedSuffix))
		if !ok {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, Archive{Path: filepath.Join(dir, name), Time: t, Size: info.Size(), Mode: info.Mode().Perm()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return out, nil
}

// OrphanSidecars lists verification files in dir whose archive is gone.
func OrphanSidecars(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		base := strings.TrimSuffix(name, VerifiedSuffix)
		if base == name || !e.Type().IsRegular() {
			continue
		}
		if _, ok := ParseArchiveName(base); !ok {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, base)); errors.Is(err, fs.ErrNotExist) {
			out = append(out, filepath.Join(dir, name))
		}
	}
	return out
}

// ArchiveName is the file name of an archive made at t.
func ArchiveName(t time.Time) string {
	return archivePrefix + t.UTC().Format(archiveLayout) + archiveSuffix
}

// ParseArchiveName reports whether name is exactly an archive name and
// returns its time. The timestamp must round-trip, so hand-made copies
// ("conduit-backup-old.tar.gz", "...tar.gz.1") never match.
func ParseArchiveName(name string) (time.Time, bool) {
	if !strings.HasPrefix(name, archivePrefix) || !strings.HasSuffix(name, archiveSuffix) {
		return time.Time{}, false
	}
	ts := strings.TrimSuffix(strings.TrimPrefix(name, archivePrefix), archiveSuffix)
	t, err := time.Parse(archiveLayout, ts)
	if err != nil || t.UTC().Format(archiveLayout) != ts {
		return time.Time{}, false
	}
	return t.UTC(), true
}

// Archive is one archive in the backups directory.
type Archive struct {
	Path     string      `json:"path"`
	Time     time.Time   `json:"time"`
	Size     int64       `json:"size_bytes"`
	Verified bool        `json:"verified"`
	Mode     fs.FileMode `json:"mode"`
}

// ListArchives returns the archives in dir, newest first: regular files
// with an exact archive name. A missing directory is no archives.
func ListArchives(dir string) ([]Archive, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Archive
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		t, ok := ParseArchiveName(e.Name())
		if !ok {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		a := Archive{Path: filepath.Join(dir, e.Name()), Time: t, Size: info.Size(), Mode: info.Mode().Perm()}
		if st, err := os.Lstat(a.Path + VerifiedSuffix); err == nil && st.Mode().IsRegular() {
			a.Verified = true
		}
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.After(out[j].Time) })
	return out, nil
}

// FileSHA256 hashes a file.
func FileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, bufio.NewReaderSize(f, 1<<20)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// MarkVerified writes "<sha256>  <name>\n" (the sha256sum format) next to
// the archive, 0600.
func MarkVerified(archive, sum string) error {
	return os.WriteFile(archive+VerifiedSuffix, []byte(sum+"  "+filepath.Base(archive)+"\n"), 0o600)
}

// CheckVerified re-hashes an archive and compares it with its sidecar.
func CheckVerified(archive string) error {
	b, err := os.ReadFile(archive + VerifiedSuffix)
	if err != nil {
		return err
	}
	want, _, _ := strings.Cut(strings.TrimSpace(string(b)), " ")
	got, err := FileSHA256(archive)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("%s: checksum %s does not match its verification file (%s)", filepath.Base(archive), got, want)
	}
	return nil
}

// RotationPolicy is how many verified archives to keep.
type RotationPolicy struct {
	KeepDaily, KeepWeekly, KeepMonthly int
	// MaxTotalBytes bounds all archives together (0 = no bound).
	MaxTotalBytes int64
}

// DefaultRotationPolicy is the owner's decision: 7 daily, 4 weekly, 6
// monthly.
func DefaultRotationPolicy() RotationPolicy {
	return RotationPolicy{KeepDaily: 7, KeepWeekly: 4, KeepMonthly: 6}
}

// PlanArchiveRotation splits archives (any order) into kept and removed.
// Grandfather-father-son over verified archives: the newest of each of the
// KeepDaily most recent days, KeepWeekly ISO weeks and KeepMonthly months
// (UTC). Then, while the total size is over MaxTotalBytes, the oldest kept
// verified archive goes. The newest verified archive is always kept, and
// unverified archives are never removed (they are reported instead).
func PlanArchiveRotation(archives []Archive, p RotationPolicy) (kept, removed []Archive) {
	sorted := append([]Archive(nil), archives...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Time.After(sorted[j].Time) })
	keep := map[string]bool{}
	tier := func(limit int, key func(time.Time) string) {
		seen := map[string]bool{}
		for _, a := range sorted {
			if !a.Verified {
				continue
			}
			k := key(a.Time)
			if seen[k] {
				continue
			}
			if len(seen) >= limit {
				return
			}
			seen[k] = true
			keep[a.Path] = true
		}
	}
	tier(p.KeepDaily, func(t time.Time) string { return t.Format("2006-01-02") })
	tier(p.KeepWeekly, func(t time.Time) string { y, w := t.ISOWeek(); return fmt.Sprintf("%d-W%02d", y, w) })
	tier(p.KeepMonthly, func(t time.Time) string { return t.Format("2006-01") })
	newest := ""
	for _, a := range sorted {
		if a.Verified {
			newest = a.Path
			keep[a.Path] = true
			break
		}
	}
	if p.MaxTotalBytes > 0 {
		// Only verified archives count: unverified bytes are kept and
		// reported, never a reason to delete a good archive.
		var total int64
		for _, a := range sorted {
			if keep[a.Path] {
				total += a.Size
			}
		}
		for i := len(sorted) - 1; i >= 0 && total > p.MaxTotalBytes; i-- {
			a := sorted[i]
			if keep[a.Path] && a.Path != newest {
				delete(keep, a.Path)
				total -= a.Size
			}
		}
	}
	for _, a := range sorted {
		if keep[a.Path] || !a.Verified {
			kept = append(kept, a)
		} else {
			removed = append(removed, a)
		}
	}
	return kept, removed
}

// ArchiveInfo is the report's view of the backups directory.
type ArchiveInfo struct {
	Dir            string        `json:"dir"`
	Every          time.Duration `json:"every_ns"`
	Count          int           `json:"count"`
	Bytes          int64         `json:"bytes"`
	NewestVerified *time.Time    `json:"newest_verified,omitempty"`
	// NewestVerifiedBytes is that archive's size (compared with
	// MaxTotalBytes).
	NewestVerifiedBytes int64 `json:"newest_verified_bytes,omitempty"`
	MaxTotalBytes       int64 `json:"max_total_bytes,omitempty"`
	Unverified          int   `json:"unverified"`
	// Failed counts quarantined archives (failed verification).
	Failed int `json:"failed,omitempty"`
	// Future counts archives dated after now (the clock went back).
	Future int `json:"future,omitempty"`
	// ModeProblems names the directory or archives readable or writable
	// by anyone but the owner.
	ModeProblems []string `json:"mode_problems,omitempty"`
	Error        string   `json:"error,omitempty"`
}

// InspectArchives fills ArchiveInfo for dir at now. The newest verified
// archive is the newest one not dated in the future.
func InspectArchives(dir string, every time.Duration, now time.Time) *ArchiveInfo {
	info := &ArchiveInfo{Dir: dir, Every: every}
	if failed, err := ListFailed(dir); err == nil {
		info.Failed = len(failed)
	}
	if st, err := os.Stat(dir); err == nil {
		if st.Mode().Perm()&0o077 != 0 {
			info.ModeProblems = append(info.ModeProblems, fmt.Sprintf("directory %s is %v (want 0700)", dir, st.Mode().Perm()))
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		info.Error = err.Error()
	}
	list, err := ListArchives(dir)
	if err != nil {
		info.Error = err.Error()
		return info
	}
	for _, a := range list {
		info.Count++
		info.Bytes += a.Size
		if a.Mode&0o077 != 0 {
			info.ModeProblems = append(info.ModeProblems, fmt.Sprintf("%s is %v (want 0600)", filepath.Base(a.Path), a.Mode))
		}
		if a.Time.After(now.Add(FutureSlack)) {
			info.Future++
			continue
		}
		if !a.Verified {
			info.Unverified++
			continue
		}
		if info.NewestVerified == nil {
			t := a.Time
			info.NewestVerified = &t
			info.NewestVerifiedBytes = a.Size
		}
	}
	return info
}
