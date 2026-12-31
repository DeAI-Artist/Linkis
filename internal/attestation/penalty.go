package attestation

import (
	"errors"
	"math/big"
)

// What a challenge to a provider's token count costs whoever was wrong. The
// seats sign both with the stake keys they sign a cashout with, and the same
// verifier weighs them.
const (
	penaltyDomainName    = "Linkis ProviderRegistry"
	penaltyDomainVersion = "1"
)

var (
	penaltyTypeHash = keccak([]byte("Penalty(bytes32 id,uint64 registration,uint256 amount,address claimant,uint16 rewardBps,bytes32 evidence)"))
	forfeitTypeHash = keccak([]byte("Forfeit(address account,uint256 amount,bytes32 evidence)"))
)

// Penalty authorises ProviderRegistry to take part of a provider's bond.
type Penalty struct {
	// Provider is the provider's name as the registry holds it.
	Provider     [32]byte
	Registration uint64
	Amount       *big.Int
	// Claimant is the client that challenged, given RewardBps ten-thousandths
	// of what is taken.
	Claimant  string
	RewardBps uint16
	// Evidence is the layer one's hash of the request that was challenged.
	Evidence [32]byte
}

// PenaltyDigest is the EIP-712 digest ProviderRegistry.penaltyDigest computes.
func PenaltyDigest(chainID uint64, registry string, penalty Penalty) ([]byte, error) {
	claimant, err := bytesN(penalty.Claimant, 20)
	if err != nil || allZero(claimant) {
		return nil, errors.New("invalid claimant of a penalty")
	}
	if allZero(penalty.Provider[:]) || allZero(penalty.Evidence[:]) || penalty.Registration == 0 {
		return nil, errors.New("a penalty names its provider, registration and evidence")
	}
	if !amountFits(penalty.Amount) {
		return nil, errors.New("invalid amount of a penalty")
	}
	encoded := make([]byte, 32*7)
	copy(encoded[0:32], penaltyTypeHash)
	copy(encoded[32:64], penalty.Provider[:])
	putUint(encoded[64:96], new(big.Int).SetUint64(penalty.Registration))
	putUint(encoded[96:128], penalty.Amount)
	copy(encoded[128+12:160], claimant)
	putUint(encoded[160:192], new(big.Int).SetUint64(uint64(penalty.RewardBps)))
	copy(encoded[192:224], penalty.Evidence[:])
	return typedDigest(penaltyDomainName, penaltyDomainVersion, chainID, registry, keccak(encoded))
}

// ForfeitDigest is the EIP-712 digest StakeVault.forfeitDigest computes: the
// deposit of a client that challenged a count that was right.
func ForfeitDigest(chainID uint64, vault, account string, amount *big.Int, evidence [32]byte) ([]byte, error) {
	holder, err := bytesN(account, 20)
	if err != nil || allZero(holder) {
		return nil, errors.New("invalid account to forfeit from")
	}
	if allZero(evidence[:]) {
		return nil, errors.New("a forfeit must name its evidence")
	}
	if !amountFits(amount) {
		return nil, errors.New("invalid amount of a forfeit")
	}
	encoded := make([]byte, 32*4)
	copy(encoded[0:32], forfeitTypeHash)
	copy(encoded[32+12:64], holder)
	putUint(encoded[64:96], amount)
	copy(encoded[96:128], evidence[:])
	return typedDigest(freezeDomainName, freezeDomainVersion, chainID, vault, keccak(encoded))
}

func amountFits(amount *big.Int) bool {
	return amount != nil && amount.Sign() > 0 && amount.BitLen() <= 256
}

// typedDigest puts a struct's hash under a contract's own domain on one chain.
func typedDigest(name, version string, chainID uint64, contract string, structHash []byte) ([]byte, error) {
	if chainID == 0 {
		return nil, errors.New("a signature needs the asset layer's chain id")
	}
	address, err := bytesN(contract, 20)
	if err != nil || allZero(address) {
		return nil, errors.New("invalid contract address")
	}
	domain := make([]byte, 32*5)
	copy(domain[0:32], domainTypeHash)
	copy(domain[32:64], keccak([]byte(name)))
	copy(domain[64:96], keccak([]byte(version)))
	putUint(domain[96:128], new(big.Int).SetUint64(chainID))
	copy(domain[128+12:160], address)
	return keccak(append(append([]byte{0x19, 0x01}, keccak(domain)...), structHash...)), nil
}
