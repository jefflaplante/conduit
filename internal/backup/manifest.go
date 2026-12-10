package backup

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"time"

	"conduit/internal/version"
)

// ManifestVersion is written by this build. 2.0 adds the data directory
// (datadir/), external credentials (external/) and the approved-config
// snapshot; a 1.0 binary refuses 2.0 archives instead of silently skipping
// the new entries.
const ManifestVersion = "2.0"

// ManifestVersionV1 archives (databases, config, workspace, SSH keys,
// skills) still restore.
const ManifestVersionV1 = "1.0"

// ManifestFormatMinor is the 2.x revision this build writes (1: per-entry
// SHA-256 in EntrySHA256).
const ManifestFormatMinor = 1

// NewManifest builds a manifest from the given options and discovered info.
func NewManifest(components BackupComponents, paths OriginalPaths, dbInfo DatabaseInfo) *BackupManifest {
	return &BackupManifest{
		Version:        ManifestVersion,
		Timestamp:      time.Now().UTC(),
		GatewayVersion: version.Full(),
		Components:     components,
		OriginalPaths:  paths,
		DatabaseInfo:   dbInfo,
	}
}

// ValidateManifest checks that a manifest is usable for restore.
func ValidateManifest(m *BackupManifest) error {
	if m.Version == "" {
		return fmt.Errorf("manifest missing version")
	}
	if m.Version != ManifestVersion && m.Version != ManifestVersionV1 {
		return fmt.Errorf("unsupported manifest version %q (expected %q or %q)", m.Version, ManifestVersion, ManifestVersionV1)
	}
	seen := map[string]bool{}
	for _, e := range m.External {
		dir, known := externalKinds[e.Name]
		if !known || dir != e.Dir || seen[e.Name] || !filepath.IsAbs(e.Path) {
			return fmt.Errorf("manifest has an invalid external entry %q -> %q", e.Name, e.Path)
		}
		seen[e.Name] = true
	}
	if m.Timestamp.IsZero() {
		return fmt.Errorf("manifest missing timestamp")
	}
	if m.Components == 0 {
		return fmt.Errorf("manifest has no components")
	}
	return nil
}

// MarshalManifest serializes a manifest to JSON.
func MarshalManifest(m *BackupManifest) ([]byte, error) {
	return json.MarshalIndent(m, "", "  ")
}

// UnmarshalManifest deserializes a manifest from JSON.
func UnmarshalManifest(data []byte) (*BackupManifest, error) {
	var m BackupManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("invalid manifest JSON: %w", err)
	}
	return &m, nil
}
