package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/P-HOW/linkis/chain"
	"github.com/P-HOW/linkis/internal/evmtx"
	"github.com/P-HOW/linkis/internal/l2send"
)

const (
	testRegistry = "0xd334a3ac2b96f1fbbc8a5132be26316724c12d52"
	testToken    = "0x1111111111111111111111111111111111111111"
	testFaucet   = "0x2222222222222222222222222222222222222222"
)

// assetLayer plays the registry, the token and the faucet for one wallet, and
// a node that says where the registry is.
type assetLayer struct {
	mu        sync.Mutex
	ether     bool
	balance   *big.Int
	allowance *big.Int
	held      string // the registry's record, as it encodes it
	calls     []string
}

func pad(text string) string {
	return hex.EncodeToString([]byte(text)) + strings.Repeat("0", 64-2*len(text))
}

func ether(n int64) *big.Int { return new(big.Int).Mul(big.NewInt(n), big.NewInt(1e18)) }

var nobody = strings.Repeat("0", 64) + strings.Repeat("0", 6*64) + fmt.Sprintf("%064x%064x", 8*32, 0)

func (a *assetLayer) view(to, data string) string {
	is := func(signature string) bool {
		return strings.HasPrefix(data, "0x"+hex.EncodeToString(evmtx.Selector(signature)))
	}
	switch {
	case is("providers(bytes32)"):
		return fmt.Sprintf("%064x", 32) + a.held
	case is("minimumBond()"):
		return fmt.Sprintf("%064x", ether(5000))
	case is("token()"):
		return strings.Repeat("0", 24) + testToken[2:]
	case is("maxClaim()"):
		return fmt.Sprintf("%064x", ether(1000))
	case is("balanceOf(address)"):
		return fmt.Sprintf("%064x", a.balance)
	case is("allowance(address,address)"):
		return fmt.Sprintf("%064x", a.allowance)
	}
	return strings.Repeat("0", 64) // a call being tried out
}

func (a *assetLayer) apply(to, data string) {
	word := func(n int) string { return data[8+n*64 : 8+n*64+64] }
	number := func(n int) *big.Int { v, _ := new(big.Int).SetString(word(n), 16); return v }
	for signature, does := range map[string]func(){
		"claim(address,uint256)":   func() { a.balance.Add(a.balance, number(1)) },
		"approve(address,uint256)": func() { a.allowance = number(1) },
		"register(bytes32,address,bytes32,bytes32,bytes32[],uint256)": func() {
			a.balance.Sub(a.balance, number(5))
			a.held = a.record(number(1), 0, word(2), word(3), data[8+7*64:])
		},
		"update(bytes32,address,bytes32,bytes32,bytes32[])": func() {
			a.held = a.record(number(1), 0, word(2), word(3), data[8+6*64:])
		},
		"deregister(bytes32)": func() {
			a.held = a.held[:2*64] + fmt.Sprintf("%064x", time.Now().Add(7*24*time.Hour).Unix()) + a.held[3*64:]
		},
		"withdraw(bytes32)": func() { a.held = nobody },
	} {
		if data[:8] == hex.EncodeToString(evmtx.Selector(signature)) {
			a.calls = append(a.calls, strings.SplitN(signature, "(", 2)[0])
			does()
		}
	}
}

// The wallet is both the owner and where rewards go.
func (a *assetLayer) record(owner *big.Int, until int64, key, metadata, services string) string {
	return fmt.Sprintf("%064x%064x%064x%064x%064x", owner, 1, until, owner, ether(5000)) + key + metadata +
		fmt.Sprintf("%064x%064x", 8*32, len(services)/64) + services
}

func (a *assetLayer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.URL.Path == "/market" {
		_ = json.NewEncoder(w).Encode(map[string]any{"schedule": map[string]any{"registry": testRegistry}})
		return
	}
	var ask struct {
		ID     json.RawMessage
		Method string
		Params []json.RawMessage
	}
	_ = json.NewDecoder(r.Body).Decode(&ask)
	var answer any
	switch ask.Method {
	case "eth_chainId":
		answer = "0xaa36a7"
	case "eth_getBalance":
		if answer = "0x0"; a.ether {
			answer = "0x2386f26fc10000"
		}
	case "eth_getTransactionCount":
		answer = fmt.Sprintf("0x%x", len(a.calls))
	case "eth_gasPrice":
		answer = "0x3b9aca00"
	case "eth_estimateGas":
		answer = "0x5208"
	case "eth_blockNumber":
		answer = "0x64"
	case "eth_getTransactionReceipt":
		answer = map[string]string{"blockNumber": "0x60", "status": "0x1", "gasUsed": "0x5208"}
	case "eth_call":
		var call struct{ To, Data string }
		_ = json.Unmarshal(ask.Params[0], &call)
		answer = "0x" + a.view(call.To, call.Data)
	case "eth_sendRawTransaction":
		var raw string
		_ = json.Unmarshal(ask.Params[0], &raw)
		tx, err := evmtx.DecodeSignedTransaction(raw)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		a.apply(tx.To, hex.EncodeToString(tx.Data))
		answer = tx.Hash
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": ask.ID, "result": answer})
}

func (a *assetLayer) made() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	done := strings.Join(a.calls, " ")
	a.calls = nil
	return done
}

// A provider with nothing but an empty wallet gets registered, a changed
// profile is a change and no second bond, running it again does nothing, and
// leaving takes two steps a week apart.
func TestAProviderJoinsChangesAndLeaves(t *testing.T) {
	defer func(poll time.Duration) { l2send.PollEvery = poll }(l2send.PollEvery)
	l2send.PollEvery = time.Millisecond
	layer := &assetLayer{balance: ether(0), allowance: ether(0), held: nobody}
	server := httptest.NewServer(layer)
	defer server.Close()
	home := t.TempDir()
	profile, wallet, key := filepath.Join(home, "profile.json"), filepath.Join(home, "wallet.key"), filepath.Join(home, "service.key")
	write := func(name string) {
		t.Helper()
		text := "\ufeff" + `{"name":"` + name + `","description":"","website":"","region":"","endpoint":"https://chat.example/serve","models":["catgpt-browser"],"capacity":1}`
		if err := os.WriteFile(profile, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("catGPT")
	register := []string{"-node", server.URL, "-rpc", server.URL, "-id", "catgpt", "-key", key, "-profile", profile, "-wallet", wallet, "-faucet", testFaucet}
	remove := []string{"-node", server.URL, "-rpc", server.URL, "-id", "catgpt", "-wallet", wallet}

	if err := runRegisterProvider(register); err == nil || !strings.Contains(err.Error(), "no ETH") {
		t.Fatalf("an empty wallet: %v", err)
	}
	made, err := os.ReadFile(wallet)
	if err != nil {
		t.Fatal(err)
	}
	layer.mu.Lock()
	layer.ether, layer.balance = true, ether(1500)
	layer.mu.Unlock()
	for _, step := range []struct {
		what, want string
		run        func() error
	}{
		{"registering", "claim claim claim claim approve register", func() error { return runRegisterProvider(register) }},
		{"registering again", "", func() error { return runRegisterProvider(register) }},
		{"a new profile", "update", func() error { write("catGPT 2"); return runRegisterProvider(register) }},
		{"leaving", "deregister", func() error { return runRemoveProvider(remove) }},
		{"leaving again", "", func() error { return runRemoveProvider(remove) }},
	} {
		if err := step.run(); err != nil {
			t.Fatalf("%s: %v", step.what, err)
		}
		if got := layer.made(); got != step.want {
			t.Fatalf("%s: made %q, want %q", step.what, got, step.want)
		}
	}
	if again, _ := os.ReadFile(wallet); string(again) != string(made) {
		t.Fatal("the wallet was replaced")
	}
	if err := runRegisterProvider(register); err == nil || !strings.Contains(err.Error(), "has left") {
		t.Fatalf("registering a name that is leaving: %v", err)
	}
	layer.mu.Lock()
	layer.held = layer.held[:2*64] + fmt.Sprintf("%064x", time.Now().Add(-time.Minute).Unix()) + layer.held[3*64:]
	layer.mu.Unlock()
	if err := runRemoveProvider(remove); err != nil {
		t.Fatal(err)
	}
	if got := layer.made(); got != "withdraw" {
		t.Fatalf("after seven days: made %q", got)
	}
	if err := runRemoveProvider(remove); err == nil {
		t.Fatal("a provider that is gone was removed")
	}
}

func TestATakenNameAndAMissingBondAreRefused(t *testing.T) {
	layer := &assetLayer{ether: true, balance: ether(4999), allowance: ether(0), held: nobody}
	server := httptest.NewServer(layer)
	defer server.Close()
	home := t.TempDir()
	profile := filepath.Join(home, "profile.json")
	raw, _ := json.Marshal(chain.ProviderProfile{Name: "catGPT", Endpoint: "https://chat.example/serve", Models: []string{}, Capacity: 1})
	if err := os.WriteFile(profile, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-node", server.URL, "-rpc", server.URL, "-id", "catgpt", "-key", filepath.Join(home, "service.key"),
		"-profile", profile, "-wallet", filepath.Join(home, "wallet.key")}
	if err := runRegisterProvider(args); err == nil || !strings.Contains(err.Error(), "needs 1 more LINKIS") {
		t.Fatalf("one LINKIS short: %v", err)
	}
	layer.mu.Lock()
	layer.held = layer.record(big.NewInt(77), 0, pad("k"), pad("m"), pad("chat"))
	layer.mu.Unlock()
	if err := runRegisterProvider(args); err == nil || !strings.Contains(err.Error(), "is taken by") {
		t.Fatalf("somebody else's name: %v", err)
	}
	if got := layer.made(); got != "" {
		t.Fatalf("paid for %q", got)
	}
}
