package action

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/P-HOW/linkis/internal/canonicaljson"
	"github.com/P-HOW/linkis/internal/quorum"
)

// One action, two digests, and they are not interchangeable.
//
// Digest below is what a Coordinator signs with its Ed25519 key so the chain
// itself can count the quorum: the chain holds the message and every
// Coordinator's registered public key, so it can verify this without knowing
// anything about secp256k1 or EIP-712.
//
// attestation.ActionDigest is the EIP-712 digest the same Coordinator signs
// with its secp256k1 key for the gateway. That one never enters consensus --
// the relayer collects those shares and the gateway counts them again on its
// own side.
//
// Two independent quorums over one message is the arrangement the cashout path
// already uses. It means neither side has to trust the other's arithmetic, and
// it is why a signature that satisfies the chain says nothing about whether the
// EVM will accept it.
type Status string

const (
	Created         Status = "CREATED"
	Attesting       Status = "ATTESTING"
	FinalizedL1     Status = "FINALIZED_ON_L1"
	SubmittedEVM    Status = "SUBMITTED_TO_EVM"
	ExecutedEVM     Status = "EXECUTED_ON_EVM"
	FailedRetryable Status = "FAILED_RETRYABLE"
	Expired         Status = "EXPIRED"
)

// FailureActionExpired is the one non-retryable failure. Everything else a
// relayer can hit is a reason to try again.
const FailureActionExpired = "action_expired"

// Submittable reports whether the relayer may still carry this action to the
// gateway. FailedRetryable stays eligible so a relayer that crashed between
// signing and submitting resumes; the three EVM-side states need observation
// rather than another submission.
func Submittable(status Status) bool {
	return status == FinalizedL1 || status == FailedRetryable
}

// CanonicalMessage lowercases the hex fields, checks every field is present
// and in range, and -- when an ID is supplied -- that the ID is the one this
// message derives. An action ID is a commitment to its content, so a caller
// cannot name an action whose payload it then changes.
func CanonicalMessage(message Message) (Message, error) {
	message.SourceAppHash = strings.ToLower(message.SourceAppHash)
	message.ActionID = strings.ToLower(message.ActionID)
	message.PayloadHash = strings.ToLower(message.PayloadHash)
	message.TargetContract = strings.ToLower(message.TargetContract)
	message.GatewayContract = strings.ToLower(message.GatewayContract)

	if message.ActionID == "" {
		// An unidentified message is still checked, minus the self-reference.
		if !message.validWithoutID() {
			return Message{}, errors.New("invalid action message")
		}
		return message, nil
	}
	if !message.Valid() {
		return Message{}, errors.New("invalid action message")
	}
	expected, err := DeriveActionID(message)
	if err != nil {
		return Message{}, err
	}
	if expected != message.ActionID {
		return Message{}, errors.New("action ID mismatch")
	}
	return message, nil
}

// DeriveActionID is the action's identity: the hash of everything else about
// it. The ID field is cleared before hashing, so deriving is idempotent and an
// ID can never be chosen independently of the payload, the target, the height
// or the gateway it names.
func DeriveActionID(message Message) (string, error) {
	subject := message
	subject.ActionID = ""
	raw, err := canonicaljson.Marshal(struct {
		Domain  string  `json:"domain"`
		Message Message `json:"message"`
	}{"linkis/action-id/v1", subject})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return "0x" + hex.EncodeToString(sum[:]), nil
}

// Digest is what a Coordinator signs with its Ed25519 key, and what the chain
// verifies to count the L1 quorum.
func Digest(message Message) ([]byte, error) {
	canonical, err := CanonicalMessage(message)
	if err != nil {
		return nil, err
	}
	raw, err := canonicaljson.Marshal(struct {
		Domain  string  `json:"domain"`
		Message Message `json:"message"`
	}{"linkis/action/v1", canonical})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	return sum[:], nil
}

// Signature is one Coordinator's L1 vote: an Ed25519 signature over Digest,
// identified by the Coordinator's actor ID. The EVM-facing secp256k1 shares
// are a different thing entirely and never enter this record -- the relayer
// collects those, and the gateway counts them on its own side.
type Signature struct {
	Signer string
	Value  []byte
}

// Verify checks an action against signers that carry no stake record, which is
// the equal-weight case of VerifyWeighted.
func Verify(message Message, signatures []Signature, active map[string]ed25519.PublicKey, now time.Time) error {
	ids := make([]string, 0, len(active))
	for id := range active {
		ids = append(ids, id)
	}
	weights, err := quorum.EqualWeights(ids)
	if err != nil {
		return err
	}
	return VerifyWeighted(message, signatures, active, weights, now)
}

// VerifyWeighted checks that an action carries a strict two-thirds majority of
// the staked weight in weights at the given time. The threshold does not
// follow the stake currently reachable: a revoked or offline holder makes this
// unavailable rather than easier to satisfy.
func VerifyWeighted(message Message, signatures []Signature, active map[string]ed25519.PublicKey, weights *quorum.WeightSet, now time.Time) error {
	if weights == nil {
		return errors.New("action attestation weight set required")
	}
	canonical, err := CanonicalMessage(message)
	if err != nil {
		return err
	}
	if canonical.ActionID == "" {
		return errors.New("invalid action ID")
	}
	if !now.Before(canonical.Expiry) {
		return errors.New("attestation expired")
	}
	digest, err := Digest(canonical)
	if err != nil {
		return err
	}
	ordered := append([]Signature(nil), signatures...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Signer < ordered[j].Signer })
	signers := make([]string, 0, len(ordered))
	last := ""
	for _, signature := range ordered {
		if signature.Signer == last {
			return errors.New("duplicate signer")
		}
		last = signature.Signer
		key, ok := active[signature.Signer]
		if !ok || len(key) != ed25519.PublicKeySize ||
			len(signature.Value) != ed25519.SignatureSize ||
			!ed25519.Verify(key, digest, signature.Value) {
			return errors.New("inactive signer or bad signature")
		}
		signers = append(signers, signature.Signer)
	}
	if !weights.Reached(signers) {
		return errors.New("signature threshold not reached")
	}
	return nil
}
