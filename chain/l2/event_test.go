package l2

import (
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"testing"
)

// word renders a decimal value as one ABI data word.
func word(decimal string) string {
	value, ok := new(big.Int).SetString(decimal, 10)
	if !ok {
		panic("bad decimal: " + decimal)
	}
	padded := make([]byte, 32)
	value.FillBytes(padded)
	return hex.EncodeToString(padded)
}

func data(words ...string) string {
	var builder strings.Builder
	builder.WriteString("0x")
	for _, w := range words {
		builder.WriteString(w)
	}
	return builder.String()
}

func topicAddress(addr string) string {
	return "0x000000000000000000000000" + strings.TrimPrefix(addr, "0x")
}

const (
	vault      = "0x9f1dB4D1Ba8A0e9c6C5b1c7A6Ea4B2bF9Fa3ff3c"
	account    = "0x767d9f7e8F6A4f7F6Cc3B1e54f2fF7bC1bD0a29b"
	blockHash  = "0x1100000000000000000000000000000000000000000000000000000000000000"
	txHash     = "0x2200000000000000000000000000000000000000000000000000000000000000"
	otherTopic = "0x1111111111111111111111111111111111111111111111111111111111111111"
)

// TestTopicsMatchDeployedContract pins the four topic0 values against what the
// live StakeVault actually emits. If a signature string here ever drifts from
// the deployed ABI, this fails rather than the chain quietly ingesting nothing.
func TestTopicsMatchDeployedContract(t *testing.T) {
	expected := map[Kind]string{
		Staked:           "0xb4caaf29",
		StakeIncreased:   "0xc6b4665c",
		Unstaked:         "0x204fccf0",
		BandwidthChanged: "0x0fd26b50",
	}
	for kind, prefix := range expected {
		topic, ok := Topic(kind)
		if !ok {
			t.Fatalf("%s has no topic", kind)
		}
		if !strings.HasPrefix(topic, prefix) {
			t.Fatalf("%s topic0 is %s, want prefix %s", kind, topic, prefix)
		}
	}
	if got := len(Topics()); got != 4 {
		t.Fatalf("Topics() returned %d entries, want 4", got)
	}
}

// TestDecodeRealStakedLog replays seat 0's genesis stake, as observed on the
// XRPL EVM testnet at block 9841756.
func TestDecodeRealStakedLog(t *testing.T) {
	staked, ok := Topic(Staked)
	if !ok {
		t.Fatal("no Staked topic")
	}
	event, err := Decode(RawLog{
		Address:     vault,
		Topics:      []string{staked, topicAddress(account)},
		Data:        data(word("300000000000000000000"), word("30"), word("1797096167")),
		BlockNumber: "0x962c5c",
		BlockHash:   blockHash,
		TxHash:      txHash,
		LogIndex:    "0x5",
	})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if event.Kind != Staked {
		t.Fatalf("kind = %s", event.Kind)
	}
	if event.Amount != "300000000000000000000" {
		t.Fatalf("amount = %s", event.Amount)
	}
	if event.Bandwidth != 30 {
		t.Fatalf("bandwidth = %d", event.Bandwidth)
	}
	if event.UnlockAt != 1797096167 {
		t.Fatalf("unlock_at = %d", event.UnlockAt)
	}
	if event.BlockNumber != 9841756 {
		t.Fatalf("block = %d", event.BlockNumber)
	}
	if event.LogIndex != 5 {
		t.Fatalf("log index = %d", event.LogIndex)
	}
	// Addresses are normalised to lowercase so consensus compares bytes, not
	// whatever casing an RPC endpoint happened to return.
	if event.Account != strings.ToLower(account) {
		t.Fatalf("account = %s", event.Account)
	}
	if event.Contract != strings.ToLower(vault) {
		t.Fatalf("contract = %s", event.Contract)
	}
}

// TestDecodeRealBandwidthChangedLog replays the companion log that lands in the
// same transaction as the stake.
func TestDecodeRealBandwidthChangedLog(t *testing.T) {
	changed, _ := Topic(BandwidthChanged)
	event, err := Decode(RawLog{
		Address:     vault,
		Topics:      []string{changed, topicAddress(account)},
		Data:        data(word("30"), word("0")),
		BlockNumber: "0x962c5c",
		BlockHash:   blockHash,
		TxHash:      txHash,
		LogIndex:    "0x6",
	})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if event.Available != 30 || event.Reserved != 0 {
		t.Fatalf("available/reserved = %d/%d", event.Available, event.Reserved)
	}
	if event.Amount != "0" {
		t.Fatalf("amount = %q, want \"0\"", event.Amount)
	}
	if event.UnlockAt != 0 {
		t.Fatalf("unlock_at = %d, want 0", event.UnlockAt)
	}
}

// TestDecodeRealStakeIncreasedLog replays the live +10 LINKIS top-up that moved
// seat 4's voting power without an operator step.
func TestDecodeRealStakeIncreasedLog(t *testing.T) {
	increased, _ := Topic(StakeIncreased)
	event, err := Decode(RawLog{
		Address:     vault,
		Topics:      []string{increased, topicAddress(account)},
		Data:        data(word("10000000000000000000"), word("1"), word("1797281633")),
		BlockNumber: "0x96a80b",
		BlockHash:   blockHash,
		TxHash:      txHash,
		LogIndex:    "0x1",
	})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if event.Kind != StakeIncreased {
		t.Fatalf("kind = %s", event.Kind)
	}
	if event.Amount != "10000000000000000000" || event.Bandwidth != 1 {
		t.Fatalf("amount/bandwidth = %s/%d", event.Amount, event.Bandwidth)
	}
	if event.BlockNumber != 9873419 {
		t.Fatalf("block = %d", event.BlockNumber)
	}
}

// TestUnsupportedTopicIsNotAFailure is the whole point of this package. The old
// pipeline treated a log it could not apply as an error and stalled forever on
// it; here anything outside the four stake events is simply not ours.
func TestUnsupportedTopicIsNotAFailure(t *testing.T) {
	_, err := Decode(RawLog{
		Address:     vault,
		Topics:      []string{otherTopic, topicAddress(account)},
		Data:        "0x",
		BlockNumber: "0x1",
		BlockHash:   blockHash,
		TxHash:      txHash,
		LogIndex:    "0x0",
	})
	if !errors.Is(err, ErrUnsupportedTopic()) {
		t.Fatalf("err = %v, want ErrUnsupportedTopic", err)
	}
}

func TestDecodeRejections(t *testing.T) {
	staked, _ := Topic(Staked)
	changed, _ := Topic(BandwidthChanged)
	base := func() RawLog {
		return RawLog{
			Address:     vault,
			Topics:      []string{staked, topicAddress(account)},
			Data:        data(word("1"), word("1"), word("2")),
			BlockNumber: "0x1",
			BlockHash:   blockHash,
			TxHash:      txHash,
			LogIndex:    "0x0",
		}
	}
	cases := []struct {
		name   string
		mutate func(*RawLog)
		// unsupported marks a log this package declines rather than rejects.
		unsupported bool
	}{
		{"reorged log", func(l *RawLog) { l.Removed = true }, false},
		{"anonymous event", func(l *RawLog) { l.Topics = []string{staked} }, true},
		{"extra indexed arg", func(l *RawLog) { l.Topics = append(l.Topics, otherTopic) }, true},
		{"account topic not left-padded", func(l *RawLog) {
			l.Topics[1] = "0x0000000000000000000000ff" + strings.TrimPrefix(account, "0x")
		}, false},
		{"short account topic", func(l *RawLog) { l.Topics[1] = account }, false},
		{"truncated data word", func(l *RawLog) { l.Data = l.Data[:len(l.Data)-2] }, false},
		{"wrong word count for stake", func(l *RawLog) { l.Data = data(word("1"), word("1")) }, false},
		{"wrong word count for bandwidth", func(l *RawLog) {
			l.Topics[0] = changed
			l.Data = data(word("1"), word("1"), word("1"))
		}, false},
		{"bandwidth over 64 bits", func(l *RawLog) {
			l.Data = data(word("1"), word("18446744073709551616"), word("2"))
		}, false},
		{"missing unlock time", func(l *RawLog) { l.Data = data(word("1"), word("1"), word("0")) }, false},
		{"unparsable block number", func(l *RawLog) { l.BlockNumber = "" }, false},
		{"short block hash", func(l *RawLog) { l.BlockHash = "0xdeadbeef" }, false},
		{"short contract address", func(l *RawLog) { l.Address = "0xdeadbeef" }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := base()
			tc.mutate(&raw)
			_, err := Decode(raw)
			if err == nil {
				t.Fatal("decode accepted a log it should not have")
			}
			if got := errors.Is(err, ErrUnsupportedTopic()); got != tc.unsupported {
				t.Fatalf("unsupported = %v, want %v (err: %v)", got, tc.unsupported, err)
			}
		})
	}
}

func TestBeforeOrdersByBlockThenLogIndex(t *testing.T) {
	a := Event{BlockNumber: 10, LogIndex: 5}
	b := Event{BlockNumber: 10, LogIndex: 6}
	c := Event{BlockNumber: 11, LogIndex: 0}
	if !a.Before(b) || !b.Before(c) || !a.Before(c) {
		t.Fatal("log order is wrong")
	}
	if b.Before(a) || c.Before(b) || a.Before(a) {
		t.Fatal("log order is not strict")
	}
}
