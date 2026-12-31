package chain

import (
	"math"
	"strings"
	"testing"

	"github.com/P-HOW/linkis/chain/l2"
)

// lineChain is a chain with one provider that does one request at a time.
type lineChain struct {
	*marketChain
	alpha holder
}

func newLineChain(t *testing.T, units map[string]uint64) lineChain {
	t.Helper()
	seat, alpha := newHolder(t), newHolder(t)
	c := lineChain{newMarketChain(t, seat).clients(units), alpha}
	c.joinWith("alpha", alpha, testProfile("alpha", 1), ServiceChat)
	return c
}

func (c *marketChain) joinWith(id string, by holder, profile ProviderProfile, services ...string) l2.ProviderRecord {
	c.t.Helper()
	record := c.record(id, by, enoughBond, profile, services...)
	if c.height == 0 {
		c.must(1000, nil)
	}
	c.must(1000, []l2.ProviderRecord{record}, by.submits(&PublishProfile{Provider: id, Profile: profile}),
		by.submits(&ProviderHeartbeat{Provider: id}))
	return record
}

// asks has clients ask for a chat in one block and returns the requests.
func (c *marketChain) asks(by ...holder) []Hash {
	c.t.Helper()
	items := make([]txItem, len(by))
	for index, client := range by {
		items[index] = client.pays(ask(ServiceChat))
	}
	c.must(1000, nil, items...)
	ids := make([]Hash, len(by))
	for index := range by {
		ids[index] = c.job(index).ID
	}
	return ids
}

// at finds what a provider is working on.
func (c *marketChain) at(provider string) Job {
	c.t.Helper()
	open := c.state.store.WorkingEntries([]byte(openJobPrefix + provider + "/"))
	if len(open) != 1 {
		c.t.Fatalf("%s holds %d requests", provider, len(open))
	}
	id, err := ParseHash(string(open[0].Key[len(openJobPrefix+provider+"/"):]))
	if err != nil {
		c.t.Fatal(err)
	}
	return c.jobByID(id)
}

// next finishes what alpha is working on and returns whose request that was.
func (c lineChain) next() string {
	c.t.Helper()
	job := c.at("alpha")
	c.must(1000, nil, c.alpha.submits(done(job.ID)), c.alpha.submits(&ProviderHeartbeat{Provider: "alpha"}))
	return job.Client
}

func (c *marketChain) account(client holder) Allowance {
	account, _, err := getRecord[Allowance](c.state, allowancePrefix+client.address)
	if err != nil {
		c.t.Fatal(err)
	}
	return account
}

func (c *marketChain) waiting() uint64 {
	head, _, err := getRecord[queueHead](c.state, queueHeadKey)
	if err != nil {
		c.t.Fatal(err)
	}
	if places := len(c.state.store.WorkingEntries([]byte(queuePrefix))); uint64(places) != head.Waiting {
		c.t.Fatalf("%d places in a line that says it is %d long", places, head.Waiting)
	}
	return head.Waiting
}

// empty checks nothing is left behind once all work is over.
func (c *marketChain) empty(clients ...holder) {
	c.t.Helper()
	if c.waiting() != 0 {
		c.t.Fatalf("%d requests still wait", c.waiting())
	}
	for _, client := range clients {
		if account := c.account(client); account.Open != 0 {
			c.t.Fatalf("a client with nothing open has the account %+v", account)
		}
	}
	for _, entry := range c.state.store.WorkingEntries([]byte(timerPrefix)) {
		if key := string(entry.Key); strings.Contains(key, "/"+timerJob+"/") || strings.Contains(key, "/"+timerWait+"/") {
			c.t.Fatalf("a timer is left: %s", key)
		}
	}
}

func TestTheLineGoesByBandwidth(t *testing.T) {
	first, poor, middle, rich := newHolder(t), newHolder(t), newHolder(t), newHolder(t)
	c := newLineChain(t, map[string]uint64{first.address: 1, poor.address: 1, middle.address: 10, rich.address: 100})
	if job := c.jobByID(c.asks(first)[0]); job.Status != JobAssigned {
		t.Fatalf("with a provider free, a request is %+v", job)
	}
	// Asked in the order that is worst for bandwidth, partly in one block.
	ids := append(c.asks(poor), c.asks(middle, rich)...)
	for _, id := range ids {
		if job := c.jobByID(id); job.Status != JobQueued || job.Provider != "" {
			t.Fatalf("with every provider busy, a request is %+v", job)
		}
	}
	if c.waiting() != 3 || c.operator("alpha").InFlight != 1 {
		t.Fatalf("%d wait, alpha holds %d", c.waiting(), c.operator("alpha").InFlight)
	}
	for index, want := range []holder{first, rich, middle, poor} {
		if got := c.next(); got != want.address {
			t.Fatalf("turn %d went to the wrong client", index)
		}
	}
	c.empty(first, poor, middle, rich)
}

func TestAskingCoolsAClientDownUnlessItHasMoreBandwidth(t *testing.T) {
	for _, test := range []struct {
		name        string
		regular     uint64
		newcomer    uint64
		regularWins bool
	}{
		{"the same bandwidth", 5, 5, false},
		{"a little more", 9, 5, false},
		{"more than twice as much", 11, 5, true},
		{"less", 1, 5, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			regular, newcomer, other := newHolder(t), newHolder(t), newHolder(t)
			c := newLineChain(t, map[string]uint64{regular.address: test.regular, newcomer.address: test.newcomer, other.address: 1})
			c.asks(regular)
			if c.next() != regular.address {
				t.Fatal("the only request was not the regular's")
			}
			c.asks(other)
			// The one that has just been served is back first.
			c.asks(regular)
			c.asks(newcomer)
			c.next()
			if got := c.next() == regular.address; got != test.regularWins {
				t.Fatalf("the regular going first is %v", got)
			}
			c.next()
			c.empty(regular, newcomer, other)
		})
	}
}

func TestAClientMayAskWithoutLimitWhenNobodyElseDoes(t *testing.T) {
	regular, newcomer, other := newHolder(t), newHolder(t), newHolder(t)
	c := newLineChain(t, map[string]uint64{regular.address: 1, newcomer.address: 1, other.address: 1})
	for range 60 { // six times what one unit used to buy in a day
		if job := c.jobByID(c.asks(regular)[0]); job.Status != JobAssigned {
			t.Fatalf("a request with nobody else there is %+v", job)
		}
		c.next()
	}
	if got := c.operator("alpha").Completed[ServiceChat]; got != 60 {
		t.Fatalf("%d of 60 requests were served", got)
	}
	// What it earns the provider stays bounded by the client's stake.
	tally, _, _ := getRecord[providerTally](c.state, workTallyPrefix+"alpha/00000000000000000001")
	if got := tally.Credits[ServiceChat]; got != 10*fullTrust {
		t.Fatalf("one unit of bandwidth earned its provider %d credits in a day", got)
	}
	// All of it has put the client back by one turn, not by sixty.
	c.asks(other)
	c.asks(regular)
	c.asks(newcomer)
	c.asks(regular)
	for index, want := range []holder{other, newcomer, regular, regular} {
		if c.next() != want.address {
			t.Fatalf("turn %d went to the wrong client", index)
		}
	}
	c.empty(regular, newcomer, other)
}

func TestACooldownEnds(t *testing.T) {
	regular, newcomer, other := newHolder(t), newHolder(t), newHolder(t)
	c := newLineChain(t, map[string]uint64{regular.address: 5, newcomer.address: 5, other.address: 1})
	c.asks(regular)
	c.next()
	c.beats(cooldownMillis, map[string]holder{"alpha": c.alpha})
	c.asks(other)
	c.asks(regular)
	c.asks(newcomer)
	c.next()
	if c.next() != regular.address {
		t.Fatal("a turn taken ten minutes ago still counts")
	}
}

func TestABusyLineIsSharedByBandwidth(t *testing.T) {
	one, two, five := newHolder(t), newHolder(t), newHolder(t)
	units := map[string]uint64{one.address: 1, two.address: 2, five.address: 5}
	c := newLineChain(t, units)
	clients := map[string]holder{one.address: one, two.address: two, five.address: five}
	c.asks(one, two, five, one, two, five, one, two, five)
	served := map[string]uint64{}
	for range 160 {
		client := c.next()
		served[client]++
		c.asks(clients[client]) // each always has more to ask
	}
	for address, share := range units {
		if got, want := served[address], share*20; got+2 < want || got > want+2 {
			t.Fatalf("a client with %d of 8 units got %d of 160 turns, want %d", share, got, want)
		}
	}
}

func TestWhereAProposerPutsARequestChangesNothing(t *testing.T) {
	clients := []holder{newHolder(t), newHolder(t), newHolder(t)}
	units := map[string]uint64{clients[0].address: 3, clients[1].address: 1, clients[2].address: 2}
	for _, order := range [][]int{{0, 1, 2}, {2, 1, 0}, {1, 0, 2}} {
		c := newLineChain(t, units)
		c.asks(clients[order[0]], clients[order[1]], clients[order[2]])
		for index, want := range []int{0, 2, 1} {
			if c.next() != clients[want].address {
				t.Fatalf("included as %v, turn %d went to the wrong client", order, index)
			}
		}
	}
}

func TestTheLineIsBounded(t *testing.T) {
	seat, alpha, poor, rich := newHolder(t), newHolder(t), newHolder(t), newHolder(t)
	crowd := make([]holder, maxWaiting/int(maxOpenRequests)+1)
	units := map[string]uint64{poor.address: 1, rich.address: 1000}
	for index := range crowd {
		crowd[index] = newHolder(t)
		units[crowd[index].address] = 2
	}
	c := newMarketChain(t, seat).clients(units)
	c.joinWith("alpha", alpha, testProfile("alpha", 1), ServiceChat)

	busy := crowd[0]
	c.asks(busy, busy, busy, busy, busy)
	c.refused(1000, "a sixth request at once", busy.pays(ask(ServiceChat)))
	items := []holder{}
	for _, client := range crowd[1:] {
		for range maxOpenRequests {
			if len(items) < maxWaiting-4 {
				items = append(items, client)
			}
		}
	}
	c.asks(items[:maxWaiting/2]...)
	c.asks(items[maxWaiting/2:]...)
	if c.waiting() != maxWaiting {
		t.Fatalf("%d wait", c.waiting())
	}
	line := c.state.store.WorkingEntries([]byte(queuePrefix))
	last := string(line[len(line)-1].Key)
	id, _ := ParseHash(last[len(last)-66:])
	dropped := c.jobByID(id)
	owner := func() Allowance {
		account, _, _ := getRecord[Allowance](c.state, allowancePrefix+dropped.Client)
		return account
	}
	before := owner()
	c.must(1000, nil, rich.pays(ask(ServiceChat)))
	if got := c.jobByID(id); got.Status != JobFailed || c.waiting() != maxWaiting {
		t.Fatalf("the last of a full line is %+v", got)
	}
	if after := owner(); after.Open != before.Open-1 || after.Spent[ServiceChat] != before.Spent[ServiceChat]-1 || after.Turn != dropped.Start {
		t.Fatalf("whoever made way went from %+v to %+v", before, after)
	}
	// Everyone left in it asked for less than what this would cost.
	c.must(1000, nil, alpha.submits(&ProviderHeartbeat{Provider: "alpha"}))
	for range 4 {
		c.block(1000, nil, poor.pays(ask(ServiceChat)))
	}
	if c.waiting() != maxWaiting {
		t.Fatalf("%d wait", c.waiting())
	}

	// Nobody has to wait for ever: the time in line runs out, for all of them.
	c.beats(waitMillis+3*60_000, map[string]holder{"alpha": alpha})
	c.empty(append(crowd, poor, rich)...)
	for _, client := range crowd[1:] {
		if account := c.account(client); account.Spent[ServiceChat] != 0 {
			t.Fatalf("a wait that came to nothing cost %d", account.Spent[ServiceChat])
		}
	}
}

func TestWorkHandedBackKeepsItsTurn(t *testing.T) {
	seat, a, b := newHolder(t), newHolder(t), newHolder(t)
	first, second, third := newHolder(t), newHolder(t), newHolder(t)
	c := newMarketChain(t, seat).clients(map[string]uint64{first.address: 9, second.address: 8, third.address: 7})
	c.joinWith("alpha", a, testProfile("alpha", 1), ServiceChat)
	c.joinWith("beta", b, testProfile("beta", 1), ServiceChat)
	by := map[string]holder{"alpha": a, "beta": b}
	other := map[string]string{"alpha": "beta", "beta": "alpha"}
	ids := c.asks(first, second, third)
	had := c.jobByID(ids[0]).Provider

	// Handed back, it waits for the other provider, ahead of the third.
	c.must(1000, nil, by[had].submits(&DeclineService{Request: ids[0]}))
	if job := c.jobByID(ids[0]); job.Status != JobQueued || c.at(had).ID != ids[2] {
		t.Fatalf("handed back it is %+v, and %s works on %+v", job, had, c.at(had))
	}
	c.must(1000, nil, by[other[had]].submits(done(ids[1])))
	if job := c.at(other[had]); job.ID != ids[0] || job.Turn != c.jobByID(ids[0]).Turn {
		t.Fatalf("the other provider works on %+v", job)
	}
	// Handed back by all there are, it fails and has cost its client its turn.
	c.must(1000, nil, by[other[had]].submits(&DeclineService{Request: ids[0]}))
	if job, account := c.jobByID(ids[0]), c.account(first); job.Status != JobFailed || account.Spent[ServiceChat] != 1 || account.Turn != job.Turn || account.Open != 0 {
		t.Fatalf("handed back by everyone it is %+v, the account %+v", job, account)
	}
	c.must(1000, nil, by[had].submits(done(ids[2])))
	c.empty(first, second, third)
}

func TestAProviderThatVanishesLosesItsWorkToTheLine(t *testing.T) {
	seat, a, b, first, second := newHolder(t), newHolder(t), newHolder(t), newHolder(t), newHolder(t)
	c := newMarketChain(t, seat).clients(map[string]uint64{first.address: 9, second.address: 8})
	c.joinWith("alpha", a, testProfile("alpha", 1), ServiceChat)
	ids := c.asks(first, second)
	c.joinWith("beta", b, testProfile("beta", 1), ServiceChat)
	if c.at("beta").ID != ids[1] {
		t.Fatal("a provider that joins does not take from the line")
	}
	// Alpha is never heard of again. Its time to deliver runs out first.
	c.beats(60_000, map[string]holder{"beta": b})
	c.must(1000, nil, b.submits(done(ids[1])))
	c.beats(60_000, map[string]holder{"beta": b})
	if job := c.at("beta"); job.ID != ids[0] || !contains(job.Tried, "alpha") {
		t.Fatalf("beta works on %+v", job)
	}
	c.must(1000, nil, b.submits(done(ids[0])))
	c.empty(first, second)

	// With nobody serving at all there is no line to stand in.
	c.beats(120_000, map[string]holder{"beta": b})
	c.must(1000, nil, b.submits(&SignOff{Provider: "beta"}))
	c.refused(1000, "a request nobody serves", first.pays(ask(ServiceChat)))
}

func TestARequestNobodyFreeCanTakeHoldsUpNoOne(t *testing.T) {
	seat, a, b, client, other := newHolder(t), newHolder(t), newHolder(t), newHolder(t), newHolder(t)
	c := newMarketChain(t, seat).clients(map[string]uint64{client.address: 100, other.address: 1})
	special := testProfile("beta", 1)
	special.Models = []string{"special"}
	c.joinWith("alpha", a, testProfile("alpha", 1), ServiceChat)
	c.joinWith("beta", b, special, ServiceChat)
	want := &RequestService{Service: ServiceChat, InputHash: HashBytes([]byte("hello")), Model: "special"}
	c.must(1000, nil, client.pays(want), client.pays(want))
	waits := c.job(0).ID
	if c.job(0).Status == JobAssigned {
		waits = c.job(1).ID
	}
	if job := c.jobByID(c.asks(other)[0]); job.Status != JobAssigned || job.Provider != "alpha" {
		t.Fatalf("behind a request only beta can take, one is %+v", job)
	}
	c.must(1000, nil, b.submits(done(c.at("beta").ID)))
	if c.at("beta").ID != waits {
		t.Fatal("beta did not take the request that waited for it")
	}
}

func TestTheLineOpensOnAChainAtWork(t *testing.T) {
	seat, alpha, client, other := newHolder(t), newHolder(t), newHolder(t), newHolder(t)
	c := newMarketChain(t, seat).clients(map[string]uint64{client.address: 1, other.address: 1})
	c.genesis.Params.Market.QueueFrom = c.genesis.Time + 10_000
	c.joinWith("alpha", alpha, testProfile("alpha", 1), ServiceChat)
	old := c.asks(client)[0]
	c.refused(1000, "a request with no provider free", other.pays(ask(ServiceChat)))
	if job := c.jobByID(old); job.Turn != 0 || c.account(client).Open != 0 {
		t.Fatalf("before the line opened a request is %+v", job)
	}
	c.must(10_000, nil)
	waits := c.asks(other)[0]
	if job := c.jobByID(waits); job.Status != JobQueued {
		t.Fatalf("once it is open a request is %+v", job)
	}
	c.must(1000, nil, alpha.submits(done(old)))
	if c.at("alpha").ID != waits {
		t.Fatal("work from before the line opened does not make room for it")
	}
	c.must(1000, nil, alpha.submits(done(waits)))
	c.empty(client, other)
}

func TestAClientSeesWhereItStands(t *testing.T) {
	regular, stranger := newHolder(t), newHolder(t)
	c := newLineChain(t, map[string]uint64{regular.address: 1})
	stands := func(by holder) ClientStanding {
		t.Helper()
		view, err := c.state.store.ViewAt(0)
		if err != nil {
			t.Fatal(err)
		}
		standing, err := clientStanding(view, *c.genesis.market(), by.address, c.time)
		if err != nil || standing.DailyLimit != nil || standing.Line == nil {
			t.Fatalf("the client stands at %+v (%v)", standing, err)
		}
		return standing
	}
	if got := stands(regular); got.Units != 1 || *got.Line != (ClientLine{MaxOpen: maxOpenRequests}) {
		t.Fatalf("before asking: %+v", got.Line)
	}
	c.asks(regular, regular)
	if got := stands(regular).Line; got.Open != 2 || got.CoolingMillis != cooldownMillis {
		t.Fatalf("with two open: %+v", got)
	}
	c.next()
	c.next()
	if got := stands(regular).Line; got.Open != 0 || got.CoolingMillis != cooldownMillis-2000 {
		t.Fatalf("after both: %+v", got)
	}
	c.beats(cooldownMillis, map[string]holder{"alpha": c.alpha})
	if got := stands(regular).Line; got.CoolingMillis != 0 {
		t.Fatalf("ten minutes later: %+v", got)
	}
	if got := stands(stranger); got.Units != 0 {
		t.Fatalf("a stranger has %+v", got)
	}
}

// Each service has the whole day's limit to itself, so that a client that
// chats a lot still has its pictures count.
func TestRewardedWorkIsCountedForEachService(t *testing.T) {
	chat, image := ServiceTerm{ID: ServiceChat, Cost: 1}, ServiceTerm{ID: ServiceImage, Cost: 10}
	counted := func(byService bool) (chats, images uint64) {
		account := Allowance{}
		for range 150 {
			chats += account.count(chat, 100, byService)
			images += account.count(image, 100, byService)
		}
		return chats, images
	}
	if chats, images := counted(true); chats != 100 || images != 100 {
		t.Fatalf("one unit's chats count %d and its pictures %d", chats, images)
	}
	if chats, images := counted(false); chats+images != 100 {
		t.Fatalf("the old rule counts %d and %d", chats, images)
	}
}

// Every request is drawn by itself: whoever asks, however often, and whatever
// else is in its block, each clean provider is as likely as the next, and one
// with strikes is less so by what they cost it.
func TestEachRequestGoesToAProviderAtRandom(t *testing.T) {
	const rounds = 900
	for _, test := range []struct {
		name    string
		strikes uint64
		weights map[string]uint64
	}{
		{"clean providers", 0, map[string]uint64{"alpha": 100, "beta": 100, "gamma": 100}},
		{"one with two strikes", 2, map[string]uint64{"alpha": 100, "beta": 100, "gamma": 60}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			client, other := newHolder(t), newHolder(t)
			by := map[string]holder{"alpha": newHolder(t), "beta": newHolder(t), "gamma": newHolder(t)}
			c := newMarketChain(t, newHolder(t)).clients(map[string]uint64{client.address: 1, other.address: 50})
			for _, id := range []string{"alpha", "beta", "gamma"} {
				c.joinWith(id, by[id], testProfile(id, 8), ServiceChat)
			}
			gamma := c.operator("gamma")
			gamma.Strikes = test.strikes
			if err := putRecord(c.state, operatorPrefix+"gamma", gamma); err != nil {
				t.Fatal(err)
			}
			drawn, same := map[string]uint64{}, 0
			for range rounds / 2 {
				ids := c.asks(client, other)
				finish := []txItem{}
				for _, id := range ids {
					job := c.jobByID(id)
					if job.Status != JobAssigned {
						t.Fatalf("with room everywhere a request is %+v", job)
					}
					drawn[job.Provider]++
					finish = append(finish, by[job.Provider].submits(done(id)))
				}
				if c.jobByID(ids[0]).Provider == c.jobByID(ids[1]).Provider {
					same++
				}
				for id := range by {
					finish = append(finish, by[id].submits(&ProviderHeartbeat{Provider: id}))
				}
				c.must(1000, nil, finish...)
			}
			total, meet := 0.0, 0.0
			for _, weight := range test.weights {
				total += float64(weight)
			}
			// Five standard deviations: about one run in a million strays.
			near := func(what string, got int, of, chance float64) {
				if want := of * chance; math.Abs(float64(got)-want) > 5*math.Sqrt(want*(1-chance)) {
					t.Errorf("%s: %d of %.0f, want about %.0f", what, got, of, want)
				}
			}
			for id, weight := range test.weights {
				chance := float64(weight) / total
				meet += chance * chance
				near(id, int(drawn[id]), rounds, chance)
			}
			near("two of one block meeting at one provider", same, rounds/2, meet)
			c.empty(client, other)
		})
	}
}
