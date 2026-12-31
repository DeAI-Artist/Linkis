package chain

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/P-HOW/linkis/internal/attestation"
	"github.com/P-HOW/linkis/internal/l1store"
)

// Publishing the seat set to the asset layer.
//
// AttestationVerifier decides whether a digest carries two thirds of the
// stake behind this chain. It used to divide by everything in the vault, and
// the vault also holds stake that buys bandwidth for accounts with no seat:
// once that passed about half of the seats' own stake, nothing the seats
// signed could clear the bar, and every cashout, freeze and reward root
// stopped. The seats were never short of consent; the contract was counting
// stake that had never been asked.
//
// So the seats tell the verifier who they are. When the set of stake
// accounts holding a seat here differs from the last one published, a seat
// asks for the new set to be signed, every seat signs it with its stake key,
// and anyone carries it across -- the seats themselves do, see carrier.go.
// The verifier checks it against the set it already holds (or, the first
// time, against the whole vault, which is how it is seeded without anyone
// holding an administrator key) and from then on weighs only those accounts.
//
// A set is numbered by the time of the block that fixed it, in milliseconds.
// The verifier refuses an epoch no newer than the one it holds, so a set
// carried late cannot undo a newer one, and two chains reading the same vault
// -- the testnet has two -- cannot wedge each other with private counters.

const (
	// KindRequestSeats asks for the current seat set to be signed for the
	// asset layer.
	KindRequestSeats TxKind = "REQUEST_SEATS"
	// KindSignSeats adds one seat's signature to a seat-set publication.
	KindSignSeats TxKind = "SIGN_SEATS"

	seatsPrefix = "seatsets/"

	// seatsRequestAgainAfter is how many duty slots (see dutySlotMillis) a
	// request may take to land before the node sends it again.
	seatsRequestAgainAfter = 5
)

// SeatsKey is where one publication of the seat set to one verifier lives.
func SeatsKey(chainID uint64, verifier string, epoch uint64) string {
	return seatsContractPrefix(chainID, verifier) + fmt.Sprintf("%020d", epoch)
}

func seatsContractPrefix(chainID uint64, verifier string) string {
	return fmt.Sprintf("%s%020d/%s/", seatsPrefix, chainID, strings.ToLower(verifier))
}

// RequestSeats asks for the current seat set to be published to a verifier.
type RequestSeats struct {
	DestinationChainID  uint64   `json:"destination_chain_id"`
	DestinationContract string   `json:"destination_contract"`
	Accounts            []string `json:"accounts"`
	// Renew publishes a set again although it has not changed, if the last
	// publication is from before this time in Unix milliseconds. The seats of a
	// chain that was brought back from a copy vote for it once; see revival.go.
	Renew uint64 `json:"renew,omitempty"`
}

// renewalVotes is where the votes for one renewal are.
func renewalVotes(r RequestSeats) string {
	return fmt.Sprintf("votes/renew/%020d/%s/%020d/", r.DestinationChainID, strings.ToLower(r.DestinationContract), r.Renew)
}

func (RequestSeats) Kind() TxKind  { return KindRequestSeats }
func (RequestSeats) Roles() []Role { return []Role{RoleCoordinator} }

func (r RequestSeats) Validate() error {
	if r.DestinationChainID == 0 {
		return errors.New("a seat set needs the asset layer's chain id")
	}
	if contract, err := normalizeEVMAddress(r.DestinationContract); err != nil || contract == zeroEVMAddress {
		return errors.New("a seat set needs the verifier's address")
	}
	if len(r.Accounts) == 0 || len(r.Accounts) > attestation.MaxSeats {
		return fmt.Errorf("a seat set holds between one and %d accounts", attestation.MaxSeats)
	}
	previous := ""
	for _, account := range r.Accounts {
		normalized, err := normalizeEVMAddress(account)
		if err != nil || normalized != account {
			return fmt.Errorf("seat account %q must be a lowercase address", account)
		}
		if normalized <= previous {
			return errors.New("seat accounts must be strictly increasing")
		}
		previous = normalized
	}
	return nil
}

// SignSeats is one seat's signature over a seat-set publication.
type SignSeats struct {
	DestinationChainID  uint64 `json:"destination_chain_id"`
	DestinationContract string `json:"destination_contract"`
	Epoch               uint64 `json:"epoch"`
	Seat                SeatID `json:"seat"`
	Signature           Sig    `json:"signature"`
}

func (SignSeats) Kind() TxKind  { return KindSignSeats }
func (SignSeats) Roles() []Role { return []Role{RoleCoordinator} }

func (s SignSeats) Validate() error {
	if s.DestinationChainID == 0 || s.Epoch == 0 {
		return errors.New("a seat-set signature names a chain and an epoch")
	}
	if _, err := normalizeEVMAddress(s.DestinationContract); err != nil {
		return fmt.Errorf("verifier: %w", err)
	}
	if _, err := (Seat{PubKey: string(s.Seat)}).VerifyKey(); err != nil {
		return fmt.Errorf("seat-set signer seat: %w", err)
	}
	if len(s.Signature) != EVMSignatureSize {
		return fmt.Errorf("seat-set signature must be %d bytes, got %d", EVMSignatureSize, len(s.Signature))
	}
	return nil
}

// SeatPublication is a seat set on its way to the asset layer.
type SeatPublication struct {
	Epoch               uint64   `json:"epoch"`
	Accounts            []string `json:"accounts"`
	DestinationChainID  uint64   `json:"destination_chain_id"`
	DestinationContract string   `json:"destination_contract"`
	SourceL1Height      uint64   `json:"source_l1_height"`
	// MessageHash is the EIP-712 digest AttestationVerifier.seatsDigest
	// computes.
	MessageHash Hash               `json:"message_hash"`
	Signatures  []CashoutSignature `json:"signatures"`
	StakeTotal  uint64             `json:"stake_total"`
	Claimable   bool               `json:"claimable"`
}

const zeroEVMAddress = "0x0000000000000000000000000000000000000000"

// seatAccounts is the set to publish: the stake account of every seat that
// holds power, once each, in increasing order.
func seatAccounts(set *SeatSet) []string {
	if set == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var accounts []string
	for _, seat := range set.Seats() {
		if seat.Power == 0 {
			continue
		}
		account := strings.ToLower(seat.L2Address)
		if _, already := seen[account]; already {
			continue
		}
		seen[account] = struct{}{}
		accounts = append(accounts, account)
	}
	slices.Sort(accounts)
	return accounts
}

// latestSeats returns the newest publication to one verifier.
func latestSeats(entries []l1store.Entry) (SeatPublication, bool, error) {
	if len(entries) == 0 {
		return SeatPublication{}, false, nil
	}
	// Keys end in a zero-padded epoch, so the last entry is the newest.
	var record SeatPublication
	last := entries[len(entries)-1]
	if err := json.Unmarshal(last.Value, &record); err != nil {
		return SeatPublication{}, false, fmt.Errorf("decoding seat set at %s: %w", string(last.Key), err)
	}
	return record, true, nil
}

func applyRequestSeats(state *State, env txEnv, from Signer, body RequestSeats) error {
	current := seatAccounts(env.seats)
	if !slices.Equal(current, body.Accounts) {
		return fmt.Errorf("the request names %d accounts that are not the current seat set of %d", len(body.Accounts), len(current))
	}
	contract, err := normalizeEVMAddress(body.DestinationContract)
	if err != nil {
		return err
	}
	if env.time <= 0 {
		return errors.New("a seat set is numbered by its block's time, and this block has none")
	}
	epoch := uint64(env.time)
	previous, found, err := latestSeats(state.store.WorkingEntries([]byte(seatsContractPrefix(body.DestinationChainID, contract))))
	if err != nil {
		return err
	}
	if found {
		if slices.Equal(previous.Accounts, current) {
			if body.Renew <= previous.Epoch {
				return fmt.Errorf("this seat set was already requested as epoch %d", previous.Epoch)
			}
			if body.Renew > epoch {
				return fmt.Errorf("a seat set cannot be renewed as of %d, which is still to come", body.Renew)
			}
			if agreed, err := seatVote(state, env.seats, from, renewalVotes(body), body); err != nil || !agreed {
				return err
			}
		}
		if epoch <= previous.Epoch {
			return fmt.Errorf("epoch %d is not after the last one, %d", epoch, previous.Epoch)
		}
	}
	digest, err := attestation.SeatsDigest(body.DestinationChainID, contract, epoch, current)
	if err != nil {
		return fmt.Errorf("seat-set digest: %w", err)
	}
	record := SeatPublication{
		Epoch: epoch, Accounts: current, DestinationChainID: body.DestinationChainID,
		DestinationContract: contract, SourceL1Height: env.height,
	}
	copy(record.MessageHash[:], digest)
	return putRecord(state, SeatsKey(body.DestinationChainID, contract, epoch), record)
}

func applySignSeats(state *State, env txEnv, body SignSeats) error {
	contract, err := normalizeEVMAddress(body.DestinationContract)
	if err != nil {
		return err
	}
	key := SeatsKey(body.DestinationChainID, contract, body.Epoch)
	record, found, err := getRecord[SeatPublication](state, key)
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("no seat set of epoch %d has been requested for %s", body.Epoch, contract)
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

// LatestSeats reads the newest publication to one verifier from committed
// state.
func LatestSeats(store *l1store.Store, chainID uint64, verifier string) (SeatPublication, bool, error) {
	entries, err := store.Entries([]byte(seatsContractPrefix(chainID, strings.ToLower(verifier))), 0)
	if err != nil {
		return SeatPublication{}, false, err
	}
	return latestSeats(entries)
}

// requestSeats asks for the seat set to be published when it differs from
// the last one requested. Seats take turns, as they do for freezes.
func (n *Node) requestSeats(slot uint64, set *SeatSet) {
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
	// Offset by one from the freeze turn, so one seat is not asked to do both.
	if turn < 0 || int((slot+1)%uint64(len(ids))) != turn {
		return
	}
	if !n.publishing.CompareAndSwap(false, true) {
		return
	}
	accounts := seatAccounts(set)
	go func() {
		defer n.publishing.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		chainID, err := n.anchors.ChainID(ctx)
		if err != nil {
			n.log.Warn("reading the asset layer's chain id to publish the seat set", "error", err.Error())
			return
		}
		verifier, err := n.anchors.reader.Verifier(ctx, 0)
		if err != nil {
			n.log.Warn("reading which verifier the vault uses", "error", err.Error())
			return
		}
		if verifier == "" {
			return
		}
		latest, found, err := LatestSeats(n.store, chainID, verifier)
		if err != nil {
			n.log.Warn("reading the last published seat set", "error", err.Error())
			return
		}
		body := n.renewal(latest, found, accounts)
		if body == nil {
			if found && slices.Equal(latest.Accounts, accounts) {
				return
			}
			body = &RequestSeats{DestinationChainID: chainID, DestinationContract: verifier, Accounts: accounts}
		}
		n.mu.Lock()
		if n.seatsAskedAt != 0 && slot-n.seatsAskedAt < seatsRequestAgainAfter {
			n.mu.Unlock()
			return
		}
		n.seatsAskedAt = slot
		n.mu.Unlock()
		digest, err := n.sendOwn(body)
		if err != nil {
			n.log.Warn("asking for the seat set to be published", "error", err.Error())
			return
		}
		n.log.Info("asked for the seat set to be published to the asset layer",
			"accounts", len(accounts), "verifier", verifier, "tx", digest.Short())
	}()
}
