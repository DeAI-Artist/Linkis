package chain

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/P-HOW/linkis/chain/l2"
)

// TestCheckingAnAnchorDoesNotReadItsSettledBlockAgain: a proposer builds an
// anchor and checks it, and every seat checks it again, round after round.
// What was read at a numbered, settled block does not change, so after the
// build nothing at that block is asked of the endpoint again; a failed read
// is not kept.
func TestCheckingAnAnchorDoesNotReadItsSettledBlockAgain(t *testing.T) {
	var hits atomic.Int32
	var failHashes atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var request struct {
			Method string `json:"method"`
			Params []any  `json:"params"`
		}
		_ = json.Unmarshal(raw, &request)
		switch request.Method {
		case "eth_blockNumber":
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":"0x64"}`)
		case "eth_getBlockByNumber":
			if failHashes.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			number := request.Params[0].(string)
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"hash":"%s","number":"%s"}}`, evmHash(uint64(len(number))), number)
		case "eth_getLogs":
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":[]}`)
		default:
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":3,"message":"execution reverted"}}`)
		}
	}))
	defer server.Close()
	reader, err := l2.NewReader(server.URL, testContract)
	if err != nil {
		t.Fatal(err)
	}
	source := NewAnchorSource(reader, 8)
	head := AnchorHead{Contract: testContract, Height: 50, Hash: evmHash(50)}
	anchor, err := source.Anchor(context.Background(), head, nil)
	if err != nil {
		t.Fatal(err)
	}
	if anchor.Height != 92 {
		t.Fatalf("anchored at %d, want the settled 92", anchor.Height)
	}
	built := hits.Load()
	for round := 0; round < 3; round++ {
		if err := source.CheckAnchor(head, nil, anchor); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
	}
	if got := hits.Load() - built; got != 0 {
		t.Fatalf("checking an anchor built a moment ago asked the endpoint %d more times", got)
	}

	// A read that failed is not kept: the next one asks again and succeeds.
	failHashes.Store(true)
	if _, err := source.blockHash(context.Background(), 93); err == nil {
		t.Fatal("a failed read came back without an error")
	}
	failHashes.Store(false)
	before := hits.Load()
	if _, err := source.blockHash(context.Background(), 93); err != nil {
		t.Fatalf("a read after a failure: %v", err)
	}
	if hits.Load() == before {
		t.Fatal("a failed read was kept and answered from memory")
	}
}
