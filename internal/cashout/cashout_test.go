package cashout

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/P-HOW/linkis/internal/quorum"
	"github.com/P-HOW/linkis/internal/rewards"
)

func TestPendingEVMSubmissionLifecycleBoundary(t *testing.T) {
	for _, test := range []struct {
		status Status
		want   bool
	}{
		{Created, false},
		{Attesting, false},
		{FinalizedL1, true},
		{SubmittedEVM, false},
		{FailedRetryable, true},
		{ExecutedEVM, false},
		{Expired, false},
		{Status("UNKNOWN"), false},
	} {
		if got := PendingEVMSubmission(test.status); got != test.want {
			t.Fatalf("status %s pending=%t want=%t", test.status, got, test.want)
		}
	}
}

func TestVerify4Of5AndReplayInputs(t *testing.T) {
	now := time.Unix(1, 0)
	m := validCashoutMessage(now, "1", 1)
	d, _ := Digest(m)
	active := map[string]ed25519.PublicKey{}
	sigs := []Signature{}
	for i := 0; i < 5; i++ {
		pub, priv, _ := ed25519.GenerateKey(rand.Reader)
		id := string(rune('a' + i))
		active[id] = pub
		if i < 4 {
			sigs = append(sigs, Signature{id, ed25519.Sign(priv, d)})
		}
	}
	if err := Verify(m, sigs, active, now); err != nil {
		t.Fatal(err)
	}
	if err := Verify(m, sigs[:3], active, now); err == nil {
		t.Fatal("expected threshold error")
	}
	sigs = append(sigs, sigs[0])
	if err := Verify(m, sigs, active, now); err == nil {
		t.Fatal("expected duplicate rejection")
	}
}

func TestCashoutQuorumDoesNotDropAfterFifthSeatRevocation(t *testing.T) {
	now := time.Unix(1, 0)
	active, private := coordinatorKeys(t)
	// The committed weight set still carries all five seats. Revoking the
	// fifth takes away its key, not its weight in the quorum denominator, so
	// finalizing still costs the same as it did with five live signers.
	committed, err := quorum.EqualWeights([]string{"a", "b", "c", "d", "e"})
	if err != nil {
		t.Fatal(err)
	}
	delete(active, "e") // revoked signer is inactive; the protocol threshold stays four.
	message := validCashoutMessage(now, "1", 1)
	digest, _ := Digest(message)
	signatures := make([]Signature, 0, 4)
	for _, signer := range []string{"a", "b", "c"} {
		signatures = append(signatures, Signature{Signer: signer, Value: ed25519.Sign(private[signer], digest)})
	}
	if err := VerifyWeighted(message, signatures, active, committed, now); err == nil {
		t.Fatal("three signatures passed after fifth-seat revocation")
	}
	signatures = append(signatures, Signature{Signer: "d", Value: ed25519.Sign(private["d"], digest)})
	if err := VerifyWeighted(message, signatures, active, committed, now); err != nil {
		t.Fatalf("four signatures rejected: %v", err)
	}

	manager, err := NewWeightedManager(active, committed)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Credit("account", big.NewInt(1)); err != nil {
		t.Fatal(err)
	}
	record, err := manager.CreateAt("account", message, now)
	if err != nil {
		t.Fatal(err)
	}
	for index, signer := range []string{"a", "b", "c", "d"} {
		record, err = manager.Vote(record.Message.CashoutID, signer, signatures[index].Value, now)
		if err != nil {
			t.Fatal(err)
		}
		if (record.Status == FinalizedL1) != (index == 3) {
			t.Fatalf("status after %d votes=%s", index+1, record.Status)
		}
	}
}

func TestReplayCoordinatorRevocationRemovesPendingSignatureWithoutLoweringThreshold(t *testing.T) {
	now := time.Unix(1, 0).UTC()
	active, private := coordinatorKeys(t)
	manager := NewManager(active)
	if err := manager.Credit("account", big.NewInt(1)); err != nil {
		t.Fatal(err)
	}
	record, err := manager.CreateAt("account", validCashoutMessage(now, "1", 91), now)
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := Digest(record.Message)
	if _, err := manager.Vote(record.Message.CashoutID, "a", ed25519.Sign(private["a"], digest), now); err != nil {
		t.Fatal(err)
	}

	manager.ReplayCoordinatorProjection("a", active["a"], false)
	record, _ = manager.Get(record.Message.CashoutID)
	if record.Status != Created || len(record.Signatures) != 0 {
		t.Fatalf("revoked pending vote survived: %+v", record)
	}
	if _, err := manager.Vote(record.Message.CashoutID, "a", ed25519.Sign(private["a"], digest), now); err == nil || !strings.Contains(err.Error(), "inactive signer") {
		t.Fatalf("revoked signer vote error=%v", err)
	}
	for _, signer := range []string{"b", "c", "d"} {
		record, err = manager.Vote(record.Message.CashoutID, signer, ed25519.Sign(private[signer], digest), now)
		if err != nil {
			t.Fatal(err)
		}
		if record.Status == FinalizedL1 {
			t.Fatalf("three active signatures finalized after revocation: %+v", record.Signatures)
		}
	}
	record, err = manager.Vote(record.Message.CashoutID, "e", ed25519.Sign(private["e"], digest), now)
	if err != nil || record.Status != FinalizedL1 || len(record.Signatures) != rewards.FixedCoordinatorQuorum {
		t.Fatalf("four active signatures failed: record=%+v err=%v", record, err)
	}
}

func TestReplayCoordinatorRotationReplacesKeyAndPendingSignature(t *testing.T) {
	now := time.Unix(1, 0).UTC()
	active, private := coordinatorKeys(t)
	manager := NewManager(active)
	if err := manager.Credit("account", big.NewInt(1)); err != nil {
		t.Fatal(err)
	}
	record, err := manager.CreateAt("account", validCashoutMessage(now, "1", 92), now)
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := Digest(record.Message)
	oldSignature := ed25519.Sign(private["a"], digest)
	if _, err := manager.Vote(record.Message.CashoutID, "a", oldSignature, now); err != nil {
		t.Fatal(err)
	}
	newPublic, newPrivate, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	manager.ReplayCoordinatorProjection("a", newPublic, true)
	record, _ = manager.Get(record.Message.CashoutID)
	if record.Status != Created || len(record.Signatures) != 0 {
		t.Fatalf("old-key pending signature survived rotation: %+v", record)
	}
	if _, err := manager.Vote(record.Message.CashoutID, "a", oldSignature, now); err == nil || !strings.Contains(err.Error(), "bad signature") {
		t.Fatalf("old key vote error=%v", err)
	}
	if record, err = manager.Vote(record.Message.CashoutID, "a", ed25519.Sign(newPrivate, digest), now); err != nil || len(record.Signatures) != 1 {
		t.Fatalf("new key vote record=%+v err=%v", record, err)
	}
	for _, signer := range []string{"b", "c", "d"} {
		record, err = manager.Vote(record.Message.CashoutID, signer, ed25519.Sign(private[signer], digest), now)
		if err != nil {
			t.Fatal(err)
		}
	}
	if record.Status != FinalizedL1 || len(record.Signatures) != rewards.FixedCoordinatorQuorum {
		t.Fatalf("rotated-key quorum did not finalize: %+v", record)
	}
}

func TestReplayCoordinatorProjectionPreservesFinalizedEvidence(t *testing.T) {
	now := time.Unix(1, 0).UTC()
	active, private := coordinatorKeys(t)
	manager := NewManager(active)
	if err := manager.Credit("account", big.NewInt(1)); err != nil {
		t.Fatal(err)
	}
	record, err := manager.CreateAt("account", validCashoutMessage(now, "1", 93), now)
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := Digest(record.Message)
	for _, signer := range []string{"a", "b", "c", "d"} {
		record, err = manager.Vote(record.Message.CashoutID, signer, ed25519.Sign(private[signer], digest), now)
		if err != nil {
			t.Fatal(err)
		}
	}
	before := cloneRecord(record)
	newPublic, _, _ := ed25519.GenerateKey(rand.Reader)
	manager.ReplayCoordinatorProjection("a", active["a"], false)
	manager.ReplayCoordinatorProjection("b", newPublic, true)
	after, _ := manager.Get(record.Message.CashoutID)
	if after.Status != before.Status || !after.FinalizedL1At.Equal(before.FinalizedL1At) || len(after.Signatures) != len(before.Signatures) {
		t.Fatalf("finalized evidence changed: before=%+v after=%+v", before, after)
	}
	for i := range before.Signatures {
		if before.Signatures[i].Signer != after.Signatures[i].Signer || !bytes.Equal(before.Signatures[i].Value, after.Signatures[i].Value) {
			t.Fatalf("signature %d changed", i)
		}
	}
}

func TestReplayVotePreservesThresholdEvidenceAfterValidFifthWithoutRepublishingSettlement(t *testing.T) {
	now := time.Unix(1, 0).UTC()
	active, private := coordinatorKeys(t)
	manager := NewManager(active)
	if err := manager.Credit("account", big.NewInt(1)); err != nil {
		t.Fatal(err)
	}
	record, err := manager.CreateAt("account", validCashoutMessage(now, "1", 7), now)
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := Digest(record.Message)
	published := 0
	for _, signer := range []string{"a", "b", "c", "d"} {
		record, err = manager.ReplayVoteAtomic(record.Message.CashoutID, signer, ed25519.Sign(private[signer], digest), now, func(finalized Record) error {
			published++
			if finalized.Status != FinalizedL1 || len(finalized.Signatures) != rewards.FixedCoordinatorQuorum {
				t.Fatalf("invalid finalized callback record: %+v", finalized)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	fifth := ed25519.Sign(private["e"], digest)
	if _, err := manager.VoteAtomic(record.Message.CashoutID, "e", fifth, now, nil); !errors.Is(err, ErrFinalizedReplay) {
		t.Fatalf("live fifth vote error=%v", err)
	}
	replayed, err := manager.ReplayVoteAtomic(record.Message.CashoutID, "e", fifth, now, func(Record) error {
		published++
		return nil
	})
	if err != nil || replayed.Status != FinalizedL1 || len(replayed.Signatures) != 4 || published != 1 {
		t.Fatalf("replayed=%+v publications=%d err=%v", replayed, published, err)
	}
	for index, want := range []string{"a", "b", "c", "d"} {
		if replayed.Signatures[index].Signer != want {
			t.Fatalf("canonical replay signers=%+v", replayed.Signatures)
		}
	}
	invalid := append([]byte(nil), fifth...)
	invalid[0] ^= 1
	if _, err := manager.ReplayVoteAtomic(record.Message.CashoutID, "e", invalid, now, nil); err == nil || !strings.Contains(err.Error(), "bad signature") {
		t.Fatalf("invalid fifth replay error=%v", err)
	}
	if err := manager.MarkSubmittedAtomicAt(record.Message.CashoutID, now.Add(time.Second), nil); err != nil {
		t.Fatal(err)
	}
	advanced, err := manager.ReplayVoteAtomic(record.Message.CashoutID, "e", fifth, now, nil)
	if err != nil || advanced.Status != SubmittedEVM || len(advanced.Signatures) != 4 {
		t.Fatalf("advanced replay=%+v err=%v", advanced, err)
	}
}

func TestVerifyRejectsBadExtraSignatureWithoutMutatingOrder(t *testing.T) {
	now := time.Unix(1, 0)
	message := validCashoutMessage(now, "1", 1)
	digest, _ := Digest(message)
	active := map[string]ed25519.PublicKey{}
	signatures := make([]Signature, 0, 5)
	for _, id := range []string{"e", "d", "c", "b", "a"} {
		public, private, _ := ed25519.GenerateKey(rand.Reader)
		active[id] = public
		signatures = append(signatures, Signature{Signer: id, Value: ed25519.Sign(private, digest)})
	}
	signatures[0].Value[0] ^= 1
	before := signatures[0].Signer
	if err := Verify(message, signatures, active, now); err == nil {
		t.Fatal("bad extra signature accepted once threshold was met")
	}
	if signatures[0].Signer != before {
		t.Fatal("verification mutated caller signature order")
	}
}
func FuzzCashoutAttestation(f *testing.F) {
	active := make(map[string]ed25519.PublicKey, 5)
	private := make(map[string]ed25519.PrivateKey, 5)
	for index, signer := range []string{"a", "b", "c", "d", "e"} {
		seed := make([]byte, ed25519.SeedSize)
		seed[len(seed)-1] = byte(index + 1)
		key := ed25519.NewKeyFromSeed(seed)
		private[signer] = key
		active[signer] = key.Public().(ed25519.PublicKey)
	}
	f.Add("1", uint64(1), int64(3_601), []byte{})
	f.Add("0", uint64(0), int64(1), []byte{1, 2, 3})
	f.Fuzz(func(t *testing.T, amount string, nonce uint64, expiryUnix int64, mutations []byte) {
		if len(amount) > 1024 {
			return
		}
		now := time.Unix(1, 0).UTC()
		message := validCashoutMessage(now, amount, nonce)
		message.Expiry = time.Unix(expiryUnix, 0).UTC()
		message.CashoutID = ""
		id, err := CashoutID(message)
		if err != nil {
			_ = Verify(message, nil, active, now)
			return
		}
		message.CashoutID = id
		digest, err := Digest(message)
		if err != nil {
			_ = Verify(message, nil, active, now)
			return
		}
		signatures := make([]Signature, 0, 5)
		for _, signer := range []string{"a", "b", "c", "d"} {
			signatures = append(signatures, Signature{Signer: signer, Value: ed25519.Sign(private[signer], digest)})
		}
		if len(mutations) > 0 {
			switch mutations[0] % 5 {
			case 1:
				signatures[int(mutations[0])%len(signatures)].Value[0] ^= 1
			case 2:
				signatures = append(signatures, signatures[0])
			case 3:
				signatures[0].Signer = "inactive"
			case 4:
				signatures[0].Value = signatures[0].Value[:len(signatures[0].Value)-1]
			}
		}
		err = Verify(message, signatures, active, now)
		if err != nil {
			return
		}
		if err := validateMessage(message, true); err != nil || !now.Before(message.Expiry) {
			t.Fatalf("Verify accepted invalid message: %+v err=%v", message, err)
		}
		seen := map[string]struct{}{}
		valid := 0
		for _, signature := range signatures {
			if _, duplicate := seen[signature.Signer]; duplicate {
				t.Fatal("Verify accepted duplicate signer")
			}
			seen[signature.Signer] = struct{}{}
			key, activeSigner := active[signature.Signer]
			if !activeSigner || !ed25519.Verify(key, digest, signature.Value) {
				t.Fatal("Verify accepted inactive signer or bad signature")
			}
			valid++
		}
		if valid < rewards.Threshold(len(active)) {
			t.Fatalf("Verify accepted %d-of-%d signatures", valid, len(active))
		}
	})
}

func TestManagerConsumesOnceAndFinalizes(t *testing.T) {
	now := time.Unix(1, 0)
	active := map[string]ed25519.PublicKey{}
	private := map[string]ed25519.PrivateKey{}
	for i := 0; i < 5; i++ {
		pub, key, _ := ed25519.GenerateKey(rand.Reader)
		id := string(rune('a' + i))
		active[id] = pub
		private[id] = key
	}
	manager := NewManager(active)
	if err := manager.Credit("account", big.NewInt(100)); err != nil {
		t.Fatal(err)
	}
	message := validCashoutMessage(now, "60", 1)
	record, err := manager.Create("account", message)
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := Digest(record.Message)
	for i, id := range []string{"a", "b", "c", "d"} {
		record, err = manager.Vote(record.Message.CashoutID, id, ed25519.Sign(private[id], digest), now)
		if err != nil {
			t.Fatal(err)
		}
		if (record.Status == FinalizedL1) != (i == 3) {
			t.Fatalf("status=%s", record.Status)
		}
	}
	if replay, err := manager.Create("account", message); err != nil || replay.Message.CashoutID != record.Message.CashoutID {
		t.Fatal("identical cashout must be idempotent", err)
	}
}

func TestManagerValidationExpiryAndGetters(t *testing.T) {
	now := time.Unix(10, 0)
	active, private := coordinatorKeys(t)
	pub, key := active["a"], private["a"]
	manager := NewManager(active)
	if err := manager.Credit("", big.NewInt(1)); err == nil {
		t.Fatal("bad credit accepted")
	}
	if manager.Claimable("missing").Sign() != 0 {
		t.Fatal("missing balance")
	}
	if _, ok := manager.Get("missing"); ok {
		t.Fatal("missing cashout")
	}
	if _, err := manager.Create("a", Message{Amount: "bad"}); err == nil {
		t.Fatal("bad amount accepted")
	}
	_ = manager.Credit("a", big.NewInt(5))
	message := validCashoutMessage(now, "6", 1)
	if _, err := manager.Create("a", message); err == nil {
		t.Fatal("insufficient balance accepted")
	}
	message.Amount = "5"
	message.CashoutID = "wrong"
	if _, err := manager.Create("a", message); err == nil {
		t.Fatal("wrong ID accepted")
	}
	message.CashoutID = ""
	record, err := manager.Create("a", message)
	if err != nil {
		t.Fatal(err)
	}
	if manager.Claimable("a").Sign() != 0 {
		t.Fatal("balance not consumed")
	}
	if got, ok := manager.Get(record.Message.CashoutID); !ok || got.Message.Amount != "5" {
		t.Fatalf("get=%+v", got)
	}
	digest, _ := Digest(record.Message)
	if _, err := manager.Vote(record.Message.CashoutID, "missing", nil, now); err == nil {
		t.Fatal("unknown signer accepted")
	}
	if _, err := manager.Vote(record.Message.CashoutID, "a", []byte("bad"), now); err == nil {
		t.Fatal("bad signature accepted")
	}
	signed := ed25519.Sign(key, digest)
	attesting, err := manager.Vote(record.Message.CashoutID, "a", signed, now)
	if err != nil || attesting.Status != Attesting {
		t.Fatalf("attesting=%+v err=%v", attesting, err)
	}
	finalized := attesting
	for _, signer := range []string{"b", "c", "d"} {
		finalized, err = manager.Vote(record.Message.CashoutID, signer, ed25519.Sign(private[signer], digest), now)
		if err != nil {
			t.Fatal(err)
		}
	}
	if finalized.Status != FinalizedL1 {
		t.Fatalf("finalized=%+v", finalized)
	}
	if repeated, err := manager.Vote(record.Message.CashoutID, "a", signed, now); err != nil || repeated.Status != FinalizedL1 {
		t.Fatal(err)
	}
	forged := append([]byte(nil), signed...)
	forged[0] ^= 0xff
	if _, err := manager.Vote(record.Message.CashoutID, "a", forged, now); err == nil {
		t.Fatal("forged finalized replay accepted")
	}
	if _, err := manager.Vote(record.Message.CashoutID, "missing", signed, now); err == nil {
		t.Fatal("new finalized signer accepted")
	}
	if err := manager.MarkSubmitted(record.Message.CashoutID); err != nil {
		t.Fatal(err)
	}
	if err := manager.MarkFailed(record.Message.CashoutID, true); err != nil {
		t.Fatal(err)
	}
	if err := manager.MarkSubmitted(record.Message.CashoutID); err != nil {
		t.Fatal(err)
	}
	if err := manager.MarkExecuted(record.Message.CashoutID); err != nil {
		t.Fatal(err)
	}
	if err := manager.MarkExecuted(record.Message.CashoutID); err != nil {
		t.Fatal("executed replay must be idempotent")
	}
	if values := manager.List(); len(values) != 1 || values[0].Status != ExecutedEVM {
		t.Fatalf("cashout lifecycle=%+v", values)
	}
	if err := manager.MarkFailed(record.Message.CashoutID, false); err == nil {
		t.Fatal("executed cashout regressed")
	}
	expiring := NewManager(map[string]ed25519.PublicKey{"a": pub})
	_ = expiring.Credit("a", big.NewInt(1))
	expiredMessage := message
	expiredMessage.Amount = "1"
	expiredMessage.Nonce = 2
	expiredMessage.Expiry = now
	expiredMessage.CashoutID = ""
	if _, err := expiring.CreateAt("a", expiredMessage, now); err == nil {
		t.Fatal("expired cashout created")
	}
	if expiring.Claimable("a").Cmp(big.NewInt(1)) != 0 {
		t.Fatal("rejected expired cashout consumed balance")
	}
}

func TestCashoutExpiryRefundAndTerminalVotesCannotRegress(t *testing.T) {
	now := time.Unix(100, 0)
	active, private := coordinatorKeys(t)
	manager := NewManager(active)
	if err := manager.Credit("account", big.NewInt(10)); err != nil {
		t.Fatal(err)
	}
	message := validCashoutMessage(now, "4", 1)
	record, err := manager.CreateAt("account", message, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Vote(record.Message.CashoutID, "a", nil, message.Expiry); err == nil {
		t.Fatal("expired attestation accepted")
	}
	if manager.Claimable("account").Cmp(big.NewInt(10)) != 0 {
		t.Fatal("pre-finalization expiry did not refund exactly once")
	}
	if _, err := manager.Vote(record.Message.CashoutID, "a", nil, message.Expiry.Add(time.Second)); err == nil {
		t.Fatal("expired cashout accepted another vote")
	}
	if manager.Claimable("account").Cmp(big.NewInt(10)) != 0 {
		t.Fatal("expired cashout refunded twice")
	}

	second := validCashoutMessage(now, "4", 2)
	finalized, err := manager.CreateAt("account", second, now)
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := Digest(finalized.Message)
	for _, signer := range []string{"a", "b", "c", "d"} {
		finalized, err = manager.Vote(finalized.Message.CashoutID, signer, ed25519.Sign(private[signer], digest), now)
		if err != nil {
			t.Fatal(err)
		}
	}
	if finalized.Status != FinalizedL1 {
		t.Fatalf("finalize status=%s", finalized.Status)
	}
	if err := manager.MarkSubmitted(finalized.Message.CashoutID); err != nil {
		t.Fatal(err)
	}
	if err := manager.MarkExecuted(finalized.Message.CashoutID); err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Vote(finalized.Message.CashoutID, "a", ed25519.Sign(private["a"], digest), now); err == nil {
		t.Fatal("executed cashout regressed through a late vote")
	}
	got, _ := manager.Get(finalized.Message.CashoutID)
	if got.Status != ExecutedEVM {
		t.Fatalf("terminal status regressed to %s", got.Status)
	}
}

func TestFinalizedAndSubmittedCashoutExpiryRefundsExactlyOnce(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	active, private := coordinatorKeys(t)
	manager := NewManager(active)
	if err := manager.Credit("account", big.NewInt(10)); err != nil {
		t.Fatal(err)
	}
	record, err := manager.CreateAt("account", validCashoutMessage(now, "4", 11), now)
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := Digest(record.Message)
	for _, signer := range []string{"a", "b", "c", "d"} {
		record, err = manager.Vote(record.Message.CashoutID, signer, ed25519.Sign(private[signer], digest), now)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := manager.ExpireAtomicAt(record.Message.CashoutID, record.Message.Expiry.Add(-time.Nanosecond), nil); err == nil {
		t.Fatal("cashout expired before its signed deadline")
	}
	if err := manager.MarkSubmittedAtomicAt(record.Message.CashoutID, now.Add(time.Second), nil); err != nil {
		t.Fatal(err)
	}
	persisted := 0
	if err := manager.ExpireAtomicAt(record.Message.CashoutID, record.Message.Expiry, func() error { persisted++; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := manager.ExpireAtomicAt(record.Message.CashoutID, record.Message.Expiry.Add(time.Second), func() error { persisted++; return nil }); err != nil {
		t.Fatal(err)
	}
	stored, _ := manager.Get(record.Message.CashoutID)
	if stored.Status != Expired || stored.FailureCode != FailureCashoutExpired || manager.Claimable("account").Cmp(big.NewInt(10)) != 0 || persisted != 2 {
		t.Fatalf("expired=%+v claimable=%s persisted=%d", stored, manager.Claimable("account"), persisted)
	}

	second, err := manager.CreateAt("account", validCashoutMessage(now, "3", 12), now)
	if err != nil {
		t.Fatal(err)
	}
	secondDigest, _ := Digest(second.Message)
	for _, signer := range []string{"a", "b", "c", "d"} {
		second, err = manager.Vote(second.Message.CashoutID, signer, ed25519.Sign(private[signer], secondDigest), now)
		if err != nil {
			t.Fatal(err)
		}
	}
	failure := errors.New("journal unavailable")
	if err := manager.ExpireAtomicAt(second.Message.CashoutID, second.Message.Expiry, func() error { return failure }); !errors.Is(err, failure) {
		t.Fatalf("persistence failure=%v", err)
	}
	if stored, _ := manager.Get(second.Message.CashoutID); stored.Status != FinalizedL1 || manager.Claimable("account").Cmp(big.NewInt(7)) != 0 {
		t.Fatalf("failed expiry mutated state: %+v balance=%s", stored, manager.Claimable("account"))
	}
}

func TestVerifyRejectsMalformedAndExpired(t *testing.T) {
	now := time.Unix(2, 0)
	if err := Verify(Message{}, nil, nil, now); err == nil {
		t.Fatal("empty message accepted")
	}
	message := Message{CashoutID: "c", Amount: "1", Expiry: now}
	if err := Verify(message, nil, nil, now); err == nil {
		t.Fatal("expired message accepted")
	}
}

func TestCashoutConflictEquivocationLifecycleAndValidationBranches(t *testing.T) {
	now := time.Unix(20, 0)
	active := map[string]ed25519.PublicKey{}
	private := map[string]ed25519.PrivateKey{}
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		public, key, _ := ed25519.GenerateKey(rand.Reader)
		active[id], private[id] = public, key
	}
	manager := NewManager(active)
	if err := manager.Credit("a", nil); err == nil {
		t.Fatal("nil credit accepted")
	}
	if err := manager.Credit("a", big.NewInt(-1)); err == nil {
		t.Fatal("negative credit accepted")
	}
	message := validCashoutMessage(now, "10", 1)
	if _, err := manager.Create("", message); err == nil {
		t.Fatal("empty account accepted")
	}
	_ = manager.Credit("a", big.NewInt(30))
	_ = manager.Credit("b", big.NewInt(30))
	record, err := manager.Create("a", message)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Create("b", message); err == nil {
		t.Fatal("same ID with another account accepted")
	}
	nonceConflict := validCashoutMessage(now.Add(time.Second), "1", 1)
	if _, err := manager.Create("a", nonceConflict); err == nil {
		t.Fatal("cashout nonce reuse accepted")
	}
	if _, err := manager.Vote("missing", "a", nil, now); err == nil {
		t.Fatal("vote for missing cashout accepted")
	}
	digest, _ := Digest(record.Message)
	first := ed25519.Sign(private["a"], digest)
	if _, err := manager.Vote(record.Message.CashoutID, "a", first, now); err != nil {
		t.Fatal(err)
	}
	different := append([]byte(nil), first...)
	different[0] ^= 1
	if _, err := manager.Vote(record.Message.CashoutID, "a", different, now); err == nil {
		t.Fatal("signer equivocation accepted")
	}
	if err := manager.MarkExecuted(record.Message.CashoutID); err == nil {
		t.Fatal("invalid lifecycle transition accepted")
	}
	if err := manager.MarkSubmitted("missing"); err == nil {
		t.Fatal("missing lifecycle record accepted")
	}

	withoutID := record.Message
	withoutID.CashoutID = ""
	if err := ValidateMessage(withoutID); err != nil {
		t.Fatalf("valid pre-ID message rejected: %v", err)
	}
	invalid := []Message{
		{},
		func() Message { value := withoutID; value.ProtocolVersion = "2"; return value }(),
		func() Message { value := withoutID; value.SourceAppHash = "0x01"; return value }(),
		func() Message { value := withoutID; value.Recipient = "0x01"; return value }(),
		func() Message { value := withoutID; value.Recipient = strings.Repeat("2", 40); return value }(),
		func() Message { value := withoutID; value.Recipient = "0x" + strings.Repeat("0", 40); return value }(),
		func() Message { value := withoutID; value.Amount = "0"; return value }(),
		func() Message { value := withoutID; value.DestinationContract = "0x01"; return value }(),
		func() Message {
			value := withoutID
			value.DestinationContract = "0x" + strings.Repeat("0", 40)
			return value
		}(),
	}
	for index, value := range invalid {
		if err := ValidateMessage(value); err == nil {
			t.Errorf("invalid message %d accepted", index)
		}
	}
	badID := record.Message
	badID.CashoutID = "0x" + strings.Repeat("f", 64)
	if err := Verify(badID, nil, active, now); err == nil {
		t.Fatal("mismatched deterministic ID accepted")
	}
	badSignatures := make([]Signature, 0, 4)
	for _, id := range []string{"a", "b", "c", "d"} {
		badSignatures = append(badSignatures, Signature{Signer: id, Value: make([]byte, ed25519.SignatureSize)})
	}
	if err := Verify(record.Message, badSignatures, active, now); err == nil {
		t.Fatal("invalid signatures reached threshold")
	}
}

func TestCashoutCanonicalizesEVMMessageFieldsBeforeIDAndStorage(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	message := validCashoutMessage(now, "1", 1)
	message.SourceAppHash = strings.ToUpper(message.SourceAppHash)
	message.CashoutID = strings.ToUpper(message.CashoutID)
	message.Recipient = strings.ToUpper(message.Recipient)
	message.DestinationContract = strings.ToUpper(message.DestinationContract)
	canonical, err := CanonicalMessage(message)
	if err != nil {
		t.Fatal(err)
	}
	if canonical.SourceAppHash != strings.ToLower(message.SourceAppHash) || canonical.CashoutID != strings.ToLower(message.CashoutID) || canonical.Recipient != strings.ToLower(message.Recipient) || canonical.DestinationContract != strings.ToLower(message.DestinationContract) {
		t.Fatalf("canonical message=%+v", canonical)
	}
	manager := NewManager(nil)
	if err := manager.Credit("account", big.NewInt(1)); err != nil {
		t.Fatal(err)
	}
	record, err := manager.CreateAt("account", message, now)
	if err != nil || record.Message != canonical {
		t.Fatalf("stored=%+v err=%v", record.Message, err)
	}
}

func TestAtomicVoteAndLifecycleRollbackOnPersistenceFailure(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	active, private := coordinatorKeys(t)
	manager := NewManager(active)
	_ = manager.Credit("account", big.NewInt(1))
	record, _ := manager.CreateAt("account", validCashoutMessage(now, "1", 1), now)
	digest, _ := Digest(record.Message)
	for _, signer := range []string{"a", "b", "c"} {
		if _, err := manager.Vote(record.Message.CashoutID, signer, ed25519.Sign(private[signer], digest), now); err != nil {
			t.Fatal(err)
		}
	}
	failure := errors.New("outbox unavailable")
	if _, err := manager.VoteAtomic(record.Message.CashoutID, "d", ed25519.Sign(private["d"], digest), now, func(Record) error { return failure }); !errors.Is(err, failure) {
		t.Fatalf("atomic vote error=%v", err)
	}
	stored, _ := manager.Get(record.Message.CashoutID)
	if stored.Status != Attesting || len(stored.Signatures) != 3 {
		t.Fatalf("failed publication exposed final vote: %+v", stored)
	}
	record, _ = manager.Vote(record.Message.CashoutID, "d", ed25519.Sign(private["d"], digest), now)
	if record.Status != FinalizedL1 {
		t.Fatal("retry did not finalize")
	}
	if err := manager.MarkSubmittedAtomic(record.Message.CashoutID, func() error { return failure }); !errors.Is(err, failure) {
		t.Fatalf("atomic lifecycle error=%v", err)
	}
	stored, _ = manager.Get(record.Message.CashoutID)
	if stored.Status != FinalizedL1 {
		t.Fatalf("failed relayer update changed cashout status: %s", stored.Status)
	}
}

func TestRuntimeLifecyclePersistsTimingsFailureCodeAndReplayClass(t *testing.T) {
	createdAt := time.Unix(100, 0).UTC()
	active, private := coordinatorKeys(t)
	manager := NewManager(active)
	if err := manager.Credit("account", big.NewInt(2)); err != nil {
		t.Fatal(err)
	}
	record, err := manager.CreateAt("account", validCashoutMessage(createdAt, "1", 1), createdAt)
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := Digest(record.Message)
	for _, signer := range []string{"a", "b", "c", "d"} {
		record, err = manager.Vote(record.Message.CashoutID, signer, ed25519.Sign(private[signer], digest), createdAt.Add(time.Second))
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := manager.MarkSubmittedAtomicAt(record.Message.CashoutID, createdAt.Add(2*time.Second), nil); err != nil {
		t.Fatal(err)
	}
	if err := manager.MarkFailedAtomicAt(record.Message.CashoutID, true, createdAt.Add(3*time.Second), nil); err != nil {
		t.Fatal(err)
	}
	failed, _ := manager.Get(record.Message.CashoutID)
	if failed.CreatedAt != createdAt || failed.FinalizedL1At != createdAt.Add(time.Second) || failed.SubmittedAt != createdAt.Add(2*time.Second) || failed.FailedAt != createdAt.Add(3*time.Second) || failed.FailureCode != "evm_transaction_failed_retryable" {
		t.Fatalf("failed lifecycle=%+v", failed)
	}
	if err := manager.MarkSubmittedAtomicAt(record.Message.CashoutID, createdAt.Add(4*time.Second), nil); err != nil {
		t.Fatal(err)
	}
	if err := manager.MarkExecutedAtomicAt(record.Message.CashoutID, createdAt.Add(5*time.Second), nil); err != nil {
		t.Fatal(err)
	}
	executed, _ := manager.Get(record.Message.CashoutID)
	if executed.ExecutedAt != createdAt.Add(5*time.Second) || executed.FailureCode != "evm_transaction_failed_retryable" {
		t.Fatalf("executed lifecycle=%+v", executed)
	}
	replay := validCashoutMessage(createdAt, "1", 1)
	replay.Recipient = "0x" + strings.Repeat("4", 40)
	replay.CashoutID, _ = CashoutID(replay)
	if _, err := manager.CreateAt("account", replay, createdAt); !errors.Is(err, ErrReplayRejected) || !errors.Is(err, ErrNonceReplay) {
		t.Fatalf("nonce replay class=%v", err)
	}
	if err := manager.MarkExecutedAtomicAt(record.Message.CashoutID, time.Time{}, nil); err == nil {
		t.Fatal("zero execution time accepted")
	}
}

func TestSettlementCreditIsIdempotentAndConflictSafe(t *testing.T) {
	public, _, _ := ed25519.GenerateKey(rand.Reader)
	manager := NewManager(map[string]ed25519.PublicKey{"a": public})
	if err := manager.CreditSettlement("credit-1", "account", big.NewInt(10)); err != nil {
		t.Fatal(err)
	}
	if err := manager.CreditSettlement("credit-1", "account", big.NewInt(10)); err != nil {
		t.Fatal(err)
	}
	if got := manager.Claimable("account"); got.Cmp(big.NewInt(10)) != 0 {
		t.Fatalf("idempotent credit doubled balance: %s", got)
	}
	if err := manager.CreditSettlement("credit-1", "account", big.NewInt(11)); err == nil {
		t.Fatal("conflicting settlement replay accepted")
	}
	if err := manager.CreditSettlement("", "account", big.NewInt(1)); err == nil {
		t.Fatal("empty settlement ID accepted")
	}
}

func BenchmarkSettlementCreditReplay(b *testing.B) {
	manager := NewManager(map[string]ed25519.PublicKey{"a": make(ed25519.PublicKey, ed25519.PublicKeySize)})
	amount := big.NewInt(1)
	if err := manager.CreditSettlement("credit", "account", amount); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := manager.CreditSettlement("credit", "account", amount); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCashoutVerify4Of5(b *testing.B) {
	now := time.Unix(1, 0)
	active, private := coordinatorKeys(b)
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		manager := NewManager(active)
		if err := manager.Credit("a", big.NewInt(1)); err != nil {
			b.Fatal(err)
		}
		message := validCashoutMessage(now, "1", uint64(n+1))
		record, err := manager.Create("a", message)
		if err != nil {
			b.Fatal(err)
		}
		digest, err := Digest(record.Message)
		if err != nil {
			b.Fatal(err)
		}
		for _, id := range []string{"a", "b", "c", "d"} {
			record, err = manager.Vote(record.Message.CashoutID, id, ed25519.Sign(private[id], digest), now)
			if err != nil {
				b.Fatal(err)
			}
		}
		if record.Status != FinalizedL1 || len(record.Voters) != 4 {
			b.Fatalf("cashout did not finalize 4-of-5: %+v", record)
		}
	}
}

func BenchmarkCashoutReplayPostThresholdAuditVote(b *testing.B) {
	now := time.Unix(1, 0).UTC()
	active, private := coordinatorKeys(b)
	manager := NewManager(active)
	_ = manager.Credit("account", big.NewInt(1))
	record, _ := manager.CreateAt("account", validCashoutMessage(now, "1", 1), now)
	digest, _ := Digest(record.Message)
	for _, signer := range []string{"a", "b", "c", "d"} {
		_, _ = manager.ReplayVoteAtomic(record.Message.CashoutID, signer, ed25519.Sign(private[signer], digest), now, nil)
	}
	fifth := ed25519.Sign(private["e"], digest)
	b.ReportAllocs()
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		if replayed, err := manager.ReplayVoteAtomic(record.Message.CashoutID, "e", fifth, now, nil); err != nil || replayed.Status != FinalizedL1 {
			b.Fatalf("replayed=%+v err=%v", replayed, err)
		}
	}
}

func BenchmarkReplayCoordinatorRotationPendingCashout(b *testing.B) {
	now := time.Unix(1, 0).UTC()
	active, private := coordinatorKeys(b)
	newPublic, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		manager := NewManager(active)
		if err := manager.Credit("account", big.NewInt(1)); err != nil {
			b.Fatal(err)
		}
		record, err := manager.CreateAt("account", validCashoutMessage(now, "1", uint64(i+1)), now)
		if err != nil {
			b.Fatal(err)
		}
		digest, _ := Digest(record.Message)
		if _, err := manager.Vote(record.Message.CashoutID, "a", ed25519.Sign(private["a"], digest), now); err != nil {
			b.Fatal(err)
		}
		manager.ReplayCoordinatorProjection("a", newPublic, true)
	}
}

func BenchmarkCashoutExpireAndRefund(b *testing.B) {
	now := time.Unix(1, 0).UTC()
	active, private := coordinatorKeys(b)
	message := validCashoutMessage(now, "1", 1)
	digest, _ := Digest(message)
	signatures := map[string][]byte{}
	for _, signer := range []string{"a", "b", "c", "d"} {
		signatures[signer] = ed25519.Sign(private[signer], digest)
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		manager := NewManager(active)
		_ = manager.Credit("account", big.NewInt(1))
		record, _ := manager.CreateAt("account", message, now)
		for _, signer := range []string{"a", "b", "c", "d"} {
			record, _ = manager.Vote(record.Message.CashoutID, signer, signatures[signer], now)
		}
		if err := manager.ExpireAtomicAt(record.Message.CashoutID, message.Expiry, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCanonicalCashoutMessage(b *testing.B) {
	message := validCashoutMessage(time.Unix(1, 0).UTC(), "1", 1)
	message.Recipient = strings.ToUpper(message.Recipient)
	b.ReportAllocs()
	for index := 0; index < b.N; index++ {
		if _, err := CanonicalMessage(message); err != nil {
			b.Fatal(err)
		}
	}
}

func validCashoutMessage(now time.Time, amount string, nonce uint64) Message {
	message := Message{ProtocolVersion: "1", SourceNetworkID: 666, SourceL1Height: 1, SourceAppHash: "0x" + strings.Repeat("1", 64), Recipient: "0x" + strings.Repeat("2", 40), Amount: amount, Nonce: nonce, DestinationChainID: 31337, DestinationContract: "0x" + strings.Repeat("3", 40), Expiry: now.Add(time.Hour)}
	id, _ := CashoutID(message)
	message.CashoutID = id
	return message
}

func coordinatorKeys(t testing.TB) (map[string]ed25519.PublicKey, map[string]ed25519.PrivateKey) {
	t.Helper()
	active := make(map[string]ed25519.PublicKey, 5)
	private := make(map[string]ed25519.PrivateKey, 5)
	for _, signer := range []string{"a", "b", "c", "d", "e"} {
		public, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		active[signer], private[signer] = public, key
	}
	return active, private
}

func TestCashoutStakeWeightDecidesThresholdNotSignatureCount(t *testing.T) {
	// Total 100, so the threshold is 67 of weight. Three light signers hold 30
	// between them and must not finalize a cashout, which a count of four
	// interchangeable signatures could not distinguish from the real majority.
	now := time.Unix(1, 0).UTC()
	active, private := coordinatorKeys(t)
	delete(active, "e")
	committed, err := quorum.NewWeightSet(3, 77, map[string]uint64{"a": 70, "b": 10, "c": 10, "d": 10})
	if err != nil {
		t.Fatal(err)
	}
	message := validCashoutMessage(now, "1", 4242)
	digest, _ := Digest(message)
	light := make([]Signature, 0, 3)
	for _, signer := range []string{"b", "c", "d"} {
		light = append(light, Signature{Signer: signer, Value: ed25519.Sign(private[signer], digest)})
	}
	if err := VerifyWeighted(message, light, active, committed, now); err == nil {
		t.Fatal("three light signers reached the staked threshold")
	}
	heavy := []Signature{{Signer: "a", Value: ed25519.Sign(private["a"], digest)}}
	if err := VerifyWeighted(message, heavy, active, committed, now); err != nil {
		t.Fatalf("the staked majority was rejected: %v", err)
	}

	manager, err := NewWeightedManager(active, committed)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Credit("account", big.NewInt(1)); err != nil {
		t.Fatal(err)
	}
	record, err := manager.CreateAt("account", message, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, signer := range []string{"b", "c", "d"} {
		record, err = manager.Vote(record.Message.CashoutID, signer, ed25519.Sign(private[signer], digest), now)
		if err != nil {
			t.Fatal(err)
		}
		if record.Status == FinalizedL1 {
			t.Fatalf("cashout finalized on light signers at %s", signer)
		}
	}
	record, err = manager.Vote(record.Message.CashoutID, "a", ed25519.Sign(private["a"], digest), now)
	if err != nil {
		t.Fatal(err)
	}
	if record.Status != FinalizedL1 {
		t.Fatalf("cashout did not finalize on the staked majority: %s", record.Status)
	}
}
