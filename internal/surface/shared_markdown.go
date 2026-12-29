package surface

import (
	"regexp"
	"strings"
)

var (
	mdComment = regexp.MustCompile(`(?s)<!--.*?(-->|$)`)
	mdTag     = regexp.MustCompile(`<[/!?a-zA-Z](?:"[^"]*"|'[^']*'|[^'">])*>`)
	mdRefDef  = regexp.MustCompile(`(?m)^[ \t>]*\[[^\]\n]+\]:.*(\n[ \t]+["'(<h].*)?$`)
)

// plainMarkdown is markdown without what it does not draw: the addresses
// and titles of links and pictures (their words stay), link definitions,
// HTML tags and comments. Where the end of an address cannot be found, the
// rest of the paragraph goes with it.
func plainMarkdown(s string) string {
	s = mdComment.ReplaceAllString(s, "")
	s = mdRefDef.ReplaceAllString(s, "")
	var b strings.Builder
	for {
		i := strings.Index(s, "](")
		if i < 0 {
			break
		}
		b.WriteString(s[:i+1])
		s = s[i+1+mdTargetLen(s[i+1:]):]
	}
	b.WriteString(s)
	return mdTag.ReplaceAllString(b.String(), "")
}

// mdTargetLen is the length of the link target s starts with, brackets
// included: "(address)", "(<address>)" or "(address "title")".
func mdTargetLen(s string) int {
	para := len(s)
	if i := strings.Index(s, "\n\n"); i >= 0 {
		para = i
	}
	depth, quote := 0, byte(0)
	for i := 0; i < para; i++ {
		c := s[i]
		switch {
		case c == '\\':
			i++
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '<' && i == 1:
			quote = '>'
		case (c == '"' || c == '\'') && (s[i-1] == ' ' || s[i-1] == '\n' || s[i-1] == '\t'):
			quote = c
		case c == '(':
			depth++
		case c == ')':
			if depth--; depth == 0 {
				return i + 1
			}
		}
	}
	return para
}
