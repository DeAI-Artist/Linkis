package chain

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const hour = int64(time.Hour / time.Millisecond)

// newExpiringChain is a business chain whose finished records go an hour after
// they finish, from from milliseconds after genesis.
func newExpiringChain(t *testing.T, founder holder, from int64) *businessChain {
	t.Helper()
	chain := newBusinessChain(t, founder)
	chain.genesis.Params.StateExpiry = &StateExpiry{From: chain.genesis.Time + from, RetentionMillis: hour}
	if err := chain.genesis.Validate(); err != nil {
		t.Fatal(err)
	}
	return chain
}

// present reports whether state holds a key.
func present(t *testing.T, state *State, key string) bool {
	t.Helper()
	raw, err := state.get(key)
	if err != nil {
		t.Fatal(err)
	}
	return len(raw) > 0
}

// runMarketplace registers a service, a provider and a worker, then takes
// request-1 through a rejected attempt, a replaced attempt and a completed
// one to its closeout, closes session-1, leaves request-2 and session-2 open,
// and requests a cashout that expires ten minutes after genesis.
func runMarketplace(t *testing.T, chain *businessChain, founder holder) {
	t.Helper()
	mustOK(t, chain.send(founder.submits(&SetService{ID: "inference-v1", SchemaVersion: "1.0.0",
		SchemaHash: HashBytes([]byte("schema")), Active: true})), "registering a service")
	mustOK(t, chain.send(founder.submits(&SetProvider{
		ID: "provider-a", Operator: founder.address, RewardAddress: founder.address,
		ServiceIDs: []string{"inference-v1"}, Capabilities: []string{"text"},
		Capacity: 10, Concurrency: 4, EndpointFingerprint: HashBytes([]byte("endpoint")),
		Signer: founder.signer(), Active: true,
	})), "registering a provider")
	mustOK(t, chain.send(founder.submits(&SetWorker{ID: "worker-a", ProviderIDs: []string{"provider-a"},
		Signer: founder.signer(), Capacity: 4, Active: true})), "registering a worker")
	for _, id := range []string{"session-1", "session-2"} {
		mustOK(t, chain.send(founder.submits(&OpenSession{ID: id, AccountID: "account-1", CreatedAt: 1})), "opening "+id)
	}
	for _, ids := range [][2]string{{"request-1", "session-1"}, {"request-2", "session-2"}} {
		mustOK(t, chain.send(founder.submits(&SubmitRequest{
			ID: ids[0], AccountID: "account-1", SessionID: ids[1], ServiceID: "inference-v1",
			IdempotencyKeyHash: HashBytes([]byte(ids[0])), PromptHash: HashBytes([]byte("prompt")), SubmittedAt: 2,
		})), "submitting "+ids[0])
	}
	routing := Routing{CandidateSetHash: HashBytes([]byte("candidates")), Height: 2,
		BlockHash: HashBytes([]byte("block")), StateRoot: HashBytes([]byte("root")), ConfigVersion: 1}
	reserve := func(execution string, attempt uint64) {
		mustOK(t, chain.send(founder.submits(&ReserveExecution{
			RequestID: "request-1", ExecutionID: execution, ProviderID: "provider-a",
			WorkerID: "worker-a", Routing: routing, Attempt: attempt, LeaseUntil: 100,
		})), "reserving "+execution)
	}
	resolve := func(execution string, status ExecutionStatus) {
		mustOK(t, chain.send(founder.submits(&ResolveExecution{
			RequestID: "request-1", ExecutionID: execution, Status: status, OccurredAt: 3,
			OutputHash: HashBytes([]byte("output")), ResultHash: HashBytes([]byte("result")),
		})), string(status)+" "+execution)
	}
	reserve("exec-1", 1)
	resolve("exec-1", ExecutionRejected) // exec-1 is finished with
	reserve("exec-2", 1)
	reserve("exec-3", 2) // replaces exec-2
	resolve("exec-3", ExecutionAccepted)
	resolve("exec-3", ExecutionCompleted)
	mustOK(t, chain.send(founder.submits(&SubmitRating{RequestID: "request-1", Rating: 5, RatedAt: 5})), "rating")
	mustOK(t, chain.send(founder.submits(&CommitCloseout{
		RequestID: "request-1", ServiceID: "inference-v1", ProviderID: "provider-a",
		WorkerID: "worker-a", TerminalStatus: "COMPLETED", CompletedAt: 6,
		EventChainHash: HashBytes([]byte("events")), RecordHash: HashBytes([]byte("record")),
		Rating: 5, WithinTimeout: true,
	})), "closing out request-1")
	mustOK(t, chain.send(founder.submits(&CloseSession{ID: "session-1"})), "closing session-1")
	mustOK(t, chain.send(founder.submits(&RequestCashout{
		ID: "01K0CASHOUT00000000000001", AccountID: "01K0ACCOUNT00000000000001",
		Recipient: "0x1111111111111111111111111111111111111111", Amount: "1000000000000000000", Nonce: 7,
		ProtocolVersion: "1", SourceNetworkID: 666,
		DestinationChainID: 1_449_000, DestinationContract: "0x249c5973c21c3d38ca1d03bac9349bec8edac777",
		Expiry: chain.genesis.Time + 600_000,
	})), "requesting a cashout")
}

var (
	finishedKeys = []string{
		requestPrefix + "request-1", closeoutPrefix + "request-1", ratingPrefix + "request-1",
		executionPrefix + "exec-1", executionPrefix + "exec-2", executionPrefix + "exec-3",
		sessionPrefix + "session-1", cashoutPrefix + "01K0CASHOUT00000000000001",
	}
	liveKeys = []string{
		servicePrefix + "inference-v1", providerPrefix + "provider-a", workerPrefix + "worker-a",
		sessionPrefix + "session-2", requestPrefix + "request-2",
	}
)

// resultKeys lists every transaction result state holds.
func resultKeys(state *State) map[string]bool {
	out := map[string]bool{}
	for _, entry := range state.store.WorkingEntries([]byte(resultPrefix)) {
		out[string(entry.Key)] = true
	}
	return out
}

// replays applies a chain's blocks to a fresh state under a genesis and
// reports at which block, if any, the roots first differ.
func replays(t *testing.T, chain *businessChain, genesis Genesis) int {
	t.Helper()
	state := openState(t)
	for index, block := range chain.blocks {
		root, err := Apply(state, genesis, block)
		if err != nil {
			t.Fatalf("replaying height %d: %v", block.Header.Height, err)
		}
		if _, _, err := state.Store().Commit(); err != nil {
			t.Fatal(err)
		}
		if root != chain.roots[index] {
			return index
		}
	}
	return -1
}

// TestFinishedRecordsExpire runs a marketplace on a chain that expires
// finished records after an hour. Nothing goes early; at the hour everything
// finished goes, with what belongs to it, and nothing live does.
func TestFinishedRecordsExpire(t *testing.T) {
	founder := newHolder(t)
	chain := newExpiringChain(t, founder, 0)
	mustOK(t, chain.send(), "genesis block")
	runMarketplace(t, chain, founder)
	before := resultKeys(chain.state)
	if len(before) < 15 {
		t.Fatalf("only %d results recorded", len(before))
	}

	// Fifty minutes on, nothing has gone.
	chain.skip += 50 * 60_000
	mustOK(t, chain.send(), "a block fifty minutes on")
	for _, key := range append(append([]string{}, finishedKeys...), liveKeys...) {
		if !present(t, chain.state, key) {
			t.Fatalf("%s went before its hour was up", key)
		}
	}

	// Two hours on, everything finished has gone and nothing live has.
	chain.skip += 70 * 60_000
	mustOK(t, chain.send(), "a block two hours on")
	for _, key := range finishedKeys {
		if present(t, chain.state, key) {
			t.Fatalf("%s outlived its retention", key)
		}
	}
	for _, key := range liveKeys {
		if !present(t, chain.state, key) {
			t.Fatalf("%s is live but was removed", key)
		}
	}
	after := resultKeys(chain.state)
	for key := range before {
		if after[key] {
			t.Fatalf("result %s outlived its retention", key)
		}
	}
	if len(after) != 0 {
		t.Fatalf("%d results left; the blocks sent since carried no transactions", len(after))
	}
	if entries := chain.state.store.WorkingEntries([]byte(expiryPrefix)); len(entries) != 0 {
		t.Fatalf("%d expiry entries left after everything due went", len(entries))
	}
	// Every node agrees on all of it.
	if at := replays(t, chain, chain.genesis); at >= 0 {
		t.Fatalf("a replay of the same blocks diverges at block %d", at+1)
	}
}

// TestExpiryStartsOnAChainThatPredatesIt adopts the rule the way the chains
// already running do, from the schedule at a block time in the middle of the
// chain. Every block before then replays exactly as on a binary without the
// rule; the records finished before then are scheduled by the first block
// after it, and go an hour later.
func TestExpiryStartsOnAChainThatPredatesIt(t *testing.T) {
	founder := newHolder(t)
	const from = 60_000
	chain := newBusinessChain(t, founder)
	without := scheduledExpiry
	with := append(append(scheduledExpiry[:0:0], without...), struct {
		chainID     string
		genesisTime int64
		rule        StateExpiry
	}{testChainID, chain.genesis.Time, StateExpiry{From: chain.genesis.Time + from, RetentionMillis: hour}})
	scheduledExpiry = with
	t.Cleanup(func() { scheduledExpiry = without })
	mustOK(t, chain.send(), "genesis block")
	runMarketplace(t, chain, founder)
	if chain.blocks[len(chain.blocks)-1].Header.Time >= chain.genesis.Time+from {
		t.Fatal("the marketplace ran past the start of expiry; the test needs a later start")
	}
	if present(t, chain.state, expiryStartedKey) || len(chain.state.store.WorkingEntries([]byte(expiryPrefix))) != 0 {
		t.Fatal("expiry did something before it started")
	}
	before := len(chain.blocks)

	chain.skip += from
	mustOK(t, chain.send(), "the first block under the rule")
	if !present(t, chain.state, expiryStartedKey) {
		t.Fatal("expiry did not start")
	}
	chain.skip += 2 * hour
	mustOK(t, chain.send(), "a block two hours on")
	for _, key := range finishedKeys {
		if present(t, chain.state, key) {
			t.Fatalf("%s, finished before the rule, outlived it", key)
		}
	}
	for _, key := range liveKeys {
		if !present(t, chain.state, key) {
			t.Fatalf("%s is live but was removed", key)
		}
	}

	// A binary that never heard of the rule agrees on every block before it,
	// and on none after: that is the upgrade.
	scheduledExpiry = without
	at := replays(t, chain, chain.genesis)
	scheduledExpiry = with
	if at != before {
		t.Fatalf("a binary without the rule first differs at block %d; want %d, the first block under it", at+1, before+1)
	}
	if at := replays(t, chain, chain.genesis); at >= 0 {
		t.Fatalf("a replay with the rule diverges at block %d", at+1)
	}
}

// TestExpiryIsBoundedPerBlockAndOldestFirst gives the chain more due results
// than one block may remove, and checks they go oldest first over the blocks
// that follow.
func TestExpiryIsBoundedPerBlockAndOldestFirst(t *testing.T) {
	founder := newHolder(t)
	chain := newExpiringChain(t, founder, 0)
	mustOK(t, chain.send(), "genesis block")
	nonce := uint64(0)
	var batches [][]string
	for range 3 {
		items := make([]txItem, 0, 200)
		for range 200 {
			items = append(items, txItem{signer: founder.signer(), sign: SignWithEd25519(founder.priv),
				body: &Heartbeat{Subject: "WORKER", ID: "worker-1", At: chain.genesis.Time + int64(nonce), Capacity: 1}})
			nonce++
		}
		chain.send(items...)
		var keys []string
		for _, tx := range chain.blocks[len(chain.blocks)-1].Txs {
			digest, err := tx.TxHash()
			if err != nil {
				t.Fatal(err)
			}
			keys = append(keys, resultPrefix+digest.String())
		}
		batches = append(batches, keys)
	}
	chain.skip += 2 * hour
	chain.send()
	left := 0
	for _, batch := range batches {
		for _, key := range batch {
			if present(t, chain.state, key) {
				left++
			}
		}
	}
	if left != 600-MaxExpiriesPerBlock {
		t.Fatalf("%d of 600 due results are left after one block; want %d", left, 600-MaxExpiriesPerBlock)
	}
	// The ones left are the newest: the last block's.
	for _, key := range batches[0] {
		if present(t, chain.state, key) {
			t.Fatalf("an older result %s outlived a newer one", key)
		}
	}
	chain.send()
	for _, batch := range batches {
		for _, key := range batch {
			if present(t, chain.state, key) {
				t.Fatalf("%s is still there a block later", key)
			}
		}
	}
}

// TestExpiryLeavesARecordThatChanged: an expiry entry remembers the record it
// was made for. A record that is no longer that one is left alone, and a
// cashout, which gains signatures after it is scheduled, is still matched.
func TestExpiryLeavesARecordThatChanged(t *testing.T) {
	founder := newHolder(t)
	chain := newExpiringChain(t, founder, 0)
	mustOK(t, chain.send(), "genesis block")
	mustOK(t, chain.send(founder.submits(&OpenSession{ID: "session-1", AccountID: "account-1", CreatedAt: 1})), "opening")
	mustOK(t, chain.send(founder.submits(&CloseSession{ID: "session-1"})), "closing")
	// The record under that id is not the one that was scheduled any more.
	if err := chain.state.put(sessionPrefix+"session-1", Session{ID: "session-1", AccountID: "someone-else", CreatedAt: 9}); err != nil {
		t.Fatal(err)
	}
	chain.skip += 2 * hour
	mustOK(t, chain.send(), "two hours on")
	if !present(t, chain.state, sessionPrefix+"session-1") {
		t.Fatal("a record that changed after it was scheduled was removed")
	}
	for _, entry := range chain.state.store.WorkingEntries([]byte(expiryPrefix)) {
		if strings.Contains(string(entry.Key), "/session/") {
			t.Fatalf("a spent expiry entry was left behind: %s", entry.Key)
		}
	}

	cashout := Cashout{ID: "c1", Amount: "1", MessageHash: HashBytes([]byte("digest"))}
	unsigned, _ := json.Marshal(cashout)
	cashout.Signatures = append(cashout.Signatures, CashoutSignature{})
	cashout.Claimable = true
	signed, _ := json.Marshal(cashout)
	a, err := fingerprint(expireCashout, unsigned)
	if err != nil {
		t.Fatal(err)
	}
	b, err := fingerprint(expireCashout, signed)
	if err != nil {
		t.Fatal(err)
	}
	if string(a) != string(b) {
		t.Fatal("a cashout no longer matches its expiry entry once it is signed")
	}
	cashout.MessageHash = HashBytes([]byte("another payment"))
	other, _ := json.Marshal(cashout)
	if c, _ := fingerprint(expireCashout, other); string(c) == string(a) {
		t.Fatal("a different payment under the same id matches the old entry")
	}
}

// TestGenesisRefusesAShortRetention keeps a chain from being created that
// would remove records before anyone could use them.
func TestGenesisRefusesAShortRetention(t *testing.T) {
	params := testParams()
	params.StateExpiry = &StateExpiry{From: 0, RetentionMillis: 60_000}
	if err := params.Validate(); err == nil {
		t.Fatal("a one-minute retention was accepted")
	}
	params.StateExpiry.RetentionMillis = hour
	if err := params.Validate(); err != nil {
		t.Fatalf("a one-hour retention: %v", err)
	}
}

// TestStateServesAnExpiryEntry reads an expiry entry, whose value is a
// fingerprint and not JSON, through the node's state route, as an operator
// checking what is due would.
func TestStateServesAnExpiryEntry(t *testing.T) {
	founder := newHolder(t)
	chain := newExpiringChain(t, founder, 0)
	mustOK(t, chain.send(), "genesis block")
	mustOK(t, chain.send(founder.submits(&OpenSession{ID: "session-1", AccountID: "account-1", CreatedAt: 1})), "opening")
	mustOK(t, chain.send(founder.submits(&CloseSession{ID: "session-1"})), "closing")
	var entry string
	var mark []byte
	for _, candidate := range chain.state.store.WorkingEntries([]byte(expiryPrefix)) {
		if strings.HasSuffix(string(candidate.Key), "/session/session-1") {
			entry, mark = string(candidate.Key), candidate.Value
		}
	}
	if entry == "" {
		t.Fatal("closing the session scheduled nothing")
	}
	node := &Node{store: chain.state.Store()}
	read := func(key string) map[string]any {
		t.Helper()
		recorder := httptest.NewRecorder()
		node.handleState(recorder, httptest.NewRequest(http.MethodGet, "/state?key="+url.QueryEscape(key), nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", key, recorder.Code, recorder.Body.String())
		}
		var answer map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &answer); err != nil {
			t.Fatal(err)
		}
		return answer
	}
	if answer := read(entry); answer["found"] != true || answer["value_hex"] != "0x"+hex.EncodeToString(mark) || answer["proof"] == nil {
		t.Fatalf("the expiry entry read back as %v", answer)
	}
	if answer := read(sessionPrefix + "session-1"); answer["found"] != true || answer["value"] == nil || answer["value_hex"] != nil {
		t.Fatalf("the session read back as %v", answer)
	}
}
