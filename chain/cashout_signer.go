package chain

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/P-HOW/linkis/internal/l1store"
)

// Attestation for the asset layer.
//
// The asset layer acts on two things this chain decides: a cashout, which
// RewardVault pays, and a settled reward root, which RewardRootManager lets
// recipients claim against. Each is accepted there only with signatures from
// stake holding two thirds of what the contract holds, made by the stake
// accounts that give the seats their weight. Until now every one of those
// signatures had to be produced by hand, outside the node, so whatever the
// chain agreed on sat unpaid until an operator noticed it. A node given its
// seat's stake key now does it itself: everything committed for the asset
// layer is signed by every such seat, once, and the signature goes through
// consensus like any other transaction.
//
// Signing is a statement that the chain committed the request, which is all a
// seat attests to. Whether the payment or the root should exist at all was
// decided when the request was admitted, by the role that may make one, under
// the same quorum that commits every block.

// cashoutResubmitAfter is how many heights a submitted signature may take to
// land before the node sends it again. A transaction can be dropped by a full
// mempool or lost with a peer, and the only harm in a repeat is a failed
// duplicate.
const cashoutResubmitAfter = 10

// cashoutSigner tracks what this node still owes a signature, by state key.
type cashoutSigner struct {
	key     []byte
	address string

	mu sync.Mutex
	// owed maps a state key to the height a signature was last submitted at,
	// zero if it has not been.
	owed map[string]uint64
	// warned keeps a configuration error from being logged every block.
	warned bool
}

func newCashoutSigner(key []byte) (*cashoutSigner, error) {
	if len(key) == 0 {
		return nil, nil
	}
	address, err := EVMAddressOf(key)
	if err != nil {
		return nil, fmt.Errorf("stake key: %w", err)
	}
	return &cashoutSigner{key: append([]byte(nil), key...), address: address, owed: make(map[string]uint64)}, nil
}

// owe records state keys this node should consider signing.
func (c *cashoutSigner) owe(keys ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, key := range keys {
		if _, known := c.owed[key]; !known {
			c.owed[key] = 0
		}
	}
}

func (c *cashoutSigner) pending() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.owed))
	for key := range c.owed {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func (c *cashoutSigner) settle(key string) {
	c.mu.Lock()
	delete(c.owed, key)
	c.mu.Unlock()
}

func (c *cashoutSigner) submittedAt(key string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.owed[key]
}

func (c *cashoutSigner) markSubmitted(key string, height uint64) {
	c.mu.Lock()
	if _, ok := c.owed[key]; ok {
		c.owed[key] = height
	}
	c.mu.Unlock()
}

// requestedAttestations lists the state keys of what a block asks the seats
// to sign: cashouts and reward-root publications.
func requestedAttestations(block *Block) []string {
	if block == nil {
		return nil
	}
	var keys []string
	for _, tx := range block.Txs {
		switch tx.Kind {
		case KindRequestCashout, KindRequestRootPublication, KindRequestFreeze, KindRequestSeats, KindChallengeService, KindJudgeChallenge:
		default:
			continue
		}
		body, err := tx.Decode()
		if err != nil {
			continue
		}
		switch request := body.(type) {
		case *RequestCashout:
			keys = append(keys, CashoutKey(request.ID))
		case *RequestRootPublication:
			keys = append(keys, PublicationKey(request.Epoch))
		case *RequestFreeze:
			if account, err := normalizeEVMAddress(request.Account); err == nil {
				keys = append(keys, FreezeKey(request.DestinationChainID, account))
			}
		case *RequestSeats:
			// The epoch is the block's time; see applyRequestSeats.
			if contract, err := normalizeEVMAddress(request.DestinationContract); err == nil && block.Header.Time > 0 {
				keys = append(keys, SeatsKey(request.DestinationChainID, contract, uint64(block.Header.Time)))
			}
		case *ChallengeService:
			// Either may have decided a challenge; one that did not leaves
			// nothing under its key, and is dropped from the list.
			keys = append(keys, PenaltyKey(request.Request))
		case *JudgeChallenge:
			keys = append(keys, PenaltyKey(request.Request))
		}
	}
	return keys
}

// oweEpochs adds the reward epochs that have closed since this node last
// looked. No transaction asks for them: the chain closes an epoch itself.
func (n *Node) oweEpochs() {
	view, err := n.store.ViewAt(0)
	if err != nil {
		n.log.Warn("opening committed state to look for closed epochs", "error", err.Error())
		return
	}
	clock, open, err := committedRecord[marketClock](view, marketClockKey)
	if err != nil {
		n.log.Warn("reading the market's clock", "error", err.Error())
		return
	}
	if !open {
		return
	}
	// The first look finds nothing new: what was open when this node started
	// is on its list already; see openAttestations.
	if last := n.closedEpochs; last != 0 {
		for epoch := last; epoch < clock.Epoch; epoch++ {
			n.cashouts.owe(PublicationKey(epoch))
		}
	}
	n.closedEpochs = clock.Epoch
}

// attestable is what a seat needs to know about one thing it may sign.
type attestable struct {
	what       string
	expiry     int64
	digest     Hash
	signatures []CashoutSignature
	body       func(seat SeatID, signature Sig) TxBody
}

// decodeAttestable reads a cashout or a publication from its state record.
func decodeAttestable(key string, raw []byte) (attestable, error) {
	switch {
	case strings.HasPrefix(key, cashoutPrefix):
		var record Cashout
		if err := json.Unmarshal(raw, &record); err != nil {
			return attestable{}, err
		}
		return attestable{
			what:   "cashout " + record.ID + " of " + record.Amount + " to " + record.Recipient,
			expiry: record.Expiry, digest: record.MessageHash, signatures: record.Signatures,
			body: func(seat SeatID, signature Sig) TxBody {
				return &SignCashout{CashoutID: record.ID, Seat: seat, Signature: signature}
			},
		}, nil
	case strings.HasPrefix(key, publicationPrefix):
		var record RootPublication
		if err := json.Unmarshal(raw, &record); err != nil {
			return attestable{}, err
		}
		return attestable{
			what:   fmt.Sprintf("reward root of epoch %d (%s)", record.Epoch, record.Root.Short()),
			expiry: record.Expiry, digest: record.MessageHash, signatures: record.Signatures,
			body: func(seat SeatID, signature Sig) TxBody {
				return &SignRootPublication{Epoch: record.Epoch, Seat: seat, Signature: signature}
			},
		}, nil
	case strings.HasPrefix(key, freezePrefix):
		var record Freeze
		if err := json.Unmarshal(raw, &record); err != nil {
			return attestable{}, err
		}
		// A jail does not lapse, so neither does the request to carry it out.
		return attestable{
			what:   fmt.Sprintf("freeze of %s on chain %d", record.Account, record.DestinationChainID),
			expiry: math.MaxInt64, digest: record.MessageHash, signatures: record.Signatures,
			body: func(seat SeatID, signature Sig) TxBody {
				return &SignFreeze{Account: record.Account, DestinationChainID: record.DestinationChainID,
					Seat: seat, Signature: signature}
			},
		}, nil
	case strings.HasPrefix(key, seatsPrefix):
		var record SeatPublication
		if err := json.Unmarshal(raw, &record); err != nil {
			return attestable{}, err
		}
		return attestable{
			what: fmt.Sprintf("seat set of epoch %d (%d accounts) for %s on chain %d",
				record.Epoch, len(record.Accounts), record.DestinationContract, record.DestinationChainID),
			expiry: math.MaxInt64, digest: record.MessageHash, signatures: record.Signatures,
			body: func(seat SeatID, signature Sig) TxBody {
				return &SignSeats{DestinationChainID: record.DestinationChainID,
					DestinationContract: record.DestinationContract, Epoch: record.Epoch,
					Seat: seat, Signature: signature}
			},
		}, nil
	case strings.HasPrefix(key, penaltyPrefix):
		var record Penalty
		if err := json.Unmarshal(raw, &record); err != nil {
			return attestable{}, err
		}
		return attestable{
			what:   fmt.Sprintf("%s penalty of %s for request %s", record.Kind, record.Amount, record.Request.Short()),
			expiry: record.Expiry, digest: record.MessageHash, signatures: record.Signatures,
			body: func(seat SeatID, signature Sig) TxBody {
				return &SignPenalty{Request: record.Request, Seat: seat, Signature: signature}
			},
		}, nil
	default:
		return attestable{}, fmt.Errorf("%s is nothing a seat signs", key)
	}
}

// openAttestations lists every committed cashout and publication this seat
// has not signed and that has not expired, for a node that starts with some
// already waiting.
func openAttestations(store *l1store.Store, seat SeatID, now time.Time) ([]string, error) {
	var keys []string
	for _, prefix := range []string{cashoutPrefix, publicationPrefix, freezePrefix, seatsPrefix, penaltyPrefix} {
		entries, err := store.Entries([]byte(prefix), 0)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			item, err := decodeAttestable(string(entry.Key), entry.Value)
			if err != nil {
				return nil, fmt.Errorf("decoding %s: %w", string(entry.Key), err)
			}
			if item.expiry <= now.UnixMilli() || signedIn(item.signatures, seat) {
				continue
			}
			keys = append(keys, string(entry.Key))
		}
	}
	return keys, nil
}

func signedIn(signatures []CashoutSignature, seat SeatID) bool {
	for _, signature := range signatures {
		if signature.Seat == seat {
			return true
		}
	}
	return false
}

// ownTx builds a transaction signed by this node's consensus key, with the
// next nonce that key has free: committed state's, then past anything of its
// own still waiting in the mempool.
//
// Committed state, not the working tree: the engine may have a proposal
// staged, and a nonce read from a block that is then rolled back would leave
// the transaction waiting behind a gap for ever.
func ownTx(store *l1store.Store, mempool *Mempool, chainID string, key ed25519.PrivateKey, body TxBody) (Tx, error) {
	public, ok := key.Public().(ed25519.PublicKey)
	if !ok {
		return Tx{}, errors.New("node key is not an ed25519 key")
	}
	signer := Ed25519Signer(public)
	view, err := store.ViewAt(0)
	if err != nil {
		return Tx{}, err
	}
	committed := uint64(0)
	raw, err := view.Get([]byte(noncePrefix + string(signer)))
	if err != nil {
		return Tx{}, err
	}
	if len(raw) != 0 {
		if err := json.Unmarshal(raw, &committed); err != nil {
			return Tx{}, fmt.Errorf("decoding this node's nonce: %w", err)
		}
	}
	return NewTx(chainID, signer, mempool.NextNonce(signer, committed), body, SignWithEd25519(key))
}

// sendOwn signs a transaction with this node's consensus key, queues it and
// passes it on. Duties run on goroutines of their own; one at a time picks a
// nonce here, or two would pick the same one and the later be refused.
func (n *Node) sendOwn(body TxBody) (Hash, error) {
	n.sending.Lock()
	defer n.sending.Unlock()
	tx, err := ownTx(n.store, n.mempool, n.config.Genesis.Params.ChainID, n.config.Key, body)
	if err != nil {
		return ZeroHash, err
	}
	digest, err := n.mempool.Add(tx)
	if err != nil {
		return ZeroHash, err
	}
	go n.relayTx(tx)
	return digest, nil
}

// signAttestations signs whatever this seat still owes, as of a committed
// height.
func (n *Node) signAttestations(height uint64) {
	signer := n.cashouts
	if signer == nil || n.config.Key == nil {
		return
	}
	pending := signer.pending()
	if len(pending) == 0 {
		return
	}
	seat := n.config.Seat
	set, err := n.state.SeatSet()
	if err != nil {
		n.log.Warn("reading the voting set to sign for the asset layer", "error", err.Error())
		return
	}
	member, inSet := set.Seat(seat)
	if !inSet {
		// A seat with no power adds nothing; it keeps the list in case it is
		// voted back in before anything expires.
		return
	}
	if !strings.EqualFold(member.L2Address, signer.address) {
		signer.mu.Lock()
		warned := signer.warned
		signer.warned = true
		signer.mu.Unlock()
		if !warned {
			n.log.Error("the stake key does not belong to this seat's stake account; not signing",
				"stake_key_address", signer.address, "seat_stake_account", member.L2Address)
		}
		return
	}
	view, err := n.store.ViewAt(0)
	if err != nil {
		n.log.Warn("opening committed state to sign for the asset layer", "error", err.Error())
		return
	}
	now := time.Now().UnixMilli()
	for _, key := range pending {
		raw, err := view.Get([]byte(key))
		if err != nil {
			n.log.Warn("reading something to sign", "key", key, "error", err.Error())
			continue
		}
		if len(raw) == 0 {
			// Named by a committed block but not in committed state: its
			// request failed. Nothing to sign.
			signer.settle(key)
			continue
		}
		item, err := decodeAttestable(key, raw)
		if err != nil {
			n.log.Warn("decoding something to sign", "key", key, "error", err.Error())
			signer.settle(key)
			continue
		}
		if signedIn(item.signatures, seat) || item.expiry <= now {
			signer.settle(key)
			continue
		}
		if last := signer.submittedAt(key); last != 0 && height-last < cashoutResubmitAfter {
			continue
		}
		if item.digest.IsZero() {
			n.log.Error("refusing to sign an empty digest", "key", key)
			signer.settle(key)
			continue
		}
		signature, err := SignEVMDigest(item.digest[:], signer.key)
		if err != nil {
			n.log.Error("signing", "key", key, "error", err.Error())
			signer.settle(key)
			continue
		}
		digest, err := n.sendOwn(item.body(seat, signature))
		if err != nil {
			n.log.Warn("sending a signature", "key", key, "error", err.Error())
			continue
		}
		signer.markSubmitted(key, height)
		n.log.Info("signed for the asset layer", "what", item.what, "tx", digest.Short())
	}
}
