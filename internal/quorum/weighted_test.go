package quorum

import (
	"fmt"
	"math"
	"sync"
	"testing"
)

func unitWeights(n int) map[string]uint64 {
	weights := make(map[string]uint64, n)
	for i := 0; i < n; i++ {
		weights[fmt.Sprintf("coordinator-%d", i)] = 1
	}
	return weights
}

func mustWeightSet(t testing.TB, weights map[string]uint64) *WeightSet {
	t.Helper()
	set, err := NewWeightSet(1, 9_753_607, weights)
	if err != nil {
		t.Fatalf("new weight set: %v", err)
	}
	return set
}

func mustAccumulator(t testing.TB, weights map[string]uint64) *WeightedVoteSet {
	t.Helper()
	votes, err := NewWeightedVoteSet(mustWeightSet(t, weights))
	if err != nil {
		t.Fatalf("new weighted vote set: %v", err)
	}
	return votes
}

// TestEqualWeightsReproduceTheFixedFourOfFive is the migration-safety check.
// The stake-weighted rule must be a generalisation of the threshold it
// replaces, not a change of behaviour at the configuration in use today.
func TestEqualWeightsReproduceTheFixedFourOfFive(t *testing.T) {
	set := mustWeightSet(t, unitWeights(5))
	if got := set.Quorum(); got != 4 {
		t.Fatalf("quorum over five equal coordinators is %d, want the 4 it replaces", got)
	}
	if got := set.Tolerated(); got != 1 {
		t.Fatalf("tolerated weight is %d, want 1", got)
	}
}

// TestQuorumIsChainlinksBFTThreshold checks the rule against OCR's own
// arithmetic. OCR operates at n = 3f + 1 with a quorum of ceil((n+f+1)/2),
// which reduces to 2f + 1. Expressed as weight over unit stakes, this rule must
// produce exactly that.
func TestQuorumIsChainlinksBFTThreshold(t *testing.T) {
	for f := uint64(1); f <= 8; f++ {
		n := 3*f + 1
		set := mustWeightSet(t, unitWeights(int(n)))
		wantOCR := 2*f + 1
		if got := set.Quorum(); got != wantOCR {
			t.Fatalf("n=%d (f=%d): quorum %d, want OCR's 2f+1 = %d", n, f, got, wantOCR)
		}
		// And it must be strictly more than two thirds of the total.
		if got := set.Quorum(); got*3 <= set.Total()*2 {
			t.Fatalf("n=%d: quorum %d is not strictly more than two thirds of %d", n, got, set.Total())
		}
		if got := set.Tolerated(); got != f {
			t.Fatalf("n=%d: tolerated %d, want f = %d", n, got, f)
		}
	}
}

// TestAHolderOfMoreThanOneThirdCanBlockEverything records a consequence of
// stake weighting that the fixed seat count did not have: the minimum number of
// coordinators needed is no longer a number, it depends on the distribution.
// One holder above a third is a liveness single point of failure.
func TestAHolderOfMoreThanOneThirdCanBlockEverything(t *testing.T) {
	// 34 of 100: above a third, far below two thirds.
	votes := mustAccumulator(t, map[string]uint64{
		"whale": 34, "a": 22, "b": 22, "c": 22,
	})
	if votes.Quorum() != 67 {
		t.Fatalf("quorum %d, want 67", votes.Quorum())
	}
	// Everyone except the large holder agrees, and it is still not enough.
	for _, id := range []string{"a", "b", "c"} {
		final, err := votes.Vote(id, "sha256:agreed")
		if err != nil {
			t.Fatalf("vote from %s: %v", id, err)
		}
		if final {
			t.Fatalf("66 of 100 weight finalized, but the quorum is %d", votes.Quorum())
		}
	}
	if weight := votes.Weight("sha256:agreed"); weight != 66 {
		t.Fatalf("accumulated weight %d, want 66", weight)
	}
	if _, final := votes.Final(); final {
		t.Fatal("a decision finalized without the large holder")
	}
	// Only its vote closes the gap, so withholding it halts the system.
	final, err := votes.Vote("whale", "sha256:agreed")
	if err != nil {
		t.Fatalf("vote from whale: %v", err)
	}
	if !final {
		t.Fatal("the full set did not finalize")
	}
}

// TestAHolderOfMoreThanTwoThirdsIsTheWholeL1 records the other end of the same
// consequence: above two thirds, one coordinator decides alone.
func TestAHolderOfMoreThanTwoThirdsIsTheWholeL1(t *testing.T) {
	votes := mustAccumulator(t, map[string]uint64{
		"whale": 70, "a": 10, "b": 10, "c": 10,
	})
	if votes.Quorum() != 67 {
		t.Fatalf("quorum %d, want 67", votes.Quorum())
	}
	final, err := votes.Vote("whale", "sha256:whatever-it-says")
	if err != nil {
		t.Fatalf("vote from whale: %v", err)
	}
	if !final {
		t.Fatal("a holder of 70 of 100 weight did not finalize on its own")
	}
	if voters := votes.Voters("sha256:whatever-it-says"); len(voters) != 1 {
		t.Fatalf("finalized with voters %v, want exactly the one holder", voters)
	}
}

// TestGoingOfflineNeverLowersTheThreshold carries over the stance the fixed
// threshold took: a smaller reachable set makes a decision unavailable, never
// cheaper to reach.
func TestGoingOfflineNeverLowersTheThreshold(t *testing.T) {
	votes := mustAccumulator(t, unitWeights(5))
	if votes.Quorum() != 4 {
		t.Fatalf("quorum %d, want 4", votes.Quorum())
	}
	votes.Deactivate("coordinator-3")
	votes.Deactivate("coordinator-4")
	if votes.Quorum() != 4 {
		t.Fatalf("quorum fell to %d after two coordinators were removed", votes.Quorum())
	}
	if votes.Total() != 5 {
		t.Fatalf("total weight changed to %d; the epoch snapshot must not move", votes.Total())
	}
	for _, id := range []string{"coordinator-0", "coordinator-1", "coordinator-2"} {
		if _, err := votes.Vote(id, "sha256:three"); err != nil {
			t.Fatalf("vote from %s: %v", id, err)
		}
	}
	if _, final := votes.Final(); final {
		t.Fatal("three of five weight finalized after the other two were removed")
	}
	if _, err := votes.Vote("coordinator-3", "sha256:three"); err == nil {
		t.Fatal("a removed coordinator was allowed to vote")
	}
}

// TestADeactivatedVoteIsWithdrawnBeforeFinality mirrors the counted set: a
// choice made before the quorum was reached is withdrawn with the member.
func TestADeactivatedVoteIsWithdrawnBeforeFinality(t *testing.T) {
	votes := mustAccumulator(t, unitWeights(5))
	if _, err := votes.Vote("coordinator-0", "sha256:x"); err != nil {
		t.Fatalf("vote: %v", err)
	}
	if got := votes.Weight("sha256:x"); got != 1 {
		t.Fatalf("weight %d, want 1", got)
	}
	votes.Deactivate("coordinator-0")
	if got := votes.Weight("sha256:x"); got != 0 {
		t.Fatalf("weight %d after withdrawing the only vote, want 0", got)
	}
	// A finalized decision is immutable, voter evidence included.
	final := mustAccumulator(t, unitWeights(5))
	for _, id := range []string{"coordinator-0", "coordinator-1", "coordinator-2", "coordinator-3"} {
		if _, err := final.Vote(id, "sha256:done"); err != nil {
			t.Fatalf("vote: %v", err)
		}
	}
	if _, ok := final.Final(); !ok {
		t.Fatal("four of five did not finalize")
	}
	final.Deactivate("coordinator-0")
	if digest, ok := final.Final(); !ok || digest != "sha256:done" {
		t.Fatalf("finality was undone by removing a member: %q %v", digest, ok)
	}
	if got := final.Weight("sha256:done"); got != 4 {
		t.Fatalf("finalized weight changed to %d after a removal, want 4", got)
	}
}

func TestRepeatedVotesAndEquivocation(t *testing.T) {
	votes := mustAccumulator(t, unitWeights(5))
	for i := 0; i < 5; i++ {
		if _, err := votes.Vote("coordinator-0", "sha256:same"); err != nil {
			t.Fatalf("re-delivery %d was an error: %v", i, err)
		}
	}
	if got := votes.Weight("sha256:same"); got != 1 {
		t.Fatalf("five deliveries accumulated %d weight, want 1", got)
	}
	if _, err := votes.Vote("coordinator-0", "sha256:other"); err == nil {
		t.Fatal("one coordinator voted two contents without being caught")
	}
	if _, err := votes.Vote("stranger", "sha256:same"); err == nil {
		t.Fatal("a coordinator outside the weight set was allowed to vote")
	}
	if _, err := votes.Vote("coordinator-1", ""); err == nil {
		t.Fatal("an empty digest was accepted")
	}
}

func TestWeightSetConstructionRefusesUnusableSets(t *testing.T) {
	if _, err := NewWeightSet(1, 1, nil); err == nil {
		t.Fatal("an empty weight set was accepted")
	}
	if _, err := NewWeightSet(1, 1, map[string]uint64{"a": 0}); err == nil {
		t.Fatal("a coordinator with no stake was accepted as a voter")
	}
	if _, err := NewWeightSet(1, 1, map[string]uint64{"": 5}); err == nil {
		t.Fatal("an empty coordinator identity was accepted")
	}
	// A total above what consensus voting power can express is refused here,
	// rather than truncated when it reaches CometBFT.
	if _, err := NewWeightSet(1, 1, map[string]uint64{"a": MaxTotalWeight, "b": 1}); err == nil {
		t.Fatal("a total above the maximum consensus voting power was accepted")
	}
	if _, err := NewWeightSet(1, 1, map[string]uint64{"a": math.MaxUint64}); err == nil {
		t.Fatal("a weight above the maximum consensus voting power was accepted")
	}
	// The boundary itself is usable.
	set, err := NewWeightSet(1, 1, map[string]uint64{"a": MaxTotalWeight})
	if err != nil {
		t.Fatalf("the maximum expressible total was refused: %v", err)
	}
	if set.Quorum() <= set.Total()*2/3 {
		t.Fatalf("quorum %d is not above two thirds of %d", set.Quorum(), set.Total())
	}
}

func TestWeightSetDigestIdentifiesTheExactMembershipAndWeights(t *testing.T) {
	base := map[string]uint64{"a": 10, "b": 20, "c": 30}
	first := mustWeightSet(t, base)
	second := mustWeightSet(t, map[string]uint64{"c": 30, "a": 10, "b": 20})
	firstDigest, err := first.Digest()
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	secondDigest, err := second.Digest()
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	if firstDigest != secondDigest {
		t.Fatalf("the same set in a different map order digested differently: %q and %q", firstDigest, secondDigest)
	}
	moved, err := NewWeightSet(1, 9_753_607, map[string]uint64{"a": 11, "b": 20, "c": 30})
	if err != nil {
		t.Fatalf("new weight set: %v", err)
	}
	movedDigest, err := moved.Digest()
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	if movedDigest == firstDigest {
		t.Fatal("changing one coordinator's weight did not change the set digest")
	}
	// The epoch and the block it was read at are part of the identity, because
	// the same weights read at a different block are a different snapshot.
	later, err := NewWeightSet(2, 9_753_607, base)
	if err != nil {
		t.Fatalf("new weight set: %v", err)
	}
	laterDigest, err := later.Digest()
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	if laterDigest == firstDigest {
		t.Fatal("a different epoch produced the same set digest")
	}
	atAnotherBlock, err := NewWeightSet(1, 9_753_608, base)
	if err != nil {
		t.Fatalf("new weight set: %v", err)
	}
	atAnotherBlockDigest, err := atAnotherBlock.Digest()
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	if atAnotherBlockDigest == firstDigest {
		t.Fatal("a different snapshot block produced the same set digest")
	}
}

func TestUnequalWeightsFinalizeOnStakeNotOnHeadcount(t *testing.T) {
	// Three small holders outnumber two large ones, and still lose.
	votes := mustAccumulator(t, map[string]uint64{
		"large-1": 40, "large-2": 40, "small-1": 7, "small-2": 7, "small-3": 6,
	})
	if votes.Total() != 100 || votes.Quorum() != 67 {
		t.Fatalf("total %d quorum %d, want 100 and 67", votes.Total(), votes.Quorum())
	}
	for _, id := range []string{"small-1", "small-2", "small-3"} {
		if _, err := votes.Vote(id, "sha256:headcount"); err != nil {
			t.Fatalf("vote: %v", err)
		}
	}
	if _, final := votes.Final(); final {
		t.Fatal("a majority of coordinators by headcount finalized against the stake")
	}
	for _, id := range []string{"large-1", "large-2"} {
		if _, err := votes.Vote(id, "sha256:stake"); err != nil {
			t.Fatalf("vote: %v", err)
		}
	}
	// 80 of 100 is above the quorum, so the larger stake decides.
	digest, final := votes.Final()
	if !final || digest != "sha256:stake" {
		t.Fatalf("finalized %q %v, want the stake-weighted content", digest, final)
	}
}

func TestConcurrentWeightedVotes(t *testing.T) {
	votes := mustAccumulator(t, unitWeights(5))
	var wait sync.WaitGroup
	for round := 0; round < 4; round++ {
		for i := 0; i < 5; i++ {
			wait.Add(1)
			go func(i int) {
				defer wait.Done()
				if _, err := votes.Vote(fmt.Sprintf("coordinator-%d", i), "sha256:concurrent"); err != nil {
					t.Errorf("concurrent vote: %v", err)
				}
			}(i)
		}
	}
	wait.Wait()
	if got := votes.Weight("sha256:concurrent"); got != 5 {
		t.Fatalf("twenty deliveries from five coordinators accumulated %d weight, want 5", got)
	}
	if digest, final := votes.Final(); !final || digest != "sha256:concurrent" {
		t.Fatalf("final %q %v", digest, final)
	}
}

func TestCloneIsIndependentOfTheWeightedOriginal(t *testing.T) {
	votes := mustAccumulator(t, unitWeights(5))
	if _, err := votes.Vote("coordinator-0", "sha256:base"); err != nil {
		t.Fatalf("vote: %v", err)
	}
	clone := votes.Clone()
	for _, id := range []string{"coordinator-1", "coordinator-2", "coordinator-3"} {
		if _, err := clone.Vote(id, "sha256:base"); err != nil {
			t.Fatalf("vote on clone: %v", err)
		}
	}
	if _, final := clone.Final(); !final {
		t.Fatal("the clone did not finalize")
	}
	if _, final := votes.Final(); final {
		t.Fatal("finalizing the clone finalized the original")
	}
	if got := votes.Weight("sha256:base"); got != 1 {
		t.Fatalf("original weight %d, want 1", got)
	}
}

func TestWeightOfCountsEachSignerOnce(t *testing.T) {
	// A repeated signer must not accumulate weight, or any single member
	// could reach the quorum by signing the same thing several times.
	set, err := NewWeightSet(1, 1, map[string]uint64{"a": 40, "b": 30, "c": 30})
	if err != nil {
		t.Fatal(err)
	}
	if got := set.WeightOf([]string{"a", "a", "a", "a"}); got != 40 {
		t.Fatalf("repeated signer accumulated weight: got %d want 40", got)
	}
	if set.Reached([]string{"a", "a", "a"}) {
		t.Fatal("one member reached a quorum of 67 by repeating itself")
	}
}

func TestWeightOfIgnoresIdentitiesOutsideTheSet(t *testing.T) {
	// An invented signer must weigh nothing, so a caller cannot pad a
	// signature list up to the quorum with identities nobody committed.
	set, err := NewWeightSet(1, 1, map[string]uint64{"a": 40, "b": 30, "c": 30})
	if err != nil {
		t.Fatal(err)
	}
	if got := set.WeightOf([]string{"a", "stranger", "nobody"}); got != 40 {
		t.Fatalf("outsiders contributed weight: got %d want 40", got)
	}
	if set.Reached([]string{"a", "stranger", "nobody", "ghost"}) {
		t.Fatal("outsiders carried a signature list to quorum")
	}
}

func TestReachedIsStrictlyMoreThanTwoThirdsOfWeight(t *testing.T) {
	// Total 100, quorum 67: 66 is one short and must not pass, which is the
	// boundary a fixed signature count could not express.
	set, err := NewWeightSet(1, 1, map[string]uint64{"a": 34, "b": 33, "c": 33})
	if err != nil {
		t.Fatal(err)
	}
	if set.Quorum() != 67 {
		t.Fatalf("quorum is %d, want 67", set.Quorum())
	}
	if set.Reached([]string{"b", "c"}) {
		t.Fatal("66 of 100 weight reached the quorum")
	}
	if !set.Reached([]string{"a", "b"}) {
		t.Fatal("67 of 100 weight did not reach the quorum")
	}
}

func TestEqualWeightsRefusesADuplicateMember(t *testing.T) {
	// A repeated member would fold into one entry and shrink the total, so the
	// quorum would silently fall below what the caller asked for.
	if _, err := EqualWeights([]string{"a", "b", "c", "d", "d"}); err == nil {
		t.Fatal("duplicate member accepted")
	}
	set, err := EqualWeights([]string{"a", "b", "c", "d", "e"})
	if err != nil {
		t.Fatal(err)
	}
	if set.Total() != 5 || set.Quorum() != 4 {
		t.Fatalf("five equal seats gave total %d quorum %d, want 5 and 4", set.Total(), set.Quorum())
	}
}
