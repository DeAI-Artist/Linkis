package chain

import (
	"reflect"
	"strings"
	"testing"
)

// twoProviders is a chain on which alpha and beta both chat, and only beta has
// the model "own".
func twoProviders(t *testing.T, client holder) (*marketChain, map[string]holder) {
	t.Helper()
	by := map[string]holder{"alpha": newHolder(t), "beta": newHolder(t)}
	c := newMarketChain(t, newHolder(t)).clients(map[string]uint64{client.address: 1})
	c.joinWith("alpha", by["alpha"], testProfile("alpha", 8), ServiceChat)
	own := testProfile("beta", 8)
	own.Models = append(own.Models, "own")
	c.joinWith("beta", by["beta"], own, ServiceChat)
	return c, by
}

func (c *marketChain) credits(provider string) uint64 {
	c.t.Helper()
	total := uint64(0)
	for _, entry := range c.state.store.WorkingEntries([]byte(workTallyPrefix + provider + "/")) {
		tally, _, err := getRecord[providerTally](c.state, string(entry.Key))
		if err != nil {
			c.t.Fatal(err)
		}
		total += tally.Credits[ServiceChat]
	}
	return total
}

func other(provider string) string {
	if provider == "alpha" {
		return "beta"
	}
	return "alpha"
}

func TestARequestIsDrawnInTheBlockAfterItsOwn(t *testing.T) {
	client := newHolder(t)
	c, by := twoProviders(t, client)
	c.undrawn = true
	waits := func() bool {
		t.Helper()
		waits, err := undrawn(c.state, c.height)
		if err != nil {
			t.Fatal(err)
		}
		return waits
	}
	if waits() {
		t.Fatal("a block is wanted for a draw nobody waits for")
	}
	first := c.asks(client)[0]
	if job := c.jobByID(first); job.Status != JobQueued || !waits() {
		t.Fatalf("in its own block a request is %+v", job)
	}
	second := c.asks(client)[0]
	if job := c.jobByID(first); job.Status != JobAssigned {
		t.Fatalf("a block later it is %+v", job)
	}
	if job := c.jobByID(second); job.Status != JobQueued || !waits() {
		t.Fatalf("a request in a block that draws another is %+v", job)
	}
	c.must(1000, nil)
	if job := c.jobByID(second); job.Status != JobAssigned || waits() {
		t.Fatalf("a block later that one is %+v", job)
	}
	// Handed back, it is drawn again a block later.
	from := c.jobByID(first).Provider
	c.must(1000, nil, by[from].submits(&DeclineService{Request: first}))
	if job := c.jobByID(first); job.Status != JobQueued || !waits() {
		t.Fatalf("handed back, it is %+v", job)
	}
	c.must(1000, nil)
	if job := c.jobByID(first); job.Status != JobAssigned || job.Provider != other(from) {
		t.Fatalf("a block after that it is %+v", job)
	}
	c.must(1000, nil, by[other(from)].submits(done(first)), by[c.jobByID(second).Provider].submits(done(second)))
	c.empty(client)
}

// The draw turns on the votes for the block a request is in, which nobody has
// seen while they can still change it.
func TestTheDrawIsNotKnownWhenARequestIsMade(t *testing.T) {
	c, _ := twoProviders(t, newHolder(t))
	drawn := func(at int64, parent, commit string) string {
		t.Helper()
		m, err := openMarket(c.state, *c.genesis.market(), Header{Height: c.height + 1, Time: at,
			Parent: HashBytes([]byte(parent)), LastCommit: HashBytes([]byte(commit))}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return m.pick(Job{ID: HashBytes([]byte("request")), Service: ServiceChat}).ID
	}
	seen := func(at int64, vary func(string) (string, string)) int {
		found := map[string]bool{}
		for _, chance := range strings.Split("abcdefghijklmnopqrstuvwxyz0123456789", "") {
			parent, commit := vary(chance)
			found[drawn(at, parent, commit)] = true
		}
		return len(found)
	}
	votes := func(chance string) (string, string) { return "parent", chance }
	block := func(chance string) (string, string) { return chance, "commit" }
	if seen(c.time, votes) != 2 || seen(c.time, block) != 1 {
		t.Fatal("the draw does not turn on the votes alone")
	}
	c.genesis.Params.Market.DrawFrom = c.time + 1
	if seen(c.time, votes) != 1 || seen(c.time, block) != 2 {
		t.Fatal("before the rule the draw did not turn on the block before")
	}
}

func TestRequestsWithAChosenProviderAreServedButNotPaidFor(t *testing.T) {
	client := newHolder(t)
	c, by := twoProviders(t, client)
	spent := func() uint64 { return c.account(client).Spent[ServiceChat] }

	named := &RequestService{Service: ServiceChat, Model: "own", InputHash: HashBytes([]byte("hello"))}
	c.must(1000, nil, client.pays(named))
	job := c.job(0)
	if job.Provider != "beta" || job.Cost != 0 {
		t.Fatalf("a request for beta's own model is %+v", job)
	}
	c.must(1000, nil, by["beta"].submits(done(job.ID)))
	if got := c.operator("beta"); got.Completed[ServiceChat] != 1 || c.credits("beta") != 0 || spent() != 0 {
		t.Fatalf("it earned %d, took %d of the day, and beta is %+v", c.credits("beta"), spent(), got)
	}

	id := c.asks(client)[0]
	from := c.jobByID(id).Provider
	c.must(1000, nil, by[from].submits(&DeclineService{Request: id}))
	c.must(1000, nil, by[other(from)].submits(done(id)))
	if c.credits("alpha")+c.credits("beta") != 0 {
		t.Fatal("a request that was handed back earned the next provider something")
	}
	if spent() != 1 {
		t.Fatalf("it took %d of the day, so asking until the right one is drawn costs nothing", spent())
	}

	// The provider after one that let its deadline pass is paid: it is no fault
	// of the client's, and it costs the first a miss.
	id = c.asks(client)[0]
	from = c.jobByID(id).Provider
	for range 2 {
		c.must(60_000, nil, by["alpha"].submits(&ProviderHeartbeat{Provider: "alpha"}), by["beta"].submits(&ProviderHeartbeat{Provider: "beta"}))
	}
	if job := c.jobByID(id); job.Provider != other(from) || c.operator(from).Missed != 1 {
		t.Fatalf("past its deadline a request is %+v", job)
	}
	c.must(1000, nil, by[other(from)].submits(done(id)))
	if got := c.credits(other(from)); got != fullTrust {
		t.Fatalf("it earned the next provider %d", got)
	}
	c.empty(client)
}

func TestTheDrawRuleIsScheduled(t *testing.T) {
	client := newHolder(t)
	c, by := twoProviders(t, client)
	c.undrawn = true
	c.genesis.Params.Market.DrawFrom = c.time + 10_000

	named := &RequestService{Service: ServiceChat, Model: "own", InputHash: HashBytes([]byte("hello"))}
	c.must(1000, nil, client.pays(named))
	old := c.job(0)
	if old.Status != JobAssigned || old.Cost != 1 {
		t.Fatalf("before the rule a request is %+v", old)
	}
	c.must(1000, nil, by["beta"].submits(&DeclineService{Request: old.ID}))
	if job := c.jobByID(old.ID); job.Status != JobFailed || job.Cost != 1 {
		t.Fatalf("before the rule one handed back by all is %+v", job)
	}
	plain := c.asks(client)[0]
	from := c.jobByID(plain).Provider
	c.must(1000, nil, by[from].submits(&DeclineService{Request: plain}))
	if job := c.jobByID(plain); job.Status != JobAssigned || job.Cost != 1 {
		t.Fatalf("before the rule one handed back once is %+v", job)
	}

	c.must(10_000, nil)
	c.must(1000, nil, by[other(from)].submits(done(plain)))
	if got := c.credits(other(from)); got != fullTrust {
		t.Fatalf("work placed before the rule earned %d", got)
	}
	if job := c.jobByID(c.asks(client)[0]); job.Status != JobQueued {
		t.Fatalf("under the rule a request is %+v", job)
	}
}

// On a chain that is running, a rule without a date would hold from the start
// and no block of its past could be checked again.
func TestScheduledMarketsDateEveryRule(t *testing.T) {
	for _, entry := range scheduledMarkets {
		fields := reflect.ValueOf(entry.schedule)
		last := entry.genesisTime
		for index := range fields.NumField() {
			if name := fields.Type().Field(index).Name; strings.HasSuffix(name, "From") {
				if at := fields.Field(index).Int(); at <= last {
					t.Errorf("%s: %s is %d, not after what came before it, %d", entry.chainID, name, at, last)
				} else {
					last = at
				}
			}
		}
	}
}
