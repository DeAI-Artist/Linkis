package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/P-HOW/linkis/internal/evmtx"
)

// faucetLayer answers as Sepolia would with the faucet's contracts on it.
type faucetLayer struct {
	mu      sync.Mutex
	sent    []string // addresses granted, in order
	granted map[string]bool
	staked  map[string]bool
	mines   bool
	refuses bool
	nonces  int
}

func (a *faucetLayer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var call struct {
		ID     any               `json:"id"`
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	_ = json.NewDecoder(r.Body).Decode(&call)
	word := func(value int64) string { return fmt.Sprintf("0x%064x", value) }
	flag := func(value bool) string {
		if value {
			return word(1)
		}
		return word(0)
	}
	selector := func(signature string) string { return fmt.Sprintf("0x%x", evmtx.Selector(signature)) }
	var result any
	switch call.Method {
	case "eth_chainId":
		result = "0xaa36a7"
	case "eth_getBalance", "eth_gasPrice", "eth_estimateGas":
		result = "0x5208"
	case "eth_blockNumber":
		result = "0x64"
	case "eth_getTransactionCount":
		a.nonces++
		result = fmt.Sprintf("0x%x", len(a.sent))
	case "eth_call":
		var message struct{ Data string }
		_ = json.Unmarshal(call.Params[0], &message)
		argument := ""
		if len(message.Data) == 74 {
			argument = "0x" + message.Data[34:]
		}
		switch message.Data[:10] {
		case selector("vault()"):
			result = word(0x1234)
		case selector("grantAmount()"):
			result = fmt.Sprintf("0x%064x", new(big.Int).Mul(big.NewInt(10), big.NewInt(1e18)))
		case selector("granted(address)"):
			result = flag(a.granted[argument])
		case selector("staked(address)"):
			result = flag(a.staked[argument])
		case selector("grant(address)"):
			if a.refuses {
				_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"error":{"code":3,"message":"execution reverted"}}`, call.ID)
				return
			}
			result = "0x"
		}
	case "eth_sendRawTransaction":
		var raw string
		_ = json.Unmarshal(call.Params[0], &raw)
		tx, err := evmtx.DecodeSignedTransaction(raw)
		if err != nil || tx.Nonce != uint64(len(a.sent)) {
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%v,"error":{"code":-32000,"message":"nonce %d of %d (%v)"}}`, call.ID, tx.Nonce, len(a.sent), err)
			return
		}
		account := "0x" + raw[strings.Index(raw, selector("grant(address)")[2:])+8+24:][:40]
		a.sent = append(a.sent, account)
		a.granted[account] = a.mines
		result = fmt.Sprintf("0x%064x", len(a.sent))
	case "eth_getTransactionReceipt":
		if a.mines {
			result = map[string]string{"blockNumber": "0x1", "status": "0x1", "gasUsed": "0x5208"}
		}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": result})
}

func (a *faucetLayer) count() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.sent)
}

func openTestFaucet(t *testing.T, layer *faucetLayer, dir string, now func() time.Time) *faucetDesk {
	t.Helper()
	server := httptest.NewServer(layer)
	t.Cleanup(server.Close)
	desk, err := openWallet(t.Context(), server.URL, "0xDAF5141ACAF2Ac2Cf41d8756207C1bE221c85b0e", filepath.Join(dir, "wallet.key"))
	if err != nil {
		t.Fatal(err)
	}
	life, stop := context.WithCancel(context.Background())
	f := &faucetDesk{life: life, desk: desk, perIP: 1, perDay: 4, journal: filepath.Join(dir, "journal.json"), now: now,
		proxies: []netip.Addr{netip.MustParseAddr("192.0.2.1")}}
	t.Cleanup(func() { stop(); f.watching.Wait() })
	if err := f.open(t.Context()); err != nil {
		t.Fatal(err)
	}
	return f
}

func askFaucet(t *testing.T, f *faucetDesk, peer, realIP, address string) (int, map[string]any) {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/faucet", strings.NewReader(`{"address":"`+address+`"}`))
	request.RemoteAddr = peer
	if realIP != "" {
		request.Header.Set("X-Real-IP", realIP)
	}
	response := httptest.NewRecorder()
	f.ServeHTTP(response, request)
	raw, _ := io.ReadAll(response.Body)
	var answer map[string]any
	if err := json.Unmarshal(raw, &answer); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return response.Code, answer
}

func newcomer(index int) string { return fmt.Sprintf("0x%040x", 0xabc000+index) }

func TestFaucetTiesEachNetworkToOneAddress(t *testing.T) {
	clock := time.Unix(1_800_000_000, 0)
	layer := &faucetLayer{granted: map[string]bool{}, staked: map[string]bool{newcomer(90): true}, mines: true}
	f := openTestFaucet(t, layer, t.TempDir(), func() time.Time { return clock })
	expect := func(want int, peer, realIP string, index int) map[string]any {
		t.Helper()
		code, answer := askFaucet(t, f, peer, realIP, newcomer(index))
		if code != want {
			t.Fatalf("address %d from %s/%s: %d %v, want %d", index, peer, realIP, code, answer, want)
		}
		return answer
	}
	const proxy = "192.0.2.1:4000"
	if answer := expect(202, proxy, "203.0.113.7", 0); answer["tx"] == "" || answer["stake"] != "10000000000000000000" {
		t.Fatalf("served with %v", answer)
	}
	expect(409, proxy, "203.0.113.7", 0)
	expect(409, proxy, "203.0.113.8", 0) // from anywhere
	expect(409, proxy, "203.0.113.8", 90)
	if answer := expect(403, proxy, "203.0.113.7", 1); answer["bound_to"] != "0x0000…c000" {
		t.Fatalf("a second address is told %v", answer)
	}
	// Whoever does not come through the proxy is not believed about itself.
	expect(403, "203.0.113.7:9", "198.51.100.1", 1)
	expect(503, proxy, "", 1)
	// A host has a whole /64 to choose from; it counts as one.
	expect(202, proxy, "2001:db8:1:2::1", 1)
	expect(403, proxy, "2001:db8:1:2:ffff::9", 2)
	// Four in a day is all there are here.
	expect(202, proxy, "203.0.113.8", 2)
	expect(202, proxy, "203.0.113.9", 3)
	expect(429, proxy, "198.51.100.2", 4)
	// Another day brings other networks their grant, and no network a second one.
	clock = clock.Add(400 * 24 * time.Hour)
	expect(403, proxy, "203.0.113.7", 4)
	expect(202, proxy, "198.51.100.2", 4)
	if got := layer.count(); got != 5 {
		t.Fatalf("%d transactions for 5 grants", got)
	}
	if code, _ := askFaucet(t, f, proxy, "198.51.100.3", "0x12"); code != 400 {
		t.Fatalf("half an address: %d", code)
	}
}

func TestFaucetHoldsItsLimitAgainstRequestsAtOnce(t *testing.T) {
	layer := &faucetLayer{granted: map[string]bool{}, staked: map[string]bool{}}
	f := openTestFaucet(t, layer, t.TempDir(), time.Now)
	var group sync.WaitGroup
	codes := make([]int, 24)
	for index := range codes {
		group.Add(1)
		go func() {
			defer group.Done()
			codes[index], _ = askFaucet(t, f, "203.0.113.7:9", "", newcomer(index%12))
		}()
	}
	group.Wait()
	if got := layer.count(); got != 1 {
		t.Fatalf("%d grants from one network at once: %v", got, codes)
	}
}

func TestFaucetRemembersAcrossARestartAndSendsWhatWasLost(t *testing.T) {
	dir := t.TempDir()
	clock := time.Unix(1_800_000_000, 0)
	now := func() time.Time { return clock }
	layer := &faucetLayer{granted: map[string]bool{}, staked: map[string]bool{}}
	f := openTestFaucet(t, layer, dir, now)
	for index, from := range []string{"203.0.113.7:9", "203.0.113.8:9"} {
		if code, answer := askFaucet(t, f, from, "", newcomer(index)); code != 202 {
			t.Fatal(code, answer)
		}
	}
	// Asking again while it is under way sends nothing more.
	first, _ := askFaucet(t, f, "203.0.113.9:9", "", newcomer(0))
	if first != 202 || layer.count() != 2 {
		t.Fatalf("asked twice: %d, %d transactions", first, layer.count())
	}
	// Neither a restart nor the time that passes frees a network.
	clock = clock.Add(400 * 24 * time.Hour)
	again := openTestFaucet(t, layer, dir, now)
	if code, _ := askFaucet(t, again, "203.0.113.7:9", "", newcomer(5)); code != 403 {
		t.Fatalf("a restart forgot who came: %d", code)
	}
	if code, _ := askFaucet(t, again, "203.0.113.10:9", "", newcomer(5)); code != 202 {
		t.Fatalf("a new network after that: %d", code)
	}
	last := openTestFaucet(t, layer, dir, now)
	if code, _ := askFaucet(t, last, "203.0.113.8:9", "", newcomer(6)); code != 403 {
		t.Fatalf("writing the journal again forgot who came: %d", code)
	}
	// Not mined and nobody waiting for it any more: it is sent again.
	if code, answer := askFaucet(t, last, "203.0.113.8:9", "", newcomer(1)); code != 202 || layer.count() != 4 {
		t.Fatalf("a grant that was lost: %d %v, %d transactions", code, answer, layer.count())
	}
}

func TestFaucetCountsNothingItCouldNotSend(t *testing.T) {
	layer := &faucetLayer{granted: map[string]bool{}, staked: map[string]bool{}, refuses: true, mines: true}
	f := openTestFaucet(t, layer, t.TempDir(), time.Now)
	for index := range 5 {
		if code, _ := askFaucet(t, f, "203.0.113.7:9", "", newcomer(index)); code != 503 {
			t.Fatalf("a grant the contract refuses: %d", code)
		}
	}
	layer.mu.Lock()
	layer.refuses = false
	layer.mu.Unlock()
	if code, answer := askFaucet(t, f, "203.0.113.7:9", "", newcomer(0)); code != 202 {
		t.Fatalf("after that: %d %v", code, answer)
	}
}
