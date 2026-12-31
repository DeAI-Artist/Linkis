package main

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/P-HOW/linkis/chain"
	"github.com/P-HOW/linkis/chain/l2"
	"github.com/P-HOW/linkis/internal/evmtx"
	"github.com/P-HOW/linkis/internal/l2send"
	"github.com/decred/dcrd/dcrec/secp256k1/v4"
)

// registryDesk is a provider's business with ProviderRegistry.
type registryDesk struct {
	registry string
	reader   *l2.Reader
	chainID  uint64
	key      []byte
	address  string
}

// openDesk finds the registry through a node of this chain.
func openDesk(ctx context.Context, node, rpc, walletPath string) (*registryDesk, error) {
	var market struct {
		Schedule chain.MarketSchedule `json:"schedule"`
	}
	if err := getJSON(node+"/market", &market); err != nil {
		return nil, fmt.Errorf("asking %s for the provider registry: %w", node, err)
	}
	return openWallet(ctx, rpc, market.Schedule.Registry, walletPath)
}

// openWallet opens the asset layer at a contract with the wallet that calls
// it. The wallet is made if there is none: it only ever holds what this
// command locks and pays the gas with.
func openWallet(ctx context.Context, rpc, contract, walletPath string) (*registryDesk, error) {
	if _, err := os.Stat(walletPath); errors.Is(err, os.ErrNotExist) {
		key, err := secp256k1.GeneratePrivateKey()
		if err != nil {
			return nil, err
		}
		if err := writeSecret(walletPath, []byte(hex.EncodeToString(key.Serialize())+"\n")); err != nil {
			return nil, err
		}
		fmt.Printf("made a wallet in %s; keep a copy, what it locks and earns belongs to it\n", walletPath)
	}
	key, err := loadEVMKey(walletPath)
	if err != nil {
		return nil, err
	}
	desk := &registryDesk{registry: contract, key: key}
	if desk.address, err = evmtx.Address(key); err != nil {
		return nil, err
	}
	desk.reader, desk.chainID, err = l2send.Open(ctx, rpc, desk.registry)
	return desk, err
}

func (d *registryDesk) sender(ctx context.Context) (*l2send.Sender, error) {
	var answer string
	if err := d.reader.Call(ctx, "eth_getBalance", []any{d.address, "latest"}, &answer); err != nil {
		return nil, fmt.Errorf("reading the wallet's ETH: %w", err)
	}
	if strings.Trim(answer, "0x") == "" {
		return nil, fmt.Errorf("%s has no ETH to pay the gas with; send it some (0.01 is plenty on Sepolia) and run this again", d.address)
	}
	return l2send.NewSender(ctx, d.reader, d.chainID, d.key, 2, os.Stdout, os.Stderr)
}

// number calls a view that returns one number, or an address as one.
func (d *registryDesk) number(ctx context.Context, to string, data []byte) (*big.Int, error) {
	var answer string
	if err := d.reader.Call(ctx, "eth_call", []any{map[string]string{"to": to, "data": "0x" + hex.EncodeToString(data)}, "latest"}, &answer); err != nil {
		return nil, err
	}
	value, ok := new(big.Int).SetString(strings.TrimPrefix(answer, "0x"), 16)
	if !ok || len(answer) != 66 {
		return nil, fmt.Errorf("%s answered %q, not one word", to, answer)
	}
	return value, nil
}

func (d *registryDesk) view(ctx context.Context, to, signature string) (*big.Int, error) {
	return d.number(ctx, to, evmtx.Selector(signature))
}

func (d *registryDesk) tokensOf(ctx context.Context, token string) (*big.Int, error) {
	data, err := evmtx.AddressArgument("balanceOf(address)", d.address)
	if err != nil {
		return nil, err
	}
	return d.number(ctx, token, data)
}

func tokens(wei *big.Int) string {
	return strings.TrimSuffix(strings.TrimRight(new(big.Rat).SetFrac(wei, big.NewInt(1e18)).FloatString(6), "0"), ".")
}

func shortWord(text string) (word [32]byte) {
	copy(word[:], text)
	return word
}

// runRegisterProvider registers a provider on the asset layer, or brings its
// registration in line with the profile, key and services given here. What it
// finds done it leaves alone, so after any failure it is simply run again.
func runRegisterProvider(args []string) error {
	flags := flag.NewFlagSet("register-provider", flag.ContinueOnError)
	node := flags.String("node", "http://127.0.0.1:26701", "node of this chain")
	rpc := flags.String("rpc", "", "asset-layer JSON-RPC endpoints, comma separated, tried in order")
	name := flags.String("id", "", "the provider's name: 3 to 31 of a-z, 0-9 and -")
	keyPath := flags.String("key", "", "service key file; made if there is none")
	profilePath := flags.String("profile", "", "the provider's profile, JSON")
	offered := flags.String("services", chain.ServiceChat, "services offered, comma separated")
	walletPath := flags.String("wallet", "", "file with the asset-layer key that owns the provider; made if there is none")
	reward := flags.String("reward", "", "address rewards go to; default the wallet's")
	faucet := flags.String("faucet", "", "TestFaucet to take from what the wallet lacks of the bond")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *rpc == "" || *name == "" || *keyPath == "" || *profilePath == "" || *walletPath == "" {
		return errors.New("-rpc, -id, -key, -profile and -wallet are required")
	}
	raw, err := os.ReadFile(*profilePath)
	if err != nil {
		return err
	}
	profile, err := readProfile(raw)
	if err != nil {
		return fmt.Errorf("%s: %w", *profilePath, err)
	}
	digest, err := chain.ProfileHash(profile)
	if err != nil {
		return err
	}
	if _, err := os.Stat(*keyPath); errors.Is(err, os.ErrNotExist) {
		if err := runKeygen([]string{"-out", *keyPath}); err != nil {
			return err
		}
	}
	key, err := loadConsensusKey(*keyPath)
	if err != nil {
		return err
	}
	public := [32]byte(key.Public().(ed25519.PublicKey))
	services := strings.Split(*offered, ",")
	slices.Sort(services)
	var ids [][32]byte
	for _, service := range services {
		ids = append(ids, shortWord(service))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	desk, err := openDesk(ctx, *node, *rpc, *walletPath)
	if err != nil {
		return err
	}
	if *reward == "" {
		*reward = desk.address
	}
	held, _, err := desk.reader.Provider(ctx, desk.registry, *name, 0)
	if err != nil {
		return err
	}
	fmt.Printf("provider %s, owned by %s\n", *name, desk.address)
	call := l2send.Call{What: "registration", To: desk.registry}
	switch {
	case held.Registration != 0 && !strings.EqualFold(held.Operator, desk.address):
		return fmt.Errorf("the name %s is taken by %s", *name, held.Operator)
	case held.Leaving:
		return fmt.Errorf("%s has left; its name is free again once remove-provider has taken the bond back", *name)
	case held.Registration != 0 && held.MetadataHash == digest.String() && held.ServiceKey == "0x"+hex.EncodeToString(public[:]) &&
		strings.EqualFold(held.RewardAddress, *reward) && slices.Equal(held.Services, services):
		fmt.Println("already registered exactly like this")
		return nil
	case held.Registration != 0:
		call.What = "change"
		call.Data, err = evmtx.DescribeProvider(shortWord(*name), *reward, public, digest, ids, nil)
	}
	if err != nil {
		return err
	}
	sender, err := desk.sender(ctx)
	if err != nil {
		return err
	}
	if held.Registration == 0 {
		bond, err := desk.bond(ctx, sender, *faucet)
		if err != nil {
			return err
		}
		if call.Data, err = evmtx.DescribeProvider(shortWord(*name), *reward, public, digest, ids, bond); err != nil {
			return err
		}
	}
	if err := sender.Do(ctx, call); err != nil {
		return err
	}
	fmt.Println("done; the seats confirm it in about 3 minutes, and the running provider starts serving by itself then")
	return nil
}

// bond sees that the wallet holds the least bond the registry takes and that
// the registry may take it.
func (d *registryDesk) bond(ctx context.Context, sender *l2send.Sender, faucet string) (*big.Int, error) {
	bond, err := d.view(ctx, d.registry, "minimumBond()")
	if err != nil {
		return nil, fmt.Errorf("reading the least bond: %w", err)
	}
	contract, err := d.view(ctx, d.registry, "token()")
	if err != nil {
		return nil, fmt.Errorf("reading the registry's token: %w", err)
	}
	token := fmt.Sprintf("0x%040x", contract)
	balance, err := d.tokensOf(ctx, token)
	if err != nil {
		return nil, fmt.Errorf("reading the wallet's LINKIS: %w", err)
	}
	fmt.Printf("bond %s LINKIS, wallet holds %s\n", tokens(bond), tokens(balance))
	if lacking := new(big.Int).Sub(bond, balance); lacking.Sign() > 0 {
		if faucet == "" {
			return nil, fmt.Errorf("%s needs %s more LINKIS", d.address, tokens(lacking))
		}
		most, err := d.view(ctx, faucet, "maxClaim()")
		if err != nil || most.Sign() == 0 {
			return nil, fmt.Errorf("reading the faucet's limit: %v", err)
		}
		var claims []*l2send.Submission
		for lacking.Sign() > 0 {
			amount := lacking
			if amount.Cmp(most) > 0 {
				amount = most
			}
			data, err := evmtx.AddressUint256("claim(address,uint256)", d.address, amount)
			if err != nil {
				return nil, err
			}
			claim, err := sender.Submit(ctx, l2send.Call{What: "claim of test LINKIS", To: faucet, Data: data})
			if err != nil {
				return nil, err
			}
			claims = append(claims, claim)
			lacking = new(big.Int).Sub(lacking, amount)
		}
		for _, claim := range claims {
			if err := claim.Confirm(ctx); err != nil {
				return nil, err
			}
		}
	}
	allowed, err := evmtx.AddressPair("allowance(address,address)", d.address, d.registry)
	if err != nil {
		return nil, err
	}
	allowance, err := d.number(ctx, token, allowed)
	if err != nil {
		return nil, fmt.Errorf("reading the allowance: %w", err)
	}
	if allowance.Cmp(bond) < 0 {
		data, err := evmtx.AddressUint256("approve(address,uint256)", d.registry, bond)
		if err != nil {
			return nil, err
		}
		if err := sender.Do(ctx, l2send.Call{What: "approval of the bond", To: token, Data: data}); err != nil {
			return nil, err
		}
	}
	return bond, nil
}

// runRemoveProvider takes a provider out: the first time it deregisters it,
// and run again once the seven days are over it takes the bond back.
func runRemoveProvider(args []string) error {
	flags := flag.NewFlagSet("remove-provider", flag.ContinueOnError)
	node := flags.String("node", "http://127.0.0.1:26701", "node of this chain")
	rpc := flags.String("rpc", "", "asset-layer JSON-RPC endpoints, comma separated, tried in order")
	name := flags.String("id", "", "the provider's name")
	walletPath := flags.String("wallet", "", "file with the asset-layer key that owns the provider")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *rpc == "" || *name == "" || *walletPath == "" {
		return errors.New("-rpc, -id and -wallet are required")
	}
	if _, err := os.Stat(*walletPath); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	desk, err := openDesk(ctx, *node, *rpc, *walletPath)
	if err != nil {
		return err
	}
	held, until, err := desk.reader.Provider(ctx, desk.registry, *name, 0)
	if err != nil {
		return err
	}
	if held.Registration == 0 || !strings.EqualFold(held.Operator, desk.address) {
		return fmt.Errorf("%s has no provider named %s", desk.address, *name)
	}
	free := time.Unix(int64(until), 0).UTC()
	what, signature := "departure", "deregister(bytes32)"
	if held.Leaving {
		if time.Now().Before(free) {
			fmt.Printf("%s has left; its bond can be taken back from %s\n", *name, free.Format(time.RFC3339))
			return nil
		}
		what, signature = "withdrawal of the bond", "withdraw(bytes32)"
	}
	data, err := evmtx.Bytes32Argument(signature, shortWord(*name))
	if err != nil {
		return err
	}
	sender, err := desk.sender(ctx)
	if err != nil {
		return err
	}
	if err := sender.Do(ctx, l2send.Call{What: what, To: desk.registry, Data: data}); err != nil {
		return err
	}
	if !held.Leaving {
		if _, until, err = desk.reader.Provider(ctx, desk.registry, *name, 0); err != nil {
			return err
		}
		fmt.Printf("%s has left; run this again from %s to take the bond back\n", *name, time.Unix(int64(until), 0).UTC().Format(time.RFC3339))
	}
	return nil
}

func readProfile(raw []byte) (chain.ProviderProfile, error) {
	var profile chain.ProviderProfile
	decoder := json.NewDecoder(strings.NewReader(strings.TrimPrefix(string(raw), "\ufeff"))) // Notepad's mark
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&profile); err != nil {
		return profile, err
	}
	return profile, profile.Validate()
}
