package evmtx

import (
	"bytes"
	"encoding/hex"
	"testing"
)

func TestDecodeLegacyFeeFieldsBindsSignedGasPriceAndLimit(t *testing.T) {
	raw, _, err := SignLegacy(LegacyTransaction{
		Nonce: 7, GasPrice: 4_200_000_000, GasLimit: 900_000, ChainID: 31337, To: message().DestinationContract, Data: []byte{1, 2, 3},
	}, bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	encoded := "0x" + hex.EncodeToString(raw)
	fee, err := DecodeLegacyFeeFields(encoded)
	if err != nil || fee.GasPrice != 4_200_000_000 || fee.GasLimit != 900_000 {
		t.Fatalf("fee=%+v err=%v", fee, err)
	}

	mutated := append([]byte(nil), raw...)
	// SignLegacy emits a 32-byte canonical s value as the final RLP field.
	// Zeroing it preserves the surrounding RLP while making the signature
	// cryptographically invalid (an arbitrary bit flip can simply recover a
	// different, still-valid signer).
	for index := len(mutated) - 32; index < len(mutated); index++ {
		mutated[index] = 0
	}
	if _, err := DecodeLegacyFeeFields("0x" + hex.EncodeToString(mutated)); err == nil {
		t.Fatal("fee decoder accepted bytes with a mutated signature")
	}
}

func TestDecodeLegacyFeeFieldsRejectsTypedAndMalformedTransactions(t *testing.T) {
	for _, encoded := range []string{"", "0x", "0x02c0", "0xc0"} {
		if _, err := DecodeLegacyFeeFields(encoded); err == nil {
			t.Fatalf("fee decoder accepted %q", encoded)
		}
	}
}

func BenchmarkDecodeLegacyFeeFields(b *testing.B) {
	raw, _, _ := SignLegacy(LegacyTransaction{
		Nonce: 7, GasPrice: 4_200_000_000, GasLimit: 900_000, ChainID: 31337, To: message().DestinationContract,
	}, bytes.Repeat([]byte{7}, 32))
	encoded := "0x" + hex.EncodeToString(raw)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := DecodeLegacyFeeFields(encoded); err != nil {
			b.Fatal(err)
		}
	}
}
