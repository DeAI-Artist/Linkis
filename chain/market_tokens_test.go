package chain

import (
	"strings"
	"testing"
)

// tokenRules are the opening rules with every price by the token, counted in
// thousandths of a point: a hundred points a day for a unit of bandwidth.
func tokenRules() ServiceRules {
	rules := defaultServiceRules()
	terms := func(base uint64) *TokenTerms {
		return &TokenTerms{Base: base, Input: 400_000, Output: 2_000_000, MaxInput: 100_000, MaxOutput: 16_000}
	}
	rules.Services[0].Cost, rules.Services[1].Cost, rules.Services[2].Cost = 1000, 50_000, 100_000
	rules.Services[0].Tokens = terms(200)
	rules.DailyCostPerUnit = 100_000
	rules.Models = []ModelTerm{
		{ID: "echo-1-high", Service: ServiceChat, Of: "echo-1", Times: 20, DeadlineMillis: 600_000, Tokens: terms(19_200)},
		{ID: "echo-1-image", Service: ServiceChat, Of: "echo-1", Times: 50, DeadlineMillis: 600_000, Daily: true},
		{ID: "echo-1-medium", Service: ServiceChat, Of: "echo-1", Times: 2, DeadlineMillis: 240_000, Tokens: terms(1200)},
	}
	return rules
}

func newTokenChain(t *testing.T, units map[string]uint64, change func(*ServiceRules)) (lineChain, holder) {
	t.Helper()
	c, seat := newModelChain(t, units)
	rules := tokenRules()
	if change != nil {
		change(&rules)
	}
	c.must(1000, nil, seat.submits(&VoteRules{Rules: rules}))
	return c, seat
}

// sends asks with the length of the input signed.
func (c lineChain) sends(client holder, model string, bytes uint64) Hash {
	c.t.Helper()
	body := ask(ServiceChat)
	body.Model, body.InputBytes = model, bytes
	c.must(1000, nil, client.pays(body))
	return c.job(0).ID
}

// counts completes a request with a count of its tokens, or with none.
func (c lineChain) counts(id Hash, used *TokenUsage) Job {
	c.t.Helper()
	c.must(1000, nil, c.alpha.submits(&CompleteService{Request: id, ResultHash: HashBytes([]byte("done")), Usage: used}))
	return c.jobByID(id)
}

func TestARequestCostsWhatItsTokensDo(t *testing.T) {
	client := newHolder(t)
	c, _ := newTokenChain(t, map[string]uint64{client.address: 1}, nil)
	for _, one := range []struct {
		model string
		used  TokenUsage
		cost  uint64
	}{
		{"", TokenUsage{400, 320}, 1000},
		{"echo-1", TokenUsage{400, 320}, 1000}, // a model with no terms of its own is not a way around the price
		{"echo-1-medium", TokenUsage{400, 320}, 2000},
		{"echo-1-medium", TokenUsage{1, 1}, 1203}, // rounded up
		{"echo-1-medium", TokenUsage{15_000, 2500}, 12_200},
		{"echo-1-high", TokenUsage{400, 320}, 20_000},
		{"echo-1-medium", TokenUsage{0, 5_000_000}, 33_200}, // no more than the most that counts
	} {
		before, earned := c.account(client), c.earned()
		job := c.counts(c.sends(client, one.model, 0), &one.used)
		if job.Status != JobCompleted || job.Taken != one.cost || *job.Usage != one.used {
			t.Fatalf("%q with %+v: %+v", one.model, one.used, job)
		}
		after := c.account(client)
		if got := after.Taken - before.Taken; got != one.cost {
			t.Fatalf("%q with %+v took %d of the day", one.model, one.used, got)
		}
		paid := one.cost * fullTrust / 1000
		if one.model == "echo-1" {
			paid = 0
		}
		if got := c.earned() - earned; got != paid {
			t.Fatalf("%q with %+v earned %d credits, not %d", one.model, one.used, got, paid)
		}
	}
}

// What a provider counts is held to what can be: no more tokens than bytes.
func TestACountIsHeldToTheInput(t *testing.T) {
	client := newHolder(t)
	c, _ := newTokenChain(t, map[string]uint64{client.address: 1}, nil)
	job := c.counts(c.sends(client, "", 100), &TokenUsage{90_000, 50})
	if job.Usage.InputTokens != 100 || job.Taken != 200+40+100 {
		t.Fatalf("an input of 100 bytes is charged as %+v, %d", job.Usage, job.Taken)
	}
	tooMany := CompleteService{Request: job.ID, ResultHash: job.ResultHash, Usage: &TokenUsage{OutputTokens: maxTokens + 1}}
	if tooMany.Validate() == nil {
		t.Fatal("more tokens than any request has were accepted")
	}
}

// A request that was open when the seats voted for prices by the token is paid
// for as it was asked, and one across midnight comes out of the day it was
// asked in.
func TestARequestOpenAcrossAChange(t *testing.T) {
	client := newHolder(t)
	c, seat := newModelChain(t, map[string]uint64{client.address: 2})
	id := c.sends(client, "echo-1-medium", 0)
	c.must(1000, nil, seat.submits(&VoteRules{Rules: tokenRules()}))
	if job := c.counts(id, &TokenUsage{15_000, 2500}); job.Cost != 2 || c.earned() != 2*fullTrust {
		t.Fatalf("a request from before the vote is %+v, %d credits", job, c.earned())
	}

	c.must(dayMillis-c.time%dayMillis-5000, nil)
	c.must(1000, nil, c.alpha.submits(&ProviderHeartbeat{Provider: "alpha"}))
	late := c.sends(client, "echo-1-medium", 0)
	c.must(10_000, nil)
	c.sends(client, "", 0)
	day := c.account(client)
	job := c.counts(late, &TokenUsage{15_000, 2500})
	if after := c.account(client); after.Day == job.Day || after.Taken != day.Taken || after.Spent[ServiceChat] != day.Spent[ServiceChat] {
		t.Fatalf("yesterday's request changed today from %+v to %+v", day, after)
	}
	// It earns in the epoch it is completed in, which is a new one.
	if job.Taken != 12_200 || job.Cost != 2000 || c.earned() != 2*fullTrust {
		t.Fatalf("yesterday's request is %+v, %d credits", job, c.earned())
	}
}

func TestARequestWithoutACount(t *testing.T) {
	for _, required := range []bool{false, true} {
		client := newHolder(t)
		c, _ := newTokenChain(t, map[string]uint64{client.address: 1}, func(rules *ServiceRules) {
			rules.Models[2].Tokens.Required = required
		})
		job := c.counts(c.sends(client, "echo-1-medium", 0), nil)
		paid := uint64(200)
		if required {
			paid = 0
		}
		if job.Taken != 2000 || job.Usage != nil || c.earned() != paid {
			t.Fatalf("required %v: %+v earned %d", required, job, c.earned())
		}
		if got := c.account(client).Taken; got != 2000 {
			t.Fatalf("required %v: the day lost %d", required, got)
		}
	}
}

// All that a client's requests earn in a day is what its bandwidth gives it,
// however long the answers.
func TestADaysTokensEarnNoMoreThanTheBandwidth(t *testing.T) {
	client := newHolder(t)
	c, _ := newTokenChain(t, map[string]uint64{client.address: 1}, nil)
	for range 5 {
		c.counts(c.sends(client, "", 0), &TokenUsage{0, 16_000}) // 32.2 points each
	}
	account := c.account(client)
	if account.Taken != 161_000 || account.Spent[ServiceChat] != 100_000 || c.earned() != 100*fullTrust {
		t.Fatalf("after five long answers: %+v, %d credits", account, c.earned())
	}
	// Chat goes on, unpaid; a picture does not.
	if job := c.counts(c.sends(client, "", 0), &TokenUsage{10, 10}); job.Status != JobCompleted || job.Cost != 0 {
		t.Fatalf("a question past the day is %+v", job)
	}
	body := ask(ServiceChat)
	body.Model = "echo-1-image"
	c.refused(1000, "a picture past the day", client.pays(body))
}

func TestAPictureCostsTheSameWithAnyCount(t *testing.T) {
	client := newHolder(t)
	c, _ := newTokenChain(t, map[string]uint64{client.address: 1}, nil)
	for turn, used := range []*TokenUsage{{InputTokens: 9, OutputTokens: 9000}, nil} {
		job := c.counts(c.sends(client, "echo-1-image", 40), used)
		if job.Taken != 50_000 || c.earned() != uint64(turn+1)*50*fullTrust {
			t.Fatalf("a picture is %+v, %d credits", job, c.earned())
		}
	}
}

// A failed request gives everything back, its long input too.
func TestAFailedRequestCostsNoTokens(t *testing.T) {
	client := newHolder(t)
	c, _ := newTokenChain(t, map[string]uint64{client.address: 1}, nil)
	id := c.sends(client, "", 80_000)
	if job := c.jobByID(id); job.Taken != 200+8000 {
		t.Fatalf("a long input is expected to cost %d", job.Taken)
	}
	c.must(1000, nil, c.alpha.submits(&DeclineService{Request: id}))
	if job, account := c.jobByID(id), c.account(client); job.Status != JobFailed || account.Taken != 0 || account.Open != 0 {
		t.Fatalf("%+v leaves %+v", job, account)
	}
}

// Two clients with the same bandwidth who never stop asking get the same number
// of tokens and not of questions, and one with twice as much gets twice as many.
func TestTheLineIsSharedByTokens(t *testing.T) {
	short, long, wealthy := newHolder(t), newHolder(t), newHolder(t)
	c, _ := newTokenChain(t, map[string]uint64{short.address: 1, long.address: 1, wealthy.address: 2}, nil)
	uses := map[string]TokenUsage{short.address: {100, 80}, long.address: {15_000, 6_000}, wealthy.address: {400, 320}}
	clients := []holder{short, long, wealthy}
	for _, client := range clients {
		c.sends(client, "", 0)
		c.sends(client, "", 0)
	}
	got, answered := map[string]uint64{}, map[string]int{}
	for turn := range 240 {
		if turn%60 == 59 {
			c.must(1000, nil, c.alpha.submits(&ProviderHeartbeat{Provider: "alpha"}))
		}
		var id Hash
		for _, entry := range c.state.store.WorkingEntries([]byte(openJobPrefix + "alpha/")) {
			id, _ = ParseHash(strings.TrimPrefix(string(entry.Key), openJobPrefix+"alpha/"))
		}
		if id.IsZero() {
			c.must(1000, nil)
			continue
		}
		used := uses[c.jobByID(id).Client]
		job := c.counts(id, &used)
		got[job.Client] += job.Taken
		answered[job.Client]++
		for _, client := range clients {
			if client.address == job.Client {
				c.sends(client, "", 0)
			}
		}
	}
	most := uint64(18_200) // the longest answer there is here
	if apart := max(got[short.address], got[long.address]) - min(got[short.address], got[long.address]); apart > 3*most {
		t.Fatalf("the same bandwidth got %d and %d", got[short.address], got[long.address])
	}
	if twice := got[wealthy.address]; twice+4*most < 2*got[short.address] || twice > 2*got[short.address]+4*most {
		t.Fatalf("twice the bandwidth got %d, once %d", twice, got[short.address])
	}
	if answered[short.address] < 20*answered[long.address] {
		t.Fatalf("answered %v", answered)
	}
}

// A finer unit is nobody's gain or loss: places in line are the same.
func TestAFinerUnitChangesNoPlaces(t *testing.T) {
	old, fine := thinkingRules(), tokenRules()
	for _, units := range []uint64{1, 3, 1000, 100_000_000} {
		for _, times := range []uint64{1, 2, 20} {
			if a, b := old.turns(times, units), fine.turns(times*1000, units); a != b {
				t.Fatalf("%d requests of a client with %d units: %d and %d", times, units, a, b)
			}
		}
	}
	if got := fine.points(1203); got != 1.203 {
		t.Fatalf("1203 is %g points", got)
	}
}

func TestTokenTermsAreBounded(t *testing.T) {
	for name, change := range map[string]func(*TokenTerms){
		"no base":              func(terms *TokenTerms) { terms.Base = 0 },
		"nothing counted":      func(terms *TokenTerms) { terms.MaxOutput = 0 },
		"too many tokens":      func(terms *TokenTerms) { terms.MaxInput = maxTokens + 1 },
		"a price past all":     func(terms *TokenTerms) { terms.Output = maxTokenPrice + 1 },
		"a request past price": func(terms *TokenTerms) { terms.MaxOutput, terms.Output = maxTokens, maxTokenPrice },
	} {
		rules := tokenRules()
		change(rules.Models[0].Tokens)
		if rules.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if err := tokenRules().Validate(); err != nil {
		t.Fatal(err)
	}
}
