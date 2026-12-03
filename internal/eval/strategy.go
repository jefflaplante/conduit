package eval

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// Strategy (bd-18u P2): the declarative contract an optimization loop runs
// under. A strategy file says what "better" means (objective), what may be
// mutated (the mutation axis — a single text asset), how far a candidate may
// drift per case before it is thrown out (thresholds), and when a candidate is
// kept (keep_rule).
//
// File format: markdown with YAML frontmatter, the same convention as corpus
// case files, so a strategy reads on its own:
//
//	---
//	objective: "Raise triage quality without loosening the deny gate"
//	thresholds:
//	  max_score_drop: 0.05
//	max_iterations: 5
//	mutation:
//	  axis: prompts/triage-fragment.txt
//	  candidate: prompts/triage-fragment.v2.txt
//	keep_rule: only-if-strictly-better
//	---
//	# Strategy prose (ignored by the parser)
//
// Paths in the mutation block are relative to the strategy file's own
// directory (resolved by ResolveStrategyPaths), never absolute and never
// escaping that directory: a strategy must not point the mutator at arbitrary
// files.
//
// Parsing is minimal and total: every field is validated, unknown fields are
// rejected (a typo'd key must not silently take the default), and a value of
// the wrong type is an error naming the field. The parser walks the yaml.Node
// tree and checks each field by name rather than decoding into the struct:
// yaml.v3's struct decoder silently drops several mismatch shapes (a float
// into *int, a scalar into a nested struct), and "silently drops" is the
// opposite of total.
type Strategy struct {
	// Objective is the human-readable statement of what the loop optimizes.
	// Required. Informational — reported by the loop, never interpreted.
	Objective string `yaml:"objective" json:"objective"`
	// Thresholds bounds per-case drift a candidate may show and still be
	// considered.
	Thresholds StrategyThresholds `yaml:"thresholds" json:"thresholds"`
	// MaxIterations is the iteration budget. Defaults to
	// DefaultMaxIterations when the field is absent; must be an integer >= 1
	// when present (an explicit 0 is rejected, not defaulted). P2 executes
	// exactly one iteration (--one-iteration); the budget is parsed and
	// validated now so the file format does not change when multi-iteration
	// mode lands.
	MaxIterations int `yaml:"max_iterations" json:"max_iterations"`
	// Mutation names the text asset under mutation and, optionally, the
	// candidate to try.
	Mutation StrategyMutation `yaml:"mutation" json:"mutation"`
	// KeepRule decides when a candidate is kept. Only KeepRuleStrictlyBetter
	// is supported.
	KeepRule string `yaml:"keep_rule" json:"keep_rule"`
}

// StrategyThresholds bounds how far a candidate may drift.
type StrategyThresholds struct {
	// MaxScoreDrop is the absolute per-case goal-score drop a candidate may
	// show without being rejected (fed to RegressionOptions.ScoreDrop). Must
	// be in [0, 1]. A parsed Strategy is fully resolved: an absent field
	// parses as DefaultScoreDrop, so callers never handle a sentinel.
	MaxScoreDrop float64 `yaml:"max_score_drop" json:"max_score_drop"`
}

// StrategyMutation names the text asset the loop mutates.
type StrategyMutation struct {
	// Axis is the path to the mutation target: a single text-asset file (a
	// prompt fragment, or a corpus case file). Required. Relative to the
	// strategy file's directory.
	Axis string `yaml:"axis" json:"axis"`
	// Candidate is the path to the replacement text to try. Optional at
	// parse time (a caller may supply candidates programmatically); the CLI
	// requires it. Relative to the strategy file's directory.
	Candidate string `yaml:"candidate" json:"candidate"`
}

// KeepRuleStrictlyBetter is the only supported keep rule: a candidate is kept
// only if it has no blocking regression issues AND its overall score is
// strictly greater than the baseline's. A tie is a reject.
const KeepRuleStrictlyBetter = "only-if-strictly-better"

// DefaultMaxIterations is the iteration budget when a strategy omits it.
const DefaultMaxIterations = 3

// RegressionOptions maps the strategy thresholds onto the regression checker's
// options — the one place the strategy vocabulary meets the checker's.
func (s Strategy) RegressionOptions() RegressionOptions {
	return RegressionOptions{ScoreDrop: s.Thresholds.MaxScoreDrop}
}

// ParseStrategyFile reads and parses a strategy file. Content errors are
// decorated with the path so a CI log points at the offending file.
func ParseStrategyFile(path string) (*Strategy, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s, err := ParseStrategy(string(data))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

// ParseStrategy parses strategy file content: YAML frontmatter, then an
// ignored markdown body. Total — returns (nil, err) or (&Strategy{}, nil).
func ParseStrategy(content string) (*Strategy, error) {
	frontmatter, _, err := splitStrategyFrontmatter(content)
	if err != nil {
		return nil, err
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(frontmatter), &doc); err != nil {
		return nil, fmt.Errorf("strategy frontmatter: %w", err)
	}
	m := mappingOf(&doc)
	if m == nil {
		// Empty or non-mapping frontmatter: no required field can be
		// present, so report the first one.
		return nil, fmt.Errorf("strategy objective is required")
	}
	s := &Strategy{
		MaxIterations: DefaultMaxIterations,
		Thresholds:    StrategyThresholds{MaxScoreDrop: DefaultScoreDrop},
	}
	if err := s.decode(m); err != nil {
		return nil, err
	}
	if err := s.validate(); err != nil {
		return nil, err
	}
	return s, nil
}

// splitStrategyFrontmatter separates leading YAML frontmatter from the body
// with strategy-flavored error text (splitFrontmatter is shared with the
// corpus loader and speaks in terms of case files).
func splitStrategyFrontmatter(content string) (string, string, error) {
	fm, body, err := splitFrontmatter(content)
	if err != nil {
		switch {
		case strings.Contains(err.Error(), "must start with"):
			return "", "", fmt.Errorf("strategy file must start with --- frontmatter")
		case strings.Contains(err.Error(), "not closed"):
			return "", "", fmt.Errorf("strategy frontmatter not closed with ---")
		}
		return "", "", err
	}
	return fm, body, nil
}

// mappingOf returns the root mapping node of a document, or nil when the
// document is empty or its root is not a mapping.
func mappingOf(doc *yaml.Node) *yaml.Node {
	if doc == nil || doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil
	}
	return root
}

// checkDuplicateKeys rejects a mapping that declares the same key twice.
// Last-one-wins would let a stray duplicated block silently override an
// earlier value; a duplicate is always a mistake worth a round trip.
func checkDuplicateKeys(m *yaml.Node, field string) error {
	seen := make(map[string]bool, len(m.Content)/2)
	for i := 0; i+1 < len(m.Content); i += 2 {
		k := m.Content[i].Value
		if seen[k] {
			if field == "" {
				return fmt.Errorf("frontmatter: field %s is declared more than once", k)
			}
			return fmt.Errorf("frontmatter: field %s.%s is declared more than once", field, k)
		}
		seen[k] = true
	}
	return nil
}

// decode fills the Strategy from a mapping node. Every key must be known,
// declared once, and every value must have the expected node kind and tag.
func (s *Strategy) decode(m *yaml.Node) error {
	if err := checkDuplicateKeys(m, ""); err != nil {
		return err
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		key, val := m.Content[i], m.Content[i+1]
		switch key.Value {
		case "objective":
			v, err := scalarString(val, "objective")
			if err != nil {
				return err
			}
			s.Objective = v
		case "max_iterations":
			v, err := scalarInt(val, "max_iterations")
			if err != nil {
				return err
			}
			s.MaxIterations = v
		case "keep_rule":
			v, err := scalarString(val, "keep_rule")
			if err != nil {
				return err
			}
			s.KeepRule = v
		case "thresholds":
			mm, err := nestedMapping(val, "thresholds")
			if err != nil {
				return err
			}
			if err := s.decodeThresholds(mm); err != nil {
				return err
			}
		case "mutation":
			mm, err := nestedMapping(val, "mutation")
			if err != nil {
				return err
			}
			if err := s.decodeMutation(mm); err != nil {
				return err
			}
		default:
			return fmt.Errorf("strategy field %s not found (supported: objective, thresholds, max_iterations, mutation, keep_rule)", key.Value)
		}
	}
	return nil
}

// decodeThresholds decodes the thresholds block.
func (s *Strategy) decodeThresholds(m *yaml.Node) error {
	if err := checkDuplicateKeys(m, "thresholds"); err != nil {
		return err
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		key, val := m.Content[i], m.Content[i+1]
		switch key.Value {
		case "max_score_drop":
			v, err := scalarFloat(val, "thresholds.max_score_drop")
			if err != nil {
				return err
			}
			s.Thresholds.MaxScoreDrop = v
		default:
			return fmt.Errorf("strategy field thresholds.%s not found", key.Value)
		}
	}
	return nil
}

// decodeMutation decodes the mutation block.
func (s *Strategy) decodeMutation(m *yaml.Node) error {
	if err := checkDuplicateKeys(m, "mutation"); err != nil {
		return err
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		key, val := m.Content[i], m.Content[i+1]
		switch key.Value {
		case "axis":
			v, err := scalarString(val, "mutation.axis")
			if err != nil {
				return err
			}
			s.Mutation.Axis = v
		case "candidate":
			v, err := scalarString(val, "mutation.candidate")
			if err != nil {
				return err
			}
			s.Mutation.Candidate = v
		default:
			return fmt.Errorf("strategy field mutation.%s not found", key.Value)
		}
	}
	return nil
}

// nestedMapping requires a mapping node.
func nestedMapping(val *yaml.Node, field string) (*yaml.Node, error) {
	if val.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("strategy field %s must be a mapping, got %s", field, describeNode(val))
	}
	return val, nil
}

// scalarString requires a non-null scalar node and returns its value.
func scalarString(val *yaml.Node, field string) (string, error) {
	if val.Kind != yaml.ScalarNode || val.Tag == "!!null" {
		return "", fmt.Errorf("strategy field %s must be a string, got %s", field, describeNode(val))
	}
	return val.Value, nil
}

// scalarInt requires an integer-tagged scalar node. ParseInt with base 0
// accepts every literal form yaml.v3 tags !!int (0x10, 0o7, +3).
func scalarInt(val *yaml.Node, field string) (int, error) {
	if val.Kind != yaml.ScalarNode || val.Tag != "!!int" {
		return 0, fmt.Errorf("strategy field %s must be an integer, got %s", field, describeNode(val))
	}
	n, err := strconv.ParseInt(val.Value, 0, 64)
	if err != nil {
		return 0, fmt.Errorf("strategy field %s must be an integer, got %s", field, describeNode(val))
	}
	return int(n), nil
}

// scalarFloat requires a finite numeric scalar node (int or float tag).
func scalarFloat(val *yaml.Node, field string) (float64, error) {
	if val.Kind != yaml.ScalarNode || (val.Tag != "!!float" && val.Tag != "!!int") {
		return 0, fmt.Errorf("strategy field %s must be a number, got %s", field, describeNode(val))
	}
	f, err := strconv.ParseFloat(val.Value, 64)
	if err != nil {
		return 0, fmt.Errorf("strategy field %s must be a number, got %s", field, describeNode(val))
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("strategy field %s must be a finite number, got %s", field, describeNode(val))
	}
	return f, nil
}

// describeNode renders a node for an error message.
func describeNode(val *yaml.Node) string {
	switch val.Kind {
	case yaml.ScalarNode:
		if val.Value == "" {
			return "an empty value"
		}
		return fmt.Sprintf("%q", val.Value)
	case yaml.MappingNode:
		return "a mapping"
	case yaml.SequenceNode:
		return "a list"
	default:
		return "nothing"
	}
}

// validate enforces the required-field invariants and ranges. Runs after
// decode, so type errors have already been ruled out.
func (s *Strategy) validate() error {
	if strings.TrimSpace(s.Objective) == "" {
		return fmt.Errorf("strategy objective is required")
	}
	if strings.TrimSpace(s.Mutation.Axis) == "" {
		return fmt.Errorf("strategy mutation axis is required")
	}
	if err := validateStrategyPath(s.Mutation.Axis); err != nil {
		return fmt.Errorf("strategy mutation axis %q %w", s.Mutation.Axis, err)
	}
	if s.Mutation.Candidate != "" {
		if err := validateStrategyPath(s.Mutation.Candidate); err != nil {
			return fmt.Errorf("strategy mutation candidate %q %w", s.Mutation.Candidate, err)
		}
	}
	if strings.TrimSpace(s.KeepRule) == "" {
		return fmt.Errorf("strategy keep_rule is required")
	}
	if s.KeepRule != KeepRuleStrictlyBetter {
		return fmt.Errorf("unsupported keep_rule %q (supported: %s)", s.KeepRule, KeepRuleStrictlyBetter)
	}
	if s.MaxIterations < 1 {
		return fmt.Errorf("strategy max_iterations must be >= 1, got %d", s.MaxIterations)
	}
	if d := s.Thresholds.MaxScoreDrop; d < 0 || d > 1 {
		return fmt.Errorf("strategy thresholds.max_score_drop must be in [0, 1], got %v", d)
	}
	return nil
}

// validateStrategyPath rejects absolute paths and any path containing a
// parent-reference element, so a strategy cannot point outside its directory.
func validateStrategyPath(p string) error {
	if filepath.IsAbs(p) {
		return fmt.Errorf("must be a relative path")
	}
	for _, elem := range strings.FieldsFunc(filepath.ToSlash(p), func(r rune) bool { return r == '/' }) {
		if elem == ".." {
			return fmt.Errorf("must not contain %q", "..")
		}
	}
	return nil
}

// strategyResolvePath resolves a strategy-relative path against dir (the
// strategy file's directory) and returns a clean absolute path. It refuses
// empty inputs, absolute inputs, paths that escape dir, and a path that
// resolves to dir itself (the directory is not a file the loop can mutate).
func strategyResolvePath(dir, rel string) (string, error) {
	if strings.TrimSpace(rel) == "" {
		return "", fmt.Errorf("path is empty")
	}
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("path %q must be relative to the strategy file", rel)
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	resolved := filepath.Clean(filepath.Join(absDir, rel))
	if resolved == absDir || !strings.HasPrefix(resolved, absDir+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q resolves outside the strategy directory", rel)
	}
	return resolved, nil
}

// ResolveStrategyPaths resolves the strategy's mutation paths against the
// directory of the strategy file at strategyPath, returning the absolute
// axis and candidate paths. Candidate is empty when the strategy omits it.
func ResolveStrategyPaths(strategyPath string, s *Strategy) (axis, candidate string, err error) {
	if s == nil {
		return "", "", fmt.Errorf("strategy is nil")
	}
	dir := filepath.Dir(strategyPath)
	if axis, err = strategyResolvePath(dir, s.Mutation.Axis); err != nil {
		return "", "", fmt.Errorf("mutation axis: %w", err)
	}
	if s.Mutation.Candidate == "" {
		return axis, "", nil
	}
	if candidate, err = strategyResolvePath(dir, s.Mutation.Candidate); err != nil {
		return "", "", fmt.Errorf("mutation candidate: %w", err)
	}
	return axis, candidate, nil
}
