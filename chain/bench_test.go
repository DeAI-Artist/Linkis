package chain

import (
	"testing"
)

// BenchmarkApplyBlock measures what a node does for every block it is offered:
// execute it, learn the state root, then put the store back. A verifier does
// this before it will vote, so it is on the critical path of every height
// rather than only of the heights this node proposes.
func BenchmarkApplyBlock(b *testing.B) {
	founder := newHolder(b)
	genesis := testGenesis(b, founder)
	state := openState(b)
	head := block(b, Header{Height: 1, Proposer: founder.seat("").ID()}, nil,
		stillAnchor(genesis.Anchor))
	_ = founder

	for index := 0; index < b.N; index++ {
		if _, err := Apply(state, genesis, head); err != nil {
			b.Fatalf("applying a block: %v", err)
		}
		state.Store().Rollback()
	}
}

// BenchmarkProposerSelection matters because the proposer is chosen from
// scratch at every height and round rather than carried in an accumulator --
// that is what lets the voting set change mid-flight with nothing to rebalance
// -- so the cost is paid on every round by every node.
func BenchmarkProposerSelection(b *testing.B) {
	active := make([]ActiveSeat, 0, 32)
	for index := 0; index < 32; index++ {
		founder := newHolder(b)
		active = append(active, ActiveSeat{
			Seat:  founder.seat("node"),
			Power: uint64(10 + index*3),
		})
	}
	set, err := NewSeatSet(active)
	if err != nil {
		b.Fatalf("voting set: %v", err)
	}
	for index := 0; index < b.N; index++ {
		if seat := set.Proposer(uint64(index)+1, uint32(index%4)); seat == "" {
			b.Fatal("no proposer chosen")
		}
	}
}

// BenchmarkVoteVerify is the per-message cost of consensus: every vote from
// every peer is verified against the seat set before it is counted.
func BenchmarkVoteVerify(b *testing.B) {
	founder := newHolder(b)
	genesis := testGenesis(b, founder)
	set, err := genesis.SeatSet()
	if err != nil {
		b.Fatalf("voting set: %v", err)
	}
	vote := Vote{ChainID: testChainID, Height: 7, Round: 0, Type: Prevote,
		Block: HashBytes([]byte("a block")), Seat: founder.seat("").ID()}
	if err := vote.Sign(founder.priv); err != nil {
		b.Fatalf("signing: %v", err)
	}
	for index := 0; index < b.N; index++ {
		if err := vote.Verify(set); err != nil {
			b.Fatalf("verifying: %v", err)
		}
	}
}

// BenchmarkAnchorHash is the cost of agreeing about the asset layer: the
// anchor is hashed into every header and re-hashed by every verifier.
func BenchmarkAnchorHash(b *testing.B) {
	anchor := Anchor{
		Contract: testContract, Height: 9_884_044, Hash: testEVMBlock,
		Positions: []StakePosition{
			{Account: "0xf7dd7da895bc0514bf8cf9662d712488fa799e90", Staked: "300000000000000000000",
				Units: 30, Available: 30, UnlockAt: 1_797_096_167},
			{Account: "0xc3c5f0c17d82a2ec729d90600a4fa83348e6d85d", Staked: "250000000000000000000",
				Units: 25, Available: 25, UnlockAt: 1_797_096_198},
		},
	}
	for index := 0; index < b.N; index++ {
		if _, err := anchor.AnchorHash(); err != nil {
			b.Fatalf("hashing an anchor: %v", err)
		}
	}
}
