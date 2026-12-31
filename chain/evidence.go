package chain

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/P-HOW/linkis/internal/l1store"
)

// Slashing.
//
// Equivocation — one seat signing two different votes in the same step of the
// same round — is the one fault a BFT chain can prove rather than suspect, and
// it is the fault that breaks safety: a seat that will sign both sides of a
// fork is how two honest halves get to commit different blocks. Until now the
// engine produced the proof and the node logged it, so double-signing cost
// nothing.
//
// The penalty is applied by this chain alone and needs no write on the asset
// layer:
//
//   - the consensus key is tombstoned: it can never hold a seat again;
//   - the stake account that funded it is jailed: no key can draw voting power
//     from it again, so the stake is out of consensus for good;
//   - every seat record bound to either is removed at once.
//
// What this chain cannot do is take the stake itself. The balance lives in the
// asset-layer contract and only that contract can move it; a holder can wait
// out the lock, withdraw, and stake again from a fresh address. Burning or
// confiscating it needs a slash entry point in StakeVault, which is a contract
// upgrade and therefore a governance action.
//
// Both penalties are permanent. An honest node never signs twice — its engine
// refuses to — so a double signature means a key was run twice or was taken,
// and in either case the key and the stake behind it are not to be trusted
// with a vote again.

// KindReportEquivocation carries proof that a seat signed two conflicting votes.
const KindReportEquivocation TxKind = "REPORT_EQUIVOCATION"

// MaxEvidenceAge bounds how far back evidence may reach, in heights.
//
// Evidence is judged against the voting set of the height the votes were cast
// at, which is read from that height's committed state. Every node replays
// from genesis and keeps every version today, but a node that ever joins from
// a snapshot will only hold recent ones; a bound is what keeps the judgment
// the same on every node however it joined.
const MaxEvidenceAge uint64 = 100_000

// State prefixes for the two penalties.
const (
	tombstonePrefix = "tombstones/"
	jailPrefix      = "jailed/"
)

// ReportEquivocation submits the two conflicting votes.
//
// It is permissionless. The proof is the votes themselves, signed by the key
// that is being accused, so the reporter vouches for nothing and needs no
// standing: anyone who holds the two messages can end the seat.
type ReportEquivocation struct {
	First Vote `json:"first"`
	Then  Vote `json:"then"`
}

func (ReportEquivocation) Kind() TxKind { return KindReportEquivocation }

// Validate checks everything about the evidence that does not need state: the
// two votes are by one seat, for the same step, for different blocks, and both
// signatures are that seat's.
func (r ReportEquivocation) Validate() error {
	first, then := r.First, r.Then
	if first.Seat != then.Seat {
		return fmt.Errorf("the votes are by different seats, %s and %s", first.Seat.Short(), then.Seat.Short())
	}
	if first.ChainID != then.ChainID {
		return fmt.Errorf("the votes are on different chains, %q and %q", first.ChainID, then.ChainID)
	}
	if first.Height != then.Height || first.Round != then.Round || first.Type != then.Type {
		return fmt.Errorf("the votes are for different steps: %d/%d/%s and %d/%d/%s",
			first.Height, first.Round, first.Type, then.Height, then.Round, then.Type)
	}
	if first.Type != Prevote && first.Type != Precommit {
		return fmt.Errorf("unknown vote type %q", first.Type)
	}
	if first.Height == 0 {
		return errors.New("evidence names height zero, at which nobody votes")
	}
	if first.Block == then.Block {
		// Two signatures over the same vote are a repeat, not a conflict.
		return errors.New("the votes agree, so they prove nothing")
	}
	key, err := (Seat{PubKey: string(first.Seat)}).VerifyKey()
	if err != nil {
		return fmt.Errorf("accused seat: %w", err)
	}
	for _, vote := range []Vote{first, then} {
		if err := verifyVoteBy(vote, key); err != nil {
			return err
		}
	}
	return nil
}

// verifyVoteBy checks a vote's signature against a key directly. Evidence has
// to be checkable without a voting set: the accused may have left it.
func verifyVoteBy(vote Vote, key ed25519.PublicKey) error {
	message, err := vote.SignBytes()
	if err != nil {
		return err
	}
	if !ed25519.Verify(key, message, vote.Signature) {
		return fmt.Errorf("the %s for %s at height %d round %d is not signed by seat %s",
			vote.Type, vote.Block.Short(), vote.Height, vote.Round, vote.Seat.Short())
	}
	return nil
}

// Evidence is the equivocation this report proves.
func (r ReportEquivocation) Evidence() Equivocation {
	return Equivocation{Seat: r.First.Seat, First: r.First, Then: r.Then}
}

// Report turns the engine's evidence into a report body.
func (e Equivocation) Report() *ReportEquivocation {
	return &ReportEquivocation{First: e.First, Then: e.Then}
}

// Slashing is the record a proven equivocation leaves, written under the
// accused key and again under the stake account it drew power from.
type Slashing struct {
	Seat SeatID `json:"seat"`
	// L2Address is the stake account that funded the seat when it signed.
	L2Address string `json:"l2_address"`
	// Power is what the seat could swing at the height it equivocated.
	Power  uint64   `json:"power"`
	Height uint64   `json:"height"`
	Round  uint32   `json:"round"`
	Type   VoteType `json:"type"`
	// Blocks are the two hashes the seat signed for, in the report's order.
	Blocks [2]Hash `json:"blocks"`
	// Evidence hashes the report, so the proof can be fetched and re-checked.
	Evidence Hash `json:"evidence"`
	// SlashedAt is the height whose block carried the report.
	SlashedAt uint64 `json:"slashed_at"`
	Reporter  Signer `json:"reporter"`
}

// Tombstone reads the slashing that retired a consensus key, if any.
func (s *State) Tombstone(id SeatID) (Slashing, bool, error) {
	return s.slashing(tombstonePrefix + string(id))
}

// Jail reads the slashing that jailed a stake account, if any.
func (s *State) Jail(address string) (Slashing, bool, error) {
	normalized, err := normalizeEVMAddress(address)
	if err != nil {
		return Slashing{}, false, err
	}
	return s.slashing(jailPrefix + normalized)
}

func (s *State) slashing(key string) (Slashing, bool, error) {
	raw, err := s.get(key)
	if err != nil {
		return Slashing{}, false, err
	}
	if len(raw) == 0 {
		return Slashing{}, false, nil
	}
	var record Slashing
	if err := json.Unmarshal(raw, &record); err != nil {
		return Slashing{}, false, fmt.Errorf("decoding %s: %w", key, err)
	}
	return record, true, nil
}

// barred reports whether a seat may not hold power: its key is tombstoned or
// its stake account is jailed.
func barred(lookup func(string) ([]byte, error), seat Seat) (bool, error) {
	for _, key := range []string{tombstonePrefix + string(seat.ID()), jailPrefix + seat.L2Address} {
		raw, err := lookup(key)
		if err != nil {
			return false, err
		}
		if len(raw) != 0 {
			return true, nil
		}
	}
	return false, nil
}

// SeatSetAt derives the voting set that governed a height: the set read from
// the state committed at the height before it, or genesis for height one. It
// is exactly the set the engine weighed that height's votes with.
func SeatSetAt(state *State, genesis Genesis, height uint64) (*SeatSet, error) {
	if height == 0 {
		return nil, errors.New("nobody votes at height zero")
	}
	if height == 1 {
		return genesis.SeatSet()
	}
	version := int64(height - 1)
	if latest := state.store.LatestVersion(); version > latest {
		return nil, fmt.Errorf("height %d has not been reached: state is committed to %d", height, latest)
	}
	view, err := state.store.ViewAt(version)
	if err != nil {
		if errors.Is(err, l1store.ErrVersionUnavailable) {
			// The state version is pruned; the header that height was decided
			// under still pins the same set, and the block store keeps it for
			// as long as evidence can reach back.
			if state.history != nil {
				return state.history(height)
			}
			return nil, fmt.Errorf("this node no longer holds the state of height %d", height-1)
		}
		return nil, err
	}
	params, err := state.Params()
	if err != nil {
		return nil, err
	}
	entries, err := state.store.Entries([]byte(seatPrefix), version)
	if err != nil {
		return nil, err
	}
	records := make([]Seat, 0, len(entries))
	for _, entry := range entries {
		var seat Seat
		if err := json.Unmarshal(entry.Value, &seat); err != nil {
			return nil, fmt.Errorf("decoding seat at %s: %w", string(entry.Key), err)
		}
		records = append(records, seat)
	}
	return deriveSeatSet(params, records, func(key string) ([]byte, error) { return view.Get([]byte(key)) })
}

// applyReportEquivocation slashes the accused seat.
//
// It fails, leaving only the spent nonce, when the evidence is too old, names
// a height not yet reached, names a seat that held no power then, or names a
// key already tombstoned. None of those make the report inadmissible: the
// votes were already checked, and refusing the block over a duplicate report
// would let one late reporter stall the chain.
func applyReportEquivocation(state *State, params Params, env txEnv, tx Tx, body ReportEquivocation) error {
	evidence := body.Evidence()
	vote := body.First
	if vote.ChainID != params.ChainID {
		return fmt.Errorf("the votes are for chain %q, not %q", vote.ChainID, params.ChainID)
	}
	if vote.Height > env.height {
		return fmt.Errorf("evidence names height %d, beyond this block at %d", vote.Height, env.height)
	}
	if env.height-vote.Height > MaxEvidenceAge {
		return fmt.Errorf("evidence from height %d is more than %d heights old", vote.Height, MaxEvidenceAge)
	}
	if _, done, err := state.Tombstone(evidence.Seat); err != nil {
		return err
	} else if done {
		return fmt.Errorf("seat %s is already tombstoned", evidence.Seat.Short())
	}
	if env.history == nil {
		return errors.New("no voting history is available to judge evidence against")
	}
	set, err := env.history(vote.Height)
	if err != nil {
		return fmt.Errorf("voting set at height %d: %w", vote.Height, err)
	}
	accused, held := set.Seat(evidence.Seat)
	if !held {
		// A key outside the set can sign whatever it likes; nobody counted it.
		return fmt.Errorf("seat %s held no voting power at height %d", evidence.Seat.Short(), vote.Height)
	}
	// A chain whose whole set is slashed has nobody left to sign the next
	// block, and never would again. Refuse that one case: the evidence stays
	// valid and can be replayed once honest power has joined.
	current, err := state.SeatSet()
	if err != nil {
		return err
	}
	var remaining uint64
	for _, seat := range current.Seats() {
		if seat.ID() != evidence.Seat && seat.L2Address != accused.L2Address {
			remaining += seat.Power
		}
	}
	if remaining == 0 {
		return fmt.Errorf("slashing seat %s would leave no seat with voting power", evidence.Seat.Short())
	}
	digest, err := HashOf(body)
	if err != nil {
		return err
	}
	record := Slashing{
		Seat: evidence.Seat, L2Address: accused.L2Address, Power: accused.Power,
		Height: vote.Height, Round: vote.Round, Type: vote.Type,
		Blocks:   [2]Hash{body.First.Block, body.Then.Block},
		Evidence: digest, SlashedAt: env.height, Reporter: tx.From,
	}
	if err := state.put(tombstonePrefix+string(evidence.Seat), record); err != nil {
		return err
	}
	// The first jailing of an account stands; a later key that drew on the
	// same account before it was jailed is tombstoned without rewriting it.
	if _, jailed, err := state.Jail(accused.L2Address); err != nil {
		return err
	} else if !jailed {
		if err := state.put(jailPrefix+accused.L2Address, record); err != nil {
			return err
		}
	}
	// Drop every seat record the penalty reaches, so the registry says what
	// the voting set does: the accused key wherever it now points, and any
	// key that has since been bound to the jailed account.
	records, err := state.SeatRecords()
	if err != nil {
		return err
	}
	for _, seat := range records {
		if seat.ID() == evidence.Seat || seat.L2Address == accused.L2Address {
			if _, err := state.RemoveSeat(seat.ID()); err != nil {
				return err
			}
		}
	}
	return nil
}
