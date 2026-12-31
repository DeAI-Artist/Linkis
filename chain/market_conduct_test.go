package chain

import (
	"strings"
	"testing"
	"time"
)

// blocks has alpha refuse the content of what it is working on.
func (c lineChain) blocks() Job {
	c.t.Helper()
	job := c.at("alpha")
	c.must(1000, nil, c.alpha.submits(&DeclineService{Request: job.ID, Blocked: true}), c.alpha.submits(&ProviderHeartbeat{Provider: "alpha"}))
	return c.jobByID(job.ID)
}

func (c *marketChain) standing(client holder) ClientStanding {
	c.t.Helper()
	view, err := c.state.store.ViewAt(0)
	if err != nil {
		c.t.Fatal(err)
	}
	standing, err := clientStanding(view, *c.genesis.market(), client.address, c.time)
	if err != nil {
		c.t.Fatal(err)
	}
	return standing
}

func TestThreeRefusalsForContentSuspendAClient(t *testing.T) {
	rude, polite := newHolder(t), newHolder(t)
	c := newLineChain(t, map[string]uint64{rude.address: 9, polite.address: 1})
	for count := 1; count <= 2; count++ {
		c.asks(rude)
		if job := c.blocks(); job.Status != JobFailed || !job.Blocked || len(job.Tried) != 1 {
			t.Fatalf("a refused request is %+v", job)
		}
		if got := c.standing(rude); got.Blocked != count || got.SuspendedUntil != 0 {
			t.Fatalf("after %d refusals: %+v", count, got)
		}
	}
	if account := c.account(rude); account.Spent[ServiceChat] != 2 || account.Open != 0 || account.Turn == 0 {
		t.Fatalf("refused requests are paid for, but the account is %+v", account)
	}
	// The third ends it, with what else the client has in line.
	c.asks(rude, rude, rude, polite)
	if c.waiting() != 3 {
		t.Fatalf("%d wait", c.waiting())
	}
	c.blocks()
	if c.waiting() != 0 || c.at("alpha").Client != polite.address || c.account(rude).Open != 0 {
		t.Fatalf("%d wait, alpha works for %s, the account is %+v", c.waiting(), c.at("alpha").Client, c.account(rude))
	}
	until := c.standing(rude).SuspendedUntil
	if until != c.time+blockedPause {
		t.Fatalf("suspended until %d at %d", until, c.time)
	}
	view, _ := c.state.store.ViewAt(0)
	if err := couldApply(view, rude.address, c.standing(rude), ask(ServiceChat)); err == nil || !strings.Contains(err.Error(), "is suspended until ") {
		t.Fatalf("a node says %v", err)
	}
	c.refused(1000, "a request while suspended", rude.pays(ask(ServiceChat)))
	c.next()
	c.asks(polite)
	c.next()
	// It ends by itself, and with a clean slate.
	c.beats(blockedPause, map[string]holder{"alpha": c.alpha})
	if got := c.standing(rude); got.SuspendedUntil != 0 || got.Blocked != 0 {
		t.Fatalf("three days later: %+v", got)
	}
	c.asks(rude)
	c.blocks()
	if got := c.standing(rude); got.SuspendedUntil != 0 || got.Blocked != 1 {
		t.Fatalf("one more refusal after that: %+v", got)
	}
	c.empty(rude, polite)
}

func TestRefusalsAreForgottenAfterADay(t *testing.T) {
	client := newHolder(t)
	c := newLineChain(t, map[string]uint64{client.address: 1})
	for range 4 {
		c.asks(client)
		c.blocks()
		c.beats(blockedWindow/2, map[string]holder{"alpha": c.alpha})
	}
	if got := c.standing(client); got.SuspendedUntil != 0 {
		t.Fatalf("a refusal every twelve hours: %+v", got)
	}
}

func TestARefusalForContentGoesToNobodyElse(t *testing.T) {
	seat, a, b, client := newHolder(t), newHolder(t), newHolder(t), newHolder(t)
	c := newMarketChain(t, seat).clients(map[string]uint64{client.address: 1})
	c.join("alpha", a, ServiceChat)
	c.join("beta", b, ServiceChat)
	by := map[string]holder{"alpha": a, "beta": b}
	id := c.asks(client)[0]
	had := c.jobByID(id).Provider
	for name, holder := range by {
		if name != had {
			c.refused(1000, "a report on another provider's request", holder.submits(&DeclineService{Request: id, Blocked: true}))
		}
	}
	c.must(1000, nil, by[had].submits(&DeclineService{Request: id, Blocked: true}))
	if job := c.jobByID(id); job.Status != JobFailed || len(job.Tried) != 1 {
		t.Fatalf("a request refused for its content is %+v", job)
	}
	c.refused(1000, "a second report on one request", by[had].submits(&DeclineService{Request: id, Blocked: true}))
}

func TestRefusedContentCountsFromItsStart(t *testing.T) {
	client := newHolder(t)
	c := newLineChain(t, map[string]uint64{client.address: 1})
	c.genesis.Params.Market.ConductFrom = c.genesis.Time + time.Hour.Milliseconds()
	id := c.asks(client)[0]
	c.refused(1000, "a report before the rule", c.alpha.submits(&DeclineService{Request: id, Blocked: true}))
	c.must(1000, nil, c.alpha.submits(&DeclineService{Request: id}))
	c.beats(time.Hour.Milliseconds(), map[string]holder{"alpha": c.alpha})
	c.asks(client)
	c.blocks()
	if got := c.standing(client).Blocked; got != 1 {
		t.Fatalf("%d refusals are counted", got)
	}
}
