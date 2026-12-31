package merkle

import (
	"fmt"
	"testing"
)

func TestProofs(t *testing.T) {
	leaves := [][]byte{Hash([]byte("a")), Hash([]byte("b")), Hash([]byte("c"))}
	tree, err := New(leaves)
	if err != nil {
		t.Fatal(err)
	}
	for i, leaf := range leaves {
		proof, _ := tree.Proof(i)
		if !Verify(tree.Root(), leaf, proof) {
			t.Fatalf("proof %d invalid", i)
		}
	}
	proof, _ := tree.Proof(0)
	mutated := append([]byte(nil), leaves[0]...)
	mutated[0] ^= 1
	if Verify(tree.Root(), mutated, proof) {
		t.Fatal("mutated proof accepted")
	}
	if Verify(tree.Root(), []byte("short"), proof) || Verify([]byte("short"), leaves[0], proof) || Verify(tree.Root(), leaves[0], [][]byte{{1}}) {
		t.Fatal("malformed proof dimensions accepted")
	}
}
func benchmarkMerkleTree(b *testing.B, count int) {
	leaves := make([][]byte, count)
	for i := range leaves {
		leaves[i] = Hash([]byte(fmt.Sprint(i)))
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = New(leaves)
	}
}

func BenchmarkMerkleTree10K(b *testing.B)  { benchmarkMerkleTree(b, 10_000) }
func BenchmarkMerkleTree100K(b *testing.B) { benchmarkMerkleTree(b, 100_000) }
