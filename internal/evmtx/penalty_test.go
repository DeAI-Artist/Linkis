package evmtx

import (
	"bytes"
	"encoding/hex"
	"math/big"
	"strings"
	"testing"

	"github.com/P-HOW/linkis/internal/attestation"
)

// The calls hash to what ethers encodes for the same values.
func TestPenaltyCallsAreTheContracts(t *testing.T) {
	var provider, evidence [32]byte
	copy(provider[:], "alpha")
	copy(evidence[:], bytes.Repeat([]byte{0x44}, 32))
	unit := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	client := "0x" + strings.Repeat("33", 20)
	signatures := [][]byte{append(bytes.Repeat([]byte{0x0a}, 64), 27), append(bytes.Repeat([]byte{0x0b}, 64), 28)}
	data, err := Penalize(attestation.Penalty{Provider: provider, Registration: 7, Amount: new(big.Int).Mul(unit, big.NewInt(100)),
		Claimant: client, RewardBps: 1000, Evidence: evidence}, signatures)
	if err != nil || hex.EncodeToString(keccak(data)) != "cc69b917f6e410a8b8f80b82c7c124571add8827f873436859e79255d822d8de" {
		t.Fatalf("penalize: %x, %v", data, err)
	}
	data, err = ForfeitDeposit(client, unit, evidence, signatures)
	if err != nil || hex.EncodeToString(keccak(data)) != "31fa1aff178935a1e4ae7e83866eb3be9db0183032e10560429fffdac1e44b05" {
		t.Fatalf("forfeit: %x, %v", data, err)
	}
	if _, err := ForfeitDeposit(client, new(big.Int), evidence, signatures); err == nil {
		t.Fatal("nothing was forfeited")
	}
}
