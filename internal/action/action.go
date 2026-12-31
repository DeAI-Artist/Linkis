// Package action carries the message a Coordinator quorum signs when it
// attests to something other than a payment.
//
// A cashout says "pay this recipient this amount". An action says only "at
// Linkis height H, whose app hash was A, payload P is authorized for target
// T", and leaves what P means entirely to T. The quorum never learns the
// payload and the gateway never executes it: an attestation is a fact a
// contract may choose to honour, not a call. That is the whole reason the
// payload is a hash here and not calldata -- a 4-of-n quorum that could
// assemble arbitrary calldata would be a general execution capability over
// every contract that trusts it, which is a far larger thing to hold than the
// right to state what the chain contained at a height.
//
// The type lives in its own package rather than beside the signing code
// because the ABCI application validates these messages and must not take a
// dependency on secp256k1 to do it.
package action

import (
	"encoding/hex"
	"strings"
	"time"
)

// Message is the EIP-712 payload. Field order is the order the struct is
// encoded in, and changing it changes every signature ever produced, so it
// matches contracts/contracts/ActionGateway.sol field for field.
type Message struct {
	ProtocolVersion string    `json:"protocol_version"`
	SourceNetworkID uint64    `json:"source_network_id"`
	SourceL1Height  int64     `json:"source_l1_height"`
	SourceAppHash   string    `json:"source_app_hash"`
	ActionID        string    `json:"action_id"`
	PayloadHash     string    `json:"payload_hash"`
	Nonce           uint64    `json:"nonce"`
	TargetChainID   uint64    `json:"target_chain_id"`
	TargetContract  string    `json:"target_contract"`
	Expiry          time.Time `json:"expiry"`

	// GatewayContract is the EIP-712 verifyingContract and is deliberately not
	// one of the encoded struct fields above. A cashout hides this distinction
	// because its destinationContract is the vault itself; here the gateway
	// that checks the quorum and the target that honours the attestation are
	// different addresses, and only the first one belongs in the domain
	// separator. Getting this backwards produces a digest that every
	// Coordinator agrees on and the gateway rejects.
	//
	// The domain's chainId is TargetChainID rather than a field of its own,
	// because the gateway requires targetChainId == block.chainid before it
	// looks at a signature at all.
	GatewayContract string `json:"gateway_contract"`
}

// ProtocolVersion is the only version the gateway accepts. It is a string in
// the message because it is encoded as a uint256 and the wire format for every
// other uint256 in this protocol is decimal text.
const ProtocolVersion = "1"

// Valid reports whether every field is present and in the one form the
// gateway will accept. It deliberately rejects rather than normalises: a
// Coordinator that signed a normalised variant of what it was given would
// produce a signature over something nobody asked it to attest.
func (m Message) Valid() bool {
	return m.validWithoutID() && nonZeroFixedBytes(m.ActionID, 32)
}

// validWithoutID checks everything except the action's own identity, because
// the identity is derived from the rest and so cannot be required while it is
// being computed.
func (m Message) validWithoutID() bool {
	return m.ProtocolVersion == ProtocolVersion &&
		m.SourceNetworkID != 0 &&
		m.SourceL1Height > 0 &&
		fixedBytes(m.SourceAppHash, 32) &&
		nonZeroFixedBytes(m.PayloadHash, 32) &&
		m.Nonce != 0 &&
		m.TargetChainID != 0 &&
		nonZeroFixedBytes(m.TargetContract, 20) &&
		nonZeroFixedBytes(m.GatewayContract, 20) &&
		!m.Expiry.IsZero()
}

// Expired reports whether the message may no longer be signed or submitted.
// The gateway compares expiry against the block timestamp, so a Coordinator
// that signs an already-expired message has produced a signature that can
// never be used -- which is a quieter failure than it sounds, because the
// quorum then never reaches threshold and nothing says why.
func (m Message) Expired(now time.Time) bool {
	return now.IsZero() || !now.Before(m.Expiry)
}

func fixedBytes(value string, size int) bool {
	if !strings.HasPrefix(value, "0x") || value != strings.ToLower(value) {
		return false
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(value, "0x"))
	return err == nil && len(raw) == size
}

func nonZeroFixedBytes(value string, size int) bool {
	if !fixedBytes(value, size) {
		return false
	}
	raw, _ := hex.DecodeString(strings.TrimPrefix(value, "0x"))
	for _, b := range raw {
		if b != 0 {
			return true
		}
	}
	return false
}
