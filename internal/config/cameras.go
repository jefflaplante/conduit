package config

import (
	"fmt"
	"strings"
)

// CamerasConfig is the `cameras` section: UniFi Protect cameras relayed to
// rich clients (internal/camera; needs a binary built with the with_unifi
// tag). The gateway talks to the console's integration API with an API
// key; clients only ever talk to the gateway. See docs/rich-client.md,
// "Cameras".
type CamerasConfig struct {
	Enabled bool `json:"enabled"`
	// URL is the console's address, e.g. "${UNVR_URL}".
	URL string `json:"url,omitempty" cfg:"env"`
	// APIKey is a Protect integration API key, e.g. "${UNVR_API_KEY}".
	APIKey string `json:"api_key,omitempty" cfg:"env"`
	// Username and Password are a local, view-only user of the console,
	// e.g. "${UNVR_USERNAME}" and "${UNVR_PASSWORD}". Only `conduit cameras
	// probe` uses them, to try the console's own unofficial API for recorded
	// video, which the integration API does not offer. The password must be
	// a ${VAR} reference.
	Username string `json:"username,omitempty" cfg:"env"`
	Password string `json:"password,omitempty" cfg:"env"`
	// InsecureTLS skips certificate verification for the console and its
	// RTSPS streams (a console with its factory self-signed certificate).
	InsecureTLS bool `json:"insecure_tls,omitempty"`
	// CAFile is a PEM bundle that signs the console's certificate.
	CAFile string `json:"ca_file,omitempty" cfg:"env,path"`
	// Quality of a live view that names none: high, medium (default) or
	// low. A client may ask for another one.
	Quality string `json:"quality,omitempty" validate:"enum=high|medium|low"`
	// MaxStreams caps concurrent live relays (default 3, at most 8).
	MaxStreams int `json:"max_streams,omitempty"`
	// IdleTimeoutSeconds stops a relay nobody has asked for this long
	// (default 30).
	IdleTimeoutSeconds int `json:"idle_timeout_seconds,omitempty"`
	// SnapshotCacheSeconds is how long one snapshot is reused (default 2).
	SnapshotCacheSeconds int `json:"snapshot_cache_seconds,omitempty"`
	// NoAudio relays the picture without the camera's sound. Sound is
	// relayed by default when the camera sends AAC or Opus.
	NoAudio bool `json:"no_audio,omitempty"`
	// DetectionDays is how long detections (what the cameras recognized,
	// and when) and their stills are kept (default 30, at most 365).
	DetectionDays int `json:"detection_days,omitempty"`
	// StillsMB is how much room the detections' stills may take, in
	// megabytes (default 1024). The oldest go first.
	StillsMB int `json:"stills_mb,omitempty"`
	// NoStills keeps detections without a picture of each.
	NoStills bool `json:"no_stills,omitempty"`
	// NoDetections stores no detections.
	NoDetections bool `json:"no_detections,omitempty"`
}

// checkPassword refuses a password written out in the config file. Called
// before ${VAR} references are replaced by their values.
func (c *CamerasConfig) checkPassword() error {
	if c.Password != "" && !IsEnvPlaceholder(c.Password) {
		return fmt.Errorf("cameras: password must be an environment reference like \"${UNVR_PASSWORD}\"; put the value in the environment or secrets_file")
	}
	return nil
}

// Validate checks the section. An enabled section without its address or
// key is an error, like every enabled integration's credential.
func (c *CamerasConfig) Validate() error {
	switch c.Quality {
	case "", "high", "medium", "low":
	default:
		return fmt.Errorf("cameras: quality must be high, medium or low")
	}
	if c.MaxStreams < 0 || c.MaxStreams > 8 {
		return fmt.Errorf("cameras: max_streams must be between 1 and 8")
	}
	if c.IdleTimeoutSeconds < 0 || c.IdleTimeoutSeconds > 600 {
		return fmt.Errorf("cameras: idle_timeout_seconds must be between 1 and 600")
	}
	if c.SnapshotCacheSeconds < 0 || c.SnapshotCacheSeconds > 60 {
		return fmt.Errorf("cameras: snapshot_cache_seconds must be between 1 and 60")
	}
	if c.DetectionDays < 0 || c.DetectionDays > 365 {
		return fmt.Errorf("cameras: detection_days must be between 1 and 365")
	}
	if c.StillsMB < 0 || c.StillsMB > 1<<20 {
		return fmt.Errorf("cameras: stills_mb must be between 1 and %d", 1<<20)
	}
	if !c.Enabled {
		return nil
	}
	url := strings.TrimSpace(c.URL)
	if url == "" {
		return fmt.Errorf("cameras: url is required when enabled (e.g. \"${UNVR_URL}\")")
	}
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
		return fmt.Errorf("cameras: url must start with https:// or http://")
	}
	if strings.TrimSpace(c.APIKey) == "" {
		return fmt.Errorf("cameras: api_key is required when enabled (e.g. \"${UNVR_API_KEY}\")")
	}
	if c.InsecureTLS && c.CAFile != "" {
		return fmt.Errorf("cameras: set insecure_tls or ca_file, not both")
	}
	return nil
}
