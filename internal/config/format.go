package config

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// FormatIndent is the indent unit of a formatted config file.
const FormatIndent = "  "

// FormatDocument returns the canonical layout of a config file: two-space
// indent, one key or array element per line, one trailing newline
// (`conduit config fmt`). It works on the file's text, never on the parsed
// Config (which holds expanded ${ENV_VAR} secrets and drops unknown keys),
// so key order, number spelling, string escapes, ${ENV_VAR} references and
// unknown keys all come back byte for byte; only whitespace between tokens
// changes. Invalid JSON is refused with its line and column.
func FormatDocument(raw []byte) ([]byte, error) {
	if err := checkSyntax(raw); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if err := json.Indent(&b, bytes.TrimSpace(raw), "", FormatIndent); err != nil {
		return nil, err
	}
	b.WriteByte('\n')
	return b.Bytes(), nil
}

// SyntaxError is a JSON syntax error with its position in the file.
type SyntaxError struct {
	Line, Column int
	Msg          string
}

func (e *SyntaxError) Error() string {
	return fmt.Sprintf("line %d, column %d: %s", e.Line, e.Column, e.Msg)
}

// checkSyntax reports the first JSON syntax error of raw as a *SyntaxError.
func checkSyntax(raw []byte) error {
	var v any
	err := json.Unmarshal(raw, &v)
	if err == nil {
		return nil
	}
	se, ok := err.(*json.SyntaxError)
	if !ok {
		return err
	}
	off := int(se.Offset)
	if off > len(raw) {
		off = len(raw)
	}
	// Offset counts the bytes read, so it is one past the offending byte.
	if off > 0 && off <= len(raw) && len(bytes.TrimSpace(raw)) > 0 {
		off--
	}
	line := 1 + bytes.Count(raw[:off], []byte("\n"))
	col := off - bytes.LastIndexByte(raw[:off], '\n')
	return &SyntaxError{Line: line, Column: col, Msg: se.Error()}
}
