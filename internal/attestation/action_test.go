package attestation

import (
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/P-HOW/linkis/internal/action"
)

// ActionVectorDigest is the digest of actionVector below. It was produced
// independently by ethers' TypedDataEncoder, not by the code under test, and
// contracts/test/action-gateway.ts asserts the gateway derives the same value
// from the same fields. Three implementations of one encoding agreeing is the
// only evidence that matters here: a mistake in the field order or in an
// address offset yields a digest every Coordinator computes identically and
// the gateway refuses, which looks like a quorum that will not form rather
// than like an encoding bug.
const ActionVectorDigest = "0xa47507fe04a30322213c61a8d649236a7a83e4394b6904087564dd183ba704b8"

func actionVector() action.Message {
	return action.Message{
		ProtocolVersion: action.ProtocolVersion,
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

func TestActionDigestMatchesTheIndependentlyDerivedVector(t *testing.T) {
	digest, err := ActionDigest(actionVector())
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	if got := "0x" + hex.EncodeToString(digest); got != ActionVectorDigest {
		t.Fatalf("digest=%s want=%s", got, ActionVectorDigest)
	}
}

// The gateway holds the quorum and the target honours the attestation, and
// only the first belongs in the EIP-712 domain. A cashout cannot tell these
// apart because its destination is the vault itself, so this is the one
// difference most likely to be collapsed back by a later change.
func TestActionDigestSeparatesTheGatewayFromTheTarget(t *testing.T) {
	base, err := ActionDigest(actionVector())
	if err != nil {
		t.Fatal(err)
	}
	movedGateway := actionVector()
	movedGateway.GatewayContract = "0x" + strings.Repeat("66", 20)
	moved, err := ActionDigest(movedGateway)
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(base) == hex.EncodeToString(moved) {
		t.Fatal("the gateway address does not bind the digest; a signature would be replayable at another gateway")
	}

	collapsed := actionVector()
	collapsed.GatewayContract = collapsed.TargetContract
	same, err := ActionDigest(collapsed)
	if err != nil {
		t.Fatal(err)
	}
	if hex.EncodeToString(same) == hex.EncodeToString(base) {
		t.Fatal("gateway and target are interchangeable in the digest")
	}
}

func TestActionSignatureRoundTripsToItsSigner(t *testing.T) {
	key := make([]byte, 32)
	key[31] = 9
	signer, err := NewSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	message := actionVector()
	now := message.Expiry.Add(-time.Hour)
	signature, err := signer.SignAction(message, now)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if len(signature) != 65 || (signature[64] != 27 && signature[64] != 28) {
		t.Fatalf("signature is not in the form the gateway recovers: len=%d v=%d", len(signature), signature[64])
	}
	address, err := RecoverActionAddress(message, signature)
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if address != signer.Address() {
		t.Fatalf("recovered=%s want=%s", address, signer.Address())
	}

	// A signature over one action must not recover the same signer for
	// another, or the gateway's replay guards would be the only thing
	// separating two attestations.
	other := message
	other.PayloadHash = "0x" + strings.Repeat("77", 32)
	if recovered, err := RecoverActionAddress(other, signature); err == nil && recovered == signer.Address() {
		t.Fatal("a signature authorised a payload it was not made over")
	}
}

func TestActionSigningRefusesWhatTheGatewayWouldReject(t *testing.T) {
	key := make([]byte, 32)
	key[31] = 9
	signer, err := NewSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	valid := actionVector()
	now := valid.Expiry.Add(-time.Hour)

	if _, err := signer.SignAction(valid, valid.Expiry); err == nil {
		t.Error("signed an action at its expiry")
	}
	if _, err := signer.SignAction(valid, valid.Expiry.Add(time.Second)); err == nil {
		t.Error("signed an expired action")
	}
	if _, err := signer.SignAction(valid, time.Time{}); err == nil {
		t.Error("signed an action without a clock")
	}

	for name, broken := range map[string]func(m *action.Message){
		"wrong protocol version": func(m *action.Message) { m.ProtocolVersion = "2" },
		"no source network":      func(m *action.Message) { m.SourceNetworkID = 0 },
		"no source height":       func(m *action.Message) { m.SourceL1Height = 0 },
		"negative source height": func(m *action.Message) { m.SourceL1Height = -1 },
		"short app hash":         func(m *action.Message) { m.SourceAppHash = "0x11" },
		"zero action id":         func(m *action.Message) { m.ActionID = "0x" + strings.Repeat("00", 32) },
		"zero payload hash":      func(m *action.Message) { m.PayloadHash = "0x" + strings.Repeat("00", 32) },
		"no nonce":               func(m *action.Message) { m.Nonce = 0 },
		"no target chain":        func(m *action.Message) { m.TargetChainID = 0 },
		"zero target":            func(m *action.Message) { m.TargetContract = "0x" + strings.Repeat("00", 20) },
		"zero gateway":           func(m *action.Message) { m.GatewayContract = "0x" + strings.Repeat("00", 20) },
		"uppercase target":       func(m *action.Message) { m.TargetContract = "0x" + strings.Repeat("AA", 20) },
		"unprefixed target":      func(m *action.Message) { m.TargetContract = strings.Repeat("44", 20) },
		"no expiry":              func(m *action.Message) { m.Expiry = time.Time{} },
	} {
		message := actionVector()
		broken(&message)
		if _, err := ActionDigest(message); err == nil {
			t.Errorf("%s: digested a message the gateway would reject", name)
		}
		if _, err := signer.SignAction(message, now); err == nil {
			t.Errorf("%s: signed a message the gateway would reject", name)
		}
	}
}

func TestActionRecoveryRefusesMalformedSignatures(t *testing.T) {
	message := actionVector()
	for name, signature := range map[string][]byte{
		"empty":        {},
		"short":        make([]byte, 64),
		"long":         make([]byte, 66),
		"zero v":       make([]byte, 65),
		"unnormalised": append(append([]byte{}, make([]byte, 64)...), 29),
	} {
		if _, err := RecoverActionAddress(message, signature); err == nil {
			t.Errorf("%s: accepted a signature the gateway cannot recover", name)
		}
	}
}
