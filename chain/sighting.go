package chain

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/P-HOW/linkis/chain/l2"
	"github.com/P-HOW/linkis/internal/l1store"
)

// A client's stake, before the anchor reaches it.
//
// The anchor follows the asset layer from far enough behind that no fork will
// ever take back what it read, because voting power is computed from it. A
// client's daily allowance is not worth that wait: it stakes, and would then
// be told for twenty minutes that it has staked nothing. So the seats say what
// they see sooner. Each reads the asset layer a couple of blocks behind its
// head, and signs a sighting: this account held this many units as of this
// block, with this hash. When seats holding a quorum of the voting power have
// signed the very same sighting, the account may spend that allowance, until
// the anchor reaches the block and the settled record takes over.
//
// The votes are ordinary transactions, so the chain replays without asking the
// asset layer anything. What a sighting can do is bounded on every side:
//
//   - It counts only towards what a client may ask for and how its reviews
//     weigh. Voting power, bonds, cashouts and rewards never read it.
//   - It names a block hash, so votes from two sides of a fork never add up.
//   - It ends when the anchor passes its block. If a fork took the stake back,
//     what was lost is the allowance used in between.
//   - Only a rise is sighted. Stake is locked for days, so none that was seen
//     can leave before the anchor has read it.

const (
	// KindSightStake is a seat's statement of clients' newest stake.
	KindSightStake TxKind = "SIGHT_STAKE"

	sightingPrefix     = "sightings/"
	sightingVotePrefix = "votes/sightings/"

	// sightingDepth is how many asset-layer blocks must follow the one a
	// seat reports on.
	sightingDepth = 2
	// maxSightings bounds what one transaction may report.
	maxSightings = 32
	// maxSightingAhead bounds how far past the anchor a sighting may lie, so
	// that every vote is cleared away before long. The anchor trails the
	// asset layer's head by a hundred blocks or so.
	maxSightingAhead = 5_000
	// maxSightingsCleared bounds how many votes one block clears away.
	maxSightingsCleared = 256
	// sightingPoll is how often a seat looks for new stake.
	sightingPoll = 4 * time.Second
	// sightingAgainAfter is how long a vote may take to land before the seat
	// sends it again.
	sightingAgainAfter = 30 * time.Second
	// sightingMaxLag is how old the last block may be for a seat to report.
	sightingMaxLag = 3 * time.Minute
)

// StakeSighting is what an account held as of an asset-layer block.
type StakeSighting struct {
	Account   string `json:"account"`
	Block     uint64 `json:"block"`
	BlockHash string `json:"block_hash"`
	Units     uint64 `json:"units"`
}

// SightStake is one seat's report of what it sees.
type SightStake struct {
	Sightings []StakeSighting `json:"sightings"`
}

func (SightStake) Kind() TxKind  { return KindSightStake }
func (SightStake) Roles() []Role { return []Role{RoleCoordinator} }
func (s SightStake) Validate() error {
	if len(s.Sightings) == 0 || len(s.Sightings) > maxSightings {
		return fmt.Errorf("a report holds between 1 and %d sightings", maxSightings)
	}
	for index, sighting := range s.Sightings {
		address, err := normalizeEVMAddress(sighting.Account)
		if err != nil {
			return fmt.Errorf("sighting %d: %w", index, err)
		}
		if address != sighting.Account {
			return fmt.Errorf("sighting %d: %s is not in lower case", index, sighting.Account)
		}
		if _, err := ParseHash(sighting.BlockHash); err != nil || sighting.BlockHash != strings.ToLower(sighting.BlockHash) {
			return fmt.Errorf("sighting %d needs the hash of its asset-layer block", index)
		}
		if sighting.Block == 0 || sighting.Units == 0 {
			return fmt.Errorf("sighting %d needs a block and a stake", index)
		}
		if index > 0 && !s.Sightings[index-1].before(sighting) {
			return errors.New("sightings must be in order of block and account, each once")
		}
	}
	return nil
}

func (s StakeSighting) before(other StakeSighting) bool {
	if s.Block != other.Block {
		return s.Block < other.Block
	}
	return s.Account < other.Account
}

func sightingVotes(block uint64, account string) string {
	return fmt.Sprintf("%s%020d/%s/", sightingVotePrefix, block, account)
}

// sightStake counts a seat's report.
func (m *market) sightStake(from Signer, body SightStake) error {
	blocks := make([]uint64, len(body.Sightings))
	for index, sighting := range body.Sightings {
		blocks[index] = sighting.Block
	}
	voter, anchor, err := m.lookout(from, body.Kind(), m.schedule.SightingsFrom, blocks)
	if err != nil {
		return err
	}
	for _, sighting := range body.Sightings {
		if sighting.Block <= anchor {
			// The anchor has been there; there is nothing left to say.
			continue
		}
		agreed, err := m.countSighting(sightingVotes(sighting.Block, sighting.Account), voter, sighting)
		if err != nil {
			return err
		}
		if !agreed {
			continue
		}
		if err := m.creditSighting(sighting); err != nil {
			return err
		}
	}
	return nil
}

// lookout is the seat a report on asset-layer blocks comes from, and how far
// the anchor has got. The rule such reports follow starts at a block time.
func (m *market) lookout(from Signer, kind TxKind, since int64, blocks []uint64) (SeatID, uint64, error) {
	if m.now < since {
		return "", 0, fmt.Errorf("%s: seats do not report this yet", kind)
	}
	voter := seatOfSigner(from)
	if voter == "" || m.seats == nil || !m.seats.Has(voter) {
		return "", 0, fmt.Errorf("%s holds no seat, and only seats report what they see", from.Short())
	}
	head, err := m.state.Anchor()
	if err != nil {
		return "", 0, err
	}
	for _, block := range blocks {
		if block > head.Height+maxSightingAhead {
			return "", 0, fmt.Errorf("asset-layer block %d is too far past the anchor at %d", block, head.Height)
		}
	}
	return voter, head.Height, nil
}

// countSighting writes down what a seat has seen, among the votes on the same
// thing at the same block, and says whether a quorum has seen exactly that.
func (m *market) countSighting(prefix string, voter SeatID, sighting any) (bool, error) {
	if err := putRecord(m.state, prefix+string(voter), sighting); err != nil {
		return false, err
	}
	said, err := m.state.get(prefix + string(voter))
	if err != nil {
		return false, err
	}
	power := uint64(0)
	for _, entry := range m.state.store.WorkingEntries([]byte(prefix)) {
		if bytes.Equal(entry.Value, said) {
			power += m.seats.Power(SeatID(strings.TrimPrefix(string(entry.Key), prefix)))
		}
	}
	return m.seats.Reached(power), nil
}

// creditSighting has a client spend what a quorum of seats has sighted.
func (m *market) creditSighting(sighting StakeSighting) error {
	held, found, err := getRecord[StakeSighting](m.state, sightingPrefix+sighting.Account)
	if err != nil {
		return err
	}
	// A quorum on a newer block has the last word, whichever completes first.
	// On the same block it is the latest quorum: the seats have seen a fork.
	if found && held.Block > sighting.Block {
		return nil
	}
	return putRecord(m.state, sightingPrefix+sighting.Account, sighting)
}

// clearSightings removes what the anchor has caught up with. What the seats
// sighted of providers has been settled by then; only the votes are left.
func (m *market) clearSightings() error {
	head, err := m.state.Anchor()
	if err != nil {
		return err
	}
	if m.now >= m.schedule.ProviderSightingsFrom {
		end := []byte(fmt.Sprintf("%s%020d", providerSightingVotePrefix, head.Height+1))
		for _, entry := range m.state.store.WorkingRange([]byte(providerSightingVotePrefix), end, maxSightingsCleared) {
			if err := m.remove(string(entry.Key)); err != nil {
				return err
			}
		}
	}
	if m.now < m.schedule.SightingsFrom {
		return nil
	}
	end := []byte(fmt.Sprintf("%s%020d", sightingVotePrefix, head.Height+1))
	for _, entry := range m.state.store.WorkingRange([]byte(sightingVotePrefix), end, maxSightingsCleared) {
		if err := m.remove(string(entry.Key)); err != nil {
			return err
		}
		var vote StakeSighting
		if err := json.Unmarshal(entry.Value, &vote); err != nil {
			return fmt.Errorf("decoding %s: %w", entry.Key, err)
		}
		held, found, err := getRecord[StakeSighting](m.state, sightingPrefix+vote.Account)
		if err != nil {
			return err
		}
		if found && held.Block <= head.Height {
			if err := m.remove(sightingPrefix + vote.Account); err != nil {
				return err
			}
		}
	}
	return nil
}

// clientUnits is the bandwidth a client may spend: what a quorum of seats has
// sighted past the anchor, or else what the anchor has read. The caller says
// how to read a record, so that a block being applied and a question about
// committed state follow one rule.
func clientUnits(account StakeAccount, settled bool, sighting StakeSighting, sighted bool, anchor uint64) uint64 {
	if settled && account.Frozen {
		return 0
	}
	if sighted && sighting.Block > anchor {
		return sighting.Units
	}
	if !settled {
		return 0
	}
	return account.Units
}

// ---- What a seat does.

// place is a sighting without its figure. The figure follows from the rest:
// what an account held as of a block with a given hash never changes.
func (s StakeSighting) place() StakeSighting {
	s.Units = 0
	return s
}

// sightingWatch is what this seat has reported.
type sightingWatch struct {
	lookedAt time.Time
	// sent holds the place of each report of stake and when it was last sent;
	// providers the same for registrations.
	sent      map[StakeSighting]time.Time
	providers map[l2.ProviderPlace]time.Time
	// pledges is the last report of each token's journal; see pledge.go.
	pledges   map[string]pledgeWatch
	pledgesAt time.Time
}

// aheadOf is what a seat that looks past the anchor starts from.
type aheadOf struct {
	view   *l1store.CommittedView
	anchor AnchorHead
	now    time.Time
}

// lookAhead looks for clients' stake and providers' registrations the anchor
// has not reached and reports what this seat has not reported yet. It is
// called on the engine's thread and does its reading off it.
func (n *Node) lookAhead(now time.Time) {
	if !n.looksAhead() {
		return
	}
	schedule := n.config.Genesis.market()
	n.mu.Lock()
	if now.Sub(n.sightings.lookedAt) < sightingPoll {
		n.mu.Unlock()
		return
	}
	n.sightings.lookedAt = now
	n.mu.Unlock()
	if !n.sighting.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer n.sighting.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := n.reportAhead(ctx, *schedule); err != nil {
			n.log.Warn("looking past the anchor", "error", err.Error())
		}
	}()
}

// looksAhead says whether this node holds a seat on a chain with a market.
func (n *Node) looksAhead() bool {
	if n.config.Key == nil || n.anchors == nil || n.config.Genesis.market() == nil {
		return false
	}
	set := n.engine.SeatSet()
	return set != nil && set.Has(n.config.Seat)
}

// lookFrom reads where the chain has got to. A seat that is catching up, or
// whose chain has stood still, is not ready: its own nonce and the anchor are
// both out of date, and the next blocks mend it.
func (n *Node) lookFrom() (ahead aheadOf, clock marketClock, ready bool, err error) {
	view, err := n.store.ViewAt(0)
	if err != nil {
		return ahead, clock, false, err
	}
	clock, open, err := committedRecord[marketClock](view, marketClockKey)
	if err != nil || !open {
		return ahead, clock, false, err
	}
	ahead = aheadOf{view: view, now: time.Now()}
	if ahead.now.UnixMilli()-clock.BlockTime > sightingMaxLag.Milliseconds() {
		return ahead, clock, false, nil
	}
	ahead.anchor, _, err = committedRecord[AnchorHead](view, anchorKey)
	return ahead, clock, err == nil, err
}

func (n *Node) reportAhead(ctx context.Context, schedule MarketSchedule) error {
	ahead, clock, ready, err := n.lookFrom()
	if err != nil || !ready {
		return err
	}
	var stake, providers error
	if clock.BlockTime >= schedule.SightingsFrom {
		stake = n.reportFreshStake(ctx, ahead)
	}
	if clock.BlockTime >= schedule.ProviderSightingsFrom {
		providers = n.reportFreshProviders(ctx, ahead)
	}
	return errors.Join(stake, providers)
}

func (n *Node) reportFreshStake(ctx context.Context, ahead aheadOf) error {
	view, anchor, now := ahead.view, ahead.anchor, ahead.now
	risen, err := n.anchors.risenStake(ctx, anchor.Height)
	if err != nil {
		return err
	}
	due := make([]StakeSighting, 0, len(risen))
	n.mu.Lock()
	for place := range n.sightings.sent {
		if place.Block <= anchor.Height {
			delete(n.sightings.sent, place)
		}
	}
	for _, place := range risen {
		if at, sent := n.sightings.sent[place]; !sent || now.Sub(at) >= sightingAgainAfter {
			due = append(due, place)
		}
	}
	n.mu.Unlock()
	unsaid := due[:0]
	for _, place := range due {
		vote, found, err := committedRecord[StakeSighting](view, sightingVotes(place.Block, place.Account)+string(n.config.Seat))
		if err != nil {
			return err
		}
		if found && vote.place() == place {
			continue
		}
		if unsaid = append(unsaid, place); len(unsaid) == maxSightings {
			break
		}
	}
	if len(unsaid) == 0 {
		return nil
	}
	report, err := n.anchors.sight(ctx, unsaid)
	if err != nil {
		return err
	}
	if len(report) == 0 {
		return nil
	}
	digest, err := n.sendOwn(&SightStake{Sightings: report})
	if err != nil {
		return fmt.Errorf("reporting %d accounts: %w", len(report), err)
	}
	n.mu.Lock()
	if n.sightings.sent == nil {
		n.sightings.sent = map[StakeSighting]time.Time{}
	}
	for _, sighting := range report {
		n.sightings.sent[sighting.place()] = now
	}
	n.mu.Unlock()
	n.log.Info("reported clients' fresh stake", "accounts", len(report), "first", report[0].Account,
		"block", report[0].Block, "anchor", anchor.Height, "tx", digest.Short())
	return nil
}

// risenStake lists the accounts whose stake rose past the anchor, each at the
// last block it rose in, no nearer the asset layer's head than sightingDepth.
func (s *AnchorSource) risenStake(ctx context.Context, anchor uint64) ([]StakeSighting, error) {
	head, err := s.reader.Head(ctx)
	if err != nil {
		return nil, err
	}
	if head <= anchor+sightingDepth {
		return nil, nil
	}
	to := min(head-sightingDepth, anchor+maxSightingAhead)
	s.mu.Lock()
	events, kept := s.risen, s.risenTo == to && s.risenFrom <= anchor+1
	s.mu.Unlock()
	if !kept {
		// The whole range is read again for every new head, so a fork shows
		// up as another hash rather than being remembered.
		if events, err = s.reader.Logs(ctx, anchor+1, to); err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.risen, s.risenFrom, s.risenTo = events, anchor+1, to
		s.mu.Unlock()
	}
	latest := map[string]StakeSighting{}
	for _, event := range events {
		if event.BlockNumber > anchor && (event.Kind == l2.Staked || event.Kind == l2.StakeIncreased) {
			latest[event.Account] = StakeSighting{Account: event.Account, Block: event.BlockNumber, BlockHash: event.BlockHash}
		}
	}
	places := make([]StakeSighting, 0, len(latest))
	for _, place := range latest {
		places = append(places, place)
	}
	sort.Slice(places, func(i, j int) bool { return places[i].before(places[j]) })
	return places, nil
}

// sight fills in what each account held at its place, leaving out any that
// hold nothing.
func (s *AnchorSource) sight(ctx context.Context, places []StakeSighting) ([]StakeSighting, error) {
	units := make([]uint64, len(places))
	failures := make([]error, len(places))
	var wait sync.WaitGroup
	turns := make(chan struct{}, 4)
	for index, place := range places {
		wait.Add(1)
		go func(index int, place StakeSighting) {
			defer wait.Done()
			turns <- struct{}{}
			defer func() { <-turns }()
			units[index], failures[index] = s.unitsAt(ctx, place)
		}(index, place)
	}
	wait.Wait()
	sighted := make([]StakeSighting, 0, len(places))
	var failure error
	for index, place := range places {
		if failures[index] != nil {
			failure = failures[index]
			continue
		}
		if place.Units = units[index]; place.Units > 0 {
			sighted = append(sighted, place)
		}
	}
	if len(sighted) == 0 {
		return nil, failure
	}
	// One account that could not be read does not hold up the rest; it is
	// asked about again on the next look.
	return sighted, nil
}

func (s *AnchorSource) unitsAt(ctx context.Context, place StakeSighting) (uint64, error) {
	position, err := s.reader.Position(ctx, place.Account, place.Block)
	if err != nil {
		return 0, fmt.Errorf("reading the stake of %s at asset-layer block %d: %w", place.Account, place.Block, err)
	}
	if err := s.stillAt(ctx, place.Block, place.BlockHash); err != nil {
		return 0, err
	}
	if position.Frozen {
		return 0, nil
	}
	return position.Units, nil
}

// stillAt confirms which block something was read at. The endpoint answers by
// number: if a fork replaced the block since its event was read, what it said
// belongs to another hash.
func (s *AnchorSource) stillAt(ctx context.Context, block uint64, expected string) error {
	hash, err := s.reader.BlockHash(ctx, block)
	if err != nil {
		return err
	}
	if hash != expected {
		return fmt.Errorf("asset-layer block %d changed while it was read", block)
	}
	return nil
}
