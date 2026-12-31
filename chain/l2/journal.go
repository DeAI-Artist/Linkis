package l2

import (
	"context"
	"encoding/hex"
	"fmt"
	"math/big"

	"github.com/P-HOW/linkis/chain/journal"
)

var selectorJournal = selector("journal(uint256,uint256)")

// Journal reads the journal of a PledgeVault from an entry on, up to its end
// or most entries, as of a block.
func (r *Reader) Journal(ctx context.Context, contract string, first uint64, most int, height uint64) ([]journal.Entry, error) {
	raw, err := r.callContract(ctx, contract, fmt.Sprintf("%s%064x%064x", selectorJournal, first, most), height)
	if err != nil {
		if missingFunction(err) {
			// Before the contract was made there was nothing in it.
			return nil, nil
		}
		return nil, err
	}
	if len(raw) == 0 {
		return nil, nil
	}
	word := func(at int) *big.Int { return new(big.Int).SetBytes(raw[32*at : 32*at+32]) }
	if len(raw) < 64 || len(raw)%64 != 0 || word(0).Cmp(big.NewInt(32)) != 0 || word(1).Cmp(big.NewInt(int64(len(raw)/64-1))) != 0 {
		return nil, fmt.Errorf("%s answered %d bytes that are not a journal", contract, len(raw))
	}
	out := make([]journal.Entry, len(raw)/64-1)
	for index := range out {
		at := 2 + 2*index
		account := raw[32*at : 32*at+32]
		out[index] = journal.Entry{Account: "0x" + hex.EncodeToString(account[12:]), Total: word(at + 1).String()}
	}
	return out, nil
}
