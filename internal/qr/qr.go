// Package qr draws a short text as a QR code for a terminal (stdlib only):
// byte mode, error correction level L, versions 1 to 15 (520 characters).
package qr

import (
	"errors"
	"strings"
)

// ErrTooLong means the text does not fit the largest version drawn here.
var ErrTooLong = errors.New("qr: the text is too long")

// version is how one version at level L splits its codewords: ecc for each
// block, then n1 blocks of d1 data codewords and n2 of d1+1.
type version struct{ ecc, n1, d1, n2 int }

func (v version) data() int { return v.n1*v.d1 + v.n2*(v.d1+1) }

var versions = []version{
	{7, 1, 19, 0}, {10, 1, 34, 0}, {15, 1, 55, 0}, {20, 1, 80, 0}, {26, 1, 108, 0},
	{18, 2, 68, 0}, {20, 2, 78, 0}, {24, 2, 97, 0}, {30, 2, 116, 0}, {18, 2, 68, 2},
	{20, 4, 81, 0}, {24, 2, 92, 2}, {26, 4, 107, 0}, {30, 3, 115, 1}, {22, 5, 87, 1},
}

// align are the centres of the alignment patterns by version.
var align = [][]int{
	nil, {6, 18}, {6, 22}, {6, 26}, {6, 30}, {6, 34}, {6, 22, 38}, {6, 24, 42}, {6, 26, 46}, {6, 28, 50},
	{6, 30, 54}, {6, 32, 58}, {6, 34, 62}, {6, 26, 46, 66}, {6, 26, 48, 70},
}

// Code is a drawn code: true is a dark module.
type Code [][]bool

// Encode makes the smallest code that holds text.
func Encode(text string) (Code, error) {
	for i, v := range versions {
		count := 8 // bits of the length field
		if i+1 >= 10 {
			count = 16
		}
		if 4+count+8*len(text) <= 8*v.data() {
			return draw(i+1, v, codewords(v, count, text)), nil
		}
	}
	return nil, ErrTooLong
}

// codewords are the data with its error correction, interleaved.
func codewords(v version, count int, text string) []byte {
	var bits []bool
	put := func(value, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, value>>i&1 == 1)
		}
	}
	put(4, 4) // byte mode
	put(len(text), count)
	for i := 0; i < len(text); i++ {
		put(int(text[i]), 8)
	}
	put(0, min(4, 8*v.data()-len(bits)))
	for len(bits)%8 != 0 {
		bits = append(bits, false)
	}
	data := make([]byte, 0, v.data())
	for i := 0; i < len(bits); i += 8 {
		b := byte(0)
		for _, on := range bits[i : i+8] {
			b <<= 1
			if on {
				b |= 1
			}
		}
		data = append(data, b)
	}
	for pad := byte(0xEC); len(data) < v.data(); pad ^= 0xEC ^ 0x11 {
		data = append(data, pad)
	}

	var blocks, eccs [][]byte
	for i := 0; i < v.n1+v.n2; i++ {
		n := v.d1
		if i >= v.n1 {
			n++
		}
		blocks, eccs = append(blocks, data[:n]), append(eccs, remainder(data[:n], v.ecc))
		data = data[n:]
	}
	var out []byte
	for i := 0; i <= v.d1; i++ {
		for _, b := range blocks {
			if i < len(b) {
				out = append(out, b[i])
			}
		}
	}
	for i := 0; i < v.ecc; i++ {
		for _, e := range eccs {
			out = append(out, e[i])
		}
	}
	return out
}

// mul multiplies in GF(256) modulo x^8+x^4+x^3+x^2+1.
func mul(a, b byte) byte {
	var p byte
	for ; b > 0; b >>= 1 {
		if b&1 == 1 {
			p ^= a
		}
		carry := a&0x80 != 0
		a <<= 1
		if carry {
			a ^= 0x1D
		}
	}
	return p
}

// remainder is the Reed-Solomon error correction of one block.
func remainder(data []byte, n int) []byte {
	gen := make([]byte, n) // without the leading 1
	gen[n-1] = 1
	root := byte(1)
	for range n {
		for j := range gen {
			gen[j] = mul(gen[j], root)
			if j+1 < n {
				gen[j] ^= gen[j+1]
			}
		}
		root = mul(root, 2)
	}
	rem := make([]byte, n)
	for _, d := range data {
		f := d ^ rem[0]
		copy(rem, rem[1:])
		rem[n-1] = 0
		for j := range rem {
			rem[j] ^= mul(gen[j], f)
		}
	}
	return rem
}

func draw(number int, v version, words []byte) Code {
	size := 17 + 4*number
	dark, fixed := grid(size), grid(size)
	set := func(x, y int, on bool) {
		if x >= 0 && y >= 0 && x < size && y < size {
			dark[y][x], fixed[y][x] = on, true
		}
	}
	for i := range size { // timing
		set(6, i, i%2 == 0)
		set(i, 6, i%2 == 0)
	}
	ring := func(cx, cy, r int, on func(d int) bool) {
		for dy := -r; dy <= r; dy++ {
			for dx := -r; dx <= r; dx++ {
				set(cx+dx, cy+dy, on(max(abs(dx), abs(dy))))
			}
		}
	}
	for _, c := range [][2]int{{3, 3}, {size - 4, 3}, {3, size - 4}} { // finders
		ring(c[0], c[1], 4, func(d int) bool { return d != 2 && d != 4 })
	}
	centres := align[number-1]
	last := len(centres) - 1
	for i, x := range centres {
		for j, y := range centres {
			if (i == 0 && j == 0) || (i == 0 && j == last) || (i == last && j == 0) {
				continue // a finder is there
			}
			ring(x, y, 2, func(d int) bool { return d != 1 })
		}
	}
	format := func(mask int) {
		data := 1<<3 | mask // level L
		rem := data
		for range 10 {
			rem = rem<<1 ^ (rem>>9)*0x537
		}
		bits := (data<<10 | rem) ^ 0x5412
		bit := func(i int) bool { return bits>>i&1 == 1 }
		for i := 0; i <= 5; i++ {
			set(8, i, bit(i))
		}
		set(8, 7, bit(6))
		set(8, 8, bit(7))
		set(7, 8, bit(8))
		for i := 9; i < 15; i++ {
			set(14-i, 8, bit(i))
		}
		for i := range 8 {
			set(size-1-i, 8, bit(i))
		}
		for i := 8; i < 15; i++ {
			set(8, size-15+i, bit(i))
		}
		set(8, size-8, true)
	}
	format(0) // reserves the modules
	if number >= 7 {
		rem := number
		for range 12 {
			rem = rem<<1 ^ (rem>>11)*0x1F25
		}
		bits := number<<12 | rem
		for i := range 18 {
			on := bits>>i&1 == 1
			set(size-11+i%3, i/3, on)
			set(i/3, size-11+i%3, on)
		}
	}

	at := 0
	for right := size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for step := range size {
			for j := range 2 {
				x, y := right-j, step
				if (right+1)&2 == 0 {
					y = size - 1 - step
				}
				if !fixed[y][x] && at < 8*len(words) {
					dark[y][x] = words[at/8]>>(7-at%8)&1 == 1
					at++
				}
			}
		}
	}

	best, least := 0, -1
	flip := func(mask int) {
		for y := range size {
			for x := range size {
				if !fixed[y][x] && masked(mask, x, y) {
					dark[y][x] = !dark[y][x]
				}
			}
		}
	}
	for mask := range 8 {
		flip(mask)
		format(mask)
		if p := penalty(dark); least < 0 || p < least {
			best, least = mask, p
		}
		flip(mask)
	}
	flip(best)
	format(best)
	return dark
}

func grid(size int) Code {
	out := make(Code, size)
	for i := range out {
		out[i] = make([]bool, size)
	}
	return out
}

func abs(n int) int { return max(n, -n) }

func masked(mask, x, y int) bool {
	switch mask {
	case 0:
		return (x+y)%2 == 0
	case 1:
		return y%2 == 0
	case 2:
		return x%3 == 0
	case 3:
		return (x+y)%3 == 0
	case 4:
		return (x/3+y/2)%2 == 0
	case 5:
		return x*y%2+x*y%3 == 0
	case 6:
		return (x*y%2+x*y%3)%2 == 0
	}
	return ((x+y)%2+x*y%3)%2 == 0
}

// penalty scores how hard a mask makes the code to read (ISO 18004).
func penalty(c Code) int {
	size, score, darks := len(c), 0, 0
	line := func(at func(i int) bool) {
		run := 1
		for i := 1; i <= size; i++ {
			if i < size && at(i) == at(i-1) {
				run++
				continue
			}
			if run >= 5 {
				score += run - 2
			}
			run = 1
		}
		for i := 0; i+11 <= size; i++ { // looks like a finder
			a, b := true, true
			for j, on := range []bool{true, false, true, true, true, false, true, false, false, false, false} {
				a, b = a && at(i+j) == on, b && at(i+10-j) == on
			}
			if a {
				score += 40
			}
			if b {
				score += 40
			}
		}
	}
	for k := range size {
		line(func(i int) bool { return c[k][i] })
		line(func(i int) bool { return c[i][k] })
		for x := range size {
			if c[k][x] {
				darks++
			}
			if k > 0 && x > 0 && c[k][x] == c[k-1][x] && c[k][x] == c[k][x-1] && c[k][x] == c[k-1][x-1] {
				score += 3
			}
		}
	}
	return score + abs(darks*20-size*size*10)/(size*size)*10
}

// Terminal draws the code with half blocks, two rows to a line, dark on
// light whatever the terminal's colours are, with the quiet zone readers
// need.
func (c Code) Terminal() string {
	const quiet = 4
	at := func(x, y int) bool {
		x, y = x-quiet, y-quiet
		return x >= 0 && y >= 0 && x < len(c) && y < len(c) && c[y][x]
	}
	var b strings.Builder
	size := len(c) + 2*quiet
	for y := 0; y < size; y += 2 {
		b.WriteString("\x1b[38;5;16;48;5;231m")
		for x := range size {
			switch top, bottom := at(x, y), at(x, y+1); {
			case top && bottom:
				b.WriteString("█")
			case top:
				b.WriteString("▀")
			case bottom:
				b.WriteString("▄")
			default:
				b.WriteString(" ")
			}
		}
		b.WriteString("\x1b[0m\n")
	}
	return b.String()
}
