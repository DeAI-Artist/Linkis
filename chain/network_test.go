package chain

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/P-HOW/linkis/chain/l2"
	"github.com/P-HOW/linkis/internal/canonicaljson"
	"github.com/P-HOW/linkis/internal/l1store"
)

// fakeL2 stands in for an EVM chain. Each node is given its own view of it, so
// a test can make one node see something different and check that the chain
// refuses to anchor what the set cannot confirm for itself.
type fakeL2 struct {
	contract string
	head     uint64
	events   []l2.Event
	// balances is the contract's current state, which a node can read
	// outright. It is kept alongside the events because that is how the real
	// contract works: the log is the history, the mapping is the balance.
	balances map[string]StakePosition
}

func newFakeL2() *fakeL2 {
	return &fakeL2{contract: testContract, balances: map[string]StakePosition{}}
}

// seed sets a balance with no log, standing for stake deposited before this
// chain existed. No anchor will ever carry those events, so the only way the
// chain can learn such a balance is to read it.
func (f *fakeL2) seed(address string, units uint64) {
	unit, _ := new(big.Int).SetString(testUnit, 10)
	staked := new(big.Int).Mul(unit, new(big.Int).SetUint64(units))
	f.balances[strings.ToLower(address)] = StakePosition{
		Account: strings.ToLower(address), Staked: staked.String(), Units: units,
		Available: units, Reserved: 0, UnlockAt: 1797096167,
	}
}

func evmHash(height uint64) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("evm-block-%d", height)))
	return "0x" + hex.EncodeToString(digest[:])
}

func (f *fakeL2) logs(from, to uint64) []l2.Event {
	out := make([]l2.Event, 0)
	for _, event := range f.events {
		if event.BlockNumber >= from && event.BlockNumber <= to {
			out = append(out, event)
		}
	}
	return out
}

// stake appends the pair of logs the contract emits for a first stake.
func (f *fakeL2) stake(address string, units uint64, at uint64) {
	unit, _ := new(big.Int).SetString(testUnit, 10)
	amount := new(big.Int).Mul(unit, new(big.Int).SetUint64(units))
	f.events = append(f.events,
		l2.Event{Kind: l2.Staked, Contract: f.contract, Account: address,
			Amount: amount.String(), Bandwidth: units, UnlockAt: 1797096167,
			BlockNumber: at, BlockHash: evmHash(at), TxHash: evmHash(at), LogIndex: 0},
		l2.Event{Kind: l2.BandwidthChanged, Contract: f.contract, Account: address,
			Amount: "0", Available: units, Reserved: 0,
			BlockNumber: at, BlockHash: evmHash(at), TxHash: evmHash(at), LogIndex: 1},
	)
	f.seed(address, units)
	if at > f.head {
		f.head = at
	}
}

// topUp appends the logs for an increase to an existing stake.
func (f *fakeL2) topUp(address string, units uint64, total uint64, at uint64) {
	unit, _ := new(big.Int).SetString(testUnit, 10)
	amount := new(big.Int).Mul(unit, new(big.Int).SetUint64(units))
	f.events = append(f.events,
		l2.Event{Kind: l2.StakeIncreased, Contract: f.contract, Account: address,
			Amount: amount.String(), Bandwidth: units, UnlockAt: 1797281633,
			BlockNumber: at, BlockHash: evmHash(at), TxHash: evmHash(at), LogIndex: 0},
		l2.Event{Kind: l2.BandwidthChanged, Contract: f.contract, Account: address,
			Amount: "0", Available: total, Reserved: 0,
			BlockNumber: at, BlockHash: evmHash(at), TxHash: evmHash(at), LogIndex: 1},
	)
	f.seed(address, total)
	if at > f.head {
		f.head = at
	}
}

// view is one node's own reader of the asset layer: both the proposer's source
// of anchors and the verifier's check on someone else's.
type view struct {
	l2     *fakeL2
	params Params
}

func (v *view) confirmed(head AnchorHead) uint64 {
	if v.l2.head <= v.params.L2Confirmations {
		return head.Height
	}
	target := v.l2.head - v.params.L2Confirmations
	if target < head.Height {
		return head.Height
	}
	return target
}

func (v *view) positions(required []string) []StakePosition {
	ordered := append([]string(nil), required...)
	sort.Strings(ordered)
	out := make([]StakePosition, 0, len(ordered))
	for _, address := range ordered {
		position, known := v.l2.balances[strings.ToLower(address)]
		if !known {
			position = StakePosition{Account: strings.ToLower(address), Staked: "0"}
		}
		out = append(out, position)
	}
	return out
}

func (v *view) anchor(head AnchorHead, required []string) Anchor {
	target := v.confirmed(head)
	anchor := Anchor{Contract: head.Contract, Height: target, Hash: evmHash(target),
		Positions: v.positions(required)}
	if target == head.Height {
		anchor.Hash = head.Hash
		return anchor.Normalized()
	}
	anchor.Events = v.l2.logs(head.Height+1, target)
	return anchor.Normalized()
}

// CheckAnchor rebuilds the anchor from this node's own reading and insists on
// byte equality. This is the point where the two chains are joined: an
// asset-layer fact becomes state only if two thirds of the voting power
// independently saw the same thing.
func (v *view) CheckAnchor(head AnchorHead, required []string, anchor Anchor) error {
	if err := anchor.Validate(head); err != nil {
		return err
	}
	mine := v.anchor(head, required)
	if anchor.Height > v.confirmed(head) {
		return fmt.Errorf("anchor reaches asset-layer block %d, past the %d this node has confirmed",
			anchor.Height, v.confirmed(head))
	}
	if anchor.Height < mine.Height {
		// Anchoring less than this node could is allowed: a proposer may be
		// behind. What it may not do is anchor facts this node cannot see.
		mine = Anchor{Contract: head.Contract, Height: anchor.Height, Hash: evmHash(anchor.Height),
			Events: v.l2.logs(head.Height+1, anchor.Height), Positions: v.positions(required)}
		if anchor.Height == head.Height {
			mine.Hash = head.Hash
			mine.Events = nil
		}
		mine = mine.Normalized()
	}
	theirs, err := canonicaljson.Marshal(anchor)
	if err != nil {
		return err
	}
	ours, err := canonicaljson.Marshal(mine)
	if err != nil {
		return err
	}
	if string(theirs) != string(ours) {
		return fmt.Errorf("anchor disagrees with this node's own read of the asset layer:\n  proposed %s\n  observed %s",
			string(theirs), string(ours))
	}
	return nil
}

// builder assembles proposals from a node's mempool and its own asset-layer view.
type builder struct {
	view    *view
	mempool *[]Tx
}

func (b *builder) Propose(height uint64, head AnchorHead, required []string) ([]Tx, Anchor, error) {
	txs := append([]Tx(nil), (*b.mempool)...)
	if len(txs) > b.view.params.MaxTxsPerBlock {
		txs = txs[:b.view.params.MaxTxsPerBlock]
	}
	return txs, b.view.anchor(head, required), nil
}

type node struct {
	name       string
	holder     holder
	engine     *Engine
	state      *State
	l2         *fakeL2
	mempool    []Tx
	parent     Header
	lastCommit *Commit
	parentSet  *SeatSet
	committed  map[uint64]Hash
}

type envelope struct {
	to       int
	proposal *Proposal
	vote     *Vote
}

type timer struct {
	node   int
	height uint64
	round  uint32
	step   Step
}

type network struct {
	t       *testing.T
	genesis Genesis
	nodes   []*node
	queue   []envelope
	timers  []timer
	clock   int64
	faults  []Equivocation
	notices []string
	offline map[int]bool
	// deaf drops what is sent to a node without silencing it. It models the
	// one thing a single-host rehearsal cannot produce: a node whose process
	// came up after its peers, so a round's traffic was sent while it had
	// nothing listening. Unlike offline, a deaf node still votes.
	deaf map[int]bool
	// cut is a link that carries nothing in either direction, while both of
	// its ends still talk to everyone else.
	cut      map[[2]int]bool
	restates int
	maxSteps int
}

// linked reports whether a message can cross directly from one node to another.
func (n *network) linked(from, to int) bool {
	return !n.cut[[2]int{from, to}] && !n.cut[[2]int{to, from}]
}

// lastNotices returns the most recent diagnostics, for a failing test.
func (n *network) lastNotices(count int) []string {
	if len(n.notices) <= count {
		return n.notices
	}
	return n.notices[len(n.notices)-count:]
}

func (n *network) now() int64 {
	n.clock++
	return n.clock
}

// newNetwork wires up one engine per founder, each with its own state store and
// its own view of the asset layer.
func newNetwork(t *testing.T, founders []holder, initial func(*fakeL2)) *network {
	t.Helper()
	return newNetworkWith(t, founders, initial, nil)
}

// newNetworkWith is newNetwork with a hook that may change each node and its
// engine's configuration before the engine is built.
func newNetworkWith(t *testing.T, founders []holder, initial func(*fakeL2),
	customize func(index int, created *node, config *EngineConfig)) *network {
	t.Helper()
	net := &network{t: t, maxSteps: 20000,
		offline: map[int]bool{}, deaf: map[int]bool{}, cut: map[[2]int]bool{}}

	shared := newFakeL2()
	if initial != nil {
		initial(shared)
	}
	genesis := Genesis{
		Params: testParams(),
		Time:   1_765_000_000_000,
		Anchor: AnchorHead{Contract: testContract, Height: shared.head, Hash: evmHash(shared.head)},
	}
	for position, founder := range founders {
		units := uint64(30 - position*5)
		genesis.Seats = append(genesis.Seats, founder.seat(fmt.Sprintf("node-%d", position)))
		genesis.Stake = append(genesis.Stake, stakeOf(founder.address, units, shared.head))
		shared.seed(founder.address, units)
	}
	if err := genesis.Validate(); err != nil {
		t.Fatalf("genesis: %v", err)
	}
	net.genesis = genesis
	net.clock = genesis.Time + 1000

	for position, founder := range founders {
		store, err := l1store.Open("")
		if err != nil {
			t.Fatalf("store: %v", err)
		}
		t.Cleanup(func() { _ = store.Close() })
		// Each node gets its own copy of the asset-layer view, so a test can
		// diverge one of them.
		own := &fakeL2{contract: shared.contract, head: shared.head,
			events: append([]l2.Event(nil), shared.events...), balances: map[string]StakePosition{}}
		for address, position := range shared.balances {
			own.balances[address] = position
		}
		created := &node{
			name: fmt.Sprintf("node-%d", position), holder: founder,
			state: NewState(store), l2: own, committed: make(map[uint64]Hash),
		}
		nodeView := &view{l2: own, params: genesis.Params}
		config := EngineConfig{
			Genesis: genesis, State: created.state,
			Builder: &builder{view: nodeView, mempool: &created.mempool},
			Anchors: nodeView, Timeouts: DefaultTimeouts(),
			Seat: founder.seat("").ID(), Key: founder.priv,
			Now: func() time.Time { return time.UnixMilli(net.now()) },
			Notice: func(event string, err error) {
				net.notices = append(net.notices, fmt.Sprintf("%s: %s (%v)", created.name, event, err))
			},
		}
		if customize != nil {
			customize(position, created, &config)
		}
		engine, err := NewEngine(config)
		if err != nil {
			t.Fatalf("engine: %v", err)
		}
		created.engine = engine
		net.nodes = append(net.nodes, created)
	}
	return net
}

// start brings every node to height one.
func (n *network) start() {
	n.t.Helper()
	for index := range n.nodes {
		n.startOne(index)
	}
}

// startOne brings a single node to height one, for a test whose nodes do not
// all start at the same moment.
func (n *network) startOne(index int) {
	n.t.Helper()
	participant := n.nodes[index]
	actions, err := participant.engine.Start(Header{}, nil, nil)
	if err != nil {
		n.t.Fatalf("%s start: %v", participant.name, err)
	}
	n.dispatch(index, actions)
}

// settle runs the network until it goes quiet, for a test that needs a node to
// get as far as it can on its own.
func (n *network) settle(limit int) {
	n.t.Helper()
	for steps := 0; steps < limit && n.step(); steps++ {
	}
}

// dispatch turns one node's actions into network traffic and bookkeeping.
func (n *network) dispatch(from int, actions []Action) {
	n.t.Helper()
	for _, action := range actions {
		switch typed := action.(type) {
		case SendProposal:
			n.sendProposal(from, typed.Proposal)
		case RelayProposal:
			n.sendProposal(from, typed.Proposal)
		case SendVote:
			n.sendVote(from, typed.Vote)
		case RelayVote:
			n.sendVote(from, typed.Vote)
		case SetTimeout:
			n.timers = append(n.timers, timer{node: from, height: typed.Height, round: typed.Round, step: typed.Step})
		case Faulted:
			n.faults = append(n.faults, typed.Evidence)
		case Decided:
			n.onDecided(from, typed)
		}
	}
}

func (n *network) sendProposal(from int, proposal *Proposal) {
	if n.offline[from] {
		return
	}
	for to := range n.nodes {
		if to != from && !n.offline[to] && !n.deaf[to] && n.linked(from, to) {
			n.queue = append(n.queue, envelope{to: to, proposal: proposal})
		}
	}
}

func (n *network) sendVote(from int, vote Vote) {
	if n.offline[from] {
		return
	}
	for to := range n.nodes {
		if to != from && !n.offline[to] && !n.deaf[to] && n.linked(from, to) {
			copied := vote
			n.queue = append(n.queue, envelope{to: to, vote: &copied})
		}
	}
}

// onDecided records a commit and starts the node on the next height.
func (n *network) onDecided(index int, decided Decided) {
	n.t.Helper()
	participant := n.nodes[index]
	hash := decided.Block.Header.BlockHash()
	height := decided.Block.Header.Height

	// Every node must commit the same block at the same height. This is the
	// property the whole design exists to provide, so it is asserted on every
	// commit rather than at the end.
	for _, other := range n.nodes {
		if existing, seen := other.committed[height]; seen && existing != hash {
			n.t.Fatalf("height %d committed as %s by %s and as %s by %s",
				height, hash.Short(), participant.name, existing.Short(), other.name)
		}
	}
	participant.committed[height] = hash

	// Drop the transactions this block consumed from the node's mempool.
	included := make(map[Hash]struct{}, len(decided.Block.Txs))
	for _, tx := range decided.Block.Txs {
		digest, err := tx.TxHash()
		if err != nil {
			n.t.Fatalf("hashing an included transaction: %v", err)
		}
		included[digest] = struct{}{}
	}
	remaining := participant.mempool[:0]
	for _, tx := range participant.mempool {
		digest, err := tx.TxHash()
		if err != nil {
			n.t.Fatalf("hashing a pending transaction: %v", err)
		}
		if _, used := included[digest]; !used {
			remaining = append(remaining, tx)
		}
	}
	participant.mempool = append([]Tx(nil), remaining...)

	previousSet := participant.engine.SeatSet()
	participant.parent = decided.Block.Header
	participant.lastCommit = decided.Commit
	participant.parentSet = previousSet

	actions, err := participant.engine.Start(participant.parent, participant.lastCommit, participant.parentSet)
	if err != nil {
		n.t.Fatalf("%s starting height %d: %v", participant.name, height+1, err)
	}
	n.dispatch(index, actions)
}

// step processes one pending message, or fires one timeout if the network has
// gone quiet. It reports whether there was anything to do.
//
// Nothing here sleeps: the harness is driven entirely by messages, so a
// passing test cannot be a race that happened to go the right way.
func (n *network) step() bool {
	n.t.Helper()
	if len(n.queue) > 0 {
		next := n.queue[0]
		n.queue = n.queue[1:]
		participant := n.nodes[next.to]
		var actions []Action
		var err error
		if next.proposal != nil {
			actions, err = participant.engine.ReceiveProposal(next.proposal)
		} else {
			actions, err = participant.engine.ReceiveVote(*next.vote)
		}
		if err != nil {
			n.t.Fatalf("%s rejected a message from an honest peer: %v", participant.name, err)
		}
		n.dispatch(next.to, actions)
		return true
	}
	if len(n.timers) == 0 {
		// A quiet network is not necessarily a finished one: a message may
		// have been lost, and the real nodes re-state what they are standing
		// behind on a ticker. Doing the same here is what lets a test tell a
		// chain that recovers from one apart from a chain that has stopped.
		return n.restate()
	}
	fired := n.timers[0]
	n.timers = n.timers[1:]
	if n.offline[fired.node] {
		return true
	}
	participant := n.nodes[fired.node]
	actions, err := participant.engine.OnTimeout(fired.height, fired.round, fired.step)
	if err != nil {
		n.t.Fatalf("%s timeout at height %d round %d: %v", participant.name, fired.height, fired.round, err)
	}
	n.dispatch(fired.node, actions)
	return true
}

// restate has every node repeat its current proposal and votes, the way the
// real node's restate ticker does. It reports whether that produced any
// traffic, and it is budgeted so a genuinely dead chain still fails the test
// instead of looping.
func (n *network) restate() bool {
	if n.restates >= 200 {
		return false
	}
	n.restates++
	before := len(n.queue)
	for index, participant := range n.nodes {
		if n.offline[index] {
			continue
		}
		n.dispatch(index, participant.engine.Restate())
	}
	return len(n.queue) > before
}

// reached reports whether every node has committed a height.
func (n *network) reached(height uint64) bool {
	for _, participant := range n.nodes {
		if _, seen := participant.committed[height]; !seen {
			return false
		}
	}
	return true
}

// runTo drives the network until every node has committed the given height.
// A healthy chain always has more work to do, so the stop condition has to be
// checked inside the loop rather than by waiting for the network to go idle.
func (n *network) runTo(height uint64) {
	n.t.Helper()
	if n.reached(height) {
		return
	}
	for steps := 0; steps < n.maxSteps; steps++ {
		if !n.step() {
			n.t.Fatalf("network stalled before height %d (heights reached: %s)", height, n.heights())
		}
		if n.reached(height) {
			return
		}
	}
	n.t.Fatalf("height %d not reached in %d steps (heights reached: %s)", height, n.maxSteps, n.heights())
}

// runUntil drives the chain until a condition about committed state holds.
//
// Waiting for a number of blocks is not enough: when runTo returns, the next
// few proposals have already been built and are in flight, so they still
// carry the state of the world as it was. A test that changes something and
// then counts blocks can therefore assert against a block built before the
// change. Waiting on the state itself has no such window.
func (n *network) runUntil(what string, satisfied func() bool) {
	n.t.Helper()
	if satisfied() {
		return
	}
	for steps := 0; steps < n.maxSteps; steps++ {
		if !n.step() {
			n.t.Fatalf("network stalled waiting for %s (heights reached: %s)", what, n.heights())
		}
		if satisfied() {
			return
		}
	}
	n.t.Fatalf("%s did not happen in %d steps (heights reached: %s)\nlast notices:\n  %s",
		what, n.maxSteps, n.heights(), strings.Join(n.lastNotices(6), "\n  "))
}

// everyNode reports whether a condition holds on every node's state.
func (n *network) everyNode(check func(*node) bool) func() bool {
	return func() bool {
		for _, participant := range n.nodes {
			if !check(participant) {
				return false
			}
		}
		return true
	}
}

// hasStake is satisfied once a node's state records an address at a unit count.
func hasStake(address string, units uint64) func(*node) bool {
	return func(participant *node) bool {
		account, found, err := participant.state.Stake(address)
		return err == nil && found && account.Units == units
	}
}

// seatCount is satisfied once a node's voting set is a given size.
func seatCount(size int) func(*node) bool {
	return func(participant *node) bool {
		set, err := participant.state.SeatSet()
		return err == nil && set.Len() == size
	}
}

// top is the highest height any node has committed. A target must be beyond
// it to mean anything: the harness runs ahead of the height last asked for, so
// a test that names an absolute height may be asserting about the past.
func (n *network) top() uint64 {
	var highest uint64
	for _, participant := range n.nodes {
		for height := range participant.committed {
			if height > highest {
				highest = height
			}
		}
	}
	return highest
}

// advance runs the chain a number of blocks past wherever it has got to.
func (n *network) advance(blocks uint64) {
	n.t.Helper()
	n.runTo(n.top() + blocks)
}

func (n *network) heights() string {
	out := ""
	for _, participant := range n.nodes {
		var top uint64
		for height := range participant.committed {
			if height > top {
				top = height
			}
		}
		out += fmt.Sprintf("%s=%d ", participant.name, top)
	}
	return out
}

// submit puts a transaction into every node's mempool, as gossip would.
func (n *network) submit(tx Tx) {
	for _, participant := range n.nodes {
		participant.mempool = append(participant.mempool, tx)
	}
}

// onEachL2 applies a change to every node's view of the asset layer.
func (n *network) onEachL2(change func(*fakeL2)) {
	for _, participant := range n.nodes {
		change(participant.l2)
	}
}

func (n *network) set(index int) *SeatSet {
	n.t.Helper()
	set, err := n.nodes[index].state.SeatSet()
	if err != nil {
		n.t.Fatalf("%s voting set: %v", n.nodes[index].name, err)
	}
	return set
}

// TestFourNodesAgree is the baseline: a weighted BFT set that commits blocks.
func TestFourNodesAgree(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	net := newNetwork(t, founders, func(f *fakeL2) { f.head = 9_841_772 })
	net.start()
	net.runTo(5)

	for _, participant := range net.nodes {
		if len(participant.committed) < 5 {
			t.Fatalf("%s committed %d blocks, want 5", participant.name, len(participant.committed))
		}
	}
	set := net.set(0)
	if set.Len() != 4 || set.Total() != 90 {
		t.Fatalf("voting set is %d seats with %d power, want 4 and 90", set.Len(), set.Total())
	}
	if len(net.faults) != 0 {
		t.Fatalf("honest network produced %d equivocation reports", len(net.faults))
	}
}

// TestSeatChangesWhileTheChainRuns is requirement one on a running chain. The
// set gains a seat and loses another while blocks keep being committed, and
// every node stays in agreement throughout.
func TestSeatChangesWhileTheChainRuns(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	net := newNetwork(t, founders, func(f *fakeL2) { f.head = 9_841_772 })
	net.start()
	net.advance(3)

	if got := net.set(0).Len(); got != 4 {
		t.Fatalf("set starts with %d seats, want 4", got)
	}

	// A newcomer stakes 12 units on the asset layer, visible to every node.
	newcomer := newHolder(t)
	net.onEachL2(func(f *fakeL2) { f.stake(newcomer.address, 12, 9_841_800) })
	net.onEachL2(func(f *fakeL2) { f.head = 9_841_810 })
	net.runUntil("the new stake reaches every node",
		net.everyNode(hasStake(newcomer.address, 12)))

	// The newcomer claims its seat. One transaction, mid-flight.
	net.submit(registerSeatTx(t, newcomer, 0, "newcomer"))
	net.runUntil("the newcomer joins the voting set", net.everyNode(seatCount(5)))

	set := net.set(0)
	if set.Len() != 5 || set.Total() != 102 {
		t.Fatalf("after the seat change the set is %d seats with %d power, want 5 and 102",
			set.Len(), set.Total())
	}
	if !set.Has(newcomer.seat("").ID()) {
		t.Fatal("the newcomer is not in the voting set")
	}

	// A founder gives its seat up, again while the chain is running.
	leaver := founders[2]
	body := &RemoveSeat{PubKey: leaver.seat("").PubKey}
	tx, err := NewTx(testChainID, leaver.signer(), 0, body, SignWithEd25519(leaver.priv))
	if err != nil {
		t.Fatalf("remove seat tx: %v", err)
	}
	net.submit(tx)
	net.runUntil("the departing seat leaves the voting set", net.everyNode(seatCount(4)))

	set = net.set(0)
	if set.Len() != 4 || set.Total() != 82 {
		t.Fatalf("after the departure the set is %d seats with %d power, want 4 and 82",
			set.Len(), set.Total())
	}
	if set.Has(leaver.seat("").ID()) {
		t.Fatal("the departed seat is still in the voting set")
	}

	// And the chain keeps committing on the new set.
	target := net.top() + 3
	net.runTo(target)
	for _, participant := range net.nodes {
		if _, seen := participant.committed[target]; !seen {
			t.Fatalf("%s stopped committing after the set changed", participant.name)
		}
	}
	if len(net.faults) != 0 {
		t.Fatalf("set changes produced %d equivocation reports", len(net.faults))
	}
}

// TestStakeAloneMovesVotingPower is requirement two on a running chain: a
// balance moves on the asset layer and consensus weight follows it, with no
// transaction submitted to this chain at all.
func TestStakeAloneMovesVotingPower(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	net := newNetwork(t, founders, func(f *fakeL2) { f.head = 9_841_772 })
	net.start()
	net.advance(3)

	topped := founders[3] // 15 units at genesis
	if got := net.set(0).Power(topped.seat("").ID()); got != 15 {
		t.Fatalf("seat starts with %d power, want 15", got)
	}

	net.onEachL2(func(f *fakeL2) { f.topUp(topped.address, 1, 16, 9_841_900) })
	net.onEachL2(func(f *fakeL2) { f.head = 9_841_910 })
	net.runUntil("the top-up reaches every node",
		net.everyNode(hasStake(topped.address, 16)))

	for index := range net.nodes {
		set := net.set(index)
		if got := set.Power(topped.seat("").ID()); got != 16 {
			t.Fatalf("%s gives the seat %d power, want 16", net.nodes[index].name, got)
		}
		if set.Total() != 91 {
			t.Fatalf("%s totals %d power, want 91", net.nodes[index].name, set.Total())
		}
	}
}

// TestChainRefusesFactsTheSetCannotConfirm is the other half of requirement
// two, and the part that makes the link worth anything.
//
// One seat's view of the asset layer contains a stake nobody else can see. It
// proposes anchors carrying that stake, and the rest of the set refuses to
// vouch for them. The chain keeps committing without it, and the stake that
// only one node could see never becomes voting power anywhere — including on
// the node that saw it.
func TestChainRefusesFactsTheSetCannotConfirm(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	net := newNetwork(t, founders, func(f *fakeL2) { f.head = 9_841_772 })
	net.start()
	net.advance(2)

	// The divergence is given to the smallest seat (15 of 90 power), so the
	// remaining 75 still clears the 61 a quorum needs and the chain has
	// liveness to demonstrate. A third of the power behind a false view would
	// correctly halt the chain instead, which is not what this test is for.
	phantom := newHolder(t)
	net.nodes[3].l2.stake(phantom.address, 50, 9_841_800)
	net.onEachL2(func(f *fakeL2) { f.head = 9_841_810 })

	before := net.top()
	net.runUntil("the chain commits past the divergence", func() bool { return net.top() > before+4 })

	for _, participant := range net.nodes {
		if _, found, err := participant.state.Stake(phantom.address); err != nil || found {
			t.Fatalf("%s wrote a stake only one node could see (found=%v err=%v)",
				participant.name, found, err)
		}
		set, err := participant.state.SeatSet()
		if err != nil {
			t.Fatalf("%s voting set: %v", participant.name, err)
		}
		if set.Total() != 90 {
			t.Fatalf("%s voting power moved to %d on an unconfirmed fact, want 90",
				participant.name, set.Total())
		}
	}

	// The refusals must actually have happened, or this test proves nothing.
	var refusals int
	for _, notice := range net.notices {
		if strings.Contains(notice, "own view of the asset layer") {
			refusals++
		}
	}
	if refusals == 0 {
		t.Fatal("no node ever refused an anchor, so the asset-layer check was never exercised")
	}
}

// TestEquivocationIsProvedAndReported checks that a seat signing two different
// votes in one step is caught, named, and does not stop the round.
func TestEquivocationIsProvedAndReported(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	net := newNetwork(t, founders, func(f *fakeL2) { f.head = 9_841_772 })
	net.start()
	net.advance(2)

	target := net.nodes[0]
	liar := founders[1]
	height := target.engine.Height()
	round := target.engine.Round()

	first := Vote{ChainID: testChainID, Height: height, Round: round, Type: Prevote,
		Block: HashBytes([]byte("one")), Seat: liar.seat("").ID()}
	if err := first.Sign(liar.priv); err != nil {
		t.Fatalf("signing: %v", err)
	}
	second := first
	second.Block = HashBytes([]byte("another"))
	if err := second.Sign(liar.priv); err != nil {
		t.Fatalf("signing: %v", err)
	}

	if _, err := target.engine.ReceiveVote(first); err != nil {
		t.Fatalf("first vote rejected: %v", err)
	}
	actions, err := target.engine.ReceiveVote(second)
	if err != nil {
		t.Fatalf("the second vote should be reported, not returned as an error: %v", err)
	}
	var evidence *Equivocation
	for _, action := range actions {
		if faulted, ok := action.(Faulted); ok {
			captured := faulted.Evidence
			evidence = &captured
		}
	}
	if evidence == nil {
		t.Fatal("a seat voted twice and nothing was reported")
	}
	if evidence.Seat != liar.seat("").ID() {
		t.Fatalf("evidence names %s, want %s", evidence.Seat.Short(), liar.seat("").ID().Short())
	}
	if evidence.First.Block == evidence.Then.Block {
		t.Fatal("evidence does not show two different blocks")
	}

	// And the chain carries on.
	net.advance(2)
}

// TestOneNodeOffline checks liveness when a seat simply stops: the remaining
// power still clears the quorum, so the chain keeps committing.
func TestOneNodeOffline(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	net := newNetwork(t, founders, func(f *fakeL2) { f.head = 9_841_772 })
	net.start()
	net.advance(2)

	// Drop the 15-power seat. 75 of 90 remains, against a quorum of 61.
	net.offline = map[int]bool{3: true}
	before := net.top()
	net.runUntil("the chain commits without the offline seat", func() bool { return net.top() > before+5 })

	for index, participant := range net.nodes {
		if index == 3 {
			continue
		}
		if _, seen := participant.committed[before+5]; !seen {
			t.Fatalf("%s stopped committing while a minority was offline", participant.name)
		}
	}
}

// TestSeatJoinsWithStakeOlderThanTheChain is the case the first live run
// exposed. A newcomer's stake was deposited long before this chain existed, so
// no anchor will ever carry those events. The chain has to be able to read the
// balance outright, and two thirds of the power has to confirm the reading.
func TestSeatJoinsWithStakeOlderThanTheChain(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	newcomer := newHolder(t)
	net := newNetwork(t, founders, func(f *fakeL2) {
		f.head = 9_841_772
		// Staked before this chain's genesis: a balance with no log in range.
		f.seed(newcomer.address, 12)
	})
	net.start()
	net.advance(2)

	if _, found, err := net.nodes[0].state.Stake(newcomer.address); err != nil || found {
		t.Fatalf("the chain knew a balance it was never told about (found=%v err=%v)", found, err)
	}

	net.submit(registerSeatTx(t, newcomer, 0, "newcomer"))
	net.runUntil("the newcomer's older stake is read and becomes power",
		net.everyNode(seatCount(5)))

	for index, participant := range net.nodes {
		set, err := participant.state.SeatSet()
		if err != nil {
			t.Fatalf("%s voting set: %v", participant.name, err)
		}
		if got := set.Power(newcomer.seat("").ID()); got != 12 {
			t.Fatalf("%s gives the newcomer %d power, want 12", net.nodes[index].name, got)
		}
		if set.Total() != 102 {
			t.Fatalf("%s totals %d power, want 102", participant.name, set.Total())
		}
	}
	// And the chain keeps going on the larger set.
	net.advance(3)
}

// TestDirectReadsAreConfinedToWhatStateOwes checks that reading a balance
// outright is not a way for a proposer to write any balance it likes.
func TestDirectReadsAreConfinedToWhatStateOwes(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	net := newNetwork(t, founders, func(f *fakeL2) { f.head = 9_841_772 })
	net.start()
	net.advance(2)

	// No seat is owed a reading: every founder's balance is in genesis.
	owed, err := RequiredPositions(net.nodes[0].state)
	if err != nil {
		t.Fatalf("required readings: %v", err)
	}
	if len(owed) != 0 {
		t.Fatalf("state owes %d readings on a chain whose every seat is funded", len(owed))
	}

	// An anchor that reads a balance anyway must be refused by the state
	// machine, whatever the proposer claims to have seen.
	stranger := newHolder(t)
	head, err := net.nodes[0].state.Anchor()
	if err != nil {
		t.Fatalf("anchor head: %v", err)
	}
	sneaky := Anchor{
		Contract: testContract, Height: head.Height, Hash: head.Hash,
		Positions: []StakePosition{{
			Account: stranger.address, Staked: "9999000000000000000000",
			Units: 999, Available: 999,
		}},
	}
	if err := sneaky.Validate(head); err != nil {
		t.Fatalf("the anchor should be well formed on its own terms: %v", err)
	}
	next := net.nodes[0].engine.Height()
	bogus := block(t, Header{Height: next, Time: net.now()}, nil, sneaky)
	if _, err := Apply(net.nodes[0].state, net.genesis, bogus); err == nil {
		net.nodes[0].state.Store().Rollback()
		t.Fatal("a proposer invented a balance and the state machine took it")
	}
	net.nodes[0].state.Store().Rollback()
}

// TestAHeightSurvivesAStaggeredStart is the case a single-host rehearsal
// cannot produce and a real network produces within seconds.
//
// The first node's process comes up before its peers are listening, so its
// proposal and its prevote are not delayed but lost. Every node then holds
// part of the round and none holds enough of it: a node only arms a timeout
// once its own round has been voted on by a quorum, so with one vote missing
// there is nothing left to wake anybody. The chain does not fail, it goes
// silent -- which is exactly what three nodes on three continents did before
// the nodes started re-stating what they had already said.
func TestAHeightSurvivesAStaggeredStart(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t)}
	net := newNetwork(t, founders, func(f *fakeL2) { f.head = 9_841_772 })

	net.offline[1], net.offline[2] = true, true
	net.startOne(0)
	net.settle(50)
	if height := net.nodes[0].engine.Height(); height != 1 {
		t.Fatalf("the first node is deciding height %d, want 1", height)
	}

	// The other two processes come up. Nothing sent before this moment exists
	// any more, which is the whole point: a retry has to come from the sender.
	net.queue = nil
	net.restates = 0
	net.offline[1], net.offline[2] = false, false
	net.startOne(1)
	net.startOne(2)

	net.runTo(3)
	for _, participant := range net.nodes {
		if _, committed := participant.committed[3]; !committed {
			t.Fatalf("%s never committed height 3 (heights reached: %s)", participant.name, net.heights())
		}
	}
}

// TestANodeBehindOnRoundsJoinsTheSetsRound covers the other half of the same
// hole. Re-stating a vote only helps a node that is in the round the vote
// belongs to; a node that missed a round entirely would keep waiting for
// votes at a round the set has left. It joins a later round only on proof
// that an honest seat is already there, which in stake-weighted terms is
// power beyond what a quorum can do without.
func TestANodeBehindOnRoundsJoinsTheSetsRound(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	net := newNetwork(t, founders, func(f *fakeL2) { f.head = 9_841_772 })
	// 30, 25, 20 and 15 units: 90 power, a quorum of 61, so 29 is what a
	// quorum can do without and 30 is proof that it cannot.
	set, err := net.genesis.SeatSet()
	if err != nil {
		t.Fatalf("genesis voting set: %v", err)
	}
	if set.Total() != 90 || set.Quorum() != 61 {
		t.Fatalf("set holds %d power with a quorum of %d, want 90 and 61", set.Total(), set.Quorum())
	}

	// Only the largest seat is running; it gets as far as one prevote and
	// then has nothing to wait on but votes that will never come.
	net.offline[1], net.offline[2], net.offline[3] = true, true, true
	net.startOne(0)
	net.settle(50)
	behind := net.nodes[0].engine
	if step := behind.Step(); step != StepPrevote {
		t.Fatalf("the running node is at step %s, want prevote", step)
	}
	if round := behind.Round(); round != 0 {
		t.Fatalf("the running node is at round %d, want 0", round)
	}

	// One seat of 15 at a later round proves nothing: a quorum does not need
	// it, so it could be the one seat that is lying.
	net.dispatch(0, receive(t, behind, voteAt(t, net.nodes[3].holder, 1, 4, Prevote)))
	if round := behind.Round(); round != 0 {
		t.Fatalf("moved to round %d on one seat's word", round)
	}

	// A second seat takes it to 35, past the 29 a quorum can do without, so
	// at least one of the two is honestly at that round.
	net.dispatch(0, receive(t, behind, voteAt(t, net.nodes[2].holder, 1, 4, Prevote)))
	if round := behind.Round(); round != 4 {
		t.Fatalf("stayed at round %d while the set was at 4", round)
	}
}

// voteAt signs a vote for nothing, which is all these tests need: what is
// being proved is where a round stands, not what it decided.
func voteAt(t *testing.T, by holder, height uint64, round uint32, kind VoteType) Vote {
	t.Helper()
	vote := Vote{ChainID: testChainID, Height: height, Round: round, Type: kind,
		Block: ZeroHash, Seat: by.seat("").ID()}
	if err := vote.Sign(by.priv); err != nil {
		t.Fatalf("signing a vote: %v", err)
	}
	return vote
}

func receive(t *testing.T, engine *Engine, vote Vote) []Action {
	t.Helper()
	actions, err := engine.ReceiveVote(vote)
	if err != nil {
		t.Fatalf("an honest vote was refused: %v", err)
	}
	return actions
}

// TestBrokenLinksAreBridgedByRelay cuts the heaviest seat off from two of the
// other three. No node can then hear a quorum directly -- node 0 hears 45 of
// 90 power and the rest 60, against 61 needed -- so without relaying the chain
// stops. Every message still reaches every node through the one seat that can
// talk to both sides.
func TestBrokenLinksAreBridgedByRelay(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	net := newNetwork(t, founders, nil)
	net.cut[[2]int{0, 1}] = true
	net.cut[[2]int{0, 2}] = true
	net.start()
	net.runTo(6)
}
