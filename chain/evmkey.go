package chain

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strconv"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	secpecdsa "github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/sha3"
)

// EVMSignatureSize is the [R || S || V] layout Ethereum tooling produces.
const EVMSignatureSize = 65

// Keccak256 is the asset layer's hash. It appears here only where this chain
// has to speak to an EVM chain or an EVM wallet; the chain's own hashing is
// SHA-256 throughout.
func Keccak256(parts ...[]byte) []byte {
	digest := sha3.NewLegacyKeccak256()
	for _, part := range parts {
		_, _ = digest.Write(part)
	}
	return digest.Sum(nil)
}

// PersonalDigest applies EIP-191 personal_sign framing.
//
// Using the standard framing means a stake holder can produce a seat binding
// with any ordinary wallet — MetaMask, a hardware key, cast — instead of a
// bespoke tool. There is nothing to install in order to claim a seat.
func PersonalDigest(message []byte) []byte {
	prefix := "\x19Ethereum Signed Message:\n" + strconv.Itoa(len(message))
	return Keccak256([]byte(prefix), message)
}

// SeatBindingMessage is what a stake account signs to let a consensus key draw
// voting power from its balance.
//
// Without this, a seat could name any address it liked and vote with someone
// else's stake. The chain id is inside the message so a binding signed for one
// chain cannot be replayed on another.
func SeatBindingMessage(chainID string, pubkey string, l2Address string) []byte {
	return []byte("linkis-seat-binding\nchain:" + chainID + "\nkey:" + pubkey + "\nstake:" + l2Address)
}

// RecoverEVMAddress recovers the signer of a digest from an Ethereum-style
// signature, refusing the non-canonical forms that would let one signature be
// reshaped into another that verifies just as well.
func RecoverEVMAddress(digest []byte, signature []byte) (string, error) {
	if len(digest) != 32 {
		return "", errors.New("digest must be 32 bytes")
	}
	if len(signature) != EVMSignatureSize {
		return "", fmt.Errorf("signature must be %d bytes, got %d", EVMSignatureSize, len(signature))
	}
	recovery := signature[64]
	switch recovery {
	case 0, 1:
		// Some libraries emit the bare recovery id.
	case 27, 28:
		recovery -= 27
	default:
		return "", errors.New("signature recovery byte is not 0, 1, 27 or 28")
	}
	order := secp256k1.S256().N
	half := new(big.Int).Rsh(new(big.Int).Set(order), 1)
	r := new(big.Int).SetBytes(signature[:32])
	s := new(big.Int).SetBytes(signature[32:64])
	if r.Sign() <= 0 || r.Cmp(order) >= 0 {
		return "", errors.New("signature r is out of range")
	}
	// A high S is the other half of a malleable pair: it verifies, but it is a
	// second valid signature over the same message. Consensus deduplicates by
	// bytes, so accepting both would let one approval be counted twice.
	if s.Sign() <= 0 || s.Cmp(half) > 0 {
		return "", errors.New("signature s is out of range or not canonical")
	}
	compact := make([]byte, EVMSignatureSize)
	compact[0] = 27 + recovery
	copy(compact[1:33], signature[:32])
	copy(compact[33:], signature[32:64])
	public, _, err := secpecdsa.RecoverCompact(compact, digest)
	if err != nil {
		return "", fmt.Errorf("recovering signer: %w", err)
	}
	return EVMAddressOfPublicKey(public), nil
}

// EVMAddressOfPublicKey derives the 20-byte address of a secp256k1 key.
func EVMAddressOfPublicKey(public *secp256k1.PublicKey) string {
	serialized := public.SerializeUncompressed()
	return "0x" + hex.EncodeToString(Keccak256(serialized[1:])[12:])
}

// SignEVMDigest produces an Ethereum-style signature, normalised to low S so
// that the same key over the same digest always yields the same bytes.
func SignEVMDigest(digest []byte, privateKey []byte) ([]byte, error) {
	if len(digest) != 32 {
		return nil, errors.New("digest must be 32 bytes")
	}
	key, err := evmPrivateKey(privateKey)
	if err != nil {
		return nil, err
	}
	compact := secpecdsa.SignCompact(key, digest, false)
	if len(compact) != EVMSignatureSize {
		return nil, fmt.Errorf("signer produced %d bytes, want %d", len(compact), EVMSignatureSize)
	}
	// SignCompact lays out [recovery+27 || R || S]; Ethereum wants R || S || V.
	//
	// V is written as 27 or 28, not as the bare recovery id. That is not a
	// matter of taste: the asset layer's verifier recovers the signer with
	// OpenZeppelin's ECDSA, which reads the last byte as V and treats
	// anything but 27 or 28 as an invalid signature. A chain that signs with
	// a bare 0 or 1 produces attestations the paying contract can never
	// verify -- the signature is good, the encoding is unreadable, and the
	// symptom is a quorum that forms here and reverts there. Recovery accepts
	// either form, because other libraries do emit the bare id, but what this
	// chain stores and hands across is the form the contract can read.
	signature := make([]byte, EVMSignatureSize)
	copy(signature[:32], compact[1:33])
	copy(signature[32:64], compact[33:])
	signature[64] = compact[0]
	return signature, nil
}

// EVMAddressOf derives the address a private key controls.
func EVMAddressOf(privateKey []byte) (string, error) {
	key, err := evmPrivateKey(privateKey)
	if err != nil {
		return "", err
	}
	return EVMAddressOfPublicKey(key.PubKey()), nil
}

func evmPrivateKey(raw []byte) (*secp256k1.PrivateKey, error) {
	if len(raw) != 32 {
		return nil, errors.New("private key must be 32 bytes")
	}
	var nonzero byte
	for _, b := range raw {
		nonzero |= b
	}
	if nonzero == 0 {
		return nil, errors.New("private key must not be zero")
	}
	return secp256k1.PrivKeyFromBytes(raw), nil
}
