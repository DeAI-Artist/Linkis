package chain

import (
	"context"
	"fmt"
	"time"
)

// Where a height's time went.
//
// A height that takes twelve seconds instead of two says nothing about why on
// its own: the proposer may have been slow to build, a seat slow to check, the
// asset layer slow to answer, or the engine's queue backed up behind relayed
// transactions. The committed line carries the answer. Everything here is
// touched only on the engine's thread, so it needs no lock.

type heightTrace struct {
	queueMax    time.Duration
	slowest     time.Duration
	slowestWhat string
	l2          time.Duration
	selecting   time.Duration
	timeouts    []string
	// proposals notes when each round's proposal was first in hand, measured
	// from the start of the height; "own" marks one this seat built and sent.
	proposals []string
	seen      map[uint32]bool
}

// noteProposal records the first proposal in hand for a round of this height.
func (n *Node) noteProposal(proposal *Proposal, own bool) {
	if proposal == nil || proposal.Block == nil || n.heightStarted.IsZero() ||
		proposal.Block.Header.Height != n.engine.Height() {
		return
	}
	if n.trace.seen == nil {
		n.trace.seen = make(map[uint32]bool)
	}
	if n.trace.seen[proposal.Round] {
		return
	}
	arrived := time.Since(n.heightStarted)
	if !own && proposal.Round == n.engine.FirstRound() {
		if !n.genuineRoundZero(proposal) {
			return
		}
		n.pace.note(arrived)
	}
	n.trace.seen[proposal.Round] = true
	who := proposal.Seat.Short()
	if own {
		who = "own"
	}
	n.trace.proposals = append(n.trace.proposals, fmt.Sprintf("r%d:%s@%dms",
		proposal.Round, who, arrived.Milliseconds()))
}

func (t *heightTrace) fields() []any {
	timeouts, proposals := "-", "-"
	if len(t.timeouts) > 0 {
		timeouts = fmt.Sprint(t.timeouts)
	}
	if len(t.proposals) > 0 {
		proposals = fmt.Sprint(t.proposals)
	}
	return []any{
		"queue_max_ms", t.queueMax.Milliseconds(),
		"slowest", t.slowestWhat, "slowest_ms", t.slowest.Milliseconds(),
		"l2_ms", t.l2.Milliseconds(), "select_ms", t.selecting.Milliseconds(),
		"timeouts", timeouts, "proposals", proposals,
	}
}

// submitAs hands work to the engine's thread under a name the trace can
// report it by.
func (n *Node) submitAs(what string, handle func()) {
	queued := time.Now()
	n.submit(func() {
		started := time.Now()
		if wait := started.Sub(queued); wait > n.trace.queueMax {
			n.trace.queueMax = wait
		}
		handle()
		if took := time.Since(started); took > n.trace.slowest {
			n.trace.slowest, n.trace.slowestWhat = took, what
		}
	})
}

// timedAnchors charges every asset-layer read the engine makes to the trace.
type timedAnchors struct {
	node *Node
}

func (a timedAnchors) CheckAnchor(parent AnchorHead, required []string, anchor Anchor) error {
	defer a.node.chargeL2(time.Now())
	return a.node.anchors.CheckAnchor(parent, required, anchor)
}

func (a timedAnchors) CheckCommittedAnchor(parent AnchorHead, required []string, anchor Anchor) error {
	defer a.node.chargeL2(time.Now())
	return a.node.anchors.CheckCommittedAnchor(parent, required, anchor)
}

func (n *Node) chargeL2(started time.Time) { n.trace.l2 += time.Since(started) }

func (n *Node) timedAnchor(ctx context.Context, head AnchorHead, required []string) (Anchor, error) {
	defer n.chargeL2(time.Now())
	return n.anchors.Anchor(ctx, head, required)
}
