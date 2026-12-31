package chain

import (
	"testing"
	"time"
)

func TestProposalPaceStretchesOnlyForLateArrivals(t *testing.T) {
	const base = 3 * time.Second
	var pace proposalPace
	if got := pace.stretch(base); got != 0 {
		t.Fatalf("an empty pace stretched by %v", got)
	}
	for range paceMinimum - 1 {
		pace.note(5 * time.Second)
	}
	if got := pace.stretch(base); got != 0 {
		t.Fatalf("%d slow arrivals, fewer than the minimum, stretched by %v", paceMinimum-1, got)
	}
	pace.note(5 * time.Second)
	// 5 s plus a quarter is 6.25 s, held to twice the base: 3 s more.
	if got := pace.stretch(base); got != base {
		t.Fatalf("arrivals at 5 s stretched by %v, want the cap's %v", got, base)
	}

	var late proposalPace
	for i := range 20 {
		late.note(3200*time.Millisecond + time.Duration(i)*50*time.Millisecond)
	}
	// The 90th percentile (nearest rank, 18th of 20) of 3.20..4.15 s is
	// 4.05 s; a quarter again is 5.0625 s.
	if got, want := late.stretch(base), 5062500*time.Microsecond-base; got != want {
		t.Fatalf("arrivals at 3.2-4.15 s stretched by %v, want %v", got, want)
	}
	for range paceSamples {
		late.note(800 * time.Millisecond)
	}
	if got := late.stretch(base); got != 0 {
		t.Fatalf("after a full window of quick arrivals the wait is still stretched by %v", got)
	}

	var quick proposalPace
	for range paceSamples {
		quick.note(2 * time.Second)
	}
	// 2 s plus a quarter fits inside 3 s: nothing to stretch.
	if got := quick.stretch(base); got != 0 {
		t.Fatalf("arrivals well inside the wait stretched it by %v", got)
	}
	// One slow height in a window of quick ones is below the 90th percentile.
	quick.note(9 * time.Second)
	if got := quick.stretch(base); got != 0 {
		t.Fatalf("one slow arrival among quick ones stretched by %v", got)
	}
}

// TestOnlyGenuineRoundZeroProposalsSetThePace: the stretch is fed only by a
// round-zero proposal from the seat whose turn it is, signed by it, and it
// lengthens propose waits only.
func TestOnlyGenuineRoundZeroProposalsSetThePace(t *testing.T) {
	a, b, c, outsider := newHolder(t), newHolder(t), newHolder(t), newHolder(t)
	genesis := testGenesis(t, a, b, c)
	genesisSet, err := genesis.SeatSet()
	if err != nil {
		t.Fatal(err)
	}
	// This node and a bystander are the two seats round zero does not belong to.
	turn := genesisSet.Proposer(1, 0)
	var proposer holder
	var rest []holder
	for _, h := range []holder{a, b, c} {
		if h.seat("founder").ID() == turn {
			proposer = h
		} else {
			rest = append(rest, h)
		}
	}
	self, bystander := rest[0], rest[1]
	node := heldNode(t, self, genesis)
	block := &Block{Header: Header{ChainID: testChainID, Height: 1}}
	proposal := func(seat SeatID, round uint32, key holder) *Proposal {
		p := &Proposal{Round: round, POLRound: -1, Seat: seat, Block: block}
		if err := p.Sign(testChainID, key.priv); err != nil {
			t.Fatal(err)
		}
		return p
	}
	genuine := proposal(turn, 0, proposer)
	if !node.genuineRoundZero(genuine) {
		t.Fatal("the round-zero proposer's own signed proposal was not taken as genuine")
	}
	forged := proposal(turn, 0, outsider)
	for name, p := range map[string]*Proposal{
		"signed by a key outside the set":                 forged,
		"from this node's own seat, whose turn it is not": proposal(self.seat("founder").ID(), 0, self),
		"from another seat whose turn it is not":          proposal(bystander.seat("founder").ID(), 0, bystander),
		"from a later round":                              proposal(turn, 1, proposer),
	} {
		if node.genuineRoundZero(p) {
			t.Fatalf("a proposal %s was counted toward the pace", name)
		}
	}

	// The proposer's own proposal, echoed back by a peer that relays it, is
	// not an arrival: it measures the relay, not the proposer.
	if proposerNode := heldNode(t, proposer, genesis); proposerNode.genuineRoundZero(genuine) {
		t.Fatal("a seat's own proposal, relayed back to it, was counted toward its pace")
	}

	propose := SetTimeout{Height: 1, Step: StepPropose, Delay: DefaultTimeouts().Propose}
	prevote := SetTimeout{Height: 1, Step: StepPrevote, Delay: DefaultTimeouts().Prevote}
	for range paceSamples {
		node.markStarted()
		node.heightStarted = time.Now().Add(-5 * time.Second)
		node.noteProposal(forged, false)
	}
	if got := node.delayFor(propose); got != propose.Delay {
		t.Fatalf("forged late proposals stretched the propose wait to %v", got)
	}
	for range paceMinimum {
		node.markStarted()
		node.heightStarted = time.Now().Add(-5 * time.Second)
		node.noteProposal(genuine, false)
	}
	if got, want := node.delayFor(propose), 2*propose.Delay; got != want {
		t.Fatalf("genuine proposals 5 s into the height left the propose wait at %v, want %v", got, want)
	}
	if got := node.delayFor(prevote); got != prevote.Delay {
		t.Fatalf("the pace stretched a prevote wait to %v", got)
	}
	if len(node.trace.proposals) != 1 {
		t.Fatalf("trace holds %v, want the one genuine arrival", node.trace.proposals)
	}
}
