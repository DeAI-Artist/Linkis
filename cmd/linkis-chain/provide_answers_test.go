package main

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/P-HOW/linkis/chain"
)

// fakeMarket is a node with one request on it, and what a provider sends it.
type fakeMarket struct {
	mu         sync.Mutex
	job        chain.Job
	challenges []chain.Challenge
	completed  []chain.CompleteService
	shown      []chain.SealedTexts
	key        chain.TextKey
}

func (f *fakeMarket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch r.URL.Path {
	case "/job":
		_ = json.NewEncoder(w).Encode(jobAnswer{RemainingMillis: 60_000, Job: f.job})
	case "/jobs":
		_ = json.NewEncoder(w).Encode(map[string]any{"jobs": []chain.Job{f.job}})
	case "/challenges":
		_ = json.NewEncoder(w).Encode(map[string]any{"challenges": f.challenges})
	case "/challenge/keys":
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []chain.TextKey{f.key}})
	case "/challenge/sealed":
		var sealed chain.SealedTexts
		_ = json.NewDecoder(r.Body).Decode(&sealed)
		f.shown = append(f.shown, sealed)
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, `{}`)
	case "/tx":
		var tx struct {
			Kind string
			Body chain.CompleteService
		}
		_ = json.NewDecoder(r.Body).Decode(&tx)
		if tx.Kind == "COMPLETE_SERVICE" {
			f.completed = append(f.completed, tx.Body)
		}
		_, _ = io.WriteString(w, `{"hash":"0x`+strings.Repeat("11", 32)+`"}`)
	case "/state":
		_, _ = io.WriteString(w, `{"found":false}`)
	default:
		_, _ = io.WriteString(w, `{"ok":true,"height":1}`)
	}
}

// A provider signs for what it hands over, says the same after a power cut, and
// gives it to nobody who does not know the question.
func TestAnAnswerIsSignedForAndKept(t *testing.T) {
	const question = "What colour is a ripe banana? One word."
	salt := strings.Repeat("0f", 32)
	digest, err := chain.InputHash(salt, question)
	if err != nil {
		t.Fatal(err)
	}
	id := chain.Hash{7}
	market := &fakeMarket{job: chain.Job{ID: id, Service: chain.ServiceChat, Provider: "alpha", Status: chain.JobAssigned, InputHash: digest, InputBytes: uint64(len(question))}}
	public, seat, _ := ed25519.GenerateKey(nil)
	box, _ := ecdh.X25519().GenerateKey(rand.Reader)
	market.key = chain.TextKey{Seat: chain.SeatID("0x" + hex.EncodeToString(public)), Key: box.PublicKey().Bytes(),
		Signature: ed25519.Sign(seat, []byte(fmt.Sprintf("linkis challenge text key\ntest\n%x", box.PublicKey().Bytes())))}
	node := httptest.NewServer(market)
	defer node.Close()
	answers := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		answers++
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"Yellow `+strings.Repeat("!", answers)+`"}}]}`)
	}))
	defer upstream.Close()
	dir := t.TempDir()
	start := func() (*providerDaemon, chan struct{}) {
		p, done := sender(t, node.URL)
		p.work, p.upstreams = map[chain.Hash]*piece{}, map[string]string{chain.ServiceChat: upstream.URL}
		if p.conduct, err = openConductBook(""); err != nil {
			t.Fatal(err)
		}
		if p.answers, err = openAnswerShelf(dir); err != nil {
			t.Fatal(err)
		}
		return p, done
	}
	ask := func(p *providerDaemon, salt, input string) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(map[string]any{"request": id, "salt": salt, "input": input})
		answer := httptest.NewRecorder()
		p.serve(answer, httptest.NewRequest(http.MethodPost, "/serve", strings.NewReader(string(raw))))
		return answer
	}
	p, done := start()
	if got := ask(p, "", question); got.Code != http.StatusBadRequest {
		t.Fatalf("a question without its salt: %d", got.Code)
	}
	// What a page sends to find out whether this program knows salts.
	if got := ask(p, "?", ""); got.Code != http.StatusBadRequest || !strings.Contains(got.Body.String(), "salt") {
		t.Fatalf("a salt that is none: %d %s", got.Code, got.Body)
	}
	first := ask(p, salt, question)
	if first.Code != http.StatusOK || first.Header().Get("Access-Control-Expose-Headers") != receiptHeader {
		t.Fatalf("%d %v", first.Code, first.Header())
	}
	var receipt chain.ServiceReceipt
	raw, err := base64.StdEncoding.DecodeString(first.Header().Get(receiptHeader))
	if err != nil || json.Unmarshal(raw, &receipt) != nil {
		t.Fatalf("the receipt is %q", raw)
	}
	message, _ := receipt.SignBytes("test")
	if err := p.signer.Verify(message, receipt.Signature); err != nil {
		t.Fatal(err)
	}
	counted, _ := chain.CountTokens(question, first.Body.Bytes())
	if receipt.Request != id || receipt.ResultHash != chain.HashBytes(first.Body.Bytes()) || *receipt.Usage != counted || counted.InputTokens != 10 {
		t.Fatalf("the receipt says %+v", receipt)
	}
	for _, wrong := range []string{"", question + "?"} {
		if got := ask(p, salt, wrong); got.Code != http.StatusBadRequest || strings.Contains(got.Body.String(), "Yellow") {
			t.Fatalf("whoever knows the request's id is given the answer: %d %s", got.Code, got.Body)
		}
	}
	finish(t, p, done)

	// Back after a power cut, before the chain was told: the same answer.
	market.mu.Lock()
	market.completed = nil
	market.mu.Unlock()
	p, done = start()
	p.resume()
	second := ask(p, salt, question)
	if second.Body.String() != first.Body.String() || second.Header().Get(receiptHeader) != first.Header().Get(receiptHeader) || answers != 1 {
		t.Fatalf("after a restart it answers %s, asked %d times", second.Body, answers)
	}
	finish(t, p, done)
	if len(market.completed) != 1 || market.completed[0].ResultHash != receipt.ResultHash || *market.completed[0].Usage != *receipt.Usage {
		t.Fatalf("it claims %+v", market.completed)
	}

	// Long done, and its client asks for it again; then says it never came.
	market.mu.Lock()
	market.job.Status = chain.JobCompleted
	market.challenges = []chain.Challenge{{Request: id, Ground: chain.GroundDelivery, Status: chain.ChallengeOpen}, {Request: chain.Hash{8}, Ground: chain.GroundCount}}
	market.mu.Unlock()
	p, done = start()
	if again := ask(p, salt, question); again.Body.String() != first.Body.String() {
		t.Fatalf("an hour later it answers %d %s", again.Code, again.Body)
	}
	p.showMissing()
	if len(market.shown) != 1 || market.shown[0].Seat != market.key.Seat || bytes.Contains(market.shown[0].Box, []byte("Yellow")) || len(market.shown[0].Box) < first.Body.Len() {
		t.Fatalf("the seats were shown %+v", market.shown)
	}
	finish(t, p, done)

	// A file that was tampered with, or whose day is over, is not an answer.
	p.answers.clear(time.Now().Add(answersKeptFor - time.Hour))
	if _, kept := p.answers.get(id); !kept {
		t.Fatal("an answer went before its day was over")
	}
	raw, _ = os.ReadFile(p.answers.path(id))
	if err := os.WriteFile(p.answers.path(id), []byte(strings.Replace(string(raw), `"result":"ey`, `"result":"eX`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, kept := p.answers.get(id); kept {
		t.Fatal("a changed answer passes for the one that was signed")
	}
	p.answers.clear(time.Now().Add(answersKeptFor + time.Hour))
	if _, err := os.Stat(p.answers.path(id)); !os.IsNotExist(err) {
		t.Fatal("answers are kept for ever")
	}
}
