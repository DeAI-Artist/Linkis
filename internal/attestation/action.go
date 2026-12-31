package attestation

import (
	"errors"
	"math/big"
	"time"

	"github.com/P-HOW/linkis/internal/action"
	secpECDSA "github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
)

const (
	actionDomainName    = "Linkis ActionGateway"
	actionDomainVersion = "1"
)

// The type string is byte-identical to ACTION_TYPEHASH in
// contracts/contracts/ActionGateway.sol. Two implementations of the same
// encoding is the arrangement EIP-712 forces on anyone signing off-chain, and
// a space or a reordered field here produces a digest the gateway will not
// recognise while every Coordinator agrees on it.
var actionTypeHash = keccak([]byte("Action(uint256 protocolVersion,uint256 sourceNetworkId,uint256 sourceL1Height,bytes32 sourceAppHash,bytes32 actionId,bytes32 payloadHash,uint256 nonce,uint256 targetChainId,address targetContract,uint256 expiry)"))

// ActionDigest returns the EIP-712 digest a Coordinator signs to attest an
// action. The caller supplies the gateway address in the message because it is
// the domain's verifyingContract, not a struct field.
func ActionDigest(message action.Message) ([]byte, error) {
	if !message.Valid() {
		return nil, errors.New("invalid action message")
	}
	protocolVersion, err := decimal(message.ProtocolVersion)
	if err != nil || protocolVersion.Sign() <= 0 {
		return nil, errors.New("invalid protocol version")
	}
	appHash, err := bytesN(message.SourceAppHash, 32)
	if err != nil {
		return nil, errors.New("invalid source app hash")
	}
	actionID, err := bytesN(message.ActionID, 32)
	if err != nil {
		return nil, errors.New("invalid action ID")
	}
	payloadHash, err := bytesN(message.PayloadHash, 32)
	if err != nil {
		return nil, errors.New("invalid payload hash")
	}
	target, err := bytesN(message.TargetContract, 20)
	if err != nil {
		return nil, errors.New("invalid target contract")
	}
	gateway, err := bytesN(message.GatewayContract, 20)
	if err != nil {
		return nil, errors.New("invalid gateway contract")
	}

	// Ten fields plus the type hash. An address occupies a full word with its
	// twenty bytes right-aligned, which is what the +12 offsets are.
	encoded := make([]byte, 32*11)
	copy(encoded[0:32], actionTypeHash)
	putUint(encoded[32:64], protocolVersion)
	putUint(encoded[64:96], new(big.Int).SetUint64(message.SourceNetworkID))
	putUint(encoded[96:128], big.NewInt(message.SourceL1Height))
	copy(encoded[128:160], appHash)
	copy(encoded[160:192], actionID)
	copy(encoded[192:224], payloadHash)
	putUint(encoded[224:256], new(big.Int).SetUint64(message.Nonce))
	putUint(encoded[256:288], new(big.Int).SetUint64(message.TargetChainID))
	copy(encoded[288+12:320], target)
	putUint(encoded[320:352], big.NewInt(message.Expiry.Unix()))
	structHash := keccak(encoded)

	domain := make([]byte, 32*5)
	copy(domain[0:32], domainTypeHash)
	copy(domain[32:64], keccak([]byte(actionDomainName)))
	copy(domain[64:96], keccak([]byte(actionDomainVersion)))
	putUint(domain[96:128], new(big.Int).SetUint64(message.TargetChainID))
	copy(domain[128+12:160], gateway)
	domainSeparator := keccak(domain)
	return keccak(append(append([]byte{0x19, 0x01}, domainSeparator...), structHash...)), nil
}

// SignAction produces this Coordinator's share of the quorum. Signing an
// already-expired message is refused rather than allowed to fail later: the
// gateway would reject it, the quorum would never reach threshold, and nothing
// in the resulting state would say why.
func (s *Signer) SignAction(message action.Message, now time.Time) ([]byte, error) {
	if message.Expired(now) {
		return nil, errors.New("action expired")
	}
	digest, err := ActionDigest(message)
	if err != nil {
		return nil, err
	}
	compact := secpECDSA.SignCompact(s.private, digest, false)
	signature := make([]byte, 65)
	copy(signature[:64], compact[1:])
	signature[64] = compact[0]
	return signature, nil
}

// RecoverActionAddress returns the signer of an action attestation, so the
// chain can count votes by the same identity the gateway will recover.
func RecoverActionAddress(message action.Message, signature []byte) (string, error) {
	if !validEthereumSignature(signature) {
		return "", errors.New("invalid Ethereum signature")
	}
	digest, err := ActionDigest(message)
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
