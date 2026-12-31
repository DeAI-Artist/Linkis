package rewardepoch

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/P-HOW/linkis/internal/merkle"
	"github.com/P-HOW/linkis/internal/quorum"
	"github.com/P-HOW/linkis/internal/rewards"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const (
	// EpochDaySeconds is the fixed UTC reward-day duration. Reward epochs are
	// aligned to Unix UTC midnight and may recover at most three closed days.
	EpochDaySeconds     uint64 = 24 * 60 * 60
	MaximumEpochSeconds        = 3 * EpochDaySeconds
	// ClaimAmountBits binds the L1 Merkle leaf to RewardRootManager.Claim,
	// RewardDistributorV1 and VestingEscrow, whose amount fields are uint128.
	ClaimAmountBits = 128
)

type Entry struct {
	Network        uint64 `json:"network"`
	ChainID        uint64 `json:"chain_id"`
	RewardContract string `json:"reward_contract"`
	EpochStart     uint64 `json:"epoch_start"`
	EpochEnd       uint64 `json:"epoch_end"`
	BatchID        string `json:"batch_id"`
	Recipient      string `json:"recipient"`
	Amount         string `json:"amount"`
	RewardType     uint8  `json:"reward_type"`
}
type Epoch struct {
	ID        uint64   `json:"id"`
	Entries   []Entry  `json:"entries"`
	Root      string   `json:"root"`
	Finalized bool     `json:"finalized"`
	Voters    []string `json:"voters"`
}
type MembershipProof struct {
	Entry Entry    `json:"entry"`
	Root  string   `json:"root"`
	Leaf  string   `json:"leaf"`
	Proof []string `json:"proof"`
}
type Manager struct {
	mu           sync.RWMutex
	coordinators []string
	// weights is the committed stake weight of every seat, fixed for the
	// Manager's life. A revoked seat keeps its weight in the denominator, so
	// losing a seat cannot lower what finalizing an epoch costs.
	weights *quorum.WeightSet
	epochs  map[uint64]Epoch
	votes   map[uint64]*quorum.WeightedVoteSet
	lastID  uint64
}

// New opens a manager over a membership that carries no stake record, which is
// the equal-weight case of NewWeighted.
func New(coordinators []string) (*Manager, error) {
	if len(coordinators) < rewards.MinCoordinatorSeats {
		return nil, fmt.Errorf("reward epoch membership needs at least %d seats", rewards.MinCoordinatorSeats)
	}
	weights, err := quorum.EqualWeights(coordinators)
	if err != nil {
		return nil, err
	}
	return NewWeighted(weights)
}

// NewWeighted opens a manager whose epoch quorum is a strict two-thirds
// majority of the staked weight in weights, rather than a count of seats.
func NewWeighted(weights *quorum.WeightSet) (*Manager, error) {
	if weights == nil {
		return nil, errors.New("reward epoch weight set required")
	}
	return &Manager{coordinators: weights.Members(), weights: weights, epochs: map[uint64]Epoch{}, votes: map[uint64]*quorum.WeightedVoteSet{}}, nil
}

// newVoteSetLocked opens a vote set over the committed stake weights.
func (m *Manager) newVoteSetLocked() *quorum.WeightedVoteSet {
	set, err := quorum.NewWeightedVoteSet(m.weights)
	if err != nil {
		return nil
	}
	return set
}

// DeactivateCoordinator removes a revoked seat's choices from every pending
// epoch. The revoked seat's weight stays in the quorum denominator and
// finalized epoch evidence stays immutable.
func (m *Manager) DeactivateCoordinator(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	filtered := m.coordinators[:0]
	for _, candidate := range m.coordinators {
		if candidate != id {
			filtered = append(filtered, candidate)
		}
	}
	m.coordinators = filtered
	for epochID, votes := range m.votes {
		if epoch, ok := m.epochs[epochID]; ok && epoch.Finalized {
			continue
		}
		votes.Deactivate(id)
	}
}
func (m *Manager) Propose(id uint64, entries []Entry) (Epoch, error) {
	if id == 0 || len(entries) == 0 {
		return Epoch{}, errors.New("empty epoch")
	}
	epoch, err := buildEpoch(id, entries)
	if err != nil {
		return Epoch{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if existing, ok := m.epochs[id]; ok {
		if existing.Root == epoch.Root {
			return clone(existing), nil
		}
		return Epoch{}, errors.New("reward epoch conflict")
	}
	if id != m.lastID+1 {
		return Epoch{}, errors.New("epoch ID must increase exactly once")
	}
	m.epochs[id] = epoch
	m.votes[id] = m.newVoteSetLocked()
	m.lastID = id
	return clone(epoch), nil
}

func buildEpoch(id uint64, entries []Entry) (Epoch, error) {
	if id == 0 || len(entries) == 0 {
		return Epoch{}, errors.New("empty epoch")
	}
	normalized := append([]Entry(nil), entries...)
	sort.Slice(normalized, func(i, j int) bool { return entryKey(normalized[i]) < entryKey(normalized[j]) })
	leaves := make([][]byte, len(normalized))
	claimKeys := make(map[string]struct{}, len(normalized))
	for i, e := range normalized {
		leaf, err := Leaf(e)
		if err != nil {
			return Epoch{}, err
		}
		claimKey := strings.ToLower(e.Recipient) + "\x00" + strconv.FormatUint(uint64(e.RewardType), 10)
		if _, exists := claimKeys[claimKey]; exists {
			return Epoch{}, errors.New("duplicate reward claim entry")
		}
		claimKeys[claimKey] = struct{}{}
		leaves[i] = leaf
	}
	tree, err := merkle.New(leaves)
	if err != nil {
		return Epoch{}, err
	}
	return Epoch{ID: id, Entries: normalized, Root: "0x" + hex.EncodeToString(tree.Root())}, nil
}

// ProposeRollover advances the monotonically increasing reward-epoch sequence
// without creating a claimable Merkle leaf. It is intentionally separate from
// Propose: callers must first prove that one or more pending closeouts produced
// no eligible Provider score. The domain-separated root lets the fixed
// Coordinator quorum vote on that decision without publishing a claimable EVM
// reward root or assigning the undistributed Provider Pool to an arbitrary
// address.
func (m *Manager) ProposeRollover(id uint64) (Epoch, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if id == 0 {
		return Epoch{}, errors.New("empty epoch")
	}
	root, err := RolloverRoot(id)
	if err != nil {
		return Epoch{}, err
	}
	epoch := Epoch{ID: id, Root: root}
	if existing, ok := m.epochs[id]; ok {
		if existing.Root == root && len(existing.Entries) == 0 {
			return clone(existing), nil
		}
		return Epoch{}, errors.New("reward epoch conflict")
	}
	if id != m.lastID+1 {
		return Epoch{}, errors.New("epoch ID must increase exactly once")
	}
	m.epochs[id] = epoch
	m.votes[id] = m.newVoteSetLocked()
	m.lastID = id
	return clone(epoch), nil
}

// ReplayReplaceProposal replaces only an unfinalized L1 proposal. Actor vote
// choices remain primary across the replacement, but a quorum that applied to
// the old root cannot finalize the new root.
func (m *Manager) ReplayReplaceProposal(id uint64, entries []Entry) (Epoch, error) {
	return m.ReplayReplaceProposalAtomic(id, entries, nil)
}

// ReplayReplaceProposalAtomic publishes an immediately-finalized replacement
// only after its durable side effect succeeds. Immediate finalization is
// possible when four actors selected the replacement root before its proposal
// appeared in the ordered journal.
func (m *Manager) ReplayReplaceProposalAtomic(id uint64, entries []Entry, persist func(Epoch) error) (Epoch, error) {
	if len(entries) == 0 {
		return m.replayReplaceRollover(id, persist)
	}
	candidate, err := buildEpoch(id, entries)
	if err != nil {
		return Epoch{}, err
	}
	return m.replayReplace(id, candidate, persist)
}

func (m *Manager) replayReplaceRollover(id uint64, persist func(Epoch) error) (Epoch, error) {
	root, err := RolloverRoot(id)
	if err != nil {
		return Epoch{}, err
	}
	return m.replayReplace(id, Epoch{ID: id, Root: root}, persist)
}

func (m *Manager) replayReplace(id uint64, candidate Epoch, persist func(Epoch) error) (Epoch, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.epochs[id]
	if !ok {
		return Epoch{}, errors.New("reward epoch replacement requires existing proposal")
	}
	if sameEpochCandidate(existing, candidate) {
		return clone(existing), nil
	}
	if existing.Finalized {
		return Epoch{}, errors.New("finalized reward epoch cannot be replaced")
	}
	votes := m.votes[id].Rebased(candidate.Root)
	candidate.Voters = votes.Voters(candidate.Root)
	finalRoot, finalized := votes.Final()
	candidate.Finalized = finalized && finalRoot == candidate.Root
	if candidate.Finalized && persist != nil {
		if err := persist(clone(candidate)); err != nil {
			return Epoch{}, err
		}
	}
	m.votes[id] = votes
	m.epochs[id] = candidate
	return clone(candidate), nil
}

func sameEpochCandidate(left, right Epoch) bool {
	if left.ID != right.ID || left.Root != right.Root || len(left.Entries) != len(right.Entries) {
		return false
	}
	for index := range left.Entries {
		if left.Entries[index] != right.Entries[index] {
			return false
		}
	}
	return true
}

// RolloverRoot is a non-claimable Keccak-256 commitment to an empty reward
// epoch. Binding the epoch ID prevents a vote for one rollover from being
// confused with another even though neither epoch contains claim leaves.
func RolloverRoot(id uint64) (string, error) {
	if id == 0 {
		return "", errors.New("positive reward epoch ID required")
	}
	domain := []byte("linkis/reward-rollover/v1\x00")
	encoded := make([]byte, len(domain)+8)
	copy(encoded, domain)
	for index := 0; index < 8; index++ {
		encoded[len(domain)+7-index] = byte(id >> (index * 8))
	}
	return "0x" + hex.EncodeToString(merkle.Hash(encoded)), nil
}
func (m *Manager) Vote(id uint64, coordinator, root string) (Epoch, error) {
	return m.VoteAtomic(id, coordinator, root, nil)
}

// ReplayVote applies a vote that has already been ordered by L1. Unlike the
// live Vote boundary, the first root selected by a Coordinator is retained even
// when it does not match the proposal. L1 keeps that first vote at the primary
// reward_votes key and stores every later conflicting vote only as equivocation
// evidence, so replay must not let a later correct root reclaim the seat.
func (m *Manager) ReplayVote(id uint64, coordinator, root string) (Epoch, error) {
	return m.ReplayVoteAtomic(id, coordinator, root, nil)
}

// VoteAtomic publishes a newly-finalized epoch only after persist succeeds.
// The working quorum is cloned, so a failed outbox write cannot leave a hidden
// fourth vote or a finalized epoch without its publication message.
func (m *Manager) VoteAtomic(id uint64, coordinator, root string, persist func(Epoch) error) (Epoch, error) {
	return m.voteAtomic(id, coordinator, root, persist, false)
}

// ReplayVoteAtomic is the durable-side-effect variant of ReplayVote. A wrong
// root records only the immutable first choice and always returns
// "reward root mismatch"; it can never finalize an epoch or call persist.
func (m *Manager) ReplayVoteAtomic(id uint64, coordinator, root string, persist func(Epoch) error) (Epoch, error) {
	return m.voteAtomic(id, coordinator, root, persist, true)
}

func (m *Manager) voteAtomic(id uint64, coordinator, root string, persist func(Epoch) error, replay bool) (Epoch, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	epoch, ok := m.epochs[id]
	if !ok {
		return Epoch{}, errors.New("epoch not found")
	}
	if root != epoch.Root && !replay {
		return Epoch{}, errors.New("reward root mismatch")
	}
	if epoch.Finalized {
		// The first fixed threshold is immutable. Later L1 votes remain signed
		// journal evidence but cannot rewrite the finalized voter set or repeat
		// settlement side effects. Vote against a disposable clone so inactive
		// seats and historical primary equivocation are still rejected.
		working := m.votes[id].Clone()
		if _, err := working.Vote(coordinator, root); err != nil {
			return Epoch{}, err
		}
		if root != epoch.Root {
			return clone(epoch), errors.New("reward root mismatch")
		}
		return clone(epoch), nil
	}
	working := m.votes[id].Clone()
	final, err := working.Vote(coordinator, root)
	if err != nil {
		return Epoch{}, err
	}
	if root != epoch.Root {
		// Committing the working set before returning the mismatch is deliberate:
		// the signed L1 event is authoritative evidence of this actor's first
		// choice. The live Vote path above remains mutation-free on mismatch.
		m.votes[id] = working
		return clone(epoch), errors.New("reward root mismatch")
	}
	epoch.Voters = working.Voters(epoch.Root)
	newlyFinalized := !epoch.Finalized && final
	epoch.Finalized = final
	if newlyFinalized && persist != nil {
		if err := persist(clone(epoch)); err != nil {
			return Epoch{}, err
		}
	}
	m.votes[id] = working
	m.epochs[id] = epoch
	return clone(epoch), nil
}
func (m *Manager) Get(id uint64) (Epoch, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	e, ok := m.epochs[id]
	return clone(e), ok
}
func (m *Manager) List() []Epoch {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]uint64, 0, len(m.epochs))
	for id := range m.epochs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	out := make([]Epoch, 0, len(ids))
	for _, id := range ids {
		out = append(out, clone(m.epochs[id]))
	}
	return out
}
func (m *Manager) NextID() uint64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.lastID + 1
}
func (m *Manager) Proof(id uint64, recipient string, rewardType uint8) (MembershipProof, error) {
	m.mu.RLock()
	epoch, ok := m.epochs[id]
	m.mu.RUnlock()
	if !ok {
		return MembershipProof{}, errors.New("epoch not found")
	}
	leaves := make([][]byte, len(epoch.Entries))
	index := -1
	for i, entry := range epoch.Entries {
		leaf, err := Leaf(entry)
		if err != nil {
			return MembershipProof{}, err
		}
		leaves[i] = leaf
		if strings.EqualFold(entry.Recipient, recipient) && entry.RewardType == rewardType {
			if index != -1 {
				return MembershipProof{}, errors.New("ambiguous reward entry")
			}
			index = i
		}
	}
	if index < 0 {
		return MembershipProof{}, errors.New("reward entry not found")
	}
	tree, err := merkle.New(leaves)
	if err != nil {
		return MembershipProof{}, err
	}
	siblings, err := tree.Proof(index)
	if err != nil {
		return MembershipProof{}, err
	}
	proof := make([]string, len(siblings))
	for i, sibling := range siblings {
		proof[i] = "0x" + hex.EncodeToString(sibling)
	}
	return MembershipProof{Entry: epoch.Entries[index], Root: epoch.Root, Leaf: "0x" + hex.EncodeToString(leaves[index]), Proof: proof}, nil
}

// OutboxPayload removes vote-progress metadata from an already-finalized
// epoch. A fifth vote can remain in the signed journal after the 4-of-5
// threshold was first reached; the EVM publication message remains
// byte-identical when L1 is replayed after that harmless audit event.
func OutboxPayload(epoch Epoch) ([]byte, error) {
	if !epoch.Finalized || epoch.ID == 0 || epoch.Root == "" || len(epoch.Entries) == 0 {
		return nil, errors.New("finalized reward epoch required")
	}
	epoch = clone(epoch)
	epoch.Voters = nil
	return json.Marshal(epoch)
}
func Leaf(e Entry) ([]byte, error) {
	duration := e.EpochEnd - e.EpochStart
	if e.Network == 0 || e.ChainID == 0 || e.EpochEnd <= e.EpochStart || e.EpochStart%EpochDaySeconds != 0 || e.EpochEnd%EpochDaySeconds != 0 || duration < EpochDaySeconds || duration > MaximumEpochSeconds || e.Amount == "" || e.BatchID == "" {
		return nil, errors.New("invalid reward entry")
	}
	contract, err := address(e.RewardContract)
	if err != nil {
		return nil, err
	}
	recipient, err := address(e.Recipient)
	if err != nil {
		return nil, err
	}
	batch, err := bytes32(e.BatchID)
	if err != nil {
		return nil, err
	}
	amount, err := claimAmount(e.Amount)
	if err != nil {
		return nil, err
	}
	encoded := make([]byte, 32*9)
	putUint(encoded[0:32], new(big.Int).SetUint64(e.Network))
	putUint(encoded[32:64], new(big.Int).SetUint64(e.ChainID))
	copy(encoded[64+12:96], contract)
	putUint(encoded[96:128], new(big.Int).SetUint64(e.EpochStart))
	putUint(encoded[128:160], new(big.Int).SetUint64(e.EpochEnd))
	copy(encoded[160:192], batch)
	copy(encoded[192+12:224], recipient)
	putUint(encoded[224:256], amount)
	putUint(encoded[256:288], new(big.Int).SetUint64(uint64(e.RewardType)))
	return merkle.Hash(merkle.Hash(encoded)), nil
}

// ValidateClaimAmount is the cross-layer authority for a claimable reward
// leaf. The EVM ABI narrows the amount to uint128 before distribution and
// vesting, so accepting a wider L1 value would create an unclaimable root.
func ValidateClaimAmount(value string) error {
	_, err := claimAmount(value)
	return err
}

func claimAmount(value string) (*big.Int, error) {
	amount, ok := new(big.Int).SetString(value, 10)
	if !ok || amount.Sign() <= 0 || amount.BitLen() > ClaimAmountBits {
		return nil, errors.New("reward claim amount must fit uint128")
	}
	return amount, nil
}

func address(value string) ([]byte, error) {
	raw, err := hex.DecodeString(strings.TrimPrefix(value, "0x"))
	if err != nil || len(raw) != 20 {
		return nil, errors.New("invalid address")
	}
	return raw, nil
}
func bytes32(value string) ([]byte, error) {
	raw, err := hex.DecodeString(strings.TrimPrefix(value, "0x"))
	if err != nil || len(raw) != 32 {
		return nil, errors.New("invalid bytes32")
	}
	return raw, nil
}
func putUint(slot []byte, value *big.Int) { raw := value.Bytes(); copy(slot[32-len(raw):], raw) }
func entryKey(e Entry) string {
	return fmt.Sprintf("%020d\x00%020d\x00%s\x00%020d\x00%020d\x00%s\x00%s\x00%078s\x00%03d", e.Network, e.ChainID, strings.ToLower(e.RewardContract), e.EpochStart, e.EpochEnd, strings.ToLower(e.BatchID), strings.ToLower(e.Recipient), e.Amount, e.RewardType)
}
func clone(e Epoch) Epoch {
	e.Entries = append([]Entry(nil), e.Entries...)
	e.Voters = append([]string(nil), e.Voters...)
	return e
}
