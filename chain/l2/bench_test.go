package l2

import (
	"testing"
)

// BenchmarkDecodeStakeLog is the per-log cost of the link between the two
// chains. Every seat decodes every log in the anchored range for itself before
// it will vote for the block that carries them, so this runs once per log per
// node rather than once per log.
func BenchmarkDecodeStakeLog(b *testing.B) {
	staked, known := Topic(Staked)
	if !known {
		b.Fatal("the Staked topic is not known to this package")
	}
	log := RawLog{
		Address:     vault,
		Topics:      []string{staked, topicAddress(account)},
		Data:        data(word("300000000000000000000"), word("30"), word("1797096167")),
		BlockNumber: "0x96d1f6",
		BlockHash:   blockHash,
		TxHash:      txHash,
		LogIndex:    "0x4",
	}
	for index := 0; index < b.N; index++ {
		event, err := Decode(log)
		if err != nil {
			b.Fatalf("decoding a log: %v", err)
		}
		if event.Kind != Staked {
			b.Fatalf("decoded a %s", event.Kind)
		}
	}
}

// BenchmarkTopicsForFilter measures building the server-side log filter, which
// is what keeps a node from pulling every event the contract has ever emitted.
func BenchmarkTopicsForFilter(b *testing.B) {
	for index := 0; index < b.N; index++ {
		if topics := Topics(); len(topics) == 0 {
			b.Fatal("no topics to filter on")
		}
	}
}
