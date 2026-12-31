package chain

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/sha3"
)

const testRevivalRound = 1_300_000

func revivedLedger(t *testing.T, height uint64) *SignState {
	t.Helper()
	ledger := &SignState{path: filepath.Join(t.TempDir(), SignStateFile), known: true,
		record: signRecord{Height: height, Votes: []Vote{}, Revival: &Revival{At: 1, Round: testRevivalRound}}}
	if err := ledger.save(); err != nil {
		t.Fatal(err)
	}
	return ledger
}

// A seat that was brought back never signs at a round its former self can have
// signed at, at any height, also after it has been started again.
func TestARevivedSeatRefusesTheRoundsOfItsFormerSelf(t *testing.T) {
	ledger := revivedLedger(t, 7)
	for height := uint64(7); height <= 9; height++ {
		if _, _, err := ledger.Prior(height, testRevivalRound-1, Prevote); !errors.Is(err, ErrMayHaveSigned) {
			t.Fatalf("height %d, a round before the revival: %v", height, err)
		}
		if err := ledger.Record(Vote{Height: height, Round: testRevivalRound, Type: Prevote}); err != nil {
			t.Fatal(err)
		}
		reopened, err := OpenSignState(ledger.path, 3)
		if err != nil {
			t.Fatal(err)
		}
		if reopened.FirstRound() != testRevivalRound {
			t.Fatalf("after height %d the seat begins at round %d", height, reopened.FirstRound())
		}
		if _, voted, err := reopened.Prior(height, testRevivalRound, Prevote); err != nil || !voted {
			t.Fatalf("height %d: the vote was forgotten: %v", height, err)
		}
		ledger = reopened
	}
	if err := ledger.Bind(12, Binding{}); err != nil {
		t.Fatal(err)
	}
	if ledger.FirstRound() != testRevivalRound {
		t.Fatal("a binding at a later height forgot the revival")
	}
}

// A set that was brought back decides height after height, and with it goes a
// node that does not vote and knows of no revival.
func TestARevivedSetBeginsEveryHeightLate(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	net := newNetworkWith(t, founders, nil, func(index int, _ *node, config *EngineConfig) {
		if index == 3 {
			config.Key, config.Seat = nil, ""
			return
		}
		config.Votes = revivedLedger(t, 0)
	})
	net.start()
	net.runTo(6)
	for index, participant := range net.nodes {
		if participant.lastCommit == nil {
			t.Fatalf("node %d has no commit", index)
		}
		if round := participant.lastCommit.Round; round < testRevivalRound {
			t.Fatalf("node %d decided at round %d", index, round)
		}
	}
	if first := net.nodes[0].engine; first.wait(StepPropose, testRevivalRound) != DefaultTimeouts().Propose {
		t.Fatalf("a revived set waits %s at the start of a height", first.wait(StepPropose, testRevivalRound))
	}
	if bystander := net.nodes[3].engine; bystander.wait(StepPropose, testRevivalRound) > time.Minute {
		t.Fatalf("a node that does not vote waits %s", bystander.wait(StepPropose, testRevivalRound))
	}
	if len(net.faults) != 0 {
		t.Fatalf("%d reports of equivocation", len(net.faults))
	}
}

// Seats go down with a height half decided and all come back from a copy that
// lacks it. Their second votes on it prove nothing against them.
func TestDecidingALostHeightAgainIsNoEquivocation(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	old := newNetwork(t, founders, nil)
	old.start()
	old.runTo(1)
	revived := newNetworkWith(t, founders, nil, func(_ int, _ *node, config *EngineConfig) { config.Votes = revivedLedger(t, 0) })
	revived.clock = old.clock + 604_800_000
	revived.start()
	revived.runTo(1)
	before, after := old.nodes[0].lastCommit, revived.nodes[0].lastCommit
	if before.Block == after.Block {
		t.Fatal("the test needs two different blocks")
	}
	// Two votes are evidence only at the same height and round.
	if before.Height != after.Height || before.Round >= after.Round {
		t.Fatalf("height %d was decided at round %d and again at round %d", before.Height, before.Round, after.Round)
	}
}

func TestRevivingAHomeProvesItWholeFirst(t *testing.T) {
	recorded := buildRecordedChain(t)
	genesis, top := recorded.net.genesis, recorded.blocks.Height()
	want := recorded.records[top].Block.Header
	if err := errors.Join(recorded.blocks.Close(), recorded.store.Close()); err != nil {
		t.Fatal(err)
	}
	// What the seat had signed goes; a home is a copy of someone else's.
	path := filepath.Join(recorded.home, SignStateFile)
	if err := os.WriteFile(path, []byte(fmt.Sprintf(`{"height":%d,"votes":[]}`, top+3)), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.UnixMilli(want.Time + 7*dayMillis)
	home, err := ReviveHome(recorded.home, genesis, at)
	if err != nil {
		t.Fatal(err)
	}
	if home.Height != top || home.BlockHash != want.BlockHash() || home.StateRoot != want.StateRoot || len(home.Seats) != 4 {
		t.Fatalf("revived %+v, want block %d", home, top)
	}
	ledger, err := OpenSignState(path, 0)
	if err != nil {
		t.Fatal(err)
	}
	if round := uint32((at.UnixMilli() - genesis.Time) / 1000); ledger.FirstRound() != round || home.Revival.Round != round {
		t.Fatalf("heights begin at %d, want %d", ledger.FirstRound(), round)
	}
	if _, _, err := ledger.Prior(top, home.Revival.Round, Prevote); err == nil {
		if _, voted, _ := ledger.Prior(top+1, home.Revival.Round, Prevote); voted {
			t.Fatal("a vote from before came along")
		}
	}
	// Again, later: higher. Earlier: refused.
	later, err := ReviveHome(recorded.home, genesis, at.Add(time.Hour))
	if err != nil || later.Revival.Round <= home.Revival.Round {
		t.Fatalf("a second revival begins at %+v (%v)", later.Revival, err)
	}
	if _, err := ReviveHome(recorded.home, genesis, at); err == nil {
		t.Fatal("a home was brought back before it last was")
	}
	if _, err := ReviveHome(recorded.home, genesis, time.UnixMilli(want.Time)); err == nil {
		t.Fatal("a home was brought back before its last block")
	}
	other := genesis
	other.Params.ChainID = "another-chain"
	if _, err := InspectHome(recorded.home, other); err == nil {
		t.Fatal("the votes of one chain passed on another")
	}
	if _, err := InspectHome(t.TempDir(), genesis); err == nil {
		t.Fatal("an empty directory passed for a home")
	}
}

func TestARevivedSetPublishesItsSeatsAgainOnce(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	c := newBusinessSet(t, founders...)
	mustOK(t, c.send(), "genesis block")
	var accounts []string
	for _, founder := range founders {
		accounts = append(accounts, strings.ToLower(founder.address))
	}
	slices.Sort(accounts)
	latest := func() SeatPublication {
		record, _, err := latestSeats(c.state.store.WorkingEntries([]byte(seatsContractPrefix(1_449_000, testVerifier))))
		if err != nil {
			t.Fatal(err)
		}
		return record
	}
	request := RequestSeats{DestinationChainID: 1_449_000, DestinationContract: testVerifier, Accounts: accounts}
	mustOK(t, c.send(founders[0].submits(&request)), "requesting the seat set")
	first := latest().Epoch

	renewal, early := request, request
	early.Renew = first
	if c.send(founders[0].submits(&early))[0] {
		t.Fatal("a set was renewed as of its own publication")
	}
	early.Renew = first + uint64(dayMillis)
	if c.send(founders[0].submits(&early))[0] {
		t.Fatal("a set was renewed as of a time to come")
	}
	renewal.Renew = first + 1
	mustOK(t, c.send(founders[0].submits(&renewal)), "the first seat's vote")
	mustOK(t, c.send(founders[1].submits(&renewal)), "the second seat's vote")
	if latest().Epoch != first {
		t.Fatal("55 of 90 power renewed the set")
	}
	mustOK(t, c.send(founders[2].submits(&renewal)), "the third seat's vote")
	if renewed := latest(); renewed.Epoch <= first || !slices.Equal(renewed.Accounts, accounts) || renewed.Claimable {
		t.Fatalf("renewed as %+v", renewed)
	}
	if c.send(founders[3].submits(&renewal))[0] {
		t.Fatal("one renewal was voted for twice")
	}
}

// The asset layer has settled two epochs in blocks the chain has lost.
func TestSettledEpochsAreNotSettledAgain(t *testing.T) {
	one, two, three := newHolder(t), newHolder(t), newHolder(t)
	a, client := newHolder(t), newHolder(t)
	c := newMarketChain(t, one, two, three).clients(map[string]uint64{client.address: 1000}).resumes()
	c.join("alpha", a, ServiceChat)
	at := func() marketClock {
		clock, _, _ := getRecord[marketClock](c.state, marketClockKey)
		return clock
	}
	work := func() {
		c.must(1000, nil, a.submits(&ProviderHeartbeat{Provider: "alpha"}))
		c.must(1000, nil, client.pays(ask(ServiceChat)))
		c.must(1000, nil, a.submits(done(c.job(0).ID)))
		c.must(1000, nil, a.submits(&SignOff{Provider: "alpha"}))
	}
	work()
	open := at()
	settled := SightEpochs{Epoch: open.Epoch + 1, End: open.EpochEnd + dayMillis}
	c.refused(1000, "an epoch that has yet to end", one.submits(&settled))

	// A week later the epoch is long over, and stays open while seats look.
	c.must(7*dayMillis, nil)
	if clock := at(); clock.Epoch != open.Epoch || clock.ResumedAt != c.time {
		t.Fatalf("the first block back left the clock at %+v", clock)
	}
	c.refused(1000, "an epoch this chain closed itself", one.submits(&SightEpochs{Epoch: open.Epoch - 1, End: open.EpochStart}))
	c.refused(1000, "someone without a seat", a.submits(&settled))
	c.must(1000, nil, one.submits(&settled), three.submits(&settled))
	if clock := at(); clock.Epoch != open.Epoch {
		t.Fatalf("50 of 75 power moved the clock to %+v", clock)
	}
	c.must(1000, nil, two.submits(&settled))
	if clock := at(); clock.Epoch != settled.Epoch+1 || clock.EpochStart != settled.End || clock.EpochEnd <= clock.EpochStart {
		t.Fatalf("a quorum left the clock at %+v", clock)
	}
	if left := c.state.store.WorkingEntries([]byte(tallyPrefix)); len(left) != 0 {
		t.Fatalf("%d tallies of work that has been paid are left", len(left))
	}
	for range 11 {
		c.must(60_000, nil)
	}
	if clock := at(); clock.ResumedAt != 0 {
		t.Fatalf("eleven minutes on the clock still waits: %+v", clock)
	}
	work()
	c.must(at().EpochEnd-c.time+1000, nil)
	for range 11 {
		c.must(60_000, nil)
	}
	epoch, found, _ := getRecord[EpochRecord](c.state, epochKey(settled.Epoch+1))
	if !found || epoch.Start != settled.End || epoch.Credits[ServiceChat] != 100 {
		t.Fatalf("the epoch after the settled ones is %+v (found %v)", epoch, found)
	}
	if _, found, _ := getRecord[EpochRecord](c.state, epochKey(open.Epoch)); found {
		t.Fatal("an epoch the asset layer has settled was closed again")
	}
}

// Without anything to report the epoch closes ten minutes late, and before the
// rule's time a chain does what it did.
func TestEpochsWaitOnlyAfterAStandstill(t *testing.T) {
	for _, scheduled := range []bool{true, false} {
		seat, a, client := newHolder(t), newHolder(t), newHolder(t)
		c := newMarketChain(t, seat).clients(map[string]uint64{client.address: 1000})
		if scheduled {
			c.resumes()
		}
		c.join("alpha", a, ServiceChat)
		c.must(1000, nil, client.pays(ask(ServiceChat)))
		c.must(1000, nil, a.submits(done(c.job(0).ID)))
		clock, _, _ := getRecord[marketClock](c.state, marketClockKey)
		closed := func() bool {
			_, found, _ := getRecord[EpochRecord](c.state, epochKey(clock.Epoch))
			return found
		}
		c.must(3*dayMillis, nil)
		if closed() == scheduled {
			t.Fatalf("scheduled %v: closed %v at the first block back", scheduled, closed())
		}
		if !scheduled {
			c.refused(1000, "a report before its time", seat.submits(&SightEpochs{Epoch: 9, End: c.genesis.Time}))
		}
		for range 10 {
			c.must(60_000, nil)
		}
		if !closed() {
			t.Fatalf("scheduled %v: ten minutes on the epoch is still open", scheduled)
		}
	}
}

// supersedingEVM is an asset layer that answers what a seat asks to know
// whether its chain is still the one, and which epochs are settled.
type supersedingEVM struct {
	mu       sync.Mutex
	epoch    uint64
	settled  map[uint64]uint64
	down     bool
	verifier string
}

func (e *supersedingEVM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.down {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	var request struct {
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	_ = json.Unmarshal(raw, &request)
	answer := func(value any) {
		encoded, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": value})
		_, _ = w.Write(encoded)
	}
	topic := func(signature string) string {
		digest := sha3.NewLegacyKeccak256()
		digest.Write([]byte(signature))
		return "0x" + hex.EncodeToString(digest.Sum(nil))
	}
	switch request.Method {
	case "eth_chainId":
		answer("0xaa36a7")
	case "eth_blockNumber":
		answer("0x100000")
	case "eth_getBlockByNumber":
		answer(map[string]any{"number": "0x100000", "hash": evmHash(1)})
	case "eth_getLogs":
		logs := []map[string]any{}
		for epoch := range e.settled {
			logs = append(logs, map[string]any{"address": testRootManager, "blockNumber": "0xfffff", "blockHash": evmHash(1),
				"logIndex": "0x0", "transactionHash": fmt.Sprintf("0x%064x", epoch), "data": "0x" + strings.Repeat("0", 64),
				"topics": []string{topic("RootAuthorized(bytes32,uint256,uint256,address)"),
					"0x" + strings.Repeat("a", 64), fmt.Sprintf("0x%064x", epoch), fmt.Sprintf("0x%064x", 1)}})
		}
		answer(logs)
	case "eth_getTransactionByHash":
		var hash string
		_ = json.Unmarshal(request.Params[0], &hash)
		var epoch uint64
		_, _ = fmt.Sscanf(strings.TrimLeft(strings.TrimPrefix(hash, "0x"), "0"), "%x", &epoch)
		answer(map[string]any{"to": testRootManager, "input": "0x12345678" + strings.Repeat("0", 128) +
			fmt.Sprintf("%064x", epoch) + strings.Repeat("0", 64) + fmt.Sprintf("%064x", e.settled[epoch]) + strings.Repeat("0", 384)})
	case "eth_call":
		var call struct {
			Data string `json:"data"`
		}
		_ = json.Unmarshal(request.Params[0], &call)
		switch call.Data[:10] {
		case topic("attestationVerifier()")[:10], topic("verifier()")[:10]:
			answer("0x" + strings.Repeat("0", 24) + strings.TrimPrefix(e.verifier, "0x"))
		case topic("seatEpoch()")[:10]:
			answer(fmt.Sprintf("0x%064x", e.epoch))
		case topic("epochUsed(uint256)")[:10]:
			var epoch uint64
			_, _ = fmt.Sscanf(strings.TrimLeft(call.Data[10:], "0"), "%x", &epoch)
			_, used := e.settled[epoch]
			answer("0x" + strings.Repeat("0", 63) + map[bool]string{true: "1", false: "0"}[used])
		default:
			answer(fmt.Sprintf("0x%064x", 0))
		}
	default:
		answer(nil)
	}
}

func revivalNode(t *testing.T, genesis Genesis, seat holder, url string) *Node {
	t.Helper()
	node, err := NewNode(NodeConfig{Genesis: genesis, Home: t.TempDir(), Listen: "127.0.0.1:0", EVMEndpoint: url,
		Seat: seat.seat("").ID(), Key: seat.priv, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { node.Close() })
	if err := node.recover(); err != nil {
		t.Fatal(err)
	}
	return node
}

// A seat of the old chain, started again after the chain was brought back
// elsewhere, finds a seat set it knows nothing of and does not vote.
func TestASupersededSeatDoesNotVote(t *testing.T) {
	seat := newHolder(t)
	evm := &supersedingEVM{verifier: testVerifier}
	server := httptest.NewServer(evm)
	defer server.Close()
	node := revivalNode(t, testGenesis(t, seat), seat, server.URL)
	may := func() bool {
		t.Helper()
		if err := node.lookForSuccessor(context.Background()); err != nil {
			t.Fatal(err)
		}
		_, _, err := node.engine.ledger.Prior(1, 0, Prevote)
		if err != nil && !errors.Is(err, ErrMayHaveSigned) {
			t.Fatal(err)
		}
		return err == nil
	}
	if !may() {
		t.Fatal("a seat of a chain that has published nothing may vote")
	}
	evm.epoch = 1_700_000_000_000
	if may() {
		t.Fatal("a seat voted although the asset layer holds a set it does not know")
	}
	// An asset layer that does not answer changes nothing, either way.
	evm.down = true
	if err := node.lookForSuccessor(context.Background()); err == nil || !node.superseded.Load() {
		t.Fatalf("a silent asset layer freed the seat (%v)", err)
	}
	evm.down = false
	// A set brought back later than that publication knows it was its own.
	node.revivedAt = 1_700_000_000_001
	if !may() {
		t.Fatal("a revived seat stopped at what the chain it revives had published")
	}
	evm.epoch = 1_700_000_000_002
	if may() {
		t.Fatal("a revived seat voted beside a later revival")
	}
}

// A seat reads which epochs are settled, and until when, and says so once.
func TestASeatReportsSettledEpochs(t *testing.T) {
	seat := newHolder(t)
	genesis := newMarketChain(t, seat).resumes().genesis
	genesis.Time = time.Now().UnixMilli() - 5*dayMillis
	end := uint64(genesis.Time/1000) + 2*86_400
	evm := &supersedingEVM{verifier: testVerifier, settled: map[uint64]uint64{3: end - 86_400, 4: end}}
	server := httptest.NewServer(evm)
	defer server.Close()
	node := revivalNode(t, genesis, seat, server.URL)
	parent := ZeroHash
	apply := func(height uint64, at int64) {
		assembled := block(t, Header{Height: height, Parent: parent, Time: at}, nil, stillAnchor(genesis.Anchor))
		commitBlock(t, node.state, genesis, assembled)
		parent = assembled.Header.BlockHash()
	}
	look := func() []Tx {
		t.Helper()
		if err := node.reportEpochs(context.Background(), *genesis.market()); err != nil {
			t.Fatal(err)
		}
		return waitingIn(node)
	}
	apply(1, genesis.Time)
	apply(2, time.Now().UnixMilli()-1000)
	txs := look()
	if len(txs) != 1 {
		t.Fatalf("%d reports", len(txs))
	}
	body, err := txs[0].Decode()
	if want := (SightEpochs{Epoch: 4, End: int64(end) * 1000}); err != nil || *body.(*SightEpochs) != want {
		t.Fatalf("reported %+v (%v), want %+v", body, err, want)
	}
	if len(look()) != 1 {
		t.Fatal("the same was reported again at once")
	}
}
