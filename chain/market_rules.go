package chain

import (
	"errors"
	"fmt"
	"math/big"
	"sort"
)

// The service market: who may serve, who gets the next request, what happens
// to a provider that stops answering, and what everyone is owed at the end of
// the day.
//
// Membership is decided on the asset layer. A provider joins by locking
// LINKIS in ProviderRegistry and leaves by taking it back seven days after
// saying so; this chain reads that registry through the anchor, as it reads
// stake, and never decides it. Everything that happens between -- heartbeats,
// routing, completed work, reviews, suspensions -- happens here, as ordinary
// transactions every seat executes. No seat routes, no seat judges, and none
// can be asked to: the next provider for a request follows from state.
//
// Going missing never takes a provider's tokens. A provider that vanishes stops
// being paid, for twice as long each time, earns less per piece of work while
// its record is bad, and is finally put out. See Operator.strike. What does take
// tokens is telling this chain what is not so: see market_challenge.go.

// MarketSchedule is when the market opens on a chain and what it connects to.
type MarketSchedule struct {
	// From is the block time, unix milliseconds, of the first block the market
	// is open in. On a new chain it is the genesis time.
	From int64 `json:"from"`
	// Registry is the ProviderRegistry this chain reads.
	Registry string `json:"registry"`
	// RootManager is the RewardRootManager epochs are published to, on
	// DestinationChainID.
	RootManager        string `json:"root_manager"`
	DestinationChainID uint64 `json:"destination_chain_id"`
	SourceNetworkID    uint64 `json:"source_network_id"`
	// FirstEpoch numbers the first reward epoch. The contract takes each
	// number once, so a chain that has already published starts past those.
	FirstEpoch uint64 `json:"first_epoch"`
	// StandstillFrom is the block time from which a chain that stood still
	// holds the service clock; see marketClock.advance. Before it, the first
	// block back moved the clock by maxClockStep, and work in hand when the
	// chain stopped fell due before anyone could deliver it. Zero is always.
	StandstillFrom int64 `json:"standstill_from,omitempty"`
	// RolloverFrom is the block time from which epochs join up: one nobody
	// worked in stays open and the next work done earns for all of it. The
	// asset layer pays an epoch what its schedule released over the time the
	// epoch covers, so before this rule an idle day's rewards were lost. From
	// then on an epoch also says what its work would have earned from
	// providers without strikes. Zero is always.
	RolloverFrom int64 `json:"rollover_from,omitempty"`
	// SightingsFrom is the block time from which seats report stake the anchor
	// has not reached, so that a client can ask for work within a minute of
	// staking; see sighting.go. Zero is always.
	SightingsFrom int64 `json:"sightings_from,omitempty"`
	// ProviderSightingsFrom is the same for providers' registrations; see
	// provider_sighting.go.
	ProviderSightingsFrom int64 `json:"provider_sightings_from,omitempty"`
	// QueueFrom is the block time from which a client may ask as often as it
	// likes and waits in line by its bandwidth when providers are busy; see
	// market_queue.go. Before it, a request was refused once the day's
	// allowance was spent or when no provider had room. Zero is always.
	QueueFrom int64 `json:"queue_from,omitempty"`
	// ConductFrom is the block time from which a provider may report that it
	// refused a request for its content, and clients are suspended for it; see
	// market_conduct.go. From then on the rewarded work of a day is also
	// counted for each service by itself. Zero is always.
	ConductFrom int64 `json:"conduct_from,omitempty"`
	// DrawFrom is the block time from which nobody can steer a request to a
	// provider of their choice and have it paid for: a request is drawn in the
	// block after the one it is in, and one that names a model, or that a
	// provider handed back, is served and earns nothing. See market.pick. Zero
	// is always.
	DrawFrom int64 `json:"draw_from,omitempty"`
	// ResumeFrom is the block time from which a chain that stood still closes
	// no reward epoch for ten minutes, in which its seats may say that the asset
	// layer has already settled it; see revival.go. Zero is always.
	ResumeFrom int64 `json:"resume_from,omitempty"`
}

// Validate checks the schedule can be followed.
func (m MarketSchedule) Validate() error {
	if m.From < 0 {
		return errors.New("the market cannot open before 1970")
	}
	if m.StandstillFrom < 0 {
		return errors.New("the standstill rule cannot start before 1970")
	}
	if m.RolloverFrom < 0 {
		return errors.New("the rollover rule cannot start before 1970")
	}
	if m.SightingsFrom < 0 {
		return errors.New("fresh stake cannot be reported before 1970")
	}
	if m.ProviderSightingsFrom < 0 {
		return errors.New("fresh registrations cannot be reported before 1970")
	}
	if m.QueueFrom < 0 {
		return errors.New("the line for service cannot open before 1970")
	}
	if m.ConductFrom < 0 {
		return errors.New("refused content cannot be counted from before 1970")
	}
	if m.ResumeFrom < 0 {
		return errors.New("the resumption rule cannot start before 1970")
	}
	if m.DrawFrom < 0 {
		return errors.New("requests cannot be drawn a block later from before 1970")
	}
	if _, err := normalizeEVMAddress(m.Registry); err != nil {
		return fmt.Errorf("provider registry: %w", err)
	}
	if _, err := normalizeEVMAddress(m.RootManager); err != nil {
		return fmt.Errorf("reward root manager: %w", err)
	}
	if m.DestinationChainID == 0 || m.SourceNetworkID == 0 || m.FirstEpoch == 0 {
		return errors.New("the market needs its destination chain, source network and first epoch")
	}
	return nil
}

// scheduledMarkets opens the market on chains that were running before it
// existed. As with scheduledExpiry it is a network upgrade: every seat has to
// run a binary that knows the entry before From passes.
var scheduledMarkets = []struct {
	chainID     string
	genesisTime int64
	schedule    MarketSchedule
}{
	// 2026-12-22 23:40 UTC. The contracts were upgraded in Sepolia block
	// 12392609; epochs 1 and 2 were published before the market existed.
	{chainID: "linkis-3", genesisTime: 1796939794249, schedule: MarketSchedule{
		From:               1797982800000,
		Registry:           "0xd334a3ac2b96f1fbbc8a5132be26316724c12d52",
		RootManager:        "0x09523ab93990652475cda3a35d57bc6dd1929f67",
		DestinationChainID: 11155111, SourceNetworkID: 666, FirstEpoch: 3,
		// 2026-12-23 00:45 UTC.
		StandstillFrom: 1797986700000,
		// 2026-12-23 06:20 UTC, when the contracts' schedule starts too.
		RolloverFrom: 1798006800000,
		// 2026-12-23 18:50 UTC.
		SightingsFrom: 1798051800000,
		// 2026-12-24 08:53 UTC.
		ProviderSightingsFrom: 1798102380000,
		// 2026-12-25 03:25 UTC.
		QueueFrom: 1798169100000,
		// 2026-12-25 04:25 UTC.
		ConductFrom: 1798172700000,
		// 2026-12-25 12:58 UTC.
		DrawFrom: 1798203480000,
		// 2026-12-30 08:00 UTC.
		ResumeFrom: 1798617600000,
	}},
}

// market is the schedule this chain follows, or nil for none.
func (g Genesis) market() *MarketSchedule {
	if g.Params.Market != nil {
		schedule := *g.Params.Market
		return &schedule
	}
	for _, entry := range scheduledMarkets {
		if entry.chainID == g.Params.ChainID && entry.genesisTime == g.Time {
			schedule := entry.schedule
			return &schedule
		}
	}
	return nil
}

// ServiceTerm is how one kind of service is handled. What it earns is not
// here: that is its weight in ServiceRegistry, on the asset layer.
type ServiceTerm struct {
	ID string `json:"id"`
	// DeadlineMillis is how long a provider has to complete one request.
	DeadlineMillis int64 `json:"deadline_millis"`
	// Cost is what one request takes out of a client's daily allowance, or
	// with Tokens what one usually takes.
	Cost uint64 `json:"cost"`
	// Tokens charges a request for what it reads and writes; see
	// market_tokens.go. Without it every request costs the same.
	Tokens *TokenTerms `json:"tokens,omitempty"`
}

// ModelTerm is a model that costs a client more than its service does, such as
// one that thinks for minutes. A request that names it counts as Times requests
// of the service: it moves its client that much further back in line, takes
// that much of what its bandwidth has rewarded in a day, and earns its provider
// that much. So a provider gains nothing by being asked for one model rather
// than another.
type ModelTerm struct {
	// ID is what a request names.
	ID      string `json:"id"`
	Service string `json:"service"`
	// Of is a model in providers' profiles that this one is a setting of:
	// whoever lists that offers this too. A provider may also list ID itself.
	Of string `json:"of,omitempty"`
	// Times is how many requests of its service one of these counts as. With
	// Tokens that is what one usually comes to.
	Times uint64 `json:"times"`
	// Tokens takes the place of the service's. Without it every request for
	// the model costs the same, whatever the service says.
	Tokens *TokenTerms `json:"tokens,omitempty"`
	// DeadlineMillis takes the place of the service's.
	DeadlineMillis int64 `json:"deadline_millis"`
	// MinUnits is the bandwidth a client has to hold to ask for it. Zero is
	// any.
	MinUnits uint64 `json:"min_units,omitempty"`
	// Daily closes the model for the rest of the day to a client that has too
	// little of its day left for it. A day is DailyCostPerUnit for each unit
	// of bandwidth, and all that a client asks for comes out of it. Only
	// models with Daily are ever closed by it.
	Daily bool `json:"daily,omitempty"`
	// Quota holds each client to a number of requests for the model a day that
	// grows with its stake.
	Quota *ModelQuota `json:"quota,omitempty"`
}

// ModelQuota is how many requests a day one unit of a client's LINKIS is good
// for. Models whose quotas have the same ID share one count. Other tokens add
// nothing to it; see pledge.go.
type ModelQuota struct {
	ID      string `json:"id"`
	PerUnit uint64 `json:"per_unit"`
}

// daily says whether clients' days are kept count of at all.
func (r ServiceRules) daily() bool {
	for _, service := range r.Services {
		if service.Tokens != nil {
			return true
		}
	}
	for _, model := range r.Models {
		if model.Daily || model.Tokens != nil {
			return true
		}
	}
	return false
}

// withinDay refuses a model a client has too little of its day left for.
func (r ServiceRules) withinDay(client string, units, taken uint64, body RequestService) error {
	own, priced := r.model(body.Service, body.Model)
	term, _ := r.termFor(body.Service, body.Model)
	if limit := units * r.DailyCostPerUnit; priced && own.Daily && taken+term.Cost > limit {
		return fmt.Errorf("%s has %g of the day's %g left, and %s takes %g", client,
			r.points(limit-min(taken, limit)), r.points(limit), body.Model, r.points(term.Cost))
	}
	return nil
}

// withinQuota refuses a client that has asked for a model as often as its stake
// is good for in a day. counted is what it has asked for today, by quota.
func (r ServiceRules) withinQuota(client string, units uint64, counted map[string]uint64, body RequestService) error {
	own, priced := r.model(body.Service, body.Model)
	if !priced || own.Quota == nil {
		return nil
	}
	if used, limit := counted[own.Quota.ID], units*own.Quota.PerUnit; used >= limit {
		return fmt.Errorf("%s has used %d of the %d requests for %s that its stake is good for a day", client, used, limit, body.Model)
	}
	return nil
}

// openTo refuses a client that holds too little bandwidth for a model.
func (r ServiceRules) openTo(client string, units uint64, body RequestService) error {
	if own, priced := r.model(body.Service, body.Model); priced && units < own.MinUnits {
		return fmt.Errorf("%s holds %d units of bandwidth, and %s needs %d", client, units, body.Model, own.MinUnits)
	}
	return nil
}

// ServiceRules are the market's settings. They live in state and the seats
// change them by vote; see VoteRules.
type ServiceRules struct {
	Services []ServiceTerm `json:"services"`
	// Models are those with terms of their own. A request for any other is
	// handled as its service says, and earns its provider nothing; see
	// market.pick.
	Models []ModelTerm `json:"models,omitempty"`
	// MinimumBond is what a provider has to have locked to be given work.
	MinimumBond string `json:"minimum_bond"`
	// HeartbeatTimeoutMillis is how long a provider may stay silent before it
	// counts as offline.
	HeartbeatTimeoutMillis int64 `json:"heartbeat_timeout_millis"`
	// SuspensionMillis is how long a provider that went offline without
	// saying so is kept from working once it is back. Each further strike
	// doubles it.
	SuspensionMillis int64 `json:"suspension_millis"`
	// MaxStrikes puts a provider out: it has to deregister and join again.
	MaxStrikes uint64 `json:"max_strikes"`
	// StrikePenalty is the percentage of trust each strike costs.
	StrikePenalty uint64 `json:"strike_penalty"`
	// StrikeDecayMillis of clean time online takes one strike away.
	StrikeDecayMillis int64 `json:"strike_decay_millis"`
	// MissLimit is how many deadlines in a row a provider may miss before it
	// is treated as offline, whatever its heartbeats say.
	MissLimit uint64 `json:"miss_limit"`
	// Attempts is how many providers a request is given to before it fails.
	Attempts uint64 `json:"attempts"`
	// EpochMillis is the length of a reward epoch.
	EpochMillis int64 `json:"epoch_millis"`
	// DailyCostPerUnit is how much of a client's requests in a day one unit of
	// its bandwidth makes count towards providers' rewards. Until QueueFrom it
	// was also all it could ask for.
	DailyCostPerUnit uint64 `json:"daily_cost_per_unit"`
	// Challenges lets clients dispute what a provider says a request took; see
	// market_challenge.go. Without it nobody can.
	Challenges *ChallengeTerms `json:"challenges,omitempty"`
	// Pledges lets other tokens add to clients' bandwidth; see pledge.go.
	// Without it only LINKIS counts.
	Pledges *PledgeTerms `json:"pledges,omitempty"`
}

const (
	ServiceChat  = "chat"
	ServiceImage = "image"
	ServiceVideo = "video"

	// maxClockStep is the most the service clock moves in one block. The
	// longest a healthy chain goes between blocks is its idle heartbeat of a
	// minute; anything past this is the chain having stood still, during which
	// no provider could have been heard and none may be blamed.
	maxClockStep = int64(90_000)

	// resumeMillis is how long the service clock stays put once blocks are
	// being made again: time for providers to notice and send what they have.
	resumeMillis = int64(60_000)

	// fullTrust is a clean provider's trust, and what one completed request is
	// credited with then: ServiceWeightReward.CREDITS_PER_PROVISION.
	fullTrust = uint64(100)

	// maxCapacity bounds the requests one provider may hold at once, and with
	// it the work one lapse causes.
	maxCapacity = uint64(256)

	// maxTimersPerBlock bounds how much falls due in one block.
	maxTimersPerBlock = 256

	// publicationLifetime is how long a published epoch may wait to be carried
	// to the asset layer.
	publicationLifetimeMillis = int64(30 * 24 * 3600 * 1000)
)

// defaultServiceRules are the terms the market opens with.
func defaultServiceRules() ServiceRules {
	return ServiceRules{
		Services: []ServiceTerm{
			{ID: ServiceChat, DeadlineMillis: 120_000, Cost: 1},
			{ID: ServiceImage, DeadlineMillis: 300_000, Cost: 10},
			{ID: ServiceVideo, DeadlineMillis: 1_800_000, Cost: 100},
		},
		MinimumBond:            "5000000000000000000000",
		HeartbeatTimeoutMillis: 180_000,
		SuspensionMillis:       2 * 3600 * 1000,
		MaxStrikes:             5,
		StrikePenalty:          20,
		StrikeDecayMillis:      7 * 24 * 3600 * 1000,
		MissLimit:              3,
		Attempts:               3,
		EpochMillis:            24 * 3600 * 1000,
		DailyCostPerUnit:       10,
	}
}

// Validate checks the rules can be run.
func (r ServiceRules) Validate() error {
	if len(r.Services) == 0 || len(r.Services) > 32 {
		return errors.New("the market needs between 1 and 32 services")
	}
	if !sort.SliceIsSorted(r.Services, func(i, j int) bool { return r.Services[i].ID < r.Services[j].ID }) {
		return errors.New("services must be listed in order of their ids")
	}
	for index, term := range r.Services {
		if err := identifier("service id", term.ID); err != nil {
			return err
		}
		if len(term.ID) > 31 {
			return fmt.Errorf("service id %q does not fit the asset layer's 31 characters", term.ID)
		}
		if index > 0 && r.Services[index-1].ID == term.ID {
			return fmt.Errorf("service %s is listed twice", term.ID)
		}
		if term.DeadlineMillis < 10_000 || term.DeadlineMillis > 24*3600*1000 {
			return fmt.Errorf("service %s needs a deadline between ten seconds and a day", term.ID)
		}
		if term.Cost == 0 || term.Cost > 1_000_000 {
			return fmt.Errorf("service %s needs a cost between 1 and 1000000", term.ID)
		}
		if term.Tokens != nil {
			if err := term.Tokens.validate(); err != nil {
				return fmt.Errorf("the tokens of service %s: %w", term.ID, err)
			}
		}
	}
	if err := r.validateModels(); err != nil {
		return err
	}
	bond, ok := new(big.Int).SetString(r.MinimumBond, 10)
	if !ok || bond.Sign() <= 0 {
		return errors.New("the minimum bond must be a positive amount of wei")
	}
	// Less than two clock steps and a provider could be found silent across
	// blocks in which it was never able to speak.
	if r.HeartbeatTimeoutMillis < 2*maxClockStep || r.HeartbeatTimeoutMillis > 24*3600*1000 {
		return fmt.Errorf("the heartbeat timeout must be between %d and 86400000 milliseconds", 2*maxClockStep)
	}
	if r.SuspensionMillis <= 0 || r.SuspensionMillis > 7*24*3600*1000 {
		return errors.New("a suspension must last between a millisecond and a week")
	}
	if r.MaxStrikes == 0 || r.MaxStrikes > 16 || r.MissLimit == 0 || r.Attempts == 0 || r.Attempts > 16 {
		return errors.New("strikes and attempts must be between 1 and 16, and the miss limit at least 1")
	}
	// Trust at the last strike before the end must still be something, or a
	// provider would be online, working and paid nothing.
	if r.StrikePenalty*(r.MaxStrikes-1) >= fullTrust {
		return errors.New("strikes would take away all trust before they put a provider out")
	}
	if r.StrikeDecayMillis <= 0 {
		return errors.New("strikes must decay at some rate")
	}
	if r.EpochMillis < 60_000 || r.EpochMillis > 31*24*3600*1000 || r.EpochMillis%1000 != 0 {
		return errors.New("a reward epoch must be whole seconds, between a minute and a month")
	}
	if r.DailyCostPerUnit == 0 {
		return errors.New("bandwidth must buy something")
	}
	if r.Challenges != nil {
		if err := r.Challenges.validate(); err != nil {
			return err
		}
	}
	if r.Pledges != nil {
		return r.Pledges.validate()
	}
	return nil
}

func (r ServiceRules) validateModels() error {
	if len(r.Models) > 64 {
		return errors.New("the market takes terms for at most 64 models")
	}
	quotas := map[string]uint64{}
	for index, model := range r.Models {
		if err := identifier("model", model.ID); err != nil {
			return err
		}
		if index > 0 && r.Models[index-1].ID >= model.ID {
			return errors.New("models must be listed once each, in order of their ids")
		}
		if model.Of != "" {
			if err := identifier("model", model.Of); err != nil {
				return err
			}
		}
		term, known := r.term(model.Service)
		if !known {
			return fmt.Errorf("model %s belongs to no registered service", model.ID)
		}
		// The bound on a service's cost holds for its models: a turn in line
		// must not overflow.
		if model.Times == 0 || model.Times > 1_000_000/term.Cost {
			return fmt.Errorf("model %s needs to count as between 1 and %d requests", model.ID, 1_000_000/term.Cost)
		}
		if model.DeadlineMillis < 10_000 || model.DeadlineMillis > 24*3600*1000 {
			return fmt.Errorf("model %s needs a deadline between ten seconds and a day", model.ID)
		}
		// There are at most this many units; see turnScale.
		if model.MinUnits > 100_000_000 {
			return fmt.Errorf("model %s asks for more bandwidth than there is", model.ID)
		}
		if quota := model.Quota; quota != nil {
			if err := identifier("quota", quota.ID); err != nil {
				return err
			}
			if quota.PerUnit == 0 || quota.PerUnit > 1_000_000 {
				return fmt.Errorf("the quota of model %s needs between 1 and 1000000 requests a unit", model.ID)
			}
			if known, shared := quotas[quota.ID]; shared && known != quota.PerUnit {
				return fmt.Errorf("models that share the quota %s need the same number of requests a unit", quota.ID)
			}
			quotas[quota.ID] = quota.PerUnit
		}
		if model.Tokens != nil {
			if err := model.Tokens.validate(); err != nil {
				return fmt.Errorf("the tokens of model %s: %w", model.ID, err)
			}
		}
	}
	return nil
}

// model finds the terms of a service's model, if it has its own.
func (r ServiceRules) model(service, id string) (ModelTerm, bool) {
	for _, model := range r.Models {
		if model.ID == id && model.Service == service {
			return model, true
		}
	}
	return ModelTerm{}, false
}

// termFor finds the terms of a request: its service's, or its model's.
func (r ServiceRules) termFor(service, model string) (ServiceTerm, bool) {
	term, known := r.term(service)
	if own, priced := r.model(service, model); known && priced {
		term.Cost *= own.Times
		term.Tokens = own.Tokens
		term.DeadlineMillis = own.DeadlineMillis
	}
	return term, known
}

// term finds a service's terms.
func (r ServiceRules) term(id string) (ServiceTerm, bool) {
	for _, term := range r.Services {
		if term.ID == id {
			return term, true
		}
	}
	return ServiceTerm{}, false
}
