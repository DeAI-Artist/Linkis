package attestation

import (
	"bytes"
	"errors"
	"math/big"
)

// Seats publishes the layer one's seat set to AttestationVerifier, which from
// then on weighs only the stake those accounts hold. It is signed by the seats
// with their stake keys, like everything else they attest.
const (
	seatsDomainName    = "Linkis AttestationVerifier"
	seatsDomainVersion = "1"
	// MaxSeats is the most accounts the verifier accepts in one set.
	MaxSeats = 64
)

var seatsTypeHash = keccak([]byte("Seats(uint64 epoch,address[] accounts)"))

// SeatsDigest is the EIP-712 digest AttestationVerifier.seatsDigest computes.
// accounts must be distinct, non-zero and in increasing order, which is the
// order the contract requires.
func SeatsDigest(chainID uint64, verifier string, epoch uint64, accounts []string) ([]byte, error) {
	if chainID == 0 {
		return nil, errors.New("a seat set needs the asset layer's chain id")
	}
	if epoch == 0 {
		return nil, errors.New("seat set epochs start above zero")
	}
	contract, err := bytesN(verifier, 20)
	if err != nil || allZero(contract) {
		return nil, errors.New("invalid verifier address")
	}
	if len(accounts) == 0 || len(accounts) > MaxSeats {
		return nil, errors.New("a seat set holds between one and 64 accounts")
	}
	packed := make([]byte, 0, 32*len(accounts))
	var previous []byte
	for _, account := range accounts {
		holder, err := bytesN(account, 20)
		if err != nil || allZero(holder) {
			return nil, errors.New("invalid seat account")
		}
		if previous != nil && bytes.Compare(holder, previous) <= 0 {
			return nil, errors.New("seat accounts must be strictly increasing")
		}
		previous = holder
		word := make([]byte, 32)
		copy(word[12:], holder)
		packed = append(packed, word...)
	}

	encoded := make([]byte, 32*3)
	copy(encoded[0:32], seatsTypeHash)
	putUint(encoded[32:64], new(big.Int).SetUint64(epoch))
	copy(encoded[64:96], keccak(packed))
	structHash := keccak(encoded)

	domain := make([]byte, 32*5)
	copy(domain[0:32], domainTypeHash)
	copy(domain[32:64], keccak([]byte(seatsDomainName)))
	copy(domain[64:96], keccak([]byte(seatsDomainVersion)))
	putUint(domain[96:128], new(big.Int).SetUint64(chainID))
	copy(domain[128+12:160], contract)
	domainSeparator := keccak(domain)
	return keccak(append(append([]byte{0x19, 0x01}, domainSeparator...), structHash...)), nil
}
