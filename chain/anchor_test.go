package chain

import (
	"testing"

	"github.com/P-HOW/linkis/chain/l2"
)

// TestAnchorHashIgnoresEmptyVersusNil pins the canonical form. Honest nodes
// build anchors by different routes, and an empty list must not hash
// differently from a missing one.
func TestAnchorHashIgnoresEmptyVersusNil(t *testing.T) {
	withNil := Anchor{Contract: testContract, Height: 10, Hash: testEVMBlock}
	withEmpty := Anchor{Contract: testContract, Height: 10, Hash: testEVMBlock, Events: []l2.Event{}}
	left, err := withNil.AnchorHash()
	if err != nil {
		t.Fatalf("hashing: %v", err)
	}
	right, err := withEmpty.AnchorHash()
	if err != nil {
		t.Fatalf("hashing: %v", err)
	}
	if left != right {
		t.Fatalf("an empty event list hashes to %s and a nil one to %s", right.Short(), left.Short())
	}
}

// TestAnchorMustBeExhaustive checks that an anchor cannot quietly leave an
// event out of the range it claims to cover.
func TestAnchorMustBeExhaustive(t *testing.T) {
	head := AnchorHead{Contract: testContract, Height: 100, Hash: testEVMBlock}
	outside := Anchor{
		Contract: testContract, Height: 110, Hash: testEVMBlock,
		Events: []l2.Event{{
			Kind: l2.Staked, Contract: testContract, Account: testContract,
			Amount: "1", Bandwidth: 1, UnlockAt: 1, BlockNumber: 120,
			BlockHash: testEVMBlock, TxHash: testEVMBlock, LogIndex: 0,
		}},
	}
	if err := outside.Validate(head); err == nil {
		t.Fatal("an anchor carrying an event from outside its range was accepted")
	}

	outOfOrder := Anchor{
		Contract: testContract, Height: 110, Hash: testEVMBlock,
		Events: []l2.Event{
			{Kind: l2.Staked, Contract: testContract, Account: testContract, Amount: "1",
				Bandwidth: 1, UnlockAt: 1, BlockNumber: 105, BlockHash: testEVMBlock, TxHash: testEVMBlock, LogIndex: 3},
			{Kind: l2.Staked, Contract: testContract, Account: testContract, Amount: "1",
				Bandwidth: 1, UnlockAt: 1, BlockNumber: 105, BlockHash: testEVMBlock, TxHash: testEVMBlock, LogIndex: 1},
		},
	}
	if err := outOfOrder.Validate(head); err == nil {
		t.Fatal("an anchor with events out of log order was accepted")
	}
}

// TestStandingStillCannotCarryEvents checks the one case where an anchor needs
// no confirmation: it must then say nothing at all.
func TestStandingStillCannotCarryEvents(t *testing.T) {
	head := AnchorHead{Contract: testContract, Height: 100, Hash: testEVMBlock}
	sneaky := Anchor{
		Contract: testContract, Height: 100, Hash: testEVMBlock,
		Events: []l2.Event{{
			Kind: l2.Staked, Contract: testContract, Account: testContract,
			Amount: "1", Bandwidth: 1, UnlockAt: 1, BlockNumber: 100,
			BlockHash: testEVMBlock, TxHash: testEVMBlock, LogIndex: 0,
		}},
	}
	if err := sneaky.Validate(head); err == nil {
		t.Fatal("a standing-still anchor was allowed to carry events")
	}
	forked := Anchor{Contract: testContract, Height: 100, Hash: evmHash(999)}
	if err := forked.Validate(head); err == nil {
		t.Fatal("a standing-still anchor was allowed to rename the block it stands on")
	}
}
