package chain

import (
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestWakeIsSignedBySeatsOnly(t *testing.T) {
	a, b, outsider := newHolder(t), newHolder(t), newHolder(t)
	genesis := testGenesis(t, a, b)
	set, err := genesis.SeatSet()
	if err != nil {
		t.Fatal(err)
	}
	seatA := a.seat("founder").ID()
	wake, err := NewWake(testChainID, 7, seatA, a.priv)
	if err != nil {
		t.Fatal(err)
	}
	if err := wake.Verify(testChainID, set); err != nil {
		t.Fatalf("a seat's own wake: %v", err)
	}
	if err := wake.Verify("another-chain", set); err == nil {
		t.Fatal("a wake for another chain was taken")
	}
	moved := wake
	moved.Height = 8
	if err := moved.Verify(testChainID, set); err == nil {
		t.Fatal("a wake moved to another height still verified")
	}
	forged, err := NewWake(testChainID, 7, seatA, outsider.priv)
	if err != nil {
		t.Fatal(err)
	}
	if err := forged.Verify(testChainID, set); err == nil {
		t.Fatal("a wake signed by a key outside the set verified as a seat's")
	}
	stranger, err := NewWake(testChainID, 7, outsider.seat("x").ID(), outsider.priv)
	if err != nil {
		t.Fatal(err)
	}
	if err := stranger.Verify(testChainID, set); err == nil {
		t.Fatal("a wake from a key with no seat verified")
	}
	// The signed form names what it is, so no other message signed with a
	// consensus key over the same chain, height and seat can be taken for it.
	signed, err := wake.SignBytes()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(signed), `"kind":"linkis/wake/v1"`) {
		t.Fatalf("a wake signs %s, which does not say it is a wake", signed)
	}
	// A wake's signature must never pass for a vote, or a seat that woke a
	// height could be framed as having voted in it.
	vote := Vote{ChainID: testChainID, Height: 7, Round: 0, Type: Prevote, Seat: seatA, Signature: wake.Signature}
	if err := vote.Verify(set); err == nil {
		t.Fatal("a wake's signature verified as a prevote")
	}
}

// heldNode is a seat whose engine holds height one, as a quiet chain's does.
func heldNode(t *testing.T, self holder, genesis Genesis) *Node {
	t.Helper()
	node, err := NewNode(NodeConfig{Genesis: genesis, Home: t.TempDir(), Listen: "127.0.0.1:0",
		EVMEndpoint: "http://127.0.0.1:9", Seat: self.seat("founder").ID(), Key: self.priv,
		Heartbeat: time.Hour, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { node.Close() })
	if err := node.recover(); err != nil {
		t.Fatal(err)
	}
	if _, err := node.engine.Start(Header{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !node.engine.Idle() {
		t.Fatal("the engine did not hold its first height")
	}
	return node
}

func TestASeatsWakeStartsAHeldHeight(t *testing.T) {
	holders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	genesis := testGenesis(t, holders...)
	set, err := genesis.SeatSet()
	if err != nil {
		t.Fatal(err)
	}
	// This node is the first proposer: the seat whose holding cost a round.
	proposer := set.Proposer(1, 0)
	var self, other holder
	for _, h := range holders {
		if h.seat("founder").ID() == proposer {
			self = h
		} else {
			other = h
		}
	}
	otherSeat := other.seat("founder").ID()

	node := heldNode(t, self, genesis)
	refused := map[string]Wake{}
	if w, err := NewWake(testChainID, 2, otherSeat, other.priv); err == nil {
		refused["a wake for a height not yet reached"] = w
	}
	if w, err := NewWake("another-chain", 1, otherSeat, other.priv); err == nil {
		refused["a wake for another chain"] = w
	}
	outsider := newHolder(t)
	if w, err := NewWake(testChainID, 1, outsider.seat("x").ID(), outsider.priv); err == nil {
		refused["a wake from a key with no seat"] = w
	}
	if w, err := NewWake(testChainID, 1, otherSeat, outsider.priv); err == nil {
		refused["a wake with a forged signature"] = w
	}
	for what, wake := range refused {
		node.receiveWake(wake)
		if !node.engine.Idle() {
			t.Fatalf("%s started the held height", what)
		}
	}
	wake, err := NewWake(testChainID, 1, otherSeat, other.priv)
	if err != nil {
		t.Fatal(err)
	}
	node.receiveWake(wake)
	if node.engine.Idle() {
		t.Fatal("the proposer kept holding after another seat said it had started the height")
	}
	if node.heightStarted.IsZero() {
		t.Fatal("the start of the height was not noted")
	}
	// A second wake for a height already started changes nothing.
	node.receiveWake(wake)
}

func TestReadyAnswersWhatSelectWould(t *testing.T) {
	state := openState(t)
	pool := NewMempool(testChainID, 4096)
	gapped, spent, ready := newHolder(t), newHolder(t), newHolder(t)
	add := func(h holder, nonce uint64) {
		t.Helper()
		tx, err := NewTx(testChainID, h.signer(), nonce, &Heartbeat{Subject: "WORKER", ID: "w", At: int64(nonce + 1), Capacity: 1}, SignWithEd25519(h.priv))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Add(tx); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want bool, when string) {
		t.Helper()
		got, err := pool.Ready(state)
		if err != nil {
			t.Fatal(err)
		}
		selected, err := pool.Select(state, 1)
		if err != nil {
			t.Fatal(err)
		}
		if got != want || got != (len(selected) > 0) {
			t.Fatalf("%s: Ready says %v, Select took %d, want %v", when, got, len(selected), want)
		}
	}
	check(false, "an empty pool")
	add(gapped, 3) // state expects 0: everything behind a gap
	add(gapped, 4)
	check(false, "only transactions behind a gap")
	if err := state.SetNonce(spent.signer(), 5); err != nil {
		t.Fatal(err)
	}
	add(spent, 2) // already spent
	check(false, "only spent and gapped transactions")
	add(ready, 0)
	check(true, "one signer holding the nonce state expects")
}

// A request is drawn in the block after its own, which a quiet chain must not
// hold for its next heartbeat -- nor make for requests that wait for a provider.
func TestAHeldHeightStartsForARequestToDraw(t *testing.T) {
	self := newHolder(t)
	node := heldNode(t, self, testGenesis(t, self))
	node.parent = Header{Height: 5, Time: time.Now().UnixMilli()}
	put := func(key string, value any) {
		t.Helper()
		if err := putRecord(node.state, key, value); err != nil {
			t.Fatal(err)
		}
	}
	job := Job{ID: HashBytes([]byte("request")), Turn: 1, RequestedAt: 1}
	put(queueHeadKey, queueHead{Waiting: 1})
	put(queueKey(job), queued{Service: ServiceChat, At: 4})
	node.checkWake()
	if !node.engine.Idle() {
		t.Fatal("a request that has had its draw and waits for a provider started a height")
	}
	put(queueKey(job), queued{Service: ServiceChat, At: 5})
	node.checkWake()
	if node.engine.Idle() {
		t.Fatal("a request of the last block waits for the next heartbeat to be drawn")
	}
}
