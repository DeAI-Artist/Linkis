package chain

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/P-HOW/linkis/internal/l1store"
)

// TestGappedTransactionsAreEvicted: transactions behind a nonce nobody sent
// are kept for a while, in case gossip delivered them out of order, then
// dropped, which frees their signer's backlog.
func TestGappedTransactionsAreEvicted(t *testing.T) {
	store, err := l1store.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	state := NewState(store)
	pool := NewMempool(testChainID, 8192)
	clock := time.Unix(1_800_000_000, 0)
	pool.now = func() time.Time { return clock }
	spammer := newHolder(t)
	for nonce := uint64(0); nonce < uint64(pool.PerSigner()); nonce++ {
		if nonce == 5 {
			continue // the gap
		}
		if _, err := pool.Add(signedHeartbeat(t, spammer, nonce)); err != nil {
			t.Fatal(err)
		}
	}
	if err := pool.Prune(state); err != nil {
		t.Fatal(err)
	}
	if got := pool.Waiting(spammer.signer()); got != pool.PerSigner()-1 {
		t.Fatalf("%d waiting straight after arrival; a gap must be given time to fill", got)
	}
	clock = clock.Add(gapGrace + time.Second)
	if err := pool.Prune(state); err != nil {
		t.Fatal(err)
	}
	if got := pool.Waiting(spammer.signer()); got != 5 {
		t.Fatalf("%d waiting after the grace period, want the 5 before the gap", got)
	}
	selected, err := pool.Select(state, 512)
	if err != nil || len(selected) != 5 {
		t.Fatalf("selected %d (%v), want the contiguous 5", len(selected), err)
	}
	if _, err := pool.Add(signedHeartbeat(t, spammer, 5)); err != nil {
		t.Fatalf("the signer's backlog was not freed: %v", err)
	}
}

// TestAdmission: a key with no standing may only claim a seat or report an
// equivocation, a few at a time; nobody may queue a spent nonce or one far
// past their next.
func TestAdmission(t *testing.T) {
	h := newHolder(t)
	heartbeat := signedHeartbeat(t, h, 7)
	body, err := heartbeat.Check(testChainID)
	if err != nil {
		t.Fatal(err)
	}
	if err := admission(heartbeat, body, 7, true, 0, 512); err != nil {
		t.Fatalf("a signer with standing was refused: %v", err)
	}
	if err := admission(heartbeat, body, 8, true, 0, 512); err == nil {
		t.Fatal("a spent nonce was admitted")
	}
	if err := admission(heartbeat, body, 7-7, true, 0, 7); err == nil {
		t.Fatal("a nonce past the signer's window was admitted")
	}
	if err := admission(heartbeat, body, 7, false, 0, 512); err == nil {
		t.Fatal("a key with no seat or role was admitted with a heartbeat")
	}
	claim := Tx{From: h.signer(), Nonce: 7}
	if err := admission(claim, &RegisterSeat{}, 7, false, rolelessBacklog-1, 512); err != nil {
		t.Fatalf("a key with no standing could not claim a seat: %v", err)
	}
	if err := admission(claim, &ReportEquivocation{}, 7, false, 0, 512); err != nil {
		t.Fatalf("a key with no standing could not report an equivocation: %v", err)
	}
	if err := admission(claim, &RegisterSeat{}, 7, false, rolelessBacklog, 512); !errors.Is(err, ErrSignerBacklog) {
		t.Fatalf("a key with no standing queued past its small backlog: %v", err)
	}
}

// TestAStagedBlockDoesNotTakeItsTransactionsOutOfThePool: pool upkeep runs
// while a block is staged for a round that may still fail. The transactions in
// that block must survive it; only a commit may make them stale.
func TestAStagedBlockDoesNotTakeItsTransactionsOutOfThePool(t *testing.T) {
	holders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	node := heldNode(t, holders[0], testGenesis(t, holders...))
	sender := newHolder(t)
	if err := node.store.StageHeight(1); err != nil {
		t.Fatal(err)
	}
	if err := node.state.SetNonce(sender.signer(), 7); err != nil {
		t.Fatal(err)
	}
	if _, _, err := node.store.Commit(); err != nil {
		t.Fatal(err)
	}
	for nonce := uint64(7); nonce < 10; nonce++ {
		if _, err := node.mempool.Add(signedHeartbeat(t, sender, nonce)); err != nil {
			t.Fatal(err)
		}
	}
	// What executing a block that holds nonces 7 and 8 leaves in the working
	// tree before its round has ended.
	if err := node.store.StageHeight(2); err != nil {
		t.Fatal(err)
	}
	if err := node.state.SetNonce(sender.signer(), 9); err != nil {
		t.Fatal(err)
	}
	node.prunePool()
	if got := node.mempool.Waiting(sender.signer()); got != 3 {
		t.Fatalf("%d of 3 transactions left after pruning beside a staged block; the round may still fail", got)
	}
	if ready, err := node.readyInPool(); err != nil || !ready {
		t.Fatalf("nonce 7 waits at the nonce committed state expects, yet ready=%v (%v)", ready, err)
	}
	// The round failed: what was staged is gone, and so must be nothing else.
	node.store.Rollback()
	node.prunePool()
	if got := node.mempool.Waiting(sender.signer()); got != 3 {
		t.Fatalf("%d of 3 transactions left after the staged block was discarded", got)
	}
	// Committed, the same two are stale and go.
	if err := node.store.StageHeight(2); err != nil {
		t.Fatal(err)
	}
	if err := node.state.SetNonce(sender.signer(), 9); err != nil {
		t.Fatal(err)
	}
	if _, _, err := node.store.Commit(); err != nil {
		t.Fatal(err)
	}
	node.prunePool()
	if got := node.mempool.Waiting(sender.signer()); got != 1 {
		t.Fatalf("%d left once nonces 7 and 8 committed, want 1", got)
	}
}
