package chain

import (
	"crypto/ed25519"
	"crypto/rand"
	"math/big"
	"slices"
	"testing"

	"github.com/P-HOW/linkis/chain/l2"
	"github.com/P-HOW/linkis/internal/l1store"
)

const (
	testChainID  = "linkis-chain-test"
	testUnit     = "10000000000000000000"
	testContract = "0x9f1db4d1ba8a0e9c6c5b1c7a6ea4b2bf9fa3ff3c"
	testEVMBlock = "0x1100000000000000000000000000000000000000000000000000000000000000"
)

// holder is a participant: a consensus key plus the asset-layer key that funds
// it. Both are needed to claim a seat, which is the point of the binding.
type holder struct {
	pub     ed25519.PublicKey
	priv    ed25519.PrivateKey
	evmKey  []byte
	address string
}

func newHolder(t testing.TB) holder {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("consensus key: %v", err)
	}
	evmKey := make([]byte, 32)
	if _, err := rand.Read(evmKey); err != nil {
		t.Fatalf("asset-layer key: %v", err)
	}
	evmKey[0] |= 1
	address, err := EVMAddressOf(evmKey)
	if err != nil {
		t.Fatalf("asset-layer address: %v", err)
	}
	return holder{pub: pub, priv: priv, evmKey: evmKey, address: address}
}

func (h holder) seat(moniker string) Seat {
	return Seat{
		PubKey:    "0x" + hexOf(h.pub),
		L2Address: h.address,
		Endpoint:  "127.0.0.1:26000",
		Moniker:   moniker,
	}.Normalized()
}

func (h holder) signer() Signer { return Ed25519Signer(h.pub) }

func hexOf(raw []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 0, len(raw)*2)
	for _, b := range raw {
		out = append(out, digits[b>>4], digits[b&0x0f])
	}
	return string(out)
}

// stakeOf builds a consistent stake account for a number of whole units.
func stakeOf(address string, units uint64, block uint64) StakeAccount {
	unit, _ := new(big.Int).SetString(testUnit, 10)
	staked := new(big.Int).Mul(unit, new(big.Int).SetUint64(units))
	return StakeAccount{
		Address: address, Staked: staked.String(), Units: units,
		Available: units, Reserved: 0, UnlockAt: 1797096167, Block: block,
	}
}

func testParams() Params {
	return Params{
		ChainID: testChainID, StakeContract: testContract, StakeUnit: testUnit,
		L2Confirmations: 4, BlockIntervalMillis: 1000, MaxTxsPerBlock: 256,
	}
}

func testGenesis(t testing.TB, founders ...holder) Genesis {
	t.Helper()
	genesis := Genesis{
		Params: testParams(),
		Time:   1_765_000_000_000,
		Anchor: AnchorHead{Contract: testContract, Height: 9_841_772, Hash: testEVMBlock},
	}
	for position, founder := range founders {
		genesis.Seats = append(genesis.Seats, founder.seat("founder"))
		genesis.Stake = append(genesis.Stake, stakeOf(founder.address, uint64(30-position*5), 9_841_756))
	}
	if err := genesis.Validate(); err != nil {
		t.Fatalf("genesis: %v", err)
	}
	return genesis
}

// openState gives a fresh in-memory chain state.
func openState(t testing.TB) *State {
	t.Helper()
	store, err := l1store.Open("")
	if err != nil {
		t.Fatalf("store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return NewState(store)
}

// block assembles a block whose header commits to its body.
func block(t testing.TB, header Header, txs []Tx, anchor Anchor) *Block {
	t.Helper()
	assembled := &Block{Header: header, Txs: txs, Anchor: anchor}
	txRoot, err := TxRoot(txs)
	if err != nil {
		t.Fatalf("tx root: %v", err)
	}
	anchorHash, err := anchor.AnchorHash()
	if err != nil {
		t.Fatalf("anchor hash: %v", err)
	}
	assembled.Header.ChainID = testChainID
	assembled.Header.TxRoot = txRoot
	assembled.Header.Anchor = anchorHash
	if err := assembled.CheckBody(); err != nil {
		t.Fatalf("assembled block fails its own body check: %v", err)
	}
	return assembled
}

// stillAnchor is an anchor that reports no asset-layer progress.
func stillAnchor(head AnchorHead) Anchor {
	return Anchor{Contract: head.Contract, Height: head.Height, Hash: head.Hash}
}

// commitBlock applies a block and commits it, as a node does after a quorum.
func commitBlock(t *testing.T, state *State, genesis Genesis, b *Block) Hash {
	t.Helper()
	root, err := Apply(state, genesis, b)
	if err != nil {
		t.Fatalf("applying height %d: %v", b.Header.Height, err)
	}
	committed, version, err := state.Store().Commit()
	if err != nil {
		t.Fatalf("committing height %d: %v", b.Header.Height, err)
	}
	if version != int64(b.Header.Height) {
		t.Fatalf("height %d committed as store version %d", b.Header.Height, version)
	}
	var check Hash
	copy(check[:], committed)
	if check != root {
		t.Fatalf("committed root %s does not match the staged root %s", check.Short(), root.Short())
	}
	return root
}

// registerSeatTx builds the transaction that claims a seat.
func registerSeatTx(t *testing.T, h holder, nonce uint64, moniker string) Tx {
	t.Helper()
	seat := h.seat(moniker)
	proof, err := SignEVMDigest(PersonalDigest(SeatBindingMessage(testChainID, seat.PubKey, seat.L2Address)), h.evmKey)
	if err != nil {
		t.Fatalf("binding proof: %v", err)
	}
	body := &RegisterSeat{
		PubKey: seat.PubKey, L2Address: seat.L2Address, Proof: proof,
		Endpoint: seat.Endpoint, Moniker: seat.Moniker,
	}
	tx, err := NewTx(testChainID, h.signer(), nonce, body, SignWithEd25519(h.priv))
	if err != nil {
		t.Fatalf("register seat tx: %v", err)
	}
	return tx
}

// TestSeatJoinsAtTheNextBlock is requirement one. A newcomer stakes on the
// asset layer and sends one transaction; it is voting at the very next height,
// with no epoch boundary, no governance step and no operator.
func TestSeatJoinsAtTheNextBlock(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	genesis := testGenesis(t, founders...)
	state := openState(t)

	// Height 1 applies genesis. The founding set is 30+25+20+15 = 90.
	head := genesis.Anchor
	commitBlock(t, state, genesis, block(t, Header{Height: 1, Proposer: founders[0].seat("").ID()}, nil, stillAnchor(head)))

	set, err := state.SeatSet()
	if err != nil {
		t.Fatalf("voting set at height 1: %v", err)
	}
	if set.Len() != 4 || set.Total() != 90 {
		t.Fatalf("founding set is %d seats with %d power, want 4 and 90", set.Len(), set.Total())
	}

	// A newcomer stakes 12 units on the asset layer. The anchor is the only
	// way that fact reaches this chain.
	newcomer := newHolder(t)
	unit, _ := new(big.Int).SetString(testUnit, 10)
	amount := new(big.Int).Mul(unit, big.NewInt(12))
	staking := Anchor{
		Contract: testContract, Height: head.Height + 10, Hash: testEVMBlock,
		Events: []l2.Event{
			{
				Kind: l2.Staked, Contract: testContract, Account: newcomer.address,
				Amount: amount.String(), Bandwidth: 12, UnlockAt: 1797096200,
				BlockNumber: head.Height + 5, BlockHash: testEVMBlock, TxHash: testEVMBlock, LogIndex: 0,
			},
			{
				Kind: l2.BandwidthChanged, Contract: testContract, Account: newcomer.address,
				Amount: "0", Available: 12, Reserved: 0,
				BlockNumber: head.Height + 5, BlockHash: testEVMBlock, TxHash: testEVMBlock, LogIndex: 1,
			},
		},
	}
	commitBlock(t, state, genesis, block(t, Header{Height: 2, Proposer: founders[0].seat("").ID()}, nil, staking))

	// Stake alone does not make a seat: the key has to claim one.
	set, err = state.SeatSet()
	if err != nil {
		t.Fatalf("voting set at height 2: %v", err)
	}
	if set.Len() != 4 {
		t.Fatalf("set grew to %d seats on stake alone", set.Len())
	}

	// One transaction, and the newcomer is in the set at the next height.
	claim := registerSeatTx(t, newcomer, 0, "newcomer")
	commitBlock(t, state, genesis, block(t, Header{Height: 3, Proposer: founders[0].seat("").ID()},
		[]Tx{claim}, stillAnchor(AnchorHead{Contract: testContract, Height: staking.Height, Hash: staking.Hash})))

	set, err = state.SeatSet()
	if err != nil {
		t.Fatalf("voting set at height 3: %v", err)
	}
	if set.Len() != 5 {
		t.Fatalf("set has %d seats, want 5", set.Len())
	}
	if got := set.Power(newcomer.seat("").ID()); got != 12 {
		t.Fatalf("newcomer holds %d power, want 12", got)
	}
	if set.Total() != 102 {
		t.Fatalf("total power is %d, want 102", set.Total())
	}
	// 102 power needs 69 to decide; the four founders alone no longer have a
	// veto-proof majority without the new seat being counted.
	if set.Quorum() != 69 {
		t.Fatalf("quorum is %d, want 69", set.Quorum())
	}
}

// TestSeatLeavesAtTheNextBlock is the other half of requirement one: a seat
// can be given up at any height, including by the one key that holds it.
func TestSeatLeavesAtTheNextBlock(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	genesis := testGenesis(t, founders...)
	state := openState(t)
	head := genesis.Anchor
	commitBlock(t, state, genesis, block(t, Header{Height: 1}, nil, stillAnchor(head)))

	leaver := founders[3]
	body := &RemoveSeat{PubKey: leaver.seat("").PubKey}
	tx, err := NewTx(testChainID, leaver.signer(), 0, body, SignWithEd25519(leaver.priv))
	if err != nil {
		t.Fatalf("remove seat tx: %v", err)
	}
	commitBlock(t, state, genesis, block(t, Header{Height: 2}, []Tx{tx}, stillAnchor(head)))

	set, err := state.SeatSet()
	if err != nil {
		t.Fatalf("voting set: %v", err)
	}
	if set.Len() != 3 || set.Total() != 75 {
		t.Fatalf("set is %d seats with %d power, want 3 and 75", set.Len(), set.Total())
	}
	if set.Has(leaver.seat("").ID()) {
		t.Fatal("the seat that was given up is still in the voting set")
	}
}

// TestAnEventForAnAccountNeverSeenDoesNotHaltTheChain is what stopped
// linkis-1 on the cloud VMs at height 12012: an account that staked before
// genesis and held no seat topped its stake up, and the STAKE_INCREASED event
// could not be folded into a balance this chain had never recorded. Every
// proposer refused every anchor past that block, for good. The event must be
// set aside and the account read outright instead, after which it is known.
func TestAnEventForAnAccountNeverSeenDoesNotHaltTheChain(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	genesis := testGenesis(t, founders...)
	state := openState(t)
	head := genesis.Anchor
	commitBlock(t, state, genesis, block(t, Header{Height: 1}, nil, stillAnchor(head)))

	stranger := newHolder(t) // staked before genesis; no seat, no record here
	unit, _ := new(big.Int).SetString(testUnit, 10)
	topUp := Anchor{
		Contract: testContract, Height: head.Height + 100, Hash: testEVMBlock,
		Events: []l2.Event{
			{
				Kind: l2.StakeIncreased, Contract: testContract, Account: stranger.address,
				Amount: new(big.Int).Mul(unit, big.NewInt(1)).String(), Bandwidth: 1, UnlockAt: 1797281633,
				BlockNumber: head.Height + 50, BlockHash: testEVMBlock, TxHash: testEVMBlock, LogIndex: 1,
			},
			{
				Kind: l2.BandwidthChanged, Contract: testContract, Account: stranger.address,
				Amount: "0", Available: 3, Reserved: 0,
				BlockNumber: head.Height + 50, BlockHash: testEVMBlock, TxHash: testEVMBlock, LogIndex: 2,
			},
		},
	}
	commitBlock(t, state, genesis, block(t, Header{Height: 2}, nil, topUp))

	owed, err := RequiredPositions(state)
	if err != nil {
		t.Fatalf("positions owed: %v", err)
	}
	if !slices.Contains(owed, stranger.address) {
		t.Fatalf("positions owed are %v, want the account whose event was set aside", owed)
	}
	if _, found, err := state.Stake(stranger.address); err != nil || found {
		t.Fatalf("the set-aside event wrote a stake record (found %v, err %v)", found, err)
	}

	reading := Anchor{
		Contract: testContract, Height: topUp.Height + 10, Hash: testEVMBlock,
		Positions: []StakePosition{{
			Account: stranger.address, Staked: new(big.Int).Mul(unit, big.NewInt(3)).String(),
			Units: 3, Available: 3, UnlockAt: 1797281633,
		}},
	}
	commitBlock(t, state, genesis, block(t, Header{Height: 3}, nil, reading))

	account, found, err := state.Stake(stranger.address)
	if err != nil || !found {
		t.Fatalf("after the reading the account is still unknown (found %v, err %v)", found, err)
	}
	if account.Units != 3 {
		t.Fatalf("the account holds %d units after the reading, want 3", account.Units)
	}
	owed, err = RequiredPositions(state)
	if err != nil {
		t.Fatalf("positions owed: %v", err)
	}
	if slices.Contains(owed, stranger.address) {
		t.Fatal("the account is still owed a reading after it was read")
	}
}

// TestStakeMovesVotingPowerWithNoTransaction is requirement two. A balance
// changes on the asset layer; the anchor carries it into state; voting power
// follows. Nothing on this chain had to be told.
func TestStakeMovesVotingPowerWithNoTransaction(t *testing.T) {
	founders := []holder{newHolder(t), newHolder(t), newHolder(t), newHolder(t)}
	genesis := testGenesis(t, founders...)
	state := openState(t)
	head := genesis.Anchor
	commitBlock(t, state, genesis, block(t, Header{Height: 1}, nil, stillAnchor(head)))

	topped := founders[3] // 15 units at genesis
	unit, _ := new(big.Int).SetString(testUnit, 10)
	increase := Anchor{
		Contract: testContract, Height: head.Height + 100, Hash: testEVMBlock,
		Events: []l2.Event{
			{
				Kind: l2.StakeIncreased, Contract: testContract, Account: topped.address,
				Amount: new(big.Int).Mul(unit, big.NewInt(1)).String(), Bandwidth: 1, UnlockAt: 1797281633,
				BlockNumber: head.Height + 50, BlockHash: testEVMBlock, TxHash: testEVMBlock, LogIndex: 1,
			},
			{
				Kind: l2.BandwidthChanged, Contract: testContract, Account: topped.address,
				Amount: "0", Available: 16, Reserved: 0,
				BlockNumber: head.Height + 50, BlockHash: testEVMBlock, TxHash: testEVMBlock, LogIndex: 2,
			},
		},
	}
	commitBlock(t, state, genesis, block(t, Header{Height: 2}, nil, increase))

	set, err := state.SeatSet()
	if err != nil {
		t.Fatalf("voting set: %v", err)
	}
	if got := set.Power(topped.seat("").ID()); got != 16 {
		t.Fatalf("topped-up seat holds %d power, want 16", got)
	}
	if set.Total() != 91 {
		t.Fatalf("total power is %d, want 91", set.Total())
	}

	// And it moves back down again on an unstake.
	down := Anchor{
		Contract: testContract, Height: increase.Height + 10, Hash: testEVMBlock,
		Events: []l2.Event{
			{
				Kind: l2.Unstaked, Contract: testContract, Account: topped.address,
				Amount: new(big.Int).Mul(unit, big.NewInt(6)).String(), Bandwidth: 6, UnlockAt: 1797281633,
				BlockNumber: increase.Height + 5, BlockHash: testEVMBlock, TxHash: testEVMBlock, LogIndex: 0,
			},
			{
				Kind: l2.BandwidthChanged, Contract: testContract, Account: topped.address,
				Amount: "0", Available: 10, Reserved: 0,
				BlockNumber: increase.Height + 5, BlockHash: testEVMBlock, TxHash: testEVMBlock, LogIndex: 1,
			},
		},
	}
	commitBlock(t, state, genesis, block(t, Header{Height: 3}, nil, down))

	set, err = state.SeatSet()
	if err != nil {
		t.Fatalf("voting set: %v", err)
	}
	if got := set.Power(topped.seat("").ID()); got != 10 {
		t.Fatalf("after unstaking, the seat holds %d power, want 10", got)
	}
	if set.Total() != 85 {
		t.Fatalf("total power is %d, want 85", set.Total())
	}
}
