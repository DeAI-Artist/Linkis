package chain

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/P-HOW/linkis/internal/canonicaljson"
	"github.com/P-HOW/linkis/internal/l1store"
)

// Key layout. Every record lives under a prefix so the whole of a category can
// be enumerated, and proved, without a secondary index.
const (
	seatPrefix  = "seats/"
	stakePrefix = "stake/"
	// unreadPrefix marks a stake account that changed on the asset layer
	// before this chain had a record of it: it is owed a direct reading.
	unreadPrefix = "stake-unread/"
	noncePrefix  = "nonces/"
	resultPrefix = "results/"
	anchorKey    = "anchor"
	paramsKey    = "params"
)

// Params are the chain's constants, fixed at genesis.
type Params struct {
	ChainID string `json:"chain_id"`
	// StakeContract is the one contract whose stake events this chain reads.
	StakeContract string `json:"stake_contract"`
	// StakeUnit is how much stake, in wei, buys one unit of voting power. It
	// must match the asset-layer contract's own unit, or the two chains would
	// disagree about what a balance is worth.
	StakeUnit string `json:"stake_unit"`
	// L2Confirmations is how many EVM blocks must sit on top of a block before
	// this chain will anchor it. It is the chain's tolerance for reorgs on the
	// other side, and the only reason the anchor lags the EVM head at all.
	L2Confirmations uint64 `json:"l2_confirmations"`
	// BlockIntervalMillis is the target spacing between blocks.
	BlockIntervalMillis int64 `json:"block_interval_millis"`
	// MaxTxsPerBlock bounds a proposal so one proposer cannot make a block
	// nobody else can execute in time.
	MaxTxsPerBlock int `json:"max_txs_per_block"`
	// StateExpiry, when set, removes finished records from state once they
	// are old enough. Chains created before it existed take theirs from a
	// schedule instead; see scheduledExpiry.
	StateExpiry *StateExpiry `json:"state_expiry,omitempty"`
	// Market, when set, opens the service market. Chains created before it
	// existed take theirs from a schedule instead; see scheduledMarkets.
	Market *MarketSchedule `json:"market,omitempty"`
}

// Validate checks the parameters are usable.
func (p Params) Validate() error {
	if strings.TrimSpace(p.ChainID) == "" {
		return errors.New("chain id is required")
	}
	if _, err := normalizeEVMAddress(p.StakeContract); err != nil {
		return fmt.Errorf("stake contract: %w", err)
	}
	unit, ok := new(big.Int).SetString(p.StakeUnit, 10)
	if !ok || unit.Sign() <= 0 {
		return errors.New("stake unit must be a positive decimal amount of wei")
	}
	if p.L2Confirmations == 0 {
		return errors.New("at least one asset-layer confirmation is required")
	}
	if p.BlockIntervalMillis < 100 {
		return errors.New("block interval must be at least 100ms")
	}
	if p.MaxTxsPerBlock <= 0 {
		return errors.New("a block must be allowed at least one transaction")
	}
	if p.StateExpiry != nil {
		if err := p.StateExpiry.Validate(); err != nil {
			return err
		}
	}
	if p.Market != nil {
		if err := p.Market.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// Unit returns the stake that buys one unit of power.
func (p Params) Unit() *big.Int {
	unit, _ := new(big.Int).SetString(p.StakeUnit, 10)
	return unit
}

// StakeAccount is what this chain knows about one asset-layer stake balance.
//
// Staked is the authoritative figure and Units is derived from it. Available
// and Reserved describe how the account is using its bandwidth for serving
// work, and deliberately do not affect voting power: a provider that is busy
// serving traffic must not lose consensus weight for it.
type StakeAccount struct {
	Address   string `json:"address"`
	Staked    string `json:"staked"`
	Units     uint64 `json:"units"`
	Available uint64 `json:"available"`
	Reserved  uint64 `json:"reserved"`
	UnlockAt  uint64 `json:"unlock_at"`
	// Block is the asset-layer block that last changed this account.
	Block uint64 `json:"block"`
	// Frozen is set once the asset layer has frozen the account for a jail
	// this chain imposed. Omitted when false, so every account written before
	// freezing existed encodes, and hashes, exactly as it did.
	Frozen bool `json:"frozen,omitempty"`
}

// UnreadStake marks an account owed a direct reading, from the asset-layer
// block whose event could not be folded.
type UnreadStake struct {
	Since uint64 `json:"since"`
}

// Amount parses the staked balance.
func (a StakeAccount) Amount() (*big.Int, error) {
	value, ok := new(big.Int).SetString(a.Staked, 10)
	if !ok || value.Sign() < 0 {
		return nil, fmt.Errorf("stake account %s holds an unreadable balance %q", a.Address, a.Staked)
	}
	return value, nil
}

// CheckUnits verifies that the unit count still follows from the balance.
//
// The asset layer reports both, and they are redundant on purpose: if the two
// ever disagree, this chain has misread a log or the contract's unit has
// changed under it. Either way the right move is to stop rather than to write
// voting power derived from a number nobody agrees on.
func (a StakeAccount) CheckUnits(unit *big.Int) error {
	amount, err := a.Amount()
	if err != nil {
		return err
	}
	expected := new(big.Int).Quo(amount, unit)
	if !expected.IsUint64() || expected.Uint64() != a.Units {
		return fmt.Errorf("stake account %s holds %s wei, which is %s units, but carries %d",
			a.Address, a.Staked, expected.String(), a.Units)
	}
	return nil
}

// AnchorHead is how far this chain has confirmed the asset layer.
type AnchorHead struct {
	Contract string `json:"contract"`
	Height   uint64 `json:"height"`
	Hash     string `json:"hash"`
	// ProviderRegistry is the registry whose changes every anchor carries once
	// the market is open, and ProviderChanges how many of them have been read.
	// Omitted before then, so older heads encode as they did.
	ProviderRegistry string `json:"provider_registry,omitempty"`
	ProviderChanges  uint64 `json:"provider_changes,omitempty"`
}

// State is the chain's state: a versioned Merkle tree with typed accessors.
//
// Reads see the block being executed, so a transaction observes the writes of
// the transactions before it in the same block.
type State struct {
	store *l1store.Store
	// history answers for a height whose state version this node has
	// pruned, from the header and voting set the block store keeps.
	history func(height uint64) (*SeatSet, error)
	// expiry is set while a block that follows the state-expiry rule is being
	// applied, and nil otherwise.
	expiry *expiryClock
	// market is set the same way while the service market is open.
	market *market
}

// UseHistory names where voting sets of pruned heights are read from.
func (s *State) UseHistory(history func(height uint64) (*SeatSet, error)) { s.history = history }

// NewState wraps a store.
func NewState(store *l1store.Store) *State { return &State{store: store} }

// Store exposes the underlying tree for staging, committing and proving.
func (s *State) Store() *l1store.Store { return s.store }

func (s *State) get(key string) ([]byte, error) {
	return s.store.Get([]byte(key), 0)
}

func (s *State) put(key string, value any) error {
	raw, err := canonicaljson.Marshal(value)
	if err != nil {
		return fmt.Errorf("encoding %s: %w", key, err)
	}
	return s.store.Set([]byte(key), raw)
}

// Params reads the chain parameters.
func (s *State) Params() (Params, error) {
	raw, err := s.get(paramsKey)
	if err != nil {
		return Params{}, err
	}
	if len(raw) == 0 {
		return Params{}, errors.New("chain parameters are not set: state was never initialized")
	}
	var params Params
	if err := json.Unmarshal(raw, &params); err != nil {
		return Params{}, fmt.Errorf("decoding chain parameters: %w", err)
	}
	return params, nil
}

// SetParams writes the chain parameters.
func (s *State) SetParams(params Params) error {
	if err := params.Validate(); err != nil {
		return err
	}
	return s.put(paramsKey, params)
}

// Anchor reads how far the asset layer has been confirmed.
func (s *State) Anchor() (AnchorHead, error) {
	raw, err := s.get(anchorKey)
	if err != nil {
		return AnchorHead{}, err
	}
	if len(raw) == 0 {
		return AnchorHead{}, errors.New("asset-layer anchor is not set: state was never initialized")
	}
	var head AnchorHead
	if err := json.Unmarshal(raw, &head); err != nil {
		return AnchorHead{}, fmt.Errorf("decoding asset-layer anchor: %w", err)
	}
	return head, nil
}

// SetAnchor advances the asset-layer anchor.
func (s *State) SetAnchor(head AnchorHead) error { return s.put(anchorKey, head) }

// Seat reads one seat record.
func (s *State) Seat(id SeatID) (Seat, bool, error) {
	raw, err := s.get(seatPrefix + string(id))
	if err != nil {
		return Seat{}, false, err
	}
	if len(raw) == 0 {
		return Seat{}, false, nil
	}
	var seat Seat
	if err := json.Unmarshal(raw, &seat); err != nil {
		return Seat{}, false, fmt.Errorf("decoding seat %s: %w", id.Short(), err)
	}
	return seat, true, nil
}

// SetSeat writes a seat record.
func (s *State) SetSeat(seat Seat) error {
	seat = seat.Normalized()
	if err := seat.Validate(); err != nil {
		return err
	}
	return s.put(seatPrefix+string(seat.ID()), seat)
}

// RemoveSeat drops a seat record, reporting whether it was there.
func (s *State) RemoveSeat(id SeatID) (bool, error) {
	return s.store.Remove([]byte(seatPrefix + string(id)))
}

// SeatRecords lists every registered seat, in key order.
func (s *State) SeatRecords() ([]Seat, error) {
	entries := s.store.WorkingEntries([]byte(seatPrefix))
	seats := make([]Seat, 0, len(entries))
	for _, entry := range entries {
		var seat Seat
		if err := json.Unmarshal(entry.Value, &seat); err != nil {
			return nil, fmt.Errorf("decoding seat at %s: %w", string(entry.Key), err)
		}
		seats = append(seats, seat)
	}
	return seats, nil
}

// Stake reads one stake account.
func (s *State) Stake(address string) (StakeAccount, bool, error) {
	normalized, err := normalizeEVMAddress(address)
	if err != nil {
		return StakeAccount{}, false, err
	}
	raw, err := s.get(stakePrefix + normalized)
	if err != nil {
		return StakeAccount{}, false, err
	}
	if len(raw) == 0 {
		return StakeAccount{}, false, nil
	}
	var account StakeAccount
	if err := json.Unmarshal(raw, &account); err != nil {
		return StakeAccount{}, false, fmt.Errorf("decoding stake account %s: %w", normalized, err)
	}
	return account, true, nil
}

// SetStake writes a stake account.
func (s *State) SetStake(account StakeAccount) error {
	normalized, err := normalizeEVMAddress(account.Address)
	if err != nil {
		return err
	}
	account.Address = normalized
	return s.put(stakePrefix+normalized, account)
}

// Nonce reads the next nonce a signer must use.
func (s *State) Nonce(signer Signer) (uint64, error) {
	raw, err := s.get(noncePrefix + string(signer))
	if err != nil {
		return 0, err
	}
	if len(raw) == 0 {
		return 0, nil
	}
	var nonce uint64
	if err := json.Unmarshal(raw, &nonce); err != nil {
		return 0, fmt.Errorf("decoding nonce for %s: %w", signer.Short(), err)
	}
	return nonce, nil
}

// SetNonce records the next nonce a signer must use.
func (s *State) SetNonce(signer Signer, next uint64) error {
	return s.put(noncePrefix+string(signer), next)
}

// TxResult is the recorded outcome of a transaction.
//
// A transaction that was properly authorized but could not be carried out is
// recorded as failed rather than making the whole block invalid. Otherwise one
// transaction that has become impossible — a seat claim whose stake has since
// moved, say — would sit in every mempool and stop block production for good.
type TxResult struct {
	Height uint64 `json:"height"`
	Index  int    `json:"index"`
	OK     bool   `json:"ok"`
}

// Result reads a transaction's outcome.
func (s *State) Result(tx Hash) (TxResult, bool, error) {
	raw, err := s.get(resultPrefix + tx.String())
	if err != nil {
		return TxResult{}, false, err
	}
	if len(raw) == 0 {
		return TxResult{}, false, nil
	}
	var result TxResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return TxResult{}, false, fmt.Errorf("decoding result for %s: %w", tx.Short(), err)
	}
	return result, true, nil
}

// SetResult records a transaction's outcome.
func (s *State) SetResult(tx Hash, result TxResult) error {
	if err := s.put(resultPrefix+tx.String(), result); err != nil {
		return err
	}
	return s.scheduleExpiry(expireResult, tx.String())
}

// SeatSet builds the voting set from current state.
//
// This is the whole of requirement one. The set is not stored anywhere: it is
// derived, every height, by joining the seat records with the stake accounts
// they are bound to. A transaction that adds or drops a seat record therefore
// changes the voting set at the very next block, and a balance moving on the
// asset layer changes voting power with no transaction on this chain at all.
func (s *State) SeatSet() (*SeatSet, error) {
	params, err := s.Params()
	if err != nil {
		return nil, err
	}
	records, err := s.SeatRecords()
	if err != nil {
		return nil, err
	}
	return deriveSeatSet(params, records, s.get)
}

// deriveSeatSet is the one rule that turns seat records and stake into a
// voting set, over whichever version of state lookup reads. Keeping a single
// rule is what makes the set judged in evidence the set that voted.
func deriveSeatSet(params Params, records []Seat, lookup func(string) ([]byte, error)) (*SeatSet, error) {
	unit := params.Unit()
	active := make([]ActiveSeat, 0, len(records))
	for _, seat := range records {
		seat = seat.Normalized()
		address, err := normalizeEVMAddress(seat.L2Address)
		if err != nil {
			return nil, err
		}
		seat.L2Address = address
		// A tombstoned key or a jailed stake account carries no power. The
		// slashing also removes the seat record; this check is what keeps a
		// record written afterwards from bringing the power back.
		excluded, err := barred(lookup, seat)
		if err != nil {
			return nil, err
		}
		if excluded {
			continue
		}
		raw, err := lookup(stakePrefix + address)
		if err != nil {
			return nil, err
		}
		var account StakeAccount
		found := len(raw) != 0
		if found {
			if err := json.Unmarshal(raw, &account); err != nil {
				return nil, fmt.Errorf("decoding stake account %s: %w", seat.L2Address, err)
			}
		}
		if !found {
			// The seat is registered but its stake account has never been
			// seen on the asset layer. It holds no power until it is.
			continue
		}
		if err := account.CheckUnits(unit); err != nil {
			return nil, err
		}
		active = append(active, ActiveSeat{Seat: seat, Power: account.Units})
	}
	set, err := NewSeatSet(active)
	if err != nil {
		// A chain whose every seat has unstaked has no one left who may
		// decide anything. Halting is the honest outcome; inventing a quorum
		// out of seats with no stake would not be consensus.
		return nil, fmt.Errorf("deriving the voting set: %w", err)
	}
	return set, nil
}
