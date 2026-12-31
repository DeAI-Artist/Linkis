package attestation

import (
	"errors"
	"math/big"
	"strings"
	"time"

	"github.com/P-HOW/linkis/internal/rewardepoch"
	secpECDSA "github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
)

const (
	rewardRootDomainName    = "Linkis RewardRootManager"
	rewardRootDomainVersion = "1"
)

var rewardRootTypeHash = keccak([]byte("RewardRoot(uint256 protocolVersion,uint256 sourceNetworkId,uint256 epochId,uint64 epochStart,uint64 epochEnd,bytes32 batchId,bytes32 root,uint256 nonce,uint256 destinationChainId,address destinationContract,uint256 expiry)"))

// RewardRootMessage is the complete EIP-712 authorization submitted to the
// RewardRootManager. The relayer is free to transport it, but every field is
// checked and signed independently by the Coordinator quorum.
type RewardRootMessage struct {
	ProtocolVersion     string    `json:"protocol_version"`
	SourceNetworkID     uint64    `json:"source_network_id"`
	EpochID             uint64    `json:"epoch_id"`
	EpochStart          uint64    `json:"epoch_start"`
	EpochEnd            uint64    `json:"epoch_end"`
	BatchID             string    `json:"batch_id"`
	Root                string    `json:"root"`
	Nonce               uint64    `json:"nonce"`
	DestinationChainID  uint64    `json:"destination_chain_id"`
	DestinationContract string    `json:"destination_contract"`
	Expiry              time.Time `json:"expiry"`
}

// NewRewardRootMessage derives every authorization field except expiry from
// the L1-finalized epoch. A reward epoch is one EVM batch and therefore all of
// its leaves must share the same domain, time range, and batch ID.
func NewRewardRootMessage(epoch rewardepoch.Epoch, expiry time.Time) (RewardRootMessage, error) {
	if !epoch.Finalized || epoch.ID == 0 || len(epoch.Entries) == 0 || expiry.IsZero() || expiry.Unix() <= 0 {
		return RewardRootMessage{}, errors.New("finalized reward epoch and expiry required")
	}
	first := epoch.Entries[0]
	message := RewardRootMessage{
		ProtocolVersion:     "1",
		SourceNetworkID:     first.Network,
		EpochID:             epoch.ID,
		EpochStart:          first.EpochStart,
		EpochEnd:            first.EpochEnd,
		BatchID:             first.BatchID,
		Root:                epoch.Root,
		Nonce:               epoch.ID,
		DestinationChainID:  first.ChainID,
		DestinationContract: first.RewardContract,
		Expiry:              expiry.UTC().Truncate(time.Second),
	}
	if _, err := RewardRootDigest(message); err != nil {
		return RewardRootMessage{}, err
	}
	for _, entry := range epoch.Entries[1:] {
		if entry.Network != first.Network || entry.ChainID != first.ChainID ||
			!strings.EqualFold(entry.RewardContract, first.RewardContract) ||
			entry.EpochStart != first.EpochStart || entry.EpochEnd != first.EpochEnd ||
			!strings.EqualFold(entry.BatchID, first.BatchID) {
			return RewardRootMessage{}, errors.New("reward epoch contains mixed EVM domains or batches")
		}
	}
	return message, nil
}

// ValidateRewardRootEpoch prevents a relayer from asking a Coordinator to
// sign a modified root, destination, nonce, epoch, or excessively long-lived
// authorization.
func ValidateRewardRootEpoch(message RewardRootMessage, epoch rewardepoch.Epoch, now time.Time, maxTTL time.Duration) error {
	if maxTTL <= 0 || !now.Before(message.Expiry) || message.Expiry.After(now.Add(maxTTL)) {
		return errors.New("reward-root expiry outside allowed window")
	}
	expected, err := NewRewardRootMessage(epoch, message.Expiry)
	if err != nil {
		return err
	}
	if message.ProtocolVersion != expected.ProtocolVersion || message.SourceNetworkID != expected.SourceNetworkID ||
		message.EpochID != expected.EpochID || message.EpochStart != expected.EpochStart ||
		message.EpochEnd != expected.EpochEnd || !strings.EqualFold(message.BatchID, expected.BatchID) ||
		!strings.EqualFold(message.Root, expected.Root) || message.Nonce != expected.Nonce ||
		message.DestinationChainID != expected.DestinationChainID ||
		!strings.EqualFold(message.DestinationContract, expected.DestinationContract) ||
		!message.Expiry.Equal(expected.Expiry) {
		return errors.New("reward-root attestation does not match finalized L1 epoch")
	}
	return nil
}

func (s *Signer) SignRewardRoot(message RewardRootMessage, now time.Time) ([]byte, error) {
	if now.IsZero() || !now.Before(message.Expiry) {
		return nil, errors.New("reward-root attestation expired")
	}
	digest, err := RewardRootDigest(message)
	if err != nil {
		return nil, err
	}
	compact := secpECDSA.SignCompact(s.private, digest, false)
	signature := make([]byte, 65)
	copy(signature[:64], compact[1:])
	signature[64] = compact[0]
	return signature, nil
}

func RecoverRewardRoot(message RewardRootMessage, signature []byte) (string, error) {
	if !validEthereumSignature(signature) {
		return "", errors.New("invalid Ethereum signature")
	}
	digest, err := RewardRootDigest(message)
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

func RewardRootDigest(message RewardRootMessage) ([]byte, error) {
	protocolVersion, err := decimal(message.ProtocolVersion)
	if err != nil || protocolVersion.Cmp(big.NewInt(1)) != 0 {
		return nil, errors.New("invalid reward-root protocol version")
	}
	if message.SourceNetworkID == 0 || message.EpochID == 0 || message.EpochEnd <= message.EpochStart ||
		message.Nonce == 0 || message.DestinationChainID == 0 || message.Expiry.IsZero() ||
		message.Expiry.Unix() <= 0 {
		return nil, errors.New("invalid reward-root domain fields")
	}
	batchID, err := bytesN(message.BatchID, 32)
	if err != nil || allZero(batchID) {
		return nil, errors.New("invalid reward batch ID")
	}
	root, err := bytesN(message.Root, 32)
	if err != nil || allZero(root) {
		return nil, errors.New("invalid reward root")
	}
	contract, err := bytesN(message.DestinationContract, 20)
	if err != nil || allZero(contract) {
		return nil, errors.New("invalid reward contract")
	}

	encoded := make([]byte, 32*12)
	copy(encoded[0:32], rewardRootTypeHash)
	putUint(encoded[32:64], protocolVersion)
	putUint(encoded[64:96], new(big.Int).SetUint64(message.SourceNetworkID))
	putUint(encoded[96:128], new(big.Int).SetUint64(message.EpochID))
	putUint(encoded[128:160], new(big.Int).SetUint64(message.EpochStart))
	putUint(encoded[160:192], new(big.Int).SetUint64(message.EpochEnd))
	copy(encoded[192:224], batchID)
	copy(encoded[224:256], root)
	putUint(encoded[256:288], new(big.Int).SetUint64(message.Nonce))
	putUint(encoded[288:320], new(big.Int).SetUint64(message.DestinationChainID))
	copy(encoded[320+12:352], contract)
	putUint(encoded[352:384], big.NewInt(message.Expiry.Unix()))
	structHash := keccak(encoded)

	domain := make([]byte, 32*5)
	copy(domain[0:32], domainTypeHash)
	copy(domain[32:64], keccak([]byte(rewardRootDomainName)))
	copy(domain[64:96], keccak([]byte(rewardRootDomainVersion)))
	putUint(domain[96:128], new(big.Int).SetUint64(message.DestinationChainID))
	copy(domain[128+12:160], contract)
	domainSeparator := keccak(domain)
	return keccak(append(append([]byte{0x19, 0x01}, domainSeparator...), structHash...)), nil
}
