package chain

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/P-HOW/linkis/internal/attestation"
)

// Reward-root publication.
//
// A settled reward epoch fixes a Merkle root on this chain. Recipients claim
// against that root on the asset layer, in RewardRootManager, which accepts a
// root only with signatures from stake holding two thirds of what it holds --
// the same rule a cashout meets. Publication follows the cashout's path step
// for step: a coordinator asks for the epoch to be published, the chain fixes
// the digest from the settled root and the request, every seat signs it with
// its stake key, and anyone may carry the result across.
//
// The asset-layer epoch id and nonce are named by the request rather than
// derived from this chain's epoch number. The contract keeps its own record of
// which ids and nonces it has seen, across every chain that has ever published
// to it, and this chain has no way to know that history; what it guarantees is
// that each of its own epochs is published at most once.

const (
	// KindRequestRootPublication asks for a settled epoch's root to be signed
	// for the asset layer.
	KindRequestRootPublication TxKind = "REQUEST_ROOT_PUBLICATION"
	// KindSignRootPublication adds one seat's signature to a publication.
	KindSignRootPublication TxKind = "SIGN_ROOT_PUBLICATION"

	publicationPrefix = "publications/"
)

// PublicationKey is where the publication of a settled epoch lives in state.
func PublicationKey(epoch uint64) string { return fmt.Sprintf("%s%020d", publicationPrefix, epoch) }

// RequestRootPublication asks for a settled epoch to be published.
type RequestRootPublication struct {
	// Epoch is this chain's settled epoch, whose root is published.
	Epoch uint64 `json:"epoch"`
	// EpochID and Nonce are the asset layer's identifiers for the root; each
	// may be used there once.
	EpochID             uint64 `json:"epoch_id"`
	EpochStart          uint64 `json:"epoch_start"`
	EpochEnd            uint64 `json:"epoch_end"`
	BatchID             Hash   `json:"batch_id"`
	Nonce               uint64 `json:"nonce"`
	ProtocolVersion     string `json:"protocol_version"`
	SourceNetworkID     uint64 `json:"source_network_id"`
	DestinationChainID  uint64 `json:"destination_chain_id"`
	DestinationContract string `json:"destination_contract"`
	// Expiry is in Unix milliseconds, like every other time on this chain.
	Expiry int64 `json:"expiry"`
}

func (RequestRootPublication) Kind() TxKind  { return KindRequestRootPublication }
func (RequestRootPublication) Roles() []Role { return []Role{RoleCoordinator} }

func (r RequestRootPublication) Validate() error {
	if r.Epoch == 0 || r.EpochID == 0 || r.Nonce == 0 {
		return errors.New("epoch, asset-layer epoch id and nonce are all numbered from one")
	}
	if r.EpochEnd <= r.EpochStart {
		return errors.New("a reward epoch must end after it starts")
	}
	if r.BatchID.IsZero() {
		return errors.New("a reward epoch needs its batch id")
	}
	if r.SourceNetworkID == 0 || r.DestinationChainID == 0 {
		return errors.New("source network and destination chain are required")
	}
	if _, err := normalizeEVMAddress(r.DestinationContract); err != nil {
		return fmt.Errorf("destination contract: %w", err)
	}
	return timestamp("publication expiry", r.Expiry)
}

// SignRootPublication is one seat's signature over a publication's digest, by
// the stake account the seat draws its power from.
type SignRootPublication struct {
	Epoch     uint64 `json:"epoch"`
	Seat      SeatID `json:"seat"`
	Signature Sig    `json:"signature"`
}

func (SignRootPublication) Kind() TxKind  { return KindSignRootPublication }
func (SignRootPublication) Roles() []Role { return []Role{RoleCoordinator} }

func (s SignRootPublication) Validate() error {
	if s.Epoch == 0 {
		return errors.New("reward epochs are numbered from one")
	}
	if _, err := (Seat{PubKey: string(s.Seat)}).VerifyKey(); err != nil {
		return fmt.Errorf("publication signer seat: %w", err)
	}
	if len(s.Signature) != EVMSignatureSize {
		return fmt.Errorf("publication signature must be %d bytes, got %d", EVMSignatureSize, len(s.Signature))
	}
	return nil
}

// RootPublication is a settled epoch on its way to the asset layer.
type RootPublication struct {
	Epoch               uint64 `json:"epoch"`
	Root                Hash   `json:"root"`
	EpochID             uint64 `json:"epoch_id"`
	EpochStart          uint64 `json:"epoch_start"`
	EpochEnd            uint64 `json:"epoch_end"`
	BatchID             Hash   `json:"batch_id"`
	Nonce               uint64 `json:"nonce"`
	ProtocolVersion     string `json:"protocol_version"`
	SourceNetworkID     uint64 `json:"source_network_id"`
	DestinationChainID  uint64 `json:"destination_chain_id"`
	DestinationContract string `json:"destination_contract"`
	Expiry              int64  `json:"expiry"`
	// SourceL1Height is the block that admitted the request.
	SourceL1Height uint64 `json:"source_l1_height"`
	// MessageHash is the EIP-712 digest the contract checks, fixed here from
	// the settled root and the request.
	MessageHash Hash `json:"message_hash"`
	// Signatures are kept in signing-address order, which the contract needs.
	Signatures []CashoutSignature `json:"signatures"`
	StakeTotal uint64             `json:"stake_total"`
	Claimable  bool               `json:"claimable"`
	// Totals is what the epoch's work adds up to, ABI-encoded for the reward
	// function, in hex. BatchID is its hash. Publications from before the
	// market have none.
	Totals string `json:"totals,omitempty"`
}

// Message is the publication as the asset layer's encoder takes it.
func (p RootPublication) Message() attestation.RewardRootMessage {
	return attestation.RewardRootMessage{
		ProtocolVersion: p.ProtocolVersion, SourceNetworkID: p.SourceNetworkID,
		EpochID: p.EpochID, EpochStart: p.EpochStart, EpochEnd: p.EpochEnd,
		BatchID: p.BatchID.String(), Root: p.Root.String(), Nonce: p.Nonce,
		DestinationChainID: p.DestinationChainID, DestinationContract: p.DestinationContract,
		Expiry: time.UnixMilli(p.Expiry).UTC().Truncate(time.Second),
	}
}

func applyRequestRootPublication(state *State, env txEnv, body RequestRootPublication) error {
	epoch, found, err := getRecord[RewardEpoch](state, rewardKey(body.Epoch))
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("reward epoch %d has not been settled", body.Epoch)
	}
	if _, found, err := getRecord[RootPublication](state, PublicationKey(body.Epoch)); err != nil {
		return err
	} else if found {
		return fmt.Errorf("reward epoch %d is already being published", body.Epoch)
	}
	contract, err := normalizeEVMAddress(body.DestinationContract)
	if err != nil {
		return err
	}
	record := RootPublication{
		Epoch: body.Epoch, Root: epoch.Root, EpochID: body.EpochID,
		EpochStart: body.EpochStart, EpochEnd: body.EpochEnd, BatchID: body.BatchID, Nonce: body.Nonce,
		ProtocolVersion: body.ProtocolVersion, SourceNetworkID: body.SourceNetworkID,
		DestinationChainID: body.DestinationChainID, DestinationContract: contract,
		Expiry: body.Expiry, SourceL1Height: env.height,
	}
	digest, err := attestation.RewardRootDigest(record.Message())
	if err != nil {
		return fmt.Errorf("reward-root digest: %w", err)
	}
	copy(record.MessageHash[:], digest)
	return putRecord(state, PublicationKey(body.Epoch), record)
}

func applySignRootPublication(state *State, env txEnv, body SignRootPublication) error {
	record, found, err := getRecord[RootPublication](state, PublicationKey(body.Epoch))
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("reward epoch %d has no publication to sign", body.Epoch)
	}
	if env.time > record.Expiry {
		return fmt.Errorf("publication of epoch %d expired at %d", body.Epoch, record.Expiry)
	}
	signatures, gathered, err := addStakeSignature(env, record.MessageHash, record.Signatures, body.Seat, body.Signature)
	if err != nil {
		return err
	}
	record.Signatures = signatures
	record.StakeTotal = env.stakeTotal
	record.Claimable = claimable(env, gathered)
	return putRecord(state, PublicationKey(body.Epoch), record)
}

// addStakeSignature adds one seat's signature over a digest to a set, and
// returns the set with the power it now carries against the current voting
// set. It is the rule a cashout's signatures follow, for anything else the
// asset layer accepts on the strength of the stake that signed it.
func addStakeSignature(env txEnv, digest Hash, existing []CashoutSignature, seatID SeatID,
	signature Sig) ([]CashoutSignature, uint64, error) {
	if env.seats == nil {
		return nil, 0, errors.New("the voting set is unknown")
	}
	seat, inSet := env.seats.Seat(seatID)
	if !inSet {
		return nil, 0, fmt.Errorf("seat %s holds no voting power, so its signature carries none", seatID.Short())
	}
	for _, already := range existing {
		if already.Seat == seatID {
			return nil, 0, fmt.Errorf("seat %s has already signed", seatID.Short())
		}
	}
	recovered, err := RecoverEVMAddress(digest[:], signature)
	if err != nil {
		return nil, 0, fmt.Errorf("signature: %w", err)
	}
	if recovered != seat.L2Address {
		return nil, 0, fmt.Errorf("signature recovers to %s, not seat %s's stake account %s",
			recovered, seatID.Short(), seat.L2Address)
	}
	out := append(append([]CashoutSignature(nil), existing...), CashoutSignature{
		Seat: seatID, Address: recovered, Signature: signature, Power: seat.Power,
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Address < out[j].Address })
	var gathered uint64
	for _, entry := range out {
		if current := env.seats.Power(entry.Seat); current > 0 {
			gathered += min64(entry.Power, current)
		}
	}
	return out, gathered, nil
}
