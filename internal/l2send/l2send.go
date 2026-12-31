// Package l2send makes a call on the asset layer and sees it mined.
package l2send

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/P-HOW/linkis/chain"
	"github.com/P-HOW/linkis/chain/l2"
	"github.com/P-HOW/linkis/internal/evmtx"
)

// Waiting on the asset layer. Package variables so tests can shorten them.
var (
	PollEvery = 3 * time.Second
	// ReplaceAfter is how long a submission may go unmined before it is
	// signed again at the same nonce and a higher price. A legacy price that
	// the base fee has outrun is never mined until the fee falls, and on
	// Sepolia it rose 3.3-fold within the two minutes one cashout waited
	// (2026-12-11).
	ReplaceAfter = 90 * time.Second
)

// Sender signs calls with one account, each at the nonce after the last.
type Sender struct {
	Reader  *l2.Reader
	ChainID uint64
	Address string
	// Confirmations is how many blocks deep a call has to be.
	Confirmations  uint64
	Stdout, Stderr io.Writer

	key   []byte
	nonce uint64
}

// NewSender reads where the account stands.
func NewSender(ctx context.Context, reader *l2.Reader, chainID uint64, key []byte, confirmations uint64, stdout, stderr io.Writer) (*Sender, error) {
	address, err := evmtx.Address(key)
	if err != nil {
		return nil, err
	}
	s := &Sender{Reader: reader, ChainID: chainID, Address: address, Confirmations: confirmations,
		Stdout: stdout, Stderr: stderr, key: key}
	if s.nonce, err = s.ask(ctx, "eth_getTransactionCount", address, "pending"); err != nil {
		return nil, fmt.Errorf("reading the submitter's nonce: %w", err)
	}
	return s, nil
}

func (s *Sender) ask(ctx context.Context, method string, params ...any) (uint64, error) {
	var answer string
	if err := s.Reader.Call(ctx, method, params, &answer); err != nil {
		return 0, err
	}
	return Quantity(answer)
}

// Call is one call to a contract.
type Call struct {
	What, To string
	Data     []byte
	// GasLimit is estimated when zero.
	GasLimit uint64
}

// Submission is one call signed at a fixed nonce, priced again while it waits.
type Submission struct {
	sender   *Sender
	call     Call
	nonce    uint64
	gasLimit uint64
	price    uint64
	hashes   []string
}

// Hash is that of the latest signing.
func (s *Submission) Hash() string { return s.hashes[len(s.hashes)-1] }

// Do makes a call and waits until it is mined and deep enough.
func (s *Sender) Do(ctx context.Context, call Call) error {
	sub, err := s.Submit(ctx, call)
	if err != nil {
		return err
	}
	return sub.Confirm(ctx)
}

// Submit sends a call without waiting for it.
func (s *Sender) Submit(ctx context.Context, call Call) (*Submission, error) {
	// A call that would revert is not worth paying for, and the revert reason
	// is the most useful thing this can report.
	message := map[string]string{"from": s.Address, "to": call.To, "data": "0x" + hex.EncodeToString(call.Data)}
	var simulated string
	if err := s.Reader.Call(ctx, "eth_call", []any{message, "latest"}, &simulated); err != nil {
		return nil, fmt.Errorf("the contract would refuse the %s: %w", call.What, err)
	}
	gasLimit := call.GasLimit
	if gasLimit == 0 {
		// A fixed limit is a guess about the network's gas schedule, and a
		// short one is paid for in full and reverts: a cashout took 743,469
		// gas on Sepolia (2026-12-11) against the old default of 600,000.
		estimated, err := s.ask(ctx, "eth_estimateGas", message)
		if err != nil {
			return nil, fmt.Errorf("estimating gas for the %s: %w", call.What, err)
		}
		gasLimit = estimated*3/2 + 50_000
	}
	sub := &Submission{sender: s, call: call, nonce: s.nonce, gasLimit: gasLimit}
	if err := sub.send(ctx); err != nil {
		return nil, err
	}
	s.nonce++
	return sub, nil
}

// send signs the call at the current quote, and over the last price if this
// replaces an earlier signing.
func (s *Submission) send(ctx context.Context) error {
	quote, err := s.sender.ask(ctx, "eth_gasPrice")
	if err != nil {
		return fmt.Errorf("reading the gas price: %w", err)
	}
	price := chain.CarryPrice(quote)
	if s.price != 0 {
		price = max(price, chain.BumpedPrice(s.price))
	}
	raw, hash, err := evmtx.SignLegacy(evmtx.LegacyTransaction{
		Nonce: s.nonce, GasPrice: price, GasLimit: s.gasLimit, ChainID: s.sender.ChainID,
		To: s.call.To, Data: s.call.Data,
	}, s.sender.key)
	if err != nil {
		return err
	}
	replacing := s.price != 0
	s.price = price
	var sent string
	if err := s.sender.Reader.Call(ctx, "eth_sendRawTransaction", []any{"0x" + hex.EncodeToString(raw)}, &sent); err != nil {
		return fmt.Errorf("submitting the %s: %w", s.call.What, err)
	}
	s.hashes = append(s.hashes, hash)
	verb := "submitted"
	if replacing {
		verb = "replaced it with"
	}
	fmt.Fprintf(s.sender.Stdout, "%s %s from %s (nonce %d, gas %d, gas price %s)\n", verb, sent, s.sender.Address, s.nonce,
		s.gasLimit, strconv.FormatUint(price, 10))
	if sent != hash {
		fmt.Fprintf(s.sender.Stderr, "warning: the endpoint reports %s and the signed hash is %s\n", sent, hash)
	}
	return nil
}

// Confirm waits for one of the submission's signings to be mined and to stay
// mined, signing it again at a higher price whenever ReplaceAfter passes with
// none mined.
func (s *Submission) Confirm(ctx context.Context) error {
	reader := s.sender.Reader
	lastSent := time.Now()
	for {
		for _, hash := range s.hashes {
			var receipt struct {
				BlockNumber string `json:"blockNumber"`
				Status      string `json:"status"`
				GasUsed     string `json:"gasUsed"`
			}
			if err := reader.Call(ctx, "eth_getTransactionReceipt", []any{hash}, &receipt); err != nil || receipt.BlockNumber == "" {
				continue
			}
			mined, err := Quantity(receipt.BlockNumber)
			if err != nil {
				return err
			}
			status, err := Quantity(receipt.Status)
			if err != nil {
				return err
			}
			if status != 1 {
				return fmt.Errorf("%s was mined in block %d and reverted", hash, mined)
			}
			head, err := reader.Head(ctx)
			if err != nil {
				return err
			}
			if head >= mined+s.sender.Confirmations {
				used, err := Quantity(receipt.GasUsed)
				if err != nil {
					return err
				}
				fmt.Fprintf(s.sender.Stdout, "%s executed in block %d, %d confirmations deep, gas used %d\n",
					hash, mined, head-mined, used)
				return nil
			}
			lastSent = time.Now() // mined: wait for depth, never replace
		}
		if time.Since(lastSent) >= ReplaceAfter {
			if err := s.send(ctx); err != nil {
				fmt.Fprintf(s.sender.Stderr, "warning: %v\n", err)
			}
			lastSent = time.Now()
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("gave up waiting for %s: %w", strings.Join(s.hashes, ", "), ctx.Err())
		case <-time.After(PollEvery):
		}
	}
}

// Open connects to the asset layer at the contract being called. The reader
// is pointed at it because that is what is called; the stake contract is the
// chain's business.
func Open(ctx context.Context, rpc, contract string) (*l2.Reader, uint64, error) {
	reader, err := l2.NewReader(rpc, contract)
	if err != nil {
		return nil, 0, err
	}
	var chainHex string
	if err := reader.Call(ctx, "eth_chainId", []any{}, &chainHex); err != nil {
		return nil, 0, fmt.Errorf("reading the asset layer's chain id: %w", err)
	}
	chainID, err := Quantity(chainHex)
	if err != nil {
		return nil, 0, err
	}
	return reader, chainID, nil
}

// Quantity reads a JSON-RPC number.
func Quantity(encoded string) (uint64, error) {
	trimmed := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(encoded), "0X"), "0x")
	if trimmed == "" {
		return 0, errors.New("empty quantity")
	}
	value, ok := new(big.Int).SetString(trimmed, 16)
	if !ok || !value.IsUint64() {
		return 0, fmt.Errorf("quantity %q is not a 64-bit hex number", encoded)
	}
	return value.Uint64(), nil
}
