package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/P-HOW/linkis/chain"
)

// A provider reports the tokens of the text it got and of the text it gave, and
// not what its upstream says; and it takes no input of another length than the
// client signed.
func TestProviderReportsTokens(t *testing.T) {
	const question = "What colour is a ripe banana? One word."
	signed := uint64(len(question))
	completed := make(chan chain.CompleteService, 1)
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/job":
			var id chain.Hash
			_ = json.Unmarshal([]byte(`"`+r.URL.Query().Get("id")+`"`), &id)
			_ = json.NewEncoder(w).Encode(jobAnswer{RemainingMillis: 60_000, Job: chain.Job{ID: id, Service: chain.ServiceChat,
				Provider: "alpha", Status: chain.JobAssigned, InputHash: chain.HashBytes([]byte(question)), InputBytes: signed}})
		case "/tx":
			var tx struct {
				Kind string
				Body chain.CompleteService
			}
			_ = json.NewDecoder(r.Body).Decode(&tx)
			if tx.Kind == "COMPLETE_SERVICE" {
				completed <- tx.Body
			}
			_, _ = io.WriteString(w, `{"hash":"0x`+strings.Repeat("11", 32)+`"}`)
		case "/state":
			_, _ = io.WriteString(w, `{"found":false}`)
		default:
			_, _ = io.WriteString(w, `{"ok":true,"height":1}`)
		}
	}))
	defer node.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"Hello, world!"}}],"usage":{"prompt_tokens":9999,"completion_tokens":9999}}`)
	}))
	defer upstream.Close()
	p, done := sender(t, node.URL)
	p.work, p.upstreams = map[chain.Hash]*piece{}, map[string]string{chain.ServiceChat: upstream.URL}
	var err error
	if p.conduct, err = openConductBook(""); err != nil {
		t.Fatal(err)
	}
	ask := func(number byte) int {
		raw, _ := json.Marshal(map[string]any{"request": chain.Hash{number}, "input": question})
		answer := httptest.NewRecorder()
		p.serve(answer, httptest.NewRequest(http.MethodPost, "/serve", strings.NewReader(string(raw))))
		return answer.Code
	}
	if code := ask(1); code != http.StatusOK {
		t.Fatalf("the answer is %d", code)
	}
	if got := <-completed; got.Usage == nil || *got.Usage != (chain.TokenUsage{InputTokens: 10, OutputTokens: 4}) {
		t.Fatalf("it reported %+v", got.Usage)
	}
	signed = 1
	if code := ask(2); code != http.StatusBadRequest {
		t.Fatalf("an input longer than signed for: %d", code)
	}
	finish(t, p, done)
}

func TestWhichAnswersCanBeCounted(t *testing.T) {
	for answer, want := range map[string]*chain.TokenUsage{
		`{"choices":[{"message":{"content":"Hello, world!"}}]}`:         {InputTokens: 1, OutputTokens: 4},
		`{"choices":[{"message":{"content":"","images":[{"a":1}]}}]}`:   {InputTokens: 1},
		`{"choices":[{"message":{"content":null,"refusal":"no way"}}]}`: {InputTokens: 1},
		`{"choices":[]}`:           nil,
		`{"choices":[{"text":1}]}`: nil,
		`{"answer":1}`:             nil,
		`not json`:                 nil,
	} {
		got := usageOf(chain.ServiceChat, "hi", []byte(answer))
		if (got == nil) != (want == nil) || got != nil && *got != *want {
			t.Errorf("%s: %+v, not %+v", answer, got, want)
		}
	}
	if usageOf(chain.ServiceImage, "hi", []byte(`{"choices":[{"message":{"content":"x"}}]}`)) != nil {
		t.Error("a service that is not chat was counted")
	}
}
