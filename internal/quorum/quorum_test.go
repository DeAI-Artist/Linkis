package quorum

import (
	"sync"
	"testing"
)

func TestFourOfFive(t *testing.T) {
	v, _ := New([]string{"a", "b", "c", "d", "e"})
	for _, id := range []string{"a", "b", "c"} {
		final, err := v.Vote(id, "x")
		if err != nil || final {
			t.Fatalf("premature final=%v err=%v", final, err)
		}
	}
	final, err := v.Vote("d", "x")
	if err != nil || !final {
		t.Fatalf("final=%v err=%v", final, err)
	}
	if _, err := v.Vote("e", "y"); err != nil {
		t.Fatal(err)
	}
	if _, err := v.Vote("e", "x"); err == nil {
		t.Fatal("equivocation accepted")
	}
}
func TestConcurrentVotes(t *testing.T) {
	v, _ := New([]string{"a", "b", "c", "d", "e"})
	var wg sync.WaitGroup
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		wg.Add(1)
		go func(id string) { defer wg.Done(); _, _ = v.Vote(id, "x") }(id)
	}
	wg.Wait()
	if got, ok := v.Final(); !ok || got != "x" {
		t.Fatalf("final=%s ok=%v", got, ok)
	}
}

func TestValidationReplayAndVoters(t *testing.T) {
	for _, voters := range [][]string{nil, {""}, {"a", "a"}} {
		if _, err := New(voters); err == nil {
			t.Fatalf("accepted voters %q", voters)
		}
	}
	v, err := New([]string{"c", "a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	if v.Threshold() != 2 {
		t.Fatalf("threshold=%d", v.Threshold())
	}
	if _, err := v.Vote("a", ""); err == nil {
		t.Fatal("accepted empty digest")
	}
	if _, err := v.Vote("missing", "x"); err == nil {
		t.Fatal("accepted inactive voter")
	}
	for _, id := range []string{"c", "a", "b"} {
		if _, err := v.Vote(id, "x"); err != nil {
			t.Fatal(err)
		}
	}
	if final, err := v.Vote("a", "x"); err != nil || !final {
		t.Fatalf("replay final=%v err=%v", final, err)
	}
	if got := v.Voters("x"); len(got) != 3 || got[0] != "a" || got[2] != "c" {
		t.Fatalf("voters=%v", got)
	}
}

func TestFixedThresholdDoesNotDegradeWithUnavailableSeat(t *testing.T) {
	v, err := NewFixed([]string{"a", "b", "c", "d"}, 4)
	if err != nil || v.Threshold() != 4 {
		t.Fatalf("threshold=%d err=%v", v.Threshold(), err)
	}
	for _, id := range []string{"a", "b", "c"} {
		if final, voteErr := v.Vote(id, "root"); voteErr != nil || final {
			t.Fatalf("three votes finalized fixed quorum: final=%v err=%v", final, voteErr)
		}
	}
	if final, voteErr := v.Vote("d", "root"); voteErr != nil || !final {
		t.Fatalf("fourth vote did not finalize: final=%v err=%v", final, voteErr)
	}

	unavailable, err := NewFixed([]string{"a", "b", "c"}, 4)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b", "c"} {
		_, _ = unavailable.Vote(id, "root")
	}
	if _, finalized := unavailable.Final(); finalized {
		t.Fatal("three-member degraded set finalized")
	}
}
func BenchmarkVote4Of5(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		v, err := New([]string{"a", "b", "c", "d", "e"})
		if err != nil {
			b.Fatal(err)
		}
		for index, id := range []string{"a", "b", "c", "d"} {
			finalized, err := v.Vote(id, "x")
			if err != nil || finalized != (index == 3) {
				b.Fatalf("vote=%d finalized=%v err=%v", index+1, finalized, err)
			}
		}
		if digest, finalized := v.Final(); !finalized || digest != "x" || len(v.Voters("x")) != 4 {
			b.Fatalf("digest=%q finalized=%v voters=%v", digest, finalized, v.Voters("x"))
		}
	}
}

func TestCloneIsIndependent(t *testing.T) {
	original, _ := New([]string{"a", "b"})
	_, _ = original.Vote("a", "root")
	cloned := original.Clone()
	if _, err := cloned.Vote("b", "root"); err != nil {
		t.Fatal(err)
	}
	if _, final := original.Final(); final {
		t.Fatal("clone mutation finalized original vote set")
	}
}

func TestRebasedPreservesPrimaryChoicesAndRecomputesExpectedFinal(t *testing.T) {
	votes, err := NewFixed([]string{"a", "b", "c", "d", "e"}, 4)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = votes.Vote("a", "old")
	_, _ = votes.Vote("b", "new")
	_, _ = votes.Vote("c", "new")
	rebased := votes.Rebased("new")
	if got := rebased.Voters("new"); len(got) != 2 || got[0] != "b" || got[1] != "c" {
		t.Fatalf("rebased voters=%v", got)
	}
	if _, finalized := rebased.Final(); finalized {
		t.Fatal("two preserved votes finalized four-seat quorum")
	}
	if _, err := rebased.Vote("a", "new"); err == nil || err.Error() != "equivocation" {
		t.Fatalf("primary choice was reset: %v", err)
	}
	for _, voter := range []string{"d", "e"} {
		if _, err := rebased.Vote(voter, "new"); err != nil {
			t.Fatal(err)
		}
	}
	if digest, finalized := rebased.Final(); !finalized || digest != "new" {
		t.Fatalf("final=%q finalized=%v", digest, finalized)
	}
	if _, finalized := votes.Final(); finalized {
		t.Fatal("rebased votes mutated original")
	}
}

func BenchmarkVoteSetRebased(b *testing.B) {
	votes, _ := NewFixed([]string{"a", "b", "c", "d", "e"}, 4)
	_, _ = votes.Vote("a", "old")
	_, _ = votes.Vote("b", "new")
	_, _ = votes.Vote("c", "new")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = votes.Rebased("new")
	}
}

func TestDeactivateRemovesPendingVoteWithoutChangingFixedThreshold(t *testing.T) {
	votes, _ := NewFixed([]string{"a", "b", "c", "d", "e"}, 4)
	_, _ = votes.Vote("a", "root")
	votes.Deactivate("a")
	for _, voter := range []string{"b", "c", "d"} {
		if final, err := votes.Vote(voter, "root"); err != nil || final {
			t.Fatalf("three active votes finalized after revoke: final=%v err=%v", final, err)
		}
	}
	if _, err := votes.Vote("a", "root"); err == nil {
		t.Fatal("deactivated voter remained eligible")
	}
	if final, err := votes.Vote("e", "root"); err != nil || !final {
		t.Fatalf("four active votes did not finalize: final=%v err=%v", final, err)
	}
	if got := votes.Voters("root"); len(got) != 4 || got[0] != "b" {
		t.Fatalf("voters=%v", got)
	}

	finalized, _ := NewFixed([]string{"a", "b", "c", "d", "e"}, 4)
	for _, voter := range []string{"a", "b", "c", "d"} {
		_, _ = finalized.Vote(voter, "root")
	}
	finalized.Deactivate("a")
	if digest, ok := finalized.Final(); !ok || digest != "root" || len(finalized.Voters("root")) != 4 {
		t.Fatalf("finalized evidence was rewritten: digest=%q ok=%v voters=%v", digest, ok, finalized.Voters("root"))
	}
}

func BenchmarkVoteSetDeactivatePending(b *testing.B) {
	b.ReportAllocs()
	for index := 0; index < b.N; index++ {
		votes, _ := NewFixed([]string{"a", "b", "c", "d", "e"}, 4)
		_, _ = votes.Vote("a", "root")
		votes.Deactivate("a")
	}
}
