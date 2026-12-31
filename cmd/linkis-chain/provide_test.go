package main

import (
	"crypto/ed25519"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/P-HOW/linkis/chain"
)

// sender is a daemon with only its sending half running.
func sender(t *testing.T, node string) (*providerDaemon, chan struct{}) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	p := &providerDaemon{
		id: "alpha", key: key, signer: chain.Ed25519Signer(key.Public().(ed25519.PublicKey)), chainID: "test",
		nodes: []string{node}, sends: make(chan chain.TxBody, 16), pause: time.Millisecond,
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	done := make(chan struct{})
	go func() { defer close(done); p.sendAll() }()
	return p, done
}

func finish(t *testing.T, p *providerDaemon, done chan struct{}) {
	t.Helper()
	close(p.sends)
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the daemon is still sending")
	}
}

// fakeNode takes transactions and puts each in a block at once, or refuses
// them all.
func fakeNode(kinds chan<- string, refuse bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /state", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"found":false}`) })
	mux.HandleFunc("GET /result", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"ok":true,"height":1}`) })
	mux.HandleFunc("POST /tx", func(w http.ResponseWriter, r *http.Request) {
		var tx struct{ Kind string }
		_ = json.NewDecoder(r.Body).Decode(&tx)
		kinds <- tx.Kind
		if refuse {
			http.Error(w, `{"error":"no such request"}`, http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"hash":"0x`+"11111111111111111111111111111111"+"11111111111111111111111111111111"+`"}`)
	})
	return mux
}

// Work finished while no node answers is delivered when one does, however long
// that takes, and one heartbeat stands for all those missed.
func TestProviderKeepsWorkWhileTheChainIsAway(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	p, done := sender(t, "http://"+address)
	p.send(&chain.CompleteService{Request: chain.Hash{1}, ResultHash: chain.Hash{2}})
	time.Sleep(200 * time.Millisecond) // far more than ten tries at this pace
	for range 3 {
		p.send(&chain.ProviderHeartbeat{Provider: p.id})
	}
	if listener, err = net.Listen("tcp", address); err != nil {
		t.Fatal(err)
	}
	kinds := make(chan string, 16)
	server := &http.Server{Handler: fakeNode(kinds, false), ReadHeaderTimeout: time.Second}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	finish(t, p, done)
	close(kinds)
	var got []string
	for kind := range kinds {
		got = append(got, kind)
	}
	if len(got) != 2 || got[0] != "COMPLETE_SERVICE" || got[1] != "PROVIDER_HEARTBEAT" {
		t.Fatalf("sent %v", got)
	}
}

// What the chain refuses is let go, so that it cannot hold up the rest.
func TestProviderLetsGoOfWhatTheChainRefuses(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var tries atomic.Int64
	kinds := make(chan string)
	go func() {
		for range kinds {
			tries.Add(1)
		}
	}()
	server := &http.Server{Handler: fakeNode(kinds, true), ReadHeaderTimeout: time.Second}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	p, done := sender(t, "http://"+listener.Addr().String())
	p.send(&chain.CompleteService{Request: chain.Hash{1}, ResultHash: chain.Hash{2}})
	finish(t, p, done)
	if got := tries.Load(); got != 10 {
		t.Fatalf("a refused transaction was tried %d times", got)
	}
}
