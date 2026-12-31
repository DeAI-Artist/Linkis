package chain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"time"

	"github.com/P-HOW/linkis/chain/l2"
)

// A provider's registration, before the anchor reaches it.
//
// A provider that has locked its bond used to wait twenty minutes for the
// anchor before the chain would know it. As with a client's stake (see
// sighting.go) the seats now say sooner what they see: each reads the registry
// twelve blocks behind the asset layer's head and signs what it holds of every
// provider that changed. When seats holding a quorum of the voting power have
// signed the very same thing, the provider is taken on.
//
// The anchor still has the last word. What it had said of the provider is kept
// next to the sighting, and brought up to date as the anchor moves. When it
// passes the block that was sighted, its account replaces the seats'. On a
// chain without a deep fork the two are the same and nobody notices; after one
// the provider is put back to what the settled chain says, or put out.
//
// Only a registration, a new profile and an added bond are sighted. A provider
// that leaves signs off first, so nothing is waiting for its departure.

const (
	// KindSightProviders is a seat's statement of the newest registrations.
	KindSightProviders TxKind = "SIGHT_PROVIDERS"

	providerSightingPrefix     = "sighted-providers/"
	providerSightingVotePrefix = "votes/providers/"

	// providerSightingDepth is how many asset-layer blocks must follow the one
	// a registration changed in: about two and a half minutes.
	providerSightingDepth = 12
	// maxProviderSightings bounds what one transaction may report, and
	// maxProviderServices what one provider may be said to offer.
	maxProviderSightings = 16
	maxProviderServices  = 64
)

// ProviderSighting is what the registry held of a provider as of the
// asset-layer block it last changed in.
type ProviderSighting struct {
	Block     uint64            `json:"block"`
	BlockHash string            `json:"block_hash"`
	Provider  l2.ProviderRecord `json:"provider"`
}

// SightProviders is one seat's report of what it sees.
type SightProviders struct {
	Sightings []ProviderSighting `json:"sightings"`
}

// sightedProvider is a provider taken on ahead of the anchor. Settled is what
// the anchor has read of it so far, nil if nothing.
type sightedProvider struct {
	Seen    ProviderSighting   `json:"seen"`
	Settled *l2.ProviderRecord `json:"settled"`
}

func (SightProviders) Kind() TxKind  { return KindSightProviders }
func (SightProviders) Roles() []Role { return []Role{RoleCoordinator} }
func (s SightProviders) Validate() error {
	if len(s.Sightings) == 0 || len(s.Sightings) > maxProviderSightings {
		return fmt.Errorf("a report holds between 1 and %d providers", maxProviderSightings)
	}
	for index, sighting := range s.Sightings {
		if err := sighting.validate(); err != nil {
			return fmt.Errorf("sighting %d: %w", index, err)
		}
		if index > 0 && s.Sightings[index-1].Provider.ID >= sighting.Provider.ID {
			return errors.New("sightings must be in order of provider, each once")
		}
	}
	return nil
}

func (s ProviderSighting) validate() error {
	provider := s.Provider
	if s.Block == 0 {
		return errors.New("it names no asset-layer block")
	}
	for _, hash := range []string{s.BlockHash, provider.ServiceKey, provider.MetadataHash} {
		if _, err := ParseHash(hash); err != nil || hash != strings.ToLower(hash) {
			return fmt.Errorf("%q is not a 32-byte hash in lower case", hash)
		}
	}
	for _, account := range []string{provider.Operator, provider.RewardAddress} {
		if address, err := normalizeEVMAddress(account); err != nil || address != account {
			return fmt.Errorf("%q is not an address in lower case", account)
		}
	}
	if len(provider.Services) > maxProviderServices {
		return fmt.Errorf("provider offers %d services", len(provider.Services))
	}
	for _, name := range append([]string{provider.ID}, provider.Services...) {
		if err := registryName(name); err != nil {
			return err
		}
	}
	if bond, ok := new(big.Int).SetString(provider.Bond, 10); !ok || bond.Sign() < 0 || bond.String() != provider.Bond {
		return fmt.Errorf("%q is not a bond", provider.Bond)
	}
	if provider.Registration == 0 || provider.Leaving {
		return fmt.Errorf("provider %s is not registered, and only the anchor reports a departure", provider.ID)
	}
	return nil
}

// registryName accepts the names l2 reads out of the registry.
func registryName(name string) error {
	if name == "" || len(name) > 66 {
		return fmt.Errorf("%q is not a name the registry takes", name)
	}
	for _, c := range name {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
			return fmt.Errorf("%q is not a name the registry takes", name)
		}
	}
	return nil
}

// sightProviders counts a seat's report.
func (m *market) sightProviders(from Signer, body SightProviders) error {
	blocks := make([]uint64, len(body.Sightings))
	for index, sighting := range body.Sightings {
		blocks[index] = sighting.Block
	}
	voter, anchor, err := m.lookout(from, body.Kind(), m.schedule.ProviderSightingsFrom, blocks)
	if err != nil {
		return err
	}
	for _, sighting := range body.Sightings {
		if sighting.Block <= anchor {
			// The anchor has been there; there is nothing left to say.
			continue
		}
		prefix := fmt.Sprintf("%s%020d/%s/", providerSightingVotePrefix, sighting.Block, sighting.Provider.ID)
		agreed, err := m.countSighting(prefix, voter, sighting)
		if err != nil {
			return err
		}
		if !agreed {
			continue
		}
		if err := m.takeOn(sighting); err != nil {
			return err
		}
	}
	return nil
}

// takeOn follows what a quorum of seats has sighted.
func (m *market) takeOn(sighting ProviderSighting) error {
	id := sighting.Provider.ID
	held, standing, err := getRecord[sightedProvider](m.state, providerSightingPrefix+id)
	if err != nil {
		return err
	}
	switch {
	case !standing:
		// What the provider is now is what the anchor made it.
		if operator, known := m.operators[id]; known && operator.Registration > 0 {
			held.Settled = operator.record()
		}
	case held.Seen.Block > sighting.Block:
		// A quorum on a newer block has the last word, whichever completes
		// first.
		return nil
	}
	held.Seen = sighting
	if err := putRecord(m.state, providerSightingPrefix+id, held); err != nil {
		return err
	}
	return m.reread(id, &sighting.Provider)
}

// settle hands providers back to the anchor once it has passed the block they
// were sighted in. The caller has seen to it that the anchor has read every
// change up to there.
func (m *market) settle(anchor uint64) error {
	for _, entry := range m.state.store.WorkingEntries([]byte(providerSightingPrefix)) {
		var held sightedProvider
		if err := json.Unmarshal(entry.Value, &held); err != nil {
			return fmt.Errorf("decoding %s: %w", entry.Key, err)
		}
		if held.Seen.Block > anchor {
			continue
		}
		if err := m.remove(string(entry.Key)); err != nil {
			return err
		}
		if err := m.reread(held.Seen.Provider.ID, held.Settled); err != nil {
			return err
		}
	}
	return nil
}

// reread makes a provider what a record says, whatever it was taken for until
// now; nil says it is not registered. Unlike register it can go back, because
// a fork may have given a registration another number or taken it away.
func (m *market) reread(id string, record *l2.ProviderRecord) error {
	operator, known := m.operators[id]
	if known && (record == nil || record.Registration != operator.Registration) {
		if !operator.Leaving {
			if err := m.retire(operator); err != nil {
				return err
			}
		}
		// Whatever registration comes next is a new one.
		operator.Registration = 0
		m.touch(operator)
	}
	if record == nil {
		return nil
	}
	return m.register(*record)
}

// record is what the asset layer is known to say of a provider.
func (o Operator) record() *l2.ProviderRecord {
	return &l2.ProviderRecord{
		ID: o.ID, Operator: o.Address, Registration: o.Registration, Leaving: o.Leaving, RewardAddress: o.RewardAddress,
		Bond: o.Bond, ServiceKey: o.ServiceKey, MetadataHash: o.MetadataHash.String(),
		Services: append([]string{}, o.Services...),
	}
}

// ---- What a seat does.

// reportFreshProviders reports the registrations the anchor has not reached
// and this seat has not reported yet.
func (n *Node) reportFreshProviders(ctx context.Context, ahead aheadOf) error {
	if ahead.anchor.ProviderRegistry == "" {
		return nil
	}
	changed, err := n.anchors.changedProviders(ctx, ahead.anchor)
	if err != nil {
		return err
	}
	var due []l2.ProviderPlace
	n.mu.Lock()
	for place := range n.sightings.providers {
		if place.Block <= ahead.anchor.Height {
			delete(n.sightings.providers, place)
		}
	}
	for _, place := range changed {
		if at, looked := n.sightings.providers[place]; !looked || ahead.now.Sub(at) >= sightingAgainAfter {
			due = append(due, place)
		}
	}
	n.mu.Unlock()
	var report []ProviderSighting
	var looked []l2.ProviderPlace
	var failure error
	for _, place := range due {
		if len(report) == maxProviderSightings {
			break
		}
		key := fmt.Sprintf("%s%020d/%s/%s", providerSightingVotePrefix, place.Block, place.ID, n.config.Seat)
		vote, found, err := committedRecord[ProviderSighting](ahead.view, key)
		if err != nil {
			return err
		}
		if found && vote.BlockHash == place.BlockHash {
			continue
		}
		record, err := n.anchors.providerAt(ctx, ahead.anchor.ProviderRegistry, place)
		if err != nil {
			// One that could not be read does not hold up the rest.
			failure = err
			continue
		}
		looked = append(looked, place)
		if record.Registration == 0 || record.Leaving {
			continue
		}
		report = append(report, ProviderSighting{Block: place.Block, BlockHash: place.BlockHash, Provider: record})
	}
	if len(report) > 0 {
		digest, err := n.sendOwn(&SightProviders{Sightings: report})
		if err != nil {
			return fmt.Errorf("reporting %d providers: %w", len(report), err)
		}
		n.log.Info("reported fresh registrations", "providers", len(report), "first", report[0].Provider.ID,
			"block", report[0].Block, "anchor", ahead.anchor.Height, "tx", digest.Short())
	}
	n.mu.Lock()
	if n.sightings.providers == nil {
		n.sightings.providers = map[l2.ProviderPlace]time.Time{}
	}
	for _, place := range looked {
		n.sightings.providers[place] = ahead.now
	}
	n.mu.Unlock()
	return failure
}

// changedProviders lists the providers whose registration changed past the
// anchor, no nearer the asset layer's head than providerSightingDepth.
func (s *AnchorSource) changedProviders(ctx context.Context, anchor AnchorHead) ([]l2.ProviderPlace, error) {
	head, err := s.reader.Head(ctx)
	if err != nil {
		return nil, err
	}
	if head <= anchor.Height+providerSightingDepth {
		return nil, nil
	}
	to := min(head-providerSightingDepth, anchor.Height+maxSightingAhead)
	s.mu.Lock()
	places, kept := s.moved, s.movedTo == to && s.movedFrom <= anchor.Height+1
	s.mu.Unlock()
	if !kept {
		// Read again for every new head, so that a fork shows up.
		if places, err = s.reader.ProvidersChanged(ctx, anchor.ProviderRegistry, anchor.Height+1, to); err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.moved, s.movedFrom, s.movedTo = places, anchor.Height+1, to
		s.mu.Unlock()
	}
	fresh := make([]l2.ProviderPlace, 0, len(places))
	for _, place := range places {
		if place.Block > anchor.Height {
			fresh = append(fresh, place)
		}
	}
	sort.Slice(fresh, func(i, j int) bool { return fresh[i].ID < fresh[j].ID })
	return fresh, nil
}

// providerAt reads what the registry held of a provider at its place.
func (s *AnchorSource) providerAt(ctx context.Context, registry string, place l2.ProviderPlace) (l2.ProviderRecord, error) {
	record, _, err := s.reader.Provider(ctx, registry, place.ID, place.Block)
	if err != nil {
		return l2.ProviderRecord{}, fmt.Errorf("reading provider %s at asset-layer block %d: %w", place.ID, place.Block, err)
	}
	return record, s.stillAt(ctx, place.Block, place.BlockHash)
}
