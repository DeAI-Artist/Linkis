package merkle

import (
	"bytes"
	"errors"
	"golang.org/x/crypto/sha3"
)

type Tree struct{ levels [][][]byte }

func New(leaves [][]byte) (*Tree, error) {
	if len(leaves) == 0 {
		return nil, errors.New("no leaves")
	}
	level := make([][]byte, len(leaves))
	for i, leaf := range leaves {
		if len(leaf) != 32 {
			return nil, errors.New("leaf must be 32 bytes")
		}
		level[i] = append([]byte(nil), leaf...)
	}
	t := &Tree{levels: [][][]byte{level}}
	for len(level) > 1 {
		next := make([][]byte, 0, (len(level)+1)/2)
		for i := 0; i < len(level); i += 2 {
			right := level[i]
			if i+1 < len(level) {
				right = level[i+1]
			}
			next = append(next, HashPair(level[i], right))
		}
		t.levels = append(t.levels, next)
		level = next
	}
	return t, nil
}
func (t *Tree) Root() []byte { return append([]byte(nil), t.levels[len(t.levels)-1][0]...) }
func (t *Tree) Proof(index int) ([][]byte, error) {
	if index < 0 || index >= len(t.levels[0]) {
		return nil, errors.New("invalid leaf index")
	}
	proof := [][]byte{}
	for level := 0; level < len(t.levels)-1; level++ {
		nodes := t.levels[level]
		sibling := index ^ 1
		if sibling >= len(nodes) {
			sibling = index
		}
		proof = append(proof, append([]byte(nil), nodes[sibling]...))
		index /= 2
	}
	return proof, nil
}
func Verify(root, leaf []byte, proof [][]byte) bool {
	if len(root) != 32 || len(leaf) != 32 {
		return false
	}
	hash := append([]byte(nil), leaf...)
	for _, sibling := range proof {
		if len(sibling) != 32 {
			return false
		}
		hash = HashPair(hash, sibling)
	}
	return bytes.Equal(root, hash)
}
func Hash(data []byte) []byte {
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write(data)
	return h.Sum(nil)
}
func HashPair(a, b []byte) []byte {
	if bytes.Compare(a, b) > 0 {
		a, b = b, a
	}
	joined := make([]byte, 0, 64)
	joined = append(joined, a...)
	joined = append(joined, b...)
	return Hash(joined)
}
