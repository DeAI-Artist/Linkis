package chain

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/P-HOW/linkis/internal/evmtx"
)

// Carrying attested work to the asset layer.
//
// A cashout is carried by whoever wants to be paid. A freeze and a seat-set
// publication have no such party: they are the chain's own business, and
// until this existed one only reached the asset layer when an operator
// remembered to run linkis-submit. A seat that holds its stake key also holds
// gas, so it carries them itself. Seats take turns, as they do for freezes;
// what one seat misses the next carries one duty slot later, and a carrier
// first asks the contract (eth_call) whether the call would succeed, so work
// that is already done, or not yet ready, costs nothing.

const (
	// carryAgainAfter is how many duty slots (see dutySlotMillis) a carried
	// transaction is given to land before the seat signs its nonce again
	// (see carrierAccount), and how long the same item waits to be resent.
	carryAgainAfter = 7
	// carryGasCeiling bounds what one carried call may burn. An epoch is
	// settled in one call. On Sepolia (2026-12-27), where a new storage slot
	// costs some 100,000 gas, that is about 50,000 for each provider that has
	// a reward account and 500,000 for each that gets its first. What storage
	// costs does not count towards the 16,777,216 a transaction may use
	// (EIP-7825, EIP-8037), so a call may be larger than that.
	carryGasCeiling = 60_000_000
	// carryPriceHeadroom multiplies the quoted gas price. A legacy transaction
	// priced at exactly eth_gasPrice falls under the base fee as soon as the
	// base fee rises, and then holds back every later nonce of this seat until
	// it falls again; Sepolia's base fee moved 240-fold within one day
	// (2026-12-10). Twice the quote rides out six consecutive full blocks of
	// EIP-1559 increase; a steeper rise (6.9-fold within 30 blocks on
	// 2026-12-11) is met by replacing the transaction, see carrierAccount.
	carryPriceHeadroom = 2
)

// CarryPrice is the gas price a call carried to the asset layer is signed at,
// by a seat or by linkis-submit.
func CarryPrice(quoted uint64) uint64 {
	if quoted > math.MaxUint64/carryPriceHeadroom {
		return math.MaxUint64
	}
	return quoted * carryPriceHeadroom
}

func (n *Node) carry(slot uint64, set *SeatSet) {
	if n.cashouts == nil || n.config.Key == nil || set == nil || n.superseded.Load() {
		return
	}
	ids := set.IDs()
	turn := -1
	for index, id := range ids {
		if id == n.config.Seat {
			turn = index
		}
	}
	if turn < 0 || int((slot+2)%uint64(len(ids))) != turn {
		return
	}
	if !n.carrying.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer n.carrying.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		if err := n.carryOnce(ctx, slot); err != nil {
			n.log.Warn("carrying attested work to the asset layer", "error", err.Error())
		}
	}()
}

func (n *Node) carryOnce(ctx context.Context, slot uint64) error {
	reader := n.anchors.reader
	chainID, err := n.anchors.ChainID(ctx)
	if err != nil {
		return err
	}
	account := n.carrierAccount(reader)
	nonce, free := account.ready(ctx, slot, chainID)
	if !free {
		return nil
	}
	verifier, err := reader.Verifier(ctx, 0)
	if err != nil {
		return err
	}
	if verifier != "" {
		latest, found, err := LatestSeats(n.store, chainID, verifier)
		if err != nil {
			return err
		}
		if found && latest.Claimable {
			held, err := reader.SeatEpoch(ctx, verifier)
			if err != nil {
				return err
			}
			if held < latest.Epoch {
				data, err := evmtx.PublishSeats(latest.Epoch, latest.Accounts, signatureBytes(latest.Signatures))
				if err != nil {
					return err
				}
				if account.send(ctx, slot, chainID, nonce, fmt.Sprintf("seat set of epoch %d", latest.Epoch), verifier, data) {
					return nil
				}
			}
		}
	}
	if sent, err := n.carryEpoch(ctx, account, slot, chainID, nonce); err != nil || sent {
		return err
	}
	entries, err := n.store.Entries([]byte(freezePrefix), 0)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		var record Freeze
		if err := json.Unmarshal(entry.Value, &record); err != nil {
			return fmt.Errorf("decoding freeze at %s: %w", string(entry.Key), err)
		}
		if !record.Claimable || record.DestinationChainID != chainID {
			continue
		}
		frozen, err := reader.FrozenNow(ctx, record.Account)
		if err != nil {
			return err
		}
		if frozen {
			continue
		}
		data, err := evmtx.FreezeStake(record.Account, [32]byte(record.Evidence), signatureBytes(record.Signatures))
		if err != nil {
			return err
		}
		if account.send(ctx, slot, chainID, nonce, "freeze of "+record.Account, record.DestinationContract, data) {
			return nil
		}
	}
	_, err = n.carryPenalty(ctx, account, slot, chainID, nonce)
	return err
}

// carryPenalty has the asset layer take what a challenge cost its loser.
func (n *Node) carryPenalty(ctx context.Context, account *carrierAccount, slot, chainID, nonce uint64) (bool, error) {
	entries, err := n.store.Entries([]byte(penaltyPrefix), 0)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		var record Penalty
		if err := json.Unmarshal(entry.Value, &record); err != nil {
			return false, fmt.Errorf("decoding penalty at %s: %w", string(entry.Key), err)
		}
		if !record.Claimable || record.DestinationChainID != chainID || record.Expiry <= time.Now().UnixMilli() || n.penalized[record.Request] {
			continue
		}
		message, err := record.Message()
		if err != nil {
			return false, err
		}
		getter, encode := "penalized(bytes32)", func(signatures [][]byte) ([]byte, error) { return evmtx.Penalize(message, signatures) }
		if record.Kind == PenaltyDeposit {
			getter, encode = "forfeited(bytes32)", func(signatures [][]byte) ([]byte, error) {
				return evmtx.ForfeitDeposit(record.Account, message.Amount, message.Evidence, signatures)
			}
		}
		done, err := n.anchors.reader.CarriedOut(ctx, record.DestinationContract, getter, message.Evidence)
		if err != nil {
			return false, err
		}
		if done {
			// Neither is ever undone, so it need not be asked about again.
			if n.penalized == nil {
				n.penalized = map[Hash]bool{}
			}
			n.penalized[record.Request] = true
			continue
		}
		data, err := encode(signatureBytes(record.Signatures))
		if err != nil {
			return false, err
		}
		if account.send(ctx, slot, chainID, nonce, fmt.Sprintf("%s penalty for request %s", record.Kind, record.Request.Short()), record.DestinationContract, data) {
			return true, nil
		}
	}
	return false, nil
}

// carryEpoch settles the oldest reward epoch the asset layer does not have:
// it publishes the root and pays everybody under it.
func (n *Node) carryEpoch(ctx context.Context, account *carrierAccount, slot, chainID, nonce uint64) (bool, error) {
	entries, err := n.store.Entries([]byte(publicationPrefix), 0)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		var record RootPublication
		if err := json.Unmarshal(entry.Value, &record); err != nil {
			return false, fmt.Errorf("decoding publication at %s: %w", string(entry.Key), err)
		}
		if record.Totals == "" || !record.Claimable || record.DestinationChainID != chainID ||
			record.Expiry <= time.Now().UnixMilli() || n.carried[record.Epoch] {
			continue
		}
		published, err := n.anchors.reader.RootPublished(ctx, record.DestinationContract, [32]byte(record.Root))
		if err != nil {
			return false, err
		}
		if published {
			// A root is never taken back, so it need not be asked about again.
			if n.carried == nil {
				n.carried = map[uint64]bool{}
			}
			n.carried[record.Epoch] = true
			continue
		}
		claims, err := epochClaims(n.store, record.Epoch)
		if err != nil {
			return false, err
		}
		data, err := record.Call(claims)
		if err != nil {
			return false, err
		}
		if account.send(ctx, slot, chainID, nonce, fmt.Sprintf("reward epoch %d", record.Epoch), record.DestinationContract, data) {
			return true, nil
		}
	}
	return false, nil
}

func signatureBytes(signatures []CashoutSignature) [][]byte {
	out := make([][]byte, 0, len(signatures))
	for _, signature := range signatures {
		out = append(out, signature.Signature)
	}
	return out
}

func hexQuantity(encoded string) (uint64, error) {
	trimmed := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(encoded), "0x"), "0X")
	if trimmed == "" {
		return 0, fmt.Errorf("empty quantity")
	}
	return strconv.ParseUint(trimmed, 16, 64)
}
