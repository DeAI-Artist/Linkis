package quorum

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"

	"github.com/P-HOW/linkis/internal/canonicaljson"
)

// WeightUnitTokens is StakeVault.TOKENS_PER_BANDWIDTH: a coordinator's voting
// weight is its staked LINKIS divided by this, which is exactly the integer the
// stake contract already exposes through bandwidthOf. Reusing that unit rather
// than inventing a scaling rule is deliberate -- the consensus voting power and
// the observation weight are then the same number, so the two can never drift.
const WeightUnitTokens = "10000000000000000000"

// MaxTotalWeight is CometBFT's MaxTotalVotingPower, int64 max / 8. A weight set
// whose total exceeds it could not be expressed as consensus voting power, so
// it is refused here rather than accepted and silently truncated later.
const MaxTotalWeight uint64 = uint64(math.MaxInt64 / 8)

// WeightSet is the stake-weighted membership for one epoch.
//
// It is a snapshot, and that is the whole point. Voting weight comes from L2
// token balances, which are themselves what this quorum decides, so reading
// them live would be circular: a coordinator could vote its own weight up, and
// at genesis there would be no balances, no weight, and nothing could ever be
// finalized. Pinning the set to one L2 block and changing it only at an epoch
// boundary breaks that loop.
type WeightSet struct {
	epoch   uint64
	block   uint64
	weights map[string]uint64
	total   uint64
}

// NewWeightSet pins a weight set to the L2 block its stake was read at.
func NewWeightSet(epoch, block uint64, weights map[string]uint64) (*WeightSet, error) {
	if len(weights) == 0 {
		return nil, errors.New("weight set has no members")
	}
	set := &WeightSet{epoch: epoch, block: block, weights: make(map[string]uint64, len(weights))}
	for id, weight := range weights {
		if id == "" {
			return nil, errors.New("empty coordinator identity in weight set")
		}
		// A member with no stake can never contribute to a quorum, so admitting
		// it would only create the appearance of participation.
		if weight == 0 {
			return nil, fmt.Errorf("coordinator %s has no staked weight", id)
		}
		if weight > MaxTotalWeight-set.total {
			return nil, errors.New("total weight exceeds the maximum expressible consensus voting power")
		}
		set.weights[id] = weight
		set.total += weight
	}
	return set, nil
}

// Epoch is the epoch this set governs.
func (w *WeightSet) Epoch() uint64 { return w.epoch }

// Block is the L2 block height the stake was read at.
func (w *WeightSet) Block() uint64 { return w.block }

// Total is the whole epoch's staked weight.
func (w *WeightSet) Total() uint64 { return w.total }

// Quorum is the weight needed to finalize: strictly more than two thirds of the
// epoch's total.
//
// This is Chainlink OCR's BFT quorum expressed as weight. OCR operates at
// n = 3f + 1 with a quorum of ceil((n+f+1)/2), which reduces to 2f + 1, and
// 2f + 1 of 3f + 1 is strictly more than two thirds. CometBFT commits a block
// on the same fraction, so consensus and observation finalization run on one
// rule. With five equally staked coordinators it is 4, which is exactly the
// fixed threshold it replaces.
func (w *WeightSet) Quorum() uint64 { return w.total*2/3 + 1 }

// Tolerated is the weight that may be faulty or offline without stopping
// finalization.
func (w *WeightSet) Tolerated() uint64 { return w.total - w.Quorum() }

// Weight is one coordinator's weight, or zero if it is not a member.
func (w *WeightSet) Weight(id string) uint64 { return w.weights[id] }

// Members lists the coordinators in the set.
func (w *WeightSet) Members() []string {
	out := make([]string, 0, len(w.weights))
	for id := range w.weights {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

type weightSetDigestForm struct {
	Domain  string            `json:"domain"`
	Epoch   uint64            `json:"epoch"`
	Block   uint64            `json:"block"`
	Weights map[string]uint64 `json:"weights"`
}

// Digest identifies the exact set a vote was weighed against, so two nodes can
// prove they used the same membership and weights rather than assuming it.
func (w *WeightSet) Digest() (string, error) {
	raw, err := canonicaljson.Marshal(weightSetDigestForm{
		Domain:  "linkis/l1-weight-set/v1",
		Epoch:   w.epoch,
		Block:   w.block,
		Weights: w.weights,
	})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// WeightedVoteSet accumulates stake-weighted votes for one decision.
//
// It keeps the guarantees the counted set had. A repeated vote for the same
// content is a no-op rather than an error, so a vote may be delivered any
// number of times. One voter signing two contents is equivocation and is
// refused. And the threshold is computed from the epoch's total weight, never
// from the weight currently reachable, so a coordinator going offline makes the
// decision unavailable instead of cheaper to reach.
type WeightedVoteSet struct {
	mu       sync.RWMutex
	set      *WeightSet
	votes    map[string]string
	weights  map[string]uint64
	inactive map[string]struct{}
	final    string
}

// NewWeightedVoteSet starts an accumulator over one epoch's weight set.
func NewWeightedVoteSet(set *WeightSet) (*WeightedVoteSet, error) {
	if set == nil {
		return nil, errors.New("weight set required")
	}
	return &WeightedVoteSet{
		set:      set,
		votes:    make(map[string]string),
		weights:  make(map[string]uint64),
		inactive: make(map[string]struct{}),
	}, nil
}

// Vote records one coordinator's choice and reports whether the decision is now
// final on that content.
func (v *WeightedVoteSet) Vote(voter, digest string) (bool, error) {
	if digest == "" {
		return false, errors.New("empty digest")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	weight := v.set.Weight(voter)
	if weight == 0 {
		return false, errors.New("inactive voter")
	}
	if _, removed := v.inactive[voter]; removed {
		return false, errors.New("inactive voter")
	}
	if existing, voted := v.votes[voter]; voted {
		if existing == digest {
			return v.final == digest, nil
		}
		return false, errors.New("equivocation")
	}
	v.votes[voter] = digest
	v.weights[digest] += weight
	if v.final == "" && v.weights[digest] >= v.set.Quorum() {
		v.final = digest
	}
	return v.final == digest, nil
}

// Final is the finalized content, if the quorum has been reached.
func (v *WeightedVoteSet) Final() (string, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.final, v.final != ""
}

// Voters lists the coordinators that voted for one content.
func (v *WeightedVoteSet) Voters(digest string) []string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	out := []string{}
	for id, chosen := range v.votes {
		if chosen == digest {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// Weight is the weight accumulated for one content.
func (v *WeightedVoteSet) Weight(digest string) uint64 {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.weights[digest]
}

// Quorum is the weight needed, which does not move.
func (v *WeightedVoteSet) Quorum() uint64 { return v.set.Quorum() }

// Total is the epoch's total staked weight.
func (v *WeightedVoteSet) Total() uint64 { return v.set.Total() }

// Set is the weight set this accumulator weighs against.
func (v *WeightedVoteSet) Set() *WeightSet { return v.set }

// Deactivate removes one coordinator and any choice it made before the quorum
// was reached. The threshold is deliberately unchanged: losing a member reduces
// availability, never the fraction of stake required.
func (v *WeightedVoteSet) Deactivate(voter string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.inactive[voter] = struct{}{}
	if v.final != "" {
		return
	}
	digest, voted := v.votes[voter]
	if !voted {
		return
	}
	delete(v.votes, voter)
	weight := v.set.Weight(voter)
	if v.weights[digest] <= weight {
		delete(v.weights, digest)
		return
	}
	v.weights[digest] -= weight
}

// Clone creates an independent accumulator for transactional updates, so a
// caller may apply a vote and publish it only once every side effect succeeded.
func (v *WeightedVoteSet) Clone() *WeightedVoteSet {
	v.mu.RLock()
	defer v.mu.RUnlock()
	copySet := &WeightedVoteSet{
		set:      v.set,
		votes:    make(map[string]string, len(v.votes)),
		weights:  make(map[string]uint64, len(v.weights)),
		inactive: make(map[string]struct{}, len(v.inactive)),
		final:    v.final,
	}
	for id, digest := range v.votes {
		copySet.votes[id] = digest
	}
	for digest, weight := range v.weights {
		copySet.weights[digest] = weight
	}
	for id := range v.inactive {
		copySet.inactive[id] = struct{}{}
	}
	return copySet
}

// EqualWeights builds the weight set of a membership that carries no stake
// record, where every member weighs one. The quorum is then a strict
// two-thirds majority of the seat count, so the unweighted case is the same
// rule applied to equal weights rather than a second rule.
func EqualWeights(members []string) (*WeightSet, error) {
	weights := make(map[string]uint64, len(members))
	for _, id := range members {
		// A duplicated member would collapse into one weight entry and quietly
		// shrink the total, lowering the quorum the caller asked for.
		if _, seen := weights[id]; seen {
			return nil, errors.New("duplicate voter")
		}
		weights[id] = 1
	}
	return NewWeightSet(0, 0, weights)
}

// WeightOf sums the staked weight of signers. Each member counts once however
// often it appears, and an identity outside the set contributes nothing, so a
// caller cannot reach the quorum by repeating a signer or inventing one.
func (w *WeightSet) WeightOf(signers []string) uint64 {
	var total uint64
	counted := make(map[string]struct{}, len(signers))
	for _, id := range signers {
		if _, repeated := counted[id]; repeated {
			continue
		}
		counted[id] = struct{}{}
		total += w.weights[id]
	}
	return total
}

// Reached reports whether signers carry at least the quorum weight. This is
// the weighted replacement for comparing a signature count against a fixed
// threshold, which treated a large and a small holder as interchangeable.
func (w *WeightSet) Reached(signers []string) bool {
	return w.WeightOf(signers) >= w.Quorum()
}

// Rebased returns an independent vote set with every voter's immutable choice
// preserved, while recomputing finalization relative to a replacement
// proposal's expected digest. It is used only by replay state machines whose
// consensus journal permits replacing an unfinalized proposal.
func (v *WeightedVoteSet) Rebased(expected string) *WeightedVoteSet {
	copySet := v.Clone()
	copySet.final = ""
	if expected != "" && copySet.weights[expected] >= copySet.set.Quorum() {
		copySet.final = expected
	}
	return copySet
}
