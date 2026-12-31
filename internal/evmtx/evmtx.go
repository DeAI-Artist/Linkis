// Package evmtx contains the small, audited EVM encoding surface used by the
// Linkis relayer. It deliberately supports only the two protocol calls and a
// legacy EIP-155 transaction, avoiding a broad ABI/runtime dependency.
package evmtx

import (
	"bytes"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"

	"github.com/P-HOW/linkis/internal/attestation"
	"github.com/P-HOW/linkis/internal/cashout"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	secpECDSA "github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/sha3"
)

const (
	cashoutSignature    = "execute((uint256,uint256,uint256,bytes32,bytes32,address,uint256,uint256,uint256,address,uint256),bytes[])"
	rewardRootSignature = "publish((uint256,uint256,uint256,uint64,uint64,bytes32,bytes32,uint256,uint256,address,uint256),bytes[])"
	epochSignature      = "publish((uint256,uint256,uint256,uint64,uint64,bytes32,bytes32,uint256,uint256,address,uint256),bytes[],bytes,(uint8,address,bytes)[])"
	freezeSignature     = "freeze(address,bytes32,bytes[])"
	seatsSignature      = "publishSeats(uint64,address[],bytes[])"
	penaltySignature    = "penalize((bytes32,uint64,uint256,address,uint16,bytes32),bytes[])"
	forfeitSignature    = "forfeit(address,uint256,bytes32,bytes[])"
)

// PublishSeats encodes AttestationVerifier.publishSeats(epoch, accounts,
// signatures): one static word and two dynamic arrays.
func PublishSeats(epoch uint64, accounts []string, signatures [][]byte) ([]byte, error) {
	if epoch == 0 || len(accounts) == 0 || len(signatures) == 0 {
		return nil, errors.New("a seat publication needs an epoch, accounts and signatures")
	}
	list := word(big.NewInt(int64(len(accounts))))
	for _, account := range accounts {
		holder, err := fixed(account, 20)
		if err != nil || allZero(holder) {
			return nil, errors.New("invalid seat account")
		}
		list = append(list, addressWord(holder)...)
	}
	signed, err := bytesArray(signatures)
	if err != nil {
		return nil, err
	}
	head := word(new(big.Int).SetUint64(epoch))
	head = append(head, word(big.NewInt(96))...)
	head = append(head, word(big.NewInt(int64(96+len(list))))...)
	out := append(selector(seatsSignature), head...)
	out = append(out, list...)
	return append(out, signed...), nil
}

// bytesArray encodes a bytes[] of Ethereum signatures as the tail of a call.
func bytesArray(signatures [][]byte) ([]byte, error) {
	tail := word(big.NewInt(int64(len(signatures))))
	offset := len(signatures) * 32
	data := []byte{}
	for _, signature := range signatures {
		if len(signature) != 65 || (signature[64] != 27 && signature[64] != 28) {
			return nil, errors.New("invalid Ethereum signature")
		}
		tail = append(tail, word(big.NewInt(int64(offset)))...)
		encoded := append(word(big.NewInt(int64(len(signature)))), signature...)
		encoded = append(encoded, make([]byte, (32-len(signature)%32)%32)...)
		data = append(data, encoded...)
		offset += len(encoded)
	}
	return append(tail, data...), nil
}

// FreezeStake encodes StakeVault.freeze(account, evidence, signatures). The two
// static arguments sit in the head exactly as a static tuple would, so the
// encoding is the one the other two calls use.
func FreezeStake(account string, evidence [32]byte, signatures [][]byte) ([]byte, error) {
	if len(signatures) == 0 {
		return nil, errors.New("no freeze signatures")
	}
	holder, err := fixed(account, 20)
	if err != nil || allZero(holder) {
		return nil, errors.New("invalid account to freeze")
	}
	if allZero(evidence[:]) {
		return nil, errors.New("a freeze must name its evidence")
	}
	return tupleWithSignatures(freezeSignature, [][]byte{addressWord(holder), append([]byte(nil), evidence[:]...)}, signatures)
}

// Penalize encodes ProviderRegistry.penalize(penalty, signatures).
func Penalize(penalty attestation.Penalty, signatures [][]byte) ([]byte, error) {
	if len(signatures) == 0 {
		return nil, errors.New("no penalty signatures")
	}
	claimant, err := fixed(penalty.Claimant, 20)
	if err != nil || allZero(claimant) {
		return nil, errors.New("invalid claimant of a penalty")
	}
	if penalty.Amount == nil || penalty.Amount.Sign() <= 0 || penalty.Amount.BitLen() > 256 {
		return nil, errors.New("invalid amount of a penalty")
	}
	return tupleWithSignatures(penaltySignature, [][]byte{
		append([]byte(nil), penalty.Provider[:]...), word(new(big.Int).SetUint64(penalty.Registration)), word(penalty.Amount),
		addressWord(claimant), word(big.NewInt(int64(penalty.RewardBps))), append([]byte(nil), penalty.Evidence[:]...),
	}, signatures)
}

// ForfeitDeposit encodes StakeVault.forfeit(account, amount, evidence,
// signatures).
func ForfeitDeposit(account string, amount *big.Int, evidence [32]byte, signatures [][]byte) ([]byte, error) {
	if len(signatures) == 0 {
		return nil, errors.New("no forfeit signatures")
	}
	holder, err := fixed(account, 20)
	if err != nil || allZero(holder) {
		return nil, errors.New("invalid account to forfeit from")
	}
	if amount == nil || amount.Sign() <= 0 || amount.BitLen() > 256 {
		return nil, errors.New("invalid amount of a forfeit")
	}
	return tupleWithSignatures(forfeitSignature, [][]byte{addressWord(holder), word(amount), append([]byte(nil), evidence[:]...)}, signatures)
}

// PublishRoot encodes the publish call of a RewardRootManager from before
// reward functions, which the coordinator's relayer still serves.
func PublishRoot(message attestation.RewardRootMessage, signatures [][]byte) ([]byte, error) {
	words, err := rewardRootWords(message, signatures)
	if err != nil {
		return nil, err
	}
	return tupleWithSignatures(rewardRootSignature, words, signatures)
}

// EpochClaim is one recipient's leaf in a reward epoch.
type EpochClaim struct {
	Kind      uint8
	Recipient string
	Facts     []byte
}

// PublishEpoch encodes RewardRootManager.publish(attestation, signatures,
// totals, claims): the attested root, what the epoch's work adds up to, and
// every leaf under the root in order, which is what it pays.
func PublishEpoch(message attestation.RewardRootMessage, signatures [][]byte, totals []byte, claims []EpochClaim) ([]byte, error) {
	words, err := rewardRootWords(message, signatures)
	if err != nil {
		return nil, err
	}
	if len(totals) == 0 || len(claims) == 0 {
		return nil, errors.New("an epoch is published with its totals and its claims")
	}
	signed, err := bytesArray(signatures)
	if err != nil {
		return nil, err
	}
	leaves, err := claimArray(claims)
	if err != nil {
		return nil, err
	}
	tails := [][]byte{signed, bytesTail(totals), leaves}
	at := (len(words) + len(tails)) * 32
	for _, tail := range tails {
		words = append(words, word(big.NewInt(int64(at))))
		at += len(tail)
	}
	return append(selector(epochSignature), bytes.Join(append(words, tails...), nil)...), nil
}

// claimArray encodes a (uint8,address,bytes)[] as the tail of a call.
func claimArray(claims []EpochClaim) ([]byte, error) {
	head := [][]byte{word(big.NewInt(int64(len(claims))))}
	var tails [][]byte
	at := len(claims) * 32
	for _, claim := range claims {
		recipient, err := fixed(claim.Recipient, 20)
		if err != nil || allZero(recipient) {
			return nil, errors.New("invalid reward recipient")
		}
		tail := bytes.Join([][]byte{word(big.NewInt(int64(claim.Kind))), addressWord(recipient), word(big.NewInt(3 * 32)), bytesTail(claim.Facts)}, nil)
		head, tails, at = append(head, word(big.NewInt(int64(at)))), append(tails, tail), at+len(tail)
	}
	return bytes.Join(append(head, tails...), nil), nil
}

// bytesTail encodes a bytes value: its length and its content, padded.
func bytesTail(value []byte) []byte {
	out := append(word(big.NewInt(int64(len(value)))), value...)
	return append(out, make([]byte, (32-len(value)%32)%32)...)
}

// rewardRootWords is the attestation as its static tuple is encoded.
func rewardRootWords(message attestation.RewardRootMessage, signatures [][]byte) ([][]byte, error) {
	// How much consent is enough is the verifier's question. It weighs the
	// stake behind each signer, so a count here could only contradict it: one
	// holder of two thirds of the stake decides alone, and five holders of a
	// tenth each decide with none. Refusing an empty set is all this layer can
	// say, because there is nothing in it to weigh.
	if len(signatures) == 0 {
		return nil, errors.New("no reward-root signatures")
	}
	if _, err := attestation.RewardRootDigest(message); err != nil {
		return nil, err
	}
	protocol, _ := uint256(message.ProtocolVersion)
	batchID, _ := fixed(message.BatchID, 32)
	root, _ := fixed(message.Root, 32)
	contract, _ := fixed(message.DestinationContract, 20)
	return [][]byte{
		word(protocol), word(new(big.Int).SetUint64(message.SourceNetworkID)), word(new(big.Int).SetUint64(message.EpochID)),
		word(new(big.Int).SetUint64(message.EpochStart)), word(new(big.Int).SetUint64(message.EpochEnd)), batchID, root,
		word(new(big.Int).SetUint64(message.Nonce)), word(new(big.Int).SetUint64(message.DestinationChainID)),
		addressWord(contract), word(big.NewInt(message.Expiry.Unix())),
	}, nil
}

func AddressUint256(signature, address string, value *big.Int) ([]byte, error) {
	rawAddress, err := fixed(address, 20)
	if err != nil || value == nil || value.Sign() < 0 || value.BitLen() > 256 || !validSignature(signature) {
		return nil, errors.New("invalid address/uint256 call")
	}
	out := append(selector(signature), addressWord(rawAddress)...)
	return append(out, word(value)...), nil
}

// Bytes32AddressUint256 encodes the deliberately small ABI surface used by
// BandwidthManager.reserve(bytes32,address,uint256).
func Bytes32AddressUint256(signature string, id [32]byte, address string, value *big.Int) ([]byte, error) {
	account, err := fixed(address, 20)
	if err != nil || !validSignature(signature) || value == nil || value.Sign() < 0 || value.BitLen() > 256 {
		return nil, errors.New("invalid bytes32/address/uint256 call")
	}
	out := append(selector(signature), id[:]...)
	out = append(out, addressWord(account)...)
	return append(out, word(value)...), nil
}

// Bytes32AddressAddressBytes32 encodes ProviderRegistry.register while keeping
// the relayer's ABI surface deliberately fixed-width and auditable.
func Bytes32AddressAddressBytes32(signature string, id [32]byte, operator, rewardAddress string, metadataHash [32]byte) ([]byte, error) {
	operatorRaw, operatorErr := fixed(operator, 20)
	rewardRaw, rewardErr := fixed(rewardAddress, 20)
	if operatorErr != nil || rewardErr != nil || !validSignature(signature) || allZero(id[:]) || allZero(operatorRaw) || allZero(rewardRaw) {
		return nil, errors.New("invalid bytes32/address/address/bytes32 call")
	}
	out := append(selector(signature), id[:]...)
	out = append(out, addressWord(operatorRaw)...)
	out = append(out, addressWord(rewardRaw)...)
	return append(out, metadataHash[:]...), nil
}

// DescribeProvider is ProviderRegistry.register, or without a bond
// ProviderRegistry.update, which takes the same description. The services go in
// increasing order.
func DescribeProvider(id [32]byte, rewardAddress string, serviceKey, metadataHash [32]byte, services [][32]byte, bond *big.Int) ([]byte, error) {
	reward, err := fixed(rewardAddress, 20)
	if err != nil || allZero(reward) || allZero(id[:]) || allZero(serviceKey[:]) || allZero(metadataHash[:]) || len(services) == 0 {
		return nil, errors.New("invalid provider description")
	}
	words := [][]byte{id[:], addressWord(reward), serviceKey[:], metadataHash[:], nil}
	signature := "update(bytes32,address,bytes32,bytes32,bytes32[])"
	if bond != nil {
		if bond.Sign() <= 0 || bond.BitLen() > 256 {
			return nil, errors.New("invalid provider bond")
		}
		words = append(words, word(bond))
		signature = "register(bytes32,address,bytes32,bytes32,bytes32[],uint256)"
	}
	words[4] = word(big.NewInt(int64(len(words) * 32)))
	words = append(words, word(big.NewInt(int64(len(services)))))
	for index := range services {
		words = append(words, services[index][:])
	}
	return append(selector(signature), bytes.Join(words, nil)...), nil
}

// Bytes32Argument encodes a single fixed bytes32 ABI argument.
func Bytes32Argument(signature string, value [32]byte) ([]byte, error) {
	if !validSignature(signature) {
		return nil, errors.New("invalid bytes32 call")
	}
	return append(selector(signature), value[:]...), nil
}

func Uint256Pair(signature string, first, second *big.Int) ([]byte, error) {
	if first == nil || second == nil || first.Sign() < 0 || second.Sign() < 0 || first.BitLen() > 256 || second.BitLen() > 256 || !validSignature(signature) {
		return nil, errors.New("invalid uint256 pair call")
	}
	out := append(selector(signature), word(first)...)
	return append(out, word(second)...), nil
}

// Uint256Argument encodes a single fixed-width uint256 ABI argument.
func Uint256Argument(signature string, value *big.Int) ([]byte, error) {
	if value == nil || value.Sign() < 0 || value.BitLen() > 256 || !validSignature(signature) {
		return nil, errors.New("invalid uint256 call")
	}
	return append(selector(signature), word(value)...), nil
}

func AddressArgument(signature, address string) ([]byte, error) {
	rawAddress, err := fixed(address, 20)
	if err != nil || !validSignature(signature) {
		return nil, errors.New("invalid address call")
	}
	return append(selector(signature), addressWord(rawAddress)...), nil
}

func ExecuteCashout(message cashout.Message, signatures [][]byte) ([]byte, error) {
	// The threshold belongs to the AttestationVerifier, which divides the
	// stake behind the signers by the stake in the vault. A count of four here
	// would refuse exactly the quorum this chain is built to produce: three
	// seats holding three quarters of the voting power.
	if len(signatures) == 0 {
		return nil, errors.New("no cashout signatures")
	}
	protocol, ok := uint256(message.ProtocolVersion)
	if !ok || protocol.Sign() <= 0 || message.SourceL1Height < 0 {
		return nil, errors.New("invalid cashout numeric field")
	}
	amount, ok := uint256(message.Amount)
	if !ok || amount.Sign() <= 0 {
		return nil, errors.New("invalid cashout amount")
	}
	appHash, err := fixed(message.SourceAppHash, 32)
	if err != nil {
		return nil, err
	}
	cashoutID, err := fixed(message.CashoutID, 32)
	if err != nil {
		return nil, err
	}
	recipient, err := fixed(message.Recipient, 20)
	if err != nil {
		return nil, err
	}
	contract, err := fixed(message.DestinationContract, 20)
	if err != nil {
		return nil, err
	}
	words := [][]byte{
		word(protocol), word(new(big.Int).SetUint64(message.SourceNetworkID)), word(big.NewInt(message.SourceL1Height)), appHash, cashoutID,
		addressWord(recipient), word(amount), word(new(big.Int).SetUint64(message.Nonce)), word(new(big.Int).SetUint64(message.DestinationChainID)), addressWord(contract), word(big.NewInt(message.Expiry.Unix())),
	}
	return tupleWithSignatures(cashoutSignature, words, signatures)
}

func tupleWithSignatures(callSignature string, words [][]byte, signatures [][]byte) ([]byte, error) {
	head := make([]byte, 0, (len(words)+1)*32)
	for _, value := range words {
		if len(value) != 32 {
			return nil, errors.New("invalid ABI tuple word")
		}
		head = append(head, value...)
	}
	head = append(head, word(big.NewInt(int64((len(words)+1)*32)))...)
	tail := word(big.NewInt(int64(len(signatures))))
	offset := len(signatures) * 32
	data := []byte{}
	for _, signature := range signatures {
		if len(signature) != 65 || (signature[64] != 27 && signature[64] != 28) {
			return nil, errors.New("invalid Ethereum signature")
		}
		tail = append(tail, word(big.NewInt(int64(offset)))...)
		encoded := append(word(big.NewInt(int64(len(signature)))), signature...)
		encoded = append(encoded, make([]byte, (32-len(signature)%32)%32)...)
		data = append(data, encoded...)
		offset += len(encoded)
	}
	tail = append(tail, data...)
	out := append(selector(callSignature), head...)
	return append(out, tail...), nil
}

type LegacyTransaction struct {
	Nonce, GasPrice, GasLimit, ChainID uint64
	To                                 string
	Data                               []byte
}

func SignLegacy(transaction LegacyTransaction, privateKey []byte) ([]byte, string, error) {
	to, err := fixed(transaction.To, 20)
	if err != nil || transaction.GasLimit == 0 || transaction.ChainID == 0 || len(privateKey) != 32 || allZero(privateKey) {
		return nil, "", errors.New("invalid legacy transaction")
	}
	unsigned := rlpList(
		rlpUint(transaction.Nonce), rlpUint(transaction.GasPrice), rlpUint(transaction.GasLimit), rlpBytes(to), rlpBytes(nil), rlpBytes(transaction.Data), rlpUint(transaction.ChainID), rlpBytes(nil), rlpBytes(nil),
	)
	digest := keccak(unsigned)
	key := secp256k1.PrivKeyFromBytes(privateKey)
	compact := secpECDSA.SignCompact(key, digest, false)
	recovery := uint64(compact[0] - 27)
	v := transaction.ChainID*2 + 35 + recovery
	raw := rlpList(
		rlpUint(transaction.Nonce), rlpUint(transaction.GasPrice), rlpUint(transaction.GasLimit), rlpBytes(to), rlpBytes(nil), rlpBytes(transaction.Data), rlpUint(v), rlpBytes(trimZeroes(compact[1:33])), rlpBytes(trimZeroes(compact[33:65])),
	)
	return raw, "0x" + hex.EncodeToString(keccak(raw)), nil
}

func Address(privateKey []byte) (string, error) {
	if len(privateKey) != 32 || allZero(privateKey) {
		return "", errors.New("invalid private key")
	}
	return attestation.Address(secp256k1.PrivKeyFromBytes(privateKey).PubKey()), nil
}

// Selector is a call with no arguments.
func Selector(signature string) []byte { return selector(signature) }

// AddressPair encodes two addresses.
func AddressPair(signature, first, second string) ([]byte, error) {
	one, firstErr := fixed(first, 20)
	two, secondErr := fixed(second, 20)
	if firstErr != nil || secondErr != nil || !validSignature(signature) {
		return nil, errors.New("invalid address/address call")
	}
	return append(append(selector(signature), addressWord(one)...), addressWord(two)...), nil
}

func selector(signature string) []byte { return keccak([]byte(signature))[:4] }
func validSignature(value string) bool {
	return value != "" && strings.Contains(value, "(") && strings.HasSuffix(value, ")") && !strings.ContainsAny(value, " \t\r\n")
}
func uint256(value string) (*big.Int, bool) {
	n, ok := new(big.Int).SetString(value, 10)
	return n, ok && n.Sign() >= 0 && n.BitLen() <= 256
}
func word(value *big.Int) []byte {
	out := make([]byte, 32)
	if value != nil {
		raw := value.Bytes()
		copy(out[32-len(raw):], raw)
	}
	return out
}
func addressWord(value []byte) []byte { out := make([]byte, 32); copy(out[12:], value); return out }
func fixed(value string, size int) ([]byte, error) {
	raw, err := hex.DecodeString(strings.TrimPrefix(value, "0x"))
	if err != nil || len(raw) != size {
		return nil, errors.New("invalid fixed-width hexadecimal value")
	}
	return raw, nil
}
func keccak(raw []byte) []byte {
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write(raw)
	return h.Sum(nil)
}
func allZero(raw []byte) bool {
	for _, value := range raw {
		if value != 0 {
			return false
		}
	}
	return true
}
func trimZeroes(raw []byte) []byte {
	for len(raw) > 0 && raw[0] == 0 {
		raw = raw[1:]
	}
	return raw
}

func rlpUint(value uint64) []byte {
	if value == 0 {
		return rlpBytes(nil)
	}
	return rlpBytes(new(big.Int).SetUint64(value).Bytes())
}
func rlpBytes(raw []byte) []byte {
	if len(raw) == 1 && raw[0] < 0x80 {
		return append([]byte(nil), raw...)
	}
	if len(raw) <= 55 {
		return append([]byte{byte(0x80 + len(raw))}, raw...)
	}
	length := new(big.Int).SetInt64(int64(len(raw))).Bytes()
	out := append([]byte{byte(0xb7 + len(length))}, length...)
	return append(out, raw...)
}
func rlpList(values ...[]byte) []byte {
	payload := []byte{}
	for _, value := range values {
		payload = append(payload, value...)
	}
	if len(payload) <= 55 {
		return append([]byte{byte(0xc0 + len(payload))}, payload...)
	}
	length := new(big.Int).SetInt64(int64(len(payload))).Bytes()
	out := append([]byte{byte(0xf7 + len(length))}, length...)
	return append(out, payload...)
}
