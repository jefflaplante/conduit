package members

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// The skills the owner shares with the household, members/shared-skills.json.
// An entry is a copy of the instructions as the owner saw them: a skill's
// directory is the agent's to write in too, and what it writes there must
// not reach a member's prompt before the owner has looked at it.

// SharedSkillsFile is the file's name in the members directory.
const SharedSkillsFile = "shared-skills.json"

// Bounds on what is shared.
const (
	MaxSharedSkills     = 40
	MaxSharedSkillBytes = 48 << 10
	maxSharedSkillsFile = 8 << 20
)

// SharedSkill is one of them.
type SharedSkill struct {
	// Dir is the skill's directory, which tells it apart.
	Dir         string `json:"dir"`
	Name        string `json:"name"`
	Description string `json:"description"`
	// Text is the instructions without the header; Rev names the file
	// they were taken from.
	Text string    `json:"text"`
	Rev  string    `json:"rev"`
	At   time.Time `json:"at"`
}

// SkillsOn reports whether m gets the shared skills: everyone but a guest.
func (m Member) SkillsOn() bool { return m.Kind != KindGuest }

// SharedSkills returns the shared skills by name. The file is read once:
// nothing but the running gateway writes it.
func (s *Store) SharedSkills() ([]SharedSkill, error) {
	if s == nil {
		return nil, nil
	}
	s.skillsMu.Lock()
	defer s.skillsMu.Unlock()
	return s.sharedSkillsLocked()
}

func (s *Store) sharedSkillsLocked() ([]SharedSkill, error) {
	if s.skillsRead {
		return s.skills, nil
	}
	path := filepath.Join(s.Root(), SharedSkillsFile)
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		s.skillsRead = true
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read shared skills: %w", err)
	}
	if !st.Mode().IsRegular() || st.Size() > maxSharedSkillsFile {
		return nil, errors.New("read shared skills: not a regular file of a sensible size")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read shared skills: %w", err)
	}
	var list []SharedSkill
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("shared skills are not valid JSON: %w", err)
	}
	s.skills, s.skillsRead = list, true
	return list, nil
}

// ShareSkill shares k, in place of what was shared from its directory.
func (s *Store) ShareSkill(k SharedSkill) error {
	if len(k.Text) > MaxSharedSkillBytes {
		return fmt.Errorf("a shared skill holds at most %d KiB", MaxSharedSkillBytes>>10)
	}
	return s.changeSkills(func(old []SharedSkill) ([]SharedSkill, error) {
		out := []SharedSkill{k}
		for _, o := range old {
			if o.Dir == k.Dir {
				continue
			}
			if strings.EqualFold(o.Name, k.Name) {
				return nil, fmt.Errorf("another skill named %s is shared already", k.Name)
			}
			out = append(out, o)
		}
		if len(out) > MaxSharedSkills {
			return nil, fmt.Errorf("at most %d skills can be shared", MaxSharedSkills)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
		return out, nil
	})
}

// UnshareSkill stops sharing what was shared from dir.
func (s *Store) UnshareSkill(dir string) error {
	return s.changeSkills(func(old []SharedSkill) ([]SharedSkill, error) {
		var out []SharedSkill
		for _, o := range old {
			if o.Dir != dir {
				out = append(out, o)
			}
		}
		return out, nil
	})
}

func (s *Store) changeSkills(change func([]SharedSkill) ([]SharedSkill, error)) error {
	if s == nil {
		return errors.New("this gateway keeps no members")
	}
	s.skillsMu.Lock()
	defer s.skillsMu.Unlock()
	old, err := s.sharedSkillsLocked()
	if err != nil {
		return err
	}
	next, err := change(old)
	if err != nil {
		return err
	}
	if len(old) == 0 && len(next) == 0 {
		return nil
	}
	raw, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.Root(), 0o700); err != nil {
		return fmt.Errorf("save shared skills: %w", err)
	}
	if err := writeFileAtomic(filepath.Join(s.Root(), SharedSkillsFile), raw); err != nil {
		return fmt.Errorf("save shared skills: %w", err)
	}
	s.skills = next
	return nil
}
