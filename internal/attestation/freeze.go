package attestation

import (
	"errors"
	"math/big"
)

// Freeze authorises StakeVault to freeze a stake account the layer one has
// jailed. The seats sign it with the same stake keys, and the vault weighs it
// with the same verifier, as a cashout.
const (
	freezeDomainName    = "Linkis StakeVault"
	freezeDomainVersion = "1"
)

var freezeTypeHash = keccak([]byte("Freeze(address account,bytes32 evidence)"))

// FreezeDigest is the EIP-712 digest StakeVault.freezeDigest computes: the
// account to freeze and the layer one's hash of the equivocation report, under
// the vault's own domain on one chain.
func FreezeDigest(chainID uint64, vault, account string, evidence [32]byte) ([]byte, error) {
	if chainID == 0 {
		return nil, errors.New("freeze needs the asset layer's chain id")
	}
	contract, err := bytesN(vault, 20)
	if err != nil || allZero(contract) {
		return nil, errors.New("invalid stake vault address")
	}
	holder, err := bytesN(account, 20)
	if err != nil || allZero(holder) {
		return nil, errors.New("invalid account to freeze")
	}
	if allZero(evidence[:]) {
		return nil, errors.New("a freeze must name its evidence")
	}

	encoded := make([]byte, 32*3)
	copy(encoded[0:32], freezeTypeHash)
	copy(encoded[32+12:64], holder)
	copy(encoded[64:96], evidence[:])
	structHash := keccak(encoded)

	domain := make([]byte, 32*5)
	copy(domain[0:32], domainTypeHash)
	copy(domain[32:64], keccak([]byte(freezeDomainName)))
	copy(domain[64:96], keccak([]byte(freezeDomainVersion)))
	putUint(domain[96:128], new(big.Int).SetUint64(chainID))
	copy(domain[128+12:160], contract)
	domainSeparator := keccak(domain)
	return keccak(append(append([]byte{0x19, 0x01}, domainSeparator...), structHash...)), nil
}
