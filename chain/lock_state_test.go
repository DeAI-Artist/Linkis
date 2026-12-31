package chain

import (
	"path/filepath"
	"testing"
)

// restartEngine replaces a node's engine the way a process restart does: what
// was staged in memory is gone, the committed store and the files in the home
// remain, and the new engine reads its ledger back from disk.
func restartEngine(t *testing.T, net *network, index int, ledgerPath string) *Engine {
	t.Helper()
	participant := net.nodes[index]
	participant.engine.discardStaged()
	ledger, err := OpenSignState(ledgerPath, 0)
	if err != nil {
		t.Fatal(err)
	}
	nodeView := &view{l2: participant.l2, params: net.genesis.Params}
	engine, err := NewEngine(EngineConfig{
		Genesis: net.genesis, State: participant.state,
		Builder: &builder{view: nodeView, mempool: &participant.mempool},
		Anchors: nodeView, Timeouts: DefaultTimeouts(),
		Seat: participant.holder.seat("").ID(), Key: participant.holder.priv,
		Votes: ledger,
	})
	if err != nil {
		t.Fatal(err)
	}
	participant.engine = engine
	if _, err := engine.Start(Header{}, nil, nil); err != nil {
		t.Fatal(err)
	}
	return engine
}

func indexOfSeat(net *network, seat SeatID) int {
	for index, participant := range net.nodes {
		if participant.holder.seat("").ID() == seat {
			return index
		}
	}
	return -1
}

// TestRestartedSeatKeepsItsLock: a seat sees a prevote quorum for a block,
// locks on it and precommits, and its process is restarted before the height
// is decided. In the next round it is offered a different block with no proof
// that the set has moved on. Having forgotten its lock it would prevote that
// block, which is half of how two blocks get committed at one height by an
// honest set. It has to prevote nil.
func TestRestartedSeatKeepsItsLock(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	net := newNetwork(t, founders, nil)
	set, err := net.genesis.SeatSet()
	if err != nil {
		t.Fatal(err)
	}
	first, second := set.Proposer(1, 0), set.Proposer(1, 1)
	watcher := -1
	for index, founder := range founders {
		if id := founder.seat("").ID(); id != first && id != second {
			watcher = index
			break
		}
	}
	path := filepath.Join(t.TempDir(), SignStateFile)
	ledger, err := OpenSignState(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	engine := net.nodes[watcher].engine
	engine.ledger = ledger
	net.start()

	var offered *Proposal
	for _, envelope := range net.queue {
		if envelope.to == watcher && envelope.proposal != nil {
			offered = envelope.proposal
		}
	}
	if offered == nil {
		t.Fatal("the round-zero proposal was never sent to the watching seat")
	}
	block := offered.Block.Header.BlockHash()
	if _, err := engine.ReceiveProposal(offered); err != nil {
		t.Fatal(err)
	}
	for index, founder := range founders {
		if index == watcher {
			continue
		}
		vote := Vote{ChainID: engine.chainID, Height: 1, Round: 0, Type: Prevote, Block: block, Seat: founder.seat("").ID()}
		if err := vote.Sign(founder.priv); err != nil {
			t.Fatal(err)
		}
		if _, err := engine.ReceiveVote(vote); err != nil {
			t.Fatal(err)
		}
	}
	if engine.lockedBlock == nil || engine.lockedBlock.Header.BlockHash() != block {
		t.Fatal("the seat did not lock on the block a prevote quorum named; the test is not testing anything")
	}
	if precommit, found, err := ledger.Prior(1, 0, Precommit); err != nil || !found || precommit.Block != block {
		t.Fatalf("the seat did not precommit the block it locked on (found %v, err %v)", found, err)
	}

	restarted := restartEngine(t, net, watcher, path)
	if restarted.lockedBlock == nil || restarted.lockedBlock.Header.BlockHash() != block || restarted.lockedRound != 0 {
		t.Fatal("the restarted seat came back without its lock")
	}

	// The proposer of round one has seen nothing and builds a block of its own.
	other := net.nodes[indexOfSeat(net, second)].engine
	rival, err := other.makeProposal(1)
	if err != nil {
		t.Fatal(err)
	}
	if rival.Block.Header.BlockHash() == block {
		t.Fatal("the rival proposal is the locked block; the test is not testing anything")
	}
	if _, err := restarted.enterRound(1); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.ReceiveProposal(rival); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenSignState(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	prevote, found, err := reopened.Prior(1, 1, Prevote)
	if err != nil || !found {
		t.Fatalf("the restarted seat cast no prevote in round one (found %v, err %v)", found, err)
	}
	if !prevote.Block.IsZero() {
		t.Fatalf("the restarted seat prevoted %s while locked on %s", prevote.Block.Short(), block.Short())
	}
}

// TestRestartedProposerResendsItsProposal: a proposer that restarts mid-round
// re-sends the proposal it already made instead of building a second one,
// which every node that holds the first would refuse.
func TestRestartedProposerResendsItsProposal(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	net := newNetwork(t, founders, nil)
	set, err := net.genesis.SeatSet()
	if err != nil {
		t.Fatal(err)
	}
	proposer := indexOfSeat(net, set.Proposer(1, 0))
	path := filepath.Join(t.TempDir(), SignStateFile)
	ledger, err := OpenSignState(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	net.nodes[proposer].engine.ledger = ledger
	net.start()
	before, have := net.nodes[proposer].engine.proposals[0]
	if !have {
		t.Fatal("the proposer made no proposal at round zero")
	}
	// Time moves on, so a freshly built block would carry a different time.
	net.clock += 5000

	restarted := restartEngine(t, net, proposer, path)
	after, have := restarted.proposals[0]
	if !have {
		t.Fatal("the restarted proposer holds no proposal for round zero")
	}
	if after.Block.Header.BlockHash() != before.Block.Header.BlockHash() {
		t.Fatalf("the restarted proposer proposed %s, having proposed %s",
			after.Block.Header.BlockHash().Short(), before.Block.Header.BlockHash().Short())
	}
}
