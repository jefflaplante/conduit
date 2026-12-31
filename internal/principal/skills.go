package principal

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
)

// SkillInfo is a skill the owner shares with the household, as a member's
// prompt lists it.
type SkillInfo struct{ Name, Description string }

type skillsKey struct{}

type sharedSkills struct {
	id   string
	list []SkillInfo
}

// WithSkills records the skills the member on ctx (set it first, With) may
// read. Bound to the principal like the memory and home switches.
func WithSkills(ctx context.Context, list []SkillInfo) context.Context {
	p, _ := From(ctx)
	return context.WithValue(ctx, skillsKey{}, sharedSkills{p.ID, list})
}

// SkillsFor returns the skills shared with member p in ctx.
func SkillsFor(ctx context.Context, p Principal) []SkillInfo {
	if ctx == nil || !p.IsMember() {
		return nil
	}
	if s, _ := ctx.Value(skillsKey{}).(sharedSkills); s.id == p.ID {
		return s.list
	}
	return nil
}

// SkillsKey tells prompts that list different skills apart; "" without any.
func SkillsKey(ctx context.Context, p Principal) string {
	list := SkillsFor(ctx, p)
	if len(list) == 0 {
		return ""
	}
	h := sha256.New()
	for _, s := range list {
		_, _ = io.WriteString(h, s.Name+"\x00"+s.Description+"\x00")
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}
