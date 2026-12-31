// Package chain is the Linkis layer-one: a weighted BFT chain whose voting
// power is a function of stake held on an EVM asset layer.
//
// Two properties drive the whole design.
//
// Seats change at any time. The set that votes on a block is read from state
// at that block, so a transaction that adds, removes or re-binds a seat takes
// effect at the very next height. There is no epoch boundary, no second
// membership list kept in step by hand, and no set that is fixed at genesis.
//
// The asset layer is a consensus input, not a side channel. Every block
// carries an anchor naming an EVM range, the hash of its last block, and the
// stake events inside it. A seat prevotes only if its own independent read of
// its own EVM endpoint produces byte-identical events. So an L2 fact enters
// state only once two thirds of the voting power has seen it first-hand. That
// removes the observer process, the signing API in front of it, its nonce
// bookkeeping and its database, because there is nothing left for them to do.
package chain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/P-HOW/linkis/internal/canonicaljson"
)

// HashSize is the width of every digest in this package.
const HashSize = 32

// Hash is a SHA-256 digest. It marshals as 0x-prefixed hex so that canonical
// block bytes stay readable, and compares as a value so consensus can use ==.
type Hash [HashSize]byte

// ZeroHash is the absent hash: the parent of the genesis block, and the block
// a seat names when it votes for nothing.
var ZeroHash Hash

// IsZero reports whether h carries no digest.
func (h Hash) IsZero() bool { return h == ZeroHash }

func (h Hash) String() string { return "0x" + hex.EncodeToString(h[:]) }

// Short renders the first four bytes, for logs.
func (h Hash) Short() string {
	if h.IsZero() {
		return "nil"
	}
	return "0x" + hex.EncodeToString(h[:4])
}

func (h Hash) Bytes() []byte { return append([]byte(nil), h[:]...) }

func (h Hash) MarshalJSON() ([]byte, error) { return json.Marshal(h.String()) }

func (h *Hash) UnmarshalJSON(raw []byte) error {
	var encoded string
	if err := json.Unmarshal(raw, &encoded); err != nil {
		return err
	}
	parsed, err := ParseHash(encoded)
	if err != nil {
		return err
	}
	*h = parsed
	return nil
}

// ParseHash reads a 0x-prefixed or bare 32-byte hex digest.
func ParseHash(encoded string) (Hash, error) {
	trimmed := encoded
	if len(trimmed) >= 2 && (trimmed[:2] == "0x" || trimmed[:2] == "0X") {
		trimmed = trimmed[2:]
	}
	if len(trimmed) != HashSize*2 {
		return Hash{}, fmt.Errorf("hash must be %d hex characters, got %d", HashSize*2, len(trimmed))
	}
	raw, err := hex.DecodeString(trimmed)
	if err != nil {
		return Hash{}, fmt.Errorf("hash is not hex: %w", err)
	}
	var out Hash
	copy(out[:], raw)
	return out, nil
}

// HashBytes digests raw bytes.
func HashBytes(raw []byte) Hash { return sha256.Sum256(raw) }

// HashOf digests a value through its canonical JSON form.
//
// Canonical JSON is what makes a hash reproducible across nodes: keys sorted,
// numbers in one spelling, no insignificant whitespace. Two honest nodes that
// build the same block therefore agree on its hash byte for byte, which is the
// precondition for comparing anything at all.
func HashOf(value any) (Hash, error) {
	raw, err := canonicaljson.Marshal(value)
	if err != nil {
		return Hash{}, fmt.Errorf("canonical encoding: %w", err)
	}
	return sha256.Sum256(raw), nil
}

// MustHashOf is HashOf for values whose encoding cannot fail, such as types
// defined in this package with no cycles and no unsupported fields.
func MustHashOf(value any) Hash {
	digest, err := HashOf(value)
	if err != nil {
		panic(fmt.Sprintf("canonical encoding of %T failed: %v", value, err))
	}
	return digest
}

// errEmptyRoot guards callers that would otherwise read a root from no leaves.
var errEmptyRoot = errors.New("no leaves to root")
