package chain

import (
	"testing"

	"github.com/P-HOW/linkis/chain/l2"
)

func seesProvider(block uint64, record l2.ProviderRecord) *SightProviders {
	return &SightProviders{Sightings: []ProviderSighting{{Block: block, BlockHash: evmHash(block), Provider: record}}}
}

// readsRegistry has the next block anchor at a later asset-layer block, with
// what the registry's changes up to there name.
func (c *marketChain) readsRegistry(height uint64, changed ...l2.ProviderRecord) {
	c.readsTo(height)
	if len(changed) > 0 {
		c.changes += uint64(len(changed))
		c.anchor.Providers = &ProviderChanges{UpTo: c.changes, Providers: changed}
	}
}

func TestARegistrationCountsOnceAQuorumHasSeenIt(t *testing.T) {
	a, b, other := newHolder(t), newHolder(t), newHolder(t) // 30, 25 and 20 of 75
	alpha, client := newHolder(t), newHolder(t)
	c := newMarketChain(t, a, b, other).clients(map[string]uint64{client.address: 40})
	c.must(1000, nil)
	head, _ := c.state.Anchor()
	at, profile := head.Height+84, testProfile("alpha", 8)
	record := c.record("alpha", alpha, enoughBond, profile, ServiceChat)
	publish, beat := &PublishProfile{Provider: "alpha", Profile: profile}, &ProviderHeartbeat{Provider: "alpha"}

	c.refused(1000, "a provider's word about itself", alpha.submits(seesProvider(at, record)))
	c.must(1000, nil, a.submits(seesProvider(at, record)), other.submits(seesProvider(at, record)))
	c.refused(1000, "a provider two thirds of the power has seen", alpha.submits(publish))
	c.must(1000, nil, b.submits(seesProvider(at, record)), alpha.submits(publish), alpha.submits(beat), client.pays(ask(ServiceChat)))
	c.must(1000, nil, alpha.submits(done(c.job(3).ID)))

	// The anchor arrives and has the same to say: nothing changes but the
	// notes, which go.
	before := c.operator("alpha")
	c.readsRegistry(at, record)
	c.must(1000, nil)
	if after := c.operator("alpha"); c.status("alpha") != "SERVING" || after.Completed[ServiceChat] != 1 || after.Registration != before.Registration {
		t.Fatalf("settling turned %+v into %+v", before, after)
	}
	if left := c.kept(providerSightingPrefix) + c.kept(providerSightingVotePrefix); left != 0 {
		t.Fatalf("%d records of sightings are left", left)
	}

	// A new profile is sighted; what the anchor says of an older block does
	// not undo it.
	next := testProfile("alpha", 4)
	digest, _ := ProfileHash(next)
	changed := record
	changed.MetadataHash = digest.String()
	c.must(1000, nil, a.submits(seesProvider(at+50, changed)), b.submits(seesProvider(at+50, changed)), other.submits(seesProvider(at+50, changed)))
	c.readsRegistry(at+20, record)
	c.must(1000, nil, alpha.submits(&PublishProfile{Provider: "alpha", Profile: next}))
	c.readsRegistry(at+50, changed)
	c.must(1000, nil)
	if got := c.operator("alpha"); got.Profile == nil || got.Profile.Capacity != 4 || c.status("alpha") != "SERVING" {
		t.Fatalf("after the new profile settled: %+v", got)
	}
}

func TestARegistrationAForkTookBackEndsAtTheAnchor(t *testing.T) {
	seat, alpha, thief := newHolder(t), newHolder(t), newHolder(t)
	c := newMarketChain(t, seat)
	c.must(1000, nil)
	head, _ := c.state.Anchor()
	at, profile := head.Height+84, testProfile("alpha", 8)
	record := c.record("alpha", alpha, enoughBond, profile, ServiceChat)
	publish, beat := &PublishProfile{Provider: "alpha", Profile: profile}, &ProviderHeartbeat{Provider: "alpha"}
	c.must(1000, nil, seat.submits(seesProvider(at, record)), alpha.submits(publish), alpha.submits(beat))
	c.readsRegistry(at)
	c.must(1000, nil)
	if got := c.status("alpha"); got != "DEREGISTERED" {
		t.Fatalf("a registration the settled chain does not have is %s", got)
	}
	// It comes back later under the number it had.
	c.must(1000, nil, seat.submits(seesProvider(at+30, record)), alpha.submits(publish), alpha.submits(beat))
	if got := c.status("alpha"); got != "SERVING" {
		t.Fatalf("registered again it is %s", got)
	}
	// After another fork the name turns out to be someone else's.
	taken := c.record("alpha", thief, enoughBond, profile, ServiceChat)
	taken.Registration = record.Registration
	c.readsRegistry(at+30, taken)
	c.must(1000, nil)
	if got := c.operator("alpha"); got.Address != thief.address {
		t.Fatalf("the settled chain gives the name to %s and this one to %s", thief.address, got.Address)
	}
	c.refused(1000, "the loser's heartbeat", alpha.submits(beat))
}
