package rewards

import (
	"math/big"
	"testing"
)

func TestScore(t *testing.T) {
	s, err := Score(Closeout{Provider: "p", InputTokens: 500, OutputTokens: 501, Rating: 5, WithinTimeout: true, Successful: true})
	if err != nil || s != 2 {
		t.Fatalf("score=%d err=%v", s, err)
	}
	s, _ = Score(Closeout{Successful: false})
	if s != 0 {
		t.Fatalf("failed score=%d", s)
	}
}

func TestScoreRejectsUsageOverflowAndUsesOverflowSafeCeiling(t *testing.T) {
	if _, err := Score(Closeout{InputTokens: ^uint64(0), OutputTokens: 1, Successful: true, WithinTimeout: true}); err == nil {
		t.Fatal("overflowing token usage accepted")
	}
	for _, test := range []struct {
		tokens uint64
		want   uint64
	}{{0, 1}, {1, 1}, {999, 1}, {1000, 1}, {1001, 2}, {^uint64(0), (^uint64(0))/1000 + 1}} {
		got, err := Score(Closeout{InputTokens: test.tokens, Rating: 3, Successful: true, WithinTimeout: true})
		if err != nil || got != test.want {
			t.Fatalf("tokens=%d score=%d want=%d err=%v", test.tokens, got, test.want, err)
		}
	}
}
func TestAllocationConservation(t *testing.T) {
	pool := big.NewInt(101)
	a, d, err := Allocate(pool, map[string]uint64{"b": 1, "a": 2})
	if err != nil {
		t.Fatal(err)
	}
	sum := new(big.Int).Set(d)
	for _, x := range a {
		sum.Add(sum, x.Amount)
	}
	if sum.Cmp(pool) != 0 {
		t.Fatalf("sum=%s", sum)
	}
	if a[0].Recipient != "a" {
		t.Fatal("not sorted")
	}
}
func TestThreshold(t *testing.T) {
	if Threshold(5) != 4 {
		t.Fatalf("threshold=%d", Threshold(5))
	}
}
func TestRewardValidationSplitAndDust(t *testing.T) {
	if _, err := Score(Closeout{Rating: 6}); err == nil {
		t.Fatal("invalid rating accepted")
	}
	late, err := Score(Closeout{InputTokens: 2000, Rating: 3, Successful: true, AcceptedLate: true})
	if err != nil || late == 0 {
		t.Fatalf("late=%d err=%v", late, err)
	}
	if _, _, err := Allocate(nil, nil); err == nil {
		t.Fatal("nil pool accepted")
	}
	if _, _, err := Allocate(big.NewInt(1), map[string]uint64{"": 1}); err == nil {
		t.Fatal("empty recipient accepted")
	}
	if _, _, err := Allocate(big.NewInt(1), map[string]uint64{"a": ^uint64(0), "b": 1}); err == nil {
		t.Fatal("overflow accepted")
	}
	alloc, dust, err := Allocate(big.NewInt(7), map[string]uint64{"a": 0})
	if err != nil || len(alloc) != 0 || dust.Int64() != 7 {
		t.Fatalf("zero scores=%v %s %v", alloc, dust, err)
	}
	coordinators, providers := Split(big.NewInt(10000))
	if coordinators.Int64() != 250 || providers.Int64() != 9750 {
		t.Fatalf("split=%s/%s", coordinators, providers)
	}
	if Threshold(0) != 0 || Threshold(1) != 1 {
		t.Fatal("threshold boundary")
	}
}
func FuzzRewardConservation(f *testing.F) {
	f.Add(uint64(100), uint64(2), uint64(3))
	f.Fuzz(func(t *testing.T, pool, a, b uint64) {
		alloc, d, err := Allocate(new(big.Int).SetUint64(pool), map[string]uint64{"a": a, "b": b})
		if err != nil {
			return
		}
		sum := new(big.Int).Set(d)
		for _, x := range alloc {
			sum.Add(sum, x.Amount)
		}
		if sum.Uint64() != pool {
			t.Fatal("conservation")
		}
	})
}

func FuzzScoreUsageArithmetic(f *testing.F) {
	f.Add(uint64(0), uint64(0))
	f.Add(^uint64(0), uint64(0))
	f.Add(^uint64(0), uint64(1))
	f.Fuzz(func(t *testing.T, input, output uint64) {
		score, err := Score(Closeout{InputTokens: input, OutputTokens: output, Rating: 3, Successful: true, WithinTimeout: true})
		if ^uint64(0)-input < output {
			if err == nil {
				t.Fatal("overflow accepted")
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		tokens := input + output
		want := tokens / 1000
		if tokens%1000 != 0 {
			want++
		}
		if want == 0 {
			want = 1
		}
		if score != want {
			t.Fatalf("score=%d want=%d", score, want)
		}
	})
}

func BenchmarkAllocate100Providers(b *testing.B) {
	scores := make(map[string]uint64, 100)
	for i := 0; i < 100; i++ {
		scores[string(rune(i+1))] = uint64(i + 1)
	}
	pool := new(big.Int).Exp(big.NewInt(10), big.NewInt(24), nil)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, _, err := Allocate(pool, scores); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkScoreMaximumUsage(b *testing.B) {
	closeout := Closeout{InputTokens: ^uint64(0), Rating: 5, Successful: true, WithinTimeout: true}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := Score(closeout); err != nil {
			b.Fatal(err)
		}
	}
}
