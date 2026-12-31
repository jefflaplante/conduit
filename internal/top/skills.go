package top

import "time"

// Skill is a directory with a SKILL.md that the agent's skills are read
// from (docs/top.md, "Skills").
type Skill struct {
	// ID is the directory, absolute.
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// Root is the search path it is in.
	Root    string     `json:"root,omitempty"`
	Actions []string   `json:"actions,omitempty"`
	Scripts int        `json:"scripts,omitempty"`
	Tools   []string   `json:"tools,omitempty"`
	Size    int64      `json:"size"`
	Changed *time.Time `json:"changed,omitempty"`
	// Problem is why the agent does not have it, or not as it stands.
	Problem string `json:"problem,omitempty"`
	// Gone: the directory is not there any more, a copy is still shared.
	Gone bool `json:"gone,omitempty"`
	// Shared is when household members were given the copy they have;
	// Older says that the file has changed since.
	Shared *time.Time `json:"shared,omitempty"`
	Older  bool       `json:"older,omitempty"`
	// Text comes with a read, Rev names it. Conflict: nothing was changed,
	// the file is not at the Rev the request named; Rev is what it is at.
	Text     string `json:"text,omitempty"`
	Rev      string `json:"rev,omitempty"`
	Conflict bool   `json:"conflict,omitempty"`
	// Note says what came of a change.
	Note string `json:"note,omitempty"`
	// Fields are the form for a new one.
	Fields []AIField `json:"fields,omitempty"`
}

// What a SkillRequest asks for, besides EditList, EditGet, EditSave,
// EditNew (the empty form) and EditRemove.
const (
	SkillCreate  = "create"
	SkillShare   = "share"
	SkillUnshare = "unshare"
)

// SkillRequest asks for one thing about the skills.
type SkillRequest struct {
	Action string            `json:"action"`
	ID     string            `json:"id,omitempty"`
	Text   string            `json:"text,omitempty"`
	Rev    string            `json:"rev,omitempty"`
	Values map[string]string `json:"values,omitempty"` // of a new one, by field
}

// Changes reports whether r asks for a change.
func (r SkillRequest) Changes() bool {
	return r.Action != EditList && r.Action != EditGet && r.Action != EditNew
}
