package chain

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/sha3"

	"github.com/P-HOW/linkis/chain/l2"
)

func sights(sightings ...StakeSighting) *SightStake { return &SightStake{Sightings: sightings} }

// readsTo has the next block anchor at a later asset-layer block.
func (c *marketChain) readsTo(height uint64, events ...l2.Event) {
	c.anchor = &Anchor{Contract: testContract, Height: height, Hash: evmHash(height), Events: events}
}

func (c *marketChain) kept(prefix string) int {
	return len(c.state.store.WorkingEntries([]byte(prefix)))
}

func stakedAt(account string, units, block uint64) (StakeSighting, []l2.Event) {
	source := newFakeL2()
	source.contract = testContract
	source.stake(account, units, block)
	return StakeSighting{Account: account, Block: block, BlockHash: evmHash(block), Units: units}, source.events
}

func TestFreshStakeIsSpendableOnceAQuorumHasSeenIt(t *testing.T) {
	a, b, other := newHolder(t), newHolder(t), newHolder(t) // 30, 25 and 20 of 75
	alpha, client := newHolder(t), newHolder(t)
	c := newMarketChain(t, a, b, other)
	c.join("alpha", alpha, ServiceChat)
	head, _ := c.state.Anchor()
	at := head.Height + 90
	seen, events := stakedAt(client.address, 40, at)
	c.refused(1000, "a request from a wallet with no stake", client.pays(ask(ServiceChat)))

	c.must(1000, nil, a.submits(sights(seen)), other.submits(sights(seen)))
	c.refused(1000, "stake two thirds of the power has seen, which is not more than two thirds", client.pays(ask(ServiceChat)))
	before, _ := c.state.SeatSet()
	c.must(1000, nil, b.submits(sights(seen)), client.pays(ask(ServiceChat)))
	if after, _ := c.state.SeatSet(); after.Total() != before.Total() || after.Len() != before.Len() {
		t.Fatalf("a sighting moved voting power from %d to %d", before.Total(), after.Total())
	}
	if _, found, _ := c.state.Stake(client.address); found {
		t.Fatal("a sighting was written down as settled stake")
	}
	job := c.job(1)
	c.must(1000, nil, alpha.submits(done(job.ID)))
	c.must(1000, nil, client.pays(&ReviewService{Request: job.ID, Score: 5}))

	// The anchor arrives and has the same to say: nothing is left over, and
	// the client goes on as before.
	c.readsTo(at, events...)
	c.must(1000, nil, client.pays(ask(ServiceChat)))
	if left := c.kept(sightingPrefix) + c.kept(sightingVotePrefix); left != 0 {
		t.Fatalf("%d records of sightings are left after the anchor passed them", left)
	}
	if account, found, _ := c.state.Stake(client.address); !found || account.Units != 40 {
		t.Fatalf("the settled stake is %+v", account)
	}
	c.must(1000, nil, a.submits(sights(seen)))
	if left := c.kept(sightingVotePrefix); left != 0 {
		t.Fatal("a report on a block the anchor has read was written down")
	}
}

func TestStakeAForkTookBackIsWorthNothingOnceTheAnchorPasses(t *testing.T) {
	seat, alpha, client := newHolder(t), newHolder(t), newHolder(t)
	c := newMarketChain(t, seat)
	c.join("alpha", alpha, ServiceChat)
	head, _ := c.state.Anchor()
	seen, _ := stakedAt(client.address, 40, head.Height+90)
	c.must(1000, nil, seat.submits(sights(seen)))
	c.must(1000, nil, client.pays(ask(ServiceChat)))
	c.readsTo(seen.Block + 5)
	c.refused(1000, "stake the settled chain does not have", client.pays(ask(ServiceChat)))
	if left := c.kept(sightingPrefix) + c.kept(sightingVotePrefix); left != 0 {
		t.Fatalf("%d records are left", left)
	}
}

func TestSightingsOfTwoForksDoNotAddUp(t *testing.T) {
	a, b, other := newHolder(t), newHolder(t), newHolder(t)
	alpha, client := newHolder(t), newHolder(t)
	c := newMarketChain(t, a, b, other).clients(map[string]uint64{client.address: 1}).daily()
	c.join("alpha", alpha, ServiceChat)
	head, _ := c.state.Anchor()
	here, _ := stakedAt(client.address, 40, head.Height+90)
	there := here
	there.BlockHash = evmHash(1)
	more := here
	more.Units = 41
	c.must(1000, nil, a.submits(sights(here)), b.submits(sights(there)), other.submits(sights(more)))
	if c.kept(sightingPrefix) != 0 {
		t.Fatal("votes for different sightings were added up")
	}
	// The seats that were on the other side come round.
	c.must(1000, nil, b.submits(sights(here)), other.submits(sights(here)))
	held, found, _ := getRecord[StakeSighting](c.state, sightingPrefix+client.address)
	if !found || held != here {
		t.Fatalf("every seat sees %+v and the chain holds %+v", here, held)
	}

	// A newer block has the last word, even if an older one completes later.
	newest, _ := stakedAt(client.address, 90, head.Height+92)
	late, _ := stakedAt(client.address, 60, head.Height+91)
	c.must(1000, nil, a.submits(sights(late)), a.submits(sights(newest)), b.submits(sights(newest)), other.submits(sights(newest)))
	c.must(1000, nil, b.submits(sights(late)), other.submits(sights(late)))
	if held, _, _ = getRecord[StakeSighting](c.state, sightingPrefix+client.address); held != newest {
		t.Fatalf("the chain holds %+v, not the newest", held)
	}
	// The settled stake counts again once the anchor is past, whatever it says.
	c.readsTo(head.Height + 92)
	c.must(1000, nil)
	view, err := c.state.store.ViewAt(0)
	if err != nil {
		t.Fatal(err)
	}
	if standing, err := clientStanding(view, *c.genesis.market(), client.address, c.time); err != nil || standing.Units != 1 || standing.Left != 10 {
		t.Fatalf("after the anchor passed the client has %+v (%v)", standing, err)
	}
}

func TestOnlySeatsSightAndOnlyWithinReach(t *testing.T) {
	seat, client := newHolder(t), newHolder(t)
	c := newMarketChain(t, seat)
	c.must(1000, nil)
	head, _ := c.state.Anchor()
	seen, _ := stakedAt(client.address, 40, head.Height+90)
	c.refused(1000, "a client's word about its own stake", client.submits(sights(seen)))
	c.refused(1000, "the same from its wallet", client.pays(sights(seen)))
	far, _ := stakedAt(client.address, 40, head.Height+maxSightingAhead+1)
	c.refused(1000, "a block no seat can have reached", seat.submits(sights(far)))
	if c.kept(sightingVotePrefix) != 0 {
		t.Fatal("a refused report was written down")
	}
	upper := seen
	upper.Account = strings.ToUpper(seen.Account)
	none := seen
	none.Units = 0
	many := make([]StakeSighting, maxSightings+1)
	for index := range many {
		many[index] = seen
		many[index].Block += uint64(index)
	}
	for what, body := range map[string]*SightStake{"nothing": sights(), "the same twice": sights(seen, seen),
		"an address in capitals": sights(upper), "no stake": sights(none), "too many": sights(many...)} {
		if body.Validate() == nil {
			t.Errorf("a report of %s is valid", what)
		}
	}
	if err := sights(many[:maxSightings]...).Validate(); err != nil {
		t.Errorf("a full report is refused: %v", err)
	}
}

func TestSightingRuleIsScheduled(t *testing.T) {
	seat, alpha, client := newHolder(t), newHolder(t), newHolder(t)
	c := newMarketChain(t, seat)
	c.genesis.Params.Market.SightingsFrom = c.genesis.Time + hourMillis
	c.join("alpha", alpha, ServiceChat)
	head, _ := c.state.Anchor()
	seen, _ := stakedAt(client.address, 40, head.Height+90)
	c.refused(1000, "a sighting before the rule starts", seat.submits(sights(seen)))
	c.must(c.genesis.Time+hourMillis-c.time, nil, seat.submits(sights(seen)))
	if c.kept(sightingPrefix) != 1 {
		t.Fatal("the rule has started and the sighting did not count")
	}
}

func TestFrozenStakeStaysWorthless(t *testing.T) {
	sighting := StakeSighting{Block: 10, Units: 40}
	if got := clientUnits(StakeAccount{Units: 5, Frozen: true}, true, sighting, true, 9); got != 0 {
		t.Fatalf("frozen stake is worth %d units", got)
	}
	if got := clientUnits(StakeAccount{}, false, sighting, true, 9); got != 40 {
		t.Fatalf("a first stake sighted ahead of the anchor is worth %d units", got)
	}
	if got := clientUnits(StakeAccount{Units: 5}, true, sighting, true, 10); got != 5 {
		t.Fatalf("a sighting the anchor has passed still counts: %d units", got)
	}
}

// evmNode answers what a seat asks an asset-layer endpoint about stake.
type evmNode struct {
	mu    sync.Mutex
	head  uint64
	forks map[uint64]string
	logs  []map[string]any
	units map[string]uint64
	asked map[string]int
}

const (
	getBandwidth = "bandwidthOf(address)"
	getStaked    = "staked(address)"
)

// callOf is the start of the call data that asks for a getter.
func callOf(signature string) string {
	digest := sha3.NewLegacyKeccak256()
	digest.Write([]byte(signature))
	return "0x" + hex.EncodeToString(digest.Sum(nil)[:4])
}

func waitingIn(node *Node) []Tx {
	node.mempool.mu.Lock()
	defer node.mempool.mu.Unlock()
	var txs []Tx
	for _, digest := range node.mempool.order {
		txs = append(txs, node.mempool.byHash[digest])
	}
	return txs
}

func (e *evmNode) hash(block uint64) string {
	if hash, forked := e.forks[block]; forked {
		return hash
	}
	return evmHash(block)
}

func (e *evmNode) stake(account string, units, block uint64) {
	e.mu.Lock()
	defer e.mu.Unlock()
	topic, _ := l2.Topic(l2.Staked)
	unit, _ := new(big.Int).SetString(testUnit, 10)
	word := func(v *big.Int) string { return fmt.Sprintf("%064x", v) }
	e.logs = append(e.logs, map[string]any{"address": testContract, "blockNumber": fmt.Sprintf("0x%x", block),
		"topics":          []string{topic, "0x" + strings.Repeat("0", 24) + strings.TrimPrefix(account, "0x")},
		"data":            "0x" + word(new(big.Int).Mul(unit, new(big.Int).SetUint64(units))) + word(new(big.Int).SetUint64(units)) + word(big.NewInt(1797096167)),
		"transactionHash": evmHash(block + 1), "logIndex": "0x0"})
	e.units[strings.TrimPrefix(account, "0x")] = units
}

func (e *evmNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	var request struct {
		Method string `json:"method"`
		Params []any  `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&request)
	e.asked[request.Method]++
	answer := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": v}) }
	number := func(v any) (block uint64) { _, _ = fmt.Sscanf(v.(string), "0x%x", &block); return }
	switch request.Method {
	case "eth_blockNumber":
		answer(fmt.Sprintf("0x%x", e.head))
	case "eth_getBlockByNumber":
		answer(map[string]any{"hash": e.hash(number(request.Params[0])), "number": request.Params[0]})
	case "eth_getLogs":
		filter := request.Params[0].(map[string]any)
		out := []map[string]any{}
		for _, log := range e.logs {
			if block := number(log["blockNumber"]); filter["address"] == log["address"] && block >= number(filter["fromBlock"]) && block <= number(filter["toBlock"]) {
				log["blockHash"] = e.hash(block)
				out = append(out, log)
			}
		}
		answer(out)
	case "eth_call":
		data := request.Params[0].(map[string]any)["data"].(string)
		value := uint64(0)
		if len(data) >= 74 && (strings.HasPrefix(data, callOf(getBandwidth)) || strings.HasPrefix(data, callOf(getStaked))) {
			value = e.units[data[len(data)-40:]]
		}
		answer(fmt.Sprintf("0x%064x", value))
	default:
		answer(nil)
	}
}

func TestASeatReportsFreshStakeOnce(t *testing.T) {
	seat, first, second := newHolder(t), newHolder(t), newHolder(t)
	genesis := newMarketChain(t, seat).genesis
	genesis.Time = time.Now().UnixMilli() - 10_000
	anchor := genesis.Anchor.Height
	evm := &evmNode{head: anchor + 50, forks: map[uint64]string{}, units: map[string]uint64{}, asked: map[string]int{}}
	server := httptest.NewServer(evm)
	defer server.Close()
	node, err := NewNode(NodeConfig{Genesis: genesis, Home: t.TempDir(), Listen: "127.0.0.1:0", EVMEndpoint: server.URL,
		Seat: seat.seat("").ID(), Key: seat.priv, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { node.Close() })
	if err := node.recover(); err != nil {
		t.Fatal(err)
	}
	apply := func(height uint64, parent Hash, txs []Tx) Hash {
		assembled := block(t, Header{Height: height, Parent: parent, Time: time.Now().UnixMilli()}, txs, stillAnchor(genesis.Anchor))
		commitBlock(t, node.state, genesis, assembled)
		return assembled.Header.BlockHash()
	}
	parent := apply(1, ZeroHash, nil)
	look := func() []Tx {
		t.Helper()
		if err := node.reportAhead(context.Background(), MarketSchedule{}); err != nil {
			t.Fatal(err)
		}
		return waitingIn(node)
	}

	evm.stake(first.address, 40, anchor+49)
	if txs := look(); len(txs) != 0 {
		t.Fatal("stake one block deep was reported")
	}
	evm.head++
	txs := look()
	if len(txs) != 1 {
		t.Fatalf("%d reports of one stake", len(txs))
	}
	body, err := txs[0].Decode()
	want := StakeSighting{Account: first.address, Block: anchor + 49, BlockHash: evmHash(anchor + 49), Units: 40}
	if err != nil || len(body.(*SightStake).Sightings) != 1 || body.(*SightStake).Sightings[0] != want {
		t.Fatalf("reported %+v (%v), want %+v", body, err, want)
	}
	logs, calls := evm.asked["eth_getLogs"], evm.asked["eth_call"]
	if len(look()) != 1 || evm.asked["eth_getLogs"] != logs || evm.asked["eth_call"] != calls {
		t.Fatal("a second look at the same head read or reported again")
	}

	// A second client stakes; only it is reported. Once the votes are in a
	// block nothing is left to say.
	evm.stake(second.address, 7, anchor+50)
	evm.head++
	if txs = look(); len(txs) != 2 {
		t.Fatalf("%d reports of two stakes", len(txs))
	}
	parent = apply(2, parent, txs)
	node.mempool.Remove(txs)
	node.sightings.sent = nil
	if txs = look(); len(txs) != 0 {
		t.Fatal("a seat reported what its votes already say")
	}
	view, _ := node.store.ViewAt(0)
	if standing, err := clientStanding(view, *node.config.Genesis.market(), second.address, time.Now().UnixMilli()); err != nil || standing.Units != 7 || standing.Sighting == nil {
		t.Fatalf("the second client has %+v (%v)", standing, err)
	}

	// A fork moves the block: what was said about the old one is said again
	// about the new.
	evm.forks[anchor+50] = evmHash(3)
	evm.head++
	if txs = look(); len(txs) != 1 {
		t.Fatalf("%d reports after a fork", len(txs))
	}
	if body, _ = txs[0].Decode(); body.(*SightStake).Sightings[0].BlockHash != evmHash(3) {
		t.Fatalf("after a fork the seat still says %+v", body)
	}
}

func TestAClientIsToldWhyBeforeItsRequestTakesUpABlock(t *testing.T) {
	seat, alpha, client, stranger := newHolder(t), newHolder(t), newHolder(t), newHolder(t)
	c := newMarketChain(t, seat).clients(map[string]uint64{client.address: 2, stranger.address: 1}).daily()
	// The answers go by the clock's day, so the blocks have to be in it too.
	now := time.Now().UnixMilli()
	c.genesis.Time = max(now-60_000, now-now%dayMillis)
	c.time = c.genesis.Time
	c.join("alpha", alpha, ServiceChat, ServiceImage)
	said := func(by holder, body TxBody) string {
		t.Helper()
		view, err := c.state.store.ViewAt(0)
		if err != nil {
			t.Fatal(err)
		}
		item := by.pays(body)
		tx, err := NewTx(testChainID, item.signer, 0, body, item.sign)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := marketStanding(view, c.genesis.market(), tx, body); err != nil {
			return err.Error()
		} else if !ok {
			return "no standing"
		}
		return ""
	}
	expect := func(got, want string) {
		t.Helper()
		if (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Fatalf("said %q, want %q", got, want)
		}
	}
	expect(said(client, ask(ServiceImage)), "")
	expect(said(client, ask("music")), "music is not a registered service")
	expect(said(client, ask(ServiceVideo)), "20 of its 20 points left today, and video costs 100")
	expect(said(newHolder(t), ask(ServiceChat)), "has no bandwidth")

	c.must(1000, nil, client.pays(ask(ServiceImage)), client.pays(ask(ServiceChat)))
	image, chat := c.job(0).ID, c.job(1).ID
	expect(said(client, ask(ServiceImage)), "9 of its 20 points left today")
	expect(said(client, &ReviewService{Request: chat, Score: 5}), "only completed work can be reviewed")
	c.must(1000, nil, alpha.submits(done(chat)))
	expect(said(stranger, &ReviewService{Request: chat, Score: 5}), "was made by")
	expect(said(client, &ReviewService{Request: chat, Score: 5}), "")
	c.must(1000, nil, client.pays(&ReviewService{Request: chat, Score: 5}))
	expect(said(client, &ReviewService{Request: chat, Score: 4}), "has been reviewed")
	expect(said(client, &ReviewService{Request: HashBytes([]byte("none")), Score: 4}), "there is no request")
	expect(said(client, &ReviewService{Request: image, Score: 4}), "only completed work")

	view, _ := c.state.store.ViewAt(0)
	standing, err := clientStanding(view, *c.genesis.market(), client.address, c.time)
	if err != nil || standing.Limit != 20 || standing.Used != 11 || standing.Left != 9 || standing.Settled == nil || standing.Sighting != nil {
		t.Fatalf("the client stands at %+v (%v)", standing, err)
	}
	tomorrow, err := clientStanding(view, *c.genesis.market(), client.address, standing.ResetsAt)
	if err != nil || tomorrow.Used != 0 || tomorrow.Left != 20 {
		t.Fatalf("the next day it stands at %+v (%v)", tomorrow, err)
	}
}
