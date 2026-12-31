package attestation

import (
	"bytes"
	"encoding/hex"
	"math/big"
	"testing"
	"time"

	"github.com/P-HOW/linkis/internal/cashout"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

func testMessage() cashout.Message {
	return cashout.Message{
		ProtocolVersion:     "1",
		SourceNetworkID:     666,
		SourceL1Height:      42,
		SourceAppHash:       "0x" + repeat("11", 32),
		CashoutID:           "0x" + repeat("22", 32),
		Recipient:           "0x" + repeat("33", 20),
		Amount:              "1000000000000000000",
		Nonce:               7,
		DestinationChainID:  31337,
		DestinationContract: "0x" + repeat("44", 20),
		Expiry:              time.Unix(2_000_000_000, 0).UTC(),
	}
}

func repeat(value string, count int) string {
	out := ""
	for i := 0; i < count; i++ {
		out += value
	}
	return out
}

func TestCashoutEIP712SignAndRecover(t *testing.T) {
	privateKey, _ := hex.DecodeString("4c0883a69102937d6231471b5dbb6204fe512961708279cedc9dcdaf3a9e6f31")
	signer, err := NewSigner(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	message := testMessage()
	signature, err := signer.SignCashout(message, time.Unix(1_900_000_000, 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(signature) != 65 || (signature[64] != 27 && signature[64] != 28) {
		t.Fatalf("invalid signature encoding: %x", signature)
	}
	address, err := RecoverAddress(message, signature)
	if err != nil || address != signer.Address() {
		t.Fatalf("address=%s want=%s err=%v", address, signer.Address(), err)
	}
	mutated := message
	mutated.Nonce++
	address, err = RecoverAddress(mutated, signature)
	if err == nil && address == signer.Address() {
		t.Fatal("signature replayed for mutated message")
	}
}

func TestCashoutEIP712Validation(t *testing.T) {
	message := testMessage()
	message.DestinationContract = "0x12"
	if _, err := CashoutDigest(message); err == nil {
		t.Fatal("expected invalid address rejection")
	}
	if _, err := NewSigner(make([]byte, 32)); err == nil {
		t.Fatal("expected zero key rejection")
	}
}

func TestCashoutRejectsZeroTimeHeightAndMalleableSignature(t *testing.T) {
	signer, _ := NewSigner(bytes.Repeat([]byte{7}, 32))
	now := time.Unix(100, 0).UTC()
	message := testMessage()
	message.Expiry = now.Add(time.Hour)
	if _, err := signer.SignCashout(message, time.Time{}); err == nil {
		t.Fatal("zero signing time accepted")
	}
	message.SourceL1Height = 0
	if _, err := CashoutDigest(message); err == nil {
		t.Fatal("zero source height accepted")
	}
	message = testMessage()
	message.Expiry = now.Add(time.Hour)
	signature, _ := signer.SignCashout(message, now)
	order := secp256k1.S256().N
	highS := new(big.Int).Sub(order, new(big.Int).SetBytes(signature[32:64]))
	copy(signature[32:64], highS.FillBytes(make([]byte, 32)))
	signature[64] = 55 - signature[64]
	if _, err := RecoverAddress(message, signature); err == nil {
		t.Fatal("high-S malleable signature accepted")
	}
}

func BenchmarkCashoutEIP712Sign(b *testing.B) {
	privateKey, _ := hex.DecodeString("4c0883a69102937d6231471b5dbb6204fe512961708279cedc9dcdaf3a9e6f31")
	signer, _ := NewSigner(privateKey)
	message := testMessage()
	now := time.Unix(1_900_000_000, 0)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := signer.SignCashout(message, now); err != nil {
			b.Fatal(err)
		}
	}
}
