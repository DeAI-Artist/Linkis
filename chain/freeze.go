package chain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/P-HOW/linkis/internal/attestation"
	"github.com/P-HOW/linkis/internal/l1store"
)

// Carrying a jail to the asset layer.
//
// A proven equivocation jails the stake account behind the seat, and on this
// chain that is final: the account can never weigh in a vote again. On the
// asset layer it changed nothing. The balance kept its signing weight in the
// verifier, stayed in the denominator every attestation is weighed against --
// so each slashing raised the bar the remaining honest seats had to clear --
// and could be withdrawn as soon as its lock ran out.
//
// StakeVault.freeze closes that gap. It moves a jailed account's whole balance
// out of its stake for good, and it is authorised exactly as a cashout is: by
// signatures from stake holding two thirds of what the vault holds, over a
// digest that names the account and this chain's hash of the evidence. The
// path here follows the cashout's step for step: a seat asks for the freeze,
// the chain fixes the digest from the jail it recorded, every seat signs it
// with its stake key, and anyone may carry the result across. Until the
// account is seen frozen, every anchor reads it directly (see
// RequiredPositions), and the reading that finds it frozen writes it here as
// empty and frozen.
//
// The request names the asset layer's chain id, because the digest is bound
// to it and this chain's parameters do not record it. A record is kept per
// chain id, so a request naming the wrong chain cannot stand in the way of
// one naming the right one.

const (
	// KindRequestFreeze asks for a jailed account's freeze to be signed.
	KindRequestFreeze TxKind = "REQUEST_FREEZE"
	// KindSignFreeze adds one seat's signature to a freeze.
	KindSignFreeze TxKind = "SIGN_FREEZE"

	freezePrefix = "freezes/"

	// freezeRequestAgainAfter is how many duty slots (see dutySlotMillis) a
	// request may take to land before the node sends it again.
	freezeRequestAgainAfter = 5
)

// FreezeKey is where the freeze of an account for one asset-layer chain lives.
func FreezeKey(chainID uint64, account string) string {
	return fmt.Sprintf("%s%020d/%s", freezePrefix, chainID, strings.ToLower(account))
}

// RequestFreeze asks for a jailed account to be frozen on the asset layer.
type RequestFreeze struct {
	Account            string `json:"account"`
	DestinationChainID uint64 `json:"destination_chain_id"`
}

func (RequestFreeze) Kind() TxKind  { return KindRequestFreeze }
func (RequestFreeze) Roles() []Role { return []Role{RoleCoordinator} }

func (r RequestFreeze) Validate() error {
	if _, err := normalizeEVMAddress(r.Account); err != nil {
		return fmt.Errorf("account to freeze: %w", err)
	}
	if r.DestinationChainID == 0 {
		return errors.New("a freeze needs the asset layer's chain id")
	}
	return nil
}

// SignFreeze is one seat's signature over a freeze's digest, by the stake
// account the seat draws its power from.
type SignFreeze struct {
	Account            string `json:"account"`
	DestinationChainID uint64 `json:"destination_chain_id"`
	Seat               SeatID `json:"seat"`
	Signature          Sig    `json:"signature"`
}

func (SignFreeze) Kind() TxKind  { return KindSignFreeze }
func (SignFreeze) Roles() []Role { return []Role{RoleCoordinator} }

func (s SignFreeze) Validate() error {
	if err := (RequestFreeze{Account: s.Account, DestinationChainID: s.DestinationChainID}).Validate(); err != nil {
		return err
	}
	if _, err := (Seat{PubKey: string(s.Seat)}).VerifyKey(); err != nil {
		return fmt.Errorf("freeze signer seat: %w", err)
	}
	if len(s.Signature) != EVMSignatureSize {
		return fmt.Errorf("freeze signature must be %d bytes, got %d", EVMSignatureSize, len(s.Signature))
	}
	return nil
}

// Freeze is a jail on its way to the asset layer.
type Freeze struct {
	Account string `json:"account"`
	// Evidence is the jail's hash of the equivocation report; the vault's
	// digest names it, so the freeze cites the proof it rests on.
	Evidence Hash   `json:"evidence"`
	Seat     SeatID `json:"seat"`
	// SlashedAt is the height whose block carried the report.
	SlashedAt           uint64 `json:"slashed_at"`
	DestinationChainID  uint64 `json:"destination_chain_id"`
	DestinationContract string `json:"destination_contract"`
	// SourceL1Height is the block that admitted the request.
	SourceL1Height uint64 `json:"source_l1_height"`
	// MessageHash is the EIP-712 digest StakeVault.freezeDigest computes.
	MessageHash Hash `json:"message_hash"`
	// Signatures are kept in signing-address order, which the verifier needs.
	Signatures []CashoutSignature `json:"signatures"`
	StakeTotal uint64             `json:"stake_total"`
	Claimable  bool               `json:"claimable"`
}

func applyRequestFreeze(state *State, params Params, env txEnv, body RequestFreeze) error {
	account, err := normalizeEVMAddress(body.Account)
	if err != nil {
		return err
	}
	jail, jailed, err := state.Jail(account)
	if err != nil {
		return err
	}
	if !jailed {
		return fmt.Errorf("%s is not jailed, so there is nothing to freeze", account)
	}
	key := FreezeKey(body.DestinationChainID, account)
	if _, found, err := getRecord[Freeze](state, key); err != nil {
		return err
	} else if found {
		return fmt.Errorf("the freeze of %s on chain %d has already been requested", account, body.DestinationChainID)
	}
	if stake, found, err := state.Stake(account); err != nil {
		return err
	} else if found && stake.Frozen {
		return fmt.Errorf("%s is already frozen on the asset layer", account)
	}
	vault, err := normalizeEVMAddress(params.StakeContract)
	if err != nil {
		return err
	}
	digest, err := attestation.FreezeDigest(body.DestinationChainID, vault, account, [32]byte(jail.Evidence))
	if err != nil {
		return fmt.Errorf("freeze digest: %w", err)
	}
	record := Freeze{
		Account: account, Evidence: jail.Evidence, Seat: jail.Seat, SlashedAt: jail.SlashedAt,
		DestinationChainID: body.DestinationChainID, DestinationContract: vault,
		SourceL1Height: env.height,
	}
	copy(record.MessageHash[:], digest)
	return putRecord(state, key, record)
}

func applySignFreeze(state *State, env txEnv, body SignFreeze) error {
	account, err := normalizeEVMAddress(body.Account)
	if err != nil {
		return err
	}
	key := FreezeKey(body.DestinationChainID, account)
	record, found, err := getRecord[Freeze](state, key)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("no freeze of %s on chain %d has been requested", account, body.DestinationChainID)
	}
	signatures, gathered, err := addStakeSignature(env, record.MessageHash, record.Signatures, body.Seat, body.Signature)
	if err != nil {
		return err
	}
	record.Signatures = signatures
	record.StakeTotal = env.stakeTotal
	record.Claimable = claimable(env, gathered)
	return putRecord(state, key, record)
}

// freezesAwaited lists the jailed accounts whose freeze this chain has
// attested and has not yet seen carried out, in address order.
func (s *State) freezesAwaited() ([]string, error) {
	entries := s.store.WorkingEntries([]byte(freezePrefix))
	seen := make(map[string]struct{}, len(entries))
	var out []string
	for _, entry := range entries {
		var record Freeze
		if err := json.Unmarshal(entry.Value, &record); err != nil {
			return nil, fmt.Errorf("decoding freeze at %s: %w", string(entry.Key), err)
		}
		if !record.Claimable {
			continue
		}
		if _, already := seen[record.Account]; already {
			continue
		}
		stake, found, err := s.Stake(record.Account)
		if err != nil {
			return nil, err
		}
		if found && stake.Frozen {
			continue
		}
		seen[record.Account] = struct{}{}
		out = append(out, record.Account)
	}
	sort.Strings(out)
	return out, nil
}

// FreezesOwed lists the jailed accounts that have neither been frozen nor had
// a freeze requested for one asset-layer chain, as of committed state.
func FreezesOwed(store *l1store.Store, chainID uint64) ([]string, error) {
	entries, err := store.Entries([]byte(jailPrefix), 0)
	if err != nil {
		return nil, err
	}
	view, err := store.ViewAt(0)
	if err != nil {
		return nil, err
	}
	var owed []string
	for _, entry := range entries {
		account := strings.TrimPrefix(string(entry.Key), jailPrefix)
		raw, err := view.Get([]byte(FreezeKey(chainID, account)))
		if err != nil {
			return nil, err
		}
		if len(raw) != 0 {
			continue
		}
		raw, err = view.Get([]byte(stakePrefix + account))
		if err != nil {
			return nil, err
		}
		if len(raw) != 0 {
			var stake StakeAccount
			if err := json.Unmarshal(raw, &stake); err != nil {
				return nil, fmt.Errorf("decoding the stake of %s: %w", account, err)
			}
			if stake.Frozen {
				continue
			}
		}
		owed = append(owed, account)
	}
	return owed, nil
}

// ChainID reads the asset layer's chain id once and keeps it.
func (s *AnchorSource) ChainID(ctx context.Context) (uint64, error) {
	s.mu.Lock()
	known := s.chainID
	s.mu.Unlock()
	if known != 0 {
		return known, nil
	}
	var encoded string
	if err := s.reader.Call(ctx, "eth_chainId", []any{}, &encoded); err != nil {
		return 0, err
	}
	trimmed := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(encoded), "0x"), "0X")
	id, err := strconv.ParseUint(trimmed, 16, 64)
	if err != nil || id == 0 {
		return 0, fmt.Errorf("the asset layer reported chain id %q", encoded)
	}
	s.mu.Lock()
	s.chainID = id
	s.mu.Unlock()
	return id, nil
}

// requestFreezes asks for every jailed account still owed a freeze.
//
// It runs once per duty slot, on one seat at a time in turn, so the seats do
// not all send the same request and watch every copy but one fail. A seat
// whose request is lost is followed by the next in turn, and repeats its own
// after freezeRequestAgainAfter slots.
func (n *Node) requestFreezes(slot uint64, set *SeatSet) {
	if n.config.Key == nil || set == nil {
		return
	}
	ids := set.IDs()
	turn := -1
	for index, id := range ids {
		if id == n.config.Seat {
			turn = index
		}
	}
	if turn < 0 || int(slot%uint64(len(ids))) != turn {
		return
	}
	if !n.freezing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer n.freezing.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		chainID, err := n.anchors.ChainID(ctx)
		if err != nil {
			n.log.Warn("reading the asset layer's chain id to request freezes", "error", err.Error())
			return
		}
		owed, err := FreezesOwed(n.store, chainID)
		if err != nil {
			n.log.Warn("listing jailed accounts owed a freeze", "error", err.Error())
			return
		}
		for _, account := range owed {
			n.mu.Lock()
			last := n.freezeAsked[account]
			if last != 0 && slot-last < freezeRequestAgainAfter {
				n.mu.Unlock()
				continue
			}
			n.freezeAsked[account] = slot
			n.mu.Unlock()
			digest, err := n.sendOwn(&RequestFreeze{Account: account, DestinationChainID: chainID})
			if err != nil {
				n.log.Warn("asking for a freeze", "account", account, "error", err.Error())
				continue
			}
			n.log.Warn("asked for a jailed account to be frozen on the asset layer",
				"account", account, "chain", chainID, "tx", digest.Short())
		}
	}()
}
