package trainer

import (
	"strings"
	"unicode"
)

// withoutName puts "the client" where a text has the client's name: whole,
// or any word of it, in capitals or not.
func withoutName(text, name string) string {
	var hidden [][]rune
	parts := strings.Fields(name)
	if len(parts) > 1 {
		hidden = append(hidden, []rune(strings.Join(parts, " ")))
	}
	for _, p := range parts {
		p = strings.TrimFunc(p, func(r rune) bool { return !inWord(r) })
		// An initial alone says nothing, and is a word in any text.
		if r := []rune(p); len(r) > 1 {
			hidden = append(hidden, r)
		}
	}
	if len(hidden) == 0 {
		return text
	}
	in := []rune(text)
	var out strings.Builder
next:
	for i := 0; i < len(in); {
		if i == 0 || !inWord(in[i-1]) {
			for _, h := range hidden {
				end := i + len(h)
				if end <= len(in) && strings.EqualFold(string(in[i:end]), string(h)) && (end == len(in) || !inWord(in[end])) {
					out.WriteString("the client")
					i = end
					continue next
				}
			}
		}
		out.WriteRune(in[i])
		i++
	}
	return out.String()
}

func inWord(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) }
