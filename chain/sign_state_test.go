package chain

import (
	"errors"
	"path/filepath"
	"testing"
)

// TestRestartedSeatResendsWhatItSigned is the restart that tombstoned two
// honest seats on the devnet: a seat prevotes, its process is replaced, and
// the new engine is asked the same question about a different block. It must
// send the vote it already signed, never a second one.
func TestRestartedSeatResendsWhatItSigned(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	net := newNetwork(t, founders, nil)
	net.start()
	engine := net.nodes[0].engine
	path := filepath.Join(t.TempDir(), SignStateFile)

	first, err := OpenSignState(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	engine.ledger = first
	before, cast, err := engine.castVote(Prevote, HashBytes([]byte("block before the restart")))
	if err != nil || !cast {
		t.Fatalf("first prevote: cast=%v err=%v", cast, err)
	}

	reopened, err := OpenSignState(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	engine.ledger = reopened
	after, cast, err := engine.castVote(Prevote, HashBytes([]byte("block after the restart")))
	if err != nil || !cast {
		t.Fatalf("prevote after restart: cast=%v err=%v", cast, err)
	}
	if after.Block != before.Block || string(after.Signature) != string(before.Signature) {
		t.Fatalf("restarted seat signed %s, having signed %s", after.Block.Short(), before.Block.Short())
	}

	// The two votes must not prove anything against the seat.
	counted := newTally(engine.set)
	if _, err := counted.add(before); err != nil {
		t.Fatal(err)
	}
	if _, err := counted.add(after); err != nil {
		var evidence Equivocation
		if errors.As(err, &evidence) {
			t.Fatalf("restart produced equivocation evidence: %v", evidence)
		}
		t.Fatal(err)
	}

	// A precommit at the same point is a different question and is signed.
	if _, cast, err := engine.castVote(Precommit, before.Block); err != nil || !cast {
		t.Fatalf("precommit: cast=%v err=%v", cast, err)
	}
}

// TestUnrecordedSeatSitsOutBelowTheFloor covers a node upgraded from a version
// that kept no record: it abstains in the rounds its old process may have
// voted in, arms the step's timeout so the round still ends, and votes again
// once past them.
func TestUnrecordedSeatSitsOutBelowTheFloor(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	net := newNetwork(t, founders, nil)
	net.start()
	engine := net.nodes[0].engine
	ledger, err := OpenSignState(filepath.Join(t.TempDir(), SignStateFile), 2)
	if err != nil {
		t.Fatal(err)
	}
	engine.ledger = ledger

	engine.round = 1
	actions, err := engine.prevoteFor(ZeroHash)
	if err != nil {
		t.Fatal(err)
	}
	if len(actions) != 1 {
		t.Fatalf("abstaining returned %d actions, want only a timeout", len(actions))
	}
	if timeout, ok := actions[0].(SetTimeout); !ok || timeout.Step != StepPrevote || timeout.Round != 1 {
		t.Fatalf("abstaining returned %#v, want the prevote timeout of round 1", actions[0])
	}

	engine.round = 2
	if _, cast, err := engine.castVote(Prevote, ZeroHash); err != nil || !cast {
		t.Fatalf("round at the floor: cast=%v err=%v", cast, err)
	}
	if _, _, err := ledger.Prior(engine.height-1, 5, Prevote); !errors.Is(err, ErrMayHaveSigned) {
		t.Fatalf("a height below the last one voted at was not refused: %v", err)
	}
}

// TestQuorumForAnUnheldBlockStillEndsTheRound is the stall a restarted
// proposer caused on the devnet: the set prevotes the block the proposer built
// before restarting, the proposer holds only the one it built after, and with
// its power needed for every quorum nothing moved either node. The engine has
// to arm its prevote timeout so the round ends.
func TestQuorumForAnUnheldBlockStillEndsTheRound(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	net := newNetwork(t, founders, nil)
	net.start()
	// The lightest seat watches while the other three, a quorum without it,
	// prevote the block it does not hold.
	engine := net.nodes[3].engine
	engine.step = StepPrevote
	unheld := HashBytes([]byte("block built before the restart"))
	var actions []Action
	for index := 0; index < 3; index++ {
		vote := Vote{ChainID: engine.chainID, Height: engine.height, Round: engine.round, Type: Prevote,
			Block: unheld, Seat: founders[index].seat("").ID()}
		if err := vote.Sign(founders[index].priv); err != nil {
			t.Fatal(err)
		}
		got, err := engine.ReceiveVote(vote)
		if err != nil {
			t.Fatal(err)
		}
		actions = append(actions, got...)
	}
	if !engine.set.Reached(engine.prevotes[engine.round].weightFor(unheld)) {
		t.Fatal("the three prevotes did not make a quorum; the test is not testing anything")
	}
	for _, action := range actions {
		if timeout, ok := action.(SetTimeout); ok && timeout.Step == StepPrevote && timeout.Round == engine.round {
			return
		}
	}
	t.Fatalf("a prevote quorum for a block this node does not hold left it with no timeout: %#v", actions)
}
