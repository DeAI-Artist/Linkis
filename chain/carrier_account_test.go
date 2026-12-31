package chain

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/P-HOW/linkis/internal/evmtx"
)

// fakeAssetLayer models one account's view of an EIP-1559 network: a
// transaction is mined only when its price covers the base fee and every
// lower nonce has been mined, and a pending one is replaced only by the same
// nonce at ten percent more, as geth does.
type fakeAssetLayer struct {
	mu      sync.Mutex
	address string
	chainID uint64
	baseFee uint64
	// quote, when set, is what eth_gasPrice answers instead of the base
	// fee, as a lagging endpoint does.
	quote uint64
	// balance, when set, is what the account holds; otherwise it is ample.
	balance uint64
	mined   uint64
	pool    map[uint64]fakeTx
	// refuse makes eth_call revert for calls whose data starts with it.
	refuse   []byte
	accepted []fakeTx
	refused  []string
}

type fakeTx struct {
	nonce, price, gas uint64
	to                string
	data              []byte
}

func (f *fakeAssetLayer) holds() uint64 {
	if f.balance != 0 {
		return f.balance
	}
	return 1 << 62
}

func (f *fakeAssetLayer) Call(_ context.Context, method string, params []any, out any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	answer := func(value uint64) error { *out.(*string) = "0x" + strconv.FormatUint(value, 16); return nil }
	switch method {
	case "eth_getTransactionCount":
		if params[1] == "latest" {
			return answer(f.mined)
		}
		next := f.mined
		for {
			if _, ok := f.pool[next]; !ok {
				return answer(next)
			}
			next++
		}
	case "eth_getBalance":
		return answer(f.holds())
	case "eth_gasPrice":
		if f.quote != 0 {
			return answer(f.quote)
		}
		return answer(f.baseFee)
	case "eth_call":
		data, _ := hex.DecodeString(strings.TrimPrefix(params[0].(map[string]string)["data"], "0x"))
		if f.refuse != nil && bytes.HasPrefix(data, f.refuse) {
			return errors.New("execution reverted: already done")
		}
		*out.(*string) = "0x"
		return nil
	case "eth_estimateGas":
		if params[0].(map[string]string)["data"] == "" {
			return answer(21_000)
		}
		return answer(100_000)
	case "eth_sendRawTransaction":
		raw := params[0].(string)
		decoded, err := evmtx.DecodeSignedTransaction(raw)
		if err != nil {
			return err
		}
		fees, err := evmtx.DecodeLegacyFeeFields(raw)
		if err != nil {
			return err
		}
		if !strings.EqualFold(decoded.From, f.address) || decoded.ChainID != f.chainID {
			return fmt.Errorf("signed by %s on chain %d", decoded.From, decoded.ChainID)
		}
		if decoded.Nonce < f.mined {
			f.refused = append(f.refused, "nonce too low")
			return errors.New("nonce too low")
		}
		if old, ok := f.pool[decoded.Nonce]; ok && fees.GasPrice < old.price+old.price/10 {
			f.refused = append(f.refused, "replacement transaction underpriced")
			return errors.New("replacement transaction underpriced")
		}
		if fees.GasLimit*fees.GasPrice > f.holds() {
			f.refused = append(f.refused, "insufficient funds")
			return errors.New("insufficient funds for gas * price + value")
		}
		tx := fakeTx{nonce: decoded.Nonce, price: fees.GasPrice, gas: fees.GasLimit, to: decoded.To, data: decoded.Data}
		f.pool[decoded.Nonce] = tx
		f.accepted = append(f.accepted, tx)
		*out.(*string) = decoded.Hash
		return nil
	}
	return fmt.Errorf("unexpected method %s", method)
}

// mine includes, in nonce order, every pending transaction that pays the
// base fee, stopping at the first that does not.
func (f *fakeAssetLayer) mine() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for {
		tx, ok := f.pool[f.mined]
		if !ok || tx.price < f.baseFee {
			return
		}
		delete(f.pool, f.mined)
		f.mined++
	}
}

func (f *fakeAssetLayer) setBaseFee(fee uint64) { f.mu.Lock(); f.baseFee = fee; f.mu.Unlock() }

func newFakeCarrier(t *testing.T) (*fakeAssetLayer, *carrierAccount) {
	t.Helper()
	key, err := hex.DecodeString(strings.Repeat("2b", 32))
	if err != nil {
		t.Fatal(err)
	}
	address, err := EVMAddressOf(key)
	if err != nil {
		t.Fatal(err)
	}
	layer := &fakeAssetLayer{address: address, chainID: 11155111, baseFee: 1_000, pool: map[uint64]fakeTx{}}
	return layer, newCarrierAccount(layer, address, key, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

var (
	carriedFreeze = []byte{0xaa, 0x01}
	carriedSeats  = []byte{0xbb, 0x02}
	assetVault    = "0x6421ea1d0727dec2a2c7fbf86d93e71883518414"
)

// A carried call that the base fee outruns is signed again at its own nonce
// at the new price once its window has passed, and nothing else is queued
// behind it in the meantime.
func TestCarrierReplacesAStuckCallAtItsNonce(t *testing.T) {
	layer, account := newFakeCarrier(t)
	ctx := context.Background()
	nonce, free := account.ready(ctx, 100, layer.chainID)
	if !free || nonce != 0 {
		t.Fatalf("a fresh account must be ready at nonce 0, got %d %v", nonce, free)
	}
	if !account.send(ctx, 100, layer.chainID, nonce, "freeze", assetVault, carriedFreeze) {
		t.Fatal("the first call was not sent")
	}
	layer.setBaseFee(5_000) // past the 2x headroom before the block that would have taken it
	layer.mine()
	for slot := uint64(101); slot < 100+carryAgainAfter; slot++ {
		if _, free := account.ready(ctx, slot, layer.chainID); free {
			t.Fatalf("slot %d: the account must stay busy while its call is outstanding", slot)
		}
	}
	if len(layer.accepted) != 1 {
		t.Fatalf("nothing may be sent within the window, got %d transactions", len(layer.accepted))
	}
	if _, free := account.ready(ctx, 100+carryAgainAfter, layer.chainID); free {
		t.Fatal("the slot that replaces the head must not also send new work")
	}
	if len(layer.accepted) != 2 {
		t.Fatalf("the stuck call was not replaced: %d transactions, refused %v", len(layer.accepted), layer.refused)
	}
	replacement := layer.accepted[1]
	if replacement.nonce != 0 || !bytes.Equal(replacement.data, carriedFreeze) || replacement.price != CarryPrice(5_000) {
		t.Fatalf("replacement = nonce %d price %d data %x, want nonce 0 price %d the same call",
			replacement.nonce, replacement.price, replacement.data, CarryPrice(5_000))
	}
	layer.mine()
	if nonce, free := account.ready(ctx, 101+carryAgainAfter, layer.chainID); !free || nonce != 1 {
		t.Fatalf("after the replacement is mined the account must be ready at nonce 1, got %d %v", nonce, free)
	}
	if !account.send(ctx, 101+carryAgainAfter, layer.chainID, 1, "seats", assetVault, carriedSeats) {
		t.Fatal("the next call was not sent")
	}
}

// A stuck call whose work another seat has meanwhile done is cancelled, not
// paid for again: the nonce is taken by an empty transfer to the account.
func TestCarrierCancelsAStuckCallWhoseWorkIsDone(t *testing.T) {
	layer, account := newFakeCarrier(t)
	ctx := context.Background()
	account.ready(ctx, 0, layer.chainID)
	account.send(ctx, 0, layer.chainID, 0, "freeze", assetVault, carriedFreeze)
	layer.setBaseFee(9_000)
	layer.refuse = carriedFreeze
	account.ready(ctx, carryAgainAfter, layer.chainID)
	if len(layer.accepted) != 2 {
		t.Fatalf("expected a cancellation, got %d transactions, refused %v", len(layer.accepted), layer.refused)
	}
	cancel := layer.accepted[1]
	if cancel.nonce != 0 || len(cancel.data) != 0 || !strings.EqualFold(cancel.to, layer.address) {
		t.Fatalf("cancellation = nonce %d to %s data %x, want an empty transfer to itself at nonce 0", cancel.nonce, cancel.to, cancel.data)
	}
	layer.mine()
	if nonce, free := account.ready(ctx, carryAgainAfter+1, layer.chainID); !free || nonce != 1 {
		t.Fatalf("got %d %v, want ready at nonce 1", nonce, free)
	}
}

// A transaction left pending by an earlier run is not queued behind: the
// carrier waits one window, then takes its nonce at the current price.
func TestCarrierClearsATransactionItDidNotSend(t *testing.T) {
	layer, account := newFakeCarrier(t)
	ctx := context.Background()
	layer.mined = 3
	layer.pool[3] = fakeTx{nonce: 3, price: 100, to: assetVault, data: carriedSeats}
	for slot := uint64(50); slot < 50+carryAgainAfter; slot++ {
		if _, free := account.ready(ctx, slot, layer.chainID); free {
			t.Fatalf("slot %d: an outstanding transaction must keep the account busy", slot)
		}
	}
	if len(layer.accepted) != 0 {
		t.Fatalf("nothing may be sent within the window, got %d", len(layer.accepted))
	}
	account.ready(ctx, 50+carryAgainAfter, layer.chainID)
	if len(layer.accepted) != 1 || layer.accepted[0].nonce != 3 || len(layer.accepted[0].data) != 0 {
		t.Fatalf("expected one cancellation at nonce 3, got %+v refused %v", layer.accepted, layer.refused)
	}
	layer.mine()
	if nonce, free := account.ready(ctx, 51+carryAgainAfter, layer.chainID); !free || nonce != 4 {
		t.Fatalf("got %d %v, want ready at nonce 4", nonce, free)
	}
}

// When the network refuses a replacement, as it does when a lagging endpoint
// quotes far under the price already pending, each later window offers twelve
// and a half percent more than the refused offer, up to carryReplaceCap times
// the priced quote, until one is taken.
func TestCarrierRaisesItsOfferAfterARefusal(t *testing.T) {
	layer, account := newFakeCarrier(t)
	ctx := context.Background()
	account.ready(ctx, 0, layer.chainID)
	account.send(ctx, 0, layer.chainID, 0, "freeze", assetVault, carriedFreeze) // priced 2_000
	layer.mu.Lock()
	layer.pool[0] = fakeTx{nonce: 0, price: 7_000, to: assetVault, data: carriedFreeze} // sped up elsewhere
	layer.baseFee, layer.quote = 8_000, 1_000
	layer.mu.Unlock()
	limit := CarryPrice(1_000) * carryReplaceCap
	offered := uint64(2_000)
	for window := uint64(1); window <= 20; window++ {
		account.ready(ctx, window*carryAgainAfter, layer.chainID)
		account.mu.Lock()
		offer := account.head.price
		account.mu.Unlock()
		if offer <= offered && offer != limit || offer > limit {
			t.Fatalf("window %d offered %d after %d (limit %d)", window, offer, offered, limit)
		}
		offered = offer
		if len(layer.accepted) == 2 {
			break
		}
	}
	if len(layer.accepted) != 2 || layer.accepted[1].nonce != 0 || layer.accepted[1].price < 7_700 {
		t.Fatalf("the replacement was never taken: %+v, %d refusals", layer.accepted, len(layer.refused))
	}
	if len(layer.refused) == 0 {
		t.Fatal("the scenario must exercise at least one refusal")
	}
	if got := BumpedPrice(^uint64(0) - 3); got != ^uint64(0) {
		t.Fatalf("bumped must saturate, got %d", got)
	}
}

// The headroom a carrier sets aside gives way to what its account holds, down
// to the price the call can be mined at now; below that it sends nothing.
func TestCarrierSpendsNoMoreHeadroomThanItHolds(t *testing.T) {
	const estimate = 100_000 // what the fake network answers
	for _, test := range []struct {
		name       string
		balance    uint64
		gas, price uint64
	}{
		{"ample", 200_000 * 2_000, 200_000, 2_000},
		{"short of the gas headroom", 200_000*2_000 - 1, estimate + estimate/7, 2_000},
		{"short of both", 171_427_500, estimate + estimate/7, 1_500},
		{"just enough", (estimate + estimate/7) * 1_000, estimate + estimate/7, 1_000},
		{"not enough", (estimate+estimate/7)*1_000 - 1, 0, 0},
	} {
		layer, account := newFakeCarrier(t)
		layer.balance = test.balance
		sent := account.send(context.Background(), 0, layer.chainID, 0, "epoch", assetVault, carriedSeats)
		if want := test.gas != 0; sent != want || len(layer.refused) != 0 {
			t.Fatalf("%s: sent %v, refused %v", test.name, sent, layer.refused)
		}
		if sent && (layer.accepted[0].gas != test.gas || layer.accepted[0].price != test.price) {
			t.Fatalf("%s: sent %d gas at %d, want %d at %d", test.name, layer.accepted[0].gas, layer.accepted[0].price, test.gas, test.price)
		}
	}
}
