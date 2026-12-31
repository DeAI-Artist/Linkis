package chain

import (
	"crypto/ed25519"
	"crypto/rand"
	"testing"
)

// signedVote builds a vote by a holder's consensus key.
func signedVote(t testing.TB, h holder, height uint64, round uint32, kind VoteType, block Hash) Vote {
	t.Helper()
	vote := Vote{ChainID: testChainID, Height: height, Round: round, Type: kind,
		Block: block, Seat: h.seat("").ID()}
	if err := vote.Sign(h.priv); err != nil {
		t.Fatalf("signing vote: %v", err)
	}
	return vote
}

func someHash(t testing.TB) Hash {
	t.Helper()
	var out Hash
	if _, err := rand.Read(out[:]); err != nil {
		t.Fatalf("random hash: %v", err)
	}
	return out
}

// doubleSign is a seat signing two different prevotes in one round.
func doubleSign(t testing.TB, h holder, height uint64, round uint32) Equivocation {
	t.Helper()
	first := signedVote(t, h, height, round, Prevote, someHash(t))
	then := signedVote(t, h, height, round, Prevote, someHash(t))
	return Equivocation{Seat: first.Seat, First: first, Then: then}
}

func reportTx(t testing.TB, reporter holder, nonce uint64, evidence Equivocation) Tx {
	t.Helper()
	tx, err := NewTx(testChainID, reporter.signer(), nonce, evidence.Report(), SignWithEd25519(reporter.priv))
	if err != nil {
		t.Fatalf("report tx: %v", err)
	}
	return tx
}

// outcome reads whether a committed transaction succeeded.
func outcome(t *testing.T, state *State, tx Tx) bool {
	t.Helper()
	digest, err := tx.TxHash()
	if err != nil {
		t.Fatalf("hashing: %v", err)
	}
	result, found, err := state.Result(digest)
	if err != nil || !found {
		t.Fatalf("no result for %s: found=%v err=%v", digest.Short(), found, err)
	}
	return result.OK
}

// slashChain is a four-founder chain at height two, ready for evidence.
type slashChain struct {
	t        *testing.T
	founders []holder
	genesis  Genesis
	state    *State
	height   uint64
}

func newSlashChain(t *testing.T, count int) *slashChain {
	founders := make([]holder, count)
	for i := range founders {
		founders[i] = newHolder(t)
	}
	c := &slashChain{t: t, founders: founders, genesis: testGenesis(t, founders...), state: openState(t)}
	c.commit()
	c.commit()
	return c
}

func (c *slashChain) commit(txs ...Tx) {
	c.t.Helper()
	c.height++
	commitBlock(c.t, c.state, c.genesis, block(c.t, Header{Height: c.height}, txs, stillAnchor(c.genesis.Anchor)))
}

func (c *slashChain) set() *SeatSet {
	c.t.Helper()
	set, err := c.state.SeatSet()
	if err != nil {
		c.t.Fatalf("voting set: %v", err)
	}
	return set
}

// TestEquivocationIsSlashed is the whole penalty: one report, and the seat is
// out of the set at the next height, its key tombstoned and its stake jailed.
func TestEquivocationIsSlashed(t *testing.T) {
	c := newSlashChain(t, 4)
	cheat, reporter := c.founders[3], c.founders[0]
	if got := c.set().Total(); got != 90 {
		t.Fatalf("founding power is %d, want 90", got)
	}

	evidence := doubleSign(t, cheat, 2, 0)
	report := reportTx(t, reporter, 0, evidence)
	c.commit(report)
	if !outcome(t, c.state, report) {
		t.Fatal("a valid report did not apply")
	}

	set := c.set()
	if set.Has(cheat.seat("").ID()) || set.Len() != 3 || set.Total() != 75 {
		t.Fatalf("after slashing the set is %d seats with %d power, want 3 and 75 without the cheat",
			set.Len(), set.Total())
	}
	if _, still, _ := c.state.Seat(cheat.seat("").ID()); still {
		t.Fatal("the slashed seat's record is still registered")
	}

	record, found, err := c.state.Tombstone(evidence.Seat)
	if err != nil || !found {
		t.Fatalf("no tombstone: found=%v err=%v", found, err)
	}
	if record.Power != 15 || record.Height != 2 || record.SlashedAt != 3 ||
		record.L2Address != cheat.address || record.Reporter != reporter.signer() ||
		record.Blocks != [2]Hash{evidence.First.Block, evidence.Then.Block} {
		t.Fatalf("tombstone records the wrong facts: %+v", record)
	}
	if jail, jailed, err := c.state.Jail(cheat.address); err != nil || !jailed || jail.Seat != evidence.Seat {
		t.Fatalf("stake account not jailed: %+v %v %v", jail, jailed, err)
	}

	// The key cannot come back.
	again := registerSeatTx(t, cheat, 0, "again")
	// And the stake cannot come back under a fresh key.
	fresh := cheat
	fresh.pub, fresh.priv, _ = ed25519.GenerateKey(rand.Reader)
	rebound := registerSeatTx(t, fresh, 0, "rebound")
	c.commit(again, rebound)
	if outcome(t, c.state, again) {
		t.Fatal("a tombstoned key registered a seat again")
	}
	if outcome(t, c.state, rebound) {
		t.Fatal("a jailed stake account funded a seat under a new key")
	}
	if got := c.set().Len(); got != 3 {
		t.Fatalf("set has %d seats after the attempts to return, want 3", got)
	}

	// A second report of the same seat is a harmless duplicate: it applies as
	// failed, spends its nonce, and leaves the block standing.
	duplicate := reportTx(t, c.founders[1], 0, doubleSign(t, cheat, 2, 1))
	c.commit(duplicate)
	if outcome(t, c.state, duplicate) {
		t.Fatal("a seat was slashed twice")
	}
	if nonce, _ := c.state.Nonce(c.founders[1].signer()); nonce != 1 {
		t.Fatalf("a failed report left nonce %d, want 1", nonce)
	}
}

// TestLeavingDoesNotEscapeSlashing: a seat that double-signs and then gives up
// its seat is judged against the set it voted in, so leaving first saves
// neither the key nor the stake.
func TestLeavingDoesNotEscapeSlashing(t *testing.T) {
	c := newSlashChain(t, 4)
	cheat := c.founders[2]
	evidence := doubleSign(t, cheat, 2, 0)

	leave, err := NewTx(testChainID, cheat.signer(), 0, &RemoveSeat{PubKey: cheat.seat("").PubKey},
		SignWithEd25519(cheat.priv))
	if err != nil {
		t.Fatalf("remove seat tx: %v", err)
	}
	c.commit(leave)
	if c.set().Has(evidence.Seat) {
		t.Fatal("the seat did not leave")
	}

	report := reportTx(t, c.founders[0], 0, evidence)
	c.commit(report)
	if !outcome(t, c.state, report) {
		t.Fatal("a seat escaped slashing by leaving first")
	}
	record, _, _ := c.state.Tombstone(evidence.Seat)
	if record.Power != 20 {
		t.Fatalf("slashing recorded power %d, want the 20 it held when it signed", record.Power)
	}
	rejoin := registerSeatTx(t, cheat, 1, "rejoin")
	c.commit(rejoin)
	if outcome(t, c.state, rejoin) {
		t.Fatal("a slashed seat that left first came back")
	}
}

// TestEvidenceIsJudgedAgainstItsHeight covers the reports that are admissible
// but must not slash: a key that held no power, a height not yet reached, and
// a report that would leave nobody to sign the next block.
func TestEvidenceIsJudgedAgainstItsHeight(t *testing.T) {
	c := newSlashChain(t, 4)
	outsider := newHolder(t)

	stranger := reportTx(t, c.founders[0], 0, doubleSign(t, outsider, 2, 0))
	future := reportTx(t, c.founders[0], 1, doubleSign(t, c.founders[1], 50, 0))
	c.commit(stranger, future)
	if outcome(t, c.state, stranger) {
		t.Fatal("a key that never held a seat was slashed")
	}
	if outcome(t, c.state, future) {
		t.Fatal("evidence from a height not yet reached was accepted")
	}
	if got := c.set().Len(); got != 4 {
		t.Fatalf("the set changed to %d seats on reports that prove nothing", got)
	}

	// A lone seat that double-signs cannot be slashed out of existence: the
	// chain would have nobody left to sign for it.
	alone := newSlashChain(t, 1)
	last := reportTx(t, newHolder(t), 0, doubleSign(t, alone.founders[0], 2, 0))
	alone.commit(last)
	if outcome(t, alone.state, last) {
		t.Fatal("the last seat with power was slashed, halting the chain")
	}
	if got := alone.set().Len(); got != 1 {
		t.Fatalf("lone chain has %d seats, want 1", got)
	}
}

// TestBadEvidenceIsInadmissible is everything checkable without state. Such a
// report never reaches a block: the mempool refuses it, and a proposer that
// includes one has made a block nobody will vote for.
func TestBadEvidenceIsInadmissible(t *testing.T) {
	cheat, other, reporter := newHolder(t), newHolder(t), newHolder(t)
	block := someHash(t)
	cases := map[string]Equivocation{
		"the same vote twice": {First: signedVote(t, cheat, 3, 0, Prevote, block),
			Then: signedVote(t, cheat, 3, 0, Prevote, block)},
		"different seats": {First: signedVote(t, cheat, 3, 0, Prevote, someHash(t)),
			Then: signedVote(t, other, 3, 0, Prevote, someHash(t))},
		"different rounds": {First: signedVote(t, cheat, 3, 0, Prevote, someHash(t)),
			Then: signedVote(t, cheat, 3, 1, Prevote, someHash(t))},
		"different steps": {First: signedVote(t, cheat, 3, 0, Prevote, someHash(t)),
			Then: signedVote(t, cheat, 3, 0, Precommit, someHash(t))},
	}
	// A vote claiming to be the cheat's but signed by someone else.
	forged := signedVote(t, other, 3, 0, Prevote, someHash(t))
	forged.Seat = cheat.seat("").ID()
	cases["a forged signature"] = Equivocation{First: signedVote(t, cheat, 3, 0, Prevote, someHash(t)), Then: forged}

	pool := NewMempool(testChainID, 16)
	for name, evidence := range cases {
		tx, err := NewTx(testChainID, reporter.signer(), 0, evidence.Report(), SignWithEd25519(reporter.priv))
		if err == nil {
			_, err = pool.Add(tx)
		}
		if err == nil {
			t.Errorf("%s: report was admitted", name)
		}
	}
	if pool.Len() != 0 {
		t.Fatalf("mempool holds %d bad reports", pool.Len())
	}
}

// TestNodeReportsWithTheNextFreeNonce: the report a node signs itself must
// queue behind whatever that key already has waiting, and must not be built
// for a seat committed state has already tombstoned.
func TestNodeReportsWithTheNextFreeNonce(t *testing.T) {
	c := newSlashChain(t, 4)
	node := c.founders[0]
	pool := NewMempool(testChainID, 16)
	for nonce := uint64(0); nonce < 2; nonce++ {
		if _, err := pool.Add(reportTx(t, node, nonce, doubleSign(t, newHolder(t), 2, 0))); err != nil {
			t.Fatalf("queueing: %v", err)
		}
	}
	evidence := doubleSign(t, c.founders[3], 2, 0)
	tx, needed, err := EquivocationReport(c.state.Store(), pool, testChainID, node.priv, evidence)
	if err != nil || !needed {
		t.Fatalf("building report: needed=%v err=%v", needed, err)
	}
	if tx.Nonce != 2 || tx.From != node.signer() {
		t.Fatalf("report uses nonce %d from %s, want 2 from the node's own key", tx.Nonce, tx.From.Short())
	}

	c.commit(reportTx(t, c.founders[1], 0, evidence))
	if _, needed, err := EquivocationReport(c.state.Store(), NewMempool(testChainID, 16), testChainID,
		node.priv, evidence); err != nil || needed {
		t.Fatalf("a tombstoned seat was reported again: needed=%v err=%v", needed, err)
	}
}

// TestEquivocationOnARunningChain is the penalty end to end: a seat really
// sends two conflicting votes to every node, the engines prove it, the report
// is committed, every node drops the seat, and the chain carries on.
func TestEquivocationOnARunningChain(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	net := newNetwork(t, founders, func(f *fakeL2) { f.head = 9_841_772 })
	net.start()
	net.advance(3)

	cheat := founders[3]
	height := net.nodes[0].engine.Height()
	// A later round than anyone is in, so the votes are tallied and held
	// rather than steering the round in progress; 15 of 90 is too little
	// power to pull the set into that round.
	evidence := doubleSign(t, cheat, height, net.nodes[0].engine.Round()+3)
	for to := range net.nodes {
		first, then := evidence.First, evidence.Then
		net.queue = append(net.queue, envelope{to: to, vote: &first}, envelope{to: to, vote: &then})
	}
	net.runUntil("an engine proves the equivocation", func() bool { return len(net.faults) > 0 })
	proven := net.faults[0]
	if proven.Seat != evidence.Seat {
		t.Fatalf("the engine accused %s, not the seat that double-signed", proven.Seat.Short())
	}

	// The engine's own evidence is what gets reported, as the node does.
	net.submit(reportTx(t, founders[0], 0, proven))
	net.runUntil("every node drops the slashed seat", net.everyNode(seatCount(3)))
	for _, participant := range net.nodes {
		if _, found, err := participant.state.Tombstone(evidence.Seat); err != nil || !found {
			t.Fatalf("%s has no tombstone for the cheat: %v", participant.name, err)
		}
	}
	if got := net.set(0).Total(); got != 75 {
		t.Fatalf("set holds %d power after slashing, want 75", got)
	}

	target := net.top() + 3
	net.runTo(target)
}

func TestReportKindIsRegistered(t *testing.T) {
	found := false
	for _, kind := range TxKinds() {
		if kind == KindReportEquivocation {
			found = true
		}
	}
	if !found {
		t.Fatal("the equivocation report is not an accepted transaction kind")
	}
}
