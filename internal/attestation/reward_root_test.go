package attestation

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/P-HOW/linkis/internal/rewardepoch"
)

func rewardRootFixture() (rewardepoch.Epoch, RewardRootMessage, time.Time) {
	now := time.Unix(1_999_996_400, 0).UTC()
	entry := rewardepoch.Entry{
		Network:        666,
		ChainID:        31337,
		RewardContract: "0x" + strings.Repeat("44", 20),
		EpochStart:     100,
		EpochEnd:       200,
		BatchID:        "0x" + strings.Repeat("55", 32),
		Recipient:      "0x" + strings.Repeat("33", 20),
		Amount:         "100",
		RewardType:     1,
	}
	epoch := rewardepoch.Epoch{ID: 9, Entries: []rewardepoch.Entry{entry}, Root: "0x" + strings.Repeat("66", 32), Finalized: true}
	message, err := NewRewardRootMessage(epoch, time.Unix(2_000_000_000, 0).UTC())
	if err != nil {
		panic(err)
	}
	return epoch, message, now
}

func TestRewardRootEIP712SignRecoverAndGoldenDigest(t *testing.T) {
	_, message, now := rewardRootFixture()
	digest, err := RewardRootDigest(message)
	if err != nil {
		t.Fatal(err)
	}
	const golden = "929fb3af00b1d3ba59facb47349336d6288fd7a0fe559e93acfb48b1c1f118b5"
	if hex.EncodeToString(digest) != golden {
		t.Fatalf("digest=%x", digest)
	}
	signer, err := NewSigner(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	signature, err := signer.SignRewardRoot(message, now)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := RecoverRewardRoot(message, signature)
	if err != nil || recovered != signer.Address() {
		t.Fatalf("recovered=%s want=%s err=%v", recovered, signer.Address(), err)
	}
	mutations := []RewardRootMessage{message, message, message, message}
	mutations[0].DestinationChainID++
	mutations[1].DestinationContract = "0x" + strings.Repeat("45", 20)
	mutations[2].Nonce++
	mutations[3].Root = "0x" + strings.Repeat("67", 32)
	for index, mutation := range mutations {
		address, recoverErr := RecoverRewardRoot(mutation, signature)
		if recoverErr != nil {
			t.Fatalf("mutation %d: %v", index, recoverErr)
		}
		if address == signer.Address() {
			t.Fatalf("mutation %d was not bound by EIP-712 digest", index)
		}
	}
	if _, err := signer.SignRewardRoot(message, message.Expiry); err == nil {
		t.Fatal("signed expired reward root")
	}
	if _, err := RecoverRewardRoot(message, signature[:64]); err == nil {
		t.Fatal("accepted malformed Ethereum signature")
	}
}

func TestRewardRootMustMatchFinalizedEpoch(t *testing.T) {
	epoch, message, now := rewardRootFixture()
	if err := ValidateRewardRootEpoch(message, epoch, now, 120*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	mutations := []RewardRootMessage{message, message, message, message, message}
	mutations[0].DestinationChainID++
	mutations[1].DestinationContract = "0x" + strings.Repeat("45", 20)
	mutations[2].Nonce++
	mutations[3].Root = "0x" + strings.Repeat("67", 32)
	mutations[4].EpochID++
	for index, mutation := range mutations {
		if err := ValidateRewardRootEpoch(mutation, epoch, now, 120*24*time.Hour); err == nil {
			t.Fatalf("accepted mutation %d", index)
		}
	}
	if err := ValidateRewardRootEpoch(message, epoch, message.Expiry, 120*24*time.Hour); err == nil {
		t.Fatal("accepted expired message")
	}
	if err := ValidateRewardRootEpoch(message, epoch, now, time.Hour-time.Second); err == nil {
		t.Fatal("accepted excessive TTL")
	}
	fractionalExpiry := message
	fractionalExpiry.Expiry = fractionalExpiry.Expiry.Add(time.Nanosecond)
	if err := ValidateRewardRootEpoch(fractionalExpiry, epoch, now, 2*time.Hour); err == nil {
		t.Fatal("accepted non-canonical fractional expiry")
	}
	mixed := epoch
	mixed.Entries = append(append([]rewardepoch.Entry(nil), epoch.Entries...), epoch.Entries[0])
	mixed.Entries[1].BatchID = "0x" + strings.Repeat("77", 32)
	if _, err := NewRewardRootMessage(mixed, message.Expiry); err == nil {
		t.Fatal("accepted mixed reward batches")
	}
	unfinalized := epoch
	unfinalized.Finalized = false
	if _, err := NewRewardRootMessage(unfinalized, message.Expiry); err == nil {
		t.Fatal("accepted unfinalized epoch")
	}
}

func BenchmarkRewardRootAttestation(b *testing.B) {
	_, message, now := rewardRootFixture()
	signer, err := NewSigner(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		signature, signErr := signer.SignRewardRoot(message, now)
		if signErr != nil {
			b.Fatal(signErr)
		}
		if _, recoverErr := RecoverRewardRoot(message, signature); recoverErr != nil {
			b.Fatal(recoverErr)
		}
	}
}
