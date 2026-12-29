package ha

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"strings"

	"conduit/internal/entities"
)

// Zigbee command paths (Config.Zigbee).
const (
	// ZigbeeViaZ2M (the default) leaves Zigbee devices to the zigbee2mqtt
	// source: every HA entity whose device came from zigbee2mqtt is
	// skipped.
	ZigbeeViaZ2M = "zigbee2mqtt"
	// ZigbeeViaHA takes those entities like any other. The operator then
	// disables the zigbee2mqtt source; with both enabled every Zigbee
	// device appears twice, under two ids.
	ZigbeeViaHA = "home_assistant"
)

// Defaults.
const (
	DefaultName        = "home_assistant"
	DefaultMaxEntities = 2000
	// maxMaxEntities keeps max_entities below what the registry holds by
	// default, so one source cannot fill it alone.
	maxMaxEntities  = 4000
	maxExclude      = 100
	maxPatternBytes = 128
)

// Domains is every domain the source can take, in the order entities are
// taken when max_entities is reached: device domains first, then binary
// sensors, then scenes, scripts and automations (home contract v1.5, v1.9; after the binary
// sensors, so they never displace a door or motion sensor, and before the
// sensors, so thousands of readings do not starve them), then sensors.
// A button is taken only when it is a UniFi Access door (doors.go).
// Config.Domains can narrow it, never widen it; an empty Config.Domains
// takes all of them.
var Domains = []string{
	entities.DomainLight, entities.DomainSwitch, entities.DomainFan, entities.DomainCover,
	entities.DomainLock, entities.DomainClimate, entities.DomainAlarm,
	entities.DomainBinarySensor, entities.DomainButton, entities.DomainScene, entities.DomainScript, entities.DomainAutomation,
	entities.DomainSensor,
}

// Config configures the Home Assistant source and its transport. The
// gateway config holds it as a named field (not an anonymous embedded
// one: its MarshalJSON would be promoted to the parent).
//
// Token is a plain string so the config loader's ${ENV} expansion (string
// fields tagged cfg:"env") applies to it; Config's String, GoString,
// LogValue and MarshalJSON replace it with entities.SecretPlaceholder, and
// TokenSecret hands it on as an entities.Secret.
type Config struct {
	Enabled bool   `json:"enabled"`
	URL     string `json:"url" cfg:"env"`
	Token   string `json:"token" cfg:"env"`
	// CAFile is an extra PEM CA bundle for a Home Assistant with a private
	// CA. Certificate verification is always on.
	CAFile            string   `json:"ca_file,omitempty" cfg:"env,path"`
	Zigbee            string   `json:"zigbee,omitempty"`
	Domains           []string `json:"domains,omitempty"`
	Exclude           []string `json:"exclude,omitempty"`
	IncludeDiagnostic bool     `json:"include_diagnostic,omitempty"`
	MaxEntities       int      `json:"max_entities,omitempty"`
	// ReadOnly shows Home Assistant's entities without a command path: the
	// wiring passes ha.New a nil Caller, so nothing is controllable.
	ReadOnly bool   `json:"read_only,omitempty"`
	Priority int    `json:"priority,omitempty"`
	Name     string `json:"name,omitempty"`
}

// Validate checks the config. URL and token are required only when
// Enabled; everything that is set is checked either way.
func (c Config) Validate() error {
	if c.Enabled || c.URL != "" {
		if _, err := c.BaseURL(); err != nil {
			return err
		}
	}
	if c.Enabled && strings.TrimSpace(c.Token) == "" {
		return fmt.Errorf("home_assistant: token is empty (set it, e.g. \"${HA_TOKEN}\")")
	}
	if strings.TrimSpace(c.Token) == entities.SecretPlaceholder {
		return fmt.Errorf("home_assistant: token is the redaction placeholder %q: the config was written back from a redacted copy; set the real token again", entities.SecretPlaceholder)
	}
	if strings.ContainsAny(c.Token, "\r\n") {
		return fmt.Errorf("home_assistant: token contains a line break")
	}
	switch c.Zigbee {
	case "", ZigbeeViaZ2M, ZigbeeViaHA:
	default:
		return fmt.Errorf("home_assistant: zigbee must be %q or %q", ZigbeeViaZ2M, ZigbeeViaHA)
	}
	for _, d := range c.Domains {
		if !knownDomain(d) {
			return fmt.Errorf("home_assistant: domain %q is not one of %s", clip(d), strings.Join(Domains, ", "))
		}
	}
	if len(c.Exclude) > maxExclude {
		return fmt.Errorf("home_assistant: at most %d exclude patterns", maxExclude)
	}
	for _, p := range c.Exclude {
		if err := validPattern(p); err != nil {
			return err
		}
	}
	if c.MaxEntities < 0 || c.MaxEntities > maxMaxEntities {
		return fmt.Errorf("home_assistant: max_entities must be between 0 (default %d) and %d", DefaultMaxEntities, maxMaxEntities)
	}
	if c.Name != "" && !entities.ValidID(c.Name+".x") {
		return fmt.Errorf("home_assistant: name must be lowercase letters and underscores")
	}
	return nil
}

// BaseURL returns the validated URL without a trailing slash: http or
// https, a host, no user info (it would be logged), no query or fragment.
func (c Config) BaseURL() (string, error) {
	u, err := url.Parse(strings.TrimSpace(c.URL))
	if err != nil || u.Host == "" || u.Hostname() == "" {
		return "", fmt.Errorf("home_assistant: url must be an http or https URL with a host")
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("home_assistant: url scheme must be http or https")
	}
	if u.User != nil {
		return "", fmt.Errorf("home_assistant: url must not carry user info; use token")
	}
	if u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", fmt.Errorf("home_assistant: url must not have a query or fragment")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// TokenSecret returns the token as a Secret for the transport.
func (c Config) TokenSecret() entities.Secret { return entities.NewSecret(c.Token) }

func (c Config) name() string {
	if c.Name == "" {
		return DefaultName
	}
	return c.Name
}

func (c Config) maxEntities() int {
	if c.MaxEntities == 0 {
		return DefaultMaxEntities
	}
	return c.MaxEntities
}

func (c Config) zigbeeViaZ2M() bool { return c.Zigbee != ZigbeeViaHA }

// redacted is Config without its methods, with the token replaced.
type redacted Config

func (c Config) redact() redacted {
	r := redacted(c)
	if r.Token != "" {
		r.Token = entities.SecretPlaceholder
	}
	return r
}

// String never shows the token.
func (c Config) String() string { return fmt.Sprintf("%+v", c.redact()) }

// GoString never shows the token.
func (c Config) GoString() string { return c.String() }

// LogValue never shows the token.
func (c Config) LogValue() slog.Value {
	return slog.GroupValue(
		slog.Bool("enabled", c.Enabled), slog.String("url", c.URL),
		slog.Bool("token_set", c.Token != ""), slog.String("zigbee", c.Zigbee),
		slog.Any("domains", c.Domains), slog.Int("exclude", len(c.Exclude)),
		slog.Int("max_entities", c.maxEntities()), slog.String("name", c.name()), slog.Bool("read_only", c.ReadOnly),
	)
}

// MarshalJSON writes the config with the token replaced by
// entities.SecretPlaceholder. Never write the config file back from this
// output: keep the raw config text (e.g. "${HA_TOKEN}"). Validate refuses
// a token equal to the placeholder, so a config destroyed that way fails
// loudly at the next load instead of failing authentication.
func (c Config) MarshalJSON() ([]byte, error) { return json.Marshal(c.redact()) }

func knownDomain(d string) bool {
	for _, k := range Domains {
		if k == d {
			return true
		}
	}
	return false
}

// validPattern accepts entity id globs: lowercase letters, digits, "_",
// "." and "*" only (so path.Match sees no other metacharacter).
func validPattern(p string) error {
	if p == "" || len(p) > maxPatternBytes {
		return fmt.Errorf("home_assistant: exclude pattern must be 1-%d characters", maxPatternBytes)
	}
	for i := 0; i < len(p); i++ {
		if c := p[i]; !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == '*') {
			return fmt.Errorf("home_assistant: exclude pattern %q may only hold a-z, 0-9, _, . and *", clip(p))
		}
	}
	if _, err := path.Match(p, ""); err != nil {
		return fmt.Errorf("home_assistant: exclude pattern %q: %v", clip(p), err)
	}
	return nil
}

// excluded reports whether id matches any pattern. Patterns were checked
// by validPattern, so path.Match cannot fail.
func excluded(patterns []string, id string) bool {
	for _, p := range patterns {
		if ok, _ := path.Match(p, id); ok {
			return true
		}
	}
	return false
}

func clip(s string) string {
	r := []rune(entities.CleanName(s))
	if len(r) > 40 {
		r = r[:40]
	}
	return string(r)
}
