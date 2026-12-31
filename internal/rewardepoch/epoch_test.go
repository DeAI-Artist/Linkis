package rewardepoch

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"strings"
	"testing"

	"github.com/P-HOW/linkis/internal/merkle"

	"github.com/P-HOW/linkis/internal/quorum"
)

func entry(recipient string) Entry {
	return Entry{Network: 666, ChainID: 31337, RewardContract: "0x" + strings.Repeat("1", 40), EpochStart: 20_000 * EpochDaySeconds, EpochEnd: 20_001 * EpochDaySeconds, BatchID: "0x" + strings.Repeat("2", 64), Recipient: recipient, Amount: "100", RewardType: 1}
}
func TestEpochFourOfFive(t *testing.T) {
	m, _ := New([]string{"a", "b", "c", "d", "e"})
	e, err := m.Propose(1, []Entry{entry("0x" + strings.Repeat("4", 40)), entry("0x" + strings.Repeat("3", 40))})
	if err != nil {
		t.Fatal(err)
	}
	if replay, err := m.Propose(1, []Entry{entry("0x" + strings.Repeat("3", 40)), entry("0x" + strings.Repeat("4", 40))}); err != nil || replay.Root != e.Root {
		t.Fatalf("idempotent proposal failed: %+v %v", replay, err)
	}
	if _, err := m.Propose(1, []Entry{entry("0x" + strings.Repeat("5", 40))}); err == nil {
		t.Fatal("conflicting proposal accepted")
	}
	for i, id := range []string{"a", "b", "c", "d"} {
		e, err = m.Vote(1, id, e.Root)
		if err != nil {
			t.Fatal(err)
		}
		if e.Finalized != (i == 3) {
			t.Fatalf("finalized at %d", i)
		}
	}
	if _, err := m.Propose(3, []Entry{entry("0x" + strings.Repeat("5", 40))}); err == nil {
		t.Fatal("epoch gap accepted")
	}
}

func TestDeactivateCoordinatorRemovesOnlyPendingRewardVote(t *testing.T) {
	manager, _ := New([]string{"a", "b", "c", "d", "e"})
	epoch, _ := manager.Propose(1, []Entry{entry("0x" + strings.Repeat("3", 40))})
	_, _ = manager.ReplayVote(1, "a", epoch.Root)
	manager.DeactivateCoordinator("a")
	for _, voter := range []string{"b", "c", "d"} {
		if current, err := manager.ReplayVote(1, voter, epoch.Root); err != nil || current.Finalized {
			t.Fatalf("three active votes finalized: %+v err=%v", current, err)
		}
	}
	finalized, err := manager.ReplayVote(1, "e", epoch.Root)
	if err != nil || !finalized.Finalized || strings.Join(finalized.Voters, ",") != "b,c,d,e" {
		t.Fatalf("active reward quorum=%+v err=%v", finalized, err)
	}
	manager.DeactivateCoordinator("b")
	stable, _ := manager.Get(1)
	if !stable.Finalized || strings.Join(stable.Voters, ",") != "b,c,d,e" {
		t.Fatalf("finalized reward evidence changed: %+v", stable)
	}
}

func BenchmarkDeactivateCoordinatorPendingRewardVote(b *testing.B) {
	b.ReportAllocs()
	for index := 0; index < b.N; index++ {
		manager, err := New([]string{"a", "b", "c", "d", "e"})
		if err != nil {
			b.Fatal(err)
		}
		epoch, err := manager.Propose(1, []Entry{entry("0x" + strings.Repeat("3", 40))})
		if err != nil {
			b.Fatal(err)
		}
		if voted, err := manager.ReplayVote(1, "a", epoch.Root); err != nil || voted.Finalized || strings.Join(voted.Voters, ",") != "a" {
			b.Fatalf("voted=%+v err=%v", voted, err)
		}
		manager.DeactivateCoordinator("a")
		if _, err := manager.ReplayVote(1, "a", epoch.Root); err == nil || err.Error() != "inactive voter" {
			b.Fatalf("deactivated vote error=%v", err)
		}
		current, err := manager.ReplayVote(1, "b", epoch.Root)
		if err != nil || current.Finalized || strings.Join(current.Voters, ",") != "b" {
			b.Fatalf("deactivated epoch=%+v err=%v", current, err)
		}
	}
}

func TestReplayWrongRootIsPrimaryAndLiveMismatchIsMutationFree(t *testing.T) {
	m, err := New([]string{"a", "b", "c", "d", "e"})
	if err != nil {
		t.Fatal(err)
	}
	epoch, err := m.Propose(1, []Entry{entry("0x" + strings.Repeat("3", 40))})
	if err != nil {
		t.Fatal(err)
	}
	wrong := "0x" + strings.Repeat("f", 64)

	// The live boundary validates before mutation. A failed request (including
	// one whose later L1 broadcast also fails) cannot reserve this actor's seat.
	if _, err := m.Vote(1, "a", wrong); err == nil || err.Error() != "reward root mismatch" {
		t.Fatalf("live wrong-root error=%v", err)
	}
	if voted, err := m.Vote(1, "a", epoch.Root); err != nil || strings.Join(voted.Voters, ",") != "a" {
		t.Fatalf("live correction=%+v err=%v", voted, err)
	}

	// Replay mirrors the L1 primary key: the first wrong root permanently owns
	// b's choice, and a later correct root is only equivocation evidence.
	if _, err := m.ReplayVote(1, "b", wrong); err == nil || err.Error() != "reward root mismatch" {
		t.Fatalf("replayed wrong-root error=%v", err)
	}
	if _, err := m.ReplayVote(1, "b", epoch.Root); err == nil || err.Error() != "equivocation" {
		t.Fatalf("replayed correction error=%v", err)
	}
	for _, voter := range []string{"c", "d"} {
		if current, err := m.ReplayVote(1, voter, epoch.Root); err != nil || current.Finalized {
			t.Fatalf("vote %s=%+v err=%v", voter, current, err)
		}
	}
	finalized, err := m.ReplayVote(1, "e", epoch.Root)
	if err != nil || !finalized.Finalized || strings.Join(finalized.Voters, ",") != "a,c,d,e" {
		t.Fatalf("finalized=%+v err=%v", finalized, err)
	}
}

func TestReplayReplacementPreservesPrimaryChoicesAndFinalizationRules(t *testing.T) {
	m, _ := New([]string{"a", "b", "c", "d", "e"})
	badEntry := entry("0x" + strings.Repeat("3", 40))
	badEntry.Amount = "101"
	bad, err := m.Propose(1, []Entry{badEntry})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.ReplayVote(1, "a", bad.Root); err != nil {
		t.Fatal(err)
	}
	correctEntry := badEntry
	correctEntry.Amount = "100"
	correctCandidate, _ := buildEpoch(1, []Entry{correctEntry})
	for _, voter := range []string{"b", "c"} {
		if _, err := m.ReplayVote(1, voter, correctCandidate.Root); err == nil || err.Error() != "reward root mismatch" {
			t.Fatalf("pre-replacement vote %s error=%v", voter, err)
		}
	}
	correct, err := m.ReplayReplaceProposal(1, []Entry{correctEntry})
	if err != nil || correct.Root == bad.Root || strings.Join(correct.Voters, ",") != "b,c" {
		t.Fatalf("replacement=%+v err=%v", correct, err)
	}
	if _, err := m.ReplayVote(1, "a", correct.Root); err == nil || err.Error() != "equivocation" {
		t.Fatalf("primary choice was reset: %v", err)
	}
	for _, voter := range []string{"d", "e"} {
		correct, err = m.ReplayVote(1, voter, correct.Root)
		if err != nil {
			t.Fatal(err)
		}
	}
	if !correct.Finalized || strings.Join(correct.Voters, ",") != "b,c,d,e" {
		t.Fatalf("correct replacement=%+v", correct)
	}
	if _, err := m.ReplayReplaceProposal(1, []Entry{badEntry}); err == nil || err.Error() != "finalized reward epoch cannot be replaced" {
		t.Fatalf("finalized replacement error=%v", err)
	}
	if _, err := m.ReplayReplaceProposal(2, []Entry{correctEntry}); err == nil {
		t.Fatal("replacement without an existing epoch accepted")
	}
}

func TestReplayReplacementWithExistingQuorumPersistsAtomically(t *testing.T) {
	m, _ := New([]string{"a", "b", "c", "d", "e"})
	badEntry := entry("0x" + strings.Repeat("3", 40))
	badEntry.Amount = "101"
	bad, _ := m.Propose(1, []Entry{badEntry})
	_, _ = m.ReplayVote(1, "a", bad.Root)
	correctEntry := badEntry
	correctEntry.Amount = "100"
	correctCandidate, _ := buildEpoch(1, []Entry{correctEntry})
	for _, voter := range []string{"b", "c", "d", "e"} {
		if _, err := m.ReplayVote(1, voter, correctCandidate.Root); err == nil || err.Error() != "reward root mismatch" {
			t.Fatalf("pre-replacement vote %s error=%v", voter, err)
		}
	}
	persistFailure := errors.New("persist failed")
	if _, err := m.ReplayReplaceProposalAtomic(1, []Entry{correctEntry}, func(Epoch) error { return persistFailure }); !errors.Is(err, persistFailure) {
		t.Fatalf("persist error=%v", err)
	}
	if current, _ := m.Get(1); current.Root != bad.Root || current.Finalized {
		t.Fatalf("failed atomic replacement mutated epoch: %+v", current)
	}
	var persisted Epoch
	finalized, err := m.ReplayReplaceProposalAtomic(1, []Entry{correctEntry}, func(epoch Epoch) error {
		persisted = epoch
		return nil
	})
	if err != nil || !finalized.Finalized || persisted.Root != correctCandidate.Root || strings.Join(finalized.Voters, ",") != "b,c,d,e" {
		t.Fatalf("finalized=%+v persisted=%+v err=%v", finalized, persisted, err)
	}
}

func TestInvalidEntry(t *testing.T) {
	e := entry("bad")
	if _, err := Leaf(e); err == nil {
		t.Fatal("invalid recipient accepted")
	}
}

func TestProposalCanonicalOrderAndDuplicateClaimRejection(t *testing.T) {
	recipient := "0x" + strings.Repeat("3", 40)
	first := entry(recipient)
	second := first
	second.BatchID = "0x" + strings.Repeat("4", 64)
	if manager, _ := New([]string{"a", "b", "c", "d"}); manager != nil {
		if _, err := manager.Propose(1, []Entry{first, second}); err == nil {
			t.Fatal("duplicate recipient/reward type claim accepted")
		}
	}
	upper := entry("0x" + strings.Repeat("A", 40))
	lower := upper
	lower.Recipient = strings.ToLower(lower.Recipient)
	one, _ := New([]string{"a", "b", "c", "d"})
	two, _ := New([]string{"a", "b", "c", "d"})
	rootOne, err := one.Propose(1, []Entry{upper, entry("0x" + strings.Repeat("b", 40))})
	if err != nil {
		t.Fatal(err)
	}
	rootTwo, err := two.Propose(1, []Entry{entry("0x" + strings.Repeat("b", 40)), lower})
	if err != nil || rootOne.Root != rootTwo.Root {
		t.Fatalf("case/order changed canonical root: %s %s %v", rootOne.Root, rootTwo.Root, err)
	}
}

func TestMembershipProofMatchesEpochRoot(t *testing.T) {
	m, _ := New([]string{"a", "b", "c", "d"})
	recipient := "0x" + strings.Repeat("3", 40)
	epoch, err := m.Propose(1, []Entry{entry(recipient), entry("0x" + strings.Repeat("4", 40))})
	if err != nil {
		t.Fatal(err)
	}
	proof, err := m.Proof(1, recipient, 1)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := hex.DecodeString(strings.TrimPrefix(epoch.Root, "0x"))
	leaf, _ := hex.DecodeString(strings.TrimPrefix(proof.Leaf, "0x"))
	siblings := make([][]byte, len(proof.Proof))
	for i, value := range proof.Proof {
		siblings[i], _ = hex.DecodeString(strings.TrimPrefix(value, "0x"))
	}
	if !merkle.Verify(root, leaf, siblings) {
		t.Fatal("membership proof failed")
	}
	if _, err := m.Proof(1, "missing", 1); err == nil {
		t.Fatal("missing entry proof returned")
	}
}

func TestOutboxPayloadStableAfterFifthVote(t *testing.T) {
	m, _ := New([]string{"a", "b", "c", "d", "e"})
	epoch, _ := m.Propose(1, []Entry{entry("0x" + strings.Repeat("3", 40))})
	for _, coordinator := range []string{"a", "b", "c", "d"} {
		epoch, _ = m.Vote(1, coordinator, epoch.Root)
	}
	fourVotes, err := OutboxPayload(epoch)
	if err != nil {
		t.Fatal(err)
	}
	epoch, _ = m.Vote(1, "e", epoch.Root)
	fiveVotes, err := OutboxPayload(epoch)
	if err != nil || string(fourVotes) != string(fiveVotes) || strings.Contains(string(fiveVotes), "\"a\"") {
		t.Fatalf("four=%s five=%s err=%v", fourVotes, fiveVotes, err)
	}
	if _, err := OutboxPayload(Epoch{}); err == nil {
		t.Fatal("non-finalized epoch accepted")
	}
}

func TestReplayExactFinalizedProposalIsIdempotent(t *testing.T) {
	m, err := New([]string{"a", "b", "c", "d", "e"})
	if err != nil {
		t.Fatal(err)
	}
	finalized, err := m.Propose(1, []Entry{entry("0x" + strings.Repeat("4", 40))})
	if err != nil {
		t.Fatal(err)
	}
	for _, voter := range []string{"a", "b", "c", "d"} {
		finalized, err = m.ReplayVote(1, voter, finalized.Root)
		if err != nil {
			t.Fatal(err)
		}
	}
	persisted := 0
	replayed, err := m.ReplayReplaceProposalAtomic(1, finalized.Entries, func(Epoch) error {
		persisted++
		return nil
	})
	if err != nil || !reflect.DeepEqual(replayed, finalized) || persisted != 0 {
		t.Fatalf("exact replay=%+v finalized=%+v persisted=%d err=%v", replayed, finalized, persisted, err)
	}
	conflict := append([]Entry(nil), finalized.Entries...)
	conflict[0].Amount = "2"
	if _, err := m.ReplayReplaceProposal(1, conflict); err == nil || !strings.Contains(err.Error(), "finalized") {
		t.Fatalf("conflicting finalized replay error=%v", err)
	}

	rollover, err := m.ProposeRollover(2)
	if err != nil {
		t.Fatal(err)
	}
	for _, voter := range []string{"a", "b", "c", "d"} {
		rollover, err = m.ReplayVote(2, voter, rollover.Root)
		if err != nil {
			t.Fatal(err)
		}
	}
	if exact, replayErr := m.ReplayReplaceProposal(2, nil); replayErr != nil || !reflect.DeepEqual(exact, rollover) {
		t.Fatalf("finalized rollover replay=%+v err=%v", exact, replayErr)
	}
}

func TestZeroScoreRolloverNeedsQuorumAndCannotBecomeEVMClaim(t *testing.T) {
	m, err := New([]string{"a", "b", "c", "d", "e"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.ProposeRollover(0); err == nil {
		t.Fatal("accepted zero rollover epoch")
	}
	epoch, err := m.ProposeRollover(1)
	if err != nil || len(epoch.Entries) != 0 || epoch.Root == "" || epoch.Finalized {
		t.Fatalf("rollover=%+v err=%v", epoch, err)
	}
	expected, err := RolloverRoot(1)
	if err != nil || epoch.Root != expected {
		t.Fatalf("root=%q expected=%q err=%v", epoch.Root, expected, err)
	}
	nextRoot, _ := RolloverRoot(2)
	if nextRoot == epoch.Root {
		t.Fatal("rollover root did not bind epoch ID")
	}
	if replay, err := m.ProposeRollover(1); err != nil || replay.Root != epoch.Root {
		t.Fatalf("rollover replay=%+v err=%v", replay, err)
	}
	if _, err := m.Propose(1, []Entry{entry("0x" + strings.Repeat("3", 40))}); err == nil {
		t.Fatal("claimable proposal replaced rollover")
	}
	for index, coordinator := range []string{"a", "b", "c", "d"} {
		epoch, err = m.Vote(1, coordinator, epoch.Root)
		if err != nil || epoch.Finalized != (index == 3) {
			t.Fatalf("vote %d epoch=%+v err=%v", index, epoch, err)
		}
	}
	if _, err := OutboxPayload(epoch); err == nil {
		t.Fatal("rollover exposed as an EVM reward-root payload")
	}
	if _, err := m.Proof(1, "0x"+strings.Repeat("3", 40), 1); err == nil {
		t.Fatal("rollover produced a claim membership proof")
	}
	if _, err := m.Propose(2, []Entry{entry("0x" + strings.Repeat("3", 40))}); err != nil {
		t.Fatal("rollover blocked the next claimable epoch:", err)
	}
}

func TestManagerValidationVotesAndSnapshots(t *testing.T) {
	if _, err := New(nil); err == nil {
		t.Fatal("accepted empty coordinator set")
	}
	m, err := New([]string{"a", "b", "c", "d", "e"})
	if err != nil {
		t.Fatal(err)
	}
	if next := m.NextID(); next != 1 {
		t.Fatalf("initial next epoch=%d", next)
	}
	if _, err := m.Propose(0, []Entry{entry("0x" + strings.Repeat("3", 40))}); err == nil {
		t.Fatal("accepted zero epoch")
	}
	if _, err := m.Propose(1, nil); err == nil {
		t.Fatal("accepted empty epoch")
	}
	e, err := m.Propose(1, []Entry{entry("0x" + strings.Repeat("3", 40))})
	if err != nil {
		t.Fatal(err)
	}
	if next := m.NextID(); next != 2 {
		t.Fatalf("next epoch after proposal=%d", next)
	}
	if _, err := m.Vote(2, "a", e.Root); err == nil {
		t.Fatal("accepted missing epoch vote")
	}
	if _, err := m.Vote(1, "a", "bad"); err == nil {
		t.Fatal("accepted mismatched root")
	}
	if _, err := m.Vote(1, "missing", e.Root); err == nil {
		t.Fatal("accepted unknown coordinator")
	}
	if _, err := m.Vote(1, "a", e.Root); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Vote(1, "b", e.Root); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Vote(1, "c", e.Root); err != nil {
		t.Fatal(err)
	}
	if pending, _ := m.Get(1); pending.Finalized {
		t.Fatal("three votes finalized fixed reward quorum")
	}
	if _, err := m.Vote(1, "d", e.Root); err != nil {
		t.Fatal(err)
	}
	got, ok := m.Get(1)
	if !ok || !got.Finalized || len(got.Voters) != 4 {
		t.Fatalf("epoch=%+v ok=%v", got, ok)
	}
	got.Entries[0].Amount = "mutated"
	got.Voters[0] = "mutated"
	if fresh, _ := m.Get(1); fresh.Entries[0].Amount != "100" || fresh.Voters[0] == "mutated" {
		t.Fatal("epoch snapshot aliases manager")
	}
	if _, ok := m.Get(99); ok {
		t.Fatal("found missing epoch")
	}
	if list := m.List(); len(list) != 1 || list[0].ID != 1 {
		t.Fatalf("list=%+v", list)
	}
}

func TestRewardEpochFourActiveSeatsStillRequireAllFour(t *testing.T) {
	// Revocation leaves four live seats but must not lower what finalizing an
	// epoch costs: the quorum is a fraction of committed weight, and the
	// revoked seat's weight stays in that total.
	m, err := New([]string{"a", "b", "c", "d", "e"})
	if err != nil {
		t.Fatal(err)
	}
	m.DeactivateCoordinator("e")
	epoch, err := m.Propose(1, []Entry{entry("0x" + strings.Repeat("3", 40))})
	if err != nil {
		t.Fatal(err)
	}
	for _, coordinator := range []string{"a", "b", "c"} {
		epoch, err = m.Vote(1, coordinator, epoch.Root)
		if err != nil || epoch.Finalized {
			t.Fatalf("three votes finalized after fifth-seat revocation: %+v err=%v", epoch, err)
		}
	}
	epoch, err = m.Vote(1, "d", epoch.Root)
	if err != nil || !epoch.Finalized {
		t.Fatalf("fourth active seat did not finalize: %+v err=%v", epoch, err)
	}
}

func TestVoteAtomicRollsBackThresholdVoteOnPersistenceFailure(t *testing.T) {
	m, _ := New([]string{"a", "b", "c", "d", "e"})
	epoch, _ := m.Propose(1, []Entry{entry("0x" + strings.Repeat("3", 40))})
	for _, coordinator := range []string{"a", "b", "c"} {
		epoch, _ = m.Vote(1, coordinator, epoch.Root)
	}
	failure := errors.New("outbox unavailable")
	if _, err := m.VoteAtomic(1, "d", epoch.Root, func(Epoch) error { return failure }); !errors.Is(err, failure) {
		t.Fatalf("atomic vote error=%v", err)
	}
	stored, _ := m.Get(1)
	if stored.Finalized || len(stored.Voters) != 3 {
		t.Fatalf("failed persistence exposed threshold vote: %+v", stored)
	}
	if finalized, err := m.Vote(1, "d", epoch.Root); err != nil || !finalized.Finalized {
		t.Fatalf("retry did not finalize: %+v %v", finalized, err)
	}
}

func TestLeafValidation(t *testing.T) {
	valid := entry("0x" + strings.Repeat("3", 40))
	maximum := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), ClaimAmountBits), big.NewInt(1))
	overflow := new(big.Int).Add(new(big.Int).Set(maximum), big.NewInt(1))
	cases := []Entry{
		{},
		func() Entry { e := valid; e.RewardContract = "bad"; return e }(),
		func() Entry { e := valid; e.Recipient = "bad"; return e }(),
		func() Entry { e := valid; e.BatchID = "bad"; return e }(),
		func() Entry { e := valid; e.Amount = "nope"; return e }(),
		func() Entry { e := valid; e.Amount = "0"; return e }(),
		func() Entry { e := valid; e.Amount = overflow.String(); return e }(),
		func() Entry { e := valid; e.Amount = new(big.Int).Lsh(big.NewInt(1), 256).String(); return e }(),
		func() Entry { e := valid; e.EpochStart++; return e }(),
		func() Entry { e := valid; e.EpochEnd++; return e }(),
		func() Entry { e := valid; e.EpochEnd = e.EpochStart + 4*EpochDaySeconds; return e }(),
	}
	for i, candidate := range cases {
		if _, err := Leaf(candidate); err == nil {
			t.Fatalf("case %d accepted", i)
		}
	}
	if leaf, err := Leaf(valid); err != nil || len(leaf) != 32 {
		t.Fatalf("leaf len=%d err=%v", len(leaf), err)
	}
	maximumEntry := valid
	maximumEntry.Amount = maximum.String()
	if leaf, err := Leaf(maximumEntry); err != nil || len(leaf) != 32 {
		t.Fatalf("uint128 maximum leaf len=%d err=%v", len(leaf), err)
	}
	if err := ValidateClaimAmount(maximum.String()); err != nil {
		t.Fatalf("uint128 maximum rejected: %v", err)
	}
	if err := ValidateClaimAmount(overflow.String()); err == nil {
		t.Fatal("uint128 maximum plus one accepted")
	}
	for _, days := range []uint64{1, 2, 3} {
		candidate := valid
		candidate.EpochEnd = candidate.EpochStart + days*EpochDaySeconds
		if _, err := Leaf(candidate); err != nil {
			t.Fatalf("rejected valid %d-day UTC reward window: %v", days, err)
		}
	}
}

func FuzzLeafUTCRewardWindow(f *testing.F) {
	for _, seed := range []struct {
		days uint8
		skew uint32
	}{{1, 0}, {3, 0}, {4, 0}, {1, 1}} {
		f.Add(seed.days, seed.skew)
	}
	f.Fuzz(func(t *testing.T, days uint8, skew uint32) {
		candidate := entry("0x" + strings.Repeat("3", 40))
		candidate.EpochStart += uint64(skew) % EpochDaySeconds
		candidate.EpochEnd = candidate.EpochStart + uint64(days)*EpochDaySeconds
		_, err := Leaf(candidate)
		valid := skew%uint32(EpochDaySeconds) == 0 && days >= 1 && days <= 3
		if valid != (err == nil) {
			t.Fatalf("days=%d skew=%d valid=%v err=%v", days, skew, valid, err)
		}
	})
}
func benchmarkRewardEntries(b *testing.B, count int) {
	entries := make([]Entry, count)
	for i := range entries {
		entries[i] = entry(fmt.Sprintf("0x%040x", i+1))
		entries[i].BatchID = fmt.Sprintf("0x%064x", i+1)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		m, _ := New([]string{"a", "b", "c", "d", "e"})
		_, _ = m.Propose(1, entries)
	}
}

func BenchmarkRewardEntries10K(b *testing.B)  { benchmarkRewardEntries(b, 10_000) }
func BenchmarkRewardEntries100K(b *testing.B) { benchmarkRewardEntries(b, 100_000) }

func BenchmarkReplayWrongRootPrimaryWins(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		m, err := New([]string{"a", "b", "c", "d", "e"})
		if err != nil {
			b.Fatal(err)
		}
		epoch, err := m.Propose(1, []Entry{entry("0x" + strings.Repeat("3", 40))})
		if err != nil {
			b.Fatal(err)
		}
		if _, err := m.ReplayVote(1, "a", "0x"+strings.Repeat("f", 64)); err == nil || err.Error() != "reward root mismatch" {
			b.Fatalf("wrong-root error=%v", err)
		}
		if _, err := m.ReplayVote(1, "a", epoch.Root); err == nil || err.Error() != "equivocation" {
			b.Fatalf("primary correction error=%v", err)
		}
	}
}

func BenchmarkReplayReplaceUnfinalizedProposal(b *testing.B) {
	badEntry := entry("0x" + strings.Repeat("3", 40))
	badEntry.Amount = "101"
	correctEntry := badEntry
	correctEntry.Amount = "100"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		m, err := New([]string{"a", "b", "c", "d", "e"})
		if err != nil {
			b.Fatal(err)
		}
		bad, err := m.Propose(1, []Entry{badEntry})
		if err != nil {
			b.Fatal(err)
		}
		if _, err := m.ReplayVote(1, "a", bad.Root); err != nil {
			b.Fatal(err)
		}
		correct, err := m.ReplayReplaceProposal(1, []Entry{correctEntry})
		if err != nil || correct.Root == bad.Root || correct.Finalized || len(correct.Voters) != 0 {
			b.Fatalf("replacement=%+v err=%v", correct, err)
		}
		if _, err := m.ReplayVote(1, "a", correct.Root); err == nil || err.Error() != "equivocation" {
			b.Fatalf("replaced primary correction error=%v", err)
		}
	}
}

func BenchmarkZeroScoreRolloverQuorum(b *testing.B) {
	coordinators := []string{"a", "b", "c", "d", "e"}
	b.ResetTimer()
	for iteration := 0; iteration < b.N; iteration++ {
		manager, err := New(coordinators)
		if err != nil {
			b.Fatal(err)
		}
		epoch, err := manager.ProposeRollover(1)
		if err != nil || len(epoch.Entries) != 0 || epoch.Finalized {
			b.Fatalf("rollover=%+v err=%v", epoch, err)
		}
		for index, coordinator := range coordinators[:4] {
			epoch, err = manager.Vote(1, coordinator, epoch.Root)
			if err != nil || epoch.Finalized != (index == 3) {
				b.Fatalf("vote=%d epoch=%+v err=%v", index+1, epoch, err)
			}
		}
		if !epoch.Finalized || len(epoch.Voters) != 4 {
			b.Fatalf("rollover did not finalize: %+v", epoch)
		}
	}
}

func BenchmarkLeafUTCRewardWindow(b *testing.B) {
	value := entry("0x" + strings.Repeat("3", 40))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		leaf, err := Leaf(value)
		if err != nil || len(leaf) != 32 {
			b.Fatalf("leaf=%x err=%v", leaf, err)
		}
	}
}

func BenchmarkClaimAmountBoundaryValidation(b *testing.B) {
	maximum := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), ClaimAmountBits), big.NewInt(1))
	overflow := new(big.Int).Add(new(big.Int).Set(maximum), big.NewInt(1))
	b.Run("max-accepted", func(b *testing.B) {
		value := maximum.String()
		b.ReportAllocs()
		for range b.N {
			if err := ValidateClaimAmount(value); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("max-plus-one-rejected", func(b *testing.B) {
		value := overflow.String()
		b.ReportAllocs()
		for range b.N {
			if err := ValidateClaimAmount(value); err == nil {
				b.Fatal("overflow accepted")
			}
		}
	})
}

func TestRewardEpochFourSeatMembershipFinalizesOnThreeVotes(t *testing.T) {
	// A membership that commits four seats is Chainlink's n = 3f + 1 at f = 1,
	// where the threshold is 2f + 1 = 3. Demanding all four tolerated no
	// faulty seat at all.
	m, err := New([]string{"a", "b", "c", "d"})
	if err != nil {
		t.Fatal(err)
	}
	epoch, err := m.Propose(1, []Entry{entry("0x" + strings.Repeat("3", 40))})
	if err != nil {
		t.Fatal(err)
	}
	for _, coordinator := range []string{"a", "b"} {
		epoch, err = m.Vote(1, coordinator, epoch.Root)
		if err != nil || epoch.Finalized {
			t.Fatalf("two of four seats finalized: %+v err=%v", epoch, err)
		}
	}
	epoch, err = m.Vote(1, "c", epoch.Root)
	if err != nil || !epoch.Finalized {
		t.Fatalf("third of four seats did not finalize: %+v err=%v", epoch, err)
	}
}

func TestRewardEpochStakeWeightDecidesQuorumNotSeatCount(t *testing.T) {
	// Total 100, so the quorum is 67. The three light seats together weigh 30
	// and must not finalize an epoch without the staked majority, which a
	// seat-counting threshold would have allowed.
	set, err := quorum.NewWeightSet(11, 2024, map[string]uint64{"a": 70, "b": 10, "c": 10, "d": 10})
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewWeighted(set)
	if err != nil {
		t.Fatal(err)
	}
	epoch, err := m.Propose(1, []Entry{entry("0x" + strings.Repeat("3", 40))})
	if err != nil {
		t.Fatal(err)
	}
	for _, coordinator := range []string{"b", "c", "d"} {
		epoch, err = m.Vote(1, coordinator, epoch.Root)
		if err != nil || epoch.Finalized {
			t.Fatalf("three light seats finalized without the staked majority: %+v err=%v", epoch, err)
		}
	}
	epoch, err = m.Vote(1, "a", epoch.Root)
	if err != nil || !epoch.Finalized {
		t.Fatalf("the staked majority did not finalize: %+v err=%v", epoch, err)
	}
}
