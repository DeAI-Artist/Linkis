package chain

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// relayNode is a node with one peer, the given server, and no seat endpoint
// that answers.
func relayNode(t *testing.T, peer string) *Node {
	t.Helper()
	founder := newHolder(t)
	node, err := NewNode(NodeConfig{Genesis: testGenesis(t, founder), Home: t.TempDir(), Listen: "127.0.0.1:0",
		EVMEndpoint: "http://127.0.0.1:9", Peers: []string{peer},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { node.Close() })
	if err := node.recover(); err != nil {
		t.Fatal(err)
	}
	return node
}

func heartbeats(t *testing.T, count int) []Tx {
	t.Helper()
	h := newHolder(t)
	out := make([]Tx, count)
	for nonce := range out {
		tx, err := NewTx(testChainID, h.signer(), uint64(nonce), &Heartbeat{Subject: "WORKER", ID: "w", At: int64(nonce + 1), Capacity: 1}, SignWithEd25519(h.priv))
		if err != nil {
			t.Fatal(err)
		}
		out[nonce] = tx
	}
	return out
}

type fakePeer struct {
	mu       sync.Mutex
	failures int // answers this many /txs requests with 503 first
	legacy   bool
	batches  int
	got      map[Hash]bool
}

func (p *fakePeer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if r.Header.Get("X-Linkis-Relayed") == "" {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	switch r.URL.Path {
	case "/txs":
		if p.legacy {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if p.failures > 0 {
			p.failures--
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		var batch []Tx
		if err := json.Unmarshal(raw, &batch); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		p.batches++
		for _, tx := range batch {
			digest, _ := tx.TxHash()
			p.got[digest] = true
		}
	case "/tx":
		var tx Tx
		if err := json.Unmarshal(raw, &tx); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		digest, _ := tx.TxHash()
		p.got[digest] = true
	}
	w.WriteHeader(http.StatusOK)
}

func (p *fakePeer) has(txs []Tx) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, tx := range txs {
		digest, _ := tx.TxHash()
		if !p.got[digest] {
			return false
		}
	}
	return true
}

func relayAndWait(t *testing.T, peer *fakePeer, txs []Tx) {
	t.Helper()
	server := httptest.NewServer(peer)
	defer server.Close()
	node := relayNode(t, server.URL)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go node.runRelay(ctx)
	for _, tx := range txs {
		node.relayTx(tx)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !peer.has(txs) {
		if time.Now().After(deadline) {
			t.Fatal("the peer never received every transaction")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestRelayBatchesAndRetriesAPeerThatDidNotAnswer(t *testing.T) {
	txs := heartbeats(t, 600)
	peer := &fakePeer{failures: 2, got: map[Hash]bool{}}
	relayAndWait(t, peer, txs)
	if peer.batches > 12 {
		t.Fatalf("600 transactions took %d requests; they should travel in batches", peer.batches)
	}
}

func TestRelayFallsBackForAPeerWithoutBatches(t *testing.T) {
	txs := heartbeats(t, 20)
	peer := &fakePeer{legacy: true, got: map[Hash]bool{}}
	relayAndWait(t, peer, txs)
}

func TestARelayedBatchIsAdmittedAndNotForwardedAgain(t *testing.T) {
	node := relayNode(t, "http://127.0.0.1:9")
	server := httptest.NewServer(node.routes())
	defer server.Close()
	txs := heartbeats(t, 30)
	raw, _ := json.Marshal(txs)
	request, _ := http.NewRequest(http.MethodPost, server.URL+"/txs", bytes.NewReader(raw))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Linkis-Relayed", "1")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	var answer struct{ Accepted, Refused int }
	json.NewDecoder(response.Body).Decode(&answer)
	response.Body.Close()
	if answer.Accepted != len(txs) || node.mempool.Len() != len(txs) {
		t.Fatalf("accepted %d, pool holds %d, want %d", answer.Accepted, node.mempool.Len(), len(txs))
	}
	if queued := len(node.relay.in); queued != 0 {
		t.Fatalf("%d relayed transactions were queued to be forwarded again", queued)
	}
	if !node.wakeQueued.Load() {
		t.Fatal("a batch that filled the pool did not ask the held height to look at it")
	}
	// A batch larger than a peer may send is refused whole.
	big, _ := json.Marshal(make([]Tx, relayBatchLimit+1))
	response, err = http.Post(server.URL+"/txs", "application/json", bytes.NewReader(big))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("an oversized batch got %d", response.StatusCode)
	}
}

// A page served from anywhere may read the market and send what a wallet
// signed; what nodes say to each other stays closed to it.
func TestPagesOnOtherSitesMayCallTheNode(t *testing.T) {
	served := 0
	handler := openToPages(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		served++
		writeError(w, http.StatusBadRequest, errors.New("no"))
	}))
	ask := func(method, path string) *http.Response {
		recorder := httptest.NewRecorder()
		request := httptest.NewRequest(method, path, nil)
		request.Header.Set("Origin", "https://app.example")
		handler.ServeHTTP(recorder, request)
		return recorder.Result()
	}
	for path := range pageRoutes {
		before := ask(http.MethodOptions, path)
		if before.StatusCode != http.StatusNoContent || before.Header.Get("Access-Control-Allow-Origin") != "*" ||
			before.Header.Get("Access-Control-Allow-Headers") != "content-type" {
			t.Fatalf("%s before a request: %d %v", path, before.StatusCode, before.Header)
		}
		// A refusal has to be readable too, or the page cannot say why.
		if got := ask(http.MethodPost, path); got.Header.Get("Access-Control-Allow-Origin") != "*" {
			t.Fatalf("%s: a page cannot read the answer", path)
		}
	}
	if served != len(pageRoutes) {
		t.Fatalf("%d requests were passed on, want %d", served, len(pageRoutes))
	}
	// What a page needs to hold a provider to its count.
	for _, path := range []string{"/challenges", "/challenge/keys", "/challenge/sealed", "/challenge/answer"} {
		if !pageRoutes[path] {
			t.Fatalf("%s is closed to pages", path)
		}
	}
	for _, path := range []string{"/gossip/vote", "/gossip/proposal", "/gossip/wake", "/txs", "/snapshot", "/kept"} {
		if got := ask(http.MethodOptions, path); got.StatusCode == http.StatusNoContent || got.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("%s is open to pages", path)
		}
	}
}
