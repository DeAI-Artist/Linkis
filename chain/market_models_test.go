package chain

import (
	"encoding/json"
	"strings"
	"testing"
)

// thinkingRules are the opening rules with a model that thinks for longer.
func thinkingRules() ServiceRules {
	rules := defaultServiceRules()
	rules.Models = []ModelTerm{
		{ID: "echo-1-high", Service: ServiceChat, Of: "echo-1", Times: 20, DeadlineMillis: 600_000},
		{ID: "echo-1-medium", Service: ServiceChat, Of: "echo-1", Times: 2, DeadlineMillis: 240_000},
	}
	return rules
}

// newModelChain is a chain with one provider, which lists echo-1 and does one
// request at a time, and a seat that has voted for thinkingRules.
func newModelChain(t *testing.T, units map[string]uint64) (lineChain, holder) {
	t.Helper()
	seat, alpha := newHolder(t), newHolder(t)
	c := lineChain{newMarketChain(t, seat).clients(units), alpha}
	c.joinWith("alpha", alpha, testProfile("alpha", 1), ServiceChat)
	c.must(1000, nil, seat.submits(&VoteRules{Rules: thinkingRules()}))
	return c, seat
}

func (c lineChain) asksFor(client holder, model string) Hash {
	c.t.Helper()
	body := ask(ServiceChat)
	body.Model = model
	c.must(1000, nil, client.pays(body))
	return c.job(0).ID
}

func (c lineChain) earned() uint64 {
	c.t.Helper()
	total := uint64(0)
	for _, entry := range c.state.store.WorkingEntries([]byte(workTallyPrefix)) {
		tally, _, err := getRecord[providerTally](c.state, string(entry.Key))
		if err != nil {
			c.t.Fatal(err)
		}
		if tally.Credits[ServiceChat] != tally.Full[ServiceChat] {
			c.t.Fatalf("without strikes %d credits are not all of %d", tally.Credits[ServiceChat], tally.Full[ServiceChat])
		}
		total += tally.Credits[ServiceChat]
	}
	return total
}

func TestAModelTakesMoreOfItsClientsBandwidth(t *testing.T) {
	busy, thinker, quick, wealthy := newHolder(t), newHolder(t), newHolder(t), newHolder(t)
	c, _ := newModelChain(t, map[string]uint64{busy.address: 2, thinker.address: 2, quick.address: 2, wealthy.address: 41})
	c.asks(busy)
	high := c.asksFor(thinker, "echo-1-high")
	if job := c.jobByID(high); job.Status != JobQueued || job.Times != 20 || job.Cost != 20 {
		t.Fatalf("a request for the thinking model is %+v", job)
	}
	// Four times as many questions as quickly answered, all of them ahead of
	// the one asked before them; and a client with twenty times the bandwidth
	// is ahead of those even with the thinking model.
	c.asks(quick, quick)
	c.asks(quick, quick)
	c.asksFor(wealthy, "echo-1-high")
	for turn, want := range []holder{busy, wealthy, quick, quick, quick, quick, thinker} {
		if got := c.next(); got != want.address {
			t.Fatalf("turn %d went to the wrong client", turn)
		}
	}
	// The provider earns by the same measure as the clients pay.
	if got := c.earned(); got != (1+20+4+20)*fullTrust {
		t.Fatalf("the work earned %d credits", got)
	}
	c.empty(busy, thinker, quick, wealthy)
}

func TestAModelHasItsOwnDeadline(t *testing.T) {
	client := newHolder(t)
	c, _ := newModelChain(t, map[string]uint64{client.address: 2})
	id := c.asksFor(client, "echo-1-high")
	c.must(1000, nil)
	for spent := 0; spent < 540_000; spent += 60_000 {
		c.must(60_000, nil, c.alpha.submits(&ProviderHeartbeat{Provider: "alpha"}))
	}
	if job := c.jobByID(id); job.Status != JobAssigned {
		t.Fatalf("after nine of its ten minutes the request is %+v", job)
	}
	c.must(60_000, nil, c.alpha.submits(&ProviderHeartbeat{Provider: "alpha"}))
	c.must(60_000, nil, c.alpha.submits(&ProviderHeartbeat{Provider: "alpha"}))
	if job := c.jobByID(id); job.Status != JobFailed {
		t.Fatalf("after eleven minutes the request is %+v", job)
	}
	if account := c.account(client); account.Spent[ServiceChat] != 0 {
		t.Fatalf("a request nobody answered cost its client %+v", account)
	}
	c.empty(client)
}

func TestWhoIsAskedForAModel(t *testing.T) {
	client := newHolder(t)
	c, seat := newModelChain(t, map[string]uint64{client.address: 1})
	unknown := ask(ServiceChat)
	unknown.Model = "echo-1-ultra"
	c.refused(1000, "a model nobody lists and the rules do not know", client.pays(unknown))

	// The bandwidth of this client has ten points a day rewarded: enough for
	// five of these, not for the thinking model.
	for range 5 {
		c.asksFor(client, "echo-1-medium")
		c.must(1000, nil)
		c.next()
	}
	if got := c.earned(); got != 10*fullTrust {
		t.Fatalf("five requests for the medium model earned %d credits", got)
	}
	free := c.asksFor(client, "echo-1-high")
	if job := c.jobByID(free); job.Cost != 0 || job.Times != 20 {
		t.Fatalf("past the day's limit a request is %+v", job)
	}
	c.must(1000, nil)

	// The seats take the model out while one is being answered and one waits.
	late := c.asksFor(client, "echo-1-high")
	c.must(1000, nil, seat.submits(&VoteRules{Rules: defaultServiceRules()}))
	c.next()
	if got := c.earned(); got != 10*fullTrust {
		t.Fatalf("a request past the day's limit was paid for: %d credits", got)
	}
	c.must(1000, nil)
	if job := c.jobByID(late); job.Status != JobQueued {
		t.Fatalf("a request for a model nobody offers any more is %+v", job)
	}
	for range 12 {
		c.must(60_000, nil, c.alpha.submits(&ProviderHeartbeat{Provider: "alpha"}))
	}
	if job := c.jobByID(late); job.Status != JobFailed {
		t.Fatalf("after waiting its time it is %+v", job)
	}
	c.empty(client)
}

func TestAModelMayNeedBandwidth(t *testing.T) {
	below, enough := newHolder(t), newHolder(t)
	c, seat := newModelChain(t, map[string]uint64{below.address: 9, enough.address: 10})
	rules := thinkingRules()
	rules.Models[0].MinUnits = 10
	c.must(1000, nil, seat.submits(&VoteRules{Rules: rules}))
	high := ask(ServiceChat)
	high.Model = "echo-1-high"
	c.refused(1000, "the thinking model for a client with nine of the ten units", below.pays(high))
	if account := c.account(below); account.Open != 0 || account.Turn != 0 {
		t.Fatalf("being refused left its mark: %+v", account)
	}
	c.asksFor(below, "echo-1-medium")
	c.asksFor(enough, "echo-1-high")
	for turn, want := range []holder{below, enough} {
		if got := c.next(); got != want.address {
			t.Fatalf("turn %d went to the wrong client", turn)
		}
	}
	c.empty(below, enough)
	// What the node says before it takes the transaction at all.
	if err := rules.openTo(below.address, 9, *high); err == nil || !strings.Contains(err.Error(), "needs 10") {
		t.Fatalf("a client is told %v", err)
	}
}

func TestADayHoldsSoManyPictures(t *testing.T) {
	one, two := newHolder(t), newHolder(t)
	c, seat := newModelChain(t, map[string]uint64{one.address: 1, two.address: 2})
	today := func(client holder) uint64 { return c.account(client).Taken }

	// While no model is Daily nothing is counted, and records look as before.
	first := c.asksFor(one, "echo-1-medium")
	if raw, _ := json.Marshal(c.account(one)); today(one) != 0 || c.jobByID(first).Taken != 0 || strings.Contains(string(raw), "taken") {
		t.Fatalf("a day was counted without a rule for it: %s", raw)
	}
	c.next()

	rules := thinkingRules()
	rules.DailyCostPerUnit = 100
	rules.Models = append([]ModelTerm{}, rules.Models...)
	rules.Models = append(rules.Models, ModelTerm{ID: "echo-1-picture", Service: ServiceChat, Of: "echo-1", Times: 50, DeadlineMillis: 600_000, Daily: true})
	c.must(1000, nil, seat.submits(&VoteRules{Rules: rules}))
	picture := ask(ServiceChat)
	picture.Model = "echo-1-picture"

	// One question and one picture fit in a day of 100, a second picture does
	// not. Questions go on without a limit.
	c.asksFor(one, "echo-1-medium")
	c.next()
	c.asksFor(one, "echo-1-picture")
	c.next()
	if today(one) != 52 {
		t.Fatalf("a question and a picture took %d", today(one))
	}
	c.refused(1000, "a second picture in a day that has 48 left", one.pays(picture))
	for range 30 {
		c.asksFor(one, "echo-1-medium")
		c.next()
	}
	if today(one) != 112 {
		t.Fatalf("after thirty more questions the day stands at %d", today(one))
	}

	// Twice the bandwidth is four pictures, on their own.
	for range 4 {
		c.asksFor(two, "echo-1-picture")
		c.next()
	}
	c.refused(1000, "a fifth picture for two units", two.pays(picture))

	// What the node says before a block does.
	if err := rules.withinDay(one.address, 1, 52, *picture); err == nil || !strings.Contains(err.Error(), "48 of the day's 100 left") {
		t.Fatalf("a client is told %v", err)
	}

	// A new day is a whole one, whatever was left of the last.
	c.beats(dayMillis, map[string]holder{"alpha": c.alpha})
	c.asksFor(two, "echo-1-picture")
	if today(two) != 50 {
		t.Fatalf("the new day starts at %d", today(two))
	}
}

func TestAStakeIsGoodForSoManyRequestsADay(t *testing.T) {
	one, many := newHolder(t), newHolder(t)
	c, seat := newModelChain(t, map[string]uint64{one.address: 1, many.address: 100})
	rules := thinkingRules()
	rules.Models = append(append([]ModelTerm{}, rules.Models...), ModelTerm{ID: "echo-2-high", Service: ServiceChat, Of: "echo-1", Times: 20, DeadlineMillis: 600_000})
	before := c.asksFor(one, "echo-1-high")
	if raw, _ := json.Marshal([]any{c.account(one), c.jobByID(before)}); strings.Contains(string(raw), "counted") || strings.Contains(string(raw), "quota") {
		t.Fatalf("requests were counted without a rule for it: %s", raw)
	}
	c.next()
	for index := range rules.Models {
		if strings.HasSuffix(rules.Models[index].ID, "-high") {
			rules.Models[index].Quota = &ModelQuota{ID: "high", PerUnit: 5}
		}
	}
	c.must(1000, nil, seat.submits(&VoteRules{Rules: rules}))
	counted := func(client holder) uint64 { return c.account(client).Counted["high"] }
	high := func(model string) *RequestService {
		body := ask(ServiceChat)
		body.Model = model
		return body
	}

	// Five for one unit, whichever of the two models they are for.
	for index := range 5 {
		c.asksFor(one, []string{"echo-1-high", "echo-2-high"}[index%2])
		c.next()
	}
	c.refused(1000, "a sixth request for one unit", one.pays(high("echo-1-high")))
	c.refused(1000, "a sixth request, for the other model", one.pays(high("echo-2-high")))
	if account := c.account(one); counted(one) != 5 || account.Open != 0 {
		t.Fatalf("after five requests and two refused the account is %+v", account)
	}
	// Other models go on.
	for range 10 {
		c.asksFor(one, "echo-1-medium")
		c.next()
	}

	// Five hundred for a hundred units.
	for range 500 {
		c.asksFor(many, "echo-1-high")
		c.next()
	}
	c.refused(1000, "request 501 for a hundred units", many.pays(high("echo-1-high")))

	// What the node says, before a block does and when it is asked.
	if err := rules.withinQuota(one.address, 1, map[string]uint64{"high": 5}, *high("echo-1-high")); err == nil || !strings.Contains(err.Error(), "5 of the 5 requests") {
		t.Fatalf("a client is told %v", err)
	}
	if today := rules.quotasToday(100, c.account(many), c.time); len(today) != 1 || today[0].Limit != 500 || today[0].Left != 0 {
		t.Fatalf("the node says %+v", today)
	}

	// A new day starts at nothing, and one that fails does not count.
	c.beats(dayMillis, map[string]holder{"alpha": c.alpha})
	id := c.asksFor(one, "echo-1-high")
	if counted(one) != 1 || c.jobByID(id).Quota != "high" {
		t.Fatalf("the new day starts at %d", counted(one))
	}
	c.block(1000, nil)
	c.must(1000, nil, c.alpha.submits(&DeclineService{Request: id}))
	if job := c.jobByID(id); job.Status != JobFailed || counted(one) != 0 {
		t.Fatalf("job %s, and the day stands at %d", job.Status, counted(one))
	}
}

func TestAPictureThatFailsIsGivenBack(t *testing.T) {
	for name, handBack := range map[string]*DeclineService{"its provider could not make it": {}, "content review refused it": {Blocked: true}} {
		client := newHolder(t)
		c, seat := newModelChain(t, map[string]uint64{client.address: 1})
		rules := thinkingRules()
		rules.DailyCostPerUnit = 100
		rules.Models[0].Times, rules.Models[0].Daily = 50, true
		c.must(1000, nil, seat.submits(&VoteRules{Rules: rules}))
		id := c.asksFor(client, "echo-1-high")
		c.block(1000, nil)
		if job := c.jobByID(id); job.Status != JobAssigned || job.Taken != 50 || c.account(client).Taken != 50 {
			t.Fatalf("%s: the picture stands as %+v", name, job)
		}
		handBack.Request = id
		c.must(1000, nil, c.alpha.submits(handBack))
		if job := c.jobByID(id); job.Status != JobFailed || c.account(client).Taken != 0 {
			t.Fatalf("%s: job %s, and the day stands at %d", name, job.Status, c.account(client).Taken)
		}
		if got := c.earned(); got != 0 {
			t.Fatalf("%s: it earned %d", name, got)
		}
	}
}

func TestModelTermsAreChecked(t *testing.T) {
	if err := thinkingRules().Validate(); err != nil {
		t.Fatal(err)
	}
	for wrong, change := range map[string]func(*ServiceRules){
		"order":              func(r *ServiceRules) { r.Models[0], r.Models[1] = r.Models[1], r.Models[0] },
		"once each":          func(r *ServiceRules) { r.Models[1] = r.Models[0] },
		"registered service": func(r *ServiceRules) { r.Models[0].Service = "song" },
		"count as":           func(r *ServiceRules) { r.Models[0].Times = 0 },
		"and 10000 requests": func(r *ServiceRules) { r.Models[0].Service, r.Models[0].Times = ServiceVideo, 10_001 },
		"than there is":      func(r *ServiceRules) { r.Models[0].MinUnits = 100_000_001 },
		"deadline":           func(r *ServiceRules) { r.Models[0].DeadlineMillis = 1000 },
		"requests a unit":    func(r *ServiceRules) { r.Models[0].Quota = &ModelQuota{ID: "high"} },
		"the same number": func(r *ServiceRules) {
			r.Models[0].Quota, r.Models[1].Quota = &ModelQuota{ID: "high", PerUnit: 5}, &ModelQuota{ID: "high", PerUnit: 4}
		},
		"model": func(r *ServiceRules) { r.Models[0].Of = "a model" },
	} {
		rules := thinkingRules()
		change(&rules)
		if err := rules.Validate(); err == nil || !strings.Contains(err.Error(), wrong) {
			t.Errorf("%s: %v", wrong, err)
		}
	}
	// Rules without models are written as they were before there were any, so
	// the state of a running chain does not change with the program.
	if raw, err := json.Marshal(defaultServiceRules()); err != nil || strings.Contains(string(raw), "models") {
		t.Fatalf("%s %v", raw, err)
	}
}
