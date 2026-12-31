// Package l2 reads the asset-layer facts the chain needs from an EVM chain.
//
// It decodes exactly four StakeVault events and nothing else. The chain's
// voting power is a function of staked balance, so those four are the whole of
// what consensus has to agree about the other chain; every other log on it is
// none of this chain's business. Ingesting more than that is what lets one
// unrelated event the state machine cannot accept stall the whole pipeline.
package l2

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"golang.org/x/crypto/sha3"
)

// Kind is one StakeVault event.
type Kind string

const (
	Staked           Kind = "STAKED"
	StakeIncreased   Kind = "STAKE_INCREASED"
	Unstaked         Kind = "UNSTAKED"
	BandwidthChanged Kind = "BANDWIDTH_CHANGED"
)

// signatures are hashed at init rather than pasted as literals, so a topic can
// never drift from the event it claims to be.
var signatures = map[Kind]string{
	Staked:           "Staked(address,uint256,uint256,uint256)",
	StakeIncreased:   "StakeIncreased(address,uint256,uint256,uint256)",
	Unstaked:         "Unstaked(address,uint256,uint256,uint256)",
	BandwidthChanged: "BandwidthChanged(address,uint256,uint256)",
}

var (
	topicToKind = map[string]Kind{}
	kindToTopic = map[Kind]string{}
)

func init() {
	for kind, signature := range signatures {
		topic := keccak256([]byte(signature))
		encoded := "0x" + hex.EncodeToString(topic)
		topicToKind[encoded] = kind
		kindToTopic[kind] = encoded
	}
}

func keccak256(data []byte) []byte {
	digest := sha3.NewLegacyKeccak256()
	digest.Write(data)
	return digest.Sum(nil)
}

// Topic reports the topic0 an event kind is published under.
func Topic(kind Kind) (string, bool) {
	topic, ok := kindToTopic[kind]
	return topic, ok
}

// Topics reports every topic0 this package decodes, for an eth_getLogs filter.
// Filtering server-side means an unrelated event is never fetched, let alone
// offered to the state machine.
func Topics() []string {
	topics := make([]string, 0, len(kindToTopic))
	for _, kind := range []Kind{Staked, StakeIncreased, Unstaked, BandwidthChanged} {
		topics = append(topics, kindToTopic[kind])
	}
	return topics
}

// Event is one decoded StakeVault log, in the canonical form the chain hashes.
//
// Amounts are decimal strings because a stake can exceed 64 bits and consensus
// compares bytes, not big.Int values. Bandwidth figures are uint64 because the
// contract derives them by dividing the amount by a whole-token unit.
type Event struct {
	Kind        Kind   `json:"kind"`
	Contract    string `json:"contract"`
	Account     string `json:"account"`
	Amount      string `json:"amount"`
	Bandwidth   uint64 `json:"bandwidth"`
	Available   uint64 `json:"available"`
	Reserved    uint64 `json:"reserved"`
	UnlockAt    uint64 `json:"unlock_at"`
	BlockNumber uint64 `json:"block_number"`
	BlockHash   string `json:"block_hash"`
	TxHash      string `json:"tx_hash"`
	LogIndex    uint64 `json:"log_index"`
}

// Position orders two events the way the source chain does.
func (e Event) Position() (uint64, uint64) { return e.BlockNumber, e.LogIndex }

// Before reports whether e sits strictly earlier in log order than other.
func (e Event) Before(other Event) bool {
	if e.BlockNumber != other.BlockNumber {
		return e.BlockNumber < other.BlockNumber
	}
	return e.LogIndex < other.LogIndex
}

// RawLog is the subset of an eth_getLogs entry this package reads.
type RawLog struct {
	Address     string   `json:"address"`
	Topics      []string `json:"topics"`
	Data        string   `json:"data"`
	BlockNumber string   `json:"blockNumber"`
	BlockHash   string   `json:"blockHash"`
	TxHash      string   `json:"transactionHash"`
	LogIndex    string   `json:"logIndex"`
	Removed     bool     `json:"removed"`
}

var errUnsupportedTopic = errors.New("log topic is not a StakeVault stake event")

// ErrUnsupportedTopic marks a log this package deliberately does not decode.
func ErrUnsupportedTopic() error { return errUnsupportedTopic }

// Decode converts one raw log into an Event.
//
// A log that is not one of the four kinds returns errUnsupportedTopic, which
// the caller treats as "not mine" rather than as a failure: the chain agrees
// about stake, and a contract is free to emit anything else.
func Decode(raw RawLog) (Event, error) {
	if raw.Removed {
		return Event{}, errors.New("removed log cannot be anchored")
	}
	if len(raw.Topics) != 2 {
		return Event{}, errUnsupportedTopic
	}
	kind, ok := topicToKind[strings.ToLower(raw.Topics[0])]
	if !ok {
		return Event{}, errUnsupportedTopic
	}
	account, err := addressFromTopic(raw.Topics[1])
	if err != nil {
		return Event{}, err
	}
	words, err := dataWords(raw.Data)
	if err != nil {
		return Event{}, err
	}
	blockNumber, err := quantity(raw.BlockNumber)
	if err != nil {
		return Event{}, fmt.Errorf("log block number: %w", err)
	}
	logIndex, err := quantity(raw.LogIndex)
	if err != nil {
		return Event{}, fmt.Errorf("log index: %w", err)
	}
	contract, err := address(raw.Address)
	if err != nil {
		return Event{}, fmt.Errorf("log address: %w", err)
	}
	blockHash, err := hash32(raw.BlockHash)
	if err != nil {
		return Event{}, fmt.Errorf("log block hash: %w", err)
	}
	txHash, err := hash32(raw.TxHash)
	if err != nil {
		return Event{}, fmt.Errorf("log transaction hash: %w", err)
	}
	event := Event{
		Kind: kind, Contract: contract, Account: account,
		BlockNumber: blockNumber, BlockHash: blockHash, TxHash: txHash, LogIndex: logIndex,
	}
	switch kind {
	case BandwidthChanged:
		if len(words) != 2 {
			return Event{}, errors.New("BandwidthChanged carries two data words")
		}
		if event.Available, err = word64(words[0]); err != nil {
			return Event{}, fmt.Errorf("available bandwidth: %w", err)
		}
		if event.Reserved, err = word64(words[1]); err != nil {
			return Event{}, fmt.Errorf("reserved bandwidth: %w", err)
		}
		event.Amount = "0"
	default:
		if len(words) != 3 {
			return Event{}, fmt.Errorf("%s carries three data words", kind)
		}
		event.Amount = new(big.Int).SetBytes(words[0]).String()
		if event.Bandwidth, err = word64(words[1]); err != nil {
			return Event{}, fmt.Errorf("stake bandwidth: %w", err)
		}
		if event.UnlockAt, err = word64(words[2]); err != nil {
			return Event{}, fmt.Errorf("unlock time: %w", err)
		}
		if event.UnlockAt == 0 {
			return Event{}, errors.New("stake event must carry an unlock time")
		}
	}
	return event, nil
}

func addressFromTopic(topic string) (string, error) {
	raw, err := hexBytes(topic)
	if err != nil || len(raw) != 32 {
		return "", errors.New("indexed address topic must be 32 bytes")
	}
	for _, b := range raw[:12] {
		if b != 0 {
			return "", errors.New("indexed address topic is not left-padded")
		}
	}
	return "0x" + hex.EncodeToString(raw[12:]), nil
}

func address(value string) (string, error) {
	raw, err := hexBytes(value)
	if err != nil || len(raw) != 20 {
		return "", errors.New("EVM address must be 20 bytes")
	}
	return "0x" + hex.EncodeToString(raw), nil
}

func hash32(value string) (string, error) {
	raw, err := hexBytes(value)
	if err != nil || len(raw) != 32 {
		return "", errors.New("hash must be 32 bytes")
	}
	return "0x" + hex.EncodeToString(raw), nil
}

func dataWords(value string) ([][]byte, error) {
	raw, err := hexBytes(value)
	if err != nil {
		return nil, errors.New("log data must be hex")
	}
	if len(raw)%32 != 0 {
		return nil, errors.New("log data must be a whole number of 32-byte words")
	}
	words := make([][]byte, 0, len(raw)/32)
	for offset := 0; offset < len(raw); offset += 32 {
		words = append(words, raw[offset:offset+32])
	}
	return words, nil
}

// word64 refuses a value that does not fit, rather than truncating it. A
// bandwidth figure that large means the contract and this decoder disagree,
// and guessing would put a wrong number into consensus.
func word64(word []byte) (uint64, error) {
	value := new(big.Int).SetBytes(word)
	if !value.IsUint64() {
		return 0, errors.New("value exceeds 64 bits")
	}
	return value.Uint64(), nil
}

func quantity(value string) (uint64, error) {
	trimmed := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(value), "0X"), "0x")
	if trimmed == "" {
		return 0, errors.New("empty quantity")
	}
	parsed, ok := new(big.Int).SetString(trimmed, 16)
	if !ok || parsed.Sign() < 0 || !parsed.IsUint64() {
		return 0, errors.New("quantity must be a hex uint64")
	}
	return parsed.Uint64(), nil
}

func hexBytes(value string) ([]byte, error) {
	trimmed := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(value), "0X"), "0x")
	if trimmed == "" {
		return nil, nil
	}
	if len(trimmed)%2 != 0 {
		return nil, errors.New("hex value must have an even length")
	}
	return hex.DecodeString(strings.ToLower(trimmed))
}
