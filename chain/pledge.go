package chain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/P-HOW/linkis/chain/journal"
	"github.com/P-HOW/linkis/chain/stellar"
	"github.com/P-HOW/linkis/internal/l1store"
)

// Pledges: other tokens a client stakes for more bandwidth.
//
// Each token has a contract of its own, on Stellar or on the asset layer, that
// keeps a journal: entry by entry, what stood behind which account after each
// change. The seats go through every journal in order. Each reads the next
// entries for itself and signs what they say; once seats holding a quorum of
// the voting power have signed the same for the next one, the chain has read
// it and goes on to the one after. So the chain replays without asking another
// network anything, misses nothing while seats are away, and never needs to
// know how that network decides.
//
// What a pledge can do is little, on purpose. These tokens cost nothing where
// they come from, and this chain can neither freeze nor take them:
//
//   - It moves a client forward in line and widens its day. Voting power,
//     bonds, reviews, challenges, models that need a stake and what providers
//     earn are decided by LINKIS alone.
//   - It counts only next to a stake in LINKIS, up to PerUnit times that.

const (
	// KindSightPledges is a seat's statement of the next entries of a journal.
	KindSightPledges TxKind = "SIGHT_PLEDGES"

	pledgePrefix        = "pledges/"
	pledgeJournalPrefix = "pledge-journals/"
	pledgeVotePrefix    = "votes/pledges/"

	// maxPledgeEntries bounds what one transaction may report.
	maxPledgeEntries = 32
	maxPledgeAssets  = 16
	// maxPledgesCleared bounds how many records of a journal that is no
	// longer followed one block removes.
	maxPledgesCleared = 256
	// maxPledgedUnits is as many units as there may be; see turnScale.
	maxPledgedUnits = uint64(100_000_000)

	// The networks a journal may be on.
	pledgeOnStellar    = "stellar"
	pledgeOnAssetLayer = "evm"

	// pledgeDepth is how many asset-layer blocks must follow the one a journal
	// is read at: a minute's worth. Should a fork go deeper, an account it moved
	// counts wrong until its next change, and only for bandwidth. Stellar has no
	// forks.
	pledgeDepth = 5
	// pledgePoll is how often a seat looks for the next entry.
	pledgePoll = 5 * time.Second
)

// PledgeTerms say which tokens count and for how much.
type PledgeTerms struct {
	// PerUnit is how many units of bandwidth pledges may add for each one a
	// client has staked LINKIS for.
	PerUnit uint64        `json:"per_unit"`
	Assets  []PledgeAsset `json:"assets"`
}

// PledgeAsset is one token.
type PledgeAsset struct {
	ID string `json:"id"`
	// Network is where Contract is: "stellar" or "evm", the asset layer.
	Network  string `json:"network"`
	Contract string `json:"contract"`
	// Unit is how much of the token makes one unit of bandwidth, in its
	// smallest parts.
	Unit string `json:"unit"`
}

func (p PledgeTerms) validate() error {
	if p.PerUnit == 0 || p.PerUnit > 1000 {
		return errors.New("pledges must add between 1 and 1000 units for each one staked")
	}
	if len(p.Assets) == 0 || len(p.Assets) > maxPledgeAssets {
		return fmt.Errorf("between 1 and %d tokens can be pledged", maxPledgeAssets)
	}
	for index, asset := range p.Assets {
		if err := identifier("token", asset.ID); err != nil {
			return err
		}
		if index > 0 && p.Assets[index-1].ID >= asset.ID {
			return errors.New("tokens must be listed once each, in order of their ids")
		}
		if err := asset.locate(); err != nil {
			return fmt.Errorf("token %s: %w", asset.ID, err)
		}
		if unit, ok := amountOf(asset.Unit); !ok || unit.Sign() == 0 {
			return fmt.Errorf("token %s needs an amount that makes one unit", asset.ID)
		}
	}
	return nil
}

func (a PledgeAsset) locate() error {
	switch a.Network {
	case pledgeOnStellar:
		_, err := stellar.ParseContract(a.Contract)
		return err
	case pledgeOnAssetLayer:
		address, err := normalizeEVMAddress(a.Contract)
		if err == nil && address != a.Contract {
			err = fmt.Errorf("%s is not in lower case", a.Contract)
		}
		return err
	}
	return fmt.Errorf("%q is not a network this chain reads", a.Network)
}

func (p *PledgeTerms) asset(id string) (PledgeAsset, bool) {
	if p != nil {
		for _, asset := range p.Assets {
			if asset.ID == id {
				return asset, true
			}
		}
	}
	return PledgeAsset{}, false
}

// amountOf reads an amount of at most 256 bits, written the one way there is.
func amountOf(text string) (*big.Int, bool) {
	amount, ok := new(big.Int).SetString(text, 10)
	return amount, ok && amount.Sign() >= 0 && amount.BitLen() <= 256 && amount.String() == text
}

// SightPledges is one seat's report of consecutive entries of a journal.
type SightPledges struct {
	Asset    string `json:"asset"`
	Contract string `json:"contract"`
	// First is the number of the first entry reported.
	First   uint64          `json:"first"`
	Entries []journal.Entry `json:"entries"`
}

func (SightPledges) Kind() TxKind  { return KindSightPledges }
func (SightPledges) Roles() []Role { return []Role{RoleCoordinator} }
func (s SightPledges) Validate() error {
	if err := identifier("token", s.Asset); err != nil {
		return err
	}
	if s.Contract == "" || len(s.Contract) > 64 {
		return errors.New("a report names the contract it read")
	}
	if s.First == 0 || s.First > 1<<62 {
		return errors.New("journals are numbered from 1")
	}
	if len(s.Entries) == 0 || len(s.Entries) > maxPledgeEntries {
		return fmt.Errorf("a report holds between 1 and %d entries", maxPledgeEntries)
	}
	for index, entry := range s.Entries {
		if address, err := normalizeEVMAddress(entry.Account); err != nil || address != entry.Account {
			return fmt.Errorf("entry %d: %q is not an address in lower case", index, entry.Account)
		}
		if _, ok := amountOf(entry.Total); !ok {
			return fmt.Errorf("entry %d: %q is not an amount", index, entry.Total)
		}
	}
	return nil
}

// PledgeJournal is how far this chain has read a token's journal, and what it
// found there.
type PledgeJournal struct {
	Contract string `json:"contract"`
	Read     uint64 `json:"read"`
	// Accounts is how many accounts have some of the token staked for them, and
	// Total how much all of it is.
	Accounts uint64 `json:"accounts"`
	Total    string `json:"total"`
}

func pledgeKey(asset, account string) string { return pledgePrefix + asset + "/" + account }

func pledgeVotes(asset string, number uint64) string {
	return fmt.Sprintf("%s%s/%020d/", pledgeVotePrefix, asset, number)
}

// sightPledges counts a seat's report.
func (m *market) sightPledges(from Signer, body SightPledges) error {
	voter := seatOfSigner(from)
	if voter == "" || m.seats == nil || !m.seats.Has(voter) {
		return fmt.Errorf("%s holds no seat, and only seats report what they see", from.Short())
	}
	asset, known := m.rules.Pledges.asset(body.Asset)
	if !known || asset.Contract != body.Contract {
		return fmt.Errorf("%s in %s is not a token this chain counts", body.Asset, body.Contract)
	}
	read, found, err := getRecord[PledgeJournal](m.state, pledgeJournalPrefix+asset.ID)
	if err != nil {
		return err
	}
	if !found {
		read = PledgeJournal{Contract: asset.Contract, Total: "0"}
	}
	if read.Contract != asset.Contract {
		return fmt.Errorf("what %s held in %s is still being cleared away", asset.ID, read.Contract)
	}
	if body.First > read.Read+1 {
		return fmt.Errorf("the next entry of %s is %d, not %d", asset.ID, read.Read+1, body.First)
	}
	for index, entry := range body.Entries {
		if number := body.First + uint64(index); number > read.Read {
			if err := putRecord(m.state, pledgeVotes(asset.ID, number)+string(voter), entry); err != nil {
				return err
			}
		}
	}
	before := read.Read
	for {
		votes := pledgeVotes(asset.ID, read.Read+1)
		entry, agreed, err := m.agreed(votes)
		if err != nil {
			return err
		}
		if !agreed {
			break
		}
		if err := m.takePledge(asset.ID, &read, entry); err != nil {
			return err
		}
		for _, vote := range m.state.store.WorkingEntries([]byte(votes)) {
			if err := m.remove(string(vote.Key)); err != nil {
				return err
			}
		}
		read.Read++
	}
	if found && read.Read == before {
		return nil
	}
	return putRecord(m.state, pledgeJournalPrefix+asset.ID, read)
}

// agreed is what a quorum of seats says an entry is, if they do.
func (m *market) agreed(votes string) (journal.Entry, bool, error) {
	power := map[journal.Entry]uint64{}
	for _, vote := range m.state.store.WorkingEntries([]byte(votes)) {
		var entry journal.Entry
		if err := json.Unmarshal(vote.Value, &entry); err != nil {
			return entry, false, fmt.Errorf("decoding %s: %w", vote.Key, err)
		}
		// No two entries can both have a quorum, so the order does not matter.
		if power[entry] += m.seats.Power(SeatID(strings.TrimPrefix(string(vote.Key), votes))); m.seats.Reached(power[entry]) {
			return entry, true, nil
		}
	}
	return journal.Entry{}, false, nil
}

// takePledge enters what is now staked for an account.
func (m *market) takePledge(asset string, read *PledgeJournal, entry journal.Entry) error {
	key := pledgeKey(asset, entry.Account)
	was, held, err := getRecord[string](m.state, key)
	if err != nil {
		return err
	}
	sum, _ := new(big.Int).SetString(read.Total, 10)
	now, _ := new(big.Int).SetString(entry.Total, 10)
	if held {
		old, _ := new(big.Int).SetString(was, 10)
		sum.Sub(sum, old)
		read.Accounts--
	}
	read.Total = sum.Add(sum, now).String()
	if now.Sign() == 0 {
		if held {
			return m.remove(key)
		}
		return nil
	}
	read.Accounts++
	return putRecord(m.state, key, entry.Total)
}

// clearPledges removes, bit by bit, what was read from a contract the rules no
// longer name. Until that is done nothing is read from the one in its place.
func (m *market) clearPledges() error {
	for _, entry := range m.state.store.WorkingEntries([]byte(pledgeJournalPrefix)) {
		var read PledgeJournal
		if err := json.Unmarshal(entry.Value, &read); err != nil {
			return fmt.Errorf("decoding %s: %w", entry.Key, err)
		}
		id := strings.TrimPrefix(string(entry.Key), pledgeJournalPrefix)
		if asset, known := m.rules.Pledges.asset(id); known && asset.Contract == read.Contract {
			continue
		}
		left := maxPledgesCleared
		for _, prefix := range []string{pledgePrefix + id + "/", pledgeVotePrefix + id + "/"} {
			if left == 0 {
				break
			}
			// '0' is the character after '/'.
			end := []byte(prefix[:len(prefix)-1] + "0")
			for _, old := range m.state.store.WorkingRange([]byte(prefix), end, left) {
				if err := m.remove(string(old.Key)); err != nil {
					return err
				}
				left--
			}
		}
		if left > 0 {
			if err := m.remove(string(entry.Key)); err != nil {
				return err
			}
		}
	}
	return nil
}

// Pledged is what a client has staked of one token.
type Pledged struct {
	Asset string `json:"asset"`
	Total string `json:"total"`
	Units uint64 `json:"units"`
}

// pledgedBy lists what a client has staked of other tokens, and says how many
// units of that count beside its own. The caller says how to read a record; see
// clientUnits.
func (p *PledgeTerms) pledgedBy(client string, own uint64, read func(key string) (string, bool, error)) ([]Pledged, uint64, error) {
	if p == nil {
		return nil, 0, nil
	}
	var out []Pledged
	units := uint64(0)
	for _, asset := range p.Assets {
		held, found, err := read(pledgeKey(asset.ID, client))
		if err != nil {
			return nil, 0, err
		}
		if !found {
			continue
		}
		total, _ := new(big.Int).SetString(held, 10)
		unit, _ := new(big.Int).SetString(asset.Unit, 10)
		one := Pledged{Asset: asset.ID, Total: held, Units: maxPledgedUnits}
		if whole := total.Quo(total, unit); whole.Cmp(new(big.Int).SetUint64(maxPledgedUnits)) < 0 {
			one.Units = whole.Uint64()
		}
		out = append(out, one)
		units += one.Units
	}
	own = min(own, maxPledgedUnits)
	return out, min(units, own*p.PerUnit, maxPledgedUnits-own), nil
}

// pledged is how many units a client's pledges add to its own.
func (m *market) pledged(client string, own uint64) (uint64, error) {
	_, units, err := m.rules.Pledges.pledgedBy(client, own, func(key string) (string, bool, error) {
		return getRecord[string](m.state, key)
	})
	return units, err
}

func committedPledges(view *l1store.CommittedView, rules ServiceRules, client string, own uint64) ([]Pledged, uint64, error) {
	return rules.Pledges.pledgedBy(client, own, func(key string) (string, bool, error) {
		return committedRecord[string](view, key)
	})
}

// ---- What a seat does.

// pledgeWatch is what this seat has reported of a journal.
type pledgeWatch struct {
	contract string
	last     uint64
	at       time.Time
}

// stellarEndpoints are the public endpoints in an order of this seat's own, so
// that what the seats agree on is not what one of them told all.
func stellarEndpoints(seat SeatID) string {
	all := strings.Split(stellar.DefaultEndpoints, ",")
	digest := HashBytes([]byte(seat))
	first := int(digest[0]) % len(all)
	return strings.Join(append(all[first:len(all):len(all)], all[:first]...), ",")
}

// journalEntries reads a token's journal from wherever it is.
func (n *Node) journalEntries(ctx context.Context, asset PledgeAsset, first uint64) ([]journal.Entry, error) {
	if asset.Network == pledgeOnStellar {
		return n.stellar.Entries(ctx, asset.Contract, first, maxPledgeEntries)
	}
	return n.anchors.journal(ctx, asset.Contract, first)
}

// journal reads one on the asset layer, pledgeDepth blocks behind its head.
func (s *AnchorSource) journal(ctx context.Context, contract string, first uint64) ([]journal.Entry, error) {
	settled, err := s.confirmedHead(ctx)
	if err != nil {
		return nil, err
	}
	head := settled + s.confirmations
	if settled == 0 || head <= pledgeDepth {
		return nil, nil
	}
	return s.reader.Journal(ctx, contract, first, maxPledgeEntries, head-pledgeDepth)
}

// lookAtPledges reads on in the journals of other tokens. Like lookAhead it is
// called on the engine's thread and reads off it. It is kept apart from that
// because it waits for other networks, and LINKIS must not wait for them.
func (n *Node) lookAtPledges(now time.Time) {
	if !n.looksAhead() {
		return
	}
	n.mu.Lock()
	due := now.Sub(n.sightings.pledgesAt) >= pledgePoll
	if due {
		n.sightings.pledgesAt = now
	}
	n.mu.Unlock()
	if !due || !n.pledging.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer n.pledging.Store(false)
		if err := n.reportPledges(context.Background()); err != nil {
			n.log.Warn("reading what clients pledged", "error", err.Error())
		}
	}()
}

// reportPledges reports the next entries of each journal, if this seat has not.
func (n *Node) reportPledges(ctx context.Context) error {
	ahead, _, ready, err := n.lookFrom()
	if err != nil || !ready {
		return err
	}
	rules, _, err := committedRecord[ServiceRules](ahead.view, marketRulesKey)
	if err != nil || rules.Pledges == nil {
		return err
	}
	var failures []error
	for _, asset := range rules.Pledges.Assets {
		// One network that does not answer does not hold up the others.
		if err := n.reportJournal(ctx, ahead, asset); err != nil {
			failures = append(failures, fmt.Errorf("the journal of %s: %w", asset.ID, err))
		}
	}
	return errors.Join(failures...)
}

func (n *Node) reportJournal(ctx context.Context, ahead aheadOf, asset PledgeAsset) error {
	read, found, err := committedRecord[PledgeJournal](ahead.view, pledgeJournalPrefix+asset.ID)
	if err != nil || (found && read.Contract != asset.Contract) {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	entries, err := n.journalEntries(ctx, asset, read.Read+1)
	if err != nil || len(entries) == 0 {
		return err
	}
	last := read.Read + uint64(len(entries))
	// Whoever has voted on an entry has voted on those before it.
	vote, voted, err := committedRecord[journal.Entry](ahead.view, pledgeVotes(asset.ID, last)+string(n.config.Seat))
	if err != nil || (voted && vote == entries[len(entries)-1]) {
		return err
	}
	n.mu.Lock()
	sent := n.sightings.pledges[asset.ID]
	n.mu.Unlock()
	if sent.contract == asset.Contract && sent.last >= last && ahead.now.Sub(sent.at) < sightingAgainAfter {
		return nil
	}
	digest, err := n.sendOwn(&SightPledges{Asset: asset.ID, Contract: asset.Contract, First: read.Read + 1, Entries: entries})
	if err != nil {
		return err
	}
	n.mu.Lock()
	if n.sightings.pledges == nil {
		n.sightings.pledges = map[string]pledgeWatch{}
	}
	n.sightings.pledges[asset.ID] = pledgeWatch{contract: asset.Contract, last: last, at: ahead.now}
	n.mu.Unlock()
	n.log.Info("reported pledges", "token", asset.ID, "first", read.Read+1, "last", last, "tx", digest.Short())
	return nil
}
