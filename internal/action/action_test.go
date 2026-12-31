package action

import (
	"crypto/ed25519"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/P-HOW/linkis/internal/quorum"
)

func valid() Message {
	return Message{
		ProtocolVersion: ProtocolVersion,
		SourceNetworkID: 666,
		SourceL1Height:  9516,
		SourceAppHash:   "0x" + strings.Repeat("11", 32),
		ActionID:        "0x" + strings.Repeat("22", 32),
		PayloadHash:     "0x" + strings.Repeat("33", 32),
		Nonce:           7,
		TargetChainID:   31337,
		TargetContract:  "0x" + strings.Repeat("44", 20),
		Expiry:          time.Unix(2000000000, 0).UTC(),
		GatewayContract: "0x" + strings.Repeat("55", 20),
	}
}

func TestValidAcceptsTheOneFormTheGatewayTakes(t *testing.T) {
	if !valid().Valid() {
		t.Fatal("the reference message is rejected")
	}
}

// A zero app hash is the one fixed-bytes field allowed to be zero: a chain at
// a height whose state is empty has a zero root, and refusing that would make
// the first heights of a network unattestable.
func TestValidAcceptsAZeroAppHashAndNothingElseZero(t *testing.T) {
	zeroHash := valid()
	zeroHash.SourceAppHash = "0x" + strings.Repeat("00", 32)
	if !zeroHash.Valid() {
		t.Error("a zero source app hash is rejected")
	}
	for name, mutate := range map[string]func(m *Message){
		"action id": func(m *Message) { m.ActionID = "0x" + strings.Repeat("00", 32) },
		"payload":   func(m *Message) { m.PayloadHash = "0x" + strings.Repeat("00", 32) },
		"target":    func(m *Message) { m.TargetContract = "0x" + strings.Repeat("00", 20) },
		"gateway":   func(m *Message) { m.GatewayContract = "0x" + strings.Repeat("00", 20) },
	} {
		message := valid()
		mutate(&message)
		if message.Valid() {
			t.Errorf("a zero %s is accepted", name)
		}
	}
}

// The gateway compares lowercase hex byte for byte and the chain stores one
// canonical spelling, so normalising here would let a Coordinator sign
// something other than what it was asked to attest.
func TestValidRejectsSpellingsItWouldOtherwiseHaveToNormalise(t *testing.T) {
	for name, mutate := range map[string]func(m *Message){
		"uppercase target":   func(m *Message) { m.TargetContract = "0x" + strings.Repeat("AA", 20) },
		"uppercase payload":  func(m *Message) { m.PayloadHash = "0x" + strings.Repeat("AB", 32) },
		"unprefixed target":  func(m *Message) { m.TargetContract = strings.Repeat("44", 20) },
		"unprefixed payload": func(m *Message) { m.PayloadHash = strings.Repeat("33", 32) },
		"short target":       func(m *Message) { m.TargetContract = "0x" + strings.Repeat("44", 19) },
		"long target":        func(m *Message) { m.TargetContract = "0x" + strings.Repeat("44", 21) },
		"odd-length payload": func(m *Message) { m.PayloadHash = "0x" + strings.Repeat("33", 31) + "3" },
		"non-hex payload":    func(m *Message) { m.PayloadHash = "0x" + strings.Repeat("zz", 32) },
		"wrong protocol":     func(m *Message) { m.ProtocolVersion = "2" },
		"empty protocol":     func(m *Message) { m.ProtocolVersion = "" },
		"no source network":  func(m *Message) { m.SourceNetworkID = 0 },
		"no source height":   func(m *Message) { m.SourceL1Height = 0 },
		"negative height":    func(m *Message) { m.SourceL1Height = -1 },
		"no nonce":           func(m *Message) { m.Nonce = 0 },
		"no target chain":    func(m *Message) { m.TargetChainID = 0 },
		"no expiry":          func(m *Message) { m.Expiry = time.Time{} },
	} {
		message := valid()
		mutate(&message)
		if message.Valid() {
			t.Errorf("%s is accepted", name)
		}
	}
}

func TestExpiredTracksTheGatewaysComparison(t *testing.T) {
	message := valid()
	if message.Expired(message.Expiry.Add(-time.Second)) {
		t.Error("an unexpired action is reported expired")
	}
	// The gateway requires expiry > block.timestamp, so the expiry second
	// itself is already too late.
	if !message.Expired(message.Expiry) {
		t.Error("the expiry instant is treated as still valid")
	}
	if !message.Expired(message.Expiry.Add(time.Second)) {
		t.Error("an expired action is reported valid")
	}
	if !message.Expired(time.Time{}) {
		t.Error("a zero clock is treated as a usable time")
	}
}

func TestDeriveActionIDCommitsToEveryFieldThatMatters(t *testing.T) {
	base := valid()
	base.ActionID = ""
	id, err := DeriveActionID(base)
	if err != nil {
		t.Fatalf("derive: %v", err)
	}
	if len(id) != 66 || id[:2] != "0x" {
		t.Fatalf("id=%q is not a 32-byte 0x hash", id)
	}

	// Deriving twice must agree, and supplying the derived ID must not change
	// the result: the ID field is cleared before hashing.
	withID := base
	withID.ActionID = id
	again, err := DeriveActionID(withID)
	if err != nil || again != id {
		t.Fatalf("derivation is not idempotent: %q vs %q (%v)", again, id, err)
	}

	for name, mutate := range map[string]func(m *Message){
		"payload":  func(m *Message) { m.PayloadHash = "0x" + strings.Repeat("99", 32) },
		"target":   func(m *Message) { m.TargetContract = "0x" + strings.Repeat("99", 20) },
		"gateway":  func(m *Message) { m.GatewayContract = "0x" + strings.Repeat("99", 20) },
		"height":   func(m *Message) { m.SourceL1Height = 9517 },
		"app hash": func(m *Message) { m.SourceAppHash = "0x" + strings.Repeat("99", 32) },
		"nonce":    func(m *Message) { m.Nonce = 8 },
		"chain":    func(m *Message) { m.TargetChainID = 1 },
		"expiry":   func(m *Message) { m.Expiry = valid().Expiry.Add(time.Second) },
		"network":  func(m *Message) { m.SourceNetworkID = 667 },
	} {
		changed := base
		mutate(&changed)
		other, err := DeriveActionID(changed)
		if err != nil {
			t.Errorf("%s: derive: %v", name, err)
			continue
		}
		if other == id {
			t.Errorf("the action ID does not commit to the %s", name)
		}
	}
}

func TestCanonicalMessageRefusesAnIDThatDoesNotMatchItsContent(t *testing.T) {
	message := valid()
	message.ActionID = ""
	id, err := DeriveActionID(message)
	if err != nil {
		t.Fatal(err)
	}
	message.ActionID = id
	if _, err := CanonicalMessage(message); err != nil {
		t.Fatalf("a correctly identified message is rejected: %v", err)
	}

	// The whole point of deriving the ID: naming an action and then changing
	// what it says must not be possible.
	swapped := message
	swapped.PayloadHash = "0x" + strings.Repeat("ee", 32)
	if _, err := CanonicalMessage(swapped); err == nil {
		t.Fatal("accepted an action whose ID belongs to a different payload")
	}

	wrongID := message
	wrongID.ActionID = "0x" + strings.Repeat("ab", 32)
	if _, err := CanonicalMessage(wrongID); err == nil {
		t.Fatal("accepted an action ID that is not the one the message derives")
	}
}

func TestCanonicalMessageLowercasesWhatTheChainStores(t *testing.T) {
	message := valid()
	message.ActionID = ""
	message.SourceAppHash = "0x" + strings.Repeat("AB", 32)
	message.PayloadHash = "0x" + strings.Repeat("CD", 32)
	message.TargetContract = "0x" + strings.Repeat("EF", 20)
	message.GatewayContract = "0x" + strings.Repeat("AB", 20)
	canonical, err := CanonicalMessage(message)
	if err != nil {
		t.Fatalf("canonicalise: %v", err)
	}
	for name, value := range map[string]string{
		"app hash": canonical.SourceAppHash,
		"payload":  canonical.PayloadHash,
		"target":   canonical.TargetContract,
		"gateway":  canonical.GatewayContract,
	} {
		if value != strings.ToLower(value) {
			t.Errorf("%s was not lowercased: %s", name, value)
		}
	}
}

func TestDigestIsStableAndSeparatesMessages(t *testing.T) {
	message := valid()
	message.ActionID = ""
	id, err := DeriveActionID(message)
	if err != nil {
		t.Fatal(err)
	}
	message.ActionID = id

	first, err := Digest(message)
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	second, err := Digest(message)
	if err != nil || string(first) != string(second) {
		t.Fatal("the L1 digest is not stable across calls")
	}
	if len(first) != 32 {
		t.Fatalf("the L1 digest is %d bytes, want 32", len(first))
	}

	// Case alone must not change the digest, because the chain stores one
	// spelling and a Coordinator must sign what the chain will hold.
	upper := message
	upper.PayloadHash = strings.ToUpper(message.PayloadHash[2:])
	upper.PayloadHash = "0x" + upper.PayloadHash
	upper.ActionID = ""
	upperID, err := DeriveActionID(upper)
	if err != nil {
		t.Fatal(err)
	}
	if upperID != id {
		t.Fatal("case changes the derived action ID")
	}
}

func TestSubmittableOnlyCoversTheStatesARelayerMayRetry(t *testing.T) {
	for status, want := range map[Status]bool{
		Created:         false,
		Attesting:       false,
		FinalizedL1:     true,
		FailedRetryable: true,
		SubmittedEVM:    false,
		ExecutedEVM:     false,
		Expired:         false,
	} {
		if Submittable(status) != want {
			t.Errorf("Submittable(%s)=%v want %v", status, !want, want)
		}
	}
}

func quorumFixture(t *testing.T) (Message, map[string]ed25519.PublicKey, []Signature) {
	t.Helper()
	message := valid()
	message.ActionID = ""
	id, err := DeriveActionID(message)
	if err != nil {
		t.Fatal(err)
	}
	message.ActionID = id
	digest, err := Digest(message)
	if err != nil {
		t.Fatal(err)
	}
	active := map[string]ed25519.PublicKey{}
	signatures := make([]Signature, 0, 5)
	for index := 0; index < 5; index++ {
		seed := make([]byte, ed25519.SeedSize)
		seed[0] = byte(index + 1)
		private := ed25519.NewKeyFromSeed(seed)
		signer := "01J0000000000000000000000" + string(rune('A'+index))
		active[signer] = private.Public().(ed25519.PublicKey)
		signatures = append(signatures, Signature{Signer: signer, Value: ed25519.Sign(private, digest)})
	}
	return message, active, signatures
}

func TestVerifyRequiresFourOfFiveRegardlessOfWhoIsReachable(t *testing.T) {
	message, active, signatures := quorumFixture(t)
	now := message.Expiry.Add(-time.Hour)

	if err := Verify(message, signatures[:4], active, now); err != nil {
		t.Fatalf("a four-signature quorum was rejected: %v", err)
	}
	if err := Verify(message, signatures, active, now); err != nil {
		t.Fatalf("a five-signature quorum was rejected: %v", err)
	}
	if err := Verify(message, signatures[:3], active, now); err == nil {
		t.Fatal("three signatures satisfied the quorum")
	}

	// Revoking a signer must make the domain unavailable, not cheaper. The
	// committed weight set keeps all five seats; revocation takes away a key,
	// not that seat's weight in the quorum denominator.
	committed := make([]string, 0, len(active))
	for signer := range active {
		committed = append(committed, signer)
	}
	weights, err := quorum.EqualWeights(committed)
	if err != nil {
		t.Fatal(err)
	}
	reduced := map[string]ed25519.PublicKey{}
	for signer, key := range active {
		reduced[signer] = key
	}
	delete(reduced, signatures[0].Signer)
	if err := VerifyWeighted(message, signatures[:4], reduced, weights, now); err == nil {
		t.Fatal("a signature from a revoked Coordinator was counted")
	}
	if err := VerifyWeighted(message, signatures[1:4], reduced, weights, now); err == nil {
		t.Fatal("the threshold followed the shrunken active set")
	}
}

func TestVerifyWeightedFollowsStakeNotSignatureCount(t *testing.T) {
	// Total 100, so the threshold is 67 of weight. The four light signers hold
	// 30 between them: a count of four signatures used to be a quorum, and
	// under stake weighting it is not.
	message, active, signatures := quorumFixture(t)
	now := message.Expiry.Add(-time.Hour)
	ordered := append([]Signature(nil), signatures...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Signer < ordered[j].Signer })
	weights, err := quorum.NewWeightSet(5, 50, map[string]uint64{
		ordered[0].Signer: 70,
		ordered[1].Signer: 10,
		ordered[2].Signer: 10,
		ordered[3].Signer: 5,
		ordered[4].Signer: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := VerifyWeighted(message, ordered[1:], active, weights, now); err == nil {
		t.Fatal("four light signers reached the staked threshold")
	}
	if err := VerifyWeighted(message, ordered[:1], active, weights, now); err != nil {
		t.Fatalf("the staked majority was rejected: %v", err)
	}
}

func TestVerifyRefusesDuplicatesExpiryAndForeignSignatures(t *testing.T) {
	message, active, signatures := quorumFixture(t)
	now := message.Expiry.Add(-time.Hour)

	doubled := []Signature{signatures[0], signatures[0], signatures[1], signatures[2]}
	if err := Verify(message, doubled, active, now); err == nil {
		t.Error("one Coordinator was counted twice")
	}

	if err := Verify(message, signatures[:4], active, message.Expiry); err == nil {
		t.Error("a quorum was accepted at the expiry instant")
	}
	if err := Verify(message, signatures[:4], active, message.Expiry.Add(time.Second)); err == nil {
		t.Error("an expired quorum was accepted")
	}

	// A signature over a different action must not satisfy this one.
	other := message
	other.ActionID = ""
	other.PayloadHash = "0x" + strings.Repeat("ee", 32)
	otherID, err := DeriveActionID(other)
	if err != nil {
		t.Fatal(err)
	}
	other.ActionID = otherID
	if err := Verify(other, signatures[:4], active, now); err == nil {
		t.Error("signatures over one action satisfied another")
	}

	stranger := append([]Signature(nil), signatures[:3]...)
	stranger = append(stranger, Signature{Signer: "01J0000000000000000000000Z", Value: signatures[3].Value})
	if err := Verify(message, stranger, active, now); err == nil {
		t.Error("an unregistered signer was counted")
	}
}

func BenchmarkActionL1Digest(b *testing.B) {
	message := valid()
	message.ActionID = ""
	id, err := DeriveActionID(message)
	if err != nil {
		b.Fatal(err)
	}
	message.ActionID = id
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := Digest(message); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkActionVerify4Of5(b *testing.B) {
	message := valid()
	message.ActionID = ""
	id, err := DeriveActionID(message)
	if err != nil {
		b.Fatal(err)
	}
	message.ActionID = id
	digest, err := Digest(message)
	if err != nil {
		b.Fatal(err)
	}
	active := map[string]ed25519.PublicKey{}
	signatures := make([]Signature, 0, 5)
	for index := 0; index < 5; index++ {
		seed := make([]byte, ed25519.SeedSize)
		seed[0] = byte(index + 1)
		private := ed25519.NewKeyFromSeed(seed)
		signer := "01J0000000000000000000000" + string(rune('A'+index))
		active[signer] = private.Public().(ed25519.PublicKey)
		signatures = append(signatures, Signature{Signer: signer, Value: ed25519.Sign(private, digest)})
	}
	now := message.Expiry.Add(-time.Hour)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if err := Verify(message, signatures[:4], active, now); err != nil {
			b.Fatal(err)
		}
	}
}
