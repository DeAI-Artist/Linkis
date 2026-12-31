package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/P-HOW/linkis/chain"
)

// Three questions refused by content review shut out the network they came
// from for three days, whatever wallet asks, and nobody else. Refusals are
// reported to the chain as such; a question turned away for its network is
// only handed on.
func TestThreeRefusedQuestionsShutOutANetwork(t *testing.T) {
	const badNetwork, goodNetwork = "203.0.113.7", "203.0.113.8"
	declined := make(chan bool, 16)
	input := ""
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/job":
			var id chain.Hash
			_ = json.Unmarshal([]byte(`"`+r.URL.Query().Get("id")+`"`), &id)
			_ = json.NewEncoder(w).Encode(jobAnswer{RemainingMillis: 60_000, Job: chain.Job{
				ID: id, Service: chain.ServiceChat, Provider: "alpha", Status: chain.JobAssigned, InputHash: chain.HashBytes([]byte(input))}})
		case "/tx":
			var tx struct {
				Kind string
				Body chain.DeclineService
			}
			_ = json.NewDecoder(r.Body).Decode(&tx)
			if tx.Kind == "DECLINE_SERVICE" {
				declined <- tx.Body.Blocked
			}
			_, _ = io.WriteString(w, `{"hash":"0x`+strings.Repeat("11", 32)+`"}`)
		case "/state":
			_, _ = io.WriteString(w, `{"found":false}`)
		default:
			_, _ = io.WriteString(w, `{"ok":true,"height":1}`)
		}
	}))
	defer node.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		switch {
		case strings.Contains(string(raw), "refuse"):
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"detail":{"code":"content_policy_violation","message":"no"}}`)
		case strings.Contains(string(raw), "break"):
			http.Error(w, `{"detail":"This key is suspended"}`, http.StatusForbidden)
		default:
			_, _ = io.WriteString(w, `{"answer":1}`)
		}
	}))
	defer upstream.Close()

	p, done := sender(t, node.URL)
	p.work, p.upstreams = map[chain.Hash]*piece{}, map[string]string{chain.ServiceChat: upstream.URL}
	p.proxies = []netip.Addr{netip.MustParseAddr("10.90.0.1")}
	file := filepath.Join(t.TempDir(), "conduct.json")
	var err error
	if p.conduct, err = openConductBook(file); err != nil {
		t.Fatal(err)
	}
	number := byte(0)
	ask := func(network, text string) (int, map[string]any) {
		t.Helper()
		number++
		input = text
		raw, _ := json.Marshal(map[string]any{"request": chain.Hash{number}, "input": text})
		request := httptest.NewRequest(http.MethodPost, "/serve", strings.NewReader(string(raw)))
		request.RemoteAddr = "10.90.0.1:5000"
		request.Header.Set("X-Real-IP", network)
		answer := httptest.NewRecorder()
		p.serve(answer, request)
		var said map[string]any
		_ = json.Unmarshal(answer.Body.Bytes(), &said)
		return answer.Code, said
	}
	wants := func(code int, said map[string]any, wantCode int, reason string, blocked bool) {
		t.Helper()
		if code != wantCode || said["code"] != reason {
			t.Fatalf("the answer is %d %v, not %d %s", code, said, wantCode, reason)
		}
		if got := <-declined; got != blocked {
			t.Fatalf("it told the chain blocked=%v", got)
		}
	}
	// An upstream that fails is nobody's fault but its own.
	if code, said := ask(badNetwork, "break"); code != http.StatusBadGateway || <-declined {
		t.Fatalf("a failing upstream: %d %v", code, said)
	}
	for count := 1; count <= refusalsAllowed; count++ {
		code, said := ask(badNetwork, "refuse")
		wants(code, said, http.StatusForbidden, "content_policy_violation", true)
		if _, over := said["suspended_until"]; over != (count == refusalsAllowed) {
			t.Fatalf("after %d refusals: %v", count, said)
		}
	}
	code, said := ask(badNetwork, "a fine question")
	wants(code, said, http.StatusForbidden, "network_suspended", false)
	if code, said := ask(goodNetwork, "a fine question"); code != http.StatusOK {
		t.Fatalf("another network: %d %v", code, said)
	}
	// It outlives a restart, and ends by itself.
	if p.conduct, err = openConductBook(file); err != nil {
		t.Fatal(err)
	}
	code, said = ask(badNetwork, "a fine question")
	wants(code, said, http.StatusForbidden, "network_suspended", false)
	p.conduct.now = func() time.Time { return time.Now().Add(refusedFor + time.Minute) }
	if code, said := ask(badNetwork, "a fine question"); code != http.StatusOK {
		t.Fatalf("three days later: %d %v", code, said)
	}
	finish(t, p, done)
}

func TestOldRefusalsDoNotAddUp(t *testing.T) {
	book, _ := openConductBook("")
	at := time.Now()
	book.now = func() time.Time { return at }
	for range 5 {
		if err := book.refuse("n"); err != nil || !book.until("n").IsZero() {
			t.Fatal(err, book.until("n"))
		}
		at = at.Add(refusalsWithin/2 + time.Second)
	}
	at = at.Add(refusalsWithin)
	if _ = book.refuse("m"); len(book.networks) != 1 {
		t.Fatalf("%d networks are kept", len(book.networks))
	}
}

func TestWhichAnswersAreARefusalOfTheContent(t *testing.T) {
	for answer, want := range map[string]bool{
		`{"detail":{"code":"content_policy_violation","message":"x"}}`: true,
		`{"error":{"code":"content_policy_violation","type":"y"}}`:     true,
		`{"error":{"code":"content_filter"}}`:                          true,
		`{"error":{"code":429}}`:                                       false,
		`{"detail":"content_policy_violation"}`:                        false,
		`{"detail":{"code":"model_unavailable"}}`:                      false,
		`content_policy_violation`:                                     false,
	} {
		if refusedContent([]byte(answer)) != want {
			t.Errorf("%s: not %v", answer, want)
		}
	}
}
