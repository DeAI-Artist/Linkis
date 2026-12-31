package chain

import (
	"encoding/json"
	"testing"
	"time"
)

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	return raw
}

// TestLegacyAnchorHashStillMatches: a block built before anchors carried the
// staked total names the digest of the older encoding. It must still pass the
// body check, or no node could ever sync such a chain from genesis; and the
// older encoding must not be accepted for an anchor that does state a total.
func TestLegacyAnchorHashStillMatches(t *testing.T) {
	anchor := Anchor{Contract: testContract, Height: 9_888_007, Hash: testEVMBlock}
	normalized := anchor.Normalized()
	legacy, err := HashOf(legacyAnchor{Contract: normalized.Contract, Height: normalized.Height,
		Hash: normalized.Hash, Events: normalized.Events, Positions: normalized.Positions})
	if err != nil {
		t.Fatalf("legacy hash: %v", err)
	}
	current, _ := anchor.AnchorHash()
	if legacy == current {
		t.Fatal("the two encodings hash the same, so this test proves nothing")
	}
	b := &Block{Header: Header{ChainID: testChainID, Height: 2, Anchor: legacy}, Anchor: anchor}
	b.Header.TxRoot, _ = TxRoot(nil)
	if err := b.CheckBody(); err != nil {
		t.Fatalf("a legacy-encoded anchor without a total was refused: %v", err)
	}

	stated := anchor
	stated.StakeTotal, stated.StakeTotalKnown = 111, true
	b.Anchor = stated
	if err := b.CheckBody(); err == nil {
		t.Fatal("an anchor stating a total was accepted under the encoding that cannot carry it")
	}
}

// TestSeatSignsCommittedCashoutsItself: what a node with its stake key does
// for every committed cashout produces a signature the chain accepts, and the
// cashout then stops being owed by that seat.
func TestSeatSignsCommittedCashoutsItself(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	c := newBusinessSet(t, founders...)
	mustOK(t, c.send(), "genesis block")
	request := &RequestCashout{
		ID: "01K0CASHOUT00000000000002", AccountID: "01K0ACCOUNT00000000000001",
		Recipient: "0x1111111111111111111111111111111111111111", Amount: "1000000000000000000", Nonce: 8,
		ProtocolVersion: "1", SourceNetworkID: 666,
		DestinationChainID: 1_449_000, DestinationContract: "0x249c5973c21c3d38ca1d03bac9349bec8edac777",
		Expiry: time.Now().Add(time.Hour).UnixMilli(),
	}
	mustOK(t, c.send(founders[0].submits(request)), "requesting a cashout")

	now := time.Now()
	for _, founder := range []holder{founders[0], founders[1], founders[2]} {
		seat := founder.seat("").ID()
		open, err := openAttestations(c.state.Store(), seat, now)
		if err != nil || len(open) != 1 || open[0] != CashoutKey(request.ID) {
			t.Fatalf("seat %s owes %v (err %v), want the one cashout", seat.Short(), open, err)
		}
		record, _, _ := getRecord[Cashout](c.state, cashoutPrefix+request.ID)
		item, err := decodeAttestable(CashoutKey(request.ID), mustJSON(t, record))
		if err != nil {
			t.Fatalf("decoding: %v", err)
		}
		signature, err := SignEVMDigest(item.digest[:], founder.evmKey)
		if err != nil {
			t.Fatalf("signing: %v", err)
		}
		body := item.body(seat, signature)
		mustOK(t, c.send(founder.submits(body)), "a seat's own cashout signature")
		if open, _ := openAttestations(c.state.Store(), seat, now); len(open) != 0 {
			t.Fatalf("seat %s still owes %v after signing", seat.Short(), open)
		}
	}
	record, _, _ := getRecord[Cashout](c.state, cashoutPrefix+request.ID)
	if !record.Claimable {
		t.Fatal("75 of 90 power signed and the cashout is not claimable")
	}
	if open, _ := openAttestations(c.state.Store(), founders[0].seat("").ID(), now.Add(2*time.Hour)); len(open) != 0 {
		t.Fatal("an expired cashout is still owed a signature")
	}
}
