package fts

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Chunk represents a piece of a markdown document.
type Chunk struct {
	Heading string // breadcrumb heading context, e.g. "## Configuration > ### Database"
	Content string
	Index   int
}

// chunkVersion is part of ChunkHash. Raise it when ChunkMarkdown cuts texts
// differently, so that files are indexed again though they did not change.
const chunkVersion = 2

// ChunkHash identifies what ChunkMarkdown makes of a file: its text, the
// way it is cut and the size of the pieces.
func ChunkHash(data []byte, maxTokens int) string {
	h := sha256.New()
	fmt.Fprintf(h, "chunks v%d, %d\n", chunkVersion, maxTokens)
	h.Write(data)
	return fmt.Sprintf("%x", h.Sum(nil))
}

// ChunkMarkdown splits markdown content:
//  1. At headings. A line in a code block is never one. Each chunk carries
//     the headings above it (breadcrumb path).
//  2. A section over maxTokens at paragraphs, and what is still over it at
//     lines, sentences, words, and in the end anywhere. No chunk is over it.
//
// The search by words and the search by meaning both cut with it, so that a
// passage found by both is known to be the same one.
//
// Tokens are estimated (see textSize).
func ChunkMarkdown(content string, maxTokens int) []Chunk {
	if maxTokens <= 0 {
		maxTokens = 500
	}
	content = strings.ReplaceAll(content, "\r\n", "\n")

	var chunks []Chunk
	add := func(heading, text string) {
		for _, piece := range splitText(strings.Trim(text, "\n"), maxTokens, 0) {
			if piece = strings.TrimSpace(piece); piece != "" {
				chunks = append(chunks, Chunk{Heading: heading, Content: piece, Index: len(chunks)})
			}
		}
	}

	lines := strings.Split(content, "\n")
	code := codeLines(lines)
	var headings []string
	start := 0
	for i, line := range lines {
		level := headingLevel(line)
		if level == 0 || code[i] {
			continue
		}
		add(strings.Join(headings, " > "), strings.Join(lines[start:i], "\n"))
		start = i + 1

		// Keep only the headings of a strictly lower level above this one.
		var above []string
		for _, h := range headings {
			if headingLevel(h) < level {
				above = append(above, h)
			}
		}
		text := strings.TrimSpace(strings.TrimSpace(line)[level:])
		headings = append(above, strings.Repeat("#", level)+" "+text)
	}
	add(strings.Join(headings, " > "), strings.Join(lines[start:], "\n"))

	if len(chunks) == 0 {
		add("", content) // nothing but headings
	}
	return chunks
}

// headingLevel is the level of the heading a line is, 0 for any other line
// (such as "#tag").
func headingLevel(line string) int {
	text := strings.TrimLeft(line, " ")
	if len(line)-len(text) > 3 {
		return 0
	}
	rest := strings.TrimLeft(text, "#")
	level := len(text) - len(rest)
	if level > 6 || strings.TrimSpace(rest) == "" || !strings.HasPrefix(rest, " ") && !strings.HasPrefix(rest, "\t") {
		return 0
	}
	return level
}

// codeLines tells which lines belong to a fenced code block, the fences
// included. A fence that is never closed is not one: the headings after it
// would be lost.
func codeLines(lines []string) []bool {
	code := make([]bool, len(lines))
	for i := 0; i < len(lines); i++ {
		mark, n, info := fence(lines[i])
		if n == 0 || mark == '`' && strings.Contains(info, "`") {
			continue
		}
		for end := i + 1; end < len(lines); end++ {
			if m, k, after := fence(lines[end]); m == mark && k >= n && after == "" {
				for ; i < end; i++ {
					code[i] = true
				}
				code[end] = true
				break
			}
		}
	}
	return code
}

// fence reads a line as a code fence: its character, how many (0 = it is
// none), and what follows.
func fence(line string) (mark byte, n int, info string) {
	line = strings.TrimSpace(line)
	if line == "" || line[0] != '`' && line[0] != '~' {
		return 0, 0, ""
	}
	rest := strings.TrimLeft(line, line[:1])
	if n = len(line) - len(rest); n < 3 {
		return 0, 0, ""
	}
	return line[0], n, strings.TrimSpace(rest)
}

// bytesPerToken bounds what counts as one word in textSize.
const bytesPerToken = 10

// textSize estimates the tokens of a text by its words. Texts with few
// spaces (tables, links, Chinese or Japanese) count by their length.
func textSize(text string) int {
	return max(len(strings.Fields(text)), (len(text)+bytesPerToken-1)/bytesPerToken)
}

// splitters cut a text into ever smaller parts; sep is what stood between.
var splitters = []struct {
	sep string
	cut func(string) []string
}{
	{"\n\n", paragraphs},
	{"\n", func(s string) []string { return strings.Split(s, "\n") }},
	{" ", sentences},
	{" ", strings.Fields},
}

// splitText cuts text into pieces of at most maxTokens, with the splitters
// from level on, and puts neighbors together again as far as they fit.
func splitText(text string, maxTokens, level int) []string {
	if textSize(text) <= maxTokens {
		return []string{text}
	}
	if level == len(splitters) {
		return splitBytes(text, maxTokens*bytesPerToken)
	}

	var out, open []string // open = parts of the piece being filled
	words, bytes := 0, 0
	sep := splitters[level].sep
	flush := func() {
		if len(open) > 0 {
			out = append(out, strings.Join(open, sep))
		}
		open, words, bytes = nil, 0, 0
	}
	for _, part := range splitters[level].cut(text) {
		w, b := len(strings.Fields(part)), len(part)+len(sep)
		if words+w > maxTokens || bytes+b > maxTokens*bytesPerToken {
			flush()
		}
		if textSize(part) > maxTokens {
			out = append(out, splitText(part, maxTokens, level+1)...)
			continue
		}
		open, words, bytes = append(open, part), words+w, bytes+b
	}
	flush()
	return out
}

// paragraphs splits at blank lines outside code blocks.
func paragraphs(text string) []string {
	lines := strings.Split(text, "\n")
	code := codeLines(lines)
	var out []string
	start := 0
	for i := 0; i <= len(lines); i++ {
		if i < len(lines) && (code[i] || strings.TrimSpace(lines[i]) != "") {
			continue
		}
		if i > start {
			out = append(out, strings.Join(lines[start:i], "\n"))
		}
		start = i + 1
	}
	return out
}

// sentences splits at white space after the end of a sentence.
func sentences(text string) []string {
	var out []string
	start := 0
	var last rune
	for i, r := range text {
		if unicode.IsSpace(r) && strings.ContainsRune(".!?", last) && i > start {
			out = append(out, strings.TrimSpace(text[start:i]))
			start = i
		}
		last = r
	}
	return append(out, strings.TrimSpace(text[start:]))
}

// splitBytes cuts a text without spaces, never inside a character.
func splitBytes(text string, n int) []string {
	var out []string
	for len(text) > n {
		end := n
		for end > 1 && !utf8.RuneStart(text[end]) {
			end--
		}
		out, text = append(out, text[:end]), text[end:]
	}
	return append(out, text)
}
