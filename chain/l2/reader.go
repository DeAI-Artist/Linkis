package l2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Reader reads the asset layer over JSON-RPC.
//
// Every node has its own Reader pointed at its own endpoints. That is the
// whole point: consensus compares what each node read for itself, so two nodes
// sharing one endpoint would be agreeing about nothing.
//
// A reader may hold several endpoints for the same network. It keeps using the
// one that last answered and moves to the next only when that one fails to
// answer at all -- a transport error, an HTTP error, a missing header. An
// answer, including a revert, is the network's answer and is never retried
// elsewhere, so failing over can make a node slower to be wrong but never
// makes it read a different fact. One public endpoint returning 502s was
// enough to make proposers decline blocks on the cloud chain.
type Reader struct {
	endpoints []string
	preferred atomic.Int32
	contract  string
	// verifier is the AttestationVerifier the vault last named, kept so the
	// signing total can be asked for in the same round trip as the vault.
	verifier atomic.Value
	client   *http.Client
	counter  atomic.Uint64
	// chunk bounds a single eth_getLogs range. Public endpoints refuse wide
	// ranges, and a refusal in the middle of a scan is indistinguishable from
	// "no events", which would silently drop stake. The width matters most
	// after the chain has been down for a while and has a long stretch to
	// read: some endpoints stop at 1400 blocks.
	chunk uint64
}

// NewReader builds a reader for one contract. endpoint is one JSON-RPC URL, or
// several separated by commas, tried in order when one fails to answer.
func NewReader(endpoint, contract string) (*Reader, error) {
	var endpoints []string
	for _, part := range strings.Split(endpoint, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		if !strings.HasPrefix(trimmed, "http://") && !strings.HasPrefix(trimmed, "https://") {
			return nil, fmt.Errorf("asset-layer endpoint must be http or https, got %q", trimmed)
		}
		endpoints = append(endpoints, trimmed)
	}
	if len(endpoints) == 0 {
		return nil, errors.New("asset-layer endpoint is required")
	}
	address, err := normalizeAddress(contract)
	if err != nil {
		return nil, fmt.Errorf("stake contract: %w", err)
	}
	return &Reader{
		endpoints: endpoints,
		contract:  address,
		client:    &http.Client{Timeout: 20 * time.Second},
		chunk:     1000,
	}, nil
}

// Contract reports the contract this reader watches.
func (r *Reader) Contract() string { return r.contract }

// SetChunk overrides the eth_getLogs range width.
func (r *Reader) SetChunk(blocks uint64) {
	if blocks > 0 {
		r.chunk = blocks
	}
}

type rpcRequest struct {
	Version string `json:"jsonrpc"`
	ID      uint64 `json:"id"`
	Method  string `json:"method"`
	Params  []any  `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	Version string          `json:"jsonrpc"`
	ID      uint64          `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

// Call makes one JSON-RPC request against this reader's endpoint.
//
// It exists so that a submitter carrying this chain's attestations to the
// asset layer uses the same endpoint, the same client and the same error
// handling the chain itself reads through, rather than a second RPC client
// that could differ from it in some detail nobody is testing.
func (r *Reader) Call(ctx context.Context, method string, params []any, out any) error {
	return r.call(ctx, method, params, out)
}

// Endpoints reports the endpoints this reader uses, in the order it tries them.
func (r *Reader) Endpoints() []string { return append([]string(nil), r.endpoints...) }

// unanswered is a failure to get an answer, as opposed to an answer: the only
// kind of failure worth asking another endpoint about.
type unanswered struct{ err error }

func (u unanswered) Error() string { return u.err.Error() }
func (u unanswered) Unwrap() error { return u.err }

// Unanswered reports whether err means no endpoint gave an answer, rather than
// the network answering with an error such as a revert.
func Unanswered(err error) bool {
	var failure unanswered
	return errors.As(err, &failure)
}

func (r *Reader) call(ctx context.Context, method string, params []any, out any) error {
	payload, err := json.Marshal(rpcRequest{
		Version: "2.0", ID: r.counter.Add(1), Method: method, Params: params,
	})
	if err != nil {
		return fmt.Errorf("encoding %s: %w", method, err)
	}
	first := int(r.preferred.Load())
	var last error
	for attempt := 0; attempt < len(r.endpoints); attempt++ {
		index := (first + attempt) % len(r.endpoints)
		err := r.callOne(ctx, r.endpoints[index], method, payload, out)
		if err == nil || !Unanswered(err) {
			if attempt > 0 {
				r.preferred.Store(int32(index))
			}
			return err
		}
		last = err
		if ctx.Err() != nil {
			break
		}
	}
	return last
}

// callOne asks one endpoint. A failure to get an answer is wrapped as
// unanswered; an error the network returned is not.
func (r *Reader) callOne(ctx context.Context, endpoint, method string, payload []byte, out any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := r.client.Do(request)
	if err != nil {
		return unanswered{fmt.Errorf("%s: %w", method, err)}
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 32<<20))
	if err != nil {
		return unanswered{fmt.Errorf("reading %s response: %w", method, err)}
	}
	if response.StatusCode != http.StatusOK {
		return unanswered{fmt.Errorf("%s returned HTTP %d", method, response.StatusCode)}
	}
	var decoded rpcResponse
	if err := json.Unmarshal(body, &decoded); err != nil {
		return unanswered{fmt.Errorf("decoding %s response: %w", method, err)}
	}
	if decoded.Error != nil {
		failure := fmt.Errorf("%s: %s (code %d)", method, decoded.Error.Message, decoded.Error.Code)
		// Only a call can be refused by the chain itself, when a contract
		// reverts. Any other refusal, such as a log range wider than an
		// endpoint's plan allows, says something about the endpoint.
		if method != "eth_call" || endpointFault(decoded.Error.Code, decoded.Error.Message) {
			return unanswered{failure}
		}
		return failure
	}
	if len(decoded.Result) == 0 || string(decoded.Result) == "null" {
		return unanswered{fmt.Errorf("%s returned no result", method)}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(decoded.Result, out); err != nil {
		return fmt.Errorf("decoding %s result: %w", method, err)
	}
	return nil
}

// endpointFault recognises errors that describe the endpoint rather than the
// chain: a node that has not caught up to a block, is rate limiting, has used
// up its plan, has pruned the state asked about, or lost its own backend. All
// of these were seen from public testnet endpoints. Misreading one as the
// network's answer is not harmless: the reader would keep preferring an
// endpoint that answers every read with the same refusal, and a node replaying
// old blocks would stall on it while the endpoints behind it were healthy.
func endpointFault(code int, message string) bool {
	if code == -32005 { // EIP-1474: limit exceeded
		return true
	}
	lowered := strings.ToLower(message)
	for _, marker := range []string{
		"header not found", "failed to fetch header", "invalid height",
		"rate limit", "too many requests", "timeout", "timed out",
		"connection refused", "unavailable", "internal error",
		"usage limit", "limit exceeded", "rate exceeded", "count exceeded", "quota",
		"pruned", "missing trie node", "no longer available", "not available",
	} {
		if strings.Contains(lowered, marker) {
			return true
		}
	}
	return false
}

// Head reports the asset layer's latest block height.
func (r *Reader) Head(ctx context.Context) (uint64, error) {
	var encoded string
	if err := r.call(ctx, "eth_blockNumber", []any{}, &encoded); err != nil {
		return 0, err
	}
	return quantity(encoded)
}

// BlockHash reports the hash of one asset-layer block. It is what pins which
// fork of the other chain an anchor is describing.
func (r *Reader) BlockHash(ctx context.Context, height uint64) (string, error) {
	var block struct {
		Hash   string `json:"hash"`
		Number string `json:"number"`
	}
	target := "0x" + strconv.FormatUint(height, 16)
	if err := r.call(ctx, "eth_getBlockByNumber", []any{target, false}, &block); err != nil {
		return "", err
	}
	if block.Hash == "" {
		return "", fmt.Errorf("asset-layer block %d has no hash", height)
	}
	number, err := quantity(block.Number)
	if err != nil {
		return "", fmt.Errorf("asset-layer block %d: %w", height, err)
	}
	if number != height {
		return "", fmt.Errorf("asked for asset-layer block %d and got %d", height, number)
	}
	return hash32(block.Hash)
}

// Logs returns every stake event in an inclusive block range, in log order.
//
// The filter is applied server-side to this package's four topics, so a log
// this chain does not understand is never even fetched. The old pipeline
// fetched everything and then stalled forever on the first log its state
// machine would not accept.
func (r *Reader) Logs(ctx context.Context, from, to uint64) ([]Event, error) {
	events := make([]Event, 0, 16)
	err := r.eachLog(ctx, r.contract, Topics(), from, to, func(entry RawLog) error {
		event, err := Decode(entry)
		if errors.Is(err, errUnsupportedTopic) {
			// The server filter should have excluded it. If one slips
			// through it is still not this chain's business.
			return nil
		}
		if err == nil && event.Contract != r.contract {
			return fmt.Errorf("endpoint returned a log from %s, not %s", event.Contract, r.contract)
		}
		if err == nil {
			events = append(events, event)
		}
		return err
	})
	if err != nil || from > to {
		return nil, err
	}
	// Endpoints are not required to return logs in order, and consensus
	// compares the list byte for byte.
	sort.Slice(events, func(i, j int) bool { return events[i].Before(events[j]) })
	return events, nil
}

// eachLog hands over a contract's logs in a range of blocks, asking for no
// more of them at a time than an endpoint serves.
func (r *Reader) eachLog(ctx context.Context, contract string, topics []string, from, to uint64, take func(RawLog) error) error {
	for start := from; start <= to; {
		end := start + r.chunk - 1
		if end > to || end < start {
			end = to
		}
		var raw []RawLog
		filter := map[string]any{
			"address":   contract,
			"fromBlock": "0x" + strconv.FormatUint(start, 16),
			"toBlock":   "0x" + strconv.FormatUint(end, 16),
			"topics":    []any{topics},
		}
		if err := r.call(ctx, "eth_getLogs", []any{filter}, &raw); err != nil {
			return fmt.Errorf("asset-layer logs %d-%d: %w", start, end, err)
		}
		for _, entry := range raw {
			if err := take(entry); err != nil {
				return fmt.Errorf("asset-layer log at block %s: %w", entry.BlockNumber, err)
			}
		}
		if end == to {
			break
		}
		start = end + 1
	}
	return nil
}

func normalizeAddress(value string) (string, error) {
	return address(value)
}
