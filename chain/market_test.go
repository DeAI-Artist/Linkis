package chain

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"strings"
	"testing"

	"github.com/P-HOW/linkis/chain/l2"
	"github.com/P-HOW/linkis/internal/merkle"
)

const (
	testRegistry    = "0x1111111111111111111111111111111111111111"
	testRootManager = "0x2222222222222222222222222222222222222222"
	hourMillis      = int64(3600 * 1000)
)

// marketChain runs real blocks through Apply with the market open, with the
// asset layer's side -- stake and the provider registry -- dictated by the
// test.
type marketChain struct {
	t       *testing.T
	state   *State
	genesis Genesis
	seats   []holder
	height  uint64
	time    int64
	parent  Hash
	nonces  map[Signer]uint64
	reg     uint64
	changes uint64
	last    []Tx
	// anchor, if set, is what the next block reads of the asset layer.
	anchor *Anchor
	// undrawn leaves requests as the block they are in leaves them. Otherwise
	// the block that draws them follows at once, as Node.checkWake has it.
	undrawn bool
}

func newMarketChain(t *testing.T, seats ...holder) *marketChain {
	t.Helper()
	genesis := testGenesis(t, seats...)
	genesis.Params.StateExpiry = &StateExpiry{RetentionMillis: DefaultRetention.Milliseconds()}
	genesis.Params.Market = &MarketSchedule{Registry: testRegistry, RootManager: testRootManager,
		DestinationChainID: 11155111, SourceNetworkID: 666, FirstEpoch: 3}
	// Tests step over whole days in one block, which is a standstill, and look
	// at the epoch that ended in it. resumes has the ten minutes' wait.
	genesis.Params.Market.ResumeFrom = genesis.Time + 10_000*dayMillis
	// Midnight, so that the hours a test runs through stay inside one day.
	genesis.Time = genesis.Time - genesis.Time%dayMillis
	return &marketChain{t: t, state: openState(t), genesis: genesis, seats: seats,
		time: genesis.Time, nonces: map[Signer]uint64{}}
}

func (c *marketChain) clients(stake map[string]uint64) *marketChain {
	for address, units := range stake {
		c.genesis.Stake = append(c.genesis.Stake, stakeOf(address, units, 9_841_756))
	}
	return c
}

// daily puts the chain before the line for service: a client may spend its
// bandwidth's worth a day, and is refused when no provider has room.
func (c *marketChain) daily() *marketChain {
	c.genesis.Params.Market.QueueFrom = c.genesis.Time + 1000*dayMillis
	return c
}

// resumes puts the chain under the rule that no epoch closes for ten minutes
// after a standstill; see sightEpochs.
func (c *marketChain) resumes() *marketChain {
	c.genesis.Params.Market.ResumeFrom = 0
	return c
}

func (h holder) pays(body TxBody) txItem {
	signer, _ := EVMSigner(h.address)
	return txItem{signer: signer, sign: SignWithEVMKey(h.evmKey), body: body}
}

// block moves time on and applies one block.
func (c *marketChain) block(step int64, changed []l2.ProviderRecord, items ...txItem) []bool {
	c.t.Helper()
	c.last = nil
	for _, item := range items {
		tx, err := NewTx(testChainID, item.signer, c.nonces[item.signer], item.body, item.sign)
		if err != nil {
			c.t.Fatalf("building %s: %v", item.body.Kind(), err)
		}
		c.nonces[item.signer]++
		c.last = append(c.last, tx)
	}
	c.height++
	c.time += step
	head := c.genesis.Anchor
	if c.height > 1 {
		var err error
		if head, err = c.state.Anchor(); err != nil {
			c.t.Fatal(err)
		}
	}
	anchor := stillAnchor(head)
	if c.anchor != nil {
		anchor, c.anchor = *c.anchor, nil
	}
	if len(changed) > 0 {
		c.changes += uint64(len(changed))
		anchor.Providers = &ProviderChanges{UpTo: c.changes, Providers: changed}
	}
	c.commit(anchor, c.last)
	results := make([]bool, 0, len(c.last))
	for _, tx := range c.last {
		digest, _ := tx.TxHash()
		result, found, err := c.state.Result(digest)
		if err != nil || !found {
			c.t.Fatalf("no result for %s: %v", tx.Kind, err)
		}
		results = append(results, result.OK)
	}
	if waits, err := undrawn(c.state, c.height); err != nil {
		c.t.Fatal(err)
	} else if waits && !c.undrawn {
		c.draw()
	}
	return results
}

// draw applies the empty block that follows one with requests in it.
func (c *marketChain) draw() {
	c.t.Helper()
	head, err := c.state.Anchor()
	if err != nil {
		c.t.Fatal(err)
	}
	c.height++
	c.commit(stillAnchor(head), nil)
}

// commit applies a block that carries the votes on the one before.
func (c *marketChain) commit(anchor Anchor, txs []Tx) {
	c.t.Helper()
	assembled := block(c.t, Header{Height: c.height, Parent: c.parent, Time: c.time}, txs, anchor)
	if c.height > 1 {
		assembled.LastCommit = &Commit{Height: c.height - 1, Block: c.parent}
		assembled.Header.LastCommit = MustHashOf(assembled.LastCommit)
	}
	if err := assembled.CheckBody(); err != nil {
		c.t.Fatal(err)
	}
	commitBlock(c.t, c.state, c.genesis, assembled)
	c.parent = assembled.Header.BlockHash()
}

func (c *marketChain) must(step int64, changed []l2.ProviderRecord, items ...txItem) {
	c.t.Helper()
	for index, ok := range c.block(step, changed, items...) {
		if !ok {
			c.t.Fatalf("%s was refused", items[index].body.Kind())
		}
	}
}

func (c *marketChain) refused(step int64, what string, items ...txItem) {
	c.t.Helper()
	for _, ok := range c.block(step, nil, items...) {
		if ok {
			c.t.Fatalf("%s was accepted", what)
		}
	}
}

func (c *marketChain) operator(id string) Operator {
	c.t.Helper()
	operator, found, err := getRecord[Operator](c.state, operatorPrefix+id)
	if err != nil || !found {
		c.t.Fatalf("provider %s: found=%v err=%v", id, found, err)
	}
	return operator
}

func (c *marketChain) status(id string) string {
	rules, _, _ := getRecord[ServiceRules](c.state, marketRulesKey)
	clock, _, _ := getRecord[marketClock](c.state, marketClockKey)
	return c.operator(id).Status(rules, clock.Clock)
}

func (c *marketChain) job(index int) Job {
	c.t.Helper()
	id, _ := c.last[index].TxHash()
	return c.jobByID(id)
}

func (c *marketChain) jobByID(id Hash) Job {
	c.t.Helper()
	job, found, err := getRecord[Job](c.state, jobKey(id))
	if err != nil || !found {
		c.t.Fatalf("job %s: found=%v err=%v", id.Short(), found, err)
	}
	return job
}

func testProfile(name string, capacity uint64) ProviderProfile {
	return ProviderProfile{Name: name, Endpoint: "https://" + name + ".example/serve", Models: []string{"echo-1"}, Capacity: capacity}
}

func (c *marketChain) record(id string, by holder, bond string, profile ProviderProfile, services ...string) l2.ProviderRecord {
	c.reg++
	digest, err := ProfileHash(profile)
	if err != nil {
		c.t.Fatal(err)
	}
	return l2.ProviderRecord{ID: id, Operator: by.address, Registration: c.reg, RewardAddress: by.address,
		Bond: bond, ServiceKey: "0x" + hexOf(by.pub), MetadataHash: digest.String(), Services: services}
}

const enoughBond = "5000000000000000000000"

// join brings a provider all the way to serving.
func (c *marketChain) join(id string, by holder, services ...string) l2.ProviderRecord {
	c.t.Helper()
	profile := testProfile(id, 8)
	record := c.record(id, by, enoughBond, profile, services...)
	if c.height == 0 {
		c.must(1000, nil)
	}
	c.must(1000, []l2.ProviderRecord{record}, by.submits(&PublishProfile{Provider: id, Profile: profile}),
		by.submits(&ProviderHeartbeat{Provider: id}))
	if got := c.status(id); got != "SERVING" {
		c.t.Fatalf("provider %s joined and is %s", id, got)
	}
	return record
}

func ask(service string) *RequestService {
	return &RequestService{Service: service, InputHash: HashBytes([]byte("hello"))}
}

func done(id Hash) *CompleteService {
	return &CompleteService{Request: id, ResultHash: HashBytes([]byte("world"))}
}

func TestMarketServesWhatIsAsked(t *testing.T) {
	seat, provider, client, stranger := newHolder(t), newHolder(t), newHolder(t), newHolder(t)
	c := newMarketChain(t, seat).clients(map[string]uint64{client.address: 11}).daily()
	c.join("alpha", provider, ServiceChat, ServiceImage)

	c.must(1000, nil, client.pays(ask(ServiceChat)), client.pays(ask(ServiceImage)))
	chat, image := c.job(0), c.job(1)
	if chat.Status != JobAssigned || chat.Provider != "alpha" || c.operator("alpha").InFlight != 2 {
		t.Fatalf("job %+v, provider %+v", chat, c.operator("alpha"))
	}
	c.refused(1000, "a video from a provider that does not offer it", client.pays(ask(ServiceVideo)))
	c.refused(1000, "a request from a wallet with no stake", stranger.pays(ask(ServiceChat)))
	c.refused(1000, "a completion by someone else", stranger.submits(done(chat.ID)))
	c.must(1000, nil, provider.submits(done(chat.ID)), provider.submits(done(image.ID)))
	if job := c.jobByID(chat.ID); job.Status != JobCompleted || job.ResultHash.IsZero() {
		t.Fatalf("completed job is %+v", job)
	}
	c.refused(1000, "a second completion", provider.submits(done(chat.ID)))
	operator := c.operator("alpha")
	if operator.InFlight != 0 || operator.Completed[ServiceChat] != 1 || operator.Completed[ServiceImage] != 1 {
		t.Fatalf("provider after two completions: %+v", operator)
	}
	// 11 units buy 110 a day; 11 are spent, so nine more images fit and a
	// tenth does not.
	for range 9 {
		c.must(1000, nil, client.pays(ask(ServiceImage)))
		c.must(1000, nil, provider.submits(done(c.job(0).ID)))
	}
	c.refused(1000, "a request past the day's allowance", client.pays(ask(ServiceImage)))
	c.must(1000, nil, client.pays(ask(ServiceChat)))
	c.must(1000, nil, provider.submits(done(c.job(0).ID)))
	if left := c.state.store.WorkingEntries([]byte(openJobPrefix)); len(left) != 0 {
		t.Fatalf("%d open jobs are left behind", len(left))
	}
}

func TestMarketTakesOnlyBondedProviders(t *testing.T) {
	seat, small, client := newHolder(t), newHolder(t), newHolder(t)
	c := newMarketChain(t, seat).clients(map[string]uint64{client.address: 10})
	c.must(1000, nil)
	profile := testProfile("small", 4)
	c.refused(1000, "a heartbeat without a bond", small.submits(&ProviderHeartbeat{Provider: "small"}))
	record := c.record("small", small, "4999999999999999999999", profile, ServiceChat)
	c.must(1000, []l2.ProviderRecord{record}, small.submits(&PublishProfile{Provider: "small", Profile: profile}),
		small.submits(&ProviderHeartbeat{Provider: "small"}))
	if got := c.status("small"); got != "UNDER_BONDED" {
		t.Fatalf("a provider one wei short is %s", got)
	}
	c.refused(1000, "a request with nobody bonded", client.pays(ask(ServiceChat)))
	other := profile
	other.Endpoint = "https://elsewhere.example/"
	c.refused(1000, "a profile the asset layer does not name", small.submits(&PublishProfile{Provider: "small", Profile: other}))
	record.Bond = enoughBond
	c.must(1000, []l2.ProviderRecord{record}, client.pays(ask(ServiceChat)))
	if c.job(0).Provider != "small" {
		t.Fatal("a topped-up provider got no work")
	}
}

// beats keeps providers alive for a stretch of time.
func (c *marketChain) beats(span int64, alive map[string]holder) {
	c.t.Helper()
	for passed := int64(0); passed < span; passed += 60_000 {
		var items []txItem
		for _, id := range sortedKeys(alive) {
			items = append(items, alive[id].submits(&ProviderHeartbeat{Provider: id}))
		}
		c.must(60_000, nil, items...)
	}
}

func TestMarketPunishesVanishingAndNotSigningOff(t *testing.T) {
	seat, a, b, client := newHolder(t), newHolder(t), newHolder(t), newHolder(t)
	c := newMarketChain(t, seat).clients(map[string]uint64{client.address: 1000}).daily()
	c.join("alpha", a, ServiceVideo)
	c.join("beta", b, ServiceVideo)

	// Requests reach both.
	held := map[string][]Hash{}
	for range 12 {
		c.must(1000, nil, client.pays(ask(ServiceVideo)))
		held[c.job(0).Provider] = append(held[c.job(0).Provider], c.job(0).ID)
	}
	if len(held["alpha"]) == 0 || len(held["beta"]) == 0 {
		t.Fatalf("twelve requests went %d to alpha and %d to beta", len(held["alpha"]), len(held["beta"]))
	}
	// Beta clears its work and says goodbye; alpha just stops.
	for _, id := range held["beta"] {
		c.must(1000, nil, b.submits(done(id)))
	}
	c.beats(120_000, map[string]holder{"beta": b})
	if got := c.status("alpha"); got != "SERVING" {
		t.Fatalf("alpha is %s two minutes after its last heartbeat", got)
	}
	c.beats(120_000, map[string]holder{"beta": b})
	alpha := c.operator("alpha")
	if c.status("alpha") != "OFFLINE" || alpha.Strikes != 1 || alpha.InFlight != 0 {
		t.Fatalf("alpha vanished and is %s: %+v", c.status("alpha"), alpha)
	}
	for _, id := range held["alpha"] {
		job := c.jobByID(id)
		if job.Provider != "beta" || job.Status != JobAssigned || !contains(job.Tried, "alpha") {
			t.Fatalf("work alpha dropped is %+v", job)
		}
		c.must(1000, nil, b.submits(done(id)))
	}
	c.must(1000, nil, b.submits(&SignOff{Provider: "beta"}))
	c.refused(1000, "a request with everyone offline", client.pays(ask(ServiceVideo)))
	for range 10 {
		c.block(60_000, nil)
	}
	if beta := c.operator("beta"); beta.Strikes != 0 || beta.Suspension != 0 {
		t.Fatalf("beta signed off and was punished: %+v", beta)
	}

	// Beta is back at once. Alpha sits out two hours, counted from its return.
	c.must(1000, nil, b.submits(&ProviderHeartbeat{Provider: "beta"}), a.submits(&ProviderHeartbeat{Provider: "alpha"}))
	if c.status("beta") != "SERVING" || c.status("alpha") != "SUSPENDED" {
		t.Fatalf("back online: beta %s, alpha %s", c.status("beta"), c.status("alpha"))
	}
	both := map[string]holder{"alpha": a, "beta": b}
	c.beats(hourMillis, both)
	for range 5 {
		c.must(1000, nil, client.pays(ask(ServiceVideo)))
		if got := c.job(0).Provider; got != "beta" {
			t.Fatalf("a request went to %s while alpha was suspended", got)
		}
		c.must(1000, nil, b.submits(done(c.job(0).ID)))
	}
	// Vanishing again now starts the two hours again and is no second strike.
	for range 5 {
		c.must(60_000, nil, b.submits(&ProviderHeartbeat{Provider: "beta"}))
	}
	if alpha := c.operator("alpha"); alpha.Online || alpha.Strikes != 1 {
		t.Fatalf("alpha vanished inside its suspension: %+v", alpha)
	}
	c.must(1000, nil, a.submits(&ProviderHeartbeat{Provider: "alpha"}))
	c.beats(2*hourMillis-120_000, both)
	if c.status("alpha") != "SUSPENDED" {
		t.Fatalf("alpha is %s before its two hours are up", c.status("alpha"))
	}
	c.beats(240_000, both)
	if c.status("alpha") != "SERVING" {
		t.Fatalf("alpha is %s after its two hours", c.status("alpha"))
	}
	// Its credit is worth less until the strike wears off.
	c.must(1000, nil, b.submits(&SignOff{Provider: "beta"}), client.pays(ask(ServiceVideo)))
	c.must(1000, nil, a.submits(done(c.job(1).ID)))
	tally, _, _ := getRecord[providerTally](c.state, fmt.Sprintf("%salpha/%020d", workTallyPrefix, 1))
	if tally.Credits[ServiceVideo] != 80 {
		t.Fatalf("one completion at one strike earned %d credits", tally.Credits[ServiceVideo])
	}
}

func TestMarketDoublesAndThenPutsOut(t *testing.T) {
	seat, a := newHolder(t), newHolder(t)
	c := newMarketChain(t, seat)
	record := c.join("alpha", a, ServiceChat)
	for strike := uint64(1); strike <= 5; strike++ {
		for range 5 {
			c.block(60_000, nil)
		}
		operator := c.operator("alpha")
		if operator.Strikes != strike || operator.Suspension != 2*hourMillis<<(strike-1) {
			t.Fatalf("strike %d: %+v", strike, operator)
		}
		if strike == 5 {
			break
		}
		c.beats(operator.Suspension+120_000, map[string]holder{"alpha": a})
		if got := c.status("alpha"); got != "SERVING" {
			t.Fatalf("alpha is %s after sitting out strike %d", got, strike)
		}
	}
	if got := c.status("alpha"); got != "EXPELLED" {
		t.Fatalf("alpha is %s after five strikes", got)
	}
	c.refused(1000, "a heartbeat after being put out", a.submits(&ProviderHeartbeat{Provider: "alpha"}))
	// Leaving and joining again is the only way back.
	record.Leaving = true
	c.must(1000, []l2.ProviderRecord{record})
	c.join("alpha", a, ServiceChat)
	if operator := c.operator("alpha"); operator.Strikes != 0 {
		t.Fatalf("a new registration starts with %d strikes", operator.Strikes)
	}
}

func TestMarketForgivesAStrikeAfterACleanWeek(t *testing.T) {
	seat, a := newHolder(t), newHolder(t)
	c := newMarketChain(t, seat)
	c.join("alpha", a, ServiceChat)
	for range 5 {
		c.block(60_000, nil)
	}
	c.beats(6*dayMillis, map[string]holder{"alpha": a})
	if got := c.operator("alpha").Strikes; got != 1 {
		t.Fatalf("alpha has %d strikes after six days", got)
	}
	c.beats(dayMillis+120_000, map[string]holder{"alpha": a})
	if got := c.operator("alpha").Strikes; got != 0 {
		t.Fatalf("alpha has %d strikes after a clean week", got)
	}
}

func TestMarketDoesNotBlameProvidersForTheChainStopping(t *testing.T) {
	seat, a, client := newHolder(t), newHolder(t), newHolder(t)
	c := newMarketChain(t, seat).clients(map[string]uint64{client.address: 10})
	c.join("alpha", a, ServiceChat)
	c.must(1000, nil, client.pays(ask(ServiceChat)))
	job := c.job(0)
	c.block(3*dayMillis, nil)
	if got := c.operator("alpha"); !got.Online || got.Strikes != 0 {
		t.Fatalf("the chain stood still for three days and alpha is %+v", got)
	}
	c.must(1000, nil, a.submits(done(job.ID)))
}

// Work in hand when the chain stops is still in hand when it comes back.
func TestMarketHoldsDeadlinesAcrossAStandstill(t *testing.T) {
	seat, a, client := newHolder(t), newHolder(t), newHolder(t)
	c := newMarketChain(t, seat).clients(map[string]uint64{client.address: 10})
	c.join("alpha", a, ServiceChat)
	var jobs []Hash
	for range 3 {
		c.must(1000, nil, client.pays(ask(ServiceChat)))
		jobs = append(jobs, c.job(0).ID)
	}
	c.block(80_000, nil)
	// Twice over: the chain comes back, makes a block, and stops again.
	c.block(210_000, nil)
	c.block(6_000, nil)
	c.block(400_000, nil)
	c.block(50_000, nil)
	for _, id := range jobs {
		if got := c.jobByID(id); got.Status != JobAssigned {
			t.Fatalf("work in hand when the chain stopped is %+v", got)
		}
	}
	c.must(1000, nil, a.submits(done(jobs[0])))
	// The minute's grace is over; what was left of the deadline now runs out.
	c.block(9_000, nil)
	c.block(30_000, nil)
	if got := c.jobByID(jobs[1]); got.Status != JobAssigned {
		t.Fatalf("the deadline did not keep what was left of it: %+v", got)
	}
	c.block(15_000, nil)
	if got := c.jobByID(jobs[1]); got.Status != JobFailed {
		t.Fatalf("a standstill excused work for good: %+v", got)
	}
	c.block(80_000, nil)
	if got := c.operator("alpha"); got.Online || got.Strikes != 1 {
		t.Fatalf("alpha has been silent since the chain came back and is %+v", got)
	}
}

// Blocks from before the rule replay as they ran.
func TestStandstillRuleIsScheduled(t *testing.T) {
	old := marketClock{BlockTime: 1000}
	old.advance(501_000, 501_001)
	if want := (marketClock{BlockTime: 501_000, Clock: maxClockStep}); old != want {
		t.Fatalf("before the rule: %+v", old)
	}
	held := marketClock{BlockTime: 1000}
	held.advance(501_000, 501_000)
	if want := (marketClock{BlockTime: 501_000, Hold: resumeMillis}); held != want {
		t.Fatalf("from the rule on: %+v", held)
	}
}

func TestMarketTreatsMissedWorkAsAbsence(t *testing.T) {
	seat, a, client := newHolder(t), newHolder(t), newHolder(t)
	c := newMarketChain(t, seat).clients(map[string]uint64{client.address: 10})
	c.join("alpha", a, ServiceChat)
	before := func() Allowance {
		allowance, _, _ := getRecord[Allowance](c.state, allowancePrefix+client.address)
		return allowance
	}
	for miss := uint64(1); miss <= 3; miss++ {
		c.must(1000, nil, client.pays(ask(ServiceChat)))
		job := c.job(0)
		c.beats(180_000, map[string]holder{"alpha": a})
		if got := c.jobByID(job.ID); got.Status != JobFailed {
			t.Fatalf("a missed job with nobody left to take it is %+v", got)
		}
		if used := before().Used; used != 0 {
			t.Fatalf("a failed request cost its client %d", used)
		}
	}
	if got := c.operator("alpha"); got.Strikes != 1 || c.status("alpha") != "SUSPENDED" {
		t.Fatalf("after three missed deadlines alpha is %s: %+v", c.status("alpha"), got)
	}
}

func TestMarketLetsAProviderHandWorkBack(t *testing.T) {
	seat, a, b, client := newHolder(t), newHolder(t), newHolder(t), newHolder(t)
	c := newMarketChain(t, seat).clients(map[string]uint64{client.address: 10})
	c.join("alpha", a, ServiceChat)
	c.join("beta", b, ServiceChat)
	providers := map[string]holder{"alpha": a, "beta": b}
	for range 4 {
		c.must(1000, nil, client.pays(ask(ServiceChat)))
		id := c.job(0).ID
		first := c.job(0).Provider
		c.must(1000, nil, providers[first].submits(&DeclineService{Request: id}))
		second := c.jobByID(id)
		if second.Provider == first || second.Status != JobAssigned {
			t.Fatalf("a declined job is %+v", second)
		}
		c.refused(1000, "declining someone else's job", providers[first].submits(&DeclineService{Request: id}))
		c.must(1000, nil, providers[second.Provider].submits(&DeclineService{Request: id}))
		if got := c.jobByID(id); got.Status != JobFailed {
			t.Fatalf("a job everyone declined is %+v", got)
		}
	}
	for id := range providers {
		if got := c.operator(id); got.Strikes != 0 || got.Misses != 0 || got.Missed != 0 {
			t.Fatalf("%s was punished for handing work back: %+v", id, got)
		}
	}
	allowance, _, _ := getRecord[Allowance](c.state, allowancePrefix+client.address)
	if allowance.Spent[ServiceChat] != 4 {
		t.Fatalf("four requests nobody could serve cost their client %d", allowance.Spent[ServiceChat])
	}
}

func TestMarketWeighsReviewsByBandwidthAndForgetsThemOnLeaving(t *testing.T) {
	seat, a, whale, minnow := newHolder(t), newHolder(t), newHolder(t), newHolder(t)
	c := newMarketChain(t, seat).clients(map[string]uint64{whale.address: 900, minnow.address: 100})
	record := c.join("alpha", a, ServiceChat)
	review := func(by holder, score uint64) {
		c.must(1000, nil, by.pays(ask(ServiceChat)))
		id := c.job(0).ID
		c.refused(1000, "a review before the work is done", by.pays(&ReviewService{Request: id, Score: score}))
		c.must(1000, nil, a.submits(done(id)))
		c.must(1000, nil, by.pays(&ReviewService{Request: id, Score: score}))
		c.refused(1000, "a second review", by.pays(&ReviewService{Request: id, Score: score}))
	}
	credits := func() uint64 {
		tally, _, _ := getRecord[providerTally](c.state, fmt.Sprintf("%salpha/%020d", workTallyPrefix, 1))
		return tally.Credits[ServiceChat]
	}
	review(whale, 5)
	first := credits()
	review(minnow, 1)
	if credits() != 2*first {
		t.Fatal("a bad review changed what the work earned")
	}
	if got := c.operator("alpha").Rating(); got != 4600 {
		t.Fatalf("5 with nine tenths of the weight and 1 with one make %d", got)
	}
	// A client counts once however often it reviews: by its average.
	review(minnow, 3)
	if got := c.operator("alpha"); got.Rating() != 4700 || got.Reviewers != 2 {
		t.Fatalf("after a second review by the same client: %d from %d", got.Rating(), got.Reviewers)
	}
	c.must(1000, nil, whale.pays(ask(ServiceChat)))
	open := c.job(0).ID
	record.Leaving = true
	c.must(1000, []l2.ProviderRecord{record})
	got := c.operator("alpha")
	if c.status("alpha") != "DEREGISTERED" || got.ReviewWeight != 0 || len(got.Completed) != 0 || got.Profile != nil {
		t.Fatalf("alpha left and keeps %+v", got)
	}
	if left := c.state.store.WorkingEntries([]byte(reviewPrefix)); len(left) != 0 {
		t.Fatalf("%d reviews outlive the registration", len(left))
	}
	if c.jobByID(open).Status != JobFailed {
		t.Fatalf("work a departed provider held is %+v", c.jobByID(open))
	}
	if credits() != 3*first {
		t.Fatal("leaving took away what was already earned")
	}
	c.refused(1000, "a heartbeat after leaving", a.submits(&ProviderHeartbeat{Provider: "alpha"}))
}

func TestMarketSettlesAnEpoch(t *testing.T) {
	big1, small := newHolder(t), newHolder(t) // 30 and 25 units of stake
	a, b, client := newHolder(t), newHolder(t), newHolder(t)
	c := newMarketChain(t, big1, small).clients(map[string]uint64{client.address: 1000})
	c.join("alpha", a, ServiceChat, ServiceImage)
	c.join("beta", b, ServiceVideo)
	for _, work := range []struct {
		service string
		by      holder
	}{{ServiceChat, a}, {ServiceImage, a}, {ServiceVideo, b}, {ServiceChat, a}} {
		c.must(1000, nil, client.pays(ask(work.service)))
		c.must(1000, nil, work.by.submits(done(c.job(0).ID)))
	}
	c.must(1000, nil, a.submits(&SignOff{Provider: "alpha"}), b.submits(&SignOff{Provider: "beta"}))
	clock, _, _ := getRecord[marketClock](c.state, marketClockKey)
	if clock.Epoch != 3 || clock.EpochEnd-clock.EpochStart != dayMillis {
		t.Fatalf("the open epoch is %+v", clock)
	}
	c.must(clock.EpochEnd-c.time-1, nil)
	if _, found, _ := getRecord[EpochRecord](c.state, epochKey(3)); found {
		t.Fatal("the epoch closed a millisecond early")
	}
	c.must(1, nil)
	epoch, found, err := getRecord[EpochRecord](c.state, epochKey(3))
	if err != nil || !found {
		t.Fatalf("epoch 3: found=%v err=%v", found, err)
	}
	if epoch.Credits[ServiceChat] != 200 || epoch.Credits[ServiceImage] != 100 || epoch.Credits[ServiceVideo] != 100 || epoch.Claims != 4 {
		t.Fatalf("epoch %+v", epoch)
	}
	claims, err := epochClaims(c.state.Store(), 3)
	if err != nil || len(claims) != epoch.Claims {
		t.Fatalf("%d claims of %d, %v", len(claims), epoch.Claims, err)
	}
	// The contract builds the root again from the claims, in this order.
	leaves, shares := make([][]byte, len(claims)), map[string]*big.Int{}
	for index, claim := range claims {
		if leaves[index], err = c.genesis.market().leaf(3, claim); err != nil {
			t.Fatal(err)
		}
		if claim.Kind == ClaimCoordinator {
			facts, _ := hex.DecodeString(strings.TrimPrefix(claim.Facts, "0x"))
			shares[claim.Recipient] = new(big.Int).SetBytes(facts[len(facts)-32:])
		}
	}
	if tree, err := merkle.New(leaves); err != nil || string(tree.Root()) != string(epoch.Root[:]) {
		t.Fatalf("the claims of epoch 3 do not make its root: %v", err)
	}
	// The last service is video: 100 credits, split 30 to 25.
	for address, units := range map[string]int64{big1.address: 30, small.address: 25} {
		want := new(big.Int).Mul(big.NewInt(100*units), shareUnit)
		if want.Quo(want, big.NewInt(55)); shares[address] == nil || shares[address].Cmp(want) != 0 {
			t.Fatalf("the seat with %d units has %v of the video work, want %s", units, shares[address], want)
		}
	}
	publication, found, err := getRecord[RootPublication](c.state, PublicationKey(3))
	if err != nil || !found {
		t.Fatalf("publication: %v", err)
	}
	totals, _ := hex.DecodeString(strings.TrimPrefix(publication.Totals, "0x"))
	if string(Keccak256(totals)) != string(publication.BatchID[:]) || publication.Root != epoch.Root ||
		publication.EpochEnd != uint64(clock.EpochEnd/1000) || publication.MessageHash.IsZero() {
		t.Fatalf("publication %+v", publication)
	}
	// Every seat signs it and it becomes claimable, as any publication does.
	for _, seat := range []holder{big1, small} {
		signature, err := SignEVMDigest(publication.MessageHash[:], seat.evmKey)
		if err != nil {
			t.Fatal(err)
		}
		c.must(1000, nil, seat.submits(&SignRootPublication{Epoch: 3, Seat: seat.seat("").ID(), Signature: signature}))
	}
	// A quiet day publishes nothing and uses no number.
	c.must(2*dayMillis, nil)
	clock, _, _ = getRecord[marketClock](c.state, marketClockKey)
	if _, found, _ := getRecord[EpochRecord](c.state, epochKey(4)); found || clock.Epoch != 4 {
		t.Fatalf("after a quiet day the clock is %+v", clock)
	}
}

// What a node says about an epoch is enough for anybody to settle it, and what
// it says about an address is where to look for its rewards.
func TestANodeHandsOutTheCallThatSettlesAnEpoch(t *testing.T) {
	seat, a, client := newHolder(t), newHolder(t), newHolder(t)
	c, _, servers := textNodes(t, seat)
	c.clients(map[string]uint64{client.address: 1000}).join("alpha", a, ServiceChat)
	says := func(path string, answer any) int {
		response, err := http.Get(servers[0].URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if err := json.NewDecoder(response.Body).Decode(answer); err != nil {
			t.Fatal(err)
		}
		return response.StatusCode
	}
	c.must(1000, nil, client.pays(ask(ServiceChat)))
	c.must(1000, nil, a.submits(done(c.job(0).ID)))
	var held struct {
		Accounts []RewardAccount   `json:"accounts"`
		Open     map[string]uint64 `json:"open_credits"`
	}
	operator := c.operator("alpha")
	if code := says("/rewards?address="+operator.RewardAddress, &held); code != http.StatusOK || held.Open[ServiceChat] != 100 || len(held.Accounts) != 2 ||
		held.Accounts[0].Account != "0x"+strings.Repeat("0", 24)+operator.RewardAddress[2:] || held.Accounts[1] != providerRewardAccount("alpha", operator.Registration) {
		t.Fatalf("%d %+v", code, held)
	}
	// ProviderRegistry.rewardAccountOf("alpha", 7), as ethers has it.
	if account := providerRewardAccount("alpha", 7).Account; account != "0xa2e548089918f1d4476b8eb5c6c88025ee2e448f0baf56509170cb48a4088eba" {
		t.Fatalf("the account of alpha is %s", account)
	}
	c.must(1000, nil, a.submits(&SignOff{Provider: "alpha"}))
	clock, _, _ := getRecord[marketClock](c.state, marketClockKey)
	c.must(clock.EpochEnd-c.time, nil)
	var epoch struct {
		Error    string        `json:"error"`
		Root     Hash          `json:"root"`
		Approved bool          `json:"approved"`
		Claims   []RewardClaim `json:"claims"`
		Calldata string        `json:"calldata"`
	}
	if code := says("/claims?epoch=3", &epoch); code != http.StatusOK || epoch.Approved || epoch.Calldata != "" || len(epoch.Claims) != 2 {
		t.Fatalf("%d %+v", code, epoch)
	}
	publication, _, _ := getRecord[RootPublication](c.state, PublicationKey(3))
	signature, err := SignEVMDigest(publication.MessageHash[:], seat.evmKey)
	if err != nil {
		t.Fatal(err)
	}
	head, err := c.state.Anchor()
	if err != nil {
		t.Fatal(err)
	}
	anchor := stillAnchor(head)
	anchor.StakeTotal, anchor.StakeTotalKnown = 1, true
	c.anchor = &anchor
	c.must(1000, nil, seat.submits(&SignRootPublication{Epoch: 3, Seat: seat.seat("").ID(), Signature: signature}))
	says("/claims?epoch=3", &epoch)
	publication, _, _ = getRecord[RootPublication](c.state, PublicationKey(3))
	call, err := publication.Call(epoch.Claims)
	if err != nil || !epoch.Approved || epoch.Root != publication.Root || epoch.Calldata != "0x"+hex.EncodeToString(call) || len(call) < 4 {
		t.Fatalf("%v %+v", err, epoch)
	}
	for path, want := range map[string]int{"/claims?epoch=4": http.StatusNotFound, "/claims": http.StatusBadRequest, "/rewards?address=0x12": http.StatusBadRequest} {
		if code := says(path, &epoch); code != want || epoch.Error == "" {
			t.Fatalf("%s: %d %q", path, code, epoch.Error)
		}
	}
}

// Epochs join up: days nobody worked in belong to the first epoch with work
// after them, and the one after that starts where it ended.
func TestQuietDaysGoToTheNextEpochWithWork(t *testing.T) {
	seat, a, client := newHolder(t), newHolder(t), newHolder(t)
	c := newMarketChain(t, seat).clients(map[string]uint64{client.address: 1000})
	c.join("alpha", a, ServiceChat, ServiceImage)
	opened := c.genesis.Time
	at := func() marketClock {
		clock, _, _ := getRecord[marketClock](c.state, marketClockKey)
		return clock
	}
	c.must(1000, nil, a.submits(&SignOff{Provider: "alpha"}))
	for day := int64(1); day <= 5; day++ {
		c.must(at().EpochEnd-c.time, nil)
		if clock := at(); clock.Epoch != 3 || clock.EpochStart != opened || clock.EpochEnd != opened+(day+1)*dayMillis {
			t.Fatalf("after %d quiet days the clock is %+v", day, clock)
		}
	}
	work := func(service string) {
		c.must(1000, nil, a.submits(&ProviderHeartbeat{Provider: "alpha"}))
		c.must(1000, nil, client.pays(ask(service)))
		c.must(1000, nil, a.submits(done(c.job(0).ID)))
		c.must(1000, nil, a.submits(&SignOff{Provider: "alpha"}))
	}
	// One provision on the sixth day, by a provider with one strike.
	operator := c.operator("alpha")
	operator.Strikes = 1
	if err := putRecord(c.state, operatorPrefix+"alpha", operator); err != nil {
		t.Fatal(err)
	}
	work(ServiceChat)
	c.must(at().EpochEnd-c.time, nil)
	first, found, _ := getRecord[EpochRecord](c.state, epochKey(3))
	if !found || first.Start != opened || first.End != opened+6*dayMillis || first.Credits[ServiceChat] != 80 || first.Full[ServiceChat] != 100 {
		t.Fatalf("the first epoch with work is %+v", first)
	}
	publication, _, _ := getRecord[RootPublication](c.state, PublicationKey(3))
	want := encodeQuantities(nil, []string{ServiceChat}, []*big.Int{big.NewInt(80)}, []*big.Int{big.NewInt(100)})
	if publication.EpochStart != uint64(opened/1000) || publication.EpochEnd != uint64(first.End/1000) || publication.Totals != "0x"+hex.EncodeToString(want) {
		t.Fatalf("publication %+v", publication)
	}
	// The chain itself stops for three days. Whatever it slept through is in
	// the next epoch too.
	c.must(3*dayMillis+5000, nil)
	work(ServiceImage)
	c.must(at().EpochEnd-c.time, nil)
	second, found, _ := getRecord[EpochRecord](c.state, epochKey(4))
	if !found || second.Start != first.End || second.End != first.End+4*dayMillis {
		t.Fatalf("the second epoch is %+v after %+v", second, first)
	}
	if clock := at(); clock.Epoch != 5 || clock.EpochStart != second.End {
		t.Fatalf("the clock is %+v", clock)
	}
}

// Before its time the rule changes nothing a running chain has decided.
func TestRolloverRuleIsScheduled(t *testing.T) {
	seat, a, client := newHolder(t), newHolder(t), newHolder(t)
	c := newMarketChain(t, seat).clients(map[string]uint64{client.address: 1000})
	starts := c.genesis.Time + dayMillis + dayMillis/2
	c.genesis.Params.Market.RolloverFrom = starts
	c.join("alpha", a, ServiceChat)
	chat := func() {
		c.must(1000, nil, a.submits(&ProviderHeartbeat{Provider: "alpha"}))
		c.must(1000, nil, client.pays(ask(ServiceChat)))
		c.must(1000, nil, a.submits(done(c.job(0).ID)))
		c.must(1000, nil, a.submits(&SignOff{Provider: "alpha"}))
	}
	clock, _, _ := getRecord[marketClock](c.state, marketClockKey)
	c.must(clock.EpochEnd-c.time, nil)
	if clock, _, _ = getRecord[marketClock](c.state, marketClockKey); clock.EpochStart != c.genesis.Time+dayMillis {
		t.Fatalf("before the rule a quiet day is dropped, but the clock is %+v", clock)
	}
	chat()
	if entry, _, _ := getRecord[providerTally](c.state, fmt.Sprintf("%salpha/%020d", workTallyPrefix, c.reg)); entry.Full != nil {
		t.Fatalf("the tally %+v has a field the rule brings", entry)
	}
	c.must(starts-c.time, nil)
	chat()
	c.must(clock.EpochEnd-c.time, nil)
	epoch, found, _ := getRecord[EpochRecord](c.state, epochKey(3))
	// Only the second chat has a full figure, which cannot be less than what
	// was earned.
	if !found || epoch.Credits[ServiceChat] != 200 || epoch.Full[ServiceChat] != 200 {
		t.Fatalf("the epoch the rule started in is %+v", epoch)
	}
}

func TestMarketRulesAndCashoutsNeedAQuorumOfStake(t *testing.T) {
	a, b, other := newHolder(t), newHolder(t), newHolder(t) // 30, 25 and 20 of 75
	c := newMarketChain(t, a, b, other)
	c.must(1000, nil)
	rules := defaultServiceRules()
	rules.EpochMillis = 600_000
	c.must(1000, nil, a.submits(&VoteRules{Rules: rules}), other.submits(&VoteRules{Rules: rules}))
	if held, _, _ := getRecord[ServiceRules](c.state, marketRulesKey); held.EpochMillis != dayMillis {
		t.Fatal("two thirds of the power is not more than two thirds")
	}
	slower := rules
	slower.EpochMillis = 1_200_000
	c.must(1000, nil, b.submits(&VoteRules{Rules: slower}))
	if held, _, _ := getRecord[ServiceRules](c.state, marketRulesKey); held.EpochMillis != dayMillis {
		t.Fatal("votes for different rules were added up")
	}
	c.must(1000, nil, b.submits(&VoteRules{Rules: rules}))
	held, _, _ := getRecord[ServiceRules](c.state, marketRulesKey)
	clock, _, _ := getRecord[marketClock](c.state, marketClockKey)
	if held.EpochMillis != 600_000 || clock.EpochEnd-c.time > 600_000 || clock.EpochEnd <= c.time {
		t.Fatalf("the rules won and the epoch is %+v at %d", clock, c.time)
	}
	outsider := newHolder(t)
	c.refused(1000, "a vote without a seat", outsider.submits(&VoteRules{Rules: rules}))

	cashout := testCashout(t, a.address)
	c.must(1000, nil, a.submits(cashout), other.submits(cashout))
	if _, found, _ := getRecord[Cashout](c.state, CashoutKey(cashout.ID)); found {
		t.Fatal("a cashout was admitted without a quorum")
	}
	c.must(1000, nil, b.submits(cashout))
	if _, found, _ := getRecord[Cashout](c.state, CashoutKey(cashout.ID)); !found {
		t.Fatal("a cashout every seat asked for was not admitted")
	}
	c.refused(1000, "a kind the market replaced", a.submits(&SetService{ID: "x", SchemaVersion: "1", SchemaHash: HashBytes([]byte("x")), Active: true}))
}

func TestMarketOpensOnScheduleOnARunningChain(t *testing.T) {
	seat, provider := newHolder(t), newHolder(t)
	c := newMarketChain(t, seat)
	schedule := *c.genesis.Params.Market
	c.genesis.Params.Market = nil
	schedule.From = c.time + 10_000
	before := scheduledMarkets
	scheduledMarkets = append(before[:0:0], struct {
		chainID     string
		genesisTime int64
		schedule    MarketSchedule
	}{testChainID, c.genesis.Time, schedule})
	t.Cleanup(func() { scheduledMarkets = before })

	c.refused(1000, "a heartbeat before the market opens", provider.submits(&ProviderHeartbeat{Provider: "alpha"}))
	if head, _ := c.state.Anchor(); head.ProviderRegistry != "" {
		t.Fatal("the registry is read before the market opens")
	}
	c.must(8_999, nil)
	if _, open, _ := getRecord[marketClock](c.state, marketClockKey); open {
		t.Fatal("the market opened early")
	}
	c.must(1, nil)
	head, _ := c.state.Anchor()
	rules, open, _ := getRecord[ServiceRules](c.state, marketRulesKey)
	if !open || head.ProviderRegistry != testRegistry || len(rules.Services) != 3 || rules.Services[0].ID != ServiceChat {
		t.Fatalf("the market opened with head %+v and rules %+v", head, rules)
	}
	c.join("alpha", provider, ServiceChat)
}

func testCashout(t *testing.T, recipient string) *RequestCashout {
	t.Helper()
	return &RequestCashout{
		ID: "01K0CASHOUT00000000000009", AccountID: "01K0ACCOUNT00000000000009",
		Recipient: recipient, Amount: "1000000000000000000", Nonce: 9,
		ProtocolVersion: "1", SourceNetworkID: 666, DestinationChainID: 11155111,
		DestinationContract: testRootManager, Expiry: 1_900_000_000_000,
	}
}

// The vectors here and in l2/providers_test.go were produced with ethers.
func TestClaimEncodingMatchesTheContracts(t *testing.T) {
	schedule := MarketSchedule{RootManager: testRootManager, DestinationChainID: 11155111, SourceNetworkID: 666}
	name := bytes32Text("alpha")
	facts := encodeQuantities(name[:], []string{"chat", "image"}, []*big.Int{big.NewInt(200), big.NewInt(100)})
	const want = "616c706861000000000000000000000000000000000000000000000000000000" +
		"0000000000000000000000000000000000000000000000000000000000000060" +
		"00000000000000000000000000000000000000000000000000000000000000c0" +
		"0000000000000000000000000000000000000000000000000000000000000002" +
		"6368617400000000000000000000000000000000000000000000000000000000" +
		"696d616765000000000000000000000000000000000000000000000000000000" +
		"0000000000000000000000000000000000000000000000000000000000000002" +
		"00000000000000000000000000000000000000000000000000000000000000c8" +
		"0000000000000000000000000000000000000000000000000000000000000064"
	if got := hex.EncodeToString(facts); got != want {
		t.Fatalf("facts encode as\n%s", got)
	}
	totals := encodeQuantities(nil, []string{"chat", "image"}, []*big.Int{big.NewInt(180), big.NewInt(100)}, []*big.Int{big.NewInt(200), big.NewInt(100)})
	if got := hex.EncodeToString(Keccak256(totals)); got != "619d4ff4c80e738a5d8a58c68f0cc4f8b2967edcf4d52862a5228972656b842b" {
		t.Fatalf("totals hash to %s", got)
	}
	leaf, err := schedule.leaf(3, RewardClaim{Kind: ClaimProvider, Recipient: "0x1111111111111111111111111111111111111111",
		Facts: "0x" + want})
	if err != nil || hex.EncodeToString(leaf) != "e2351596ef4064d354a3eafb63e03e537de73d7294447c4550a4aabbca704bb5" {
		t.Fatalf("leaf %x err=%v", leaf, err)
	}
}

func TestScheduledMarketsAreValid(t *testing.T) {
	for _, entry := range scheduledMarkets {
		if err := entry.schedule.Validate(); err != nil {
			t.Fatalf("%s: %v", entry.chainID, err)
		}
		if entry.schedule.From <= entry.genesisTime {
			t.Fatalf("%s opens its market before it began", entry.chainID)
		}
	}
}
