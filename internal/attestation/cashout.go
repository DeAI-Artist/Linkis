package attestation

import (
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"time"

	"github.com/P-HOW/linkis/internal/cashout"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	secpECDSA "github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/sha3"
)

const (
	domainName    = "Linkis RewardVault"
	domainVersion = "1"
)

var (
	domainTypeHash  = keccak([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"))
	cashoutTypeHash = keccak([]byte("Cashout(uint256 protocolVersion,uint256 sourceNetworkId,uint256 sourceL1Height,bytes32 sourceAppHash,bytes32 cashoutId,address recipient,uint256 amount,uint256 nonce,uint256 destinationChainId,address destinationContract,uint256 expiry)"))
)

type Signer struct {
	private *secp256k1.PrivateKey
	address string
}

func NewSigner(privateKey []byte) (*Signer, error) {
	if len(privateKey) != 32 || allZero(privateKey) {
		return nil, errors.New("invalid secp256k1 private key")
	}
	key := secp256k1.PrivKeyFromBytes(privateKey)
	return &Signer{private: key, address: Address(key.PubKey())}, nil
}

func (s *Signer) Address() string { return s.address }

func (s *Signer) SignCashout(message cashout.Message, now time.Time) ([]byte, error) {
	if now.IsZero() || !now.Before(message.Expiry) {
		return nil, errors.New("cashout expired")
	}
	digest, err := CashoutDigest(message)
	if err != nil {
		return nil, err
	}
	compact := secpECDSA.SignCompact(s.private, digest, false)
	signature := make([]byte, 65)
	copy(signature[:64], compact[1:])
	signature[64] = compact[0]
	return signature, nil
}

func RecoverAddress(message cashout.Message, signature []byte) (string, error) {
	if !validEthereumSignature(signature) {
		return "", errors.New("invalid Ethereum signature")
	}
	digest, err := CashoutDigest(message)
	if err != nil {
		return "", err
	}
	compact := make([]byte, 65)
	compact[0] = signature[64]
	copy(compact[1:], signature[:64])
	publicKey, _, err := secpECDSA.RecoverCompact(compact, digest)
	if err != nil {
		return "", err
	}
	return Address(publicKey), nil
}

func Address(publicKey *secp256k1.PublicKey) string {
	serialized := publicKey.SerializeUncompressed()
	hash := keccak(serialized[1:])
	return "0x" + hex.EncodeToString(hash[12:])
}

func CashoutDigest(message cashout.Message) ([]byte, error) {
	protocolVersion, err := decimal(message.ProtocolVersion)
	if err != nil || protocolVersion.Sign() <= 0 {
		return nil, errors.New("invalid protocol version")
	}
	if message.SourceL1Height <= 0 || message.SourceNetworkID == 0 || message.DestinationChainID == 0 || message.Nonce == 0 || message.Expiry.IsZero() {
		return nil, errors.New("invalid cashout domain fields")
	}
	amount, err := decimal(message.Amount)
	if err != nil || amount.Sign() <= 0 {
		return nil, errors.New("invalid cashout amount")
	}
	appHash, err := bytesN(message.SourceAppHash, 32)
	if err != nil {
		return nil, errors.New("invalid source app hash")
	}
	cashoutID, err := bytesN(message.CashoutID, 32)
	if err != nil {
		return nil, errors.New("invalid cashout ID")
	}
	recipient, err := bytesN(message.Recipient, 20)
	if err != nil {
		return nil, errors.New("invalid recipient")
	}
	contract, err := bytesN(message.DestinationContract, 20)
	if err != nil {
		return nil, errors.New("invalid destination contract")
	}

	encoded := make([]byte, 32*12)
	copy(encoded[0:32], cashoutTypeHash)
	putUint(encoded[32:64], protocolVersion)
	putUint(encoded[64:96], new(big.Int).SetUint64(message.SourceNetworkID))
	putUint(encoded[96:128], big.NewInt(message.SourceL1Height))
	copy(encoded[128:160], appHash)
	copy(encoded[160:192], cashoutID)
	copy(encoded[192+12:224], recipient)
	putUint(encoded[224:256], amount)
	putUint(encoded[256:288], new(big.Int).SetUint64(message.Nonce))
	putUint(encoded[288:320], new(big.Int).SetUint64(message.DestinationChainID))
	copy(encoded[320+12:352], contract)
	putUint(encoded[352:384], big.NewInt(message.Expiry.Unix()))
	structHash := keccak(encoded)

	domain := make([]byte, 32*5)
	copy(domain[0:32], domainTypeHash)
	copy(domain[32:64], keccak([]byte(domainName)))
	copy(domain[64:96], keccak([]byte(domainVersion)))
	putUint(domain[96:128], new(big.Int).SetUint64(message.DestinationChainID))
	copy(domain[128+12:160], contract)
	domainSeparator := keccak(domain)
	return keccak(append(append([]byte{0x19, 0x01}, domainSeparator...), structHash...)), nil
}

func decimal(value string) (*big.Int, error) {
	n, ok := new(big.Int).SetString(value, 10)
	if !ok || n.Sign() < 0 || n.BitLen() > 256 {
		return nil, errors.New("invalid uint256")
	}
	return n, nil
}

func bytesN(value string, size int) ([]byte, error) {
	raw, err := hex.DecodeString(strings.TrimPrefix(value, "0x"))
	if err != nil || len(raw) != size {
		return nil, errors.New("invalid fixed bytes")
	}
	return raw, nil
}

func putUint(slot []byte, value *big.Int) {
	raw := value.Bytes()
	copy(slot[len(slot)-len(raw):], raw)
}

func keccak(value []byte) []byte {
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write(value)
	return h.Sum(nil)
}

func allZero(value []byte) bool {
	for _, b := range value {
		if b != 0 {
			return false
		}
	}
	return true
}

func validEthereumSignature(signature []byte) bool {
	if len(signature) != 65 || (signature[64] != 27 && signature[64] != 28) {
		return false
	}
	r := new(big.Int).SetBytes(signature[:32])
	s := new(big.Int).SetBytes(signature[32:64])
	order := secp256k1.S256().N
	halfOrder := new(big.Int).Rsh(new(big.Int).Set(order), 1)
	return r.Sign() > 0 && r.Cmp(order) < 0 && s.Sign() > 0 && s.Cmp(halfOrder) <= 0
}
