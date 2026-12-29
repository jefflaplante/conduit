package members

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// A member's own memory switches, members/<id>/memory-settings.json. Only
// the member changes them, with /reflection in their own chat; what the
// owner decides for them is Limits in the registry.

// MemorySettingsFile is the file's name inside a member's directory.
const MemorySettingsFile = "memory-settings.json"

type memorySettings struct {
	Version       int  `json:"version"`
	ReflectionOff bool `json:"reflection_off"`
}

// ReflectionOn reports whether member id lets the assistant keep notes of
// its own about their conversations: yes until they turn it off. A file
// that cannot be read counts as off.
func (s *Store) ReflectionOn(id string) bool {
	if s == nil {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(s.MemberDir(id), MemorySettingsFile))
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	var f memorySettings
	return err == nil && json.Unmarshal(raw, &f) == nil && !f.ReflectionOff
}

// SetReflection records member id's choice.
func (s *Store) SetReflection(id string, on bool) error {
	// Not for a member who is gone: a purge must not see its directory
	// come back.
	if _, err := s.Check(id); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(memorySettings{Version: 1, ReflectionOff: !on}, "", "  ")
	if err != nil {
		return err
	}
	dir := s.MemberDir(id)
	if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return fmt.Errorf("save memory settings: %w", err)
	}
	return writeFileAtomic(filepath.Join(dir, MemorySettingsFile), raw)
}
