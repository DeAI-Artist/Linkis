package chain

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/P-HOW/linkis/internal/canonicaljson"
)

// Step is how far a round has got.
type Step uint8

const (
	StepPropose Step = iota
	StepPrevote
	StepPrecommit
)

func (s Step) String() string {
	switch s {
	case StepPropose:
		return "propose"
	case StepPrevote:
		return "prevote"
	case StepPrecommit:
		return "precommit"
	default:
		return "unknown"
	}
}

// Proposal carries a block from its proposer.
type Proposal struct {
	Round uint32 `json:"round"`
	// POLRound names the earlier round whose prevote quorum justifies
	// re-proposing a block that was locked there. It is -1 for a fresh block.
	// Without it, a set that locked on a block in one round could never be
	// shown that it is safe to move to another.
	POLRound  int32  `json:"pol_round"`
	Seat      SeatID `json:"seat"`
	Block     *Block `json:"block"`
	Signature Sig    `json:"signature"`
}

type proposalSignForm struct {
	Block    Hash   `json:"block"`
	ChainID  string `json:"chain_id"`
	Height   uint64 `json:"height"`
	POLRound int32  `json:"pol_round"`
	Round    uint32 `json:"round"`
	Seat     SeatID `json:"seat"`
}

// SignBytes is what a proposer signs: the block's identity, not its body, so a
// proposal signature cannot be detached and reused for a different body.
func (p Proposal) SignBytes(chainID string) ([]byte, error) {
	if p.Block == nil {
		return nil, errors.New("proposal carries no block")
	}
	return canonicaljson.Marshal(proposalSignForm{
		Block: p.Block.Header.BlockHash(), ChainID: chainID, Height: p.Block.Header.Height,
		POLRound: p.POLRound, Round: p.Round, Seat: p.Seat,
	})
}

// Sign fills in the proposer's signature.
func (p *Proposal) Sign(chainID string, key ed25519.PrivateKey) error {
	message, err := p.SignBytes(chainID)
	if err != nil {
		return err
	}
	p.Signature = ed25519.Sign(key, message)
	return nil
}

// Verify checks the proposal came from the seat it names.
func (p Proposal) Verify(chainID string, set *SeatSet) error {
	seat, ok := set.Seat(p.Seat)
	if !ok {
		return fmt.Errorf("proposer %s holds no voting power at this height", p.Seat.Short())
	}
	key, err := seat.VerifyKey()
	if err != nil {
		return err
	}
	message, err := p.SignBytes(chainID)
	if err != nil {
		return err
	}
	if !ed25519.Verify(key, message, p.Signature) {
		return fmt.Errorf("proposal signature from %s does not verify", p.Seat.Short())
	}
	return nil
}

// Action is something the engine wants the node to do.
//
// The engine performs no I/O of its own: it is a deterministic function from
// events to actions. That is what lets a four-node network run inside one test
// process, with no sockets, no clocks and no sleeping to paper over races.
type Action interface{ isAction() }

// SendProposal asks for a proposal to be gossiped.
type SendProposal struct{ Proposal *Proposal }

// SendVote asks for a vote to be gossiped.
type SendVote struct{ Vote Vote }

// SetTimeout asks for a timeout to be delivered back later. A timeout for a
// step the engine has already left is ignored when it arrives.
type SetTimeout struct {
	Height uint64
	Round  uint32
	Step   Step
	Delay  time.Duration
}

// Decided reports a committed block.
type Decided struct {
	Block  *Block
	Commit *Commit
	Root   Hash
}

// Faulted reports proven misbehaviour. It is surfaced rather than swallowed:
// equivocation is the one fault that can be proved, and a chain that notices
// it and says nothing has thrown away the evidence.
type Faulted struct{ Evidence Equivocation }

// RelayProposal asks for another seat's proposal to be passed on. It is
// returned the first time a node takes in a proposal it did not make.
type RelayProposal struct{ Proposal *Proposal }

// RelayVote asks for another seat's vote to be passed on, the first time this
// node counts it.
//
// Without relaying, a vote reached only the nodes its signer could reach
// itself, so every pair of nodes needed a working link of its own: one broken
// link between two seats whose power every quorum needed stopped the chain.
// A node passes on each message once, the first time it counts it, so a
// message crosses every link at most once per node and floods the set
// without looping.
type RelayVote struct{ Vote Vote }

func (SendProposal) isAction()  {}
func (SendVote) isAction()      {}
func (RelayProposal) isAction() {}
func (RelayVote) isAction()     {}
func (SetTimeout) isAction()    {}
func (Decided) isAction()       {}
func (Faulted) isAction()       {}

// Builder assembles the body of a block when this node is the proposer.
type Builder interface {
	// required names the balances this block is owed a direct reading of.
	Propose(height uint64, head AnchorHead, required []string) ([]Tx, Anchor, error)
}

// AnchorChecker confirms an anchor against this node's own view of the asset
// layer.
//
// This interface is the link between the two chains, and the reason there is no
// observer process any more. A seat calls it before prevoting, so an asset-layer
// fact only enters state once two thirds of the voting power has independently
// seen it. A node that cannot reach its own endpoint prevotes nil: it declines
// to vouch for what it has not checked, rather than trusting the proposer.
type AnchorChecker interface {
	CheckAnchor(parent AnchorHead, required []string, anchor Anchor) error
}

// CommittedAnchorChecker judges the anchor of a block a quorum has already
// committed, which a node meets when it syncs rather than votes.
//
// The question is narrower than CheckAnchor's. A vote decides what the chain
// will say, so it insists on every fact; a committed block has been said, and
// the only thing worth refusing in it is a fact that is false in the unsafe
// direction. An anchor that admits it does not know the staked total is never
// that: an unknown total makes nothing claimable. Blocks built before nodes
// read the total say exactly that, and refusing them would leave the chain
// impossible to sync from genesis.
type CommittedAnchorChecker interface {
	CheckCommittedAnchor(parent AnchorHead, required []string, anchor Anchor) error
}

// maxClockDrift is how far ahead of a voter's clock a proposed block may be
// dated.
const maxClockDrift = 30 * time.Second

// Timeouts shape how long a round waits at each step before giving up on it.
type Timeouts struct {
	Propose        time.Duration
	ProposeDelta   time.Duration
	Prevote        time.Duration
	PrevoteDelta   time.Duration
	Precommit      time.Duration
	PrecommitDelta time.Duration
	Commit         time.Duration
}

// DefaultTimeouts are deliberately unhurried: a late block costs latency, a
// premature round change costs agreement.
func DefaultTimeouts() Timeouts {
	return Timeouts{
		Propose: 3 * time.Second, ProposeDelta: 500 * time.Millisecond,
		Prevote: time.Second, PrevoteDelta: 500 * time.Millisecond,
		Precommit: time.Second, PrecommitDelta: 500 * time.Millisecond,
		Commit: 500 * time.Millisecond,
	}
}

// forStep is the wait at a step of a height's round, counted from its first.
func (t Timeouts) forStep(step Step, round uint32) time.Duration {
	switch step {
	case StepPropose:
		return t.Propose + time.Duration(round)*t.ProposeDelta
	case StepPrevote:
		return t.Prevote + time.Duration(round)*t.PrevoteDelta
	default:
		return t.Precommit + time.Duration(round)*t.PrecommitDelta
	}
}

// Engine drives one node's participation in consensus.
//
// It is not safe for concurrent use; the node that owns it serializes events
// into it. Keeping it single-threaded is what makes the round logic auditable:
// every state change happens in one of the enter* methods below.
type Engine struct {
	chainID  string
	genesis  Genesis
	state    *State
	builder  Builder
	anchors  AnchorChecker
	timeouts Timeouts
	now      func() time.Time

	// idle is EngineConfig.Idle; waiting is set while a height is held.
	idle    bool
	waiting bool

	// seat is empty on a node that follows the chain without voting.
	seat    SeatID
	key     ed25519.PrivateKey
	notice  func(string, error)
	persist func(*Block, *Commit, *SeatSet) error
	ledger  VoteLedger

	height uint64
	round  uint32
	step   Step
	// first is the round every height begins at: zero, except for a seat of a
	// chain that was brought back from a copy. See revival.go.
	first uint32

	// set is the voting set for the height being decided; parentSet is the one
	// that decided the parent, and is what the parent's commit verifies
	// against. Keeping both is necessary precisely because the set may have
	// changed between the two heights.
	set       *SeatSet
	parentSet *SeatSet

	parent     Header
	lastCommit *Commit

	proposals  map[uint32]*Proposal
	prevotes   map[uint32]*tally
	precommits map[uint32]*tally

	lockedBlock *Block
	lockedRound int32
	validBlock  *Block
	validRound  int32

	// staged is the block currently applied to the store but not committed.
	staged     Hash
	stagedRoot Hash
	hasStaged  bool
	// settled records that this height has already been committed, in the
	// window between the commit and the start of the next height. A node
	// paces its blocks, so that window is real, and a late precommit
	// arriving inside it would otherwise try to commit the height a second
	// time and fail against its own state.
	settled bool
}

// EngineConfig is what a node needs to take part.
type EngineConfig struct {
	Genesis  Genesis
	State    *State
	Builder  Builder
	Anchors  AnchorChecker
	Timeouts Timeouts
	// Seat and Key are empty on a follower.
	Seat SeatID
	Key  ed25519.PrivateKey
	Now  func() time.Time
	// Notice reports why this node declined to do something. Declining is
	// normal and safe, but it is never uninteresting: a seat that keeps
	// refusing to prevote, or a proposer that cannot build, is the single most
	// useful thing an operator can be told. Swallowing it would turn a
	// diagnosable fault into a chain that is merely slow for no stated reason.
	Notice func(event string, err error)
	// Persist stores a decided block. It runs before the state commit, so a
	// crash between the two leaves a block on disk that can be replayed,
	// rather than state that has moved past a block nobody kept.
	Persist func(block *Block, commit *Commit, seats *SeatSet) error
	// Votes remembers what this seat has signed across restarts. Without it
	// a restarted seat can sign two different votes at one point and be
	// slashed for it.
	Votes VoteLedger
	// Idle holds each new height without proposing or arming a timeout until
	// Wake is called or a verified proposal or vote for it arrives. The node
	// wakes it when there is work or a heartbeat is due, so a quiet chain
	// stops making empty blocks instead of making one every interval.
	Idle bool
}

// NewEngine starts an engine at the height after the state it is given.
func NewEngine(config EngineConfig) (*Engine, error) {
	if config.State == nil {
		return nil, errors.New("engine needs chain state")
	}
	if config.Builder == nil {
		return nil, errors.New("engine needs a block builder")
	}
	if config.Anchors == nil {
		return nil, errors.New("engine needs an asset-layer checker: without one it would be trusting proposers")
	}
	if err := config.Genesis.Validate(); err != nil {
		return nil, err
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	if config.Timeouts.Propose == 0 {
		config.Timeouts = DefaultTimeouts()
	}
	if config.Notice == nil {
		config.Notice = func(string, error) {}
	}
	if config.Persist == nil {
		config.Persist = func(*Block, *Commit, *SeatSet) error { return nil }
	}
	engine := &Engine{
		chainID: config.Genesis.Params.ChainID, genesis: config.Genesis,
		state: config.State, builder: config.Builder, anchors: config.Anchors,
		timeouts: config.Timeouts, now: config.Now,
		seat: config.Seat, key: config.Key, notice: config.Notice, persist: config.Persist,
		ledger:      config.Votes,
		idle:        config.Idle,
		lockedRound: -1, validRound: -1,
	}
	if ledger, ok := config.Votes.(interface{ FirstRound() uint32 }); ok {
		engine.first = ledger.FirstRound()
	}
	return engine, nil
}

// longestRounds is after how many rounds waits stop growing: half a minute past
// the first. A node that does not vote does not know where the heights of a
// chain that was brought back begin, and would wait for weeks.
const longestRounds = 60

// wait is how long to give a step of a round.
func (e *Engine) wait(step Step, round uint32) time.Duration {
	return e.timeouts.forStep(step, min(round-min(round, e.first), longestRounds))
}

// FirstRound is the round every height begins at.
func (e *Engine) FirstRound() uint32 { return e.first }

// Restate is everything this node is currently standing behind: the proposal
// it made for the round it is in, if it made one, and its own latest vote in
// each step of that round.
//
// Consensus messages here are sent once. A message that arrives while its
// recipient has nothing listening -- a peer whose process came up two seconds
// later, a dropped packet, a restart -- is simply gone, and the step it was
// needed for waits for it forever: a node only arms a timeout once its own
// round has been voted on by a quorum, so a single lost vote can leave every
// node parked in a different step with nothing left to wake any of them. The
// chain does not fail, it goes quiet, which is worse.
//
// Re-stating what this node has already said costs one small message per peer
// per tick and closes that hole without any new agreement rule: a repeated
// vote is the same vote, counted once, and a repeated proposal is compared to
// the one already held rather than treated as a second one.
func (e *Engine) Restate() []Action {
	if e.set == nil || !e.Voting() {
		return nil
	}
	var actions []Action
	if proposal, have := e.proposals[e.round]; have && proposal.Seat == e.seat {
		actions = append(actions, SendProposal{Proposal: proposal})
	}
	for _, store := range []map[uint32]*tally{e.prevotes, e.precommits} {
		counted := store[e.round]
		if counted == nil {
			continue
		}
		if vote, voted := counted.cast[e.seat]; voted {
			actions = append(actions, SendVote{Vote: vote})
		}
	}
	return actions
}

// Height reports the height being decided.
func (e *Engine) Height() uint64 { return e.height }

// Round reports the round being decided.
func (e *Engine) Round() uint32 { return e.round }

// Step reports how far the round has got.
func (e *Engine) Step() Step { return e.step }

// SeatSet reports the voting set for the height being decided.
func (e *Engine) SeatSet() *SeatSet { return e.set }

// Voting reports whether this node holds a seat at this height.
func (e *Engine) Voting() bool { return e.seat != "" && e.set != nil && e.set.Has(e.seat) }

// Start begins deciding the height after the given committed head. Pass a zero
// Header and nil commit to start from genesis.
func (e *Engine) Start(parent Header, lastCommit *Commit, parentSet *SeatSet) ([]Action, error) {
	e.parent = parent
	e.lastCommit = lastCommit
	e.parentSet = parentSet
	e.height = parent.Height + 1
	set, err := e.setFor(e.height)
	if err != nil {
		return nil, err
	}
	e.set = set
	e.settled = false
	e.discardStaged()
	if e.idle && e.mayWait() {
		e.waiting = true
		e.round, e.step = e.first, StepPropose
		return nil, nil
	}
	return e.enterRound(e.first)
}

// mayWait reports whether a new height may be held for work. It may not when
// this seat is already bound to something there, or has voted there: that is
// a restart in the middle of a height the rest of the set may be deciding.
func (e *Engine) mayWait() bool {
	e.proposals = make(map[uint32]*Proposal)
	e.prevotes = make(map[uint32]*tally)
	e.precommits = make(map[uint32]*tally)
	e.lockedBlock, e.lockedRound = nil, -1
	e.validBlock, e.validRound = nil, -1
	e.restoreBinding()
	if e.lockedBlock != nil || e.validBlock != nil || len(e.proposals) > 0 {
		return false
	}
	if ledger, ok := e.ledger.(interface{ VotedAt(uint64) bool }); ok && e.Voting() && ledger.VotedAt(e.height) {
		return false
	}
	return true
}

// Idle reports whether the engine is holding the current height for work.
func (e *Engine) Idle() bool { return e.waiting }

// Wake starts a held height. Nothing happens if the height is not held.
//
// Waking is always safe: it is exactly what a non-idle engine does the moment
// a height begins. Holding is what needs care, and a held height is let go by
// anything that shows another seat has started it, so no seat can wait on a
// height the rest of the set is already deciding.
func (e *Engine) Wake() ([]Action, error) {
	if !e.waiting {
		return nil, nil
	}
	e.waiting = false
	return e.enterRound(e.first)
}

// setFor derives the voting set for a height.
func (e *Engine) setFor(height uint64) (*SeatSet, error) {
	if height == 1 {
		// Genesis is applied while executing height one, so its set comes from
		// the file every node already has.
		return e.genesis.SeatSet()
	}
	return e.state.SeatSet()
}

func (e *Engine) discardStaged() {
	if e.hasStaged {
		e.state.Store().Rollback()
		e.hasStaged = false
		e.staged = ZeroHash
		e.stagedRoot = ZeroHash
	}
}

// enterRound resets the per-round state and either proposes or waits.
func (e *Engine) enterRound(round uint32) ([]Action, error) {
	e.waiting = false
	if e.proposals == nil || round == e.first {
		e.proposals = make(map[uint32]*Proposal)
		e.prevotes = make(map[uint32]*tally)
		e.precommits = make(map[uint32]*tally)
	}
	if round == e.first {
		e.lockedBlock, e.lockedRound = nil, -1
		e.validBlock, e.validRound = nil, -1
		e.restoreBinding()
	}
	e.round = round
	e.step = StepPropose

	actions := []Action{SetTimeout{
		Height: e.height, Round: round, Step: StepPropose,
		Delay: e.wait(StepPropose, round),
	}}
	if e.set.Proposer(e.height, round) != e.seat || !e.Voting() {
		// A round joined late may already hold its proposal: this node stored
		// it while it was behind, where it was not allowed to vote on it. If
		// it waited out the propose timeout now it would prevote nil for a
		// block it has in hand, and a round it could have decided would be
		// spent instead.
		if _, have := e.proposals[round]; have {
			followUp, err := e.tryPrevote()
			return append(actions, followUp...), err
		}
		return actions, nil
	}
	if held, have := e.proposals[round]; have && held.Seat == e.seat {
		// Proposed before a restart. The set may already hold it, and a
		// second, different proposal for the same round would be refused
		// by every node that does; re-sending the first costs nothing.
		actions = append(actions, SendProposal{Proposal: held})
		followUp, err := e.tryPrevote()
		if err != nil {
			return actions, err
		}
		return append(actions, followUp...), nil
	}
	proposal, err := e.makeProposal(round)
	if err != nil {
		// A proposer that cannot build a block says nothing and lets the round
		// time out. Proposing a block it knows to be bad would be worse.
		e.notice("declined to propose", err)
		return actions, nil
	}
	e.proposals[round] = proposal
	if err := e.bind(); err != nil {
		return actions, fmt.Errorf("keeping a proposal before sending it: %w", err)
	}
	actions = append(actions, SendProposal{Proposal: proposal})
	followUp, err := e.tryPrevote()
	if err != nil {
		return actions, err
	}
	return append(actions, followUp...), nil
}

// lockLedger is the vote ledger's lock keeping, when it has any.
func (e *Engine) lockLedger() LockLedger {
	if e.ledger == nil {
		return nil
	}
	ledger, _ := e.ledger.(LockLedger)
	return ledger
}

// bind keeps what this seat is bound to at the current height. It runs before
// anything that depends on it leaves the node: a lock before the precommit
// that follows from it, a proposal before it is sent.
func (e *Engine) bind() error {
	ledger := e.lockLedger()
	if ledger == nil || !e.Voting() {
		return nil
	}
	binding := Binding{Locked: e.lockedBlock, LockedRound: e.lockedRound, Valid: e.validBlock, ValidRound: e.validRound}
	rounds := make([]uint32, 0, len(e.proposals))
	for round, proposal := range e.proposals {
		if proposal.Seat == e.seat {
			rounds = append(rounds, round)
		}
	}
	sort.Slice(rounds, func(i, j int) bool { return rounds[i] < rounds[j] })
	for _, round := range rounds {
		binding.Proposals = append(binding.Proposals, e.proposals[round])
	}
	return ledger.Bind(e.height, binding)
}

// restoreBinding takes back what this seat was bound to at the current height
// before a restart. Nothing is restored at a height the ledger has not seen.
func (e *Engine) restoreBinding() {
	ledger := e.lockLedger()
	if ledger == nil {
		return
	}
	bound := ledger.Bound(e.height)
	if bound.Locked != nil && bound.Locked.Header.Height == e.height {
		e.lockedBlock, e.lockedRound = bound.Locked, bound.LockedRound
	}
	if bound.Valid != nil && bound.Valid.Header.Height == e.height {
		e.validBlock, e.validRound = bound.Valid, bound.ValidRound
	}
	for _, proposal := range bound.Proposals {
		if proposal != nil && proposal.Seat == e.seat && proposal.Block != nil &&
			proposal.Block.Header.Height == e.height {
			e.proposals[proposal.Round] = proposal
		}
	}
	if e.lockedBlock != nil || e.validBlock != nil || len(bound.Proposals) > 0 {
		e.notice(fmt.Sprintf("restored what this seat was bound to at height %d: locked round %d, valid round %d, %d proposals",
			e.height, e.lockedRound, e.validRound, len(bound.Proposals)), nil)
	}
}

// makeProposal builds this node's proposal for a round.
//
// A node that is locked on a block re-proposes exactly that block, carrying
// the round whose prevote quorum proves the lock. Proposing something else
// while locked is the move that splits a chain.
func (e *Engine) makeProposal(round uint32) (*Proposal, error) {
	polRound := int32(-1)
	var candidate *Block
	switch {
	case e.validBlock != nil:
		candidate, polRound = e.validBlock, e.validRound
	case e.lockedBlock != nil:
		candidate, polRound = e.lockedBlock, e.lockedRound
	default:
		built, err := e.buildBlock(round)
		if err != nil {
			return nil, err
		}
		candidate = built
	}
	proposal := &Proposal{Round: round, POLRound: polRound, Seat: e.seat, Block: candidate}
	if err := proposal.Sign(e.chainID, e.key); err != nil {
		return nil, err
	}
	return proposal, nil
}

// buildBlock assembles a fresh block and executes it to learn its state root.
func (e *Engine) buildBlock(round uint32) (*Block, error) {
	// Every read below must see committed state, not a block left staged by an
	// earlier round. Reading the asset-layer head through a staged block makes
	// a proposer and its verifiers start from different places, and the anchor
	// they build from it then disagrees for no visible reason.
	e.discardStaged()
	head, err := e.anchorHead()
	if err != nil {
		return nil, err
	}
	required, err := e.requiredPositions()
	if err != nil {
		return nil, err
	}
	txs, anchor, err := e.builder.Propose(e.height, head, required)
	if err != nil {
		return nil, fmt.Errorf("building height %d: %w", e.height, err)
	}
	// A proposer checks its own anchor against its own endpoint before asking
	// anyone else to vote for it.
	if err := e.anchors.CheckAnchor(head, required, anchor); err != nil {
		return nil, fmt.Errorf("own anchor for height %d: %w", e.height, err)
	}
	txRoot, err := TxRoot(txs)
	if err != nil {
		return nil, err
	}
	anchorHash, err := anchor.AnchorHash()
	if err != nil {
		return nil, err
	}
	var commitHash Hash
	if e.lastCommit != nil {
		if commitHash, err = HashOf(e.lastCommit); err != nil {
			return nil, err
		}
	}
	var parentHash Hash
	if e.height > 1 {
		parentHash = e.parent.BlockHash()
	}
	proposed := &Block{
		Header: Header{
			ChainID: e.chainID, Height: e.height, Time: e.blockTime(),
			Proposer: e.seat, Parent: parentHash, LastCommit: commitHash,
			Seats: e.set.Hash(), TxRoot: txRoot, Anchor: anchorHash,
		},
		Txs: txs, Anchor: anchor, LastCommit: e.lastCommit,
	}
	root, err := e.execute(proposed)
	if err != nil {
		return nil, err
	}
	proposed.Header.StateRoot = root
	// The state root is part of the header, so filling it in changes the
	// block's hash. Re-stage under the final hash so a later commit finds it.
	e.staged = proposed.Header.BlockHash()
	return proposed, nil
}

// blockTime is the proposer's clock, never going backwards from the parent.
func (e *Engine) blockTime() int64 {
	now := e.now().UnixMilli()
	if e.height == 1 {
		if now <= e.genesis.Time {
			return e.genesis.Time + 1
		}
		return now
	}
	if now <= e.parent.Time {
		return e.parent.Time + 1
	}
	return now
}

func (e *Engine) anchorHead() (AnchorHead, error) {
	if e.height == 1 {
		return e.genesis.Anchor, nil
	}
	return e.state.Anchor()
}

// requiredPositions names the balances this height is owed a direct reading
// of. It must match what the state machine will compute when the block is
// applied, or a proposer and its verifiers would be checking different lists.
func (e *Engine) requiredPositions() ([]string, error) {
	if e.height == 1 {
		return e.genesis.RequiredPositions(), nil
	}
	return RequiredPositions(e.state)
}

// execute applies a block to the store and returns its state root, leaving it
// staged. Any previously staged block is rolled back first.
func (e *Engine) execute(block *Block) (Hash, error) {
	e.discardStaged()
	root, err := Apply(e.state, e.genesis, block)
	if err != nil {
		e.state.Store().Rollback()
		return ZeroHash, err
	}
	e.hasStaged = true
	e.staged = block.Header.BlockHash()
	e.stagedRoot = root
	return root, nil
}
