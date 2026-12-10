package housekeeping

import (
	"bufio"
	"encoding/json"
	"os"
	"strconv"
	"time"

	"conduit/internal/logrotate"
)

// AuditRetentionMin is how long audit evidence should survive rotation
// (design §10). Rotation is by size; when an audit family is at its
// generation cap and its oldest entry is younger than this, evidence is
// being dropped sooner (report warning audit_retention_short).
const AuditRetentionMin = 90 * 24 * time.Hour

// AuditFileSpec names one rotated audit file and its generation cap.
type AuditFileSpec struct {
	Name        string
	Path        string
	Generations int
}

// AuditFileInfo is the report's view of one audit file family.
type AuditFileInfo struct {
	Name        string     `json:"name"`
	Files       int        `json:"files"`
	Cap         int        `json:"generations"`
	AtCap       bool       `json:"at_cap"`
	Bytes       int64      `json:"bytes"`
	OldestEntry *time.Time `json:"oldest_entry,omitempty"`
	// OldestAgeDays is the age of the oldest retained entry.
	OldestAgeDays int `json:"oldest_age_days,omitempty"`
}

// InspectAuditFiles measures each audit family: files present, whether the
// oldest generation exists (at cap) and the time of the first line of the
// oldest file (JSON "time" or "timestamp"; the file's modification time
// when neither parses, which is later than the real oldest entry).
func InspectAuditFiles(specs []AuditFileSpec, now time.Time) []AuditFileInfo {
	var out []AuditFileInfo
	for _, s := range specs {
		if s.Path == "" {
			continue
		}
		files := logrotate.Generations(s.Path, s.Generations)
		if len(files) == 0 {
			continue
		}
		info := AuditFileInfo{Name: s.Name, Files: len(files), Cap: s.Generations}
		if _, err := os.Lstat(s.Path + "." + strconv.Itoa(s.Generations)); err == nil {
			info.AtCap = true
		}
		for _, f := range files {
			if st, err := os.Stat(f); err == nil {
				info.Bytes += st.Size()
			}
		}
		if t, ok := firstEntryTime(files[0]); ok {
			info.OldestEntry = &t
			info.OldestAgeDays = int(now.Sub(t).Hours() / 24)
		}
		out = append(out, info)
	}
	return out
}

func firstEntryTime(path string) (time.Time, bool) {
	f, err := os.Open(path)
	if err != nil {
		return time.Time{}, false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	if sc.Scan() {
		var rec struct {
			Time      time.Time `json:"time"`
			Timestamp time.Time `json:"timestamp"`
		}
		if json.Unmarshal(sc.Bytes(), &rec) == nil {
			if !rec.Time.IsZero() {
				return rec.Time.UTC(), true
			}
			if !rec.Timestamp.IsZero() {
				return rec.Timestamp.UTC(), true
			}
		}
	}
	if st, err := f.Stat(); err == nil {
		return st.ModTime().UTC(), true
	}
	return time.Time{}, false
}

// judgeAuditFiles warns when a family at its cap keeps less than
// AuditRetentionMin of evidence.
func judgeAuditFiles(files []AuditFileInfo, now time.Time) []Warning {
	var w []Warning
	for _, f := range files {
		if f.AtCap && f.OldestEntry != nil && now.Sub(*f.OldestEntry) < AuditRetentionMin {
			w = append(w, Warning{Code: "audit_retention_short", Severity: SevWarn, Subject: f.Name,
				Detail: "at its rotation cap of " + strconv.Itoa(f.Cap) + " generations the oldest retained entry is " +
					strconv.Itoa(f.OldestAgeDays) + " days old (under 90): older evidence is being dropped; copy the rotated files elsewhere if you need them"})
		}
	}
	return w
}
