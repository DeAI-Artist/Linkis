package chain

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"

	"github.com/P-HOW/linkis/chain/l2"
)

const (
	marketRulesKey  = "market/rules"
	marketClockKey  = "market/clock"
	operatorPrefix  = "operators/"
	jobPrefix       = "jobs/"
	openJobPrefix   = "openjobs/"
	timerPrefix     = "timers/"
	reviewPrefix    = "reviews/"
	allowancePrefix = "allowances/"
	ruleVotePrefix  = "votes/rules/"
	// cashoutVotePrefix holds the seats that asked for each cashout.
	cashoutVotePrefix = "votes/cashout/"

	timerBeat  = "beat"
	timerJob   = "job"
	timerPurge = "purge"
)

// marketClock is the market's own sense of time.
type marketClock struct {
	// Clock is service time, in milliseconds since the market opened: block
	// time, less every stretch in which the chain itself stood still.
	Clock int64 `json:"clock"`
	// BlockTime is the time of the last block counted.
	BlockTime int64 `json:"block_time"`
	// Epoch is the open reward epoch, from EpochStart to EpochEnd in block
	// time. EpochStart is where the last published epoch ended, however many
	// boundaries have passed since without work; see MarketSchedule.RolloverFrom.
	Epoch      uint64 `json:"epoch"`
	EpochStart int64  `json:"epoch_start"`
	EpochEnd   int64  `json:"epoch_end"`
	// Hold is the block time still to pass before Clock moves again, after
	// the chain stood still.
	Hold int64 `json:"hold,omitempty"`
	// ResumedAt is the block time at which the chain went on after it had stood
	// still, for as long as epochs wait; see sightEpochs.
	ResumedAt int64 `json:"resumed_at,omitempty"`
}

// advance moves the clock to a block's time. A gap no healthy chain leaves is
// the chain having stood still: none of it counts, and neither does the minute
// after, so that nothing falls due before its provider could have delivered.
func (c *marketClock) advance(to, standstillFrom int64) {
	step := to - c.BlockTime
	c.BlockTime = to
	if to < standstillFrom {
		c.Clock += min(step, maxClockStep)
		return
	}
	if step > maxClockStep {
		step, c.Hold = 0, resumeMillis
	}
	held := min(step, c.Hold)
	c.Hold -= held
	c.Clock += step - held
}

// Operator is a provider: what the asset layer says of it, and how it has
// done since it joined.
type Operator struct {
	ID string `json:"id"`

	// From the asset layer.
	Address       string   `json:"address"`
	Registration  uint64   `json:"registration"`
	Leaving       bool     `json:"leaving"`
	RewardAddress string   `json:"reward_address"`
	Bond          string   `json:"bond"`
	ServiceKey    string   `json:"service_key"`
	MetadataHash  Hash     `json:"metadata_hash"`
	Services      []string `json:"services"`

	// Profile is the metadata MetadataHash names, once someone has shown it.
	Profile *ProviderProfile `json:"profile,omitempty"`

	Online bool `json:"online"`
	// SignedOff says it went offline after announcing it.
	SignedOff bool `json:"signed_off"`
	// SeenAt is the service time of its last heartbeat.
	SeenAt int64 `json:"seen_at"`
	// BeatDue is when its silence is next looked at; zero if nothing is set.
	BeatDue int64 `json:"beat_due"`

	Strikes uint64 `json:"strikes"`
	// CleanMillis is the time online since the last strike.
	CleanMillis int64 `json:"clean_millis"`
	// Suspension is what it still has to sit out, counted from its return.
	Suspension     int64 `json:"suspension"`
	SuspendedUntil int64 `json:"suspended_until"`
	Expelled       bool  `json:"expelled"`
	// Lies is how often a challenge proved that it told this chain what was
	// not so; see market_challenge.go. They do not wear off.
	Lies   uint64 `json:"lies,omitempty"`
	Misses uint64 `json:"misses"`

	InFlight  uint64            `json:"in_flight"`
	Completed map[string]uint64 `json:"completed"`
	Missed    uint64            `json:"missed"`

	// ReviewWeight is the bandwidth behind its reviews and ReviewScore the sum
	// of each client's average score, in thousandths, times that client's
	// bandwidth. The rating is one over the other.
	ReviewWeight uint64 `json:"review_weight"`
	ReviewScore  uint64 `json:"review_score"`
	Reviewers    uint64 `json:"reviewers"`
}

// Rating is the provider's average review in thousandths, weighed by the
// bandwidth of the clients behind it; zero if it has none.
func (o Operator) Rating() uint64 {
	if o.ReviewWeight == 0 {
		return 0
	}
	return o.ReviewScore / o.ReviewWeight
}

// trust is what is left of a clean record, out of fullTrust.
func (o Operator) trust(rules ServiceRules) uint64 {
	lost := o.Strikes * rules.StrikePenalty
	if o.Expelled || lost >= fullTrust {
		return 0
	}
	return fullTrust - lost
}

// Status puts a provider's standing in one word.
func (o Operator) Status(rules ServiceRules, clock int64) string {
	switch {
	case o.Leaving:
		return "DEREGISTERED"
	case o.Expelled:
		return "EXPELLED"
	case o.SignedOff:
		return "SIGNED_OFF"
	case !o.Online:
		return "OFFLINE"
	case clock < o.SuspendedUntil:
		return "SUSPENDED"
	case o.Profile == nil:
		return "NO_PROFILE"
	case !o.bonded(rules):
		return "UNDER_BONDED"
	default:
		return "SERVING"
	}
}

func (o Operator) bonded(rules ServiceRules) bool {
	bond, ok := new(big.Int).SetString(o.Bond, 10)
	least, okLeast := new(big.Int).SetString(rules.MinimumBond, 10)
	return ok && okLeast && bond.Cmp(least) >= 0
}

// offers says whether a provider does a service, with a model if one is named.
func (o Operator) offers(rules ServiceRules, service, model string) bool {
	offered := false
	for _, id := range o.Services {
		offered = offered || id == service
	}
	if !offered || model == "" {
		return offered
	}
	term, priced := rules.model(service, model)
	if o.Profile != nil {
		for _, name := range o.Profile.Models {
			if name == model || priced && name == term.Of {
				return true
			}
		}
	}
	return false
}

// serves says whether a provider can be given a request now.
func (o Operator) serves(rules ServiceRules, clock int64, service, model string) bool {
	return o.Status(rules, clock) == "SERVING" && o.InFlight < o.Profile.Capacity && o.offers(rules, service, model)
}

// Where a job has got to.
const (
	JobAssigned  = "ASSIGNED"
	JobCompleted = "COMPLETED"
	JobFailed    = "FAILED"
)

// Job is one request for service.
type Job struct {
	ID        Hash   `json:"id"`
	Client    string `json:"client"`
	Service   string `json:"service"`
	Model     string `json:"model"`
	InputHash Hash   `json:"input_hash"`
	Status    string `json:"status"`
	// Provider and Registration are who has it, or who completed it.
	Provider     string `json:"provider"`
	Registration uint64 `json:"registration"`
	// Tried are the providers that had it and did not deliver.
	Tried []string `json:"tried"`
	// Declined counts those of them that handed it back.
	Declined int `json:"declined"`
	// Deadline is in service time: when its provider has to have delivered, or
	// when it stops waiting in line.
	Deadline   int64  `json:"deadline"`
	ResultHash Hash   `json:"result_hash"`
	Score      uint64 `json:"score"`
	// Cost was taken from the client's allowance for Day. It is zero for a
	// request that earns its provider nothing: one past that allowance, or one
	// the client had a hand in placing; see market.pick.
	Cost uint64 `json:"cost"`
	Day  int64  `json:"day"`
	// Times is how many requests of its service it counts as, if its model
	// has terms of its own; see ModelTerm.
	Times uint64 `json:"times,omitempty"`
	// Taken is what it took of the client's day, which it gives back if it
	// fails; see ModelTerm.Daily. Of a request charged for its tokens it is
	// what is expected until it is completed, and then what it cost.
	Taken uint64 `json:"taken,omitempty"`
	// Quota is the one it was counted in, which it leaves again if it fails;
	// see ModelQuota.
	Quota string `json:"quota,omitempty"`
	// Units is the bandwidth its client held, for a request charged for its
	// tokens; InputBytes what the client said of its input; Usage what counted.
	Units uint64 `json:"units,omitempty"`
	// Pledged is what other tokens added to that in line; see pledge.go.
	Pledged    uint64      `json:"pledged,omitempty"`
	InputBytes uint64      `json:"input_bytes,omitempty"`
	Usage      *TokenUsage `json:"usage,omitempty"`
	// ServiceKey is the key its provider answered with when it was given the
	// request, and Credits what the provider earned by it. Both are kept since
	// requests can be challenged; see market_challenge.go.
	ServiceKey string `json:"service_key,omitempty"`
	Credits    uint64 `json:"credits,omitempty"`
	// Blocked says it failed because content review refused it.
	Blocked bool `json:"blocked,omitempty"`
	// Start and Turn are its place in line; see market_queue.go.
	Start uint64 `json:"start,omitempty"`
	Turn  uint64 `json:"turn,omitempty"`
	// RequestedAt and FinishedAt are block times.
	RequestedAt int64 `json:"requested_at"`
	FinishedAt  int64 `json:"finished_at"`
}

// Allowance is a client's account: what it has spent of a day's bandwidth, and
// where it stands in line.
type Allowance struct {
	Day  int64  `json:"day"`
	Used uint64 `json:"used"`
	// Spent is Used for each service by itself, which is what counts since
	// MarketSchedule.ConductFrom.
	Spent map[string]uint64 `json:"spent,omitempty"`
	// Taken is what the client has asked for that day, and was not refused or
	// failed. It is kept only while a model in the rules is Daily, and says
	// nothing about rewards: Spent stays spent when a provider hands a request
	// back, and never exceeds the day.
	Taken uint64 `json:"taken,omitempty"`
	// Counted is how many requests it has made that day in each ModelQuota,
	// those that failed aside.
	Counted map[string]uint64 `json:"counted,omitempty"`
	// Turn is the last turn it took, AskedAt when, in service time, and Open
	// how many of its requests are waiting or being answered.
	Turn    uint64 `json:"turn,omitempty"`
	AskedAt int64  `json:"asked_at,omitempty"`
	Open    uint64 `json:"open,omitempty"`
}

// ClientReviews is what one client thinks of one provider. However many
// requests a client reviews it counts once, by its average, with the
// bandwidth it held when it last reviewed.
type ClientReviews struct {
	Count uint64 `json:"count"`
	Sum   uint64 `json:"sum"`
	Units uint64 `json:"units"`
}

func (c ClientReviews) score() uint64 {
	if c.Count == 0 {
		return 0
	}
	return c.Units * (c.Sum * 1000 / c.Count)
}

func jobKey(id Hash) string                      { return jobPrefix + id.String() }
func openJobKey(provider string, id Hash) string { return openJobPrefix + provider + "/" + id.String() }
func reviewsOf(provider string, registration uint64) string {
	return fmt.Sprintf("%s%s/%d/", reviewPrefix, provider, registration)
}
func timerKey(due int64, kind, id string) string {
	return fmt.Sprintf("%s%020d/%s/%s", timerPrefix, due, kind, id)
}

// market is the open market during one block. Provider records are read once
// and written back once, whatever a block does to them.
type market struct {
	state    *State
	schedule MarketSchedule
	rules    ServiceRules
	clock    marketClock
	now      int64
	seats    *SeatSet
	parent   Hash
	// commit is the hash of the votes that decided the block before.
	commit Hash
	at     uint64
	// chainID is this chain, and vault the asset layer's stake contract.
	chainID, vault string

	operators map[string]*Operator
	names     []string
	changed   map[string]bool
	// credits is the work completed in this block, by service.
	credits map[string]uint64
	tallies map[string]*providerTally
	// queue is the line for service, and queueWas what it was when the block
	// opened.
	queue, queueWas queueHead
}

// openMarket loads the market for a block, opening it if this is the first
// block it is open in.
func openMarket(state *State, schedule MarketSchedule, header Header, seats *SeatSet) (*market, error) {
	m := &market{
		state: state, schedule: schedule, now: header.Time, seats: seats, parent: header.Parent, commit: header.LastCommit, at: header.Height, chainID: header.ChainID,
		operators: map[string]*Operator{}, changed: map[string]bool{},
		credits: map[string]uint64{}, tallies: map[string]*providerTally{},
	}
	clock, open, err := getRecord[marketClock](state, marketClockKey)
	if err != nil {
		return nil, err
	}
	if !open {
		if err := schedule.Validate(); err != nil {
			return nil, err
		}
		m.rules = defaultServiceRules()
		if err := putRecord(state, marketRulesKey, m.rules); err != nil {
			return nil, err
		}
		start := header.Time - header.Time%m.rules.EpochMillis
		m.clock = marketClock{BlockTime: header.Time, Epoch: schedule.FirstEpoch,
			EpochStart: start, EpochEnd: start + m.rules.EpochMillis}
		head, err := state.Anchor()
		if err != nil {
			return nil, err
		}
		if head.ProviderRegistry, err = normalizeEVMAddress(schedule.Registry); err != nil {
			return nil, err
		}
		return m, state.SetAnchor(head)
	}
	m.clock = clock
	if m.rules, _, err = getRecord[ServiceRules](state, marketRulesKey); err != nil {
		return nil, err
	}
	stood := header.Time-m.clock.BlockTime > maxClockStep
	m.clock.advance(header.Time, schedule.StandstillFrom)
	switch {
	case header.Time < schedule.ResumeFrom:
	case stood:
		m.clock.ResumedAt = header.Time
	case header.Time-m.clock.ResumedAt >= epochsWaitMillis:
		m.clock.ResumedAt = 0
	}
	if m.queue, _, err = getRecord[queueHead](state, queueHeadKey); err != nil {
		return nil, err
	}
	m.queueWas = m.queue
	for _, entry := range state.store.WorkingEntries([]byte(operatorPrefix)) {
		var operator Operator
		if err := json.Unmarshal(entry.Value, &operator); err != nil {
			return nil, fmt.Errorf("decoding %s: %w", entry.Key, err)
		}
		m.operators[operator.ID] = &operator
		m.names = append(m.names, operator.ID)
	}
	return m, nil
}

func (m *market) touch(operator *Operator) { m.changed[operator.ID] = true }

func (m *market) remove(key string) error {
	_, err := m.state.store.Remove([]byte(key))
	return err
}

// close writes back what the block changed.
func (m *market) close() error {
	if err := m.clearSightings(); err != nil {
		return err
	}
	if err := m.clearPledges(); err != nil {
		return err
	}
	if err := m.fireTimers(); err != nil {
		return err
	}
	if err := m.dispatch(); err != nil {
		return err
	}
	if m.queue != m.queueWas {
		if err := putRecord(m.state, queueHeadKey, m.queue); err != nil {
			return err
		}
	}
	if err := m.shareWithSeats(); err != nil {
		return err
	}
	keys := make([]string, 0, len(m.tallies))
	for key := range m.tallies {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if err := putRecord(m.state, key, m.tallies[key]); err != nil {
			return err
		}
	}
	names := make([]string, 0, len(m.changed))
	for name := range m.changed {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := putRecord(m.state, operatorPrefix+name, m.operators[name]); err != nil {
			return err
		}
	}
	return putRecord(m.state, marketClockKey, m.clock)
}

// ---- Membership, as the asset layer has it.

// admit folds registry changes read at the anchor into the provider records.
// The anchor before this one had read the registry's first from changes.
func (m *market) admit(anchor Anchor, from uint64) error {
	changes := anchor.Providers
	if changes == nil {
		return m.settle(anchor.Height)
	}
	for _, seen := range changes.Providers {
		held, sighted, err := getRecord[sightedProvider](m.state, providerSightingPrefix+seen.ID)
		if err != nil {
			return err
		}
		if !sighted {
			if err := m.register(seen); err != nil {
				return err
			}
			continue
		}
		held.Settled = &seen
		if err := putRecord(m.state, providerSightingPrefix+seen.ID, held); err != nil {
			return err
		}
	}
	if changes.UpTo-from == maxProviderChanges {
		// There may be more to read at this block, and a sighted provider may
		// be among it.
		return nil
	}
	return m.settle(anchor.Height)
}

// register brings a provider up to a record of it that is newer than what is
// known.
func (m *market) register(seen l2.ProviderRecord) error {
	metadata, err := ParseHash(seen.MetadataHash)
	if err != nil {
		return fmt.Errorf("metadata hash of provider %s: %w", seen.ID, err)
	}
	operator, known := m.operators[seen.ID]
	if known && seen.Registration < operator.Registration {
		// A name whose bond was withdrawn reads as registration zero.
		// The departure itself was read before that.
		if !operator.Leaving {
			if err := m.retire(operator); err != nil {
				return err
			}
		}
		return nil
	}
	if !known || seen.Registration > operator.Registration {
		if known && !operator.Leaving {
			if err := m.retire(operator); err != nil {
				return err
			}
		}
		if seen.Leaving {
			// Came and went between two anchors.
			return nil
		}
		operator = &Operator{ID: seen.ID, Registration: seen.Registration, Completed: map[string]uint64{}}
		if !known {
			m.names = append(m.names, seen.ID)
			sort.Strings(m.names)
		}
		m.operators[seen.ID] = operator
	}
	if seen.Leaving {
		if !operator.Leaving {
			if err := m.retire(operator); err != nil {
				return err
			}
		}
		return nil
	}
	if operator.MetadataHash != metadata {
		operator.Profile = nil
	}
	operator.Address, operator.RewardAddress, operator.Bond = seen.Operator, seen.RewardAddress, seen.Bond
	operator.ServiceKey, operator.MetadataHash = seen.ServiceKey, metadata
	operator.Services = append([]string{}, seen.Services...)
	m.touch(operator)
	return nil
}

// retire ends a registration. Whatever it was doing goes to someone else and
// its history goes with it: its record, its reviews, its profile. What it has
// earned and not yet been paid is in the tally, which this does not touch.
func (m *market) retire(operator *Operator) error {
	if err := m.giveUpJobs(operator); err != nil {
		return err
	}
	*operator = Operator{
		ID: operator.ID, Address: operator.Address, Registration: operator.Registration, Leaving: true,
		RewardAddress: operator.RewardAddress, Bond: operator.Bond, ServiceKey: operator.ServiceKey,
		MetadataHash: operator.MetadataHash, Services: operator.Services, Completed: map[string]uint64{},
		BeatDue: operator.BeatDue,
	}
	m.touch(operator)
	return m.arm(m.clock.Clock, timerPurge, fmt.Sprintf("%s/%d", operator.ID, operator.Registration))
}

// speaker finds the provider a transaction speaks for and checks that its
// service key signed it.
func (m *market) speaker(id string, from Signer) (*Operator, error) {
	operator, known := m.operators[id]
	if !known {
		return nil, fmt.Errorf("no provider %s has locked a bond on the asset layer", id)
	}
	if operator.Leaving {
		return nil, fmt.Errorf("provider %s has deregistered", id)
	}
	if from != Signer(ed25519Scheme+operator.ServiceKey) {
		return nil, fmt.Errorf("%s is not the service key of provider %s", from.Short(), id)
	}
	return operator, nil
}

func (m *market) publishProfile(from Signer, body PublishProfile) error {
	operator, err := m.speaker(body.Provider, from)
	if err != nil {
		return err
	}
	digest, err := ProfileHash(body.Profile)
	if err != nil {
		return err
	}
	if digest != operator.MetadataHash {
		return fmt.Errorf("the profile hashes to %s, but provider %s registered %s on the asset layer",
			digest, operator.ID, operator.MetadataHash)
	}
	profile := body.Profile
	operator.Profile = &profile
	m.touch(operator)
	return nil
}

// ---- Presence and penalties.

func (m *market) heartbeat(from Signer, body ProviderHeartbeat) error {
	operator, err := m.speaker(body.Provider, from)
	if err != nil {
		return err
	}
	if operator.Expelled {
		return fmt.Errorf("provider %s has been put out after %d strikes; it has to deregister and join again",
			operator.ID, operator.Strikes)
	}
	clock := m.clock.Clock
	m.touch(operator)
	if !operator.Online {
		operator.Online, operator.SignedOff, operator.SeenAt = true, false, clock
		if operator.Suspension > 0 {
			// Counted from its return, not from when it vanished: staying
			// away longer never shortens it.
			operator.SuspendedUntil = clock + operator.Suspension
		}
		if operator.BeatDue != 0 {
			return nil
		}
		operator.BeatDue = clock + m.rules.HeartbeatTimeoutMillis
		return m.arm(operator.BeatDue, timerBeat, operator.ID)
	}
	operator.CleanMillis += clock - operator.SeenAt
	operator.SeenAt = clock
	m.served(operator)
	if operator.Strikes > 0 && operator.CleanMillis >= m.rules.StrikeDecayMillis {
		operator.Strikes--
		operator.CleanMillis = 0
	}
	return nil
}

func (m *market) signOff(from Signer, body SignOff) error {
	operator, err := m.speaker(body.Provider, from)
	if err != nil {
		return err
	}
	if !operator.Online {
		return fmt.Errorf("provider %s is already offline", operator.ID)
	}
	m.served(operator)
	operator.Online, operator.SignedOff = false, true
	m.touch(operator)
	return nil
}

// served clears a suspension that has been sat out. One that has not stays,
// and starts again when the provider returns: signing off does not run it
// down any more than vanishing does.
func (m *market) served(operator *Operator) {
	if operator.Suspension > 0 && m.clock.Clock >= operator.SuspendedUntil {
		operator.Suspension = 0
	}
}

// lapse is a provider found silent without having signed off.
func (m *market) lapse(operator *Operator) error {
	operator.Online = false
	m.touch(operator)
	if m.clock.Clock >= operator.SuspendedUntil {
		m.strike(operator)
	}
	// Otherwise it vanished while sitting out a suspension. It is given no
	// second strike for that, but Suspension still stands, so it starts again
	// in full when the provider returns.
	return m.giveUpJobs(operator)
}

// strike is the whole of the penalty for going missing. It takes no tokens,
// because machines do fail; it takes work, which is what tokens come from:
//
//   - a suspension that doubles with every strike: 2, 4, 8, 16 hours;
//   - trust, which scales both how often the provider is picked and what each
//     completed request earns it, until the strike has worn off;
//   - at MaxStrikes, its place. It can only come back by deregistering, which
//     holds its bond for seven days, and starting again with no reputation.
func (m *market) strike(operator *Operator) {
	operator.Strikes++
	operator.CleanMillis, operator.Misses = 0, 0
	operator.Suspension = m.rules.SuspensionMillis << (operator.Strikes - 1)
	if operator.Strikes >= m.rules.MaxStrikes {
		operator.Expelled, operator.Online = true, false
	}
	if operator.Online {
		operator.SuspendedUntil = m.clock.Clock + operator.Suspension
	}
	m.touch(operator)
}

// ---- Work.

func clientOf(from Signer) (string, error) {
	if !strings.HasPrefix(string(from), evmScheme) {
		return "", errors.New("a client signs with the wallet its bandwidth is staked from")
	}
	return normalizeEVMAddress(strings.TrimPrefix(string(from), evmScheme))
}

// bandwidth is a client's units, from the stake this chain reads and from what
// its seats have sighted past that; see sighting.go.
func (m *market) bandwidth(client string) (uint64, error) {
	account, settled, err := m.state.Stake(client)
	if err != nil {
		return 0, err
	}
	sighting, sighted, err := getRecord[StakeSighting](m.state, sightingPrefix+client)
	if err != nil {
		return 0, err
	}
	head, err := m.state.Anchor()
	if err != nil {
		return 0, err
	}
	return clientUnits(account, settled, sighting, sighted, head.Height), nil
}

const dayMillis = int64(24 * 3600 * 1000)

func (m *market) request(id Hash, from Signer, body RequestService) error {
	client, err := clientOf(from)
	if err != nil {
		return err
	}
	term, known := m.rules.termFor(body.Service, body.Model)
	if !known {
		return fmt.Errorf("%s is not a registered service", body.Service)
	}
	units, err := m.bandwidth(client)
	if err != nil {
		return err
	}
	if units == 0 {
		return fmt.Errorf("%s has no bandwidth: it has staked nothing this chain has seen", client)
	}
	if err := m.inGoodStanding(client); err != nil {
		return err
	}
	if err := m.rules.openTo(client, units, body); err != nil {
		return err
	}
	if m.schedule.queues(m.now) {
		return m.takeTurn(id, client, units, term, body)
	}
	allowance, _, err := getRecord[Allowance](m.state, allowancePrefix+client)
	if err != nil {
		return err
	}
	if day := m.now / dayMillis; allowance.Day != day {
		allowance = Allowance{Day: day}
	}
	if limit := units * m.rules.DailyCostPerUnit; allowance.Used+term.Cost > limit {
		return fmt.Errorf("%s has spent %d of the %d its %d units of bandwidth buy a day, and %s costs %d",
			client, allowance.Used, limit, units, body.Service, term.Cost)
	}
	job := Job{
		ID: id, Client: client, Service: body.Service, Model: body.Model, InputHash: body.InputHash,
		Cost: term.Cost, Day: allowance.Day, RequestedAt: m.now, Tried: []string{},
	}
	operator := m.pick(job)
	if operator == nil {
		return fmt.Errorf("no provider can take a %s request now", body.Service)
	}
	allowance.Used += term.Cost
	if err := putRecord(m.state, allowancePrefix+client, allowance); err != nil {
		return err
	}
	return m.assign(&job, operator, term)
}

// drawsLater says whether requests wait a block for their draw; see pick.
func (s MarketSchedule) drawsLater(at int64) bool { return at >= s.DrawFrom }

// pick draws the provider a job goes to, in proportion to trust, out of those
// that can take it. Reviews and bonds play no part.
//
// The draw is settled by the request and by the votes that decided the block
// before, so every seat makes the same one. Those are votes on a block that
// already held the request, or held it being handed back: nobody could know
// them while the request could still be changed. Until MarketSchedule.DrawFrom
// a request was drawn in its own block, by the hash of the one before, and a
// client could try hashes until one led to the provider it wanted.
//
// That matters because an epoch's reward goes to whoever worked in it, and a
// provider can be its own client. Two more ways to choose are left open and
// not paid for: naming a model, which only one provider may list, and keeping
// the input from a provider until it hands the request on. The models in
// ServiceRules.Models are paid for. The seats put them there because the
// market's providers offer them, and take out one that only a single provider
// lists.
func (m *market) pick(job Job) *Operator {
	var able []*Operator
	total := uint64(0)
	for _, name := range m.names {
		operator := m.operators[name]
		if !operator.serves(m.rules, m.clock.Clock, job.Service, job.Model) || contains(job.Tried, name) {
			continue
		}
		able = append(able, operator)
		total += operator.trust(m.rules)
	}
	if total == 0 {
		return nil
	}
	chance := m.parent
	if m.schedule.drawsLater(m.now) {
		chance = m.commit
	}
	seed := append(append(append([]byte{}, chance[:]...), job.ID[:]...), byte(len(job.Tried)))
	digest := HashBytes(seed)
	draw := binary.BigEndian.Uint64(digest[:8]) % total
	for _, operator := range able {
		share := operator.trust(m.rules)
		if draw < share {
			return operator
		}
		draw -= share
	}
	return nil
}

func contains(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}

func (m *market) assign(job *Job, operator *Operator, term ServiceTerm) error {
	job.Status, job.Provider, job.Registration = JobAssigned, operator.ID, operator.Registration
	job.Deadline = m.clock.Clock + term.DeadlineMillis
	if m.rules.Challenges != nil {
		job.ServiceKey = operator.ServiceKey
	}
	operator.InFlight++
	m.touch(operator)
	if err := putRecord(m.state, openJobKey(operator.ID, job.ID), job.Deadline); err != nil {
		return err
	}
	if err := m.arm(job.Deadline, timerJob, job.ID.String()); err != nil {
		return err
	}
	return putRecord(m.state, jobKey(job.ID), job)
}

// release takes a job off the provider that has it.
func (m *market) release(job *Job, operator *Operator) error {
	if operator.InFlight > 0 {
		operator.InFlight--
	}
	m.touch(operator)
	if err := m.remove(openJobKey(operator.ID, job.ID)); err != nil {
		return err
	}
	return m.remove(timerKey(job.Deadline, timerJob, job.ID.String()))
}

// passOn gives a job its provider did not deliver to the next one, or fails it.
func (m *market) passOn(job *Job, operator *Operator) error {
	if err := m.release(job, operator); err != nil {
		return err
	}
	job.Tried = append(job.Tried, operator.ID)
	term, known := m.rules.termFor(job.Service, job.Model)
	if known && uint64(len(job.Tried)) < m.rules.Attempts {
		if m.schedule.queues(m.now) {
			if m.offered(*job) {
				return m.wait(job)
			}
		} else if next := m.pick(*job); next != nil {
			return m.assign(job, next, term)
		}
	}
	return m.fail(job)
}

// fail ends a request nobody delivered. The client gets back what it spent if
// any provider let it down, or none ever had room; if every one handed the
// request back, the fault is as likely the client's, and refunding it would
// let one wallet send providers empty requests all day for nothing.
func (m *market) fail(job *Job) error {
	job.Status, job.Provider, job.Registration, job.FinishedAt = JobFailed, "", 0, m.now
	if err := m.closeAccount(job, !job.Blocked && (len(job.Tried) == 0 || job.Declined < len(job.Tried))); err != nil {
		return err
	}
	return m.finish(job)
}

func (m *market) finish(job *Job) error {
	if err := putRecord(m.state, jobKey(job.ID), job); err != nil {
		return err
	}
	return m.state.scheduleExpiry(expireJob, job.ID.String())
}

// giveUpJobs passes on everything a provider has. A provider holds at most
// maxCapacity requests, which bounds this.
func (m *market) giveUpJobs(operator *Operator) error {
	prefix := openJobPrefix + operator.ID + "/"
	for _, entry := range m.state.store.WorkingEntries([]byte(prefix)) {
		job, found, err := getRecord[Job](m.state, jobPrefix+strings.TrimPrefix(string(entry.Key), prefix))
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%s names a job this chain does not have", entry.Key)
		}
		if err := m.passOn(&job, operator); err != nil {
			return err
		}
	}
	return nil
}

// held finds an open job and the provider that has it, for a transaction that
// provider's service key signed.
func (m *market) held(id Hash, from Signer) (Job, *Operator, error) {
	job, found, err := getRecord[Job](m.state, jobKey(id))
	if err != nil {
		return Job{}, nil, err
	}
	if !found {
		return Job{}, nil, fmt.Errorf("there is no request %s", id.Short())
	}
	if job.Status != JobAssigned {
		return Job{}, nil, fmt.Errorf("request %s is %s", id.Short(), job.Status)
	}
	operator, err := m.speaker(job.Provider, from)
	return job, operator, err
}

func (m *market) decline(from Signer, body DeclineService) error {
	job, operator, err := m.held(body.Request, from)
	if err != nil {
		return err
	}
	if body.Blocked {
		if !m.schedule.judges(m.now) {
			return errors.New("refused content is not counted yet")
		}
		return m.refuseContent(&job, operator)
	}
	job.Declined++
	if m.schedule.drawsLater(m.now) {
		// Nobody earns it now. What it took of the client's day stays taken,
		// or a client could ask again until its own provider is drawn first.
		job.Cost = 0
	}
	return m.passOn(&job, operator)
}

func (m *market) complete(from Signer, body CompleteService) error {
	job, operator, err := m.held(body.Request, from)
	if err != nil {
		return err
	}
	if err := m.release(&job, operator); err != nil {
		return err
	}
	job.Status, job.ResultHash, job.FinishedAt = JobCompleted, body.ResultHash, m.now
	operator.Misses = 0
	operator.Completed[job.Service]++
	term, _ := m.rules.termFor(job.Service, job.Model)
	if term.Tokens != nil && job.Units != 0 {
		earned, err := m.chargeTokens(&job, *term.Tokens, body.Usage)
		if err != nil {
			return err
		}
		service, _ := m.rules.term(job.Service)
		credits, err := m.credit(operator, job.Service, earned, service.Cost)
		if err != nil {
			return err
		}
		if m.rules.Challenges != nil {
			job.Credits = credits
		}
	} else if job.Usage = body.Usage; job.Cost != 0 {
		if _, err := m.credit(operator, job.Service, max(1, job.Times), 1); err != nil {
			return err
		}
	}
	if err := m.closeAccount(&job, false); err != nil {
		return err
	}
	return m.finish(&job)
}

// ---- Reviews.

func (m *market) review(from Signer, body ReviewService) error {
	client, err := clientOf(from)
	if err != nil {
		return err
	}
	job, found, err := getRecord[Job](m.state, jobKey(body.Request))
	if err != nil {
		return err
	}
	if err := reviewable(job, found, client, body.Request); err != nil {
		return err
	}
	operator := m.operators[job.Provider]
	if operator == nil || operator.Leaving || operator.Registration != job.Registration {
		return fmt.Errorf("provider %s has deregistered and has no record to add to", job.Provider)
	}
	units, err := m.bandwidth(client)
	if err != nil {
		return err
	}
	if units == 0 {
		return fmt.Errorf("%s has no bandwidth, so its review carries no weight", client)
	}
	key := reviewsOf(operator.ID, operator.Registration) + client
	reviews, known, err := getRecord[ClientReviews](m.state, key)
	if err != nil {
		return err
	}
	if !known {
		operator.Reviewers++
	}
	operator.ReviewWeight -= reviews.Units
	operator.ReviewScore -= reviews.score()
	reviews.Count++
	reviews.Sum += body.Score
	reviews.Units = units
	operator.ReviewWeight += reviews.Units
	operator.ReviewScore += reviews.score()
	m.touch(operator)
	if err := putRecord(m.state, key, reviews); err != nil {
		return err
	}
	job.Score = body.Score
	return putRecord(m.state, jobKey(job.ID), job)
}

// reviewable says whether a client may review a request.
func reviewable(job Job, found bool, client string, id Hash) error {
	switch {
	case !found:
		return fmt.Errorf("there is no request %s", id.Short())
	case job.Client != client:
		return fmt.Errorf("request %s was made by %s", id.Short(), job.Client)
	case job.Status != JobCompleted:
		return fmt.Errorf("request %s is %s; only completed work can be reviewed", id.Short(), job.Status)
	case job.Score != 0:
		return fmt.Errorf("request %s has been reviewed", id.Short())
	}
	return nil
}

// ---- Things that fall due.

func (m *market) arm(due int64, kind, id string) error {
	return m.state.store.Set([]byte(timerKey(due, kind, id)), []byte{1})
}

// fireTimers settles what has fallen due, oldest first. It runs after the
// block's transactions, so work completed in the block in which it was due
// is on time.
func (m *market) fireTimers() error {
	end := []byte(fmt.Sprintf("%s%020d", timerPrefix, m.clock.Clock+1))
	for _, entry := range m.state.store.WorkingRange([]byte(timerPrefix), end, maxTimersPerBlock) {
		if err := m.remove(string(entry.Key)); err != nil {
			return err
		}
		parts := strings.SplitN(strings.TrimPrefix(string(entry.Key), timerPrefix), "/", 3)
		if len(parts) != 3 {
			return fmt.Errorf("unreadable timer %s", entry.Key)
		}
		var err error
		switch parts[1] {
		case timerBeat:
			err = m.beatDue(parts[2])
		case timerJob:
			err = m.jobDue(parts[2])
		case timerWait:
			err = m.waitDue(parts[2])
		case timerPurge:
			err = m.purge(parts[2])
		case timerChallenge:
			err = m.challengeDue(parts[2])
		default:
			err = fmt.Errorf("unknown timer %s", entry.Key)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// beatDue looks at a provider's silence. A heartbeat does not move the timer,
// so it costs one small write; the timer finds out here how long ago the last
// one was, and is set again from there.
func (m *market) beatDue(id string) error {
	operator := m.operators[id]
	if operator == nil {
		return nil
	}
	operator.BeatDue = 0
	m.touch(operator)
	if !operator.Online {
		return nil
	}
	if due := operator.SeenAt + m.rules.HeartbeatTimeoutMillis; due > m.clock.Clock {
		operator.BeatDue = due
		return m.arm(due, timerBeat, id)
	}
	return m.lapse(operator)
}

func (m *market) jobDue(id string) error {
	job, found, err := getRecord[Job](m.state, jobPrefix+id)
	if err != nil {
		return err
	}
	// An earlier timer in this block may have moved the job already.
	if !found || job.Status != JobAssigned || job.Deadline > m.clock.Clock {
		return nil
	}
	operator := m.operators[job.Provider]
	if operator == nil {
		return fmt.Errorf("job %s is with a provider this chain does not have", id)
	}
	operator.Missed++
	operator.Misses++
	if err := m.passOn(&job, operator); err != nil {
		return err
	}
	if operator.Misses < m.rules.MissLimit {
		return nil
	}
	// Its heartbeats may say otherwise, but it is not serving.
	m.strike(operator)
	return m.giveUpJobs(operator)
}

// purge deletes a finished registration's reviews, a few at a time.
func (m *market) purge(id string) error {
	prefix := []byte(reviewPrefix + id + "/")
	end := append(append([]byte{}, prefix[:len(prefix)-1]...), '/'+1)
	entries := m.state.store.WorkingRange(prefix, end, maxTimersPerBlock)
	for _, entry := range entries {
		if err := m.remove(string(entry.Key)); err != nil {
			return err
		}
	}
	if len(entries) == maxTimersPerBlock {
		return m.arm(m.clock.Clock+1, timerPurge, id)
	}
	return nil
}

// ---- Rules.

// voteRules counts one seat's vote and installs the rules once seats holding
// a quorum have voted for the very same ones.
func (m *market) voteRules(from Signer, body VoteRules) error {
	won, err := seatVote(m.state, m.seats, from, ruleVotePrefix, body.Rules)
	if err != nil || !won {
		return err
	}
	if body.Rules.EpochMillis != m.rules.EpochMillis {
		// The open epoch ends at the next boundary of the new length.
		m.clock.EpochEnd = (m.now/body.Rules.EpochMillis + 1) * body.Rules.EpochMillis
	}
	m.rules = body.Rules
	return putRecord(m.state, marketRulesKey, m.rules)
}

// seatVote records a seat's vote for a proposal under a prefix and reports
// whether seats holding a quorum now want the same one, in which case the
// votes are cleared. A seat has one vote at a time; a later one replaces it.
func seatVote(state *State, seats *SeatSet, from Signer, prefix string, proposal any) (bool, error) {
	voter := seatOfSigner(from)
	if voter == "" || seats == nil || !seats.Has(voter) {
		return false, fmt.Errorf("%s holds no seat, and only seats vote", from.Short())
	}
	digest, err := HashOf(proposal)
	if err != nil {
		return false, err
	}
	if err := putRecord(state, prefix+string(voter), digest); err != nil {
		return false, err
	}
	power := uint64(0)
	entries := state.store.WorkingEntries([]byte(prefix))
	for _, entry := range entries {
		var vote Hash
		if err := json.Unmarshal(entry.Value, &vote); err != nil {
			return false, fmt.Errorf("decoding %s: %w", entry.Key, err)
		}
		if vote == digest {
			power += seats.Power(SeatID(strings.TrimPrefix(string(entry.Key), prefix)))
		}
	}
	if !seats.Reached(power) {
		return false, nil
	}
	for _, entry := range entries {
		if _, err := state.store.Remove(entry.Key); err != nil {
			return false, err
		}
	}
	return true, nil
}

// ProviderChanges is what an anchor carries from the provider registry: the
// present state of every provider changed since the last anchor that carried
// any. Like the stake events it is exhaustive, and every seat reads it for
// itself.
type ProviderChanges struct {
	// UpTo is how many of the registry's changes have now been read.
	UpTo      uint64              `json:"up_to"`
	Providers []l2.ProviderRecord `json:"providers"`
}

// maxProviderChanges bounds the changes one anchor carries; the rest follow
// in the next ones.
const maxProviderChanges = 64

// applyMarketTx applies the market's own transactions, and refuses the ones it
// replaced. Before the market opens none of them can be carried out.
func applyMarketTx(state *State, tx Tx, body TxBody) (error, bool) {
	m := state.market
	if m == nil {
		switch body.(type) {
		case *PublishProfile, *ProviderHeartbeat, *SignOff, *RequestService, *CompleteService, *DeclineService, *ReviewService, *VoteRules, *SightStake, *SightProviders, *SightPledges, *SightEpochs, *ChallengeService, *JudgeChallenge:
			return fmt.Errorf("%s: the service market is not open yet", body.Kind()), true
		}
		return nil, false
	}
	switch payload := body.(type) {
	case *PublishProfile:
		return m.publishProfile(tx.From, *payload), true
	case *ProviderHeartbeat:
		return m.heartbeat(tx.From, *payload), true
	case *SignOff:
		return m.signOff(tx.From, *payload), true
	case *RequestService:
		id, err := tx.TxHash()
		if err != nil {
			return err, true
		}
		return m.request(id, tx.From, *payload), true
	case *CompleteService:
		return m.complete(tx.From, *payload), true
	case *DeclineService:
		return m.decline(tx.From, *payload), true
	case *ReviewService:
		return m.review(tx.From, *payload), true
	case *VoteRules:
		return m.voteRules(tx.From, *payload), true
	case *SightStake:
		return m.sightStake(tx.From, *payload), true
	case *SightProviders:
		return m.sightProviders(tx.From, *payload), true
	case *SightPledges:
		return m.sightPledges(tx.From, *payload), true
	case *SightEpochs:
		return m.sightEpochs(tx.From, *payload), true
	case *ChallengeService:
		return m.challenge(tx.From, *payload), true
	case *JudgeChallenge:
		return m.judge(tx.From, *payload), true
	case *RequestCashout:
		// One seat asking used to be enough for all of them to sign, so any
		// one seat could have the vault pay anyone anything.
		won, err := seatVote(state, m.seats, tx.From, cashoutVotePrefix+payload.ID+"/", *payload)
		if err != nil || !won {
			return err, true
		}
		return nil, false
	}
	if retiredByMarket[body.Kind()] {
		return fmt.Errorf("%s is not accepted since the service market opened", body.Kind()), true
	}
	return nil, false
}
