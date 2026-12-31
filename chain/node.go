package chain

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/P-HOW/linkis/chain/l2"
	"github.com/P-HOW/linkis/chain/stellar"
	"github.com/P-HOW/linkis/internal/l1store"
)

// NodeConfig is everything a node needs to join the chain.
type NodeConfig struct {
	Genesis Genesis
	// Home holds the state tree and the block store.
	Home string
	// Listen is the address this node serves gossip and queries on.
	Listen string
	// Peers are the other nodes' addresses. Gossip is sent to all of them and
	// catch-up is pulled from whichever is ahead.
	Peers []string
	// Seat and Key are empty on a node that follows without voting.
	Seat SeatID
	Key  ed25519.PrivateKey
	// EVMEndpoint is this node's own asset-layer endpoint. It must be the
	// node's own: consensus works by comparing what each node read for itself,
	// so a shared endpoint would turn the check into a formality.
	EVMEndpoint string
	// StellarEndpoint is where this node reads what is staked on Stellar.
	// Empty is stellar.DefaultEndpoints, each seat starting with another.
	StellarEndpoint string
	// StakeKey is the secp256k1 key of the stake account this seat is bound
	// to. With it the node signs every cashout the chain commits; without it
	// the node votes but leaves cashouts to be signed elsewhere.
	StakeKey []byte
	// SignFloorRound is how many rounds this seat sits out at the first
	// height it votes at when its home holds no sign state: see
	// OpenSignState. It covers a node upgraded from a version that kept none.
	SignFloorRound uint32
	Logger         *slog.Logger
	Timeouts       Timeouts
	// Heartbeat, when set, stops the chain making empty blocks. A new height
	// is held until there is something to decide -- transactions, asset-layer
	// events, balances owed a reading -- or until Heartbeat has passed since
	// the last block, whichever is first. Zero makes a block every interval.
	Heartbeat time.Duration
	// Archive keeps every block that changed something, and every header, for
	// good, and fills in any of that history it is missing from other
	// archives. Seats need not be archives; a chain needs a few.
	Archive bool
	// NoSnapshots stops the node exporting its state every SnapshotEvery
	// heights, and serving the exports its home already holds. An export
	// takes minutes of CPU on a large state, so a seat that shares a small
	// host with another node that exports can leave it to that one. A chain
	// needs some nodes that keep exporting: a wiped node starts from them.
	NoSnapshots bool
	// UsageDir, when set, is where the node writes down who asks it for work
	// and from which network address; see usage.go. Proxies are the reverse
	// proxies whose X-Real-IP it believes about that.
	UsageDir string
	Proxies  []netip.Addr
}

// Node is a running chain node.
type Node struct {
	config  NodeConfig
	log     *slog.Logger
	state   *State
	store   *l1store.Store
	blocks  *BlockStore
	mempool *Mempool
	anchors *AnchorSource
	engine  *Engine
	server  *http.Server
	client  *http.Client

	// events serializes everything that reaches the engine. The engine is
	// single-threaded by design; this is the only door into it.
	events chan func()
	ready  chan struct{}

	mu      sync.RWMutex
	parent  Header
	commit  *Commit
	parents *SeatSet
	height  uint64
	syncing bool

	// cashouts signs committed cashouts with this seat's stake key, if the
	// node was given one.
	cashouts *cashoutSigner

	// freezing is set while a look for jailed accounts owed a freeze runs,
	// and freezeAsked records the height each was last asked for (under mu).
	freezing    atomic.Bool
	freezeAsked map[string]uint64
	// publishing is set while a seat-set comparison runs; seatsAskedAt is
	// the height a publication was last asked for (under mu).
	publishing   atomic.Bool
	seatsAskedAt uint64
	// carrying is set while this seat looks for attested work to carry to
	// the asset layer itself; carrier sends it from the seat's stake account
	// (made on first use, under mu). See carrier.go.
	carrying atomic.Bool
	// closedEpochs is the market's open epoch when this node last looked for
	// closed ones to sign; see oweEpochs.
	closedEpochs uint64
	// carried are the reward epochs known to be on the asset layer. Only the
	// carrying goroutine touches it.
	carried map[uint64]bool
	// penalized are the penalties known to be carried out there.
	penalized map[Hash]bool
	// texts are what challenged requests are judged by.
	texts   heldTexts
	carrier *carrierAccount
	// sending is held while a transaction of this node's own picks its nonce
	// and joins the pool; see sendOwn.
	sending sync.Mutex
	// sighting is set while this seat looks past the anchor;
	// sightings is what it has reported (under mu). See sighting.go.
	sighting  atomic.Bool
	sightings sightingWatch
	// pledging is set while this seat reads the journals of other tokens on
	// stellar and the asset layer; see pledge.go.
	pledging atomic.Bool
	stellar  *stellar.Reader

	// revivedAt is when this seat's chain was brought back from a copy, zero if
	// it never was. superseded is set while the asset layer holds a seat set
	// this chain does not know. See revival.go.
	revivedAt           int64
	superseded          *atomic.Bool
	lookingForSuccessor atomic.Bool
	successorLookedAt   time.Time // under mu
	lookingAtEpochs     atomic.Bool
	epochsLookedAt      time.Time // under mu
	// settledEpoch is the last epoch the asset layer settled that this chain
	// has open. Only the look at epochs touches it.
	settledEpoch     SightEpochs
	settledEpochSent time.Time

	// maintaining is set while snapshots and pruning run; lastSnapshot is
	// the height of the newest snapshot taken, firstVersion the oldest state
	// version still held. See maintain.
	maintaining  atomic.Bool
	backfilling  atomic.Bool
	lastSnapshot atomic.Uint64
	firstVersion atomic.Int64
	// stranded counts consecutive catch-up passes in which every peer ahead
	// had already pruned the next block this node needs.
	stranded atomic.Int32
	// syncPause and syncResume hold catch-up back after this node's own
	// asset-layer endpoint failed to answer while checking a fetched block.
	// Only the running catch-up pass touches them.
	syncPause  time.Duration
	syncResume time.Time

	// l2News is set when the asset layer has settled events the held height
	// should anchor; watching is set while that is being looked for, and
	// watchedAt is when it last was (under mu). See checkWake.
	l2News    atomic.Bool
	watching  atomic.Bool
	watchedAt time.Time
	// dutySlot is the last duty slot this node ran its duties for (under mu).
	dutySlot uint64

	// usage is this node's note of who asks it for work; see usage.go.
	usage *usageLog

	// relay forwards transactions to the peers in batches; see relay.go.
	relay *relayer
	// wakeQueued is set while a look at the pool for a held height is
	// waiting on the engine's thread, so a burst of arrivals queues one look
	// rather than one each.
	wakeQueued atomic.Bool
	// heightStarted is when the engine began deciding the current height,
	// for the committed log line (engine thread only).
	heightStarted time.Time
	// trace is where the current height's time went; see trace.go.
	trace heightTrace
	// pace is how long other seats' proposals have lately taken to arrive;
	// see pace.go. Engine thread only.
	pace proposalPace
	// stretched is the longest stretch pace gave a propose wait at a height.
	// It is kept apart from trace because a height's first timeout is armed
	// before the height is marked started, which resets the trace.
	stretched struct {
		height uint64
		by     time.Duration
	}

	// reported remembers which seats this node has already reported, so a
	// seat that keeps re-stating both of its votes is reported once rather
	// than once a second.
	reported map[SeatID]struct{}

	// early holds messages for the height after the one being decided. A node
	// paces itself between blocks, and during that pause a faster peer's
	// proposal for the next height would otherwise be dropped and have to be
	// waited for all over again.
	early []func()
}

// nodeBuilder assembles proposals from this node's mempool and anchor source.
type nodeBuilder struct {
	node *Node
}

func (b *nodeBuilder) Propose(height uint64, head AnchorHead, required []string) ([]Tx, Anchor, error) {
	params, err := b.node.state.Params()
	if err != nil {
		if height != 1 {
			return nil, Anchor{}, err
		}
		params = b.node.config.Genesis.Params
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	anchor, err := b.node.timedAnchor(ctx, head, required)
	if err != nil {
		return nil, Anchor{}, fmt.Errorf("reading this node's own asset layer: %w", err)
	}
	var txs []Tx
	if height > 1 {
		// Height one is genesis being applied; the nonces transactions would
		// be checked against do not exist until it has been.
		started := time.Now()
		txs, err = b.node.mempool.Select(b.node.state, params.MaxTxsPerBlock)
		b.node.trace.selecting += time.Since(started)
		if err != nil {
			return nil, Anchor{}, err
		}
	}
	return txs, anchor, nil
}

// NewNode opens a node's stores and prepares it to run.
func NewNode(config NodeConfig) (*Node, error) {
	if err := config.Genesis.Validate(); err != nil {
		return nil, fmt.Errorf("genesis: %w", err)
	}
	if strings.TrimSpace(config.Home) == "" {
		return nil, errors.New("a node needs a home directory")
	}
	if config.Logger == nil {
		config.Logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	}
	if config.Timeouts.Propose == 0 {
		config.Timeouts = DefaultTimeouts()
	}
	if err := os.MkdirAll(config.Home, 0o700); err != nil {
		return nil, fmt.Errorf("creating home: %w", err)
	}
	store, err := l1store.OpenSynced(filepath.Join(config.Home, "state"))
	if err != nil {
		return nil, fmt.Errorf("opening state: %w", err)
	}
	blocks, err := OpenBlockStore(filepath.Join(config.Home, "blocks"))
	if err != nil {
		store.Close()
		return nil, err
	}
	closeAll := func() {
		blocks.Close()
		store.Close()
	}
	if len(config.StakeKey) != 0 && config.Key == nil {
		return nil, errors.New("a stake key signs cashouts for a seat, so it needs the seat's consensus key too")
	}
	signer, err := newCashoutSigner(config.StakeKey)
	if err != nil {
		closeAll()
		return nil, err
	}
	var ledger VoteLedger
	superseded, revivedAt := new(atomic.Bool), int64(0)
	if config.Key != nil {
		signed, err := OpenSignState(filepath.Join(config.Home, SignStateFile), config.SignFloorRound)
		if err != nil {
			closeAll()
			return nil, err
		}
		ledger = fencedLedger{SignState: signed, superseded: superseded}
		if revival := signed.record.Revival; revival != nil {
			revivedAt = revival.At
		}
	}
	reader, err := l2.NewReader(config.EVMEndpoint, config.Genesis.Params.StakeContract)
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("asset-layer endpoint: %w", err)
	}
	if config.StellarEndpoint == "" {
		config.StellarEndpoint = stellarEndpoints(config.Seat)
	}
	pledges, err := stellar.NewReader(config.StellarEndpoint)
	if err != nil {
		closeAll()
		return nil, err
	}
	usage, err := openUsageLog(config.UsageDir, config.Logger)
	if err != nil {
		closeAll()
		return nil, err
	}
	node := &Node{
		config: config, log: config.Logger, usage: usage,
		state: NewState(store), store: store, blocks: blocks,
		mempool: NewMempool(config.Genesis.Params.ChainID, 8192),
		anchors: NewAnchorSource(reader, config.Genesis.Params.L2Confirmations),
		stellar: pledges,
		client:  &http.Client{Timeout: 10 * time.Second},
		events:  make(chan func(), 4096),
		ready:   make(chan struct{}),
		relay:   newRelayer(),

		superseded: superseded, revivedAt: revivedAt,

		reported:    make(map[SeatID]struct{}),
		cashouts:    signer,
		freezeAsked: make(map[string]uint64),
	}
	node.state.UseHistory(blocks.SeatSetAt)
	blocks.SetArchive(config.Archive)
	// A node that exports nothing holds no state version back for an export.
	if snapshots, err := listSnapshots(config.Home); err == nil && len(snapshots) > 0 && !config.NoSnapshots {
		node.lastSnapshot.Store(snapshots[0].Height)
	}
	engine, err := NewEngine(EngineConfig{
		Genesis: config.Genesis, State: node.state,
		Builder: &nodeBuilder{node: node}, Anchors: timedAnchors{node: node},
		Timeouts: config.Timeouts, Seat: config.Seat, Key: config.Key,
		Notice:  node.onNotice,
		Persist: blocks.Persist,
		Votes:   ledger,
		Idle:    config.Heartbeat > 0,
	})
	if err != nil {
		closeAll()
		return nil, err
	}
	node.engine = engine
	return node, nil
}

// Close releases the node's stores.
func (n *Node) Close() error {
	n.usage.close()
	blocksErr := n.blocks.Close()
	if err := n.store.Close(); err != nil {
		return err
	}
	return blocksErr
}

func (n *Node) onNotice(event string, err error) {
	if err != nil {
		n.log.Info("declined", "what", event, "because", err.Error())
		return
	}
	n.log.Info("declined", "what", event)
}

// recover brings state up to the blocks on disk.
//
// A block is written before the state it produces is committed, so after a
// crash the block store can be one height ahead. Replaying is the only correct
// response: the block is already agreed, and recomputing its state is exactly
// what every other node did.
func (n *Node) recover() error {
	version := uint64(0)
	if latest := n.store.LatestVersion(); latest > 0 {
		version = uint64(latest)
	}
	top := n.blocks.Height()
	if version > top {
		return fmt.Errorf("state is at height %d but only %d blocks are stored", version, top)
	}
	for height := version + 1; height <= top; height++ {
		record, err := n.blocks.Load(height)
		if err != nil {
			return err
		}
		root, err := Apply(n.state, n.config.Genesis, record.Block)
		if err != nil {
			n.store.Rollback()
			return fmt.Errorf("replaying height %d: %w", height, err)
		}
		if root != record.Block.Header.StateRoot {
			n.store.Rollback()
			return fmt.Errorf("replaying height %d gives state root %s, not the stored %s",
				height, root.Short(), record.Block.Header.StateRoot.Short())
		}
		if _, _, err := n.store.Commit(); err != nil {
			return fmt.Errorf("committing replayed height %d: %w", height, err)
		}
		n.log.Info("replayed", "height", height)
	}
	if top > 0 {
		record, err := n.blocks.Load(top)
		if err != nil {
			return err
		}
		set, err := record.SeatSet()
		if err != nil {
			return err
		}
		n.setHead(record.Block.Header, record.Commit, set)
	}
	return nil
}

func (n *Node) setHead(parent Header, commit *Commit, parents *SeatSet) {
	n.mu.Lock()
	n.parent, n.commit, n.parents, n.height = parent, commit, parents, parent.Height
	n.mu.Unlock()
}

// Height reports the highest committed height.
func (n *Node) Height() uint64 {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.height
}

// Run starts the node and blocks until the context is cancelled.
func (n *Node) Run(ctx context.Context) error {
	if err := n.recover(); err != nil {
		return err
	}
	listener, err := net.Listen("tcp", n.config.Listen)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", n.config.Listen, err)
	}
	n.server = &http.Server{
		Handler:           n.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	serveErr := make(chan error, 1)
	go func() {
		if err := n.server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
			return
		}
		serveErr <- nil
	}()
	n.log.Info("node started",
		"chain", n.config.Genesis.Params.ChainID,
		"listen", n.config.Listen,
		"seat", n.config.Seat.Short(),
		"height", n.Height(),
		"peers", len(n.config.Peers),
		"snapshots", !n.config.NoSnapshots)

	if n.cashouts != nil {
		open, err := openAttestations(n.store, n.config.Seat, time.Now())
		if err != nil {
			return fmt.Errorf("listing what this seat still has to sign: %w", err)
		}
		n.cashouts.owe(open...)
		n.log.Info("signing cashouts", "stake_account", n.cashouts.address, "open", len(open))
	}

	if n.config.Key != nil {
		// Before the first vote. A seat whose asset layer does not answer now
		// votes, and looks again soon.
		look, cancel := context.WithTimeout(ctx, 15*time.Second)
		if err := n.lookForSuccessor(look); err != nil {
			n.log.Warn("looking whether the asset layer still knows this chain", "error", err.Error())
		}
		cancel()
	}

	n.mu.RLock()
	parent, commit, parents := n.parent, n.commit, n.parents
	n.mu.RUnlock()
	actions, err := n.engine.Start(parent, commit, parents)
	if err != nil {
		return fmt.Errorf("starting consensus: %w", err)
	}
	n.perform(actions)
	if n.engine.Idle() {
		n.checkWake()
	} else {
		n.markStarted()
	}
	close(n.ready)
	go n.runRelay(ctx)

	syncTicker := time.NewTicker(2 * time.Second)
	defer syncTicker.Stop()
	pruneTicker := time.NewTicker(10 * time.Second)
	defer pruneTicker.Stop()
	maintainTicker := time.NewTicker(15 * time.Second)
	defer maintainTicker.Stop()
	// Re-stating this node's own proposal and votes is what makes a height
	// survive a lost message. See Engine.Restate.
	restateTicker := time.NewTicker(time.Second)
	defer restateTicker.Stop()
	// Wakes a held height and runs the seat's duties while no block comes.
	idleTicker := time.NewTicker(time.Second)
	defer idleTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = n.server.Shutdown(shutdown)
			return nil
		case err := <-serveErr:
			return err
		case handle := <-n.events:
			handle()
		case <-syncTicker.C:
			if n.stranded.Load() >= 3 {
				// Every peer ahead has pruned what this node needs next, three
				// passes running. Only a snapshot gets it back; the process
				// exits so the restart can fetch one before opening its stores.
				shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = n.server.Shutdown(shutdown)
				cancel()
				return ErrNeedsStateSync
			}
			go n.syncOnce()
		case <-maintainTicker.C:
			go n.maintain()
		case <-restateTicker.C:
			n.perform(n.engine.Restate())
		case now := <-idleTicker.C:
			if n.engine.Idle() {
				n.checkWake()
				n.duties(now)
			}
			n.watchForSuccessor(now)
			n.lookAtEpochs(now)
			n.lookAhead(now)
			n.lookAtPledges(now)
		case <-pruneTicker.C:
			n.prunePool()
		}
	}
}

// submit hands work to the engine's own thread.
func (n *Node) submit(handle func()) {
	select {
	case n.events <- handle:
	default:
		n.log.Warn("event queue is full; dropping an inbound message")
	}
}

// perform carries out the engine's actions.
func (n *Node) perform(actions []Action) {
	for _, action := range actions {
		switch typed := action.(type) {
		case SendProposal:
			n.noteProposal(typed.Proposal, true)
			go n.gossip("proposal", typed.Proposal)
		case SendVote:
			vote := typed.Vote
			go n.gossip("vote", vote)
		case RelayVote:
			vote := typed.Vote
			go n.gossip("vote", vote)
		case RelayProposal:
			go n.gossip("proposal", typed.Proposal)
		case SetTimeout:
			n.arm(typed)
		case Faulted:
			n.reportEquivocation(typed.Evidence)
		case Decided:
			n.onDecided(typed)
		}
	}
}

func (n *Node) arm(timeout SetTimeout) {
	delay := n.delayFor(timeout)
	if by := delay - timeout.Delay; by > 0 {
		if n.stretched.height != timeout.Height {
			n.stretched.height, n.stretched.by = timeout.Height, 0
		}
		n.stretched.by = max(n.stretched.by, by)
	}
	time.AfterFunc(delay, func() {
		n.submitAs("timeout", func() {
			actions, err := n.engine.OnTimeout(timeout.Height, timeout.Round, timeout.Step)
			if err != nil {
				n.log.Warn("timeout", "height", timeout.Height, "error", err.Error())
				return
			}
			if len(actions) > 0 && !n.heightStarted.IsZero() {
				n.trace.timeouts = append(n.trace.timeouts, fmt.Sprintf("%s/r%d@%dms",
					timeout.Step, timeout.Round, time.Since(n.heightStarted).Milliseconds()))
			}
			n.perform(actions)
		})
	})
}

func (n *Node) onDecided(decided Decided) {
	header := decided.Block.Header
	n.mempool.Remove(decided.Block.Txs)
	n.setHead(header, decided.Commit, n.engine.SeatSet())
	n.usage.decided(header.Height, decided.Block.Txs, func(tx Hash) bool {
		result, found, err := n.state.Result(tx)
		return err == nil && found && result.OK
	})
	took := int64(-1)
	if !n.heightStarted.IsZero() {
		took = time.Since(n.heightStarted).Milliseconds()
	}
	fields := []any{
		"height", header.Height,
		"round", decided.Commit.Round,
		"took_ms", took,
		"block", header.BlockHash().Short(),
		"txs", len(decided.Block.Txs),
		"anchor", decided.Block.Anchor.Height,
		"events", len(decided.Block.Anchor.Events),
		"power", n.engine.SeatSet().Total(),
		"seats", n.engine.SeatSet().Len(),
		"root", decided.Root.Short(),
	}
	stretched := time.Duration(0)
	if n.stretched.height == header.Height {
		stretched = n.stretched.by
	}
	fields = append(fields, "propose_stretch_ms", stretched.Milliseconds())
	n.log.Info("committed", append(fields, n.trace.fields()...)...)

	if n.cashouts != nil {
		n.cashouts.owe(requestedAttestations(decided.Block)...)
		n.oweEpochs()
		n.signAttestations(header.Height)
	}
	n.duties(time.UnixMilli(header.Time))

	// Blocks are paced. Without this a node proposes the moment the previous
	// block commits, which would spin the chain as fast as the network allows
	// and hammer every node's asset-layer endpoint for no benefit.
	interval := time.Duration(n.config.Genesis.Params.BlockIntervalMillis) * time.Millisecond
	elapsed := time.Since(time.UnixMilli(header.Time))
	if wait := interval - elapsed; wait > 0 {
		time.AfterFunc(wait, func() { n.submitAs("start", func() { n.startNextHeight(header, decided.Commit) }) })
		return
	}
	n.startNextHeight(header, decided.Commit)
}

// dutySlotMillis is the length of the slots seats take turns in for the
// duties no one seat should do twice: asking for freezes and seat-set
// publications, and carrying attested work to the asset layer. Slots are
// measured in time, not heights, so the duties keep their pace when a quiet
// chain makes a block a minute rather than every two seconds.
const dutySlotMillis = 10_000

// duties runs the turn-taking duties once per slot. Every seat derives the
// slot from the same clock reading -- a block's time, or its own clock while
// a height is held -- so the turns line up without any agreement.
func (n *Node) duties(at time.Time) {
	slot := uint64(at.UnixMilli()) / dutySlotMillis
	n.mu.Lock()
	if slot <= n.dutySlot {
		n.mu.Unlock()
		return
	}
	n.dutySlot = slot
	n.mu.Unlock()
	if n.superseded.Load() {
		return
	}
	set := n.engine.SeatSet()
	n.requestFreezes(slot, set)
	n.requestSeats(slot, set)
	n.carry(slot, set)
	go n.tendTexts(slot)
}

// checkWake starts a held height when there is something to decide. It runs
// on the engine's thread.
func (n *Node) checkWake() {
	if !n.engine.Idle() {
		return
	}
	n.mu.RLock()
	parent := n.parent
	n.mu.RUnlock()
	reason := ""
	switch {
	case time.Since(time.UnixMilli(parent.Time)) >= n.config.Heartbeat:
		reason = "heartbeat"
	case n.l2News.Load():
		reason = "asset-layer events"
	default:
		if ready, err := n.readyInPool(); err == nil && ready {
			reason = "transactions"
		} else if owed, err := RequiredPositions(n.state); err == nil && len(owed) > 0 {
			reason = "balances owed a reading"
		} else if waits, err := undrawn(n.state, parent.Height); err == nil && waits {
			reason = "requests to draw"
		}
	}
	if reason == "" {
		n.watchAssetLayer()
		return
	}
	actions, err := n.engine.Wake()
	if err != nil {
		n.log.Error("waking a held height", "height", n.engine.Height(), "error", err.Error())
		return
	}
	n.markStarted()
	n.log.Info("started a held height", "height", n.engine.Height(), "why", reason)
	n.perform(actions)
	n.announceWake(n.engine.Height())
}

// wakeSoon queues one look at the pool for a held height. Arrivals coalesce:
// while a look is queued, another arrival adds nothing, so a busy pool does
// not flood the engine's thread with looks that all find the same thing.
func (n *Node) wakeSoon() {
	if n.wakeQueued.CompareAndSwap(false, true) {
		n.submitAs("wake", func() {
			n.wakeQueued.Store(false)
			n.checkWake()
		})
	}
}

// markStarted notes when the engine began deciding the current height.
func (n *Node) markStarted() {
	n.heightStarted = time.Now()
	n.trace = heightTrace{}
}

// catchUpAt is how many asset-layer blocks, some three hours of them, the
// anchor may be behind before heights are started for that alone.
const catchUpAt = 1000

// watchAssetLayer looks, every few seconds while a height is held, for
// settled asset-layer events the next block would anchor.
func (n *Node) watchAssetLayer() {
	n.mu.Lock()
	if time.Since(n.watchedAt) < 5*time.Second {
		n.mu.Unlock()
		return
	}
	n.watchedAt = time.Now()
	n.mu.Unlock()
	head, err := n.state.Anchor()
	if err != nil || !n.watching.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer n.watching.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		settled, err := n.anchors.confirmedHead(ctx)
		if err != nil || settled <= head.Height {
			return
		}
		to := minUint64(settled, head.Height+n.anchors.maxAdvance)
		if settled-head.Height > catchUpAt {
			// The chain stood still, and each block brings the anchor only so
			// far. A heartbeat apart that would take many minutes.
			n.l2News.Store(true)
			n.wakeSoon()
			return
		}
		events, err := n.anchors.logs(ctx, head.Height+1, to)
		if err != nil || len(events) == 0 {
			return
		}
		n.l2News.Store(true)
		n.wakeSoon()
	}()
}

// startNextHeight moves the engine on and replays anything that arrived early.
func (n *Node) startNextHeight(parent Header, commit *Commit) {
	n.l2News.Store(false)
	n.mu.RLock()
	parents := n.parents
	n.mu.RUnlock()
	actions, err := n.engine.Start(parent, commit, parents)
	if err != nil {
		n.log.Error("starting the next height", "height", parent.Height+1, "error", err.Error())
		return
	}
	n.perform(actions)
	if n.engine.Idle() {
		// What is already waiting in the pool arrived before the height
		// existed, so no arrival will prompt a look: look now, rather than
		// leaving it to the next tick a second away.
		n.checkWake()
	} else {
		n.markStarted()
	}

	n.mu.Lock()
	held := n.early
	n.early = nil
	n.mu.Unlock()
	for _, replay := range held {
		replay()
	}
}

// hold keeps a message for the next height until the engine gets there.
func (n *Node) hold(replay func()) {
	n.mu.Lock()
	if len(n.early) < 512 {
		n.early = append(n.early, replay)
	}
	n.mu.Unlock()
}

// gossipTargets is every address worth sending to: the peers this node was
// configured with, plus the endpoint of every seat in the voting set.
//
// Taking peers from the seat set makes the chain its own peer registry. A seat
// that joins by transaction becomes reachable without anyone restarting a
// node, which is what "a seat can change at any time" has to mean at the
// network layer as well as in consensus.
func (n *Node) gossipTargets() []string {
	targets := make(map[string]struct{}, len(n.config.Peers)+8)
	for _, peer := range n.config.Peers {
		targets[strings.TrimRight(peer, "/")] = struct{}{}
	}
	if set, err := n.state.SeatSet(); err == nil {
		for _, seat := range set.Seats() {
			if seat.ID() == n.config.Seat || seat.Endpoint == "" {
				continue
			}
			address := seat.Endpoint
			if !strings.HasPrefix(address, "http://") && !strings.HasPrefix(address, "https://") {
				address = "http://" + address
			}
			targets[strings.TrimRight(address, "/")] = struct{}{}
		}
	}
	// Never gossip to oneself: the engine counts its own messages directly,
	// and a self-loop would double them.
	delete(targets, "http://"+n.config.Listen)
	delete(targets, "http://"+n.ownAddress())

	out := make([]string, 0, len(targets))
	for address := range targets {
		out = append(out, address)
	}
	sort.Strings(out)
	return out
}

// ownAddress is this node's listen address with a wildcard host resolved, so
// a seat endpoint pointing at it can be recognised as itself.
func (n *Node) ownAddress() string {
	host, port, err := net.SplitHostPort(n.config.Listen)
	if err != nil {
		return n.config.Listen
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		return net.JoinHostPort("127.0.0.1", port)
	}
	return n.config.Listen
}

// gossip sends a message to every peer. Messages are signed, so the transport
// needs no authority of its own; a peer that alters one invalidates it.
func (n *Node) gossip(kind string, payload any) {
	raw, err := json.Marshal(payload)
	if err != nil {
		n.log.Warn("encoding gossip", "kind", kind, "error", err.Error())
		return
	}
	var wait sync.WaitGroup
	for _, peer := range n.gossipTargets() {
		wait.Add(1)
		go func(peer string) {
			defer wait.Done()
			url := strings.TrimRight(peer, "/") + "/gossip/" + kind
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			request, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(raw)))
			if err != nil {
				return
			}
			request.Header.Set("Content-Type", "application/json")
			response, err := n.client.Do(request)
			if err != nil {
				return
			}
			_ = response.Body.Close()
		}(peer)
	}
	wait.Wait()
}

// reportEquivocation turns proof the engine found into a transaction that
// slashes the seat, signed by this node's own key and gossiped to the set.
//
// Every honest node that sees both votes reports them. The first report to be
// included slashes the seat and the rest fail harmlessly as duplicates, which
// costs a nonce each and buys a report that does not depend on any one node.
func (n *Node) reportEquivocation(evidence Equivocation) {
	n.mu.Lock()
	_, already := n.reported[evidence.Seat]
	if !already {
		n.reported[evidence.Seat] = struct{}{}
	}
	n.mu.Unlock()
	if already {
		return
	}
	n.log.Warn("proven equivocation", "evidence", evidence.Error())
	if n.config.Key == nil {
		n.log.Warn("this node holds no key, so it cannot report the equivocation; any seat that saw both votes will")
		return
	}
	n.sending.Lock()
	defer n.sending.Unlock()
	tx, needed, err := EquivocationReport(n.store, n.mempool, n.config.Genesis.Params.ChainID, n.config.Key, evidence)
	if err != nil {
		n.forget(evidence.Seat)
		n.log.Error("building an equivocation report", "seat", evidence.Seat.Short(), "error", err.Error())
		return
	}
	if !needed {
		return
	}
	digest, err := n.mempool.Add(tx)
	if err != nil {
		n.forget(evidence.Seat)
		n.log.Error("queueing an equivocation report", "seat", evidence.Seat.Short(), "error", err.Error())
		return
	}
	n.log.Warn("reported equivocation", "seat", evidence.Seat.Short(),
		"height", evidence.Then.Height, "round", evidence.Then.Round, "tx", digest.Short())
	go n.relayTx(tx)
}

func (n *Node) forget(seat SeatID) {
	n.mu.Lock()
	delete(n.reported, seat)
	n.mu.Unlock()
}

// EquivocationReport builds the transaction that reports a seat, or says none
// is needed because committed state has already tombstoned it.
//
// It reads committed state rather than the working tree. The engine thread
// may have a proposal staged, and a nonce read from a block that is later
// rolled back would leave the report waiting behind a gap for ever.
func EquivocationReport(store *l1store.Store, mempool *Mempool, chainID string, key ed25519.PrivateKey,
	evidence Equivocation) (Tx, bool, error) {
	view, err := store.ViewAt(0)
	if err != nil {
		return Tx{}, false, err
	}
	tombstone, err := view.Get([]byte(tombstonePrefix + string(evidence.Seat)))
	if err != nil {
		return Tx{}, false, err
	}
	if len(tombstone) != 0 {
		return Tx{}, false, nil
	}
	tx, err := ownTx(store, mempool, chainID, key, evidence.Report())
	if err != nil {
		return Tx{}, false, err
	}
	return tx, true, nil
}
