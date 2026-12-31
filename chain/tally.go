package chain

import (
	"errors"
	"fmt"
	"sort"
)

// Equivocation is evidence that one seat signed two different votes in the
// same step of the same round. It is the one fault a BFT chain can prove
// rather than merely suspect, so it is kept rather than discarded.
type Equivocation struct {
	Seat  SeatID `json:"seat"`
	First Vote   `json:"first"`
	Then  Vote   `json:"then"`
}

func (e Equivocation) Error() string {
	return fmt.Sprintf("seat %s voted for both %s and %s at height %d round %d (%s)",
		e.Seat.Short(), e.First.Block.Short(), e.Then.Block.Short(), e.Then.Height, e.Then.Round, e.Then.Type)
}

// tally accumulates weighted votes for one step of one round.
//
// Weight, not headcount, is what decides: a seat's say is the stake behind it.
// That is the same rule everywhere in this chain, which is why there is no
// second notion of membership to keep in step with this one.
type tally struct {
	set     *SeatSet
	power   map[Hash]uint64
	signers map[Hash][]CommitSig
	cast    map[SeatID]Vote
	voted   uint64
}

func newTally(set *SeatSet) *tally {
	return &tally{
		set:     set,
		power:   make(map[Hash]uint64),
		signers: make(map[Hash][]CommitSig),
		cast:    make(map[SeatID]Vote),
	}
}

// add records a vote. It reports whether the vote was new, and returns an
// Equivocation if the seat has already voted for something else in this step.
func (t *tally) add(vote Vote) (bool, error) {
	weight := t.set.Power(vote.Seat)
	if weight == 0 {
		return false, fmt.Errorf("seat %s holds no voting power at height %d", vote.Seat.Short(), vote.Height)
	}
	if previous, already := t.cast[vote.Seat]; already {
		if previous.Block == vote.Block {
			return false, nil
		}
		return false, Equivocation{Seat: vote.Seat, First: previous, Then: vote}
	}
	t.cast[vote.Seat] = vote
	t.power[vote.Block] += weight
	t.signers[vote.Block] = append(t.signers[vote.Block], CommitSig{Seat: vote.Seat, Signature: vote.Signature})
	t.voted += weight
	return true, nil
}

// weightFor is the power behind one block hash, with the zero hash meaning a
// vote for nothing.
func (t *tally) weightFor(block Hash) uint64 { return t.power[block] }

// votedWeight is all the power that has voted, whatever it voted for.
func (t *tally) votedWeight() uint64 { return t.voted }

// decided reports a block hash that has reached a quorum, if one has. A quorum
// for the zero hash is a decision too: it ends the round without a block.
func (t *tally) decided() (Hash, bool) {
	for block, weight := range t.power {
		if t.set.Reached(weight) {
			return block, true
		}
	}
	return ZeroHash, false
}

// quorumReached reports whether enough power has voted for the round to move
// on even though no single block won. That is what distinguishes "the set is
// still speaking" from "the set has spoken and could not agree".
func (t *tally) quorumReached() bool { return t.set.Reached(t.voted) }

// commit turns a decided block into the portable proof of that decision.
func (t *tally) commit(height uint64, round uint32, block Hash) (*Commit, error) {
	if block.IsZero() {
		return nil, errors.New("a commit must name a block")
	}
	signatures := t.signers[block]
	if !t.set.Reached(t.power[block]) {
		return nil, fmt.Errorf("block %s has %d of the %d power needed",
			block.Short(), t.power[block], t.set.Quorum())
	}
	commit := &Commit{Height: height, Round: round, Block: block,
		Votes: append([]CommitSig(nil), signatures...)}
	commit.Canonical()
	return commit, nil
}

// blocks lists the hashes voted for, in a stable order, for logs.
func (t *tally) blocks() []Hash {
	out := make([]Hash, 0, len(t.power))
	for block := range t.power {
		out = append(out, block)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

// seats lists the seats that have voted in this step.
//
// It exists for the round-skip rule, which has to count a seat's power once
// however many messages it sent, so it needs the voters rather than the
// weights.
func (t *tally) seats() []SeatID {
	out := make([]SeatID, 0, len(t.cast))
	for seat := range t.cast {
		out = append(out, seat)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
