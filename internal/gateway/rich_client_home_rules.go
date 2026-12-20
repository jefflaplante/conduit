package gateway

import (
	"errors"
	"fmt"
	"time"

	"conduit/internal/surface"
)

// Home rules (surface/home_rules.go) in gateway.db: table home_rules
// (migration 32), one row per rule, in list order by pos. The list is
// small (surface.MaxHomeRules), so a save rewrites it in one transaction.

// LoadHomeRules returns the saved rules in order. A row that cannot be
// read or no longer checks out is left out and reported; the others load.
func (s homeStore) LoadHomeRules() ([]surface.HomeRule, error) {
	db := s.db()
	if db == nil {
		return nil, errors.New("the gateway database is not open")
	}
	rows, err := db.Query(`SELECT id, match, "set" FROM home_rules ORDER BY pos, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []surface.HomeRule
	for rows.Next() {
		var id, match, set string
		if err := rows.Scan(&id, &match, &set); err != nil {
			return nil, err
		}
		r, err := surface.DecodeHomeRule(id, match, set)
		if err != nil {
			s.warnf("a saved home rule could not be used and was left out", "rule", id, "error", err)
			continue
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SaveHomeRules rewrites the rule list.
func (s homeStore) SaveHomeRules(rules []surface.HomeRule) error {
	db := s.db()
	if db == nil {
		return errors.New("the gateway database is not open")
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM home_rules`); err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	for i, r := range rules {
		match, set, err := surface.EncodeHomeRule(r)
		if err != nil {
			return fmt.Errorf("rule %s: %w", r.ID, err)
		}
		if _, err := tx.Exec(`INSERT INTO home_rules (id, pos, match, "set", updated_at) VALUES (?, ?, ?, ?, ?)`, r.ID, i, match, set, now); err != nil {
			return fmt.Errorf("rule %s: %w", r.ID, err)
		}
	}
	return tx.Commit()
}
