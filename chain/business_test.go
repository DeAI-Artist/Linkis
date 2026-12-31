package chain

import (
	"errors"
	"path/filepath"
	"sort"
	"testing"

	"github.com/P-HOW/linkis/internal/l1store"
)

// businessChain is a one-node state machine for exercising the business
// transactions. Consensus is tested elsewhere; here the question is whether
// the business rules hold, so blocks are applied directly.
type businessChain struct {
	t       *testing.T
	state   *State
	genesis Genesis
	height  uint64
	nonces  map[Signer]uint64
	head    AnchorHead
	// parent chains the blocks together. A cashout attestation cites the
	// block that authorized it, so a harness whose blocks had no parent
	// would be testing something the chain never does.
	parent Hash
	// stakeTotal is what the asset-layer contract would say its whole staked
	// total is. It defaults to the voting set's own total -- every unit of
	// stake held by a seat -- because that is the ordinary case. Raising it
	// above that is what a staker with no seat looks like, and it raises the
	// paying contract's bar above this chain's.
	stakeTotal      uint64
	stakeTotalKnown bool
	// skip moves block time on beyond one second a block, and blocks and
	// roots keep what was committed so it can be replayed elsewhere.
	skip   int64
	blocks []*Block
	roots  []Hash
}

func newBusinessChain(t *testing.T, founder holder) *businessChain {
	t.Helper()
	genesis := testGenesis(t, founder)
	chain := &businessChain{
		t: t, state: openState(t), genesis: genesis,
		nonces: map[Signer]uint64{}, head: genesis.Anchor,
		stakeTotalKnown: true,
	}
	chain.stakeTotal = chain.seatTotal()
	return chain
}

// seatTotal is the voting set's whole power, which is also the staked total in
// the ordinary case where every staker holds a seat.
func (c *businessChain) seatTotal() uint64 {
	set, err := c.genesis.SeatSet()
	if err != nil {
		c.t.Fatalf("voting set: %v", err)
	}
	return set.Total()
}

// send puts transactions in a block, commits it, and reports each outcome.
func (c *businessChain) send(bodies ...struct {
	signer Signer
	sign   func([]byte) ([]byte, error)
	body   TxBody
}) []bool {
	c.t.Helper()
	txs := make([]Tx, 0, len(bodies))
	for _, item := range bodies {
		nonce := c.nonces[item.signer]
		tx, err := NewTx(testChainID, item.signer, nonce, item.body, item.sign)
		if err != nil {
			c.t.Fatalf("building %s: %v", item.body.Kind(), err)
		}
		c.nonces[item.signer] = nonce + 1
		txs = append(txs, tx)
	}
	c.height++
	anchor := stillAnchor(c.head)
	anchor.StakeTotal, anchor.StakeTotalKnown = c.stakeTotal, c.stakeTotalKnown
	assembled := block(c.t, Header{Height: c.height, Parent: c.parent,
		Time: c.genesis.Time + int64(c.height)*1000 + c.skip}, txs, anchor)
	root := commitBlock(c.t, c.state, c.genesis, assembled)
	c.parent = assembled.Header.BlockHash()
	c.blocks, c.roots = append(c.blocks, assembled), append(c.roots, root)

	results := make([]bool, 0, len(txs))
	for _, tx := range txs {
		digest, err := tx.TxHash()
		if err != nil {
			c.t.Fatalf("hashing: %v", err)
		}
		result, found, err := c.state.Result(digest)
		if err != nil || !found {
			c.t.Fatalf("no result recorded for %s (found=%v err=%v)", tx.Kind, found, err)
		}
		results = append(results, result.OK)
	}
	return results
}

type txItem = struct {
	signer Signer
	sign   func([]byte) ([]byte, error)
	body   TxBody
}

func (h holder) submits(body TxBody) txItem {
	return txItem{signer: h.signer(), sign: SignWithEd25519(h.priv), body: body}
}

func mustOK(t *testing.T, results []bool, what string) {
	t.Helper()
	for index, ok := range results {
		if !ok {
			t.Fatalf("%s: transaction %d failed", what, index)
		}
	}
}

// TestBusinessLifecycle walks a request from an empty chain to a settled
// closeout, through the typed transactions that replace the old operation
// table. The founding seat acts as coordinator, which is what lets a chain
// with nothing in it register its first actor.
func TestBusinessLifecycle(t *testing.T) {
	founder := newHolder(t)
	chain := newBusinessChain(t, founder)

	// Height 1 applies genesis, so the first block of transactions is height 2.
	mustOK(t, chain.send(), "genesis block")

	service := &SetService{ID: "inference-v1", SchemaVersion: "1.0.0",
		SchemaHash: HashBytes([]byte("schema")), Active: true}
	mustOK(t, chain.send(founder.submits(service)), "registering a service")

	provider := &SetProvider{
		ID: "provider-a", Operator: founder.address, RewardAddress: founder.address,
		ServiceIDs: []string{"inference-v1"}, Capabilities: []string{"text"},
		Capacity: 10, Concurrency: 4, EndpointFingerprint: HashBytes([]byte("endpoint")),
		Signer: founder.signer(), Active: true,
	}
	mustOK(t, chain.send(founder.submits(provider)), "registering a provider")

	worker := &SetWorker{ID: "worker-a", ProviderIDs: []string{"provider-a"},
		Signer: founder.signer(), Capacity: 4, Active: true}
	mustOK(t, chain.send(founder.submits(worker)), "registering a worker")

	mustOK(t, chain.send(
		founder.submits(&OpenSession{ID: "session-1", AccountID: "account-1", CreatedAt: 1}),
	), "opening a session")

	mustOK(t, chain.send(founder.submits(&SubmitRequest{
		ID: "request-1", AccountID: "account-1", SessionID: "session-1", ServiceID: "inference-v1",
		IdempotencyKeyHash: HashBytes([]byte("key")), PromptHash: HashBytes([]byte("prompt")),
		SubmittedAt: 2,
	})), "submitting a request")

	routing := Routing{CandidateSetHash: HashBytes([]byte("candidates")), Height: 2,
		BlockHash: HashBytes([]byte("block")), StateRoot: HashBytes([]byte("root")), ConfigVersion: 1}
	mustOK(t, chain.send(founder.submits(&ReserveExecution{
		RequestID: "request-1", ExecutionID: "exec-1", ProviderID: "provider-a",
		WorkerID: "worker-a", Routing: routing, Attempt: 1, LeaseUntil: 100,
	})), "reserving an execution")

	mustOK(t, chain.send(founder.submits(&ResolveExecution{
		RequestID: "request-1", ExecutionID: "exec-1", Status: ExecutionAccepted, OccurredAt: 3,
	})), "accepting an execution")

	mustOK(t, chain.send(founder.submits(&ResolveExecution{
		RequestID: "request-1", ExecutionID: "exec-1", Status: ExecutionCompleted, OccurredAt: 4,
		OutputHash: HashBytes([]byte("output")), ResultHash: HashBytes([]byte("result")),
		InputTokens: 120, OutputTokens: 340, FinishReason: "stop",
	})), "completing an execution")

	mustOK(t, chain.send(
		founder.submits(&SubmitRating{RequestID: "request-1", Rating: 5, RatedAt: 5}),
	), "rating a request")

	mustOK(t, chain.send(founder.submits(&CommitCloseout{
		RequestID: "request-1", ServiceID: "inference-v1", ProviderID: "provider-a",
		WorkerID: "worker-a", TerminalStatus: "COMPLETED", CompletedAt: 6,
		EventChainHash: HashBytes([]byte("events")), RecordHash: HashBytes([]byte("record")),
		InputTokens: 120, OutputTokens: 340, Rating: 5, WithinTimeout: true,
	})), "committing a closeout")

	request, found, err := getRecord[Request](chain.state, requestPrefix+"request-1")
	if err != nil || !found {
		t.Fatalf("request missing (found=%v err=%v)", found, err)
	}
	if request.Status != RequestClosed {
		t.Fatalf("request ended as %s, want CLOSED", request.Status)
	}
	closeout, found, err := getRecord[Closeout](chain.state, closeoutPrefix+"request-1")
	if err != nil || !found {
		t.Fatalf("closeout missing (found=%v err=%v)", found, err)
	}
	if closeout.OutputTokens != 340 || closeout.Rating != 5 {
		t.Fatalf("closeout recorded %d output tokens and rating %d", closeout.OutputTokens, closeout.Rating)
	}

	// Rewards settle in order, and a committed block is the quorum.
	mustOK(t, chain.send(founder.submits(&SettleRewards{
		Epoch: 1, Root: HashBytes([]byte("payouts")), EntriesHash: HashBytes([]byte("entries")), SettledAt: 7,
	})), "settling rewards")
	if gap := chain.send(founder.submits(&SettleRewards{
		Epoch: 3, Root: HashBytes([]byte("later")), SettledAt: 8,
	})); gap[0] {
		t.Fatal("a reward epoch settled with a gap before it")
	}
}

// TestBusinessRulesRejectTheImpossible checks that a transaction which cannot
// be carried out fails on its own without taking the block with it. One stuck
// transaction in a mempool must never be able to stop block production.
func TestBusinessRulesRejectTheImpossible(t *testing.T) {
	founder := newHolder(t)
	chain := newBusinessChain(t, founder)
	mustOK(t, chain.send(), "genesis block")

	results := chain.send(
		// A provider for a service nobody registered.
		founder.submits(&SetProvider{
			ID: "provider-x", Operator: founder.address, RewardAddress: founder.address,
			ServiceIDs: []string{"nonexistent"}, Capacity: 1, Concurrency: 1,
			EndpointFingerprint: HashBytes([]byte("e")), Signer: founder.signer(), Active: true,
		}),
		// A request against a session nobody opened.
		founder.submits(&SubmitRequest{
			ID: "request-x", AccountID: "a", SessionID: "missing", ServiceID: "also-missing",
			IdempotencyKeyHash: HashBytes([]byte("k")), PromptHash: HashBytes([]byte("p")), SubmittedAt: 1,
		}),
		// A rating for a request nobody submitted.
		founder.submits(&SubmitRating{RequestID: "request-x", Rating: 3, RatedAt: 1}),
		// And one that must work, in the same block as the three that cannot.
		founder.submits(&SetService{ID: "svc", SchemaVersion: "1", SchemaHash: HashBytes([]byte("s")), Active: true}),
	)
	if results[0] || results[1] || results[2] {
		t.Fatalf("an impossible transaction was recorded as having worked: %v", results)
	}
	if !results[3] {
		t.Fatal("a sound transaction failed because it shared a block with unsound ones")
	}
	if _, found, err := getRecord[Service](chain.state, servicePrefix+"svc"); err != nil || !found {
		t.Fatalf("the sound transaction left no record (found=%v err=%v)", found, err)
	}
	// The failures must have left nothing behind but their spent nonces.
	if _, found, _ := getRecord[Provider](chain.state, providerPrefix+"provider-x"); found {
		t.Fatal("a failed provider registration wrote a record")
	}
	if _, found, _ := getRecord[Request](chain.state, requestPrefix+"request-x"); found {
		t.Fatal("a failed request wrote a record")
	}
}

// TestRolesAreEnforced checks that a key with the wrong role cannot act.
func TestRolesAreEnforced(t *testing.T) {
	founder := newHolder(t)
	chain := newBusinessChain(t, founder)
	mustOK(t, chain.send(), "genesis block")

	// A worker-role actor, registered by the seat acting as coordinator.
	hand := newHolder(t)
	mustOK(t, chain.send(founder.submits(&SetActor{
		ID: "worker-key", Signer: hand.signer(), Role: RoleWorker, Active: true,
	})), "registering a worker actor")

	// A worker may resolve an execution but not settle rewards or add actors.
	refused := chain.send(
		hand.submits(&SettleRewards{Epoch: 1, Root: HashBytes([]byte("r")), SettledAt: 1}),
		hand.submits(&SetActor{ID: "self-promotion", Signer: hand.signer(), Role: RoleCoordinator, Active: true}),
	)
	if refused[0] {
		t.Fatal("a worker settled rewards")
	}
	if refused[1] {
		t.Fatal("a worker promoted itself to coordinator")
	}

	// An unknown key cannot act at all.
	stranger := newHolder(t)
	if out := chain.send(stranger.submits(&SetService{
		ID: "svc", SchemaVersion: "1", SchemaHash: HashBytes([]byte("s")), Active: true,
	})); out[0] {
		t.Fatal("a key with no role registered a service")
	}
}

// newBusinessSet is a business chain whose voting set has more than one seat,
// for the rules that turn on stake weight rather than on a seat merely being
// present.
func newBusinessSet(t *testing.T, founders ...holder) *businessChain {
	t.Helper()
	genesis := testGenesis(t, founders...)
	chain := &businessChain{
		t: t, state: openState(t), genesis: genesis,
		nonces: map[Signer]uint64{}, head: genesis.Anchor,
		stakeTotalKnown: true,
	}
	chain.stakeTotal = chain.seatTotal()
	return chain
}

// TestCashoutIsAttestedByStakeNotByHeadcount is the L1 half of paying out on
// the asset layer.
//
// Three things have to hold for the paying contract to be able to act on what
// this chain produces, and all three are properties of the chain rather than
// of the relayer that carries the result across:
//
//   - the digest the set signs is the cashout on record, computed here, so a
//     requester cannot have a quorum sign a different payment;
//   - a signature counts only if it comes from the asset-layer account whose
//     stake gives that seat its weight, because that account is the only thing
//     the paying contract can check for itself;
//   - the threshold is stake, not a count of signatures.
func TestCashoutIsAttestedByStakeNotByHeadcount(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	chain := newBusinessSet(t, founders...)
	set, err := chain.genesis.SeatSet()
	if err != nil {
		t.Fatalf("voting set: %v", err)
	}
	// 30, 25, 20 and 15 units: 90 power, so 61 is a quorum.
	if set.Total() != 90 || set.Quorum() != 61 {
		t.Fatalf("set holds %d power with a quorum of %d, want 90 and 61", set.Total(), set.Quorum())
	}
	mustOK(t, chain.send(), "genesis block")

	recipient := "0x1111111111111111111111111111111111111111"
	vault := "0x249c5973c21c3d38ca1d03bac9349bec8edac777"
	request := &RequestCashout{
		ID: "01K0CASHOUT00000000000001", AccountID: "01K0ACCOUNT00000000000001",
		Recipient: recipient, Amount: "1000000000000000000", Nonce: 7,
		ProtocolVersion: "1", SourceNetworkID: 666,
		DestinationChainID: 1_449_000, DestinationContract: vault,
		Expiry: chain.genesis.Time + 3_600_000,
	}
	mustOK(t, chain.send(founders[0].submits(request)), "requesting a cashout")

	record, found, err := getRecord[Cashout](chain.state, cashoutPrefix+request.ID)
	if err != nil || !found {
		t.Fatalf("cashout not recorded (found=%v err=%v)", found, err)
	}
	if record.SourceL1Height == 0 || record.SourceAppHash.IsZero() {
		t.Fatalf("cashout does not say which block authorized it: height %d, app hash %s",
			record.SourceL1Height, record.SourceAppHash.Short())
	}
	// The digest must be the one the paying contract will compute. Recomputing
	// it here through the repository's own encoder is what ties this chain's
	// idea of the message to the contract's.
	expected, err := cashoutDigest(record)
	if err != nil {
		t.Fatalf("recomputing the digest: %v", err)
	}
	if record.MessageHash != expected || record.MessageHash.IsZero() {
		t.Fatalf("recorded digest %s is not the derived one %s",
			record.MessageHash.Short(), expected.Short())
	}

	sign := func(by holder) TxBody {
		signature, err := SignEVMDigest(record.MessageHash[:], by.evmKey)
		if err != nil {
			t.Fatalf("signing a cashout: %v", err)
		}
		return &SignCashout{CashoutID: request.ID, Seat: by.seat("").ID(), Signature: signature}
	}

	// A seat signing with a key that is not its stake account is refused: the
	// paying contract would recover an address with no stake behind it.
	stranger := newHolder(t)
	impostor, err := SignEVMDigest(record.MessageHash[:], stranger.evmKey)
	if err != nil {
		t.Fatalf("signing: %v", err)
	}
	if results := chain.send(founders[1].submits(&SignCashout{
		CashoutID: request.ID, Seat: founders[1].seat("").ID(), Signature: impostor,
	})); results[0] {
		t.Fatal("a seat signed with an account that holds none of its stake and it counted")
	}

	// Two seats, 55 of 90, is not a quorum however many signatures it is.
	mustOK(t, chain.send(founders[0].submits(sign(founders[0]))), "first signature")
	mustOK(t, chain.send(founders[1].submits(sign(founders[1]))), "second signature")
	record, _, err = getRecord[Cashout](chain.state, cashoutPrefix+request.ID)
	if err != nil {
		t.Fatalf("reading the cashout: %v", err)
	}
	if len(record.Signatures) != 2 {
		t.Fatalf("gathered %d signatures, want 2", len(record.Signatures))
	}
	if record.Claimable {
		t.Fatal("55 of 90 power made a cashout claimable")
	}

	// A third seat holding 15 takes it to 70, past the 61 a quorum needs --
	// with three signatures, which a contract counting to four would refuse
	// and a contract counting stake accepts.
	mustOK(t, chain.send(founders[3].submits(sign(founders[3]))), "third signature")
	record, _, err = getRecord[Cashout](chain.state, cashoutPrefix+request.ID)
	if err != nil {
		t.Fatalf("reading the cashout: %v", err)
	}
	if !record.Claimable {
		t.Fatalf("70 of 90 power did not make a cashout claimable")
	}
	if len(record.Signatures) != 3 {
		t.Fatalf("gathered %d signatures, want 3", len(record.Signatures))
	}
	var gathered uint64
	for index, signature := range record.Signatures {
		gathered += signature.Power
		if index > 0 && record.Signatures[index-1].Address >= signature.Address {
			t.Fatalf("signatures are not ordered by signing address: %s then %s",
				record.Signatures[index-1].Address, signature.Address)
		}
		seat, inSet := set.Seat(signature.Seat)
		if !inSet || seat.L2Address != signature.Address {
			t.Fatalf("signature %d claims address %s for seat %s", index, signature.Address, signature.Seat.Short())
		}
	}
	if gathered != 70 {
		t.Fatalf("signatures carry %d power, want 70", gathered)
	}

	// Signing twice for one seat adds nothing: it would be a way to turn one
	// stake into two votes.
	if results := chain.send(founders[0].submits(sign(founders[0]))); results[0] {
		t.Fatal("a seat signed the same cashout twice")
	}
	if record.StakeTotal != 90 {
		t.Fatalf("cashout records a staked total of %d, want the 90 all four seats hold", record.StakeTotal)
	}

	// Stake that holds no seat raises the paying contract's bar above this
	// chain's. The contract can only divide by all the stake it holds -- a
	// seat list on the asset layer is the thing this architecture refuses to
	// keep -- so with 60 more units in an account with no seat the four seats'
	// whole 90 is short of the 101 the contract would require. Attesting it
	// anyway would produce a signature set that reverts, so the chain declines
	// to call it claimable and records the denominator that defeated it.
	second := &RequestCashout{
		ID: "01K0CASHOUT00000000000002", AccountID: "01K0ACCOUNT00000000000001",
		Recipient: recipient, Amount: "1000000000000000000", Nonce: 8,
		ProtocolVersion: "1", SourceNetworkID: 666,
		DestinationChainID: 1_449_000, DestinationContract: vault,
		Expiry: chain.genesis.Time + 3_600_000,
	}
	chain.stakeTotal = 150
	mustOK(t, chain.send(founders[0].submits(second)), "requesting a second cashout")
	diluted, _, err := getRecord[Cashout](chain.state, cashoutPrefix+second.ID)
	if err != nil {
		t.Fatalf("reading the second cashout: %v", err)
	}
	signSecond := func(by holder) TxBody {
		signature, err := SignEVMDigest(diluted.MessageHash[:], by.evmKey)
		if err != nil {
			t.Fatalf("signing a cashout: %v", err)
		}
		return &SignCashout{CashoutID: second.ID, Seat: by.seat("").ID(), Signature: signature}
	}
	for _, founder := range founders {
		mustOK(t, chain.send(founder.submits(signSecond(founder))), "signing the second cashout")
	}
	diluted, _, err = getRecord[Cashout](chain.state, cashoutPrefix+second.ID)
	if err != nil {
		t.Fatalf("reading the second cashout: %v", err)
	}
	if len(diluted.Signatures) != len(founders) {
		t.Fatalf("gathered %d signatures, want %d", len(diluted.Signatures), len(founders))
	}
	if diluted.StakeTotal != 150 {
		t.Fatalf("cashout records a staked total of %d, want 150", diluted.StakeTotal)
	}
	if diluted.Claimable {
		t.Fatal("the whole voting set's 90 power was called claimable against a staked total of 150")
	}

	// And a contract too old to state its total leaves the threshold
	// unanswerable. An unanswerable threshold is not a cleared one.
	third := &RequestCashout{
		ID: "01K0CASHOUT00000000000003", AccountID: "01K0ACCOUNT00000000000001",
		Recipient: recipient, Amount: "1000000000000000000", Nonce: 9,
		ProtocolVersion: "1", SourceNetworkID: 666,
		DestinationChainID: 1_449_000, DestinationContract: vault,
		Expiry: chain.genesis.Time + 3_600_000,
	}
	chain.stakeTotal, chain.stakeTotalKnown = 0, false
	mustOK(t, chain.send(founders[0].submits(third)), "requesting a third cashout")
	unknown, _, err := getRecord[Cashout](chain.state, cashoutPrefix+third.ID)
	if err != nil {
		t.Fatalf("reading the third cashout: %v", err)
	}
	signThird := func(by holder) TxBody {
		signature, err := SignEVMDigest(unknown.MessageHash[:], by.evmKey)
		if err != nil {
			t.Fatalf("signing a cashout: %v", err)
		}
		return &SignCashout{CashoutID: third.ID, Seat: by.seat("").ID(), Signature: signature}
	}
	for _, founder := range founders {
		mustOK(t, chain.send(founder.submits(signThird(founder))), "signing the third cashout")
	}
	unknown, _, err = getRecord[Cashout](chain.state, cashoutPrefix+third.ID)
	if err != nil {
		t.Fatalf("reading the third cashout: %v", err)
	}
	if unknown.Claimable {
		t.Fatal("a cashout was called claimable against a staked total nobody could read")
	}
}

// TestOneSignerCannotFillTheMempool: with no fees, the per-signer bound is all
// that stops one key from taking every slot.
func TestOneSignerCannotFillTheMempool(t *testing.T) {
	pool := NewMempool(testChainID, 4096)
	spammer, other := newHolder(t), newHolder(t)
	accepted := 0
	for nonce := uint64(0); nonce < 4096; nonce++ {
		tx := signedHeartbeat(t, spammer, nonce)
		if _, err := pool.Add(tx); err != nil {
			if !errors.Is(err, ErrSignerBacklog) {
				t.Fatalf("transaction %d refused for the wrong reason: %v", nonce, err)
			}
			break
		}
		accepted++
	}
	if accepted != pool.PerSigner() {
		t.Fatalf("one signer queued %d transactions, want the bound of %d", accepted, pool.PerSigner())
	}
	if _, err := pool.Add(signedHeartbeat(t, other, 0)); err != nil {
		t.Fatalf("another signer was locked out: %v", err)
	}
}

// TestOneSignerCannotStarveTheBlock: a signer that sorts first and keeps a
// whole block's worth of transactions queued must not crowd everyone else out
// of every block.
func TestOneSignerCannotStarveTheBlock(t *testing.T) {
	store, err := l1store.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	state := NewState(store)
	pool := NewMempool(testChainID, 8192)
	holders := []holder{newHolder(t), newHolder(t), newHolder(t)}
	sort.Slice(holders, func(i, j int) bool { return holders[i].signer() < holders[j].signer() })
	spammer, first, second := holders[0], holders[1], holders[2]
	for nonce := uint64(0); nonce < uint64(pool.PerSigner()); nonce++ {
		if _, err := pool.Add(signedHeartbeat(t, spammer, nonce)); err != nil {
			t.Fatalf("queueing spam %d: %v", nonce, err)
		}
	}
	for nonce := uint64(0); nonce < 3; nonce++ {
		for _, h := range []holder{first, second} {
			if _, err := pool.Add(signedHeartbeat(t, h, nonce)); err != nil {
				t.Fatal(err)
			}
		}
	}
	const limit = 64
	block, err := pool.Select(state, limit)
	if err != nil {
		t.Fatal(err)
	}
	if len(block) != limit {
		t.Fatalf("selected %d transactions, want a full block of %d", len(block), limit)
	}
	counts := map[Signer]int{}
	next := map[Signer]uint64{}
	for _, tx := range block {
		if tx.Nonce != next[tx.From] {
			t.Fatalf("signer %s nonce %d selected out of order (want %d)", tx.From.Short(), tx.Nonce, next[tx.From])
		}
		next[tx.From]++
		counts[tx.From]++
	}
	if counts[first.signer()] != 3 || counts[second.signer()] != 3 {
		t.Fatalf("a spammer that sorts first left the others %d and %d of their 3 transactions",
			counts[first.signer()], counts[second.signer()])
	}
	again, err := pool.Select(state, limit)
	if err != nil || len(again) != len(block) {
		t.Fatalf("selection is not repeatable: %d then %d (%v)", len(block), len(again), err)
	}
	for index := range block {
		if a, _ := block[index].TxHash(); a != func() Hash { h, _ := again[index].TxHash(); return h }() {
			t.Fatal("two selections from the same pool differ")
		}
	}
}

func signedHeartbeat(t *testing.T, h holder, nonce uint64) Tx {
	t.Helper()
	body := &Heartbeat{Subject: "WORKER", ID: "worker-1", At: 1_765_000_000_000 + int64(nonce), Capacity: 1}
	tx, err := NewTx(testChainID, h.signer(), nonce, body, SignWithEd25519(h.priv))
	if err != nil {
		t.Fatalf("heartbeat tx: %v", err)
	}
	return tx
}
