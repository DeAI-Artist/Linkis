package chain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/P-HOW/linkis/chain/l2"
	"github.com/P-HOW/linkis/internal/l1store"
)

// recordedChain is a four-seat chain whose first node keeps its state and
// blocks on disk, the way a real node does, with a seat joining and another
// leaving along the way so the voting set changes twice.
type recordedChain struct {
	net    *network
	home   string
	store  *l1store.Store
	blocks *BlockStore
	// sets is the voting set of every height, read from versioned state
	// before anything was pruned.
	sets    map[uint64]Hash
	records map[uint64]BlockRecord
}

func buildRecordedChain(t *testing.T) *recordedChain {
	t.Helper()
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	recorded := &recordedChain{home: t.TempDir()}
	net := newNetworkWith(t, founders, func(f *fakeL2) { f.head = 9_841_772 },
		func(index int, created *node, config *EngineConfig) {
			if index != 0 {
				return
			}
			var err error
			recorded.store, err = l1store.Open(filepath.Join(recorded.home, "state"))
			if err != nil {
				t.Fatal(err)
			}
			recorded.blocks, err = OpenBlockStore(filepath.Join(recorded.home, "blocks"))
			if err != nil {
				t.Fatal(err)
			}
			created.state = NewState(recorded.store)
			created.state.UseHistory(recorded.blocks.SeatSetAt)
			config.State = created.state
			config.Persist = recorded.blocks.Persist
		})
	recorded.net = net
	net.start()
	net.advance(3)

	newcomer := newHolder(t)
	net.onEachL2(func(f *fakeL2) { f.stake(newcomer.address, 12, 9_841_800) })
	net.onEachL2(func(f *fakeL2) { f.head = 9_841_810 })
	net.runUntil("the new stake reaches every node", net.everyNode(hasStake(newcomer.address, 12)))
	net.submit(registerSeatTx(t, newcomer, 0, "newcomer"))
	net.runUntil("the newcomer joins", net.everyNode(seatCount(5)))
	leaver := founders[2]
	tx, err := NewTx(testChainID, leaver.signer(), 0, &RemoveSeat{PubKey: leaver.seat("").PubKey}, SignWithEd25519(leaver.priv))
	if err != nil {
		t.Fatal(err)
	}
	net.submit(tx)
	net.runUntil("the leaver goes", net.everyNode(seatCount(4)))
	net.runTo(net.top() + 24)

	recorded.sets = map[uint64]Hash{}
	recorded.records = map[uint64]BlockRecord{}
	state := net.nodes[0].state
	for height := uint64(1); height <= recorded.blocks.Height(); height++ {
		fromState, err := SeatSetAt(state, net.genesis, height)
		if err != nil {
			t.Fatalf("set at %d from state: %v", height, err)
		}
		fromBlocks, err := recorded.blocks.SeatSetAt(height)
		if err != nil {
			t.Fatalf("set at %d from blocks: %v", height, err)
		}
		if fromState.Hash() != fromBlocks.Hash() {
			t.Fatalf("height %d: state says set %s, the stored header says %s",
				height, fromState.Hash().Short(), fromBlocks.Hash().Short())
		}
		recorded.sets[height] = fromState.Hash()
		record, err := recorded.blocks.Load(height)
		if err != nil {
			t.Fatalf("loading %d: %v", height, err)
		}
		recorded.records[height] = record
	}
	return recorded
}

// changedSomething is the rule a block must meet to outlive the window.
func (c *recordedChain) changedSomething(height uint64) bool {
	record := c.records[height]
	return len(record.Block.Txs) > 0 || len(record.Block.Anchor.Events) > 0 || len(record.Block.Anchor.Positions) > 0
}

// keeps reports whether a store keeps a block in full past the window: the
// first block and the blocks on each side of a change of voting set always,
// and as an archive also every block that changed something.
func (c *recordedChain) keeps(height uint64, archive bool) bool {
	if height == 1 || (archive && c.changedSomething(height)) {
		return true
	}
	for _, neighbour := range []uint64{height - 1, height + 1} {
		if other, ok := c.sets[neighbour]; ok && other != c.sets[height] {
			return true
		}
	}
	return false
}

// TestPrunedHistoryStillJudgesEvidence prunes blocks and state versions, as a
// seat and as an archive, and checks that what remains is exactly what was
// promised: the first block and every change of voting set always, every
// block that changed something on an archive, every recent block, every
// header evidence can reach (every header, on an archive), and from those the
// very voting set the engine used at each height. An archive that becomes a
// seat sheds what only an archive keeps.
func TestPrunedHistoryStillJudgesEvidence(t *testing.T) {
	for _, archive := range []bool{false, true} {
		name := "seat"
		if archive {
			name = "archive"
		}
		t.Run(name, func(t *testing.T) { prunedHistoryJudgesEvidence(t, archive) })
	}
}

func prunedHistoryJudgesEvidence(t *testing.T, archive bool) {
	chain := buildRecordedChain(t)
	chain.blocks.SetArchive(archive)
	top := chain.blocks.Height()
	fullFloor, headerFloor := top-4, top-14

	pruned, err := chain.blocks.Prune(fullFloor, headerFloor)
	if err != nil {
		t.Fatal(err)
	}
	if pruned == 0 {
		t.Fatal("nothing was pruned from a chain of mostly empty blocks")
	}
	checkKept := func(archive bool) {
		t.Helper()
		kept, work := 0, 0
		for height := uint64(1); height < fullFloor; height++ {
			record, err := chain.blocks.Load(height)
			if chain.changedSomething(height) {
				work++
			}
			if chain.keeps(height, archive) {
				kept++
				if err != nil {
					t.Fatalf("block %d should be kept but was pruned: %v", height, err)
				}
				if record.Block.Header.BlockHash() != chain.records[height].Block.Header.BlockHash() {
					t.Fatalf("block %d reads back different", height)
				}
				set, err := record.SeatSet()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := record.Commit.Verify(testChainID, set); err != nil {
					t.Fatalf("kept block %d lost a usable commit: %v", height, err)
				}
				continue
			}
			if !errors.Is(err, ErrPruned) {
				t.Fatalf("block %d: want ErrPruned, got %v", height, err)
			}
			_, err = chain.blocks.Header(height)
			switch {
			case archive && err != nil:
				t.Fatalf("an archive lost header %d: %v", height, err)
			case !archive && height < headerFloor && !errors.Is(err, ErrPruned):
				t.Fatalf("header %d below the header floor: want ErrPruned, got %v", height, err)
			}
		}
		if kept < 3 {
			t.Fatalf("only %d old blocks were kept; the seat changes alone should keep more", kept)
		}
		if work == 0 {
			t.Fatal("the recorded chain has no old block that changed something")
		}
		for height := fullFloor; height <= top; height++ {
			if _, err := chain.blocks.Load(height); err != nil {
				t.Fatalf("recent block %d: %v", height, err)
			}
		}
	}
	checkKept(archive)
	if archive {
		// An archive handed a block it has no use for, as one filled in by an
		// earlier release was, sheds it once it sweeps for the first time.
		spare := uint64(0)
		for height := uint64(2); height < fullFloor && spare == 0; height++ {
			if !chain.keeps(height, true) {
				spare = height
			}
		}
		if spare == 0 {
			t.Fatal("the recorded chain has no old block an archive drops")
		}
		record := chain.records[spare]
		raw, err := json.Marshal(storedBody{Txs: record.Block.Txs, Anchor: record.Block.Anchor, LastCommit: record.Block.LastCommit})
		if err != nil {
			t.Fatal(err)
		}
		if err := chain.blocks.db.Put(heightKey('b', spare), raw, nil); err != nil {
			t.Fatal(err)
		}
		if err := chain.blocks.db.Delete(metaSwept, nil); err != nil {
			t.Fatal(err)
		}
		chain.blocks.sweptAs, chain.blocks.sweepFrom = 0, 0
		if _, err := chain.blocks.Prune(fullFloor, headerFloor); err != nil {
			t.Fatal(err)
		}
		checkKept(true)

		// An archive that becomes a seat sheds what only an archive keeps,
		// a bounded stretch a pass, resuming where it stopped.
		perPass := sweepPerPass
		sweepPerPass = 1
		defer func() { sweepPerPass = perPass }()
		if err := chain.blocks.MarkBackfilled(); err != nil {
			t.Fatal(err)
		}
		chain.blocks.SetArchive(false)
		passes := 0
		for !chain.blocks.Swept() {
			if passes++; passes > int(fullFloor)+2 {
				t.Fatal("the sweep does not finish")
			}
			if _, err := chain.blocks.Prune(fullFloor, headerFloor); err != nil {
				t.Fatal(err)
			}
		}
		if passes < 2 {
			t.Fatalf("a sweep reading one body a pass finished in %d pass", passes)
		}
		checkKept(false)
		if chain.blocks.Backfilled() {
			t.Fatal("a store that became a seat still says its archive history is complete")
		}
	}

	// State versions go too. Evidence must still be judged against exactly
	// the set that decided each height still inside the header window.
	if err := chain.store.DeleteVersionsTo(int64(top - 3)); err != nil {
		t.Fatal(err)
	}
	state := chain.net.nodes[0].state
	for height := headerFloor; height <= top; height++ {
		set, err := SeatSetAt(state, chain.net.genesis, height)
		if err != nil {
			t.Fatalf("judging evidence at %d after pruning: %v", height, err)
		}
		if set.Hash() != chain.sets[height] {
			t.Fatalf("height %d: after pruning the set is %s, it was %s", height, set.Hash().Short(), chain.sets[height].Short())
		}
	}

	// The floors survive a restart.
	base, headers := chain.blocks.Base(), chain.blocks.HeaderBase()
	if err := chain.blocks.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenBlockStore(filepath.Join(chain.home, "blocks"))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if reopened.Height() != top || reopened.Base() != base || reopened.HeaderBase() != headers {
		t.Fatalf("reopened at top %d base %d headers %d, want %d %d %d",
			reopened.Height(), reopened.Base(), reopened.HeaderBase(), top, base, headers)
	}
	// And so does the sweep: done for the seat it now is, nothing to redo.
	if !reopened.Swept() {
		t.Fatalf("reopened with its sweep at %q %d", reopened.sweptAs, reopened.sweepFrom)
	}
}

// TestBlockStoreMovesFileBlocksIntoTheDatabase is the upgrade path of every
// node already running: one JSON file per block becomes the database, checked
// block by block before any file is removed, and an interrupted move resumes.
func TestBlockStoreMovesFileBlocksIntoTheDatabase(t *testing.T) {
	chain := buildRecordedChain(t)
	top := chain.blocks.Height()
	dir := t.TempDir()
	write := func(from, to uint64) {
		for height := from; height <= to; height++ {
			raw, err := json.Marshal(chain.records[height])
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%020d.json", height)), raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(1, top)
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%020d.json.partial", top+1)), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	check := func(store *BlockStore) {
		t.Helper()
		if store.Height() != top {
			t.Fatalf("store top %d, want %d", store.Height(), top)
		}
		for height := uint64(1); height <= top; height++ {
			got, err := store.Load(height)
			if err != nil {
				t.Fatalf("block %d: %v", height, err)
			}
			want := chain.records[height]
			if got.Block.Header.BlockHash() != want.Block.Header.BlockHash() || got.Commit.Block != want.Commit.Block {
				t.Fatalf("block %d came out different", height)
			}
			set, err := got.SeatSet()
			if err != nil || set.Hash() != want.Block.Header.Seats {
				t.Fatalf("block %d came out with another voting set", height)
			}
		}
		leftover, _ := filepath.Glob(filepath.Join(dir, "*.json*"))
		if len(leftover) != 0 {
			t.Fatalf("%d block files left after the move", len(leftover))
		}
	}
	store, err := OpenBlockStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	check(store)
	store.Close()

	// A move cut short after copying but before deleting leaves the files
	// behind; opening again must finish it, not trip over it.
	write(1, top/2)
	store, err = OpenBlockStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	check(store)
	store.Close()
}

// TestQuietChainMakesNoEmptyBlocks runs four idle seats: nothing happens
// while nothing is asked for, a forged message wakes nobody, and one seat
// starting a height brings every other seat with it.
func TestQuietChainMakesNoEmptyBlocks(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	net := newNetworkWith(t, founders, nil, func(_ int, _ *node, config *EngineConfig) { config.Idle = true })
	net.start()
	for _, participant := range net.nodes {
		if !participant.engine.Idle() {
			t.Fatalf("%s did not hold height one", participant.name)
		}
	}
	if net.step() {
		t.Fatal("a held height produced traffic or a timeout")
	}

	stranger := newHolder(t)
	forged := Vote{ChainID: testChainID, Height: 1, Round: 0, Type: Prevote, Seat: stranger.seat("").ID()}
	if err := forged.Sign(stranger.priv); err != nil {
		t.Fatal(err)
	}
	if _, err := net.nodes[0].engine.ReceiveVote(forged); err == nil {
		t.Fatal("a vote from outside the set was taken")
	}
	if !net.nodes[0].engine.Idle() {
		t.Fatal("a vote from outside the set woke a held height")
	}

	actions, err := net.nodes[2].engine.Wake()
	if err != nil {
		t.Fatal(err)
	}
	net.dispatch(2, actions)
	net.runTo(1)
	for net.step() {
	}
	if top := net.top(); top != 1 {
		t.Fatalf("one wake made %d blocks", top)
	}
	for _, participant := range net.nodes {
		if !participant.engine.Idle() || participant.engine.Height() != 2 {
			t.Fatalf("%s is not holding height two (idle %v, height %d)",
				participant.name, participant.engine.Idle(), participant.engine.Height())
		}
	}
	// And again, from another seat.
	actions, err = net.nodes[0].engine.Wake()
	if err != nil {
		t.Fatal(err)
	}
	net.dispatch(0, actions)
	net.runTo(2)
	if len(net.faults) != 0 {
		t.Fatalf("waking produced %d equivocation reports", len(net.faults))
	}
}

// TestSeatRestartedInsideAHeightWakesTheSet is the restart that must never
// leave a chain parked: every seat is down and comes back, one of them had
// already voted at the height. That seat must not hold the height -- the rest
// may be deciding it -- and what it re-sends must start everyone else.
func TestSeatRestartedInsideAHeightWakesTheSet(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	path := filepath.Join(t.TempDir(), SignStateFile)
	net := newNetworkWith(t, founders, nil, func(index int, _ *node, config *EngineConfig) {
		config.Idle = true
		if index != 1 {
			return
		}
		ledger, err := OpenSignState(path, 0)
		if err != nil {
			t.Fatal(err)
		}
		voted := Vote{ChainID: testChainID, Height: 1, Round: 0, Type: Prevote, Seat: founders[1].seat("").ID()}
		if err := voted.Sign(founders[1].priv); err != nil {
			t.Fatal(err)
		}
		if err := ledger.Record(voted); err != nil {
			t.Fatal(err)
		}
		config.Votes = ledger
	})
	net.start()
	if net.nodes[1].engine.Idle() {
		t.Fatal("a seat that had voted at height one held it after a restart")
	}
	net.runTo(1)
	if len(net.faults) != 0 {
		t.Fatalf("the restart produced %d equivocation reports", len(net.faults))
	}
}

// sourceNode turns the recorded chain's first node into a running node's
// HTTP face, with its engine thread served, and returns its address.
func sourceNode(t *testing.T, chain *recordedChain) (*Node, string) {
	t.Helper()
	return sourceNodeWith(t, chain, false)
}

func sourceNodeWith(t *testing.T, chain *recordedChain, archive bool) (*Node, string) {
	t.Helper()
	return sourceNodeConfigured(t, chain, func(config *NodeConfig) { config.Archive = archive })
}

func sourceNodeConfigured(t *testing.T, chain *recordedChain, configure func(*NodeConfig)) (*Node, string) {
	t.Helper()
	if err := chain.blocks.Close(); err != nil {
		t.Fatal(err)
	}
	if err := chain.store.Close(); err != nil {
		t.Fatal(err)
	}
	config := NodeConfig{Genesis: chain.net.genesis, Home: chain.home, Listen: "127.0.0.1:0",
		EVMEndpoint: "http://127.0.0.1:9", Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	configure(&config)
	node, err := NewNode(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := node.recover(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case handle := <-node.events:
				handle()
			case <-done:
				return
			}
		}
	}()
	server := httptest.NewServer(node.routes())
	t.Cleanup(func() {
		server.Close()
		close(done)
		node.Close()
	})
	return node, server.URL
}

func syncConfig(chain *recordedChain, home, peer string) NodeConfig {
	return NodeConfig{Genesis: chain.net.genesis, Home: home, Peers: []string{peer}}
}

const decade = 10 * 365 * 24 * time.Hour

// TestStateSyncProvesWhatItInstalls starts nodes from a peer that has pruned
// its blocks, by each route a node can take: a trusted header at, below and
// above the snapshot, a node's own stale history, and the refusals.
func TestStateSyncProvesWhatItInstalls(t *testing.T) {
	chain := buildRecordedChain(t)
	top := chain.blocks.Height()
	source, peer := sourceNode(t, chain)
	snapshot := top - 3
	if err := source.takeSnapshot(snapshot); err != nil {
		t.Fatal(err)
	}
	if _, err := source.blocks.Prune(snapshot, 1); err != nil {
		t.Fatal(err)
	}
	header := func(height uint64) Header { return chain.records[height].Block.Header }
	ctx := context.Background()

	installed := func(home string) *Node {
		t.Helper()
		node, err := NewNode(NodeConfig{Genesis: chain.net.genesis, Home: home, Listen: "127.0.0.1:0",
			EVMEndpoint: "http://127.0.0.1:9", Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { node.Close() })
		if err := node.recover(); err != nil {
			t.Fatal(err)
		}
		if node.Height() != snapshot || node.store.LatestVersion() != int64(snapshot) {
			t.Fatalf("started at height %d, state %d; want both %d", node.Height(), node.store.LatestVersion(), snapshot)
		}
		root := header(snapshot).StateRoot
		if got := node.state.Store().WorkingHash(); string(got) != string(root[:]) {
			t.Fatal("the installed state does not have the snapshot block's root")
		}
		// Evidence from before the snapshot is judged exactly as before.
		for height := uint64(1); height < snapshot; height++ {
			set, err := SeatSetAt(node.state, chain.net.genesis, height)
			if err != nil {
				t.Fatalf("judging height %d on the synced node: %v", height, err)
			}
			if set.Hash() != chain.sets[height] {
				t.Fatalf("synced node sees set %s at %d, want %s", set.Hash().Short(), height, chain.sets[height].Short())
			}
		}
		return node
	}

	// An empty home with a trusted header at the snapshot.
	home := t.TempDir()
	ok, err := StateSync(ctx, syncConfig(chain, home, peer), &Trust{Height: snapshot, Hash: header(snapshot).BlockHash()}, decade)
	if err != nil || !ok {
		t.Fatalf("sync at the trusted height: %v %v", ok, err)
	}
	installed(home)

	// A trusted header from before both seat changes: the snapshot's commit
	// must carry over a third of that older set's power.
	home = t.TempDir()
	ok, err = StateSync(ctx, syncConfig(chain, home, peer), &Trust{Height: 2, Hash: header(2).BlockHash()}, decade)
	if err != nil || !ok {
		t.Fatalf("sync from an older trusted header: %v %v", ok, err)
	}
	installed(home)

	// A trusted header newer than the snapshot: the hashes lead back to it.
	home = t.TempDir()
	ok, err = StateSync(ctx, syncConfig(chain, home, peer), &Trust{Height: top, Hash: header(top).BlockHash()}, decade)
	if err != nil || !ok {
		t.Fatalf("sync from a newer trusted header: %v %v", ok, err)
	}
	installed(home)

	// A node with history of its own, fallen behind the peer's kept blocks,
	// trusts its own last block.
	home = t.TempDir()
	own, err := OpenBlockStore(filepath.Join(home, "blocks"))
	if err != nil {
		t.Fatal(err)
	}
	for height := uint64(1); height <= 5; height++ {
		record := chain.records[height]
		set, _ := record.SeatSet()
		if err := own.Persist(record.Block, record.Commit, set); err != nil {
			t.Fatal(err)
		}
	}
	own.Close()
	ok, err = StateSync(ctx, syncConfig(chain, home, peer), nil, decade)
	if err != nil || !ok {
		t.Fatalf("sync of a stale node: %v %v", ok, err)
	}
	installed(home)

	// A node that lost its state while its own blocks are pruned cannot
	// replay, and no peer is ahead of it: it rebuilds from a snapshot all the
	// same, trusting its own top block.
	home = t.TempDir()
	own, err = OpenBlockStore(filepath.Join(home, "blocks"))
	if err != nil {
		t.Fatal(err)
	}
	for height := uint64(1); height <= top; height++ {
		record := chain.records[height]
		set, _ := record.SeatSet()
		if err := own.Persist(record.Block, record.Commit, set); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := own.Prune(top-1, 1); err != nil {
		t.Fatal(err)
	}
	own.Close()
	ok, err = StateSync(ctx, syncConfig(chain, home, peer), nil, decade)
	if err != nil || !ok {
		t.Fatalf("sync of a node that lost its state: %v %v", ok, err)
	}
	installed(home)
	// With no peer to answer, it says why instead of failing a replay.
	lostHome := t.TempDir()
	own, err = OpenBlockStore(filepath.Join(lostHome, "blocks"))
	if err != nil {
		t.Fatal(err)
	}
	for height := uint64(1); height <= top; height++ {
		record := chain.records[height]
		set, _ := record.SeatSet()
		if err := own.Persist(record.Block, record.Commit, set); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := own.Prune(top-1, 1); err != nil {
		t.Fatal(err)
	}
	own.Close()
	_, err = StateSync(ctx, syncConfig(chain, lostHome, "http://127.0.0.1:9"), nil, decade)
	if err == nil || !strings.Contains(err.Error(), "behind its pruned blocks") {
		t.Fatalf("a lost state with no peer: got %v", err)
	}

	// Refusals.
	_, err = StateSync(ctx, syncConfig(chain, t.TempDir(), peer), &Trust{Height: snapshot, Hash: header(snapshot - 1).BlockHash()}, decade)
	if err == nil {
		t.Fatal("a trusted hash no peer holds was accepted")
	}
	_, err = StateSync(ctx, syncConfig(chain, t.TempDir(), peer), &Trust{Height: snapshot, Hash: header(snapshot).BlockHash()}, time.Hour)
	if err == nil || !strings.Contains(err.Error(), "trusting period") {
		t.Fatalf("a trusted header past the trusting period: got %v", err)
	}
	_, err = StateSync(ctx, syncConfig(chain, t.TempDir(), peer), nil, decade)
	if err == nil {
		t.Fatal("an empty home with no trusted header synced from a pruned peer")
	}
	// A node the peers can still serve block by block is left alone.
	home = t.TempDir()
	own, err = OpenBlockStore(filepath.Join(home, "blocks"))
	if err != nil {
		t.Fatal(err)
	}
	for height := uint64(1); height < snapshot; height++ {
		record := chain.records[height]
		set, _ := record.SeatSet()
		if err := own.Persist(record.Block, record.Commit, set); err != nil {
			t.Fatal(err)
		}
	}
	own.Close()
	if ok, err := StateSync(ctx, syncConfig(chain, home, peer), nil, decade); ok || err != nil {
		t.Fatalf("a node that can catch up by blocks was synced anyway: %v %v", ok, err)
	}
}

// TestInterruptedSwapIsFinished stops a snapshot swap after its first rename.
func TestInterruptedSwapIsFinished(t *testing.T) {
	home := t.TempDir()
	mark := func(dir, label string) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "label"), []byte(label), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// state has already been swapped; blocks has not.
	mark(filepath.Join(home, "state"), "new")
	mark(filepath.Join(home, "state.pre-statesync"), "old")
	mark(filepath.Join(home, "blocks"), "old")
	mark(filepath.Join(home, ".statesync", "blocks"), "new")
	if err := os.WriteFile(filepath.Join(home, "statesync.json"), []byte(`{"height":9}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := finishStateSync(home); err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"state", "blocks"} {
		raw, err := os.ReadFile(filepath.Join(home, part, "label"))
		if err != nil || string(raw) != "new" {
			t.Fatalf("%s after finishing the swap: %q %v", part, raw, err)
		}
	}
	for _, gone := range []string{"statesync.json", ".statesync", "state.pre-statesync", "blocks.pre-statesync"} {
		if _, err := os.Stat(filepath.Join(home, gone)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s is still there after the swap finished", gone)
		}
	}
	// Nothing to finish is not an error.
	if err := finishStateSync(home); err != nil {
		t.Fatal(err)
	}
}

// TestMaintenanceKeepsWhatIsOwed runs the node's own maintenance with small
// windows: it takes snapshots, keeps only the newest two, prunes blocks and
// state versions, and leaves evidence judgeable throughout.
func TestMaintenanceKeepsWhatIsOwed(t *testing.T) {
	saved := []any{FullWindow, HeaderWindow, StateVersionsKept, SnapshotEvery}
	t.Cleanup(func() {
		FullWindow, HeaderWindow = saved[0].(uint64), saved[1].(uint64)
		StateVersionsKept, SnapshotEvery = saved[2].(int64), saved[3].(uint64)
	})
	FullWindow, HeaderWindow, StateVersionsKept, SnapshotEvery = 6, 12, 4, 5

	chain := buildRecordedChain(t)
	top := chain.blocks.Height()
	node, _ := sourceNode(t, chain)
	for pass := 0; pass < 4; pass++ {
		node.maintain()
	}
	snapshots, err := listSnapshots(chain.home)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshots) != 1 || snapshots[0].Height != top-top%5 {
		t.Fatalf("snapshots %+v, want one at %d (a chain this short has passed one boundary since start)", snapshots, top-top%5)
	}
	if node.blocks.Base() != top-FullWindow || node.blocks.HeaderBase() != top-HeaderWindow {
		t.Fatalf("pruned to base %d headers %d, want %d %d", node.blocks.Base(), node.blocks.HeaderBase(), top-FullWindow, top-HeaderWindow)
	}
	if first := node.store.FirstVersion(); first <= 1 {
		t.Fatalf("no state version was pruned (first held is %d)", first)
	}
	for height := top - HeaderWindow; height <= top; height++ {
		set, err := SeatSetAt(node.state, chain.net.genesis, height)
		if err != nil {
			t.Fatalf("judging height %d after maintenance: %v", height, err)
		}
		if set.Hash() != chain.sets[height] {
			t.Fatalf("height %d judged against set %s, want %s", height, set.Hash().Short(), chain.sets[height].Short())
		}
	}
}

// TestNodeWithoutSnapshotsTakesAndServesNone runs maintenance across a
// snapshot boundary on a node started with NoSnapshots and an old export
// already in its home. It exports nothing, offers nothing, holds no state
// version back for the old export, and still prunes; a node syncing from it
// alone finds nothing to start from.
func TestNodeWithoutSnapshotsTakesAndServesNone(t *testing.T) {
	saved := []any{FullWindow, HeaderWindow, StateVersionsKept, SnapshotEvery}
	t.Cleanup(func() {
		FullWindow, HeaderWindow = saved[0].(uint64), saved[1].(uint64)
		StateVersionsKept, SnapshotEvery = saved[2].(int64), saved[3].(uint64)
	})
	FullWindow, HeaderWindow, StateVersionsKept, SnapshotEvery = 6, 12, 4, 5

	chain := buildRecordedChain(t)
	top := chain.blocks.Height()
	// An export left from when the node still took them.
	old := uint64(5)
	if err := os.MkdirAll(snapshotDir(chain.home), 0o700); err != nil {
		t.Fatal(err)
	}
	header := chain.records[old].Block.Header
	meta, err := json.Marshal(SnapshotInfo{Height: old, Block: header.BlockHash(), StateRoot: header.StateRoot, Size: 4})
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSuffix(snapshotPath(chain.home, old), ".snap.gz")
	if err := os.WriteFile(base+".json", meta, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(base+".snap.gz", []byte("gzip"), 0o600); err != nil {
		t.Fatal(err)
	}

	node, peer := sourceNodeConfigured(t, chain, func(config *NodeConfig) { config.NoSnapshots = true })
	if got := node.lastSnapshot.Load(); got != 0 {
		t.Fatalf("the node counts the old export at %d as its latest", got)
	}
	for pass := 0; pass < 4; pass++ {
		node.maintain()
	}
	snapshots, err := listSnapshots(chain.home)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshots) != 1 || snapshots[0].Height != old {
		t.Fatalf("snapshots %+v, want only the old one at %d (boundary %d passed with snapshots off)", snapshots, old, top-top%5)
	}
	if node.blocks.Base() != top-FullWindow || node.blocks.HeaderBase() != top-HeaderWindow {
		t.Fatalf("pruned to base %d headers %d, want %d %d", node.blocks.Base(), node.blocks.HeaderBase(), top-FullWindow, top-HeaderWindow)
	}
	if first := node.store.FirstVersion(); first <= 1 {
		t.Fatalf("no state version was pruned (first held is %d)", first)
	}

	offered, err := fetchJSON[[]SnapshotInfo](context.Background(), http.DefaultClient, peer+"/snapshots")
	if err != nil {
		t.Fatal(err)
	}
	if len(offered) != 0 {
		t.Fatalf("the node offers %+v", offered)
	}
	response, err := http.Get(fmt.Sprintf("%s/snapshot?height=%d", peer, old))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("the old export is served with status %d", response.StatusCode)
	}

	if _, err := node.blocks.Prune(top-1, 1); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	installed, err := StateSync(context.Background(), syncConfig(chain, home, peer),
		&Trust{Height: top - 1, Hash: chain.records[top-1].Block.Header.BlockHash()}, decade)
	if installed || err == nil || !strings.Contains(err.Error(), "offers no snapshot") {
		t.Fatalf("syncing from a node that serves no snapshots: installed %v, error %v", installed, err)
	}
}

// TestCatchUpWaitsOutAnUnansweringAssetLayer has a node catch up while its own
// asset-layer endpoint answers every request with HTTP 429. The fetched block
// is not at fault, so catch-up pauses, longer each time, instead of checking
// the same block again through every peer every pass and keeping the
// endpoint's limit spent.
func TestCatchUpWaitsOutAnUnansweringAssetLayer(t *testing.T) {
	chain := buildRecordedChain(t)
	_, peer := sourceNode(t, chain)
	var calls atomic.Int32
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "too many requests", http.StatusTooManyRequests)
	}))
	defer limited.Close()

	node, err := NewNode(NodeConfig{Genesis: chain.net.genesis, Home: t.TempDir(), Listen: "127.0.0.1:0",
		Peers: []string{peer}, EVMEndpoint: limited.URL, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if err := node.recover(); err != nil {
		t.Fatal(err)
	}
	actions, err := node.engine.Start(node.parent, node.commit, node.parents)
	if err != nil {
		t.Fatal(err)
	}
	node.perform(actions)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case handle := <-node.events:
				handle()
			case <-done:
				return
			}
		}
	}()
	t.Cleanup(func() {
		close(done)
		node.Close()
	})

	// The first height whose anchor moves on is the first this node must
	// check against its endpoint.
	start := chain.net.genesis.Anchor
	first := uint64(0)
	for height := uint64(1); height <= chain.blocks.Height(); height++ {
		if chain.records[height].Block.Anchor.Height > start.Height {
			first = height
			break
		}
		start = AnchorHead{Contract: start.Contract, Height: chain.records[height].Block.Anchor.Height,
			Hash: chain.records[height].Block.Anchor.Hash}
	}
	if first == 0 {
		t.Fatal("the recorded chain never moves its anchor")
	}

	node.syncOnce()
	if node.Height() != first-1 {
		t.Fatalf("caught up to %d; want %d, the last height before the anchor moves", node.Height(), first-1)
	}
	if calls.Load() == 0 {
		t.Fatal("the endpoint was never asked")
	}
	if node.syncPause != 4*time.Second || !node.syncResume.After(time.Now()) {
		t.Fatalf("pause %s until %s; want 4s from now", node.syncPause, node.syncResume)
	}
	asked := calls.Load()
	node.syncOnce()
	node.syncOnce()
	if calls.Load() != asked || node.Height() != first-1 {
		t.Fatalf("catch-up went on during its pause: %d more requests, height %d", calls.Load()-asked, node.Height())
	}
	// Each repeat waits longer, up to a minute.
	for _, want := range []time.Duration{8 * time.Second, 16 * time.Second, 32 * time.Second, time.Minute, time.Minute} {
		node.syncResume = time.Time{}
		node.syncOnce()
		if node.syncPause != want {
			t.Fatalf("pause %s; want %s", node.syncPause, want)
		}
	}
	// What paused it is a read that went unanswered, not a check that failed.
	reader, err := l2.NewReader(limited.URL, chain.net.genesis.Params.StakeContract)
	if err != nil {
		t.Fatal(err)
	}
	source := NewAnchorSource(reader, chain.net.genesis.Params.L2Confirmations)
	if err := source.CheckCommittedAnchor(start, nil, chain.records[first].Block.Anchor); err == nil || !l2.Unanswered(err) {
		t.Fatalf("a rate-limited endpoint: got %v, want an unanswered read", err)
	}
}

// TestArchiveFillsInHistoryFromAnotherArchive brings an archive back from a
// snapshot, the way one that lost its disk would, and has it fill in every
// header down to the first block and every block that changed something from
// another archive. A peer that forges a block or leaves one out is caught; an
// honest peer beside it completes the job.
func TestArchiveFillsInHistoryFromAnotherArchive(t *testing.T) {
	chain := buildRecordedChain(t)
	top := chain.blocks.Height()
	source, peer := sourceNodeWith(t, chain, true)
	snapshot := top - 3
	if err := source.takeSnapshot(snapshot); err != nil {
		t.Fatal(err)
	}
	// The source holds the last few blocks below the snapshot in full, empty
	// ones among them, as an archive's window does; the new archive is to
	// take only what an archive keeps for good.
	window := uint64(6)
	if _, err := source.blocks.Prune(snapshot-window, snapshot-window); err != nil {
		t.Fatal(err)
	}
	empties := 0
	for height := snapshot - window; height < snapshot; height++ {
		if !chain.keeps(height, true) {
			empties++
		}
	}
	if empties == 0 {
		t.Fatal("no block in the source's window is one an archive drops")
	}
	header := func(height uint64) Header { return chain.records[height].Block.Header }
	ctx := context.Background()

	// The snapshot brings headers back only five heights, as a seat's would
	// bring them back only through the evidence window.
	headerWindow := HeaderWindow
	HeaderWindow = 5
	home := t.TempDir()
	ok, err := StateSync(ctx, syncConfig(chain, home, peer), &Trust{Height: snapshot, Hash: header(snapshot).BlockHash()}, decade)
	HeaderWindow = headerWindow
	if err != nil || !ok {
		t.Fatalf("sync: %v %v", ok, err)
	}
	node, err := NewNode(NodeConfig{Genesis: chain.net.genesis, Home: home, Listen: "127.0.0.1:0",
		EVMEndpoint: "http://127.0.0.1:9", Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Archive: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { node.Close() })
	if err := node.recover(); err != nil {
		t.Fatal(err)
	}
	if node.blocks.HeaderBase() <= 1 || node.blocks.Backfilled() {
		t.Fatalf("the synced node already holds headers from %d", node.blocks.HeaderBase())
	}

	liar := func(mode string) string {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			response, err := http.Get(peer + r.URL.RequestURI())
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			defer response.Body.Close()
			body, _ := io.ReadAll(response.Body)
			switch {
			case mode == "omit" && r.URL.Path == "/kept":
				body = []byte(`{"heights":[]}`)
			case mode == "forge" && r.URL.Path == "/block" && response.StatusCode == http.StatusOK:
				var record BlockRecord
				if err := json.Unmarshal(body, &record); err == nil && record.Block != nil {
					if n := len(record.Block.Txs); n > 0 {
						record.Block.Txs = record.Block.Txs[:n-1]
					} else {
						record.Block.Anchor.StakeTotal++
						record.Block.Anchor.StakeTotalKnown = true
					}
					body, _ = json.Marshal(record)
				}
			}
			w.WriteHeader(response.StatusCode)
			_, _ = w.Write(body)
		}))
		t.Cleanup(server.Close)
		return server.URL
	}
	forger, hider := liar("forge"), liar("omit")

	node.config.Peers = []string{forger}
	if err := node.backfillArchive(ctx); err == nil || node.blocks.Backfilled() {
		t.Fatalf("history from a peer that forges blocks was accepted (err %v)", err)
	}
	node.config.Peers = []string{hider}
	if err := node.backfillArchive(ctx); err == nil || !strings.Contains(err.Error(), "no archive peer offers it") {
		t.Fatalf("a peer hiding blocks with transactions: got %v", err)
	}
	node.config.Peers = []string{forger, hider, peer}
	if err := node.backfillArchive(ctx); err != nil {
		t.Fatalf("filling in from an honest archive beside two liars: %v", err)
	}
	if !node.blocks.Backfilled() || node.blocks.HeaderBase() != 1 {
		t.Fatalf("backfilled=%v, headers from %d", node.blocks.Backfilled(), node.blocks.HeaderBase())
	}
	work := 0
	for height := uint64(1); height < snapshot; height++ {
		got, err := node.blocks.Header(height)
		if err != nil || got.BlockHash() != header(height).BlockHash() {
			t.Fatalf("header %d: %v", height, err)
		}
		record, err := node.blocks.Load(height)
		if !chain.keeps(height, true) {
			if !errors.Is(err, ErrPruned) {
				t.Fatalf("block %d: want ErrPruned, got %v", height, err)
			}
			continue
		}
		if chain.changedSomething(height) {
			work++
		}
		if err != nil || record.Block.Header.BlockHash() != header(height).BlockHash() {
			t.Fatalf("block %d, kept by any archive, is missing: %v", height, err)
		}
		if len(record.Block.Txs) != len(chain.records[height].Block.Txs) {
			t.Fatalf("block %d came back with %d transactions, not %d", height, len(record.Block.Txs), len(chain.records[height].Block.Txs))
		}
	}
	if work == 0 {
		t.Fatal("no block that changed something was filled in")
	}
	// It holds that history and nothing more, and serves it as the archive
	// it came from does.
	mine, err := node.blocks.Kept(1, snapshot-1)
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := source.blocks.Archival(1, snapshot-1)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(mine) != fmt.Sprint(theirs) {
		t.Fatalf("it keeps %v below the snapshot; the archive it came from keeps %v", mine, theirs)
	}
	// Each side holds to that on its own: the source does not offer an empty
	// block of its window, and the archive, handed one, checks it and does
	// not keep it.
	for height := snapshot - window; height < snapshot; height++ {
		if chain.keeps(height, true) {
			continue
		}
		offered, err := source.blocks.Archival(height, height)
		if err != nil || len(offered) != 0 {
			t.Fatalf("the source offers block %d, which an archive drops (%v)", height, err)
		}
		stored, err := node.blocks.AddBody(testChainID, chain.records[height])
		if err != nil || stored {
			t.Fatalf("handed block %d, which an archive drops, it stored=%v (%v)", height, stored, err)
		}
		if _, err := node.blocks.Load(height); !errors.Is(err, ErrPruned) {
			t.Fatalf("block %d: want ErrPruned, got %v", height, err)
		}
	}
}
