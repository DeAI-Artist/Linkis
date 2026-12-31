package chain

import (
	"math"
	"testing"
)

// A carried call is priced above the quote, so a rising base fee does not
// strand it and every later nonce of the seat behind it.
func TestCarryPriceLeavesHeadroomOverTheQuote(t *testing.T) {
	for _, quoted := range []uint64{1, 124_726, 929_000, 785_000_000_000} {
		if got := CarryPrice(quoted); got != quoted*2 {
			t.Fatalf("CarryPrice(%d) = %d, want %d", quoted, got, quoted*2)
		}
	}
	if got := CarryPrice(math.MaxUint64/2 + 1); got != math.MaxUint64 {
		t.Fatalf("an overflowing quote must saturate, got %d", got)
	}
}
