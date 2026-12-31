package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/P-HOW/linkis/internal/evmtx"
	"github.com/P-HOW/linkis/internal/l2send"
)

// The faucet service stakes a newcomer's first position through TestFaucet and
// pays the gas, so that a wallet with neither LINKIS nor ETH can ask for work.
//
// The contract gives each address one grant ever. What a contract cannot see
// is that addresses cost nothing to make, so this service ties each network
// address to the wallet it first asked for, for good, and holds all of them
// together to a number that bounds what a day can cost.
type faucetDesk struct {
	desk    *registryDesk // its registry is the faucet
	vault   string
	amount  *big.Int
	perIP   int
	perDay  int
	proxies []netip.Addr
	journal string
	now     func() time.Time

	// life ends with the process, and with it the watch on transactions sent;
	// watching counts them.
	life     context.Context
	watching sync.WaitGroup

	// sending serialises transactions: each takes the account's next nonce.
	sending sync.Mutex
	sender  *l2send.Sender

	mu     sync.Mutex
	grants map[string]*grantRecord
}

// grantRecord is one address served.
type grantRecord struct {
	Address string    `json:"address"`
	From    string    `json:"from"`
	At      time.Time `json:"at"`
	// Tx is empty until it is sent.
	Tx string `json:"tx,omitempty"`
	// open says this process is still at work on it.
	open bool
}

const faucetDay = 24 * time.Hour

// refusal is an answer to whoever asked, with its status code.
type refusal struct {
	code int
	text string
	// bound is the address, shortened, that the asker's network is tied to.
	bound string
}

func (r refusal) Error() string { return r.text }

func runFaucet(args []string) error {
	flags := flag.NewFlagSet("faucet", flag.ContinueOnError)
	rpc := flags.String("rpc", "", "asset-layer JSON-RPC endpoints, comma separated, tried in order")
	contract := flags.String("contract", "", "TestFaucet on the asset layer")
	walletPath := flags.String("wallet", "", "file with the key that may grant; made if there is none")
	journal := flags.String("journal", "", "file that remembers every grant and the network it was for")
	listen := flags.String("listen", ":26703", "address to serve on")
	proxies := flags.String("proxies", "", "addresses of reverse proxies whose X-Real-IP is believed, comma separated")
	perIP := flags.Int("per-ip", 1, "addresses one network address may ever bring")
	perDay := flags.Int("per-day", 500, "new addresses served in 24 hours")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *rpc == "" || *contract == "" || *walletPath == "" || *journal == "" {
		return errors.New("-rpc, -contract, -wallet and -journal are required")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	f := &faucetDesk{life: ctx, perIP: *perIP, perDay: *perDay, journal: *journal, now: time.Now}
	var err error
	if f.proxies, err = proxyList(*proxies); err != nil {
		return fmt.Errorf("-proxies: %w", err)
	}
	if f.desk, err = openWallet(ctx, *rpc, *contract, *walletPath); err != nil {
		return err
	}
	if err := f.open(ctx); err != nil {
		return err
	}
	server := &http.Server{Addr: *listen, Handler: f, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 20 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 2 * time.Minute}
	failed := make(chan error, 1)
	go func() { failed <- server.ListenAndServe() }()
	slog.Info("faucet open", "listen", *listen, "wallet", f.desk.address, "contract", f.desk.registry, "vault", f.vault, "grant", tokens(f.amount))
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	// A transaction once sent is mined with or without this process, and the
	// journal has it.
	closing, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = server.Shutdown(closing)
	f.watching.Wait()
	return err
}

// open reads what the contract gives and what the journal remembers.
func (f *faucetDesk) open(ctx context.Context) error {
	vault, err := f.desk.view(ctx, f.desk.registry, "vault()")
	if err != nil {
		return fmt.Errorf("asking the faucet for its vault: %w", err)
	}
	f.vault = fmt.Sprintf("0x%040x", vault)
	if f.amount, err = f.desk.view(ctx, f.desk.registry, "grantAmount()"); err != nil {
		return err
	}
	if vault.Sign() == 0 || f.amount.Sign() == 0 {
		return errors.New("the contract does not grant anything yet: configureGrants has not been called")
	}
	f.grants = map[string]*grantRecord{}
	raw, err := os.ReadFile(f.journal)
	if errors.Is(err, os.ErrNotExist) {
		return f.save()
	}
	if err != nil {
		return err
	}
	var kept []*grantRecord
	if err := json.Unmarshal(raw, &kept); err != nil {
		return fmt.Errorf("%s: %w", f.journal, err)
	}
	for _, grant := range kept {
		f.grants[grant.Address] = grant
	}
	return nil
}

// save writes the journal so that a crash leaves either the old one or the
// new one.
func (f *faucetDesk) save() error {
	kept := make([]*grantRecord, 0, len(f.grants))
	for _, grant := range f.grants {
		kept = append(kept, grant)
	}
	slices.SortFunc(kept, func(a, b *grantRecord) int { return a.At.Compare(b.At) })
	raw, err := json.MarshalIndent(kept, "", " ")
	if err != nil {
		return err
	}
	return replaceFile(f.journal, raw)
}

func (f *faucetDesk) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	header := w.Header()
	header.Set("Access-Control-Allow-Origin", "*")
	header.Set("Cache-Control", "no-store")
	answer := func(code int, payload any) {
		header.Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(payload)
	}
	var payload any
	var err error
	switch {
	case r.URL.Path != "/faucet":
		err = refusal{code: http.StatusNotFound, text: "there is only /faucet here"}
	case r.Method == http.MethodOptions:
		header.Set("Access-Control-Allow-Methods", "GET, POST")
		header.Set("Access-Control-Allow-Headers", "content-type")
		header.Set("Access-Control-Max-Age", "86400")
		w.WriteHeader(http.StatusNoContent)
		return
	case r.Method == http.MethodGet && r.URL.Query().Get("address") == "":
		payload = f.terms()
	case r.Method == http.MethodGet:
		payload, err = f.standing(r)
	case r.Method == http.MethodPost:
		if payload, err = f.serve(r); err == nil {
			answer(http.StatusAccepted, payload)
			return
		}
	default:
		err = refusal{code: http.StatusMethodNotAllowed, text: "GET or POST"}
	}
	if err == nil {
		answer(http.StatusOK, payload)
		return
	}
	var refused refusal
	if !errors.As(err, &refused) {
		slog.Error("faucet", "method", r.Method, "error", err)
		refused = refusal{code: http.StatusServiceUnavailable, text: "the faucet cannot reach the asset layer or pay for gas now; try again in a few minutes"}
	}
	said := map[string]string{"error": refused.text}
	if refused.bound != "" {
		said["bound_to"] = refused.bound
	}
	answer(refused.code, said)
}

// terms says what the faucet gives.
func (f *faucetDesk) terms() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return map[string]any{
		"chain_id": f.desk.chainID, "contract": f.desk.registry, "vault": f.vault, "stake": f.amount.String(),
		"per_ip": f.perIP, "left_today": max(0, f.perDay-f.recent()),
	}
}

// recent counts the last day's grants.
func (f *faucetDesk) recent() (count int) {
	for _, grant := range f.grants {
		if f.now().Sub(grant.At) < faucetDay {
			count++
		}
	}
	return count
}

// broughtBy lists the addresses one network has brought, the first one first.
func (f *faucetDesk) broughtBy(from string) (out []*grantRecord) {
	for _, grant := range f.grants {
		if grant.From == from {
			out = append(out, grant)
		}
	}
	slices.SortFunc(out, func(a, b *grantRecord) int { return a.At.Compare(b.At) })
	return out
}

func parseAccount(text string) (string, error) {
	address := strings.ToLower(strings.TrimSpace(text))
	if len(address) != 42 || !strings.HasPrefix(address, "0x") || strings.Trim(address[2:], "0123456789abcdef") != "" || strings.Trim(address[2:], "0") == "" {
		return "", refusal{code: http.StatusBadRequest, text: "address has to be a wallet's 0x address"}
	}
	return address, nil
}

// held reads whether an address has had its grant, and what it has staked.
func (f *faucetDesk) held(ctx context.Context, address string) (bool, *big.Int, error) {
	data, err := evmtx.AddressArgument("granted(address)", address)
	if err != nil {
		return false, nil, err
	}
	granted, err := f.desk.number(ctx, f.desk.registry, data)
	if err != nil {
		return false, nil, err
	}
	if data, err = evmtx.AddressArgument("staked(address)", address); err != nil {
		return false, nil, err
	}
	staked, err := f.desk.number(ctx, f.vault, data)
	return granted.Sign() != 0, staked, err
}

func (f *faucetDesk) standing(r *http.Request) (any, error) {
	address, err := parseAccount(r.URL.Query().Get("address"))
	if err != nil {
		return nil, err
	}
	granted, staked, err := f.held(r.Context(), address)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"address": address, "granted": granted, "staked": staked.String(), "pending": false}
	f.mu.Lock()
	defer f.mu.Unlock()
	if grant := f.grants[address]; grant != nil && grant.Tx != "" {
		out["tx"], out["pending"] = grant.Tx, !granted && grant.open
	}
	return out, nil
}

// serve grants an address its stake. It answers as soon as the transaction is
// sent, and gives the same answer to whoever asks again while it is mined.
func (f *faucetDesk) serve(r *http.Request) (any, error) {
	var body struct {
		Address string `json:"address"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&body); err != nil {
		return nil, refusal{code: http.StatusBadRequest, text: `send {"address": "0x…"}`}
	}
	address, err := parseAccount(body.Address)
	if err != nil {
		return nil, err
	}
	from, err := networkOf(r, f.proxies)
	if err != nil {
		return nil, err
	}
	granted, staked, err := f.held(r.Context(), address)
	if err != nil {
		return nil, err
	}
	if granted {
		return nil, refusal{code: http.StatusConflict, text: "this address has had its free bandwidth; each address gets it once"}
	}
	if staked.Sign() != 0 {
		return nil, refusal{code: http.StatusConflict, text: "this address has LINKIS staked already"}
	}
	grant, sent, err := f.reserve(address, from)
	if err != nil {
		return nil, err
	}
	if sent == "" {
		// Whoever asked may hang up; what is under way is finished.
		if sent, err = f.grant(context.WithoutCancel(r.Context()), grant); err != nil {
			return nil, err
		}
	}
	return map[string]any{"address": address, "tx": sent, "stake": f.amount.String()}, nil
}

// reserve counts an address against the limits before anything is sent, so
// that requests at the same time cannot pass them together. An address that is
// being served gets the transaction that serves it.
func (f *faucetDesk) reserve(address, from string) (*grantRecord, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if grant := f.grants[address]; grant != nil {
		if grant.open && grant.Tx == "" {
			return nil, "", refusal{code: http.StatusConflict, text: "this address is being served; ask again in a few seconds"}
		}
		if grant.open {
			return grant, grant.Tx, nil
		}
		// Sent by a process that is gone and not mined, or failed: it has been
		// counted, and is sent again.
		grant.open, grant.Tx = true, ""
		return grant, "", f.save()
	}
	if brought := f.broughtBy(from); len(brought) >= f.perIP {
		first := brought[0].Address
		return nil, "", refusal{http.StatusForbidden, "this network is tied to another address; free bandwidth is for one address a network", first[:6] + "…" + first[38:]}
	}
	if f.recent() >= f.perDay {
		return nil, "", refusal{code: http.StatusTooManyRequests, text: "the faucet has given all it gives in a day; try again tomorrow"}
	}
	grant := &grantRecord{Address: address, From: from, At: f.now().UTC(), open: true}
	f.grants[address] = grant
	if err := f.save(); err != nil {
		delete(f.grants, address)
		return nil, "", err
	}
	return grant, "", nil
}

// release undoes a reservation nothing came of.
func (f *faucetDesk) release(grant *grantRecord) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.grants, grant.Address)
	if err := f.save(); err != nil {
		slog.Error("faucet journal", "error", err)
	}
}

// grant sends the transaction and leaves a goroutine to see it mined.
func (f *faucetDesk) grant(ctx context.Context, grant *grantRecord) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	data, err := evmtx.AddressArgument("grant(address)", grant.Address)
	if err != nil {
		f.release(grant)
		return "", err
	}
	f.sending.Lock()
	defer f.sending.Unlock()
	if f.sender == nil {
		if f.sender, err = f.desk.sender(ctx); err != nil {
			f.release(grant)
			return "", err
		}
	}
	submission, err := f.sender.Submit(ctx, l2send.Call{What: "grant", To: f.desk.registry, Data: data})
	if err != nil {
		// Whatever went wrong, the next one asks the network for its nonce.
		f.sender = nil
		f.release(grant)
		return "", err
	}
	sent := submission.Hash()
	f.mu.Lock()
	grant.Tx = sent
	err = f.save()
	f.mu.Unlock()
	if err != nil {
		slog.Error("faucet journal", "error", err)
	}
	f.watching.Add(1)
	go func() {
		defer f.watching.Done()
		ctx, cancel := context.WithTimeout(f.life, 30*time.Minute)
		defer cancel()
		if err := submission.Confirm(ctx); err != nil {
			slog.Error("grant not confirmed", "address", grant.Address, "error", err)
			f.sending.Lock()
			f.sender = nil
			f.sending.Unlock()
		}
		f.mu.Lock()
		grant.open = false
		f.mu.Unlock()
	}()
	return sent, nil
}
