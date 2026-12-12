package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
)

// lintNode is a JSON value of the config file with the line it is on, the
// positional view `conduit config lint` needs (encoding/json keeps neither
// lines nor duplicate keys).
type lintNode struct {
	kind  lintKind
	line  int
	keys  []lintKey   // object members, in source order, duplicates included
	items []*lintNode // array elements
	str   string      // string value; "true" for the boolean true
}

type lintKey struct {
	name string
	line int
	val  *lintNode
}

type lintKind int

const (
	lintNull lintKind = iota
	lintBool
	lintNumber
	lintString
	lintObject
	lintArray
)

func (k lintKind) String() string {
	return [...]string{"null", "a boolean", "a number", "a string", "an object", "an array"}[k]
}

// parseLintTree reads raw, which must already be valid JSON.
func parseLintTree(raw []byte) (*lintNode, error) {
	var nl []int
	for i, c := range raw {
		if c == '\n' {
			nl = append(nl, i)
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	// The decoder's offset is just past the token it returned.
	line := func() int {
		off := int(dec.InputOffset())
		return 1 + sort.SearchInts(nl, off)
	}
	var read func(depth int) (*lintNode, error)
	read = func(depth int) (*lintNode, error) {
		if depth > maxDocDepth {
			return nil, fmt.Errorf("nesting too deep")
		}
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		n := &lintNode{line: line()}
		switch v := tok.(type) {
		case nil:
			n.kind = lintNull
		case bool:
			n.kind = lintBool
			if v {
				n.str = "true"
			}
		case json.Number:
			n.kind = lintNumber
		case string:
			n.kind, n.str = lintString, v
		case json.Delim:
			switch v {
			case '{':
				n.kind = lintObject
				for dec.More() {
					kt, err := dec.Token()
					if err != nil {
						return nil, err
					}
					name, _ := kt.(string)
					kl := line()
					val, err := read(depth + 1)
					if err != nil {
						return nil, err
					}
					n.keys = append(n.keys, lintKey{name: name, line: kl, val: val})
				}
			case '[':
				n.kind = lintArray
				for dec.More() {
					val, err := read(depth + 1)
					if err != nil {
						return nil, err
					}
					n.items = append(n.items, val)
				}
			}
			if _, err := dec.Token(); err != nil { // closing delimiter
				return nil, err
			}
		}
		return n, nil
	}
	return read(0)
}
