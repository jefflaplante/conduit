package members

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// A member's own yes to a plugin that keeps food, training or health data
// (config plugins.entries[].member_consent). It is the member's record,
// not the owner's setting, so it is not in members.json (which only the
// `conduit member` CLI writes) but in the member's own directory,
// members/<id>/plugin-consent.json, written only by the gateway when the
// member answers its notice in their own chat. No CLI command and no tool
// writes it.

// PluginConsentFile is the record's name inside a member's directory.
const PluginConsentFile = "plugin-consent.json"

// PluginConsent is one member's answer for one plugin.
type PluginConsent struct {
	// Notice is the version of the notice they accepted. A later version
	// asks again.
	Notice     int        `json:"notice"`
	AcceptedAt time.Time  `json:"accepted_at"`
	Client     string     `json:"client,omitempty"`
	Withdrawn  *time.Time `json:"withdrawn_at,omitempty"`
}

// Accepts reports whether c is a standing yes to version notice.
func (c PluginConsent) Accepts(notice int) bool {
	return !c.AcceptedAt.IsZero() && c.Withdrawn == nil && c.Notice == notice
}

type pluginConsentFile struct {
	Version int                      `json:"version"`
	Plugins map[string]PluginConsent `json:"plugins"`
}

func (s *Store) consentPath(id string) string {
	return filepath.Join(s.MemberDir(id), PluginConsentFile)
}

// PluginConsents returns member id's answers by plugin. A missing file is
// no answers; one that cannot be read is an error, which callers take as
// "not accepted".
func (s *Store) PluginConsents(id string) (map[string]PluginConsent, error) {
	if s == nil {
		return nil, ErrUnreadable
	}
	raw, err := os.ReadFile(s.consentPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]PluginConsent{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read plugin consents: %w", err)
	}
	var f pluginConsentFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("plugin consents are not valid JSON: %w", err)
	}
	if f.Plugins == nil {
		f.Plugins = map[string]PluginConsent{}
	}
	return f.Plugins, nil
}

// AcceptPlugin records that member id accepted version notice for plugin,
// from the client they answered on. The caller has shown them the notice
// and serializes the member's answers.
func (s *Store) AcceptPlugin(id, plugin string, notice int, client string) error {
	return s.changeConsents(id, func(m map[string]PluginConsent, now time.Time) {
		m[plugin] = PluginConsent{Notice: notice, AcceptedAt: now, Client: client}
	})
}

// WithdrawPlugin records that member id took their yes back.
func (s *Store) WithdrawPlugin(id, plugin string) error {
	return s.changeConsents(id, func(m map[string]PluginConsent, now time.Time) {
		if c, ok := m[plugin]; ok && c.Withdrawn == nil {
			c.Withdrawn = &now
			m[plugin] = c
		}
	})
}

func (s *Store) changeConsents(id string, change func(map[string]PluginConsent, time.Time)) error {
	// Not for a member who is gone: a purge must not see its directory
	// come back.
	if _, err := s.Check(id); err != nil {
		return err
	}
	m, err := s.PluginConsents(id)
	if err != nil {
		return err
	}
	change(m, s.clock().UTC())
	raw, err := json.MarshalIndent(pluginConsentFile{Version: 1, Plugins: m}, "", "  ")
	if err != nil {
		return err
	}
	dir := s.MemberDir(id)
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return fmt.Errorf("save plugin consents: %w", err)
	}
	return writeFileAtomic(s.consentPath(id), raw)
}
