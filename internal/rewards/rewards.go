package rewards

import (
	"errors"
	"math/big"
	"sort"
)

const (
	CoordinatorShareBPS uint64 = 250

	// FixedCoordinatorSeats and FixedCoordinatorQuorum describe the original
	// five-seat deployment, where a quorum of strictly more than two thirds of
	// the weight happens to be four of five equally weighted seats. They are no
	// longer the rule: a quorum is a fraction of committed stake, and the seat
	// count varies. They remain as the shape of that deployment, for fixtures
	// and for deployment tooling that still provisions five seats.
	FixedCoordinatorSeats  = 5
	FixedCoordinatorQuorum = 4

	// MinCoordinatorSeats is the smallest coordinator set that can tolerate one
	// faulty member under the stake-weighted threshold. It is Chainlink OCR's
	// operating point n = 3f + 1 at f = 1: below four, a quorum of strictly
	// more than two thirds of the staked weight leaves no room for a fault, so
	// the set is not fault tolerant however the stake is distributed.
	MinCoordinatorSeats = 4
)

var ratingBPS = map[uint8]uint64{0: 10000, 1: 7000, 2: 8500, 3: 10000, 4: 11000, 5: 12000}

type Closeout struct {
	Provider                                string
	InputTokens, OutputTokens               uint64
	Rating                                  uint8
	WithinTimeout, AcceptedLate, Successful bool
}

func Score(c Closeout) (uint64, error) {
	r, ok := ratingBPS[c.Rating]
	if !ok {
		return 0, errors.New("rating must be 0..5")
	}
	sla := uint64(0)
	if c.Successful && c.WithinTimeout {
		sla = 10000
	} else if c.Successful && c.AcceptedLate {
		sla = 8000
	}
	if ^uint64(0)-c.InputTokens < c.OutputTokens {
		return 0, errors.New("token usage overflow")
	}
	tokens := c.InputTokens + c.OutputTokens
	base := tokens / 1000
	if tokens%1000 != 0 {
		base++
	}
	if base == 0 {
		base = 1
	}
	value := new(big.Int).SetUint64(base)
	value.Mul(value, new(big.Int).SetUint64(r))
	value.Mul(value, new(big.Int).SetUint64(sla))
	value.Div(value, big.NewInt(100_000_000))
	if !value.IsUint64() {
		return 0, errors.New("score overflow")
	}
	return value.Uint64(), nil
}

type Allocation struct {
	Recipient string   `json:"recipient"`
	Amount    *big.Int `json:"amount"`
}

func Allocate(pool *big.Int, scores map[string]uint64) ([]Allocation, *big.Int, error) {
	if pool == nil || pool.Sign() < 0 {
		return nil, nil, errors.New("invalid pool")
	}
	var total uint64
	keys := make([]string, 0, len(scores))
	for k, v := range scores {
		if k == "" {
			return nil, nil, errors.New("empty recipient")
		}
		if ^uint64(0)-total < v {
			return nil, nil, errors.New("score overflow")
		}
		total += v
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if total == 0 {
		return nil, new(big.Int).Set(pool), nil
	}
	used := new(big.Int)
	out := make([]Allocation, 0, len(keys))
	for _, k := range keys {
		amount := new(big.Int).Mul(pool, new(big.Int).SetUint64(scores[k]))
		amount.Div(amount, new(big.Int).SetUint64(total))
		used.Add(used, amount)
		out = append(out, Allocation{Recipient: k, Amount: amount})
	}
	return out, new(big.Int).Sub(new(big.Int).Set(pool), used), nil
}
func Split(batch *big.Int) (coordinators, providers *big.Int) {
	coordinators = new(big.Int).Mul(batch, new(big.Int).SetUint64(CoordinatorShareBPS))
	coordinators.Div(coordinators, big.NewInt(10000))
	providers = new(big.Int).Sub(new(big.Int).Set(batch), coordinators)
	return
}
func Threshold(n int) int {
	if n <= 0 {
		return 0
	}
	return n*60/100 + 1
}
