package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

// The skills the owner shares, as a member's turn has them
// (docs/household-features.md, "Skills"). They are the copies of
// members/shared-skills.json, never the skill's own files.

// memberSkillList is what m's prompt lists; nil while skills are off.
func (g *Gateway) memberSkillList(m members.Member) []principal.SkillInfo {
	if !m.SkillsOn() || g.skillsManager == nil || !g.skillsManager.IsEnabled() {
		return nil
	}
	list, err := g.members.SharedSkills()
	if err != nil {
		g.logger.Warn("members: shared skills not read, members have none", "component", "members", "error", err)
		return nil
	}
	var out []principal.SkillInfo
	for _, s := range list {
		out = append(out, principal.SkillInfo{Name: s.Name, Description: s.Description})
	}
	return out
}

type memberSkills struct {
	g *Gateway
	p principal.Principal
}

func (g *Gateway) skillsFor(p principal.Principal) types.SkillService {
	if m, err := g.memberFor(p); err != nil || len(g.memberSkillList(m)) == 0 {
		return nil
	}
	return memberSkills{g, p}
}

// Skill implements types.SkillService.
func (s memberSkills) Skill(_ context.Context, name string) (string, error) {
	list, err := s.g.members.SharedSkills()
	if err != nil {
		return "", errors.New("the skills could not be read right now")
	}
	var names []string
	for _, k := range list {
		if strings.EqualFold(k.Name, name) {
			return k.Text, nil
		}
		names = append(names, k.Name)
	}
	return "", fmt.Errorf("there is no skill of that name here. There is: %s", strings.Join(names, ", "))
}
