package quorum

import (
	"errors"
	"sort"
	"sync"

	"github.com/P-HOW/linkis/internal/rewards"
)

type VoteSet struct {
	mu        sync.RWMutex
	active    map[string]struct{}
	votes     map[string]string
	counts    map[string]int
	final     string
	threshold int
}

func New(active []string) (*VoteSet, error) {
	return NewFixed(active, rewards.Threshold(len(active)))
}

// NewFixed constructs a vote set whose threshold is independent of the
// currently available signer count. Protocol domains use this constructor so
// a revoked or offline fifth Coordinator cannot silently reduce 4-of-5 to
// 3-of-4. A threshold greater than the available set is deliberately allowed:
// the domain is then unavailable, rather than less secure.
func NewFixed(active []string, threshold int) (*VoteSet, error) {
	if threshold <= 0 {
		return nil, errors.New("invalid vote threshold")
	}
	set := &VoteSet{active: make(map[string]struct{}), votes: make(map[string]string), counts: make(map[string]int), threshold: threshold}
	for _, id := range active {
		if id == "" {
			return nil, errors.New("empty voter")
		}
		if _, ok := set.active[id]; ok {
			return nil, errors.New("duplicate voter")
		}
		set.active[id] = struct{}{}
	}
	if len(set.active) == 0 {
		return nil, errors.New("no voters")
	}
	return set, nil
}
func (v *VoteSet) Vote(voter, digest string) (bool, error) {
	if digest == "" {
		return false, errors.New("empty digest")
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if _, ok := v.active[voter]; !ok {
		return false, errors.New("inactive voter")
	}
	if old, ok := v.votes[voter]; ok {
		if old == digest {
			return v.final == digest, nil
		}
		return false, errors.New("equivocation")
	}
	v.votes[voter] = digest
	v.counts[digest]++
	if v.final == "" && v.counts[digest] >= v.threshold {
		v.final = digest
	}
	return v.final == digest, nil
}
func (v *VoteSet) Final() (string, bool) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.final, v.final != ""
}
func (v *VoteSet) Voters(digest string) []string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	out := []string{}
	for id, d := range v.votes {
		if d == digest {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}
func (v *VoteSet) Threshold() int { return v.threshold }

// Deactivate removes one fixed-seat voter and any primary choice it made
// before the threshold was reached. The protocol threshold is deliberately
// unchanged: losing a seat reduces availability, never 4-of-5 security. A
// result that already finalized is immutable and retains its historical voter
// evidence.
func (v *VoteSet) Deactivate(voter string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.final != "" {
		delete(v.active, voter)
		return
	}
	delete(v.active, voter)
	if digest, ok := v.votes[voter]; ok {
		delete(v.votes, voter)
		v.counts[digest]--
		if v.counts[digest] <= 0 {
			delete(v.counts, digest)
		}
	}
}

// Clone creates an independent vote set for transactional domain updates.
// Callers may mutate the clone and publish it only after every side effect has
// succeeded, without exposing a partially finalized quorum.
func (v *VoteSet) Clone() *VoteSet {
	v.mu.RLock()
	defer v.mu.RUnlock()
	copySet := &VoteSet{active: make(map[string]struct{}, len(v.active)), votes: make(map[string]string, len(v.votes)), counts: make(map[string]int, len(v.counts)), final: v.final, threshold: v.threshold}
	for id := range v.active {
		copySet.active[id] = struct{}{}
	}
	for id, digest := range v.votes {
		copySet.votes[id] = digest
	}
	for digest, count := range v.counts {
		copySet.counts[digest] = count
	}
	return copySet
}

// Rebased returns an independent vote set with every actor's immutable primary
// choice preserved, while recomputing finalization relative to a replacement
// proposal's expected digest. It is used only by replay state machines whose
// consensus journal permits replacing an unfinalized proposal.
func (v *VoteSet) Rebased(expected string) *VoteSet {
	copySet := v.Clone()
	copySet.final = ""
	if expected != "" && copySet.counts[expected] >= copySet.threshold {
		copySet.final = expected
	}
	return copySet
}
