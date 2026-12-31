// linkis-submit carries a cashout this chain has attested to the asset layer.
//
// The signatures are the authorisation, and the paying contract is
// permissionless, so this program holds no privilege: it reads a claimable
// cashout from any node, builds the call the contract expects, and pays the
// gas. Anyone may run it, and running it twice is harmless because the
// contract refuses a cashout it has already executed.
//
// It replaces the old relayer, which claimed work from the coordinator's
// PostgreSQL outbox over a signed HTTP API. That coordinator no longer
// exists: the chain keeps the cashout and its signatures in its own state,
// where every node can serve it with a proof, so a queue in a database
// between the two chains is a component with nothing left to do.
package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/P-HOW/linkis/chain"
	"github.com/P-HOW/linkis/chain/l2"
	"github.com/P-HOW/linkis/internal/cashout"
	"github.com/P-HOW/linkis/internal/evmtx"
	"github.com/P-HOW/linkis/internal/l2send"
)

type config struct {
	node          string
	cashoutID     string
	rootEpoch     uint64
	freeze        string
	rpc           string
	keyFile       string
	gasLimit      uint64
	confirmations uint64
	timeout       time.Duration
	dryRun        bool
}

func parseFlags(arguments []string, out io.Writer) (config, error) {
	var settings config
	flags := flag.NewFlagSet("linkis-submit", flag.ContinueOnError)
	flags.SetOutput(out)
	flags.StringVar(&settings.node, "node", "", "base URL of any chain node, e.g. http://127.0.0.1:26700")
	flags.StringVar(&settings.cashoutID, "cashout", "", "the cashout's id on this chain")
	flags.Uint64Var(&settings.rootEpoch, "root", 0, "instead of a cashout, the reward epoch to publish and pay out")
	flags.StringVar(&settings.freeze, "freeze", "", "instead of a cashout, the jailed stake account whose freeze to carry out")
	flags.StringVar(&settings.rpc, "rpc", "", "asset-layer JSON-RPC endpoint")
	flags.StringVar(&settings.keyFile, "key", "", "file holding the submitter's hex EVM private key")
	flags.Uint64Var(&settings.gasLimit, "gas-limit", 0, "gas limit for the submission; 0 estimates it")
	flags.Uint64Var(&settings.confirmations, "confirmations", 2, "asset-layer blocks to wait for")
	flags.DurationVar(&settings.timeout, "timeout", 3*time.Minute, "overall deadline")
	flags.BoolVar(&settings.dryRun, "dry-run", false, "print the call and stop without sending it")
	if err := flags.Parse(arguments); err != nil {
		return config{}, err
	}
	chosen := 0
	for _, set := range []bool{settings.cashoutID != "", settings.rootEpoch != 0, settings.freeze != ""} {
		if set {
			chosen++
		}
	}
	if settings.node == "" || chosen != 1 || settings.rpc == "" {
		return config{}, errors.New("-node, -rpc and exactly one of -cashout, -root or -freeze are required")
	}
	if !settings.dryRun && settings.keyFile == "" {
		return config{}, errors.New("-key is required unless -dry-run is set")
	}
	return settings, nil
}

// stateReply is what a node's /state returns.
type stateReply struct {
	Key    string          `json:"key"`
	Height int64           `json:"height"`
	Root   string          `json:"root"`
	Found  bool            `json:"found"`
	Value  json.RawMessage `json:"value"`
	Proof  string          `json:"proof"`
}

// fetchCashout reads one cashout from a node.
func fetchCashout(ctx context.Context, client *http.Client, node, id string) (chain.Cashout, stateReply, error) {
	reply, err := fetchState(ctx, client, node, chain.CashoutKey(id), "cashout "+id)
	if err != nil {
		return chain.Cashout{}, reply, err
	}
	var record chain.Cashout
	if err := json.Unmarshal(reply.Value, &record); err != nil {
		return chain.Cashout{}, reply, fmt.Errorf("decoding cashout %s: %w", id, err)
	}
	return record, reply, nil
}

// fetchClaims reads every leaf of a reward epoch, in the order of its root.
func fetchClaims(ctx context.Context, client *http.Client, node string, epoch uint64) ([]chain.RewardClaim, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/claims?epoch=%d", strings.TrimRight(node, "/"), epoch), nil)
	if err != nil {
		return nil, err
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("asking for the rewards of epoch %d: %w", epoch, err)
	}
	defer response.Body.Close()
	var answer struct {
		Error  string              `json:"error"`
		Claims []chain.RewardClaim `json:"claims"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 64<<20)).Decode(&answer); err != nil {
		return nil, fmt.Errorf("decoding the rewards of epoch %d: %w", epoch, err)
	}
	if answer.Error != "" {
		return nil, errors.New(answer.Error)
	}
	return answer.Claims, nil
}

// fetchPublication reads a settled epoch's reward-root publication.
func fetchPublication(ctx context.Context, client *http.Client, node string, epoch uint64) (chain.RootPublication, stateReply, error) {
	what := fmt.Sprintf("publication of reward epoch %d", epoch)
	reply, err := fetchState(ctx, client, node, chain.PublicationKey(epoch), what)
	if err != nil {
		return chain.RootPublication{}, reply, err
	}
	var record chain.RootPublication
	if err := json.Unmarshal(reply.Value, &record); err != nil {
		return chain.RootPublication{}, reply, fmt.Errorf("decoding the %s: %w", what, err)
	}
	return record, reply, nil
}

// fetchState reads one record from a node's committed state.
func fetchState(ctx context.Context, client *http.Client, node, key, what string) (stateReply, error) {
	base := strings.TrimRight(strings.TrimSpace(node), "/")
	endpoint := base + "/state?key=" + url.QueryEscape(key)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return stateReply{}, err
	}
	response, err := client.Do(request)
	if err != nil {
		return stateReply{}, fmt.Errorf("asking %s for the %s: %w", base, what, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return stateReply{}, err
	}
	if response.StatusCode != http.StatusOK {
		return stateReply{}, fmt.Errorf("node answered %d: %s", response.StatusCode, strings.TrimSpace(string(body)))
	}
	var reply stateReply
	if err := json.Unmarshal(body, &reply); err != nil {
		return stateReply{}, fmt.Errorf("decoding the node's answer: %w", err)
	}
	if !reply.Found {
		return reply, fmt.Errorf("%s is not in the chain's state at height %d", what, reply.Height)
	}
	return reply, nil
}

// callFor turns a record into the call the paying contract expects.
//
// It refuses anything the contract would refuse, so a submission that cannot
// succeed is not paid for: a cashout the chain has not called claimable, one
// whose expiry has passed, one for another chain. The threshold itself is not
// re-derived here -- the chain decided it against the stake, and a second
// opinion in the transport would be a second rule to keep in step.
func callFor(record chain.Cashout, chainID uint64, now time.Time) ([]byte, cashout.Message, error) {
	if !record.Claimable {
		return nil, cashout.Message{}, fmt.Errorf(
			"cashout %s is not claimable: %d signatures against a staked total of %d",
			record.ID, len(record.Signatures), record.StakeTotal)
	}
	if len(record.Signatures) == 0 {
		return nil, cashout.Message{}, fmt.Errorf("cashout %s carries no signatures", record.ID)
	}
	if record.DestinationChainID != chainID {
		return nil, cashout.Message{}, fmt.Errorf(
			"cashout %s is for chain %d and this endpoint is chain %d",
			record.ID, record.DestinationChainID, chainID)
	}
	expiry := time.UnixMilli(record.Expiry).UTC()
	if !expiry.After(now) {
		return nil, cashout.Message{}, fmt.Errorf("cashout %s expired at %s", record.ID, expiry.Format(time.RFC3339))
	}
	if record.MessageID.IsZero() {
		return nil, cashout.Message{}, fmt.Errorf("cashout %s has no message id", record.ID)
	}
	message := cashout.Message{
		ProtocolVersion:     record.ProtocolVersion,
		SourceNetworkID:     record.SourceNetworkID,
		SourceL1Height:      int64(record.SourceL1Height),
		SourceAppHash:       record.SourceAppHash.String(),
		CashoutID:           record.MessageID.String(),
		Recipient:           record.Recipient,
		Amount:              record.Amount,
		Nonce:               record.Nonce,
		DestinationChainID:  record.DestinationChainID,
		DestinationContract: record.DestinationContract,
		Expiry:              expiry,
	}
	signatures := make([][]byte, 0, len(record.Signatures))
	for _, signature := range record.Signatures {
		signatures = append(signatures, signature.Signature)
	}
	data, err := evmtx.ExecuteCashout(message, signatures)
	if err != nil {
		return nil, cashout.Message{}, fmt.Errorf("building the call for cashout %s: %w", record.ID, err)
	}
	return data, message, nil
}

// freezeCallFor builds StakeVault.freeze for a jail, refusing what the vault
// would refuse, as callFor does for a cashout.
func freezeCallFor(record chain.Freeze, chainID uint64) ([]byte, error) {
	if !record.Claimable {
		return nil, fmt.Errorf("the freeze of %s is not attested: %d signatures against a staked total of %d",
			record.Account, len(record.Signatures), record.StakeTotal)
	}
	if len(record.Signatures) == 0 {
		return nil, fmt.Errorf("the freeze of %s carries no signatures", record.Account)
	}
	if record.DestinationChainID != chainID {
		return nil, fmt.Errorf("the freeze of %s is for chain %d and this endpoint is chain %d",
			record.Account, record.DestinationChainID, chainID)
	}
	signatures := make([][]byte, 0, len(record.Signatures))
	for _, signature := range record.Signatures {
		signatures = append(signatures, signature.Signature)
	}
	data, err := evmtx.FreezeStake(record.Account, [32]byte(record.Evidence), signatures)
	if err != nil {
		return nil, fmt.Errorf("building the freeze of %s: %w", record.Account, err)
	}
	return data, nil
}

// rootCallFor builds RewardRootManager.publish for a publication, refusing
// what the contract would refuse, as callFor does for a cashout.
func rootCallFor(record chain.RootPublication, claims []chain.RewardClaim, chainID uint64, now time.Time) ([]byte, error) {
	if !record.Claimable {
		return nil, fmt.Errorf("reward epoch %d is not publishable: %d signatures against a staked total of %d",
			record.Epoch, len(record.Signatures), record.StakeTotal)
	}
	if len(record.Signatures) == 0 {
		return nil, fmt.Errorf("reward epoch %d carries no signatures", record.Epoch)
	}
	if record.DestinationChainID != chainID {
		return nil, fmt.Errorf("reward epoch %d is for chain %d and this endpoint is chain %d",
			record.Epoch, record.DestinationChainID, chainID)
	}
	message := record.Message()
	if !message.Expiry.After(now) {
		return nil, fmt.Errorf("publication of reward epoch %d expired at %s", record.Epoch, message.Expiry.Format(time.RFC3339))
	}
	data, err := record.Call(claims)
	if err != nil {
		return nil, fmt.Errorf("building the publication of reward epoch %d: %w", record.Epoch, err)
	}
	return data, nil
}

// readKey loads a hex private key from a file, refusing a file others can read.
func readKey(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("%s is readable by others (mode %04o)", path, info.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(string(raw)), "0X"), "0x")
	if len(trimmed) != 64 {
		return nil, fmt.Errorf("key must be 64 hex characters, got %d", len(trimmed))
	}
	key, err := hex.DecodeString(strings.ToLower(trimmed))
	if err != nil {
		return nil, errors.New("key is not hex")
	}
	return key, nil
}

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "linkis-submit:", err)
		os.Exit(1)
	}
}

// job is one call to make on the asset layer.
type job struct {
	what    string
	to      string
	data    []byte
	reader  *l2.Reader
	chainID uint64
}

// prepare reads what is to be carried across and builds the call for it.
func prepare(ctx context.Context, client *http.Client, settings config, stdout io.Writer) (job, error) {
	if settings.freeze != "" {
		// The record is kept per asset-layer chain, so the chain id is read
		// first; any address will do for a reader that only asks for it.
		_, chainID, err := l2send.Open(ctx, settings.rpc, settings.freeze)
		if err != nil {
			return job{}, err
		}
		what := "freeze of " + settings.freeze
		reply, err := fetchState(ctx, client, settings.node, chain.FreezeKey(chainID, settings.freeze), what)
		if err != nil {
			return job{}, err
		}
		var record chain.Freeze
		if err := json.Unmarshal(reply.Value, &record); err != nil {
			return job{}, fmt.Errorf("decoding the %s: %w", what, err)
		}
		fmt.Fprintf(stdout, "%s read at chain height %d under state root %s\n", what, reply.Height, reply.Root)
		reader, chainID, err := l2send.Open(ctx, settings.rpc, record.DestinationContract)
		if err != nil {
			return job{}, err
		}
		data, err := freezeCallFor(record, chainID)
		if err != nil {
			return job{}, err
		}
		fmt.Fprintf(stdout, "%d signatures freezing %s in %s on chain %d, evidence %s\n",
			len(record.Signatures), record.Account, record.DestinationContract, chainID, record.Evidence)
		return job{what: what, to: record.DestinationContract, data: data, reader: reader, chainID: chainID}, nil
	}
	if settings.rootEpoch != 0 {
		record, reply, err := fetchPublication(ctx, client, settings.node, settings.rootEpoch)
		if err != nil {
			return job{}, err
		}
		fmt.Fprintf(stdout, "publication of reward epoch %d read at chain height %d under state root %s\n",
			record.Epoch, reply.Height, reply.Root)
		reader, chainID, err := l2send.Open(ctx, settings.rpc, record.DestinationContract)
		if err != nil {
			return job{}, err
		}
		claims, err := fetchClaims(ctx, client, settings.node, settings.rootEpoch)
		if err != nil {
			return job{}, err
		}
		data, err := rootCallFor(record, claims, chainID, time.Now().UTC())
		if err != nil {
			return job{}, err
		}
		fmt.Fprintf(stdout, "%d signatures publishing root %s with %d rewards as asset-layer epoch %d on chain %d\n",
			len(record.Signatures), record.Root, len(claims), record.EpochID, chainID)
		return job{what: fmt.Sprintf("reward root of epoch %d", record.Epoch), to: record.DestinationContract,
			data: data, reader: reader, chainID: chainID}, nil
	}
	record, reply, err := fetchCashout(ctx, client, settings.node, settings.cashoutID)
	if err != nil {
		return job{}, err
	}
	fmt.Fprintf(stdout, "cashout %s read at chain height %d under state root %s\n",
		record.ID, reply.Height, reply.Root)
	reader, chainID, err := l2send.Open(ctx, settings.rpc, record.DestinationContract)
	if err != nil {
		return job{}, err
	}
	data, message, err := callFor(record, chainID, time.Now().UTC())
	if err != nil {
		return job{}, err
	}
	fmt.Fprintf(stdout, "%d signatures carrying %s to %s on chain %d, expiring %s\n",
		len(record.Signatures), message.Amount, message.Recipient, chainID,
		message.Expiry.Format(time.RFC3339))
	return job{what: "cashout " + record.ID, to: message.DestinationContract, data: data,
		reader: reader, chainID: chainID}, nil
}

func run(arguments []string, stdout, stderr io.Writer) error {
	settings, err := parseFlags(arguments, stderr)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), settings.timeout)
	defer cancel()

	client := &http.Client{Timeout: 30 * time.Second}
	job, err := prepare(ctx, client, settings, stdout)
	if err != nil {
		return err
	}
	if settings.dryRun {
		fmt.Fprintf(stdout, "to %s\ndata 0x%s\n", job.to, hex.EncodeToString(job.data))
		return nil
	}
	key, err := readKey(settings.keyFile)
	if err != nil {
		return err
	}
	sender, err := l2send.NewSender(ctx, job.reader, job.chainID, key, settings.confirmations, stdout, stderr)
	if err != nil {
		return err
	}
	return sender.Do(ctx, l2send.Call{What: job.what, To: job.to, Data: job.data, GasLimit: settings.gasLimit})
}
