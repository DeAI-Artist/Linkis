package chain

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

// gapGrace is how long a transaction may wait behind a missing nonce before
// it is dropped. Gossip can deliver a signer's transactions out of order, so
// a gap is given time to fill; one that never fills would otherwise hold its
// signer's backlog, and its share of the pool, for good.
const gapGrace = time.Minute

// Mempool holds transactions waiting for a block.
//
// It keeps them in arrival order per signer and hands out only a contiguous
// run of nonces starting from what state expects. A proposer that offered a
// gap would produce a block nobody could apply, and a block that cannot be
// applied is a round wasted for the whole set.
type Mempool struct {
	chainID string
	limit   int
	// perSigner bounds what one signer may have waiting. Transactions carry
	// no fee, so without it one key could fill every slot and lock everyone
	// else out of the chain until its backlog drained.
	perSigner int

	mu      sync.Mutex
	order   []Hash
	byHash  map[Hash]Tx
	bySeat  map[Signer][]Hash
	arrived map[Hash]time.Time
	rejects int
	// now is the clock gap eviction reads; tests move it.
	now func() time.Time
}

// NewMempool builds a mempool bounded to a number of transactions.
func NewMempool(chainID string, limit int) *Mempool {
	if limit <= 0 {
		limit = 4096
	}
	// A sixteenth of the pool each, but never so few that an honest signer
	// with a burst of work -- a seat signing a batch of cashouts -- is turned
	// away from a small pool.
	perSigner := limit / 16
	if perSigner < 64 {
		perSigner = min(64, limit)
	}
	return &Mempool{
		chainID: chainID, limit: limit, perSigner: perSigner,
		byHash: make(map[Hash]Tx), bySeat: make(map[Signer][]Hash), arrived: make(map[Hash]time.Time),
		now: time.Now,
	}
}

// Waiting reports how many transactions a signer has in the pool.
func (m *Mempool) Waiting(signer Signer) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.waiting(signer)
}

// PerSigner reports how many transactions one signer may have waiting.
func (m *Mempool) PerSigner() int { return m.perSigner }

// Add validates a transaction and queues it.
func (m *Mempool) Add(tx Tx) (Hash, error) {
	if _, err := tx.Check(m.chainID); err != nil {
		return ZeroHash, err
	}
	digest, err := tx.TxHash()
	if err != nil {
		return ZeroHash, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, already := m.byHash[digest]; already {
		return digest, nil
	}
	if waiting := m.waiting(tx.From); waiting >= m.perSigner {
		return ZeroHash, fmt.Errorf("%w: %s already has %d transactions waiting, the most one signer may", ErrSignerBacklog, tx.From, waiting)
	}
	if len(m.order) >= m.limit {
		return ZeroHash, fmt.Errorf("mempool is full at %d transactions", m.limit)
	}
	m.byHash[digest] = tx
	m.arrived[digest] = m.now()
	m.order = append(m.order, digest)
	m.bySeat[tx.From] = append(m.bySeat[tx.From], digest)
	return digest, nil
}

// ErrSignerBacklog is a transaction refused because its signer already has as
// many waiting as one signer may.
var ErrSignerBacklog = errors.New("signer backlog is full")

// waiting counts a signer's transactions still held. The per-signer index can
// keep hashes of transactions already pruned, so it is counted against the
// set that is actually held. The caller holds the lock.
func (m *Mempool) waiting(signer Signer) int {
	count := 0
	for _, digest := range m.bySeat[signer] {
		if _, held := m.byHash[digest]; held {
			count++
		}
	}
	return count
}

// Len reports how many transactions are waiting.
func (m *Mempool) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.byHash)
}

// Has reports whether a transaction is queued.
func (m *Mempool) Has(digest Hash) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.byHash[digest]
	return ok
}

// Select returns transactions for a proposal: for each signer, the longest run
// of nonces starting at what state expects, up to a limit.
func (m *Mempool) Select(state *State, limit int) ([]Tx, error) {
	if limit <= 0 {
		return nil, nil
	}
	m.mu.Lock()
	signers := make([]Signer, 0, len(m.bySeat))
	queued := make(map[Signer][]Tx, len(m.bySeat))
	for signer, hashes := range m.bySeat {
		pending := make([]Tx, 0, len(hashes))
		for _, digest := range hashes {
			if tx, ok := m.byHash[digest]; ok {
				pending = append(pending, tx)
			}
		}
		if len(pending) == 0 {
			continue
		}
		sort.SliceStable(pending, func(i, j int) bool { return pending[i].Nonce < pending[j].Nonce })
		signers = append(signers, signer)
		queued[signer] = pending
	}
	m.mu.Unlock()

	// Signers are taken in a fixed order so two proposers with the same
	// mempool build the same block, which keeps proposals comparable.
	sort.Slice(signers, func(i, j int) bool { return signers[i] < signers[j] })

	// One transaction per signer per pass. Taking each signer's whole backlog
	// in turn let one key whose address sorts first, holding a full block's
	// worth of transactions, fill every block: the seats' own signatures for
	// cashouts, freezes and seat sets then never got in.
	expected := make(map[Signer]uint64, len(signers))
	cursor := make(map[Signer]int, len(signers))
	for _, signer := range signers {
		nonce, err := state.Nonce(signer)
		if err != nil {
			return nil, err
		}
		expected[signer] = nonce
	}
	selected := make([]Tx, 0, limit)
	active := signers
	for len(active) > 0 {
		still := active[:0]
		for _, signer := range active {
			if len(selected) >= limit {
				return selected, nil
			}
			pending, at := queued[signer], cursor[signer]
			// Already applied; they will be dropped when a block is seen.
			for at < len(pending) && pending[at].Nonce < expected[signer] {
				at++
			}
			// Nothing left, or a gap: everything after it has to wait for
			// the one missing.
			if at >= len(pending) || pending[at].Nonce != expected[signer] {
				continue
			}
			selected = append(selected, pending[at])
			expected[signer]++
			cursor[signer] = at + 1
			still = append(still, signer)
		}
		active = still
	}
	return selected, nil
}

// Ready reports whether a proposal could take anything from the pool: some
// signer holds the very nonce state expects next. It answers what
// Select(state, 1) would, without copying and sorting the whole pool, and
// stops at the first signer that has one; a held height asks it on every
// arrival, and with thousands waiting the full Select on the engine's thread
// was what slowed the set down further the more there was to do.
func (m *Mempool) Ready(state Nonces) (bool, error) {
	m.mu.Lock()
	type candidate struct {
		signer Signer
		nonces map[uint64]struct{}
	}
	candidates := make([]candidate, 0, len(m.bySeat))
	for signer, hashes := range m.bySeat {
		nonces := make(map[uint64]struct{}, len(hashes))
		for _, digest := range hashes {
			if tx, ok := m.byHash[digest]; ok {
				nonces[tx.Nonce] = struct{}{}
			}
		}
		if len(nonces) > 0 {
			candidates = append(candidates, candidate{signer, nonces})
		}
	}
	m.mu.Unlock()
	for _, c := range candidates {
		expected, err := state.Nonce(c.signer)
		if err != nil {
			return false, err
		}
		if _, ok := c.nonces[expected]; ok {
			return true, nil
		}
	}
	return false, nil
}

// Remove drops transactions that have been included in a block.
func (m *Mempool) Remove(txs []Tx) {
	if len(txs) == 0 {
		return
	}
	digests := make([]Hash, 0, len(txs))
	for _, tx := range txs {
		if digest, err := tx.TxHash(); err == nil {
			digests = append(digests, digest)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, digest := range digests {
		tx, ok := m.byHash[digest]
		if !ok {
			continue
		}
		delete(m.byHash, digest)
		delete(m.arrived, digest)
		remaining := m.bySeat[tx.From][:0]
		for _, candidate := range m.bySeat[tx.From] {
			if candidate != digest {
				remaining = append(remaining, candidate)
			}
		}
		if len(remaining) == 0 {
			delete(m.bySeat, tx.From)
		} else {
			m.bySeat[tx.From] = append([]Hash(nil), remaining...)
		}
	}
	kept := m.order[:0]
	for _, digest := range m.order {
		if _, ok := m.byHash[digest]; ok {
			kept = append(kept, digest)
		}
	}
	m.order = append([]Hash(nil), kept...)
}

// Prune drops transactions whose nonce state has moved past them, and those
// that have waited longer than gapGrace behind a nonce nobody sent. Without it
// a transaction that can never apply would sit in the pool for good: enough
// keys holding a full backlog behind a gap each would fill the pool, and a
// full pool turns away the seats' own signatures.
func (m *Mempool) Prune(state Nonces) error {
	type waitingTx struct {
		tx      Tx
		arrived time.Time
	}
	m.mu.Lock()
	now := m.now()
	bySigner := make(map[Signer][]waitingTx, len(m.bySeat))
	for digest, tx := range m.byHash {
		bySigner[tx.From] = append(bySigner[tx.From], waitingTx{tx: tx, arrived: m.arrived[digest]})
	}
	m.mu.Unlock()

	drop := make([]Tx, 0)
	for signer, pending := range bySigner {
		expected, err := state.Nonce(signer)
		if err != nil {
			return err
		}
		sort.Slice(pending, func(i, j int) bool { return pending[i].tx.Nonce < pending[j].tx.Nonce })
		behindGap := false
		for _, item := range pending {
			switch {
			case item.tx.Nonce < expected:
				drop = append(drop, item.tx)
			case !behindGap && item.tx.Nonce == expected:
				expected++
			default:
				behindGap = true
				if now.Sub(item.arrived) > gapGrace {
					drop = append(drop, item.tx)
				}
			}
		}
	}
	m.Remove(drop)
	return nil
}

var errMempoolClosed = errors.New("mempool is closed")

// Nonces answers which nonce a signer's next transaction must carry. *State
// answers from the working tree, which includes a block staged for a round
// that may yet fail; a node answers pool upkeep from committed state instead
// (committedNonces), or a staged block that never commits takes its
// transactions out of the pool with it.
type Nonces interface {
	Nonce(signer Signer) (uint64, error)
}

// NextNonce is the nonce a signer's next transaction should carry: one past
// the highest of its contiguous run queued here, starting from what committed
// state expects. A node that signs transactions of its own needs it, because
// state alone does not know about what is still waiting for a block.
func (m *Mempool) NextNonce(signer Signer, committed uint64) uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	queued := make(map[uint64]struct{}, len(m.bySeat[signer]))
	for _, digest := range m.bySeat[signer] {
		if tx, ok := m.byHash[digest]; ok {
			queued[tx.Nonce] = struct{}{}
		}
	}
	next := committed
	for {
		if _, ok := queued[next]; !ok {
			return next
		}
		next++
	}
}
