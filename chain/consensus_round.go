package chain

import (
	"errors"
	"fmt"
)

// ReceiveProposal takes in a proposal from the network.
//
// Messages for another height or an older round are dropped rather than
// treated as errors: on a real network they arrive constantly, and a node that
// complained about each one would do nothing else.
func (e *Engine) ReceiveProposal(proposal *Proposal) ([]Action, error) {
	if proposal == nil || proposal.Block == nil {
		return nil, errors.New("proposal carries no block")
	}
	if proposal.Block.Header.Height != e.height || proposal.Round < e.round {
		return nil, nil
	}
	if err := proposal.Verify(e.chainID, e.set); err != nil {
		return nil, err
	}
	if expected := e.set.Proposer(e.height, proposal.Round); proposal.Seat != expected {
		return nil, fmt.Errorf("seat %s proposed at round %d, which belongs to %s",
			proposal.Seat.Short(), proposal.Round, expected.Short())
	}
	// A seat has started this height: it is no longer this node's to hold.
	woke, err := e.Wake()
	if err != nil {
		return woke, err
	}
	if existing, already := e.proposals[proposal.Round]; already {
		if existing.Block.Header.BlockHash() != proposal.Block.Header.BlockHash() {
			return woke, fmt.Errorf("seat %s proposed two different blocks at round %d",
				proposal.Seat.Short(), proposal.Round)
		}
		return woke, nil
	}
	e.proposals[proposal.Round] = proposal
	relay := woke
	if proposal.Seat != e.seat {
		relay = append(relay, RelayProposal{Proposal: proposal})
	}
	if proposal.Round != e.round || e.step != StepPropose {
		return relay, nil
	}
	actions, err := e.tryPrevote()
	return append(relay, actions...), err
}

// ReceiveVote takes in a vote from the network.
func (e *Engine) ReceiveVote(vote Vote) ([]Action, error) {
	if vote.Height != e.height {
		return nil, nil
	}
	if vote.ChainID != e.chainID {
		return nil, fmt.Errorf("vote belongs to chain %q, not %q", vote.ChainID, e.chainID)
	}
	if err := vote.Verify(e.set); err != nil {
		return nil, err
	}
	// A verified vote for this height means a seat has started it.
	woke, err := e.Wake()
	if err != nil || len(woke) > 0 {
		if err != nil {
			return woke, err
		}
		more, err := e.ReceiveVote(vote)
		return append(woke, more...), err
	}
	store := e.prevotes
	if vote.Type == Precommit {
		store = e.precommits
	}
	counted, exists := store[vote.Round]
	if !exists {
		counted = newTally(e.set)
		store[vote.Round] = counted
	}
	fresh, err := counted.add(vote)
	if err != nil {
		var evidence Equivocation
		if errors.As(err, &evidence) {
			// Keep the proof and carry on: one equivocating seat must not stop
			// the rest of the set from deciding.
			return []Action{Faulted{Evidence: evidence}}, nil
		}
		return nil, err
	}
	if !fresh {
		return nil, nil
	}
	actions, err := e.counted(vote)
	if vote.Seat != e.seat {
		actions = append([]Action{RelayVote{Vote: vote}}, actions...)
	}
	return actions, err
}

// counted acts on a vote that has just been counted for the first time.
func (e *Engine) counted(vote Vote) ([]Action, error) {
	// A later round seen by more power than could all be faulty means an
	// honest seat has already left the round this node is in.
	if vote.Round > e.round && e.mayJoin(vote.Round) {
		return e.joinRound(vote.Round)
	}
	if vote.Type == Prevote {
		return e.onPrevotes(vote.Round)
	}
	return e.onPrecommits(vote.Round)
}

// witnessed is the voting power that has been seen at a round, counting each
// seat once however many messages it sent.
func (e *Engine) witnessed(round uint32) uint64 {
	seen := make(map[SeatID]struct{}, e.set.Len())
	for _, store := range []map[uint32]*tally{e.prevotes, e.precommits} {
		counted := store[round]
		if counted == nil {
			continue
		}
		for _, seat := range counted.seats() {
			seen[seat] = struct{}{}
		}
	}
	var power uint64
	for seat := range seen {
		power += e.set.Power(seat)
	}
	return power
}

// mayJoin reports whether a later round has been seen by enough power that at
// least one honest seat must be in it.
//
// The threshold is everything a quorum can do without: power beyond
// total-quorum cannot all be faulty, because if it were, the remaining honest
// power could never reach a quorum and the set would be broken already. It is
// the stake-weighted form of the usual f+1.
func (e *Engine) mayJoin(round uint32) bool {
	if e.set == nil {
		return false
	}
	total, quorum := e.set.Total(), e.set.Quorum()
	if total < quorum {
		return false
	}
	return e.witnessed(round) > total-quorum
}

// joinRound is the rule that keeps a node from being left behind for good.
//
// Rounds end on timeouts, and a node arms a timeout only for the round it is
// in and only once that round has been voted on by a quorum. A node that
// misses a round therefore has nothing to wake it: it waits for votes at a
// round the rest of the set has already left, and the set waits for a vote it
// will never send. Nothing is faulty and nothing is partitioned -- the chain
// simply goes silent, which is what staggered starts on a real network
// produce within the first few seconds.
//
// Joining the round is also not enough on its own. The tallies for that round
// were filled in while this node was behind, where both vote handlers decline
// to act on a round that is not the current one, so the decision they already
// hold has to be looked at again now that it is.
func (e *Engine) joinRound(round uint32) ([]Action, error) {
	e.notice(fmt.Sprintf("joined round %d, where the set already is", round), nil)
	actions, err := e.enterRound(round)
	if err != nil {
		return actions, err
	}
	followUp, err := e.onPrevotes(round)
	actions = append(actions, followUp...)
	if err != nil {
		return actions, err
	}
	followUp, err = e.onPrecommits(round)
	return append(actions, followUp...), err
}

// OnTimeout handles a timeout the node scheduled earlier. A timeout for a step
// already left is ignored, which is why a late one is harmless.
func (e *Engine) OnTimeout(height uint64, round uint32, step Step) ([]Action, error) {
	if height != e.height || round != e.round || step != e.step {
		return nil, nil
	}
	switch step {
	case StepPropose:
		// No proposal arrived in time. Voting for nothing is how the round
		// ends cleanly instead of hanging.
		return e.prevoteFor(ZeroHash)
	case StepPrevote:
		return e.precommitFor(ZeroHash)
	default:
		return e.enterRound(e.round + 1)
	}
}

// tryPrevote decides what this node prevotes for in the current round.
func (e *Engine) tryPrevote() ([]Action, error) {
	proposal, have := e.proposals[e.round]
	if !have {
		return nil, nil
	}
	if !e.Voting() {
		e.step = StepPrevote
		return nil, nil
	}
	hash := proposal.Block.Header.BlockHash()
	if err := e.validateProposedBlock(proposal.Block, false); err != nil {
		// Declining to vouch for a block is a normal outcome, not a failure of
		// this node. The commonest cause is the anchor: this node's own read
		// of the asset layer did not match what the proposer claimed.
		e.notice("prevoted nil: block did not check out", err)
		return e.prevoteFor(ZeroHash)
	}
	if !e.mayPrevote(proposal, hash) {
		e.notice("prevoted nil: locked on another block", nil)
		return e.prevoteFor(ZeroHash)
	}
	return e.prevoteFor(hash)
}

// mayPrevote applies the locking rule.
//
// A seat that has precommitted a block is bound to it: it may only prevote
// something else once it has seen a prevote quorum for that other block at a
// round no older than its lock. That single rule is what stops two quorums
// forming for two different blocks at the same height.
func (e *Engine) mayPrevote(proposal *Proposal, hash Hash) bool {
	if e.lockedBlock == nil {
		return true
	}
	if e.lockedBlock.Header.BlockHash() == hash {
		return true
	}
	if proposal.POLRound < 0 || uint32(proposal.POLRound) >= e.round {
		return false
	}
	earlier, have := e.prevotes[uint32(proposal.POLRound)]
	if !have {
		return false
	}
	if !e.set.Reached(earlier.weightFor(hash)) {
		return false
	}
	return e.lockedRound <= proposal.POLRound
}

func (e *Engine) prevoteFor(block Hash) ([]Action, error) {
	e.step = StepPrevote
	if !e.Voting() {
		return nil, nil
	}
	vote, cast, err := e.castVote(Prevote, block)
	if err != nil || !cast {
		return e.abstained(err)
	}
	// A node counts its own vote through the same path as everyone else's, so
	// there is no second code path that could tally it differently.
	actions := []Action{SendVote{Vote: vote}}
	followUp, err := e.ReceiveVote(vote)
	if err != nil {
		return actions, err
	}
	return append(actions, followUp...), nil
}

func (e *Engine) precommitFor(block Hash) ([]Action, error) {
	e.step = StepPrecommit
	if !e.Voting() {
		return nil, nil
	}
	vote, cast, err := e.castVote(Precommit, block)
	if err != nil || !cast {
		return e.abstained(err)
	}
	actions := []Action{SendVote{Vote: vote}}
	followUp, err := e.ReceiveVote(vote)
	if err != nil {
		return actions, err
	}
	return append(actions, followUp...), nil
}

// castVote signs this seat's vote at the current point, or returns the one it
// already signed there.
//
// What a seat has signed is fixed. Re-sending it is always honest, whatever
// block the engine would choose now; signing anything else at the same height,
// round and type is equivocation. cast is false when the ledger says this seat
// may have signed here before and kept no record, and so must say nothing.
func (e *Engine) castVote(kind VoteType, block Hash) (vote Vote, cast bool, err error) {
	if e.ledger != nil {
		prior, found, err := e.ledger.Prior(e.height, e.round, kind)
		if errors.Is(err, ErrMayHaveSigned) {
			e.notice(fmt.Sprintf("abstained from the %s at height %d round %d", kind, e.height, e.round), err)
			return Vote{}, false, nil
		}
		if err != nil {
			return Vote{}, false, err
		}
		if found {
			if prior.Block != block {
				e.notice(fmt.Sprintf("re-sent the %s signed for %s before a restart, not one for %s",
					kind, prior.Block.Short(), block.Short()), nil)
			}
			return prior, true, nil
		}
	}
	vote = Vote{ChainID: e.chainID, Height: e.height, Round: e.round, Type: kind, Block: block, Seat: e.seat}
	if err := vote.Sign(e.key); err != nil {
		return Vote{}, false, err
	}
	if e.ledger != nil {
		// On disk before it is on the wire: a vote that was sent but not kept
		// is one a restart could contradict.
		if err := e.ledger.Record(vote); err != nil {
			return Vote{}, false, fmt.Errorf("recording a vote before sending it: %w", err)
		}
	}
	return vote, true, nil
}

// abstained ends this seat's part in the current step without a vote.
//
// Its silence must not park the round. Steps here advance on a quorum of
// votes, and a seat whose power the quorum needs would otherwise leave every
// node waiting on a vote it is never going to send. Arming the step's timeout
// moves this seat on to the next round, where it can vote again.
func (e *Engine) abstained(err error) ([]Action, error) {
	if err != nil {
		return nil, err
	}
	return []Action{SetTimeout{Height: e.height, Round: e.round, Step: e.step,
		Delay: e.wait(e.step, e.round)}}, nil
}

// onPrevotes reacts to the prevote tally for a round.
func (e *Engine) onPrevotes(round uint32) ([]Action, error) {
	counted := e.prevotes[round]
	if counted == nil {
		return nil, nil
	}
	decided, reached := counted.decided()
	if reached && !decided.IsZero() {
		proposal, have := e.proposals[round]
		if !have || proposal.Block.Header.BlockHash() != decided {
			// A quorum for a block this node has not seen. It cannot lock on
			// a block it does not hold; the round will end and the block will
			// be re-proposed with a proof of lock.
			//
			// The round only ends if something ends it. A proposer that
			// restarted holds the block it built afterwards, not the one its
			// own re-sent prevote names; when its power is needed for every
			// quorum, no precommit quorum can form without it and nothing
			// else will move it. Its prevote timeout is what does.
			if round == e.round && e.step == StepPrevote {
				return []Action{SetTimeout{Height: e.height, Round: round, Step: StepPrevote,
					Delay: e.wait(StepPrevote, round)}}, nil
			}
			return nil, nil
		}
		// A prevote quorum is worth recording whatever round it belongs to:
		// in a later round it is the proof that releases a lock.
		changed := false
		if int32(round) > e.validRound {
			e.validBlock, e.validRound = proposal.Block, int32(round)
			changed = true
		}
		if round == e.round && e.step == StepPrevote {
			e.lockedBlock, e.lockedRound = proposal.Block, int32(round)
			// On disk before the precommit it licenses: a lock forgotten
			// across a restart is a fork waiting for the right timing.
			if err := e.bind(); err != nil {
				return nil, fmt.Errorf("keeping a lock before precommitting: %w", err)
			}
			return e.precommitFor(decided)
		}
		if changed {
			if err := e.bind(); err != nil {
				return nil, fmt.Errorf("keeping a valid block: %w", err)
			}
		}
		return nil, nil
	}
	if round != e.round {
		return nil, nil
	}
	if reached && decided.IsZero() {
		if e.step == StepPrevote {
			// The set agreed on nothing. Precommit nil so the round can end.
			return e.precommitFor(ZeroHash)
		}
		return nil, nil
	}
	if e.step == StepPrevote && counted.quorumReached() {
		// Enough power has voted that waiting indefinitely will not produce a
		// clearer answer, but no block has won. Give it a bounded moment for
		// the rest, then precommit nil.
		return []Action{SetTimeout{Height: e.height, Round: round, Step: StepPrevote,
			Delay: e.wait(StepPrevote, round)}}, nil
	}
	return nil, nil
}

// onPrecommits reacts to the precommit tally for a round.
func (e *Engine) onPrecommits(round uint32) ([]Action, error) {
	counted := e.precommits[round]
	if counted == nil {
		return nil, nil
	}
	decided, reached := counted.decided()
	// A precommit quorum decides the height, and it counts whichever round it
	// came from. A node that had already timed out into a later round must
	// still commit what the set agreed in the earlier one; ignoring it is how
	// a node gets permanently stuck one block behind a chain that is making
	// perfectly good progress without it.
	if reached && !decided.IsZero() {
		proposal, have := e.proposals[round]
		if !have || proposal.Block.Header.BlockHash() != decided {
			// The set decided a block this node does not hold. It has to fetch
			// the block before it can commit; until then it stays where it is.
			return nil, nil
		}
		commit, err := counted.commit(e.height, round, decided)
		if err != nil {
			return nil, err
		}
		return e.commitBlock(proposal.Block, commit)
	}
	if round != e.round {
		return nil, nil
	}
	if reached || counted.quorumReached() {
		return []Action{SetTimeout{Height: e.height, Round: round, Step: StepPrecommit,
			Delay: e.wait(StepPrecommit, round)}}, nil
	}
	return nil, nil
}

// commitBlock writes the decided block to state.
func (e *Engine) commitBlock(block *Block, commit *Commit) ([]Action, error) {
	if e.settled {
		// Already committed, waiting only for the next height to begin. A
		// precommit that arrives in that window is welcome but has nothing
		// left to decide.
		return nil, nil
	}
	hash := block.Header.BlockHash()
	if !e.hasStaged || e.staged != hash {
		// The usual path has the block staged from validation. A node that
		// committed on someone else's evidence re-executes it here, so the
		// state it writes is always state it computed itself.
		if _, err := e.execute(block); err != nil {
			return nil, fmt.Errorf("executing the decided block: %w", err)
		}
	}
	if e.stagedRoot != block.Header.StateRoot {
		return nil, fmt.Errorf("decided block claims state root %s but execution gives %s",
			block.Header.StateRoot.Short(), e.stagedRoot.Short())
	}
	// The block goes to disk before the state moves. The other order would let
	// a crash leave state at a height whose block was never kept, and that
	// block cannot be rebuilt from state.
	if err := e.persist(block, commit, e.set); err != nil {
		return nil, fmt.Errorf("storing height %d: %w", e.height, err)
	}
	committed, version, err := e.state.Store().Commit()
	if err != nil {
		return nil, fmt.Errorf("committing height %d: %w", e.height, err)
	}
	if version != int64(e.height) {
		return nil, fmt.Errorf("height %d committed as store version %d", e.height, version)
	}
	var root Hash
	copy(root[:], committed)
	e.hasStaged = false
	e.staged = ZeroHash
	e.settled = true
	return []Action{Decided{Block: block, Commit: commit, Root: root}}, nil
}

// validateProposedBlock is every check a seat makes before vouching for a
// block. Each one is a reason this node might refuse, and refusing is safe.
// validateProposedBlock checks a block before this node votes for it, or, with
// committed set, before it adopts one a quorum has already decided.
func (e *Engine) validateProposedBlock(block *Block, committed bool) error {
	// Start from committed state, for the same reason a proposer does: the
	// checks below compare what this node reads against what the proposer
	// read, and a block staged in an earlier round would skew the comparison.
	e.discardStaged()
	header := block.Header
	if header.ChainID != e.chainID {
		return fmt.Errorf("block belongs to chain %q, not %q", header.ChainID, e.chainID)
	}
	if header.Height != e.height {
		return fmt.Errorf("block is at height %d, not %d", header.Height, e.height)
	}
	var parentHash Hash
	if e.height > 1 {
		parentHash = e.parent.BlockHash()
	}
	if header.Parent != parentHash {
		return fmt.Errorf("block names parent %s, not %s", header.Parent.Short(), parentHash.Short())
	}
	// The header pins the voting set, so a proposer cannot present a block as
	// having been agreed by a set other than the one that must agree it.
	if header.Seats != e.set.Hash() {
		return fmt.Errorf("block names voting set %s, not %s", header.Seats.Short(), e.set.Hash().Short())
	}
	floor := e.genesis.Time
	if e.height > 1 {
		floor = e.parent.Time
	}
	if header.Time <= floor {
		return fmt.Errorf("block time %d does not advance on %d", header.Time, floor)
	}
	// Reward epochs close, and records expire, by block time. A block a quorum
	// has committed is past arguing with; one still being voted on may not be
	// dated ahead of this node's own clock by more than clocks differ.
	if limit := e.now().Add(maxClockDrift).UnixMilli(); !committed && header.Time > limit {
		return fmt.Errorf("block time %d is ahead of this node's clock, which allows %d", header.Time, limit)
	}
	if err := block.CheckBody(); err != nil {
		return err
	}
	if err := e.checkLastCommit(block); err != nil {
		return err
	}
	head, err := e.anchorHead()
	if err != nil {
		return err
	}
	required, err := e.requiredPositions()
	if err != nil {
		return err
	}
	// The asset-layer check. This node vouches for the anchor only against its
	// own endpoint; a proposer's word for it is worth nothing.
	check := e.anchors.CheckAnchor
	if lenient, ok := e.anchors.(CommittedAnchorChecker); ok && committed {
		check = lenient.CheckCommittedAnchor
	}
	if err := check(head, required, block.Anchor); err != nil {
		return fmt.Errorf("anchor does not match this node's own view of the asset layer: %w", err)
	}
	root, err := e.execute(block)
	if err != nil {
		return err
	}
	if root != header.StateRoot {
		e.discardStaged()
		return fmt.Errorf("block claims state root %s but execution gives %s",
			header.StateRoot.Short(), root.Short())
	}
	return nil
}

// checkLastCommit verifies the proof that the parent was agreed.
func (e *Engine) checkLastCommit(block *Block) error {
	if e.height == 1 {
		if block.LastCommit != nil {
			return errors.New("the first block has no parent to commit")
		}
		return nil
	}
	if block.LastCommit == nil {
		return errors.New("block carries no proof that its parent was agreed")
	}
	if e.parentSet == nil {
		return errors.New("the voting set that decided the parent is unknown")
	}
	if block.LastCommit.Block != e.parent.BlockHash() {
		return fmt.Errorf("the parent commit names %s, not %s",
			block.LastCommit.Block.Short(), e.parent.BlockHash().Short())
	}
	// Verified against the set that was in force at the parent's height, which
	// may differ from this height's set — that being the whole point of a
	// chain whose membership can change at any block.
	if _, err := block.LastCommit.Verify(e.chainID, e.parentSet); err != nil {
		return fmt.Errorf("the parent commit does not carry a quorum: %w", err)
	}
	return nil
}

// Adopt commits a block this node fetched from a peer rather than voted on.
//
// It checks the same things a voter checks, and then some: the voting set the
// block names must be the one this node derived for the height, so a peer
// cannot hand over a block decided by a set it invented. Catching up is not a
// reason to accept anything on trust.
func (e *Engine) Adopt(record BlockRecord) ([]Action, error) {
	if record.Block == nil || record.Commit == nil {
		return nil, errors.New("a fetched block must come with its commit")
	}
	header := record.Block.Header
	if header.Height != e.height {
		return nil, fmt.Errorf("fetched block is at height %d, not %d", header.Height, e.height)
	}
	if header.Seats != e.set.Hash() {
		return nil, fmt.Errorf("fetched block names voting set %s, not the %s this node derived",
			header.Seats.Short(), e.set.Hash().Short())
	}
	decidedBy, err := record.SeatSet()
	if err != nil {
		return nil, fmt.Errorf("fetched block carries an unusable voting set: %w", err)
	}
	if decidedBy.Hash() != e.set.Hash() {
		return nil, errors.New("fetched block's stored voting set does not match its header")
	}
	if record.Commit.Block != header.BlockHash() {
		return nil, errors.New("fetched commit does not name the block it came with")
	}
	if _, err := record.Commit.Verify(e.chainID, decidedBy); err != nil {
		return nil, fmt.Errorf("fetched block does not carry a quorum: %w", err)
	}
	if err := e.validateProposedBlock(record.Block, true); err != nil {
		return nil, err
	}
	e.waiting = false
	return e.commitBlock(record.Block, record.Commit)
}
