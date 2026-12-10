// Package textfold folds look-alike text for security checks (multi-user
// phase 3 review, M2). Text other people wrote (web pages, shared notes,
// relayed messages) can spell a marker the agent relies on, such as the
// untrusted-content envelope's closing line, with characters that look
// the same but compare differently: a no-break or ideographic space, a
// zero-width or bidi format character, fullwidth letters and brackets.
// Fold maps those to what they look like, so a check runs on what a
// reader sees, and reports where each folded byte came from, so the
// caller can change the original text at that place only.
//
// The fold is deliberately small and explicit (no Unicode normalization
// tables): every Zs space becomes ' ', every Cf format character is
// dropped, fullwidth ASCII (U+FF01-U+FF5E) becomes ASCII, and a few
// bracket look-alikes become '[' or ']'. It is stdlib only.
package textfold

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// leftBrackets and rightBrackets are look-alikes of '[' and ']' beyond the
// fullwidth forms.
var (
	leftBrackets  = map[rune]bool{'⟦': true, '【': true, '〔': true, '〖': true, '〘': true, '〚': true, '﹝': true, '⁅': true, '❲': true}
	rightBrackets = map[rune]bool{'⟧': true, '】': true, '〕': true, '〗': true, '〙': true, '〛': true, '﹞': true, '⁆': true, '❳': true}
)

// FoldRune returns what r looks like for marker checks, or -1 when it is
// invisible (a format character).
func FoldRune(r rune) rune {
	switch {
	case unicode.Is(unicode.Cf, r):
		return -1
	case unicode.Is(unicode.Zs, r):
		return ' '
	case r >= 0xFF01 && r <= 0xFF5E:
		return r - 0xFEE0
	case leftBrackets[r]:
		return '['
	case rightBrackets[r]:
		return ']'
	}
	return r
}

// Fold returns the folded form of s and, for every byte of it, the byte
// offset in s of the rune it came from.
func Fold(s string) (string, []int) {
	var b strings.Builder
	b.Grow(len(s))
	origin := make([]int, 0, len(s))
	for i, r := range s {
		f := FoldRune(r)
		if f < 0 {
			continue
		}
		n := utf8.RuneLen(f)
		if f == utf8.RuneError && n < 0 {
			f, n = utf8.RuneError, 3
		}
		b.WriteRune(f)
		for k := 0; k < n; k++ {
			origin = append(origin, i)
		}
	}
	return b.String(), origin
}

// DropFormat removes every Cf format character (zero-width, bidi
// overrides and isolates, BOM, soft hyphen) from s.
func DropFormat(s string) string {
	if strings.IndexFunc(s, func(r rune) bool { return unicode.Is(unicode.Cf, r) }) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
}

// HasFormat reports whether s holds a Cf format character.
func HasFormat(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return unicode.Is(unicode.Cf, r) }) >= 0
}
