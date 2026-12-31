package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/P-HOW/linkis/chain"
)

// A client that is gone holds up everyone in line behind it, so its request is
// handed on soon; one whose input is being answered is left alone.
func TestARequestWithoutItsInputIsHandedOnAfterTwentySeconds(t *testing.T) {
	const limit = 120_000
	var clock atomic.Int64
	silent, busy := chain.Hash{1}, chain.Hash{2}
	kinds := make(chan string, 8)
	node := fakeNode(kinds, false)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/jobs":
			_ = json.NewEncoder(w).Encode(map[string]any{"clock": clock.Load(), "jobs": []chain.Job{
				{ID: silent, Service: chain.ServiceChat, Deadline: limit}, {ID: busy, Service: chain.ServiceChat, Deadline: limit}}})
		case "/market":
			_ = json.NewEncoder(w).Encode(map[string]any{"rules": chain.ServiceRules{Services: []chain.ServiceTerm{{ID: chain.ServiceChat, DeadlineMillis: limit}}}})
		default:
			node.ServeHTTP(w, r)
		}
	}))
	defer server.Close()
	p, done := sender(t, server.URL)
	p.work = map[chain.Hash]*piece{busy: {done: make(chan struct{})}}
	// The chain's clock stands still, as it may between two blocks.
	clock.Store(1000)
	for _, step := range []struct {
		waited time.Duration
		sent   bool
	}{{0, false}, {inputWait - time.Second, false}, {inputWait, true}, {inputWait + 5*time.Second, true}} {
		if step.waited != 0 {
			p.silent[silent] = time.Now().Add(-step.waited)
		}
		p.declineSilent()
		if _, given := p.work[silent]; given != step.sent {
			t.Fatalf("after %s the request was handed on: %v", step.waited, given)
		}
	}
	// One this process has only just come to know of, half its time gone.
	late := &providerDaemon{id: "alpha", nodes: p.nodes, log: p.log, sends: make(chan chain.TxBody, 4), work: map[chain.Hash]*piece{}}
	clock.Store(limit / 2)
	late.declineSilent()
	if len(late.sends) != 2 {
		t.Fatalf("%d of 2 requests with half their time gone were handed on", len(late.sends))
	}
	finish(t, p, done)
	close(kinds)
	var got []string
	for kind := range kinds {
		got = append(got, kind)
	}
	if len(got) != 1 || got[0] != "DECLINE_SERVICE" {
		t.Fatalf("it sent %v", got)
	}
}
