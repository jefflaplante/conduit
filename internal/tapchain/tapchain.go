// Package tapchain decides which saved chains a tap on a list row may run
// (gateway/list_actions_handlers.go).
//
// A tap runs a chain with no agent turn and nobody to ask, so the owner
// approves each chain once, and the approval is bound to what the chain
// does: the SHA-256 of its canonical content. A chain file that changes
// afterwards no longer matches and is refused until the owner approves it
// again. Approvals are rows in the gateway database, never files in the
// workspace, which the agent can write.
//
// An approval is given in two ways: by answering the prompt a home tile
// put raises in the owner's own live turn (display/list_chain_approval.go),
// or with `conduit chain approve`.
package tapchain

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"conduit/internal/chain"
	"conduit/internal/database"
)

// How an approval was given.
const (
	HowPrompt = "prompt"
	HowCLI    = "cli"
)

// Record is one approved chain.
type Record struct {
	Name       string
	SHA256     string
	ApprovedAt time.Time
	How        string
}

// Hash is the SHA-256 of c's canonical content, in hex: its name,
// description, variables and steps as the runner reads them. How the file
// is laid out (whitespace, the order of keys, fields the runner ignores)
// does not change it; anything a step does, does.
func Hash(c *chain.Chain) (string, error) {
	if c == nil {
		return "", errors.New("no chain")
	}
	// encoding/json writes struct fields in declaration order and map keys
	// sorted, so the bytes depend on the content alone.
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// Load reads the chain saved as name in dir and applies the checks that
// need no tool registry: the file is the one that carries that name, it
// has steps, and no step runs another chain (the chain that would run is
// not the one approved). It returns the chain and its hash.
func Load(dir, name string) (*chain.Chain, string, error) {
	if strings.TrimSpace(name) == "" {
		return nil, "", errors.New("no chain name")
	}
	c, err := chain.FindChain(dir, name)
	if err != nil {
		return nil, "", err
	}
	if c.Name != name {
		return nil, "", fmt.Errorf("the chain file found for %q is named %q", name, c.Name)
	}
	if len(c.Steps) == 0 {
		return nil, "", fmt.Errorf("chain %q has no steps", name)
	}
	for _, s := range c.Steps {
		if strings.EqualFold(s.ToolName, "Chain") {
			return nil, "", fmt.Errorf("step %q runs another chain", s.ID)
		}
	}
	sum, err := Hash(c)
	if err != nil {
		return nil, "", err
	}
	return c, sum, nil
}

// Step is one step of a chain as an approval prompt shows it.
type Step struct {
	ID     string
	Tool   string
	Params string // "name=value" pairs, sorted, bounded
	Cut    bool   // Params was shortened
}

// MaxStepText bounds one step's parameters in a prompt.
const MaxStepText = 400

// Steps describes c's steps for the owner, in file order.
func Steps(c *chain.Chain) []Step {
	out := make([]Step, 0, len(c.Steps))
	for _, s := range c.Steps {
		keys := make([]string, 0, len(s.Params))
		for k := range s.Params {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			v, err := json.Marshal(s.Params[k])
			if err != nil {
				v = []byte(`"?"`)
			}
			parts = append(parts, k+"="+string(v))
		}
		text := strings.Join(parts, " ")
		if text == "" {
			text = "(no parameters)"
		}
		st := Step{ID: s.ID, Tool: s.ToolName, Params: text}
		if r := []rune(text); len(r) > MaxStepText {
			st.Params, st.Cut = string(r[:MaxStepText]), true
		}
		out = append(out, st)
	}
	return out
}

// Line is s on one line: "id: Tool params", saying so when it was cut.
func (s Step) Line() string {
	line := s.Tool + " " + s.Params
	if s.ID != "" {
		line = s.ID + ": " + line
	}
	if s.Cut {
		line += " … (cut: run `conduit chain show` for all of it)"
	}
	return line
}

// Lookup returns the approval of name, or false.
func Lookup(db *sql.DB, name string) (Record, bool, error) {
	if db == nil {
		return Record{}, false, errors.New("no database")
	}
	var r Record
	var at string
	err := db.QueryRow(`SELECT name, sha256, approved_at, how FROM tap_chain_approvals WHERE name = ?`, name).
		Scan(&r.Name, &r.SHA256, &at, &r.How)
	if errors.Is(err, sql.ErrNoRows) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, err
	}
	r.ApprovedAt, _ = database.ParseStoredTime(at)
	return r, true, nil
}

// Approve records that the owner approved name with content hash sum,
// replacing an earlier approval of that name.
func Approve(db *sql.DB, name, sum, how string, now time.Time) error {
	if db == nil {
		return errors.New("no database")
	}
	if name == "" || len(sum) != sha256.Size*2 {
		return errors.New("an approval needs a chain name and its content hash")
	}
	if how != HowPrompt && how != HowCLI {
		return fmt.Errorf("unknown way of approving: %q", how)
	}
	_, err := db.Exec(`INSERT INTO tap_chain_approvals (name, sha256, approved_at, how) VALUES (?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET sha256 = excluded.sha256, approved_at = excluded.approved_at, how = excluded.how`,
		name, sum, database.FormatStoredTime(now), how)
	return err
}

// Revoke removes the approval of name and reports whether there was one.
func Revoke(db *sql.DB, name string) (bool, error) {
	if db == nil {
		return false, errors.New("no database")
	}
	res, err := db.Exec(`DELETE FROM tap_chain_approvals WHERE name = ?`, name)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// List returns every approval, by name.
func List(db *sql.DB) ([]Record, error) {
	if db == nil {
		return nil, errors.New("no database")
	}
	rows, err := db.Query(`SELECT name, sha256, approved_at, how FROM tap_chain_approvals ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Record
	for rows.Next() {
		var r Record
		var at string
		if err := rows.Scan(&r.Name, &r.SHA256, &at, &r.How); err != nil {
			return nil, err
		}
		r.ApprovedAt, _ = database.ParseStoredTime(at)
		out = append(out, r)
	}
	return out, rows.Err()
}

// Verdict is whether a tap may run a chain right now.
type Verdict struct {
	// Reason is empty when the chain may run; otherwise it says why not,
	// in words for the agent and the log.
	Reason string
	// NeedsApproval: the chain loads and the only thing missing is the
	// owner's approval of its current content (none yet, or the file has
	// changed since).
	NeedsApproval bool
	// Changed: an approval exists for other content.
	Changed bool
	Chain   *chain.Chain
	SHA256  string
}

// Check is the one gate: a tap may run the chain saved as name in dir only
// if it loads, passes validate (the caller's checks that need the tool
// registry; nil for none) and an approval exists whose hash is the hash of
// the file as it is now.
func Check(db *sql.DB, dir, name string, validate func(*chain.Chain) error) Verdict {
	c, sum, err := Load(dir, name)
	if err == nil && validate != nil {
		err = validate(c)
	}
	if err != nil {
		return Verdict{Reason: fmt.Sprintf("it cannot be loaded (%v)", err)}
	}
	v := Verdict{Chain: c, SHA256: sum}
	rec, ok, err := Lookup(db, name)
	switch {
	case err != nil:
		v.Reason = fmt.Sprintf("its approval cannot be read (%v)", err)
	case !ok:
		v.Reason, v.NeedsApproval = "the owner has not approved it", true
	case rec.SHA256 != sum:
		v.Reason, v.NeedsApproval, v.Changed = "its file has changed since the owner approved it", true, true
	}
	return v
}
