package chain

import (
	"crypto/sha256"
	"encoding/binary"
	"sync"
)

// Remembering checked signatures.
//
// One transaction has its signature checked on admission, again as it enters
// the pool, again on every node it is relayed to, and again each time a block
// holding it is executed -- by the proposer building it and by every seat
// before it votes. The stress run's profiles put that at a sixth of each
// node's CPU. A signature's validity is a fixed function of the exact bytes
// it covers, so a node that has checked those bytes need not check them
// again: the key below is a digest of every field the signature and the
// message are made from, and an entry is only ever added after a check of
// those very bytes passed. Nothing a peer sends can put an entry there.

const sigCacheSize = 1 << 16

type sigCache struct {
	mu   sync.Mutex
	seen map[[32]byte]struct{}
	ring [][32]byte
	next int
}

var checkedSignatures = &sigCache{seen: make(map[[32]byte]struct{}, sigCacheSize), ring: make([][32]byte, sigCacheSize)}

// sigKey digests everything Check's verdict on the signature depends on.
func (t Tx) sigKey(chainID string) [32]byte { return t.digest("linkis/tx-signature/v1", chainID) }

// rawKey digests every field a transaction's hash is computed from.
func (t Tx) rawKey() [32]byte { return t.digest("linkis/tx-raw/v1", "") }

func (t Tx) digest(domain, chainID string) [32]byte {
	h := sha256.New()
	field := func(b []byte) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(b)))
		h.Write(n[:])
		h.Write(b)
	}
	var nonce [8]byte
	binary.BigEndian.PutUint64(nonce[:], t.Nonce)
	field([]byte(domain))
	field([]byte(chainID))
	field([]byte(t.Kind))
	field([]byte(t.From))
	field(nonce[:])
	field(t.Body)
	field(t.Signature)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func (c *sigCache) has(key [32]byte) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.seen[key]
	return ok
}

func (c *sigCache) add(key [32]byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.seen[key]; ok {
		return
	}
	if old := c.ring[c.next]; old != ([32]byte{}) {
		delete(c.seen, old)
	}
	c.ring[c.next] = key
	c.seen[key] = struct{}{}
	c.next = (c.next + 1) % len(c.ring)
}

// txHashes keeps transaction hashes already computed, by rawKey.
var txHashes = &hashCache{seen: make(map[[32]byte]Hash, sigCacheSize), ring: make([][32]byte, sigCacheSize)}

type hashCache struct {
	mu   sync.Mutex
	seen map[[32]byte]Hash
	ring [][32]byte
	next int
}

func (c *hashCache) get(key [32]byte) (Hash, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	digest, ok := c.seen[key]
	return digest, ok
}

func (c *hashCache) put(key [32]byte, digest Hash) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.seen[key]; ok {
		return
	}
	if old := c.ring[c.next]; old != ([32]byte{}) {
		delete(c.seen, old)
	}
	c.ring[c.next] = key
	c.seen[key] = digest
	c.next = (c.next + 1) % len(c.ring)
}
