// Command linkis-chain runs and operates a Linkis layer-one node.
//
// There is no ABCI socket, no consensus sidecar and no separate observer: a
// node is one process that holds state, decides blocks with its peers, and
// reads the asset layer for itself.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/P-HOW/linkis/chain"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "keygen":
		err = runKeygen(os.Args[2:])
	case "genesis":
		err = runGenesis(os.Args[2:])
	case "start":
		err = runStart(os.Args[2:])
	case "inspect":
		err = runInspect(os.Args[2:])
	case "revive":
		err = runRevive(os.Args[2:])
	case "status":
		err = runStatus(os.Args[2:])
	case "stake":
		err = runStake(os.Args[2:])
	case "address":
		err = runAddress(os.Args[2:])
	case "bind":
		err = runBind(os.Args[2:])
	case "register-seat":
		err = runRegisterSeat(os.Args[2:])
	case "remove-seat":
		err = runRemoveSeat(os.Args[2:])
	case "send":
		err = runSend(os.Args[2:])
	case "register-provider":
		err = runRegisterProvider(os.Args[2:])
	case "remove-provider":
		err = runRemoveProvider(os.Args[2:])
	case "provide":
		err = runProvide(os.Args[2:])
	case "faucet":
		err = runFaucet(os.Args[2:])
	case "usage":
		err = runUsage(os.Args[2:])
	case "login":
		err = runLogin(os.Args[2:])
	case "login-deal":
		err = runLoginDeal(os.Args[2:])
	case "profile-hash":
		err = runProfileHash(os.Args[2:])
	case "count-tokens":
		err = runCountTokens(os.Args[2:])
	case "reward-root":
		err = runRewardRoot(os.Args[2:])
	case "kinds":
		for _, kind := range chain.TxKinds() {
			fmt.Println(kind)
		}
	case "-h", "--help", "help":
		usage()
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "linkis-chain:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `linkis-chain <command> [flags]

  keygen         create a consensus key
  genesis        build a genesis file from the asset layer's own state
  start          run a node
  inspect        prove that the home of a stopped node is whole, and say what it holds
  revive         prepare a copy of a home for a seat of a chain whose machines are all gone
  status         ask a node where it is
  stake          read what the asset layer says about an address
  address        derive the asset-layer address a key file controls
  bind           sign the proof that a stake account consents to a seat
  register-seat  claim a seat in the voting set
  remove-seat    give up a seat
  send           submit a transaction from a JSON body
  register-provider  lock a provider's bond and describe it, or change what is there
  remove-provider    take a provider out, and later its bond back
  provide        serve a provider's requests and keep it present on the chain
  faucet         serve the testnet faucet, which stakes a newcomer's first position
  usage          serve the map of where the network is used from, and the records behind it
  login          serve one node's share of the wallets Google and Apple accounts open
  login-deal     make and split the secret behind those wallets, once
  profile-hash   print the metadata hash a provider registers for a profile
  count-tokens   print how many tokens a file has, as providers count them
  reward-root    build an epoch's Merkle root and claim proofs from its entries
  kinds          list the transaction kinds this chain accepts
`)
}

// writeSecret stores key material readable only by its owner.
func writeSecret(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, content, 0o600)
}

func runKeygen(args []string) error {
	flags := flag.NewFlagSet("keygen", flag.ExitOnError)
	out := flags.String("out", "", "file to write the consensus key to")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("--out is required")
	}
	if _, err := os.Stat(*out); err == nil {
		// Overwriting a consensus key would forfeit a seat and, worse, could
		// make this node double-sign at a height the old key already voted at.
		return fmt.Errorf("%s already exists; refusing to replace a consensus key", *out)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	if err := writeSecret(*out, []byte(hex.EncodeToString(private)+"\n")); err != nil {
		return err
	}
	if err := writeSecret(*out+".pub", []byte("0x"+hex.EncodeToString(public)+"\n")); err != nil {
		return err
	}
	fmt.Printf("consensus key written to %s\npublic key 0x%s\n", *out, hex.EncodeToString(public))
	return nil
}

// loadConsensusKey reads an ed25519 private key. Its contents are never
// printed, here or anywhere else.
func loadConsensusKey(path string) (ed25519.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading consensus key: %w", err)
	}
	trimmed := strings.TrimSpace(string(raw))
	trimmed = strings.TrimPrefix(strings.TrimPrefix(trimmed, "0X"), "0x")
	decoded, err := hex.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("consensus key in %s is not hex", path)
	}
	switch len(decoded) {
	case ed25519.PrivateKeySize:
		return ed25519.PrivateKey(decoded), nil
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(decoded), nil
	default:
		return nil, fmt.Errorf("consensus key in %s is %d bytes, want %d or %d",
			path, len(decoded), ed25519.SeedSize, ed25519.PrivateKeySize)
	}
}

// loadEVMKey reads a secp256k1 private key.
func loadEVMKey(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading asset-layer key: %w", err)
	}
	trimmed := strings.TrimSpace(string(raw))
	trimmed = strings.TrimPrefix(strings.TrimPrefix(trimmed, "0X"), "0x")
	decoded, err := hex.DecodeString(trimmed)
	if err != nil {
		return nil, fmt.Errorf("asset-layer key in %s is not hex", path)
	}
	if len(decoded) != 32 {
		return nil, fmt.Errorf("asset-layer key in %s is %d bytes, want 32", path, len(decoded))
	}
	return decoded, nil
}

func loadGenesis(path string) (chain.Genesis, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return chain.Genesis{}, fmt.Errorf("reading genesis: %w", err)
	}
	var genesis chain.Genesis
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&genesis); err != nil {
		return chain.Genesis{}, fmt.Errorf("decoding genesis: %w", err)
	}
	if err := genesis.Validate(); err != nil {
		return chain.Genesis{}, fmt.Errorf("genesis: %w", err)
	}
	return genesis, nil
}

type peerList []string

func (p *peerList) String() string { return strings.Join(*p, ",") }

func (p *peerList) Set(value string) error {
	for _, entry := range strings.Split(value, ",") {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		if !strings.HasPrefix(trimmed, "http://") && !strings.HasPrefix(trimmed, "https://") {
			trimmed = "http://" + trimmed
		}
		*p = append(*p, trimmed)
	}
	return nil
}

func runStart(args []string) error {
	flags := flag.NewFlagSet("start", flag.ExitOnError)
	home := flags.String("home", "", "directory for state and blocks")
	genesisPath := flags.String("genesis", "", "genesis file")
	keyPath := flags.String("key", "", "consensus key file; omit to follow without voting")
	listen := flags.String("listen", "0.0.0.0:26700", "address to serve on")
	evm := flags.String("evm", "", "this node's own asset-layer JSON-RPC endpoint")
	stellarRPC := flags.String("stellar", "", "this node's own Stellar RPC endpoints, separated by commas; omit for public ones")
	stakeKey := flags.String("stake-key", "", "the seat's stake-account key file; when given, the node signs every committed cashout")
	verbose := flags.Bool("verbose", false, "log every declined proposal and vote")
	signFloor := flags.Uint("sign-floor-round", 2, "rounds to sit out at the first height voted at when the home holds no "+chain.SignStateFile+
		" (a node upgraded from a version that kept none may already have voted in them); 0 for a key that has never voted")
	archive := flags.Bool("archive", false, "keep every block that changed something, and every header, for good, "+
		"and fill in that history from other archives; a seat need not be one, a chain needs a few")
	noSnapshots := flags.Bool("no-snapshots", false, "export no state snapshots, and serve none: for a seat sharing a small host "+
		"with a node that exports; a chain needs some nodes that keep exporting, since a wiped node starts from them")
	heartbeat := flags.Duration("heartbeat", time.Minute, "longest a quiet chain goes without a block; blocks come sooner whenever there is "+
		"something to decide. 0 makes a block every interval, empty or not")
	usage := flags.String("usage", "", "directory to write down who asks this node for work, and from which network address; nothing is written when empty")
	proxies := flags.String("proxies", "", "addresses of reverse proxies whose X-Real-IP is believed, comma separated")
	trustHeight := flags.Uint64("trust-height", 0, "height of a block trusted to start from a snapshot, read from a node you trust; "+
		"needed only when this home is empty and the peers have pruned the chain from genesis")
	trustHash := flags.String("trust-hash", "", "hash of the block at --trust-height")
	profile := flags.String("pprof", "", "loopback address to serve Go profiles on, e.g. 127.0.0.1:6060; off when empty")
	var peers peerList
	flags.Var(&peers, "peer", "peer address (repeatable, or comma-separated)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *home == "" || *genesisPath == "" || *evm == "" {
		return errors.New("--home, --genesis and --evm are required")
	}
	var trust *chain.Trust
	if *trustHeight != 0 || *trustHash != "" {
		hash, err := chain.ParseHash(*trustHash)
		if err != nil || *trustHeight == 0 {
			return errors.New("--trust-height and --trust-hash go together, and the hash must be a block hash")
		}
		trust = &chain.Trust{Height: *trustHeight, Hash: hash}
	}
	genesis, err := loadGenesis(*genesisPath)
	if err != nil {
		return err
	}
	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}))

	config := chain.NodeConfig{
		Genesis: genesis, Home: *home, Listen: *listen, Peers: peers,
		EVMEndpoint: *evm, StellarEndpoint: *stellarRPC, Logger: logger, Heartbeat: *heartbeat, Archive: *archive,
		NoSnapshots: *noSnapshots, UsageDir: *usage,
	}
	if config.Proxies, err = proxyList(*proxies); err != nil {
		return fmt.Errorf("--proxies: %w", err)
	}
	if *keyPath != "" {
		key, err := loadConsensusKey(*keyPath)
		if err != nil {
			return err
		}
		config.Key = key
		config.SignFloorRound = uint32(*signFloor)
		config.Seat = chain.Seat{PubKey: "0x" + hex.EncodeToString(key.Public().(ed25519.PublicKey))}.Normalized().ID()
		// A node whose key is not in genesis can still start: it follows the
		// chain and begins voting as soon as it holds a seat.
		logger.Info("voting key loaded", "seat", config.Seat.Short())
	}
	if *stakeKey != "" {
		key, err := loadEVMKey(*stakeKey)
		if err != nil {
			return err
		}
		config.StakeKey = key
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// Before any store opens: a home that cannot catch up block by block is
	// brought up to a peer's snapshot here. A home that can is left alone.
	synced, err := chain.StateSync(ctx, config, trust, chain.DefaultTrustingPeriod)
	if err != nil {
		return fmt.Errorf("starting from a snapshot: %w", err)
	}
	if synced {
		logger.Info("started from a peer's snapshot")
	}
	if *profile != "" {
		if err := serveProfiles(*profile); err != nil {
			return err
		}
	}
	node, err := chain.NewNode(config)
	if err != nil {
		return err
	}
	defer node.Close()
	// ErrNeedsStateSync ends the process on purpose: the restart that follows
	// fetches a snapshot through the call above.
	return node.Run(ctx)
}

func runStatus(args []string) error {
	flags := flag.NewFlagSet("status", flag.ExitOnError)
	node := flags.String("node", "http://127.0.0.1:26700", "node address")
	if err := flags.Parse(args); err != nil {
		return err
	}
	var status chain.Status
	if err := getJSON(*node+"/status", &status); err != nil {
		return err
	}
	fmt.Printf("chain      %s\n", status.ChainID)
	fmt.Printf("genesis    %s\n", status.GenesisHash.Short())
	fmt.Printf("height     %d (round %d, %s)\n", status.Height, status.Round, status.Step)
	fmt.Printf("block      %s\n", status.BlockHash.Short())
	fmt.Printf("state root %s\n", status.StateRoot.Short())
	fmt.Printf("seats      %d holding %d power, quorum %d\n", status.Seats, status.Power, status.Quorum)
	fmt.Printf("this node  seat %s, voting %v\n", status.Seat.Short(), status.Voting)
	fmt.Printf("anchor     asset-layer block %d\n", status.AnchorBlock)
	fmt.Printf("mempool    %d waiting, %d peers\n", status.Mempool, status.Peers)
	return nil
}

func getJSON(url string, into any) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return httpJSON(ctx, "GET", url, nil, into)
}
