package main

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/P-HOW/linkis/chain"
)

// runBind prints the proof that a stake account consents to a consensus key
// drawing voting power from it.
//
// It is a separate command because the two keys usually live apart: the
// consensus key on the node, the stake key in a wallet. The proof is EIP-191
// framed, so any ordinary wallet can produce the same bytes.
func runBind(args []string) error {
	flags := flag.NewFlagSet("bind", flag.ExitOnError)
	chainID := flags.String("chain-id", "", "chain identifier")
	pubkey := flags.String("pubkey", "", "consensus public key to bind")
	evmKey := flags.String("evm-key", "", "file holding the stake account's private key")
	show := flags.Bool("show-message", false, "print the message that gets signed")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *chainID == "" || *pubkey == "" || *evmKey == "" {
		return errors.New("--chain-id, --pubkey and --evm-key are required")
	}
	seat := chain.Seat{PubKey: *pubkey}.Normalized()
	if _, err := seat.VerifyKey(); err != nil {
		return err
	}
	key, err := loadEVMKey(*evmKey)
	if err != nil {
		return err
	}
	address, err := chain.EVMAddressOf(key)
	if err != nil {
		return err
	}
	message := chain.SeatBindingMessage(*chainID, seat.PubKey, address)
	if *show {
		fmt.Printf("message:\n%s\n\n", string(message))
	}
	proof, err := chain.SignEVMDigest(chain.PersonalDigest(message), key)
	if err != nil {
		return err
	}
	fmt.Printf("stake account %s\nproof 0x%s\n", address, hex.EncodeToString(proof))
	return nil
}

func runRegisterSeat(args []string) error {
	flags := flag.NewFlagSet("register-seat", flag.ExitOnError)
	node := flags.String("node", "http://127.0.0.1:26700", "node to submit through")
	chainID := flags.String("chain-id", "", "chain identifier; read from the node when omitted")
	keyPath := flags.String("key", "", "consensus key file")
	evmKey := flags.String("evm-key", "", "file holding the stake account's private key")
	endpoint := flags.String("endpoint", "", "this seat's gossip address")
	moniker := flags.String("moniker", "", "a name for this seat")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *keyPath == "" || *evmKey == "" {
		return errors.New("--key and --evm-key are required")
	}
	key, err := loadConsensusKey(*keyPath)
	if err != nil {
		return err
	}
	stakeKey, err := loadEVMKey(*evmKey)
	if err != nil {
		return err
	}
	identifier, err := resolveChainID(*node, *chainID)
	if err != nil {
		return err
	}
	address, err := chain.EVMAddressOf(stakeKey)
	if err != nil {
		return err
	}
	public := key.Public().(ed25519.PublicKey)
	seat := chain.Seat{PubKey: "0x" + hex.EncodeToString(public), L2Address: address,
		Endpoint: *endpoint, Moniker: *moniker}.Normalized()
	proof, err := chain.SignEVMDigest(
		chain.PersonalDigest(chain.SeatBindingMessage(identifier, seat.PubKey, seat.L2Address)), stakeKey)
	if err != nil {
		return err
	}
	body := &chain.RegisterSeat{
		PubKey: seat.PubKey, L2Address: seat.L2Address, Proof: proof,
		Endpoint: seat.Endpoint, Moniker: seat.Moniker,
	}
	return submit(*node, identifier, chain.Ed25519Signer(public), body, chain.SignWithEd25519(key))
}

func runRemoveSeat(args []string) error {
	flags := flag.NewFlagSet("remove-seat", flag.ExitOnError)
	node := flags.String("node", "http://127.0.0.1:26700", "node to submit through")
	chainID := flags.String("chain-id", "", "chain identifier; read from the node when omitted")
	keyPath := flags.String("key", "", "consensus key file")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *keyPath == "" {
		return errors.New("--key is required")
	}
	key, err := loadConsensusKey(*keyPath)
	if err != nil {
		return err
	}
	identifier, err := resolveChainID(*node, *chainID)
	if err != nil {
		return err
	}
	public := key.Public().(ed25519.PublicKey)
	body := &chain.RemoveSeat{PubKey: "0x" + hex.EncodeToString(public)}
	return submit(*node, identifier, chain.Ed25519Signer(public), body, chain.SignWithEd25519(key))
}

// runSend submits any transaction kind from a JSON body, so the business
// transactions need no bespoke command each.
func runSend(args []string) error {
	flags := flag.NewFlagSet("send", flag.ExitOnError)
	node := flags.String("node", "http://127.0.0.1:26700", "node to submit through")
	chainID := flags.String("chain-id", "", "chain identifier; read from the node when omitted")
	keyPath := flags.String("key", "", "consensus key file to sign with")
	evmKey := flags.String("evm-key", "", "asset-layer key to sign with instead")
	kind := flags.String("kind", "", "transaction kind; see `linkis-chain kinds`")
	bodyPath := flags.String("body", "-", "JSON body file, or - for standard input")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *kind == "" {
		return errors.New("--kind is required")
	}
	if (*keyPath == "") == (*evmKey == "") {
		return errors.New("exactly one of --key or --evm-key is required")
	}
	raw, err := readBody(*bodyPath)
	if err != nil {
		return err
	}
	identifier, err := resolveChainID(*node, *chainID)
	if err != nil {
		return err
	}
	// The body is decoded through the chain's own registry, so a bad field is
	// caught here rather than becoming a transaction that fails on chain.
	probe := chain.Tx{Kind: chain.TxKind(*kind), Body: raw}
	body, err := probe.Decode()
	if err != nil {
		return err
	}
	if *keyPath != "" {
		key, err := loadConsensusKey(*keyPath)
		if err != nil {
			return err
		}
		public := key.Public().(ed25519.PublicKey)
		return submit(*node, identifier, chain.Ed25519Signer(public), body, chain.SignWithEd25519(key))
	}
	key, err := loadEVMKey(*evmKey)
	if err != nil {
		return err
	}
	address, err := chain.EVMAddressOf(key)
	if err != nil {
		return err
	}
	signer, err := chain.EVMSigner(address)
	if err != nil {
		return err
	}
	return submit(*node, identifier, signer, body, chain.SignWithEVMKey(key))
}

func readBody(path string) ([]byte, error) {
	if path == "-" {
		return io.ReadAll(io.LimitReader(os.Stdin, 8<<20))
	}
	return os.ReadFile(path)
}

func resolveChainID(node, given string) (string, error) {
	if given != "" {
		return given, nil
	}
	var status chain.Status
	if err := getJSON(node+"/status", &status); err != nil {
		return "", fmt.Errorf("asking %s which chain it is on: %w", node, err)
	}
	if status.ChainID == "" {
		return "", errors.New("the node did not say which chain it is on")
	}
	return status.ChainID, nil
}

// submit builds, signs and sends a transaction, then waits for its outcome.
func submit(node, chainID string, signer chain.Signer, body chain.TxBody,
	sign func([]byte) ([]byte, error)) error {
	nonce, err := nextNonce(node, signer)
	if err != nil {
		return err
	}
	tx, err := chain.NewTx(chainID, signer, nonce, body, sign)
	if err != nil {
		return err
	}
	var accepted struct {
		Hash chain.Hash `json:"hash"`
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := httpJSON(ctx, "POST", node+"/tx", tx, &accepted); err != nil {
		return err
	}
	fmt.Printf("%s submitted as %s with nonce %d\n", body.Kind(), accepted.Hash, nonce)
	return await(node, accepted.Hash)
}

// nextNonce reads what state expects next from this signer.
func nextNonce(node string, signer chain.Signer) (uint64, error) {
	var answer struct {
		Found bool            `json:"found"`
		Value json.RawMessage `json:"value"`
	}
	if err := getJSON(node+"/state?key=nonces/"+string(signer), &answer); err != nil {
		return 0, err
	}
	if !answer.Found {
		return 0, nil
	}
	var nonce uint64
	if err := json.Unmarshal(answer.Value, &nonce); err != nil {
		return 0, fmt.Errorf("reading the nonce: %w", err)
	}
	return nonce, nil
}

// await waits for the transaction to be included and reports its outcome.
func await(node string, digest chain.Hash) error {
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		var result chain.TxResult
		err := getJSON(fmt.Sprintf("%s/result?hash=%s", node, digest), &result)
		if err == nil {
			if result.OK {
				fmt.Printf("applied at height %d\n", result.Height)
				return nil
			}
			// The transaction was admissible but could not be carried out. It
			// spent its nonce and changed nothing else.
			return fmt.Errorf("included at height %d but could not be applied", result.Height)
		}
		time.Sleep(time.Second)
	}
	return errors.New("not included within a minute")
}
