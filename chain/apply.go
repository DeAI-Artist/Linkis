package chain

import (
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"

	"github.com/P-HOW/linkis/chain/l2"
)

// Genesis is the agreed starting point.
//
// It names the asset-layer block the chain starts from and the stake balances
// as of that block, so genesis is not a matter of trust: anyone can read the
// stake contract at that block and check every figure in this file for
// themselves before joining.
type Genesis struct {
	Params Params         `json:"params"`
	Time   int64          `json:"time"`
	Anchor AnchorHead     `json:"anchor"`
	Seats  []Seat         `json:"seats"`
	Stake  []StakeAccount `json:"stake"`
	// Actors bootstraps the role registry. It may be empty: a seat acts as a
	// coordinator, so the voting set can always register the first actor.
	Actors []Actor `json:"actors"`
}

// Validate checks the genesis file on its own terms.
func (g Genesis) Validate() error {
	if err := g.Params.Validate(); err != nil {
		return err
	}
	contract, err := normalizeEVMAddress(g.Params.StakeContract)
	if err != nil {
		return err
	}
	if g.Anchor.Contract != contract {
		return fmt.Errorf("genesis anchor names contract %s but the chain's stake contract is %s",
			g.Anchor.Contract, contract)
	}
	if len(g.Anchor.Hash) != 66 {
		return errors.New("genesis anchor needs the hash of the asset-layer block it starts from")
	}
	if g.Time <= 0 {
		return errors.New("genesis time is required")
	}
	if len(g.Seats) == 0 {
		return errors.New("genesis needs at least one seat")
	}
	signers := make(map[Signer]struct{}, len(g.Actors))
	for _, actor := range g.Actors {
		if err := identifier("genesis actor id", actor.ID); err != nil {
			return err
		}
		if err := actor.Signer.Validate(); err != nil {
			return fmt.Errorf("genesis actor %s: %w", actor.ID, err)
		}
		if !actor.Role.Valid() {
			return fmt.Errorf("genesis actor %s has unknown role %q", actor.ID, actor.Role)
		}
		if _, clash := signers[actor.Signer]; clash {
			return fmt.Errorf("genesis gives %s two roles", actor.Signer.Short())
		}
		signers[actor.Signer] = struct{}{}
	}
	unit := g.Params.Unit()
	balances := make(map[string]StakeAccount, len(g.Stake))
	for _, account := range g.Stake {
		address, err := normalizeEVMAddress(account.Address)
		if err != nil {
			return fmt.Errorf("genesis stake account: %w", err)
		}
		account.Address = address
		if _, clash := balances[address]; clash {
			return fmt.Errorf("genesis lists stake account %s twice", address)
		}
		if err := account.CheckUnits(unit); err != nil {
			return fmt.Errorf("genesis stake: %w", err)
		}
		balances[address] = account
	}
	// Reuse the real set builder, so a genesis file that could not produce a
	// working voting set is rejected here rather than at the first block.
	active := make([]ActiveSeat, 0, len(g.Seats))
	for _, seat := range g.Seats {
		seat = seat.Normalized()
		if err := seat.Validate(); err != nil {
			return fmt.Errorf("genesis seat: %w", err)
		}
		active = append(active, ActiveSeat{Seat: seat, Power: balances[seat.L2Address].Units})
	}
	if _, err := NewSeatSet(active); err != nil {
		return fmt.Errorf("genesis voting set: %w", err)
	}
	return nil
}

// SeatSet derives the voting set for the first block, straight from the file.
//
// Height one is the only block whose set cannot be read from state, because
// genesis is applied as part of executing it. Every node derives the set from
// the same file by the same rule, so there is nothing to agree about.
func (g Genesis) SeatSet() (*SeatSet, error) {
	if err := g.Validate(); err != nil {
		return nil, err
	}
	balances := make(map[string]uint64, len(g.Stake))
	for _, account := range g.Stake {
		address, _ := normalizeEVMAddress(account.Address)
		balances[address] = account.Units
	}
	active := make([]ActiveSeat, 0, len(g.Seats))
	for _, seat := range g.Seats {
		seat = seat.Normalized()
		active = append(active, ActiveSeat{Seat: seat, Power: balances[seat.L2Address]})
	}
	return NewSeatSet(active)
}

// Hash identifies the genesis file, so two nodes cannot silently join
// different chains that happen to share a name.
func (g Genesis) Hash() (Hash, error) { return HashOf(g) }

// RequiredPositions mirrors the state-based rule for the first block, whose
// state does not exist yet. A genesis seat whose balance genesis does not
// state is owed a reading like any other.
func (g Genesis) RequiredPositions() []string {
	stated := make(map[string]struct{}, len(g.Stake))
	for _, account := range g.Stake {
		if address, err := normalizeEVMAddress(account.Address); err == nil {
			stated[address] = struct{}{}
		}
	}
	wanted := make([]string, 0)
	seen := make(map[string]struct{}, len(g.Seats))
	for _, seat := range g.Seats {
		address := seat.Normalized().L2Address
		if _, ok := stated[address]; ok {
			continue
		}
		if _, ok := seen[address]; ok {
			continue
		}
		seen[address] = struct{}{}
		wanted = append(wanted, address)
	}
	sort.Strings(wanted)
	if len(wanted) > MaxAnchorPositions {
		wanted = wanted[:MaxAnchorPositions]
	}
	return wanted
}

// applyGenesis writes the starting state. It runs inside the execution of
// block one, which keeps one invariant true everywhere else: the state root of
// height H is store version H, with no offset to remember.
func applyGenesis(state *State, genesis Genesis) error {
	if err := genesis.Validate(); err != nil {
		return err
	}
	if err := state.SetParams(genesis.Params); err != nil {
		return err
	}
	if err := state.SetAnchor(genesis.Anchor); err != nil {
		return err
	}
	for _, account := range genesis.Stake {
		if err := state.SetStake(account); err != nil {
			return err
		}
	}
	for _, seat := range genesis.Seats {
		if err := state.SetSeat(seat); err != nil {
			return err
		}
	}
	for _, actor := range genesis.Actors {
		if err := putRecord(state, actorPrefix+string(actor.Signer), actor); err != nil {
			return err
		}
	}
	return nil
}

// Apply executes a block against state and returns the resulting state root.
//
// It leaves the store staged rather than committed: a node has to execute a
// proposal to learn its root before it can decide whether to vote for it, and
// most of what it executes it must then be able to undo. The caller commits
// after a quorum of precommits, or rolls back.
func Apply(state *State, genesis Genesis, block *Block) (Hash, error) {
	if block == nil {
		return ZeroHash, errors.New("no block to apply")
	}
	height := block.Header.Height
	if height == 0 {
		return ZeroHash, errors.New("block height must be positive")
	}
	if err := state.Store().StageHeight(int64(height)); err != nil {
		return ZeroHash, err
	}
	if height == 1 {
		if err := applyGenesis(state, genesis); err != nil {
			return ZeroHash, fmt.Errorf("applying genesis: %w", err)
		}
	}
	params, err := state.Params()
	if err != nil {
		return ZeroHash, err
	}
	if params.ChainID != block.Header.ChainID {
		return ZeroHash, fmt.Errorf("block belongs to chain %q, not %q", block.Header.ChainID, params.ChainID)
	}
	if len(block.Txs) > params.MaxTxsPerBlock {
		return ZeroHash, fmt.Errorf("block carries %d transactions, more than the %d allowed",
			len(block.Txs), params.MaxTxsPerBlock)
	}
	// The voting set that governs this block is the one in force before it:
	// the same set the engine checked the commit against. Deriving it here,
	// rather than after the anchor, keeps authorization inside a block
	// independent of what that block does to anyone's stake.
	seats, err := state.SeatSet()
	if err != nil {
		return ZeroHash, err
	}
	before, err := state.Anchor()
	if err != nil {
		return ZeroHash, err
	}
	if err := applyAnchor(state, params, block.Anchor); err != nil {
		return ZeroHash, fmt.Errorf("applying asset-layer anchor: %w", err)
	}
	if rule := genesis.expiry(); rule != nil && block.Header.Time >= rule.From {
		state.expiry = &expiryClock{rule: *rule, now: block.Header.Time}
		defer func() { state.expiry = nil }()
		if err := startExpiry(state); err != nil {
			return ZeroHash, fmt.Errorf("starting state expiry: %w", err)
		}
	}
	if schedule := genesis.market(); schedule != nil && block.Header.Time >= schedule.From {
		open, err := openMarket(state, *schedule, block.Header, seats)
		if err != nil {
			return ZeroHash, fmt.Errorf("opening the service market: %w", err)
		}
		open.vault = params.StakeContract
		state.market = open
		defer func() { state.market = nil }()
		if err := open.turnEpoch(); err != nil {
			return ZeroHash, err
		}
		if err := open.admit(block.Anchor, before.ProviderChanges); err != nil {
			return ZeroHash, fmt.Errorf("reading provider changes: %w", err)
		}
	}
	for position, tx := range block.Txs {
		digest, err := tx.TxHash()
		if err != nil {
			return ZeroHash, fmt.Errorf("transaction %d: %w", position, err)
		}
		applied, err := applyTx(state, params, txEnv{
			height: height, time: block.Header.Time, seats: seats,
			parent:     block.Header.Parent,
			stakeTotal: block.Anchor.StakeTotal, stakeTotalKnown: block.Anchor.StakeTotalKnown,
			history: func(at uint64) (*SeatSet, error) { return SeatSetAt(state, genesis, at) },
		}, tx)
		if err != nil {
			// The transaction was not even authorized to be here: a bad
			// signature, a replayed nonce, an unknown kind. A proposer that
			// includes one has produced an invalid block, and saying so is
			// what stops it being able to fill blocks with junk.
			return ZeroHash, fmt.Errorf("transaction %d is not admissible: %w", position, err)
		}
		if err := state.SetResult(digest, TxResult{Height: height, Index: position, OK: applied == nil}); err != nil {
			return ZeroHash, err
		}
	}
	if state.market != nil {
		if err := state.market.close(); err != nil {
			return ZeroHash, fmt.Errorf("closing the service market's block: %w", err)
		}
	}
	if state.expiry != nil {
		if _, err := expireDue(state); err != nil {
			return ZeroHash, fmt.Errorf("expiring records: %w", err)
		}
	}
	var root Hash
	copy(root[:], state.Store().WorkingHash())
	return root, nil
}

// MaxAnchorPositions bounds how many balances one block reads outright. Any
// beyond it are read by the blocks that follow, in the same fixed order.
const MaxAnchorPositions = 64

// RequiredPositions lists the addresses an anchor must read outright: every
// seat whose stake this chain has no record of, in seat order; every account
// whose stake events arrived before this chain knew it; and every jailed
// account whose freeze is attested here but not yet seen carried out.
//
// The second kind is how a freeze reaches this chain. The vault's Frozen event
// is not in the stream of stake events the anchor folds -- adding a kind to
// that stream would change how every committed anchor re-checks -- so the
// account is read directly until the reading says it is frozen. Older anchors
// carried no such readings, which a block is allowed to do: it may read fewer
// balances than are owed, never more.
//
// It is a pure function of state, so a proposer and its verifiers arrive at
// the same list. That is what keeps a direct read from being a way for a
// proposer to inject a balance of its choosing: it can only read the addresses
// state says are owed a reading.
func RequiredPositions(state *State) ([]string, error) {
	seats, err := state.SeatRecords()
	if err != nil {
		return nil, err
	}
	sort.Slice(seats, func(i, j int) bool { return seats[i].ID() < seats[j].ID() })
	wanted := make([]string, 0, len(seats))
	seen := make(map[string]struct{}, len(seats))
	for _, seat := range seats {
		if _, already := seen[seat.L2Address]; already {
			continue
		}
		_, found, err := state.Stake(seat.L2Address)
		if err != nil {
			return nil, err
		}
		if found {
			continue
		}
		seen[seat.L2Address] = struct{}{}
		wanted = append(wanted, seat.L2Address)
		if len(wanted) == MaxAnchorPositions {
			break
		}
	}
	// Accounts whose events arrived before this chain knew them.
	for _, entry := range state.store.WorkingEntries([]byte(unreadPrefix)) {
		address := strings.TrimPrefix(string(entry.Key), unreadPrefix)
		if _, already := seen[address]; already || len(wanted) == MaxAnchorPositions {
			continue
		}
		seen[address] = struct{}{}
		wanted = append(wanted, address)
	}
	if len(wanted) < MaxAnchorPositions {
		pending, err := state.freezesAwaited()
		if err != nil {
			return nil, err
		}
		for _, address := range pending {
			if _, already := seen[address]; already {
				continue
			}
			seen[address] = struct{}{}
			wanted = append(wanted, address)
			if len(wanted) == MaxAnchorPositions {
				break
			}
		}
	}
	// The anchor carries them in address order, which is also what a verifier
	// checks against.
	sort.Strings(wanted)
	return wanted, nil
}

// applyAnchor folds the asset layer's stake events into state.
func applyAnchor(state *State, params Params, anchor Anchor) error {
	head, err := state.Anchor()
	if err != nil {
		return err
	}
	if err := anchor.Validate(head); err != nil {
		return err
	}
	// The set of balances this block may read outright is settled before any
	// of it is applied, so it cannot be influenced by the block itself.
	owed, err := RequiredPositions(state)
	if err != nil {
		return err
	}
	if len(anchor.Positions) > len(owed) {
		return fmt.Errorf("anchor reads %d balances but only %d are owed", len(anchor.Positions), len(owed))
	}
	allowed := make(map[string]struct{}, len(owed))
	for _, address := range owed {
		allowed[address] = struct{}{}
	}
	for _, position := range anchor.Positions {
		address, err := normalizeEVMAddress(position.Account)
		if err != nil {
			return err
		}
		if _, ok := allowed[address]; !ok {
			return fmt.Errorf("anchor reads %s, which no seat is owed a reading for", address)
		}
	}
	touched := make(map[string]struct{}, len(anchor.Events))
	unknown := make(map[string]struct{})
	for position, event := range anchor.Events {
		address, err := normalizeEVMAddress(event.Account)
		if err != nil {
			return fmt.Errorf("event %d account: %w", position, err)
		}
		if _, skip := unknown[address]; skip {
			continue
		}
		account, found, err := state.Stake(address)
		if err != nil {
			return err
		}
		if !found && event.Kind != l2.Staked {
			// An account this chain has never seen staked before the anchor
			// began and held no seat at genesis, so nobody read it. Its event
			// changes a balance this chain does not know and cannot be
			// folded; refusing it would refuse every anchor past this block,
			// which is how linkis-1 stopped at height 12012. The account is
			// read outright instead (see RequiredPositions), and the rest of
			// its events in this range are left to that reading.
			if err := putRecord(state, unreadPrefix+address, UnreadStake{Since: event.BlockNumber}); err != nil {
				return err
			}
			unknown[address] = struct{}{}
			continue
		}
		if !found {
			account = StakeAccount{Address: address, Staked: "0"}
		}
		updated, err := applyStakeEvent(account, event)
		if err != nil {
			return fmt.Errorf("event %d (%s at asset-layer block %d, log %d): %w",
				position, event.Kind, event.BlockNumber, event.LogIndex, err)
		}
		if err := state.SetStake(updated); err != nil {
			return err
		}
		touched[address] = struct{}{}
	}
	// Direct reads are applied last and overwrite. A read taken at the
	// anchor's own block already reflects every event in the range, so
	// applying it first and then the events would count them twice.
	unit := params.Unit()
	for _, position := range anchor.Positions {
		address, err := normalizeEVMAddress(position.Account)
		if err != nil {
			return err
		}
		account := StakeAccount{
			Address: address, Staked: position.Staked, Units: position.Units,
			Available: position.Available, Reserved: position.Reserved,
			UnlockAt: position.UnlockAt, Block: anchor.Height, Frozen: position.Frozen,
		}
		if err := account.CheckUnits(unit); err != nil {
			return fmt.Errorf("anchored position: %w", err)
		}
		if err := state.SetStake(account); err != nil {
			return err
		}
		delete(touched, address)
		if _, err := state.store.Remove([]byte(unreadPrefix + address)); err != nil {
			return err
		}
	}
	// The invariants are checked once per account at the end of the range,
	// not after each event: a single asset-layer transaction can emit a
	// balance change and a bandwidth change in either order, and only their
	// combined effect has to be consistent.
	for address := range touched {
		account, found, err := state.Stake(address)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("stake account %s vanished while being written", address)
		}
		if err := account.CheckUnits(unit); err != nil {
			return err
		}
		if account.Available+account.Reserved != account.Units {
			return fmt.Errorf("stake account %s holds %d units but accounts for %d available and %d reserved",
				address, account.Units, account.Available, account.Reserved)
		}
	}
	head.Height, head.Hash = anchor.Height, anchor.Hash
	if anchor.Providers != nil {
		head.ProviderChanges = anchor.Providers.UpTo
	}
	return state.SetAnchor(head)
}

// applyStakeEvent is the whole of this chain's reading of the asset layer.
func applyStakeEvent(account StakeAccount, event l2.Event) (StakeAccount, error) {
	balance, err := account.Amount()
	if err != nil {
		return StakeAccount{}, err
	}
	switch event.Kind {
	case l2.Staked:
		if balance.Sign() != 0 {
			return StakeAccount{}, fmt.Errorf("account already holds %s wei, so this is not a first stake", account.Staked)
		}
		amount, err := eventAmount(event)
		if err != nil {
			return StakeAccount{}, err
		}
		account.Staked = amount.String()
		account.Units = event.Bandwidth
		account.UnlockAt = event.UnlockAt

	case l2.StakeIncreased:
		if balance.Sign() == 0 {
			return StakeAccount{}, errors.New("account holds nothing, so there is no stake to increase")
		}
		amount, err := eventAmount(event)
		if err != nil {
			return StakeAccount{}, err
		}
		account.Staked = new(big.Int).Add(balance, amount).String()
		account.Units += event.Bandwidth
		// A top-up may extend the lock but must never shorten it, or a holder
		// could keep voting power while making it withdrawable sooner.
		if event.UnlockAt < account.UnlockAt {
			return StakeAccount{}, fmt.Errorf("top-up moves the unlock time back from %d to %d",
				account.UnlockAt, event.UnlockAt)
		}
		account.UnlockAt = event.UnlockAt

	case l2.Unstaked:
		amount, err := eventAmount(event)
		if err != nil {
			return StakeAccount{}, err
		}
		if balance.Cmp(amount) < 0 {
			return StakeAccount{}, fmt.Errorf("account holds %s wei, less than the %s being withdrawn",
				account.Staked, amount.String())
		}
		if event.Bandwidth > account.Units {
			return StakeAccount{}, fmt.Errorf("account holds %d units, fewer than the %d being withdrawn",
				account.Units, event.Bandwidth)
		}
		account.Staked = new(big.Int).Sub(balance, amount).String()
		account.Units -= event.Bandwidth
		account.UnlockAt = event.UnlockAt

	case l2.BandwidthChanged:
		account.Available = event.Available
		account.Reserved = event.Reserved

	default:
		return StakeAccount{}, fmt.Errorf("unknown asset-layer event kind %q", event.Kind)
	}
	account.Block = event.BlockNumber
	return account, nil
}

func eventAmount(event l2.Event) (*big.Int, error) {
	amount, ok := new(big.Int).SetString(event.Amount, 10)
	if !ok || amount.Sign() < 0 {
		return nil, fmt.Errorf("event carries an unreadable amount %q", event.Amount)
	}
	return amount, nil
}

// applyTx authorizes and applies one transaction.
//
// The two return values carry different kinds of bad news. An error means the
// transaction had no business being in the block at all, and the block is
// invalid. A non-nil first value means the transaction was admissible but
// could not be carried out: it is recorded as failed, its nonce is spent, and
// the block stands. Every handler below validates fully before it writes
// anything, which is what makes a failure leave no trace but the nonce.
// txEnv is what a handler may know about the block its transaction is in.
// Nothing else about the block is visible, so a handler cannot come to depend
// on who proposed it or how it was gossiped.
type txEnv struct {
	height uint64
	time   int64
	seats  *SeatSet
	// parent is the hash of the block before this one. It is what a cashout
	// attestation cites as the state of this chain that authorized it: a
	// block hash commits to every block and every state root behind it.
	parent Hash
	// stakeTotal is every observable unit of stake the asset-layer contract
	// holds at this block's anchor, and stakeTotalKnown whether it could say.
	// It is the denominator the paying contract divides by, which is not this
	// chain's own: see Anchor.StakeTotal.
	stakeTotal      uint64
	stakeTotalKnown bool
	// history derives the voting set that governed an earlier height, which
	// is what evidence of equivocation at that height is judged against.
	history func(height uint64) (*SeatSet, error)
}

func applyTx(state *State, params Params, env txEnv, tx Tx) (error, error) {
	body, err := tx.Check(params.ChainID)
	if err != nil {
		return nil, err
	}
	expected, err := state.Nonce(tx.From)
	if err != nil {
		return nil, err
	}
	if tx.Nonce != expected {
		return nil, fmt.Errorf("signer %s used nonce %d, expected %d", tx.From.Short(), tx.Nonce, expected)
	}
	if err := state.SetNonce(tx.From, expected+1); err != nil {
		return nil, err
	}
	switch payload := body.(type) {
	case *RegisterSeat:
		// Claiming a seat needs no role: the stake is the credential, and
		// requiring a role as well would put the voting set back in the gift
		// of whoever hands out roles.
		return applyRegisterSeat(state, params, tx, *payload), nil
	case *RemoveSeat:
		return applyRemoveSeat(state, tx, *payload), nil
	case *ReportEquivocation:
		// Reporting needs no role either: the proof is signed by the accused.
		return applyReportEquivocation(state, params, env, tx, *payload), nil
	}
	if failure, handled := applyMarketTx(state, tx, body); handled {
		return failure, nil
	}
	if err := authorize(state, body, tx.From, env.seats); err != nil {
		return err, nil
	}
	// A freeze is bound to the stake contract, which only the parameters know.
	switch payload := body.(type) {
	case *RequestFreeze:
		return applyRequestFreeze(state, params, env, *payload), nil
	case *SignFreeze:
		return applySignFreeze(state, env, *payload), nil
	case *RequestSeats:
		return applyRequestSeats(state, env, tx.From, *payload), nil
	case *SignSeats:
		return applySignSeats(state, env, *payload), nil
	case *SignPenalty:
		return applySignPenalty(state, env, *payload), nil
	}
	if failure, handled := applyBusinessTx(state, env, body); handled {
		return failure, nil
	}
	return nil, fmt.Errorf("no handler for transaction kind %s", body.Kind())
}

func applyRegisterSeat(state *State, params Params, tx Tx, body RegisterSeat) error {
	seat := body.Seat()
	// The consensus key must sign for itself. Anyone could otherwise register
	// a seat for a key they do not hold, filling the set with power that can
	// never actually vote.
	key, err := seat.VerifyKey()
	if err != nil {
		return err
	}
	if tx.From != Ed25519Signer(key) {
		return fmt.Errorf("a seat must be registered by its own consensus key, not by %s", tx.From.Short())
	}
	if err := body.VerifyBinding(params.ChainID); err != nil {
		return err
	}
	// Slashing is permanent. A tombstoned key may not come back, and a jailed
	// account may not fund a seat under any key.
	if record, done, err := state.Tombstone(seat.ID()); err != nil {
		return err
	} else if done {
		return fmt.Errorf("seat %s was tombstoned at height %d for equivocating at height %d",
			seat.ID().Short(), record.SlashedAt, record.Height)
	}
	if record, jailed, err := state.Jail(seat.L2Address); err != nil {
		return err
	} else if jailed {
		return fmt.Errorf("stake account %s was jailed at height %d for seat %s equivocating",
			seat.L2Address, record.SlashedAt, record.Seat.Short())
	}
	// One stake account funds one seat. Allowing two would let a single
	// balance be counted twice in the voting power.
	existing, err := state.SeatRecords()
	if err != nil {
		return err
	}
	for _, other := range existing {
		if other.L2Address == seat.L2Address && other.ID() != seat.ID() {
			return fmt.Errorf("stake account %s already funds seat %s", seat.L2Address, other.ID().Short())
		}
	}
	return state.SetSeat(seat)
}

func applyRemoveSeat(state *State, tx Tx, body RemoveSeat) error {
	id := body.SeatID()
	key, err := (Seat{PubKey: body.PubKey}).VerifyKey()
	if err != nil {
		return err
	}
	if tx.From != Ed25519Signer(key) {
		return fmt.Errorf("a seat may only be given up by its own consensus key, not by %s", tx.From.Short())
	}
	removed, err := state.RemoveSeat(id)
	if err != nil {
		return err
	}
	if !removed {
		return fmt.Errorf("seat %s is not registered", id.Short())
	}
	return nil
}
