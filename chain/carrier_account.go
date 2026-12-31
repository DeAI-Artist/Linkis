package chain

import (
	"context"
	"encoding/hex"
	"log/slog"
	"math/big"
	"strings"
	"sync"

	"github.com/P-HOW/linkis/internal/evmtx"
)

// assetCaller is the part of the asset-layer reader a carrier sends through.
type assetCaller interface {
	Call(ctx context.Context, method string, params []any, out any) error
}

// carrierAccount sends a seat's carried calls from its stake account, one
// transaction at a time.
//
// One at a time because a transaction the network will not mine holds back
// every later nonce of its sender. Sending more behind it adds nothing that
// can land, and every copy of the same call that does land later reverts at
// the sender's cost. So while one is outstanding nothing new is sent; once it
// has had carryAgainAfter duty slots, the head of the account's queue is
// signed again at the same nonce, priced over the current quote and over its
// own last price. A rising base fee therefore delays a seat's carrying by one
// window, never for as long as the fee stays high.
//
// The head is replaced with the same call when that call still simulates, and
// otherwise cancelled with an empty transfer to the account itself. That also
// clears a transaction this process never sent, such as one left pending by a
// run before a restart, which no other mechanism would ever price again.
type carrierAccount struct {
	caller  assetCaller
	address string
	key     []byte
	log     *slog.Logger

	mu sync.Mutex
	// head is what this process believes sits at the account's lowest
	// outstanding nonce; nil when nothing is outstanding.
	head *carriedTx
	// sent maps an item to the duty slot it was last sent in, so a call that
	// landed but is not yet visible on a lagging endpoint is not sent again
	// at once.
	sent map[string]uint64
}

type carriedTx struct {
	nonce, price, gas uint64
	to                string
	data              []byte
	what              string
	// slot is the duty slot this transaction was sent in, or first seen in.
	slot uint64
	// ours is false for an outstanding transaction this process did not
	// send: its price and contents are unknown.
	ours bool
}

const (
	// carryCancelGas is used when the network will not estimate an empty
	// self-transfer.
	carryCancelGas = 60_000
	// carryReplaceCap bounds a replacement's price at this many times the
	// priced quote. A head priced above that is already far above the fee
	// and will be mined without help.
	carryReplaceCap = 4
)

func newCarrierAccount(caller assetCaller, address string, key []byte, log *slog.Logger) *carrierAccount {
	return &carrierAccount{caller: caller, address: address, key: key, log: log, sent: make(map[string]uint64)}
}

// carrierAccount returns this node's carrier, made on first use.
func (n *Node) carrierAccount(reader assetCaller) *carrierAccount {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.carrier == nil {
		n.carrier = newCarrierAccount(reader, n.cashouts.address, n.cashouts.key, n.log)
	}
	return n.carrier
}

// ready reports whether nothing is outstanding from the account, and if so
// the nonce to send at. When something is outstanding past its window, it
// replaces or cancels the head first, and reports not ready.
func (a *carrierAccount) ready(ctx context.Context, slot, chainID uint64) (uint64, bool) {
	latest, err := a.nonce(ctx, "latest")
	if err != nil {
		a.log.Warn("reading this seat's asset-layer nonce", "error", err.Error())
		return 0, false
	}
	pending, err := a.nonce(ctx, "pending")
	if err != nil {
		a.log.Warn("reading this seat's pending asset-layer nonce", "error", err.Error())
		return 0, false
	}
	a.mu.Lock()
	head := a.head
	if head != nil && head.nonce < latest {
		head, a.head = nil, nil
	}
	if head == nil {
		if pending <= latest {
			a.mu.Unlock()
			return latest, true
		}
		a.head = &carriedTx{nonce: latest, slot: slot}
		a.mu.Unlock()
		a.log.Info("waiting on an asset-layer transaction this process did not send",
			"from", a.address, "nonce", latest, "pending", pending)
		return 0, false
	}
	if slot < head.slot+carryAgainAfter {
		a.mu.Unlock()
		return 0, false
	}
	a.mu.Unlock()
	a.replace(ctx, slot, chainID, latest, head)
	return 0, false
}

// replace signs the account's lowest outstanding nonce again: the same call
// if this process sent it and it still simulates, otherwise an empty transfer
// to the account itself.
func (a *carrierAccount) replace(ctx context.Context, slot, chainID, latest uint64, head *carriedTx) {
	quote, err := a.gasPrice(ctx)
	if err != nil {
		a.log.Warn("reading the asset layer's gas price", "error", err.Error())
		return
	}
	price := CarryPrice(quote)
	limit := price * carryReplaceCap
	if limit/carryReplaceCap != price {
		limit = ^uint64(0)
	}
	if head.ours {
		price = max(price, min(BumpedPrice(head.price), limit))
	}
	next := &carriedTx{nonce: latest, price: price, slot: slot, ours: true, to: a.address, what: "cancel"}
	if head.ours && head.nonce == latest && head.data != nil && a.simulate(ctx, head.to, head.data) == nil {
		next.to, next.data, next.gas, next.what = head.to, head.data, head.gas, head.what
	} else {
		next.gas = a.cancelGas(ctx)
	}
	if !a.fit(ctx, next, next.gas, quote) {
		return
	}
	hash, err := a.sign(ctx, chainID, next)
	// Whatever the answer, the attempt is the new head: its price is what the
	// next replacement has to beat, and its slot starts the next window.
	a.mu.Lock()
	a.head = next
	a.mu.Unlock()
	if err != nil {
		a.log.Warn("replacing a stuck asset-layer transaction", "what", next.what, "nonce", latest,
			"gas_price", price, "error", err.Error())
		return
	}
	a.log.Info("replaced a stuck asset-layer transaction", "what", next.what, "replaced", head.what,
		"nonce", latest, "tx", hash, "from", a.address, "gas", next.gas, "gas_price", price)
}

// send signs and sends one carried call at nonce, which ready returned. It
// reports whether a transaction went out, after which the account is busy.
func (a *carrierAccount) send(ctx context.Context, slot, chainID, nonce uint64, what, to string, data []byte) bool {
	a.mu.Lock()
	last, seen := a.sent[what]
	a.mu.Unlock()
	if seen && slot < last+carryAgainAfter {
		return false
	}
	if err := a.simulate(ctx, to, data); err != nil {
		a.log.Info("not carrying to the asset layer: the contract would refuse it", "what", what, "reason", err.Error())
		return false
	}
	var estimate string
	if err := a.caller.Call(ctx, "eth_estimateGas", []any{a.call(to, data)}, &estimate); err != nil {
		a.log.Warn("estimating gas to carry", "what", what, "error", err.Error())
		return false
	}
	gas, err := hexQuantity(estimate)
	if err != nil {
		a.log.Warn("reading the gas estimate to carry", "what", what, "error", err.Error())
		return false
	}
	quote, err := a.gasPrice(ctx)
	if err != nil {
		a.log.Warn("reading the asset layer's gas price", "error", err.Error())
		return false
	}
	next := &carriedTx{nonce: nonce, price: CarryPrice(quote), gas: min(gas*3/2+50_000, carryGasCeiling),
		to: to, data: data, what: what, slot: slot, ours: true}
	if !a.fit(ctx, next, gas, quote) {
		return false
	}
	hash, err := a.sign(ctx, chainID, next)
	if err != nil {
		a.log.Warn("sending a carried call", "what", what, "error", err.Error())
		return false
	}
	a.mu.Lock()
	a.head = next
	a.sent[what] = slot
	a.mu.Unlock()
	a.log.Info("carried to the asset layer", "what", what, "to", to, "tx", hash, "from", a.address,
		"nonce", nonce, "gas", next.gas, "gas_price", next.price)
	return true
}

// fit trims what a transaction sets aside to what the account holds. A network
// turns away a transaction whose gas limit times price is more than its
// sender's balance, so on a dear day the headroom alone could keep a seat from
// carrying what it can well pay for (Sepolia, 2026-12-23: the fee went from
// nothing to 0.7 gwei in an hour). Spare gas goes first, since it buys nothing
// unless the estimate was wrong, and then the price. It reports whether the
// account can pay at all. needs is the gas the call was
// estimated at, quote the price it could be mined at now.
func (a *carrierAccount) fit(ctx context.Context, next *carriedTx, needs, quote uint64) bool {
	var encoded string
	if err := a.caller.Call(ctx, "eth_getBalance", []any{a.address, "latest"}, &encoded); err != nil {
		a.log.Warn("reading this seat's asset-layer balance", "error", err.Error())
		return false
	}
	balance, ok := new(big.Int).SetString(strings.TrimPrefix(encoded, "0x"), 16)
	if !ok {
		a.log.Warn("reading this seat's asset-layer balance", "answer", encoded)
		return false
	}
	covers := func(price uint64) bool {
		cost := new(big.Int).Mul(new(big.Int).SetUint64(next.gas), new(big.Int).SetUint64(price))
		return cost.Cmp(balance) <= 0
	}
	if covers(next.price) {
		return true
	}
	next.gas = max(min(next.gas, needs+needs/7), 1)
	if covers(next.price) {
		return true
	}
	if !covers(quote) {
		a.log.Warn("this seat's account cannot pay to carry; send it ETH", "what", next.what, "account", a.address,
			"holds_wei", balance.String(), "gas", next.gas, "gas_price", quote)
		return false
	}
	next.price = new(big.Int).Div(balance, new(big.Int).SetUint64(next.gas)).Uint64()
	return true
}

func (a *carrierAccount) sign(ctx context.Context, chainID uint64, transaction *carriedTx) (string, error) {
	raw, hash, err := evmtx.SignLegacy(evmtx.LegacyTransaction{
		Nonce: transaction.nonce, GasPrice: transaction.price, GasLimit: transaction.gas,
		ChainID: chainID, To: transaction.to, Data: transaction.data,
	}, a.key)
	if err != nil {
		return "", err
	}
	var sent string
	if err := a.caller.Call(ctx, "eth_sendRawTransaction", []any{"0x" + hex.EncodeToString(raw)}, &sent); err != nil {
		return "", err
	}
	return hash, nil
}

func (a *carrierAccount) call(to string, data []byte) map[string]string {
	return map[string]string{"from": a.address, "to": to, "data": "0x" + hex.EncodeToString(data)}
}

func (a *carrierAccount) simulate(ctx context.Context, to string, data []byte) error {
	var out string
	return a.caller.Call(ctx, "eth_call", []any{a.call(to, data), "latest"}, &out)
}

func (a *carrierAccount) cancelGas(ctx context.Context) uint64 {
	var estimate string
	call := map[string]string{"from": a.address, "to": a.address, "value": "0x0"}
	if err := a.caller.Call(ctx, "eth_estimateGas", []any{call}, &estimate); err != nil {
		return carryCancelGas
	}
	gas, err := hexQuantity(estimate)
	if err != nil || gas == 0 {
		return carryCancelGas
	}
	return gas
}

func (a *carrierAccount) nonce(ctx context.Context, block string) (uint64, error) {
	var encoded string
	if err := a.caller.Call(ctx, "eth_getTransactionCount", []any{a.address, block}, &encoded); err != nil {
		return 0, err
	}
	return hexQuantity(encoded)
}

func (a *carrierAccount) gasPrice(ctx context.Context) (uint64, error) {
	var encoded string
	if err := a.caller.Call(ctx, "eth_gasPrice", []any{}, &encoded); err != nil {
		return 0, err
	}
	return hexQuantity(encoded)
}

// BumpedPrice is the least price this code offers to replace a pending
// transaction priced at price: geth and its forks ask for ten percent more,
// this gives twelve and a half.
func BumpedPrice(price uint64) uint64 {
	increase := price/8 + 1
	if price > ^uint64(0)-increase {
		return ^uint64(0)
	}
	return price + increase
}
