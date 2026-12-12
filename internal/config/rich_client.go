package config

import (
	"fmt"
	"strings"
	"time"
)

// SurfaceConfig controls the declarative canvas/widget surface used by rich
// clients. Off by default: with it off the Canvas and Widget tools are not
// registered and the prompt is unchanged.
type SurfaceConfig struct {
	Enabled bool `json:"enabled"`
	// Limits; 0 means the built-in default (see surface.DefaultLimits).
	MaxNodes    int `json:"max_nodes,omitempty"`
	MaxWidgets  int `json:"max_widgets,omitempty"`
	MaxSessions int `json:"max_sessions,omitempty"`
	// List holds what the rows of a list node may do.
	List SurfaceListConfig `json:"list,omitempty"`
}

// SurfaceListConfig is surface.list.
type SurfaceListConfig struct {
	// TapChains was the name-only allowlist of chains a swipe on a list
	// row may run. It no longer decides anything: the owner approves a
	// chain's content instead (internal/tapchain, `conduit chain
	// approve`). The key is still parsed, so an existing config loads, and
	// update_config still refuses it (IsTapChainsKey).
	TapChains []string `json:"tap_chains,omitempty"`
	// Agent bounds the row actions the agent handles (`agent: true`).
	Agent SurfaceListAgentConfig `json:"agent,omitempty"`
}

// SurfaceListAgentConfig is surface.list.agent. A zero field means its
// default.
type SurfaceListAgentConfig struct {
	// NowSeconds, SoonSeconds and LazySeconds are how long after the undo
	// window an action of that urgency may wait before the agent is run
	// for its tile. Defaults 5, 300 and 86400.
	NowSeconds  int `json:"now_seconds,omitempty"`
	SoonSeconds int `json:"soon_seconds,omitempty"`
	LazySeconds int `json:"lazy_seconds,omitempty"`
	// TurnsPerHour caps the agent turns row actions may start in an hour,
	// over all tiles; what is over waits. Default 12.
	TurnsPerHour int `json:"turns_per_hour,omitempty"`
}

// TapChainAllowed reports whether name is in surface.list.tap_chains
// (case-sensitive, exact).
func (c *SurfaceConfig) TapChainAllowed(name string) bool {
	if c == nil || name == "" {
		return false
	}
	for _, n := range c.List.TapChains {
		if n == name {
			return true
		}
	}
	return false
}

// IsTapChainsKey reports whether a config key path is, contains or lies
// under surface.list.tap_chains: an update at any of them can change the
// list.
func IsTapChainsKey(path []string) bool {
	return underOrHolds(path, []string{"surface", "list", "tap_chains"})
}

// IsListAgentKey reports whether a config key path is, contains or lies
// under surface.list.agent: the deadlines and the hourly cap of the turns
// row actions start. They bound what swipes may cost, so only the owner
// sets them.
func IsListAgentKey(path []string) bool {
	return underOrHolds(path, []string{"surface", "list", "agent"})
}

// ListAgentChanged reports whether next has different surface.list.agent
// settings than old.
func ListAgentChanged(old, next *Config) bool {
	if old == nil || next == nil {
		return old != next
	}
	return old.Surface.List.Agent != next.Surface.List.Agent
}

// Bounds of surface.list.agent (0 = the default).
const (
	MaxListAgentNowSeconds   = 600
	MinListAgentSoonSeconds  = 10
	MaxListAgentSoonSeconds  = 24 * 3600
	MinListAgentLazySeconds  = 60
	MaxListAgentLazySeconds  = 7 * 24 * 3600
	MaxListAgentTurnsPerHour = 120
)

// Problems lists what is out of bounds, one line each.
func (a SurfaceListAgentConfig) Problems() []string {
	var out []string
	check := func(key string, v, min, max int) {
		if v != 0 && (v < min || v > max) {
			out = append(out, fmt.Sprintf("surface.list.agent.%s is %d: use %d to %d, or leave it out for the default", key, v, min, max))
		}
	}
	check("now_seconds", a.NowSeconds, 1, MaxListAgentNowSeconds)
	check("soon_seconds", a.SoonSeconds, MinListAgentSoonSeconds, MaxListAgentSoonSeconds)
	check("lazy_seconds", a.LazySeconds, MinListAgentLazySeconds, MaxListAgentLazySeconds)
	check("turns_per_hour", a.TurnsPerHour, 1, MaxListAgentTurnsPerHour)
	return out
}

// underOrHolds reports whether path is want, lies under it, or is a
// parent object that holds it (case-insensitive).
func underOrHolds(path, want []string) bool {
	if len(path) == 0 {
		return false
	}
	for i, seg := range path {
		if i >= len(want) {
			return true // under the key (an index)
		}
		if !strings.EqualFold(seg, want[i]) {
			return false
		}
	}
	return true // the key itself, or a parent object that holds it
}

// TapChainsChanged reports whether next has a different allowlist than old.
func TapChainsChanged(old, next *Config) bool {
	if old == nil || next == nil {
		return old != next
	}
	a, b := old.Surface.List.TapChains, next.Surface.List.TapChains
	if len(a) != len(b) {
		return true
	}
	for i := range a {
		if a[i] != b[i] {
			return true
		}
	}
	return false
}

// VoiceConfig controls the gateway's voice endpoints for rich clients.
// Speech-to-text reuses the existing top-level "stt" section.
type VoiceConfig struct {
	TTS TTSConfig `json:"tts,omitempty"`
	// MaxAudioBytes caps an uploaded utterance for /api/voice/transcribe.
	// Default 10 MiB.
	MaxAudioBytes int64 `json:"max_audio_bytes,omitempty"`
}

// TTSConfig configures server-side speech synthesis.
type TTSConfig struct {
	Enabled  bool   `json:"enabled"`
	Provider string `json:"provider,omitempty"` // "openai" (default): any OpenAI-compatible /audio/speech endpoint
	BaseURL  string `json:"base_url,omitempty"` // default https://api.openai.com/v1
	APIKey   string `json:"api_key,omitempty" cfg:"env"`
	Model    string `json:"model,omitempty"`
	Voice    string `json:"voice,omitempty"`
	Format   string `json:"format,omitempty"` // mp3 (default), wav, opus, aac, flac, pcm
	// MaxTextChars caps one utterance. Default 4000.
	MaxTextChars int `json:"max_text_chars,omitempty"`
	// ResponseTimeoutSeconds bounds the wait for the speech server to
	// start answering. Default 300: a local model that does not stream
	// answers only once the whole utterance is synthesized.
	ResponseTimeoutSeconds int `json:"response_timeout_seconds,omitempty"`
}

// GetResponseTimeout returns the wait for the speech server's first
// response bytes, or the default.
func (c *TTSConfig) GetResponseTimeout() time.Duration {
	if c.ResponseTimeoutSeconds <= 0 {
		return 300 * time.Second
	}
	return time.Duration(c.ResponseTimeoutSeconds) * time.Second
}

// GetMaxAudioBytes returns the upload cap, or the default.
func (c *VoiceConfig) GetMaxAudioBytes() int64 {
	if c.MaxAudioBytes <= 0 {
		return 10 << 20
	}
	return c.MaxAudioBytes
}

// GetMaxTextChars returns the utterance cap, or the default.
func (c *TTSConfig) GetMaxTextChars() int {
	if c.MaxTextChars <= 0 {
		return 4000
	}
	return c.MaxTextChars
}

// TailnetConfig joins the gateway to a tailnet as its own node (embedded
// Tailscale, build tag with_tailnet) and serves the HTTP/WebSocket API
// there. Combined with Only, the gateway is unreachable from any other
// network.
type TailnetConfig struct {
	Enabled bool `json:"enabled"`
	// Hostname is the node name on the tailnet. Default "conduit".
	Hostname string `json:"hostname,omitempty"`
	// StateDir holds the node key and state. Keep it private (0700).
	// Default <data_dir>/tailnet.
	StateDir string `json:"state_dir,omitempty" cfg:"path"`
	// AuthKey registers the node on first start. Leave empty to print a
	// login URL instead. Not needed again once state exists.
	AuthKey string `json:"auth_key,omitempty" cfg:"env"`
	// ControlURL selects a self-hosted control server. Empty = Tailscale.
	ControlURL string `json:"control_url,omitempty"`
	// Port is the tailnet port. Default 443 with TLS, 80 without.
	Port int `json:"port,omitempty"`
	// TLS serves HTTPS with the tailnet's certificate for the node's
	// MagicDNS name (requires HTTPS enabled for the tailnet). Default true.
	TLS *bool `json:"tls,omitempty"`
	// Ephemeral removes the node from the tailnet when it goes offline.
	Ephemeral bool `json:"ephemeral,omitempty"`
	// Only binds the regular listener to loopback so the tailnet is the
	// sole way in from other machines.
	Only bool `json:"only,omitempty"`
	// AllowedLogins and AllowedTags restrict which tailnet peers may
	// connect at all (checked before token auth). Both empty = any peer the
	// tailnet's own ACLs let through.
	AllowedLogins []string `json:"allowed_logins,omitempty"`
	AllowedTags   []string `json:"allowed_tags,omitempty"`
}

// UseTLS reports whether the tailnet listener serves HTTPS (default true).
func (c *TailnetConfig) UseTLS() bool { return c.TLS == nil || *c.TLS }

// GetHostname returns the tailnet node name, or the default.
func (c *TailnetConfig) GetHostname() string {
	if c.Hostname == "" {
		return "conduit"
	}
	return c.Hostname
}

// GetPort returns the tailnet listen port, or the default for the scheme.
func (c *TailnetConfig) GetPort() int {
	if c.Port > 0 {
		return c.Port
	}
	if c.UseTLS() {
		return 443
	}
	return 80
}

// HTTPListenAddr is the address of the regular, unencrypted listener.
// With tailnet.only, or with TLS on (unless tls.keep_plain), it is
// loopback: local tooling (TUI, health checks, the CLI) keeps working
// while every other interface is closed, so remote clients have to come
// in over the tailnet or TLS.
func (c *Config) HTTPListenAddr() string {
	if (c.Tailnet.Enabled && c.Tailnet.Only) || (c.TLS.Enabled && !c.TLS.KeepPlain) {
		return fmt.Sprintf("127.0.0.1:%d", c.Port)
	}
	return fmt.Sprintf(":%d", c.Port)
}

// DefaultTLSPort is the HTTPS listener's port when tls.port is unset: one
// above the default plain port.
const DefaultTLSPort = 18790

// TLSListenerConfig turns on an HTTPS listener beside the plain one, so
// clients on other machines get an encrypted connection without a tailnet.
// The certificate comes from one of three places (Mode):
//
//   - "self_signed" (default): the gateway makes its own certificate on
//     first start and keeps it under <data_dir>/tls. Clients trust it by
//     fingerprint; `conduit tls show` prints it.
//   - "files": CertFile and KeyFile, re-read when the certificate changes.
//   - "acme": obtained and renewed automatically (see ACME).
type TLSListenerConfig struct {
	Enabled bool `json:"enabled"`
	// Port of the HTTPS listener. Default 18790. ACME's challenge needs 443.
	Port int `json:"port,omitempty"`
	// Mode is self_signed, files or acme.
	Mode string `json:"mode,omitempty"`
	// Hosts are extra names and addresses to put on the self-signed
	// certificate (localhost and the machine's host name are always there).
	// They take effect when the certificate is created or regenerated.
	Hosts    []string   `json:"hosts,omitempty"`
	CertFile string     `json:"cert_file,omitempty" cfg:"path"`
	KeyFile  string     `json:"key_file,omitempty" cfg:"path"`
	ACME     ACMEConfig `json:"acme,omitempty"`
	// KeepPlain leaves the unencrypted listener open on every interface.
	// By default, turning TLS on confines it to loopback.
	KeepPlain bool `json:"keep_plain,omitempty"`
}

// ACMEConfig is automatic certificate management. The challenge used
// (TLS-ALPN-01) is answered on the HTTPS listener and requires the
// certificate authority to reach it on port 443 under each domain.
type ACMEConfig struct {
	Domains []string `json:"domains,omitempty"`
	Email   string   `json:"email,omitempty"`
	// DirectoryURL selects the certificate authority. Empty is Let's
	// Encrypt; set it for a private ACME authority.
	DirectoryURL string `json:"directory_url,omitempty"`
}

// ListenPort returns the HTTPS port.
func (c *TLSListenerConfig) ListenPort() int {
	if c.Port > 0 {
		return c.Port
	}
	return DefaultTLSPort
}
