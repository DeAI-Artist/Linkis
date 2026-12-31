package chain

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/P-HOW/linkis/chain/l2"
	"github.com/P-HOW/linkis/internal/canonicaljson"
)

// AnchorSource is a node's own window onto the asset layer.
//
// It serves two jobs that must not be allowed to drift apart: building the
// anchor this node proposes, and checking the anchor someone else proposed.
// Both go through the same reader and the same rules, so a node can never
// propose something it would itself refuse.
type AnchorSource struct {
	reader        *l2.Reader
	confirmations uint64
	// maxAdvance bounds how far one block may move the anchor. Without it the
	// first block after a long outage would have to scan millions of asset-
	// layer blocks before anyone could vote on it.
	maxAdvance uint64
	// maxEvents bounds how many events one anchor carries. The range is cut on
	// a block boundary so it stays exhaustive: an anchor that covered only
	// some of a block's events could leave an unstake out.
	maxEvents int

	mu        sync.Mutex
	head      uint64
	headAt    time.Time
	headTTL   time.Duration
	cacheFrom uint64
	cacheTo   uint64
	cached    []l2.Event
	cacheOK   bool
	// chainID is the asset layer's chain id, read once: see ChainID.
	chainID uint64
	// positions keeps balances already read, by account and block.
	positions map[string]l2.Position
	// totals and hashes keep the staked total and the block hash already read
	// at a numbered block. Like a balance, neither changes once the block is
	// settled, yet every proposal and every check of one read both again: on
	// the stress run that was most of the asset-layer time on the engine's
	// thread, up to 0.8 s of a height.
	totals map[uint64]stakeTotal
	hashes map[uint64]string
	// changes keeps the provider registry's changes by block and by where the
	// reading started.
	changes map[string]*ProviderChanges
	// risen are the stake events last read ahead of the anchor, over asset-
	// layer blocks risenFrom to risenTo. See sighting.go.
	risen              []l2.Event
	risenFrom, risenTo uint64
	// moved are the providers last found to have changed ahead of the anchor,
	// the same way. See provider_sighting.go.
	moved              []l2.ProviderPlace
	movedFrom, movedTo uint64
}

type stakeTotal struct {
	units uint64
	known bool
}

// NewAnchorSource builds a node's asset-layer window.
func NewAnchorSource(reader *l2.Reader, confirmations uint64) *AnchorSource {
	if confirmations == 0 {
		confirmations = 1
	}
	return &AnchorSource{
		reader: reader, confirmations: confirmations,
		maxAdvance: 5000, maxEvents: 512, headTTL: 2 * time.Second,
	}
}

// Contract reports the contract this source watches.
func (s *AnchorSource) Contract() string { return s.reader.Contract() }

// confirmedHead is the highest asset-layer block this node considers settled.
func (s *AnchorSource) confirmedHead(ctx context.Context) (uint64, error) {
	s.mu.Lock()
	if s.cacheOK && time.Since(s.headAt) < s.headTTL {
		head := s.head
		s.mu.Unlock()
		return s.settled(head), nil
	}
	s.mu.Unlock()

	head, err := s.reader.Head(ctx)
	if err != nil {
		return 0, err
	}
	s.mu.Lock()
	s.head, s.headAt, s.cacheOK = head, time.Now(), true
	s.mu.Unlock()
	return s.settled(head), nil
}

func (s *AnchorSource) settled(head uint64) uint64 {
	if head <= s.confirmations {
		return 0
	}
	return head - s.confirmations
}

// logs reads a range, reusing the last result when a proposal and its checks
// ask for the same window.
func (s *AnchorSource) logs(ctx context.Context, from, to uint64) ([]l2.Event, error) {
	s.mu.Lock()
	if s.cacheOK && s.cacheFrom == from && s.cacheTo == to {
		events := append([]l2.Event(nil), s.cached...)
		s.mu.Unlock()
		return events, nil
	}
	s.mu.Unlock()

	events, err := s.reader.Logs(ctx, from, to)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.cacheFrom, s.cacheTo, s.cached = from, to, append([]l2.Event(nil), events...)
	s.mu.Unlock()
	return events, nil
}

// readPositions reads the balances a block is owed outright.
func (s *AnchorSource) readPositions(ctx context.Context, required []string, height uint64) ([]StakePosition, error) {
	if len(required) == 0 {
		return nil, nil
	}
	ordered := append([]string(nil), required...)
	sort.Strings(ordered)
	read, err := s.positionsAt(ctx, ordered, height)
	if err != nil {
		return nil, err
	}
	positions := make([]StakePosition, 0, len(ordered))
	for _, position := range read {
		positions = append(positions, StakePosition{
			Account: position.Account, Staked: position.Staked.String(), Units: position.Units,
			Available: position.Available, Reserved: position.Reserved, UnlockAt: position.UnlockAt,
			Frozen: position.Frozen,
		})
	}
	return positions, nil
}

// positionsAt reads several balances at one block, all at once, and keeps
// what it read. A balance at a settled block never changes, and a proposer
// checks its own anchor straight after building it, so the second reading
// would otherwise repeat every round trip of the first.
func (s *AnchorSource) positionsAt(ctx context.Context, accounts []string, height uint64) ([]l2.Position, error) {
	out := make([]l2.Position, len(accounts))
	failures := make([]error, len(accounts))
	var wait sync.WaitGroup
	for index, account := range accounts {
		key := fmt.Sprintf("%s@%d", strings.ToLower(account), height)
		s.mu.Lock()
		cached, hit := s.positions[key]
		s.mu.Unlock()
		if hit && height != 0 {
			out[index] = cached
			continue
		}
		wait.Add(1)
		go func(index int, account, key string) {
			defer wait.Done()
			position, err := s.reader.Position(ctx, account, height)
			if err != nil {
				failures[index] = fmt.Errorf("reading the stake of %s at asset-layer block %d: %w", account, height, err)
				return
			}
			out[index] = position
			if height == 0 {
				// "latest" moves; only a numbered block can be kept.
				return
			}
			s.mu.Lock()
			if s.positions == nil || len(s.positions) > 512 {
				s.positions = make(map[string]l2.Position)
			}
			s.positions[key] = position
			s.mu.Unlock()
		}(index, account, key)
	}
	wait.Wait()
	for _, err := range failures {
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Anchor builds the anchor this node would propose on top of a head.
func (s *AnchorSource) Anchor(ctx context.Context, head AnchorHead, required []string) (Anchor, error) {
	settled, err := s.confirmedHead(ctx)
	if err != nil {
		return Anchor{}, err
	}
	target := settled
	if target > head.Height+s.maxAdvance {
		target = head.Height + s.maxAdvance
	}
	if target <= head.Height {
		// Nothing new is settled. Standing still is an ordinary block: this
		// chain runs at its own pace and has nothing to add about the other.
		// A balance owed a reading is still read, because a seat may join
		// while the asset layer is quiet.
		positions, err := s.readPositions(ctx, required, head.Height)
		if err != nil {
			return Anchor{}, err
		}
		total, known, err := s.signingTotal(ctx, head.Height)
		if err != nil {
			return Anchor{}, fmt.Errorf("reading the staked total at asset-layer block %d: %w", head.Height, err)
		}
		providers, err := s.providerChanges(ctx, head, head.Height)
		if err != nil {
			return Anchor{}, err
		}
		return Anchor{Contract: head.Contract, Height: head.Height, Hash: head.Hash,
			StakeTotal: total, StakeTotalKnown: known, Positions: positions, Providers: providers}.Normalized(), nil
	}
	events, err := s.logs(ctx, head.Height+1, target)
	if err != nil {
		return Anchor{}, err
	}
	if len(events) > s.maxEvents {
		// Cut back to the block the limit falls in, keeping that whole block,
		// so the range stays exhaustive over what it claims to cover.
		boundary := events[s.maxEvents-1].BlockNumber
		if boundary > head.Height {
			target = boundary
			trimmed := events[:0:0]
			for _, event := range events {
				if event.BlockNumber <= target {
					trimmed = append(trimmed, event)
				}
			}
			events = trimmed
		}
	}
	hash, err := s.blockHash(ctx, target)
	if err != nil {
		return Anchor{}, err
	}
	positions, err := s.readPositions(ctx, required, target)
	if err != nil {
		return Anchor{}, err
	}
	total, known, err := s.signingTotal(ctx, target)
	if err != nil {
		return Anchor{}, fmt.Errorf("reading the staked total at asset-layer block %d: %w", target, err)
	}
	providers, err := s.providerChanges(ctx, head, target)
	if err != nil {
		return Anchor{}, err
	}
	return Anchor{Contract: head.Contract, Height: target, Hash: hash,
		StakeTotal: total, StakeTotalKnown: known, Events: events, Positions: positions, Providers: providers}.Normalized(), nil
}

// providerChanges reads what changed in the provider registry since the head
// last read it, as of a block; nil if nothing did or the market is not open.
func (s *AnchorSource) providerChanges(ctx context.Context, head AnchorHead, height uint64) (*ProviderChanges, error) {
	if head.ProviderRegistry == "" {
		return nil, nil
	}
	key := fmt.Sprintf("%d@%d", head.ProviderChanges, height)
	s.mu.Lock()
	kept, hit := s.changes[key]
	s.mu.Unlock()
	if hit {
		return kept, nil
	}
	upTo, records, err := s.reader.ProviderChanges(ctx, head.ProviderRegistry, head.ProviderChanges, maxProviderChanges, height)
	if err != nil {
		return nil, fmt.Errorf("reading the provider registry at asset-layer block %d: %w", height, err)
	}
	var changes *ProviderChanges
	if upTo > head.ProviderChanges {
		changes = &ProviderChanges{UpTo: upTo, Providers: records}
	}
	s.mu.Lock()
	if s.changes == nil || len(s.changes) >= keptReadings {
		s.changes = make(map[string]*ProviderChanges)
	}
	s.changes[key] = changes
	s.mu.Unlock()
	return changes, nil
}

// checkProviders confirms an anchor's provider changes against this node's own
// reading. They have to match outright: a proposer that left a departure out
// would keep work going to a provider that has gone.
func (s *AnchorSource) checkProviders(ctx context.Context, head AnchorHead, anchor Anchor) error {
	mine, err := s.providerChanges(ctx, head, anchor.Height)
	if err != nil {
		return err
	}
	theirs, err := canonicaljson.Marshal(anchor.Providers)
	if err != nil {
		return err
	}
	ours, err := canonicaljson.Marshal(mine)
	if err != nil {
		return err
	}
	if string(theirs) != string(ours) {
		return fmt.Errorf("anchor's provider changes at asset-layer block %d are not the ones this node reads", anchor.Height)
	}
	return nil
}

// CheckAnchor confirms someone else's anchor against this node's own reading.
//
// This is the join between the two chains. A seat calls it before prevoting,
// so an asset-layer fact becomes state only once two thirds of the voting
// power has independently seen the same thing. A node that cannot reach its
// own endpoint fails here and prevotes nil: it declines to vouch for what it
// has not checked, rather than taking the proposer's word.
func (s *AnchorSource) CheckAnchor(head AnchorHead, required []string, anchor Anchor) error {
	return s.checkAnchor(head, required, anchor, false)
}

// CheckCommittedAnchor is CheckAnchor for a block a quorum has committed: an
// anchor that says it does not know the staked total is let stand. See
// CommittedAnchorChecker.
func (s *AnchorSource) CheckCommittedAnchor(head AnchorHead, required []string, anchor Anchor) error {
	return s.checkAnchor(head, required, anchor, true)
}

func (s *AnchorSource) checkAnchor(head AnchorHead, required []string, anchor Anchor, committed bool) error {
	if err := anchor.Validate(head); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if err := s.checkPositions(ctx, required, anchor); err != nil {
		return err
	}
	if !committed || anchor.StakeTotalKnown {
		if err := s.checkStakeTotal(ctx, anchor); err != nil {
			return err
		}
	}
	if err := s.checkProviders(ctx, head, anchor); err != nil {
		return err
	}
	if anchor.Height == head.Height {
		// Validate has established that a standing-still anchor names the
		// same block and carries no events, and the readings above have been
		// confirmed. There is nothing else to check.
		return nil
	}
	settled, err := s.confirmedHead(ctx)
	if err != nil {
		return fmt.Errorf("reading this node's own asset-layer head: %w", err)
	}
	if anchor.Height > settled {
		// A proposer may legitimately be behind this node. It may not be ahead
		// of what this node has confirmed.
		return fmt.Errorf("anchor reaches asset-layer block %d, past the %d this node has confirmed",
			anchor.Height, settled)
	}
	hash, err := s.blockHash(ctx, anchor.Height)
	if err != nil {
		return fmt.Errorf("reading asset-layer block %d: %w", anchor.Height, err)
	}
	if hash != anchor.Hash {
		return fmt.Errorf("asset-layer block %d is %s here, not %s: the proposer is on another fork",
			anchor.Height, hash, anchor.Hash)
	}
	observed, err := s.logs(ctx, head.Height+1, anchor.Height)
	if err != nil {
		return fmt.Errorf("reading asset-layer logs %d-%d: %w", head.Height+1, anchor.Height, err)
	}
	proposed, err := canonicaljson.Marshal(anchor.Normalized().Events)
	if err != nil {
		return err
	}
	// An anchor with no events marshals its empty list the same way whether it
	// was nil or empty, so a proposer cannot differ from a verifier on that.
	if len(observed) == 0 {
		observed = nil
	}
	mine, err := canonicaljson.Marshal(observed)
	if err != nil {
		return err
	}
	if string(proposed) != string(mine) {
		return fmt.Errorf("anchor lists %d events over asset-layer blocks %d-%d and this node reads %d",
			len(anchor.Events), head.Height+1, anchor.Height, len(observed))
	}
	return nil
}

// checkPositions confirms each direct reading against this node's own endpoint.
//
// A proposer may read fewer balances than are owed — it might be behind, or
// its endpoint might have failed on one — but every figure it does state has
// to match what this node reads at the same block.
func (s *AnchorSource) checkPositions(ctx context.Context, required []string, anchor Anchor) error {
	if len(anchor.Positions) == 0 {
		return nil
	}
	owed := make(map[string]struct{}, len(required))
	for _, address := range required {
		owed[address] = struct{}{}
	}
	accounts := make([]string, 0, len(anchor.Positions))
	for _, position := range anchor.Positions {
		if _, ok := owed[position.Account]; !ok {
			return fmt.Errorf("anchor reads %s, which this node does not consider owed a reading",
				position.Account)
		}
		accounts = append(accounts, position.Account)
	}
	read, err := s.positionsAt(ctx, accounts, anchor.Height)
	if err != nil {
		return fmt.Errorf("reading stake for myself: %w", err)
	}
	for index, position := range anchor.Positions {
		mine := read[index]
		if mine.Staked.String() != position.Staked || mine.Units != position.Units ||
			mine.Available != position.Available || mine.Reserved != position.Reserved ||
			mine.UnlockAt != position.UnlockAt || mine.Frozen != position.Frozen {
			return fmt.Errorf("anchor says %s holds %s wei and %d units at asset-layer block %d; this node reads %s and %d",
				position.Account, position.Staked, position.Units, anchor.Height,
				mine.Staked.String(), mine.Units)
		}
	}
	return nil
}

// checkStakeTotal confirms the staked total against this node's own endpoint.
//
// It is checked for every anchor, standing still or not, because it is the
// denominator the paying contract will divide by and a seat that has not seen
// it for itself has no business vouching for it.
func (s *AnchorSource) checkStakeTotal(ctx context.Context, anchor Anchor) error {
	total, known, err := s.signingTotal(ctx, anchor.Height)
	if err != nil {
		return fmt.Errorf("reading the staked total for myself at asset-layer block %d: %w", anchor.Height, err)
	}
	if known != anchor.StakeTotalKnown || total != anchor.StakeTotal {
		return fmt.Errorf("anchor says the contract holds %d units (known=%v) at asset-layer block %d; this node reads %d (known=%v)",
			anchor.StakeTotal, anchor.StakeTotalKnown, anchor.Height, total, known)
	}
	return nil
}

// keptReadings bounds the per-block readings an AnchorSource holds; past it
// they are dropped and read again, as positions are.
const keptReadings = 256

// signingTotal reads the staked total at a numbered block once.
func (s *AnchorSource) signingTotal(ctx context.Context, height uint64) (uint64, bool, error) {
	s.mu.Lock()
	kept, hit := s.totals[height]
	s.mu.Unlock()
	if hit && height != 0 {
		return kept.units, kept.known, nil
	}
	units, known, err := s.reader.SigningTotal(ctx, height)
	if err != nil || height == 0 {
		return units, known, err
	}
	s.mu.Lock()
	if s.totals == nil || len(s.totals) >= keptReadings {
		s.totals = make(map[uint64]stakeTotal)
	}
	s.totals[height] = stakeTotal{units: units, known: known}
	s.mu.Unlock()
	return units, known, nil
}

// blockHash reads a numbered block's hash once.
func (s *AnchorSource) blockHash(ctx context.Context, height uint64) (string, error) {
	s.mu.Lock()
	kept, hit := s.hashes[height]
	s.mu.Unlock()
	if hit && height != 0 {
		return kept, nil
	}
	hash, err := s.reader.BlockHash(ctx, height)
	if err != nil || height == 0 {
		return hash, err
	}
	s.mu.Lock()
	if s.hashes == nil || len(s.hashes) >= keptReadings {
		s.hashes = make(map[uint64]string)
	}
	s.hashes[height] = hash
	s.mu.Unlock()
	return hash, nil
}
