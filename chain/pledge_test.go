package chain

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/P-HOW/linkis/chain/journal"
)

const (
	testStellar      = "CDVT6FEVHFRV4JDAA3Q4EXDBD33OS5SAYFISAEXPCVE4SOC3DTZF33NY"
	otherStellar     = "CAGGIUZAREOX2MWSIRYMDYD6VWIZ2CUGOVOSCRTZLVW32XGG7P4YONCT"
	testPledgeVault  = "0x9b3c3adf100258a2e4d3f9fb45065dc528651a11"
	hundredXLM       = 1_000_000_000
	oneHundredthEth  = "10000000000000000"
	fiveHundredthEth = "50000000000000000"
)

// pledging are the opening rules with two tokens that can be pledged.
func pledging(rules ServiceRules, change func(*PledgeTerms)) ServiceRules {
	terms := PledgeTerms{PerUnit: 1, Assets: []PledgeAsset{
		{ID: "eth", Network: "evm", Contract: testPledgeVault, Unit: oneHundredthEth},
		{ID: "xlm", Network: "stellar", Contract: testStellar, Unit: fmt.Sprint(hundredXLM)},
	}}
	if change != nil {
		change(&terms)
	}
	rules.Pledges = &terms
	return rules
}

// xlm is a report of what accounts have in XLM, in units of a hundred.
func xlm(first uint64, entries ...journal.Entry) *SightPledges {
	return &SightPledges{Asset: "xlm", Contract: testStellar, First: first, Entries: entries}
}

func holds(client holder, units int) journal.Entry {
	return journal.Entry{Account: client.address, Total: fmt.Sprint(units * hundredXLM)}
}

func (c *marketChain) journalOf(asset string) PledgeJournal {
	c.t.Helper()
	read, _, err := getRecord[PledgeJournal](c.state, pledgeJournalPrefix+asset)
	if err != nil {
		c.t.Fatal(err)
	}
	return read
}

func TestSeatsReadAJournalTogetherAndInOrder(t *testing.T) {
	a, b, d, liar := newHolder(t), newHolder(t), newHolder(t), newHolder(t)
	one, two := newHolder(t), newHolder(t)
	c := newMarketChain(t, a, b, d, liar).clients(map[string]uint64{one.address: 5, two.address: 5})
	c.must(1000, nil)
	c.refused(1000, "a report before the rules know the token", a.submits(xlm(1, holds(one, 1))))
	rules := pledging(defaultServiceRules(), nil)
	c.must(1000, nil, a.submits(&VoteRules{Rules: rules}), b.submits(&VoteRules{Rules: rules}), d.submits(&VoteRules{Rules: rules}))

	// Two of four seats are not a quorum, nor is a third that says otherwise
	// about the first entry, whatever they agree on further along.
	c.must(1000, nil, a.submits(xlm(1, holds(one, 3), holds(two, 2))), b.submits(xlm(1, holds(one, 3), holds(two, 2))),
		liar.submits(xlm(1, holds(one, 900), holds(two, 2))))
	if read := c.journalOf("xlm"); read.Read != 0 || c.kept(pledgePrefix) != 0 {
		t.Fatalf("without a quorum the chain has read %+v", read)
	}
	// The third honest seat settles both, and nothing of the votes is left.
	c.must(1000, nil, d.submits(xlm(1, holds(one, 3))))
	if read := c.journalOf("xlm"); read != (PledgeJournal{Contract: testStellar, Read: 2, Accounts: 2, Total: fmt.Sprint(5 * hundredXLM)}) {
		t.Fatalf("the chain has read %+v", read)
	}
	if left := c.kept(pledgeVotePrefix); left != 0 {
		t.Fatalf("%d votes are left", left)
	}
	c.refused(1000, "a gap", a.submits(xlm(4, holds(one, 1))))
	c.refused(1000, "somebody who holds no seat", newHolder(t).submits(xlm(3, holds(one, 1))))
	c.refused(1000, "another contract", a.submits(&SightPledges{Asset: "xlm", Contract: otherStellar, First: 3, Entries: []journal.Entry{holds(one, 1)}}))
	c.refused(1000, "another token", a.submits(&SightPledges{Asset: "doge", Contract: testStellar, First: 3, Entries: []journal.Entry{holds(one, 1)}}))

	// A late report of what is settled changes nothing. Then one takes its
	// stake back and two adds to its own.
	c.must(1000, nil, liar.submits(xlm(1, holds(one, 900), holds(two, 900))))
	last := []journal.Entry{holds(one, 0), holds(two, 4), holds(newHolder(t), 0)}
	c.must(1000, nil, a.submits(xlm(3, last...)), b.submits(xlm(2, append([]journal.Entry{holds(two, 2)}, last...)...)), d.submits(xlm(3, last...)))
	if read := c.journalOf("xlm"); read.Read != 5 || read.Accounts != 1 || read.Total != fmt.Sprint(4*hundredXLM) {
		t.Fatalf("the chain has read %+v", read)
	}
	if left := c.kept(pledgePrefix) + c.kept(pledgeVotePrefix); left != 1 {
		t.Fatalf("%d records are left of one stake", left)
	}
	if standing := c.standing(two); standing.Units != 5 || standing.Pledged != 4 {
		t.Fatalf("the client has %+v", standing)
	}
}

func TestPledgesCountBesideLINKISAndNoFurther(t *testing.T) {
	small, rich, none := newHolder(t), newHolder(t), newHolder(t)
	c, seat := newTokenChain(t, map[string]uint64{small.address: 1, rich.address: 9}, func(rules *ServiceRules) {
		*rules = pledging(*rules, nil)
		rules.Models[0].MinUnits = 10
	})
	c.must(1000, nil, seat.submits(xlm(1, holds(small, 500), holds(rich, 2), holds(none, 500))),
		seat.submits(&SightPledges{Asset: "eth", Contract: testPledgeVault, First: 1, Entries: []journal.Entry{{Account: rich.address, Total: fiveHundredthEth}}}))
	for _, one := range []struct {
		client        holder
		own, pledged  uint64
		limit         float64
		tokens, units int
	}{{small, 1, 1, 200, 1, 500}, {rich, 9, 7, 1600, 2, 5}, {none, 0, 0, 0, 1, 500}} {
		got := c.standing(one.client)
		if got.Units != one.own || got.Pledged != one.pledged || got.Today.Limit != one.limit || len(got.Pledges) != one.tokens || got.Pledges[0].Units != uint64(one.units) {
			t.Fatalf("the client has %+v and today %+v", got, got.Today)
		}
	}
	// It opens neither the chain nor a model that asks for a stake.
	c.refused(1000, "a client with nothing in LINKIS", none.pays(ask(ServiceChat)))
	high := ask(ServiceChat)
	high.Model = "echo-1-high"
	c.refused(1000, "a model for ten units", rich.pays(high))

	// It widens the day of a client: two pictures of fifty points and then two
	// more, but the provider earns for the first two alone.
	for turn := range 4 {
		id := c.sends(small, "echo-1-image", 10)
		if job := c.counts(id, nil); (job.Cost != 0) != (turn < 2) {
			t.Fatalf("picture %d earns %d", turn, job.Cost)
		}
	}
	fifth := ask(ServiceChat)
	fifth.Model = "echo-1-image"
	c.refused(1000, "a fifth picture", small.pays(fifth))
	if got := c.earned(); got != 2*50*fullTrust {
		t.Fatalf("four pictures earned %d credits", got)
	}
}

func TestPledgesMoveAClientForwardInLine(t *testing.T) {
	turn := func(pledged int) uint64 {
		client := newHolder(t)
		c, seat := newTokenChain(t, map[string]uint64{client.address: 2}, func(rules *ServiceRules) { *rules = pledging(*rules, nil) })
		c.must(1000, nil, seat.submits(xlm(1, holds(client, pledged))))
		id := c.sends(client, "", 1000)
		c.counts(id, &TokenUsage{InputTokens: 100, OutputTokens: 100})
		return c.account(client).Turn - c.jobByID(id).Start
	}
	if alone, double := turn(0), turn(2); alone != 2*double {
		t.Fatalf("a request moves a client back by %d, and by %d with as much again pledged", alone, double)
	}
}

func TestAnotherContractStartsAnew(t *testing.T) {
	client := newHolder(t)
	c, seat := newTokenChain(t, map[string]uint64{client.address: 3}, func(rules *ServiceRules) { *rules = pledging(*rules, nil) })
	var many []journal.Entry
	for number := range maxPledgeEntries {
		many = append(many, journal.Entry{Account: fmt.Sprintf("0x%040x", number+1), Total: "7"})
	}
	many[0] = holds(client, 2)
	rounds := uint64(maxPledgesCleared/maxPledgeEntries + 1)
	for round := range rounds {
		for index := range many {
			if round > 0 || index > 0 {
				many[index].Account = fmt.Sprintf("0x%040x", int(round)*maxPledgeEntries+index+1)
			}
		}
		c.must(1000, nil, seat.submits(xlm(round*maxPledgeEntries+1, many...)))
	}
	if read := c.journalOf("xlm"); read.Accounts != rounds*maxPledgeEntries || c.standing(client).Pledged != 2 {
		t.Fatalf("the chain has read %+v", read)
	}
	moved := pledging(tokenRules(), func(terms *PledgeTerms) { terms.Assets[1].Contract = otherStellar })
	there := &SightPledges{Asset: "xlm", Contract: otherStellar, First: 1, Entries: []journal.Entry{holds(client, 1)}}
	c.must(1000, nil, seat.submits(&VoteRules{Rules: moved}))
	c.refused(1000, "a report from the old contract", seat.submits(xlm(rounds*maxPledgeEntries+1, holds(client, 9))))
	c.must(1000, nil)
	if left := c.kept(pledgePrefix) + c.kept(pledgeJournalPrefix); left != 0 {
		t.Fatalf("%d records of the old contract are left", left)
	}
	c.must(1000, nil, seat.submits(there))
	if standing := c.standing(client); standing.Pledged != 1 || c.journalOf("xlm").Read != 1 {
		t.Fatalf("on the new contract the client has %+v", standing)
	}
	// Without pledges in the rules nothing counts and nothing stays.
	c.must(1000, nil, seat.submits(&VoteRules{Rules: tokenRules()}))
	c.must(1000, nil)
	if standing := c.standing(client); standing.Pledged != 0 || c.kept(pledgePrefix)+c.kept(pledgeJournalPrefix) != 0 {
		t.Fatalf("after pledges ended the client has %+v", standing)
	}
}

func TestPledgeTermsAndReportsThatMakeNoSense(t *testing.T) {
	if err := pledging(defaultServiceRules(), nil).Validate(); err != nil {
		t.Fatal(err)
	}
	for what, change := range map[string]func(*PledgeTerms){
		"nothing added":      func(p *PledgeTerms) { p.PerUnit = 0 },
		"too much added":     func(p *PledgeTerms) { p.PerUnit = 1001 },
		"no tokens":          func(p *PledgeTerms) { p.Assets = nil },
		"out of order":       func(p *PledgeTerms) { p.Assets[0], p.Assets[1] = p.Assets[1], p.Assets[0] },
		"twice":              func(p *PledgeTerms) { p.Assets[1].ID = "eth" },
		"no unit":            func(p *PledgeTerms) { p.Assets[0].Unit = "0" },
		"a unit of nothing":  func(p *PledgeTerms) { p.Assets[0].Unit = "" },
		"a unit spelled odd": func(p *PledgeTerms) { p.Assets[0].Unit = "+5" },
		"another network":    func(p *PledgeTerms) { p.Assets[0].Network = "tron" },
		"the wrong network":  func(p *PledgeTerms) { p.Assets[0].Network = "stellar" },
		"upper case":         func(p *PledgeTerms) { p.Assets[0].Contract = "0x" + strings.ToUpper(testPledgeVault[2:]) },
		"a mistyped address": func(p *PledgeTerms) { p.Assets[1].Contract = testStellar[:55] + "A" },
	} {
		if err := pledging(defaultServiceRules(), change).Validate(); err == nil {
			t.Fatalf("terms with %s were accepted", what)
		}
	}
	good := journal.Entry{Account: testPledgeVault, Total: "1"}
	for what, body := range map[string]SightPledges{
		"no entries":      {Asset: "xlm", Contract: testStellar, First: 1},
		"no number":       {Asset: "xlm", Contract: testStellar, Entries: []journal.Entry{good}},
		"a huge number":   {Asset: "xlm", Contract: testStellar, First: 1<<64 - 1, Entries: []journal.Entry{good}},
		"no contract":     {Asset: "xlm", First: 1, Entries: []journal.Entry{good}},
		"a path":          {Asset: "xlm/../eth", Contract: testStellar, First: 1, Entries: []journal.Entry{good}},
		"a debt":          {Asset: "xlm", Contract: testStellar, First: 1, Entries: []journal.Entry{{Account: testPledgeVault, Total: "-1"}}},
		"leading zeroes":  {Asset: "xlm", Contract: testStellar, First: 1, Entries: []journal.Entry{{Account: testPledgeVault, Total: "01"}}},
		"no address":      {Asset: "xlm", Contract: testStellar, First: 1, Entries: []journal.Entry{{Account: "bob", Total: "1"}}},
		"too many at all": {Asset: "xlm", Contract: testStellar, First: 1, Entries: make([]journal.Entry, maxPledgeEntries+1)},
	} {
		if err := body.Validate(); err == nil {
			t.Fatalf("a report with %s was accepted", what)
		}
	}
}

// The first entry of testStellar's journal, as Stellar's test network keeps it.
const (
	firstPledgeKey = "AAAABgAAAAHrPxSVOWNeJGAG4cJcYR726XZAwVEgEu8VSck4WxzyXQAAABAAAAABAAAAAgAAAA8AAAAFRW50cnkAAAAAAAAFAAAAAAAAAAEAAAAB"
	firstPledge    = "AAAABgAAAAAAAAAB6z8UlTljXiRgBuHCXGEe9ul2QMFRIBLvFUnJOFsc8l0AAAAQAAAAAQAAAAIAAAAPAAAABUVudHJ5AAAAAAAABQAAAAAAAAABAAAAAQAAABEAAAABAAAAAgAAAA8AAAAHYWNjb3VudAAAAAANAAAAFLdlOyjKo/e4D9f5WyPRggqtHk6FAAAADwAAAAV0b3RhbAAAAAAAAAoAAAAAAAAAAAAAAABZaC8A"
)

func TestASeatReportsWhatItReadsInEachJournal(t *testing.T) {
	seat, client := newHolder(t), newHolder(t)
	genesis := newMarketChain(t, seat).genesis
	genesis.Time = time.Now().UnixMilli() - 10_000
	pad := func(text string) string { return strings.Repeat("0", 64-len(text)) + text }
	evm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch text := string(body); {
		case strings.Contains(text, "eth_blockNumber"):
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":"0xbc6146"}`)
		case strings.Contains(text, callOf("journal(uint256,uint256)")):
			// Five blocks behind the head.
			if !strings.Contains(text, `"0xbc6141"`) || !strings.Contains(text, testPledgeVault) || !strings.Contains(text, pad("1")+pad("20")) {
				t.Errorf("the seat asked %s", text)
			}
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":"0x`+pad("20")+pad("1")+pad(client.address[2:])+pad("b1a2bc2ec50000")+`"}`)
		default:
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":"0x0"}`)
		}
	}))
	defer evm.Close()
	var down atomic.Bool
	ledger := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		body, _ := io.ReadAll(r.Body)
		entries := ""
		if strings.Contains(string(body), firstPledgeKey) {
			entries = `{"key":"` + firstPledgeKey + `","xdr":"` + firstPledge + `"}`
		}
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"entries":[`+entries+`]}}`)
	}))
	defer ledger.Close()
	node, err := NewNode(NodeConfig{Genesis: genesis, Home: t.TempDir(), Listen: "127.0.0.1:0", EVMEndpoint: evm.URL, StellarEndpoint: ledger.URL,
		Seat: seat.seat("").ID(), Key: seat.priv, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { node.Close() })
	if err := node.recover(); err != nil {
		t.Fatal(err)
	}
	parent, height := ZeroHash, uint64(0)
	apply := func(txs ...Tx) {
		t.Helper()
		height++
		assembled := block(t, Header{Height: height, Parent: parent, Time: time.Now().UnixMilli()}, txs, stillAnchor(genesis.Anchor))
		commitBlock(t, node.state, genesis, assembled)
		parent = assembled.Header.BlockHash()
		node.mempool.Remove(txs)
	}
	look := func() (reports []*SightPledges, txs []Tx) {
		t.Helper()
		if err := node.reportPledges(context.Background()); err != nil {
			t.Fatal(err)
		}
		txs = waitingIn(node)
		for _, tx := range txs {
			body, err := tx.Decode()
			if err != nil {
				t.Fatal(err)
			}
			reports = append(reports, body.(*SightPledges))
		}
		return reports, txs
	}
	apply()
	if reports, _ := look(); len(reports) != 0 {
		t.Fatal("a seat reported tokens the rules do not name")
	}
	item := seat.submits(&VoteRules{Rules: pledging(defaultServiceRules(), nil)})
	vote, err := NewTx(testChainID, item.signer, 0, item.body, item.sign)
	if err != nil {
		t.Fatal(err)
	}
	apply(vote)

	// While Stellar does not answer, the other journal is read all the same.
	down.Store(true)
	if err := node.reportPledges(context.Background()); err == nil || !strings.Contains(err.Error(), "journal of xlm") {
		t.Fatalf("an endpoint that is down reads %v", err)
	}
	if txs := waitingIn(node); len(txs) != 1 {
		t.Fatalf("%d reports with one network down", len(txs))
	}
	down.Store(false)
	reports, txs := look()
	if len(reports) != 2 || reports[0].Asset != "eth" || reports[0].Entries[0] != (journal.Entry{Account: client.address, Total: fiveHundredthEth}) ||
		reports[1].Asset != "xlm" || len(reports[1].Entries) != 1 || reports[1].Entries[0].Total != "1500000000" {
		t.Fatalf("the seat reported %+v", reports)
	}
	if again, _ := look(); len(again) != 2 {
		t.Fatal("the seat said the same twice")
	}
	apply(txs...)
	view, err := node.store.ViewAt(0)
	if err != nil {
		t.Fatal(err)
	}
	for _, asset := range []string{"eth", "xlm"} {
		if read, _, err := committedRecord[PledgeJournal](view, pledgeJournalPrefix+asset); err != nil || read.Read != 1 || read.Accounts != 1 {
			t.Fatalf("of %s the chain has read %+v (%v)", asset, read, err)
		}
	}
}

func TestSeatsStartWithDifferentEndpoints(t *testing.T) {
	first := map[string]bool{}
	for range 40 {
		endpoints := strings.Split(stellarEndpoints(newHolder(t).seat("").ID()), ",")
		if len(endpoints) != 3 {
			t.Fatalf("a seat has %v", endpoints)
		}
		first[endpoints[0]] = true
	}
	if len(first) != 3 {
		t.Fatalf("forty seats start with %v", first)
	}
}
