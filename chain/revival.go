package chain

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"time"

	"github.com/P-HOW/linkis/internal/l1store"
)

// Bringing the chain back from a copy.
//
// Every machine can be lost at once, and the chain then starts again from a
// copy of a home, on new machines, with the seats' keys. The copy may be a few
// blocks old, or a few days. What the lost blocks decided is decided again, and
// three things must not follow from that:
//
//   - A seat must not sign two answers to one question. It has no record of what
//     it signed in the blocks the copy lacks, and two votes at one height and
//     round slash it for good, on the asset layer too. So a set that was brought
//     back begins every height at a round no seat can have voted in: the
//     seconds from genesis to the revival. A round takes seconds, so none that
//     was ever reached, before or in an earlier revival, is as high.
//
//   - The asset layer must not be told the same thing twice. It keeps what it
//     was told in the lost blocks. Cashouts, freezes and penalties it refuses by
//     their names. Reward epochs are numbered, so the seats look at which the
//     asset layer has settled and carry on after the last; see SightEpochs.
//
//   - The old machines must not carry on beside the new ones, should their owner
//     get them back. The seats of a chain that was brought back publish their
//     set again. A seat that finds a set on the asset layer its own chain knows
//     nothing of is on the old chain, or has yet to catch up. It does not vote,
//     and carries nothing, for as long as that is so.

// Revival is when a seat's chain was brought back, kept with its votes.
type Revival struct {
	// At is the time in Unix milliseconds, the same for every seat of the set.
	At int64 `json:"at"`
	// Round is where every height begins since.
	Round uint32 `json:"round"`
}

// revivalRound is where heights begin on a chain brought back at a time.
func revivalRound(genesis, at int64) (uint32, error) {
	seconds := (at - genesis) / 1000
	if seconds < 1 || seconds > 1<<31-1<<20 {
		return 0, fmt.Errorf("a chain that began at %d cannot be brought back at %d", genesis, at)
	}
	return uint32(seconds), nil
}

// RevivedHome is what a home brought back holds.
type RevivedHome struct {
	Height    uint64 `json:"height"`
	BlockHash Hash   `json:"block_hash"`
	StateRoot Hash   `json:"state_root"`
	// Time is the block's, in Unix milliseconds.
	Time  int64        `json:"time"`
	Seats []ActiveSeat `json:"seats"`
	// Epoch is the open reward epoch.
	Epoch   uint64   `json:"epoch"`
	Revival *Revival `json:"revival,omitempty"`
}

// InspectHome opens the home of a node that is not running and proves that what
// it holds is whole: that a quorum signed its last block, and that its state is
// the one that block names.
func InspectHome(home string, genesis Genesis) (RevivedHome, error) {
	var out RevivedHome
	if err := genesis.Validate(); err != nil {
		return out, fmt.Errorf("genesis: %w", err)
	}
	for _, part := range []string{"state", "blocks"} {
		// Opening a store makes one that is not there.
		if _, err := os.Stat(filepath.Join(home, part)); err != nil {
			return out, fmt.Errorf("%s is not the home of a node: %w", home, err)
		}
	}
	blocks, err := OpenBlockStore(filepath.Join(home, "blocks"))
	if err != nil {
		return out, err
	}
	defer blocks.Close()
	store, err := l1store.OpenSynced(filepath.Join(home, "state"))
	if err != nil {
		return out, fmt.Errorf("opening state: %w", err)
	}
	defer store.Close()
	top, version := blocks.Height(), uint64(max(0, store.LatestVersion()))
	if top == 0 || version == 0 {
		return out, fmt.Errorf("%s holds no chain", home)
	}
	if version > top || top-version > 1 {
		return out, fmt.Errorf("%s holds blocks up to %d and state at %d", home, top, version)
	}
	record, err := blocks.Load(top)
	if err != nil {
		return out, err
	}
	set, err := record.SeatSet()
	if err != nil {
		return out, err
	}
	header := record.Block.Header
	if record.Commit == nil || record.Commit.Block != header.BlockHash() || record.Commit.Height != top {
		return out, fmt.Errorf("block %d is not the one its votes are for", top)
	}
	power, err := record.Commit.Verify(genesis.Params.ChainID, set)
	if err != nil {
		return out, fmt.Errorf("the votes for block %d: %w", top, err)
	}
	if !set.Reached(power) {
		return out, fmt.Errorf("block %d was signed by %d of %d, which is no quorum", top, power, set.Total())
	}
	held := header
	if version < top {
		// The last block had not been carried out yet; starting does that.
		earlier, err := blocks.Load(version)
		if err != nil {
			return out, err
		}
		held = earlier.Block.Header
	}
	root, err := store.Root(int64(version))
	if err != nil {
		return out, err
	}
	if string(root) != string(held.StateRoot[:]) {
		return out, fmt.Errorf("the state at %d is not the one its block names", version)
	}
	view, err := store.ViewAt(0)
	if err != nil {
		return out, err
	}
	if clock, open, err := committedRecord[marketClock](view, marketClockKey); err != nil {
		return out, err
	} else if open {
		out.Epoch = clock.Epoch
	}
	out.Height, out.BlockHash, out.StateRoot, out.Time, out.Seats = top, header.BlockHash(), header.StateRoot, header.Time, set.Seats()
	return out, nil
}

// ReviveHome prepares a copy of a home for a seat of a chain that is being
// brought back. at is the same for every seat. The seats' former machines must
// be gone for good.
func ReviveHome(home string, genesis Genesis, at time.Time) (RevivedHome, error) {
	out, err := InspectHome(home, genesis)
	if err != nil {
		return out, err
	}
	if out.Time >= at.UnixMilli() {
		return out, fmt.Errorf("the last block is from %d, and the chain cannot be brought back before that", out.Time)
	}
	round, err := revivalRound(genesis.Time, at.UnixMilli())
	if err != nil {
		return out, err
	}
	path := filepath.Join(home, SignStateFile)
	before, err := OpenSignState(path, 0)
	if err != nil {
		return out, err
	}
	if was := before.record.Revival; was != nil && was.At > at.UnixMilli() {
		return out, fmt.Errorf("this home was already brought back at %d, after %d", was.At, at.UnixMilli())
	}
	revived := &SignState{path: path, known: true, record: signRecord{
		// Everything up to the last block is settled.
		Height: out.Height, Votes: []Vote{}, Revival: &Revival{At: at.UnixMilli(), Round: round},
	}}
	if err := revived.save(); err != nil {
		return out, err
	}
	out.Revival = revived.record.Revival
	return out, nil
}

// fencedLedger keeps a seat from voting while another chain has taken over.
type fencedLedger struct {
	*SignState
	superseded *atomic.Bool
}

func (f fencedLedger) Prior(height uint64, round uint32, kind VoteType) (Vote, bool, error) {
	if f.superseded.Load() {
		return Vote{}, false, fmt.Errorf("%w: the asset layer holds a seat set this chain has not published", ErrMayHaveSigned)
	}
	return f.SignState.Prior(height, round, kind)
}

const (
	// supersededPoll is how often a seat looks whether its chain is still the
	// one the asset layer knows, and supersededPollFenced while it is not.
	supersededPoll       = 30 * time.Second
	supersededPollFenced = 5 * time.Second
)

// lookForSuccessor finds out whether another chain has taken this one's place.
// An asset layer that does not answer changes nothing.
func (n *Node) lookForSuccessor(ctx context.Context) error {
	chainID, err := n.anchors.ChainID(ctx)
	if err != nil {
		return err
	}
	verifier, err := n.anchors.reader.Verifier(ctx, 0)
	if err != nil || verifier == "" {
		return err
	}
	held, err := n.anchors.reader.SeatEpoch(ctx, verifier)
	if err != nil {
		return err
	}
	latest, _, err := LatestSeats(n.store, chainID, verifier)
	if err != nil {
		return err
	}
	superseded := held > latest.Epoch && held > uint64(n.revivedAt)
	if was := n.superseded.Swap(superseded); superseded && !was {
		n.log.Error("this seat does not vote: the asset layer holds a seat set this chain has not published. "+
			"Either this node has yet to catch up, or the chain was brought back elsewhere and this one is over",
			"asset_layer_epoch", held, "own_epoch", latest.Epoch, "height", n.Height())
	} else if was && !superseded {
		n.log.Info("this seat votes again: the asset layer's seat set is this chain's", "epoch", latest.Epoch)
	}
	return nil
}

// watchForSuccessor looks now and then, off the engine's thread.
func (n *Node) watchForSuccessor(now time.Time) {
	if n.config.Key == nil {
		return
	}
	every := supersededPoll
	if n.superseded.Load() {
		every = supersededPollFenced
	}
	n.mu.Lock()
	if now.Sub(n.successorLookedAt) < every {
		n.mu.Unlock()
		return
	}
	n.successorLookedAt = now
	n.mu.Unlock()
	if !n.lookingForSuccessor.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer n.lookingForSuccessor.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := n.lookForSuccessor(ctx); err != nil {
			n.log.Warn("looking whether the asset layer still knows this chain", "error", err.Error())
		}
	}()
}

// renewal is the request that publishes an unchanged seat set again, which a
// chain that was brought back owes once; nil if it does not.
func (n *Node) renewal(latest SeatPublication, found bool, accounts []string) *RequestSeats {
	if n.revivedAt == 0 || !found || latest.Epoch >= uint64(n.revivedAt) || !slices.Equal(latest.Accounts, accounts) {
		return nil
	}
	body := &RequestSeats{DestinationChainID: latest.DestinationChainID, DestinationContract: latest.DestinationContract,
		Accounts: accounts, Renew: uint64(n.revivedAt)}
	view, err := n.store.ViewAt(0)
	if err != nil {
		return nil
	}
	if _, voted, err := committedRecord[Hash](view, renewalVotes(*body)+string(n.config.Seat)); err != nil || voted {
		return nil
	}
	return body
}

// ---- Reward epochs the asset layer settled in blocks this chain has lost.

const (
	// KindSightEpochs is a seat's statement of which epochs are settled.
	KindSightEpochs TxKind = "SIGHT_EPOCHS"

	epochVotePrefix = "votes/epochs/"

	// epochsWaitMillis is how long after a standstill no epoch is closed: time
	// for the seats to see and say which epochs the asset layer has.
	epochsWaitMillis = int64(10 * 60 * 1000)
	// epochsPoll is how often a seat looks meanwhile.
	epochsPoll = 10 * time.Second
)

// SightEpochs says that the asset layer has settled reward epochs this chain
// still has open, up to Epoch, which ran to End. Once a quorum of seats says
// the same, the chain goes on with the epoch after it, from End. What it had
// counted for the open epoch was counted by the blocks it has lost as well, and
// has been paid.
type SightEpochs struct {
	Epoch uint64 `json:"epoch"`
	// End is in Unix milliseconds.
	End int64 `json:"end"`
}

func (SightEpochs) Kind() TxKind  { return KindSightEpochs }
func (SightEpochs) Roles() []Role { return []Role{RoleCoordinator} }
func (s SightEpochs) Validate() error {
	if s.Epoch == 0 {
		return errors.New("reward epochs are numbered from one")
	}
	return timestamp("epoch end", s.End)
}

func (m *market) sightEpochs(from Signer, body SightEpochs) error {
	if m.now < m.schedule.ResumeFrom {
		return fmt.Errorf("%s: seats do not report this yet", body.Kind())
	}
	if body.Epoch < m.clock.Epoch {
		return fmt.Errorf("this chain has closed epoch %d itself", body.Epoch)
	}
	if body.End > m.now {
		return fmt.Errorf("epoch %d cannot have been settled before it ended at %d", body.Epoch, body.End)
	}
	agreed, err := seatVote(m.state, m.seats, from, epochVotePrefix, body)
	if err != nil || !agreed {
		return err
	}
	for _, entry := range m.state.store.WorkingEntries([]byte(tallyPrefix)) {
		if err := m.remove(string(entry.Key)); err != nil {
			return err
		}
	}
	m.tallies, m.credits = map[string]*providerTally{}, map[string]uint64{}
	m.clock.Epoch = body.Epoch + 1
	m.clock.EpochStart = max(m.clock.EpochStart, body.End)
	if m.clock.EpochEnd <= m.clock.EpochStart {
		m.clock.EpochEnd = m.clock.EpochStart + m.rules.EpochMillis
	}
	return nil
}

// lookAtEpochs has a seat say, in the minutes after its chain stood still,
// which epochs the asset layer has settled without it.
func (n *Node) lookAtEpochs(now time.Time) {
	if !n.looksAhead() || n.superseded.Load() {
		return
	}
	n.mu.Lock()
	if now.Sub(n.epochsLookedAt) < epochsPoll {
		n.mu.Unlock()
		return
	}
	n.epochsLookedAt = now
	n.mu.Unlock()
	if !n.lookingAtEpochs.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer n.lookingAtEpochs.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		if err := n.reportEpochs(ctx, *n.config.Genesis.market()); err != nil {
			n.log.Warn("looking at which reward epochs the asset layer has settled", "error", err.Error())
		}
	}()
}

func (n *Node) reportEpochs(ctx context.Context, schedule MarketSchedule) error {
	ahead, clock, ready, err := n.lookFrom()
	if err != nil || !ready || clock.ResumedAt == 0 {
		return err
	}
	reader := n.anchors.reader
	last := uint64(0)
	for epoch := clock.Epoch; ; epoch++ {
		used, err := reader.EpochUsed(ctx, schedule.RootManager, epoch)
		if err != nil {
			return err
		}
		if !used {
			break
		}
		last = epoch
	}
	if last == 0 {
		return nil
	}
	if n.settledEpoch.Epoch != last {
		// It was settled after this epoch began. Blocks come twelve seconds
		// apart at the least, so counting back so many goes far enough.
		head, err := reader.Head(ctx)
		if err != nil {
			return err
		}
		back := uint64(max(0, ahead.now.UnixMilli()-clock.EpochStart))/12_000 + 300
		end, err := reader.EpochEnd(ctx, schedule.RootManager, last, head-min(head, back), head)
		if err != nil {
			return err
		}
		n.settledEpoch = SightEpochs{Epoch: last, End: int64(end) * 1000}
	}
	body := n.settledEpoch
	said, voted, err := committedRecord[Hash](ahead.view, epochVotePrefix+string(n.config.Seat))
	if err != nil {
		return err
	}
	if digest, err := HashOf(body); err != nil || (voted && said == digest) {
		return err
	}
	if ahead.now.Sub(n.settledEpochSent) < sightingAgainAfter {
		return nil
	}
	digest, err := n.sendOwn(&body)
	if err != nil {
		return err
	}
	n.settledEpochSent = ahead.now
	n.log.Info("reported reward epochs the asset layer settled in blocks this chain has lost",
		"open", clock.Epoch, "settled", last, "end", body.End, "tx", digest.Short())
	return nil
}
