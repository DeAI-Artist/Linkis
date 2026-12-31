package l2send

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/P-HOW/linkis/internal/evmtx"
)

// Calls sent one after the other, without waiting, take successive nonces, and
// one the contract would refuse is neither sent nor given a nonce.
func TestCallsTakeSuccessiveNoncesAndARefusedOneTakesNone(t *testing.T) {
	defer func(poll time.Duration) { PollEvery = poll }(PollEvery)
	PollEvery = time.Millisecond
	var nonces []uint64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ask struct {
			ID     json.RawMessage
			Method string
			Params []json.RawMessage
		}
		_ = json.NewDecoder(r.Body).Decode(&ask)
		answer := map[string]any{"jsonrpc": "2.0", "id": ask.ID}
		switch ask.Method {
		case "eth_chainId", "eth_gasPrice", "eth_estimateGas":
			answer["result"] = "0x64"
		case "eth_getTransactionCount":
			answer["result"] = "0x7"
		case "eth_call":
			if strings.Contains(string(ask.Params[0]), "0xbad0") {
				answer["error"] = map[string]any{"code": 3, "message": "execution reverted: no"}
			} else {
				answer["result"] = "0x"
			}
		case "eth_sendRawTransaction":
			var raw string
			_ = json.Unmarshal(ask.Params[0], &raw)
			tx, err := evmtx.DecodeSignedTransaction(raw)
			if err != nil {
				t.Error(err)
			}
			nonces = append(nonces, tx.Nonce)
			answer["result"] = tx.Hash
		case "eth_getTransactionReceipt":
			answer["result"] = map[string]string{"blockNumber": "0x10", "status": "0x1", "gasUsed": "0x64"}
		case "eth_blockNumber":
			answer["result"] = "0x12"
		}
		_ = json.NewEncoder(w).Encode(answer)
	}))
	defer server.Close()
	to := "0x" + strings.Repeat("11", 20)
	reader, chainID, err := Open(context.Background(), server.URL, to)
	if err != nil || chainID != 100 {
		t.Fatalf("chain %d: %v", chainID, err)
	}
	key, _ := hex.DecodeString(strings.Repeat("42", 32))
	sender, err := NewSender(context.Background(), reader, chainID, key, 2, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	var sent []*Submission
	for _, data := range []string{"600d", "bad0", "600d"} {
		raw, _ := hex.DecodeString(data)
		sub, err := sender.Submit(context.Background(), Call{What: "test", To: to, Data: raw})
		if (err != nil) != (data == "bad0") {
			t.Fatalf("%s: %v", data, err)
		}
		if err == nil {
			sent = append(sent, sub)
		}
	}
	for _, sub := range sent {
		if err := sub.Confirm(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := fmt.Sprint(nonces); got != "[7 8]" {
		t.Fatalf("nonces %s", got)
	}
}

func TestQuantityReadsHexAndRefusesTheRest(t *testing.T) {
	for encoded, want := range map[string]uint64{"0x0": 0, "0x1": 1, "0xff": 255, "0X10": 16, "ff": 255} {
		got, err := Quantity(encoded)
		if err != nil || got != want {
			t.Fatalf("quantity(%q) = %d, %v; want %d", encoded, got, err, want)
		}
	}
	for _, encoded := range []string{"", "0x", "0xzz", "0x" + strings.Repeat("f", 17)} {
		if _, err := Quantity(encoded); err == nil {
			t.Fatalf("quantity(%q) was accepted", encoded)
		}
	}
}

func BenchmarkQuantity(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		if _, err := Quantity("0x161c28"); err != nil {
			b.Fatalf("quantity: %v", err)
		}
	}
}
