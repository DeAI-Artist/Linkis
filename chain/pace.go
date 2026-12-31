package chain

import (
	"sort"
	"time"
)

// proposalPace stretches the propose timeout to how long proposals have lately
// taken to arrive.
//
// The propose timeout is the one wait in a round that guesses at another
// seat's speed. A proposer that commits the last height late and then has a
// full block to build and execute can need longer than the configured wait,
// and every node that gives up on it a moment before it arrives prevotes nil
// and spends a whole round. On linkis-2 under saturation (stress r4,
// 2026-12-09) a quarter of the heights went to round one this way. Every time
// it was for a round-zero proposal from a seat on the shared VM, arriving
// 3.0–7.2 s into the height against a 3 s wait.
//
// Only liveness depends on this wait. It never changes what a node votes for
// once the proposal is in hand, so nodes need not agree on it. It is bounded
// at twice the configured wait, so a proposer that is down costs at most that.
// The samples are round-zero proposals from other seats, checked as genuine,
// measured from when this node started the height. A seat that is itself slow
// to start therefore sees early arrivals and does not stretch.
type proposalPace struct {
	arrivals [paceSamples]time.Duration
	next     int
	filled   int
}

const (
	// paceSamples is about two minutes of heights under load.
	paceSamples = 32
	// paceMinimum is how many arrivals it takes before any stretch, so a
	// single slow height after a restart moves nothing.
	paceMinimum = 8
)

func (p *proposalPace) note(arrival time.Duration) {
	p.arrivals[p.next] = arrival
	p.next = (p.next + 1) % paceSamples
	if p.filled < paceSamples {
		p.filled++
	}
}

// stretch is how much longer than base a propose step should now wait: long
// enough for the 90th percentile of recent arrivals plus a quarter again,
// never past twice base, and nothing while arrivals fit inside base.
func (p *proposalPace) stretch(base time.Duration) time.Duration {
	if p.filled < paceMinimum || base <= 0 {
		return 0
	}
	recent := append([]time.Duration(nil), p.arrivals[:p.filled]...)
	sort.Slice(recent, func(i, j int) bool { return recent[i] < recent[j] })
	slow := recent[(len(recent)*9+9)/10-1]
	want := slow + slow/4
	if want > 2*base {
		want = 2 * base
	}
	if want <= base {
		return 0
	}
	return want - base
}

// genuineRoundZero says whether a proposal is round zero's, from the seat
// whose turn it is, signed by it, and not this node's own. Only those are
// counted: a forged or misattributed proposal must not be able to slow every
// round down, nor stand in the trace for the real one.
func (n *Node) genuineRoundZero(proposal *Proposal) bool {
	set := n.engine.SeatSet()
	if set == nil || proposal.Round != n.engine.FirstRound() || proposal.Seat == n.config.Seat {
		return false
	}
	return proposal.Seat == set.Proposer(proposal.Block.Header.Height, proposal.Round) &&
		proposal.Verify(n.config.Genesis.Params.ChainID, set) == nil
}

// delayFor is how long to wait before a timeout fires: the engine's delay,
// with a propose step stretched to the recent pace of proposals.
func (n *Node) delayFor(timeout SetTimeout) time.Duration {
	if timeout.Step != StepPropose {
		return timeout.Delay
	}
	return timeout.Delay + n.pace.stretch(n.config.Timeouts.Propose)
}
