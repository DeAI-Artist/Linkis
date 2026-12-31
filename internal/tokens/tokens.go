// Package tokens counts the tokens of a text the way OpenAI does.
//
// The table is o200k_base, which OpenAI publishes with tiktoken under the MIT
// licence: 199,998 pieces of text in the order they were learnt. Anyone with
// the same text and the same table gets the same number, so a count can be
// checked by whoever has the text.
package tokens

import (
	"bytes"
	"compress/gzip"
	"container/heap"
	_ "embed"
	"encoding/binary"
	"io"
	"regexp"
	"sync"
	"unicode/utf8"
)

// Encoding is the name of the table.
const Encoding = "o200k_base"

//go:embed o200k_base.bin.gz
var packed []byte

// ranks is where each piece stands in the table. It takes about 20 MB and is
// only loaded once something is counted.
var ranks = sync.OnceValue(func() map[string]uint32 {
	reader, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		panic("tokens: " + err.Error()) // part of the program itself
	}
	raw, err := io.ReadAll(reader)
	if err != nil {
		panic("tokens: " + err.Error())
	}
	text := string(raw)
	table := make(map[string]uint32, 200_000)
	for at := 0; at < len(text); {
		size, used := binary.Uvarint(raw[at:])
		at += used
		table[text[at:at+int(size)]] = uint32(len(table))
		at += int(size)
	}
	return table
})

const space = `\t-\r \x{85}\x{A0}\x{1680}\x{2000}-\x{200A}\x{2028}\x{2029}\x{202F}\x{205F}\x{3000}`

// pieces is tiktoken's pattern for o200k_base. Its rule for a run of spaces
// looks ahead, which this kind of expression cannot, so the last group is
// finished in Count.
var pieces = regexp.MustCompile(
	`[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+(?i:'s|'t|'re|'ve|'m|'ll|'d)?` +
		`|[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+[\p{Ll}\p{Lm}\p{Lo}\p{M}]*(?i:'s|'t|'re|'ve|'m|'ll|'d)?` +
		`|\p{N}{1,3}` +
		`| ?[^` + space + `\p{L}\p{N}]+[\r\n/]*` +
		`|[` + space + `]*[\r\n]+` +
		`|([` + space + `]+)`)

// Count is how many tokens a text has. What looks like one of a model's
// control marks is counted as the text it is.
func Count(text string) uint64 {
	total := uint64(0)
	for text != "" {
		found := pieces.FindStringSubmatchIndex(text)
		if found == nil {
			break
		}
		end := found[1]
		if found[2] >= 0 && end < len(text) {
			// The last space of several before a word belongs to the word.
			if _, size := utf8.DecodeLastRuneInString(text[:end]); size < end-found[0] {
				end -= size
			}
		}
		total += uint64(merged(text[found[0]:end]))
		text = text[end:]
	}
	return total
}

// pair is two neighbouring parts that the table knows as one.
type pair struct {
	rank        uint32
	left, right int32 // where each part begins
	end         int32
}

type pairs []pair

func (p pairs) Len() int { return len(p) }
func (p pairs) Less(i, j int) bool {
	return p[i].rank < p[j].rank || p[i].rank == p[j].rank && p[i].left < p[j].left
}
func (p pairs) Swap(i, j int) { p[i], p[j] = p[j], p[i] }
func (p *pairs) Push(x any)   { *p = append(*p, x.(pair)) }
func (p *pairs) Pop() any {
	last := (*p)[len(*p)-1]
	*p = (*p)[:len(*p)-1]
	return last
}

// merged is how many tokens one piece of text becomes: starting from its
// bytes, the two neighbours that come first in the table are joined, until no
// two can be. The time it takes grows with the length and not its square, so a
// long run of the same letter holds nobody up.
func merged(piece string) int {
	table := ranks()
	if _, whole := table[piece]; whole || len(piece) == 1 {
		return 1
	}
	size := int32(len(piece))
	next, before := make([]int32, size+1), make([]int32, size+1)
	for at := range next {
		next[at], before[at] = int32(at)+1, int32(at)-1
	}
	waiting := make(pairs, 0, size)
	look := func(left int32) (pair, bool) {
		if left < 0 || next[left] >= size {
			return pair{}, false
		}
		right := next[left]
		rank, known := table[piece[left:next[right]]]
		return pair{rank, left, right, next[right]}, known
	}
	for at := int32(0); at < size-1; at++ {
		if found, known := look(at); known {
			waiting = append(waiting, found)
		}
	}
	heap.Init(&waiting)
	parts := int(size)
	for len(waiting) > 0 {
		best := heap.Pop(&waiting).(pair)
		// One of the two has been joined to something else since.
		if next[best.left] != best.right || next[best.right] != best.end {
			continue
		}
		next[best.left] = best.end
		before[best.end] = best.left
		next[best.right] = -1
		parts--
		for _, at := range [2]int32{before[best.left], best.left} {
			if found, known := look(at); known {
				heap.Push(&waiting, found)
			}
		}
	}
	return parts
}
