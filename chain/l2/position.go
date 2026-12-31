package l2

import (
	"context"
	"encoding/hex"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"sync"
)

// Position is the stake contract's own account of one address, read directly
// rather than folded from logs.
//
// Genesis uses this. A chain has to start from an agreed set of balances, and
// the honest way to agree on them is for everyone to be able to ask the
// contract the same four questions at the same block and get the same answers.
type Position struct {
	Account   string   `json:"account"`
	Staked    *big.Int `json:"staked"`
	Units     uint64   `json:"units"`
	Reserved  uint64   `json:"reserved"`
	Available uint64   `json:"available"`
	UnlockAt  uint64   `json:"unlock_at"`
	Block     uint64   `json:"block"`
	// Frozen reports the vault's frozen(account): its stake was taken out for
	// a jail on the layer one. A vault from before freezing reads false.
	Frozen bool `json:"frozen,omitempty"`
}

// These are the StakeVault's public getters. bandwidthOf is staked divided by
// the contract's whole-token unit, and availableBandwidth is that minus what
// is reserved for serving work.
var (
	selectorStaked    = selector("staked(address)")
	selectorBandwidth = selector("bandwidthOf(address)")
	selectorReserved  = selector("reservedBandwidth(address)")
	selectorUnlockAt  = selector("unlockAt(address)")
	selectorUnit      = selector("TOKENS_PER_BANDWIDTH()")
	selectorFrozen    = selector("frozen(address)")
)

func selector(signature string) string {
	return "0x" + hex.EncodeToString(keccak256([]byte(signature))[:4])
}

// Unit reads the contract's own stake-per-unit constant.
//
// It is read rather than configured so that this chain's idea of what a
// balance is worth cannot drift from the contract's. A mismatch would mean
// voting power computed from a number the asset layer does not use.
func (r *Reader) Unit(ctx context.Context, height uint64) (*big.Int, error) {
	raw, err := r.ethCall(ctx, selectorUnit, height)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// Position reads one address's stake at a block.
func (r *Reader) Position(ctx context.Context, account string, height uint64) (Position, error) {
	address, err := normalizeAddress(account)
	if err != nil {
		return Position{}, err
	}
	argument := addressArgument(address)

	// The five getters are independent reads of one block, so they are asked
	// at once: against a public endpoint a round trip is a second or more,
	// and these readings sit on the consensus path.
	getters := []string{selectorStaked, selectorBandwidth, selectorReserved, selectorUnlockAt, selectorFrozen}
	names := []string{"staked", "bandwidthOf", "reservedBandwidth", "unlockAt", "frozen"}
	values := make([]*big.Int, len(getters))
	failures := make([]error, len(getters))
	var wait sync.WaitGroup
	for index, getter := range getters {
		wait.Add(1)
		go func(index int, getter string) {
			defer wait.Done()
			values[index], failures[index] = r.ethCall(ctx, getter+argument, height)
		}(index, getter)
	}
	wait.Wait()
	for index, err := range failures {
		if err == nil {
			continue
		}
		// A vault from before freezing has no frozen() getter, and nothing in
		// it can be frozen. Any other failure is this node's own window.
		if names[index] == "frozen" && missingFunction(err) {
			values[index] = new(big.Int)
			continue
		}
		return Position{}, fmt.Errorf("reading %s(%s): %w", names[index], address, err)
	}
	staked, units, reserved, unlock, frozen := values[0], values[1], values[2], values[3], values[4]
	if !units.IsUint64() || !reserved.IsUint64() || !unlock.IsUint64() {
		return Position{}, fmt.Errorf("stake position for %s does not fit 64 bits", address)
	}
	position := Position{
		Account: address, Staked: staked, Units: units.Uint64(),
		Reserved: reserved.Uint64(), UnlockAt: unlock.Uint64(), Block: height,
		Frozen: frozen.Sign() != 0,
	}
	if position.Reserved > position.Units {
		return Position{}, fmt.Errorf("stake position for %s reserves %d of %d units",
			address, position.Reserved, position.Units)
	}
	position.Available = position.Units - position.Reserved
	return position, nil
}

func addressArgument(address string) string {
	trimmed := strings.TrimPrefix(address, "0x")
	return strings.Repeat("0", 24) + trimmed
}

func (r *Reader) ethCall(ctx context.Context, data string, height uint64) (*big.Int, error) {
	block := "latest"
	if height > 0 {
		block = "0x" + strconv.FormatUint(height, 16)
	}
	var encoded string
	call := map[string]any{"to": r.contract, "data": data}
	if err := r.call(ctx, "eth_call", []any{call, block}, &encoded); err != nil {
		return nil, err
	}
	raw, err := hexBytes(encoded)
	if err != nil {
		return nil, fmt.Errorf("call returned invalid hex: %w", err)
	}
	if len(raw) != 32 {
		return nil, fmt.Errorf("call returned %d bytes, want 32", len(raw))
	}
	return new(big.Int).SetBytes(raw), nil
}

var selectorTotalBandwidth = selector("totalBandwidth()")

// TotalBandwidth reads every observable unit of stake the contract holds.
//
// This is the denominator the paying contract uses when it weighs an
// attestation, and it is not the same number as the voting set's total: stake
// can sit in an account that holds no seat. The chain reads it so that it can
// refuse to attest a payment the contract would reject, rather than finding
// out from a reverted transaction.
//
// The second result is false when the contract has no such getter -- a vault
// deployed before the accumulator existed. That is reported rather than
// treated as zero so the caller can tell "the stake is nothing" from "this
// contract cannot say", and fail closed either way without mistaking a
// transport fault for either.
func (r *Reader) TotalBandwidth(ctx context.Context, height uint64) (uint64, bool, error) {
	total, err := r.ethCall(ctx, selectorTotalBandwidth, height)
	if err != nil {
		if missingFunction(err) {
			return 0, false, nil
		}
		return 0, false, err
	}
	if !total.IsUint64() {
		return 0, false, fmt.Errorf("totalBandwidth() returned %s, past the observable range", total)
	}
	return total.Uint64(), true, nil
}

// missingFunction reports whether a call failed because the contract does not
// implement it, rather than because the endpoint could not be reached.
//
// A call to an absent function hits the fallback and reverts, and a proxy with
// no fallback returns empty data. Both mean the same thing here. Anything else
// -- a timeout, a refused connection, an HTTP error -- is a fault of this
// node's own window and must not be mistaken for a fact about the contract.
func missingFunction(err error) bool {
	if err == nil || Unanswered(err) {
		return false
	}
	text := strings.ToLower(err.Error())
	switch {
	case strings.Contains(text, "execution reverted"):
		return true
	case strings.Contains(text, "returned 0 bytes"):
		return true
	case strings.Contains(text, "function selector was not recognized"):
		return true
	case strings.Contains(text, "invalid opcode"):
		return true
	}
	return false
}

var (
	selectorVerifier     = selector("verifier()")
	selectorSigningTotal = selector("signingTotal()")
)

// ethCallTo is ethCall against a contract other than the vault.
func (r *Reader) ethCallTo(ctx context.Context, to, data string, height uint64) (*big.Int, error) {
	block := "latest"
	if height > 0 {
		block = "0x" + strconv.FormatUint(height, 16)
	}
	var encoded string
	call := map[string]any{"to": to, "data": data}
	if err := r.call(ctx, "eth_call", []any{call, block}, &encoded); err != nil {
		return nil, err
	}
	raw, err := hexBytes(encoded)
	if err != nil {
		return nil, fmt.Errorf("call returned invalid hex: %w", err)
	}
	if len(raw) != 32 {
		return nil, fmt.Errorf("call returned %d bytes, want 32", len(raw))
	}
	return new(big.Int).SetBytes(raw), nil
}

// Verifier reads the AttestationVerifier the vault names at a block, or the
// latest block at height zero. It is empty when the vault names none or
// predates naming one.
func (r *Reader) Verifier(ctx context.Context, height uint64) (string, error) {
	word, err := r.ethCall(ctx, selectorVerifier, height)
	if err != nil {
		if missingFunction(err) {
			return "", nil
		}
		return "", err
	}
	raw := word.FillBytes(make([]byte, 32))
	address := "0x" + hex.EncodeToString(raw[12:])
	if address == "0x0000000000000000000000000000000000000000" {
		return "", nil
	}
	return address, nil
}

// SigningTotal reads the total an attestation is weighed against at a block:
// AttestationVerifier.signingTotal(), which is the published seats' stake once
// the layer one has published its seat set and everything in the vault
// before. Where the vault names no verifier, or the verifier predates the
// seat set, it is the vault's totalBandwidth() -- the same number the
// verifier itself used then -- so blocks anchored before the seat set existed
// read exactly what they read when they were made.
//
// The second result is false when even totalBandwidth() is missing, as
// TotalBandwidth reports it.
func (r *Reader) SigningTotal(ctx context.Context, height uint64) (uint64, bool, error) {
	cached, _ := r.verifier.Load().(string)
	var (
		wait                      sync.WaitGroup
		total, signing            uint64
		totalKnown                bool
		totalErr, verErr, signErr error
		named                     string
	)
	wait.Add(2)
	go func() {
		defer wait.Done()
		total, totalKnown, totalErr = r.TotalBandwidth(ctx, height)
	}()
	go func() {
		defer wait.Done()
		named, verErr = r.Verifier(ctx, height)
	}()
	if cached != "" {
		wait.Add(1)
		go func() {
			defer wait.Done()
			signing, signErr = r.signingTotalAt(ctx, cached, height)
		}()
	}
	wait.Wait()
	if totalErr != nil {
		return 0, false, totalErr
	}
	if verErr != nil {
		return 0, false, verErr
	}
	if named == "" {
		return total, totalKnown, nil
	}
	if named != cached {
		r.verifier.Store(named)
		signing, signErr = r.signingTotalAt(ctx, named, height)
	}
	if signErr != nil {
		if missingFunction(signErr) {
			return total, totalKnown, nil
		}
		return 0, false, signErr
	}
	return signing, true, nil
}

func (r *Reader) signingTotalAt(ctx context.Context, verifier string, height uint64) (uint64, error) {
	value, err := r.ethCallTo(ctx, verifier, selectorSigningTotal, height)
	if err != nil {
		return 0, err
	}
	if !value.IsUint64() {
		return 0, fmt.Errorf("signingTotal() returned %s, past the observable range", value)
	}
	return value.Uint64(), nil
}

var (
	selectorSeatEpoch = selector("seatEpoch()")
)

// SeatEpoch reads the epoch of the seat set a verifier holds at the latest
// block; zero when it holds none or predates seat sets.
func (r *Reader) SeatEpoch(ctx context.Context, verifier string) (uint64, error) {
	value, err := r.ethCallTo(ctx, verifier, selectorSeatEpoch, 0)
	if err != nil {
		if missingFunction(err) {
			return 0, nil
		}
		return 0, err
	}
	if !value.IsUint64() {
		return 0, fmt.Errorf("seatEpoch() returned %s", value)
	}
	return value.Uint64(), nil
}

// FrozenNow reports whether the vault has frozen an account, at the latest
// block.
func (r *Reader) FrozenNow(ctx context.Context, account string) (bool, error) {
	address, err := normalizeAddress(account)
	if err != nil {
		return false, err
	}
	value, err := r.ethCall(ctx, selectorFrozen+addressArgument(address), 0)
	if err != nil {
		if missingFunction(err) {
			return false, nil
		}
		return false, err
	}
	return value.Sign() != 0, nil
}

// CarriedOut reports whether a contract has done what the seats signed over a
// piece of evidence, at the latest block: penalized(bytes32) on the provider
// registry, forfeited(bytes32) on the stake contract.
func (r *Reader) CarriedOut(ctx context.Context, contract, getter string, evidence [32]byte) (bool, error) {
	value, err := r.ethCallTo(ctx, contract, selector(getter)+hex.EncodeToString(evidence[:]), 0)
	if err != nil {
		return false, err
	}
	return value.Sign() != 0, nil
}
