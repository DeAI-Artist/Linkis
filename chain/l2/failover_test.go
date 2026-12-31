package l2

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// TestReaderFailsOverOnlyWhenUnanswered: a 502 or a missing header from one
// endpoint sends the read to the next, and the next stays preferred; a
// revert is the network's answer and is returned without asking anyone else.
func TestReaderFailsOverOnlyWhenUnanswered(t *testing.T) {
	var brokenHits, healthyHits atomic.Int32
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		brokenHits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer broken.Close()
	lagging := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32000,"message":"header not found"}}`)
	}))
	defer lagging.Close()
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		healthyHits.Add(1)
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "eth_call") {
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":3,"message":"execution reverted"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":"0x10"}`)
	}))
	defer healthy.Close()

	reader, err := NewReader(broken.URL+", "+lagging.URL+","+healthy.URL, "0x9b3c3adf100258a2e4d3f9fb45065dc528651a11")
	if err != nil {
		t.Fatal(err)
	}
	if got := len(reader.Endpoints()); got != 3 {
		t.Fatalf("reader holds %d endpoints, want 3", got)
	}
	head, err := reader.Head(context.Background())
	if err != nil || head != 16 {
		t.Fatalf("head %d, err %v: the healthy endpoint should have answered", head, err)
	}
	// The healthy endpoint is now preferred: the broken one is not asked again.
	before := brokenHits.Load()
	if _, err := reader.Head(context.Background()); err != nil {
		t.Fatal(err)
	}
	if brokenHits.Load() != before {
		t.Fatal("a read went back to the endpoint that had just failed")
	}
	// A revert is an answer: nobody else is asked, and it is reported as one.
	calls := healthyHits.Load()
	_, _, err = reader.TotalBandwidth(context.Background(), 5)
	if err != nil {
		t.Fatalf("a revert read as an error rather than a missing function: %v", err)
	}
	if healthyHits.Load() != calls+1 || brokenHits.Load() != before {
		t.Fatal("a revert was retried on another endpoint")
	}
	if Unanswered(err) {
		t.Fatal("a revert was classed as no answer")
	}
}

// TestReaderLeavesAnEndpointThatRefusesForItsOwnReasons: an endpoint that has
// used up its plan, pruned the block asked about, or lost the state answers
// with a JSON-RPC error, not an HTTP failure. Each of these refusals was seen
// on a public Sepolia endpoint, and the first one, read as the chain's answer,
// pinned a replaying node to that endpoint for hours. The read must go on to
// a healthy endpoint, which then stays preferred.
func TestReaderLeavesAnEndpointThatRefusesForItsOwnReasons(t *testing.T) {
	for _, refusal := range []string{
		`{"code":-32001,"message":"You've reached the usage limit for your current plan. To continue with higher limits and uninterrupted access, please upgrade here"}`,
		`{"code":4444,"message":"pruned history unavailable: requested 12319485, earliest available 12340306"}`,
		`{"code":-32000,"message":"missing trie node 6b1c0e (path ) state 0x6b1c0e is not available"}`,
		`{"code":-32005,"message":"request rejected"}`,
		`{"code":-32000,"message":"Blast API is no longer available. Please update your integration"}`,
	} {
		var refusingHits atomic.Int32
		refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			refusingHits.Add(1)
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":`+refusal+`}`)
		}))
		healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":"0x10"}`)
		}))
		reader, err := NewReader(refusing.URL+","+healthy.URL, "0x9b3c3adf100258a2e4d3f9fb45065dc528651a11")
		if err != nil {
			t.Fatal(err)
		}
		if head, err := reader.Head(context.Background()); err != nil || head != 16 {
			t.Fatalf("refusal %s: head %d, err %v: the healthy endpoint should have answered", refusal, head, err)
		}
		before := refusingHits.Load()
		if _, err := reader.Head(context.Background()); err != nil {
			t.Fatal(err)
		}
		if refusingHits.Load() != before {
			t.Fatalf("refusal %s: a read went back to the refusing endpoint", refusal)
		}
		refusing.Close()
		healthy.Close()
	}
}

// TestRevertsAreNeverEndpointFaults: reverts carry the contract's own words,
// which may say "exceeds" or "limit"; those are the chain's answer and must
// not send a read around every endpoint.
func TestRevertsAreNeverEndpointFaults(t *testing.T) {
	for _, message := range []string{
		"execution reverted",
		"execution reverted: ERC20: transfer amount exceeds balance",
		"execution reverted: withdraw limit reached",
		"execution reverted: StakeVault: still unbonding",
	} {
		if endpointFault(3, message) {
			t.Fatalf("%q was read as an endpoint fault", message)
		}
	}
}

// TestLogsLeaveAnEndpointThatRefusesTheRange: a chain that had been down for
// three days could not start again, because the endpoint its seats preferred
// refused the long stretch of logs they owed as "invalid params", and that was
// read as the chain's answer. A log query cannot revert, so every refusal of
// one sends the read on.
func TestLogsLeaveAnEndpointThatRefusesTheRange(t *testing.T) {
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"invalid params","data":"Block range too large"}}`)
	}))
	defer refusing.Close()
	var ranges atomic.Int32
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ranges.Add(1)
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":[]}`)
	}))
	defer healthy.Close()
	reader, err := NewReader(refusing.URL+","+healthy.URL, "0x9b3c3adf100258a2e4d3f9fb45065dc528651a11")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Logs(context.Background(), 12370203, 12375202); err != nil {
		t.Fatalf("the healthy endpoint should have answered: %v", err)
	}
	if got := ranges.Load(); got != 5 {
		t.Fatalf("5000 blocks were read in %d requests, want 5 of 1000", got)
	}
}
