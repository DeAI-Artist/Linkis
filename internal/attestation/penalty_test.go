package attestation

import (
	"encoding/hex"
	"math/big"
	"testing"
)

// The digests are those ethers computes for the same values, which the contract
// tests hold to be the contracts' own.
func TestPenaltyDigestsAreTheContracts(t *testing.T) {
	var provider, evidence [32]byte
	copy(provider[:], "alpha")
	for i := range evidence {
		evidence[i] = 0x44
	}
	unit := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	client := repeat("33", 20)
	penalty := Penalty{Provider: provider, Registration: 7, Amount: new(big.Int).Mul(unit, big.NewInt(100)),
		Claimant: "0x" + client, RewardBps: 1000, Evidence: evidence}
	digest, err := PenaltyDigest(11155111, "0x"+repeat("11", 20), penalty)
	if err != nil || hex.EncodeToString(digest) != "eb4b3e5f426b929cdd79b2336477eb0786efee169d47a1d955545e65fd46663f" {
		t.Fatalf("penalty digest %x, %v", digest, err)
	}
	digest, err = ForfeitDigest(11155111, "0x"+repeat("22", 20), "0x"+client, unit, evidence)
	if err != nil || hex.EncodeToString(digest) != "e4e3dad9e02276ae441215a4b997274c5ff982e8c468dedd23fd58201c1df651" {
		t.Fatalf("forfeit digest %x, %v", digest, err)
	}
	for name, broken := range map[string]func(*Penalty){
		"no provider":     func(p *Penalty) { p.Provider = [32]byte{} },
		"no evidence":     func(p *Penalty) { p.Evidence = [32]byte{} },
		"no registration": func(p *Penalty) { p.Registration = 0 },
		"no amount":       func(p *Penalty) { p.Amount = new(big.Int) },
		"no claimant":     func(p *Penalty) { p.Claimant = "0x" + repeat("00", 20) },
	} {
		changed := penalty
		broken(&changed)
		if _, err := PenaltyDigest(11155111, "0x"+repeat("11", 20), changed); err == nil {
			t.Errorf("a penalty with %s has a digest", name)
		}
	}
}
