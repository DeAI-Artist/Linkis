// Package stellar reads the journal of a contract on Stellar; see
// stellar/stake for the contract.
//
// A ledger on Stellar is final once it is closed, so there are no forks to
// wait out and an entry that can be read will never read differently.
package stellar

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/P-HOW/linkis/chain/journal"
)

// DefaultEndpoints are public ones for Stellar's test network, each run by
// someone else.
const DefaultEndpoints = "https://soroban-testnet.stellar.org,https://soroban-rpc.testnet.stellar.gateway.fm,https://rpc.ankr.com/stellar_testnet_soroban"

// maxKeys is how many ledger entries one call may ask for.
const maxKeys = 200

// Reader reads contracts over JSON-RPC. It stays with the endpoint that last
// answered and goes to the next when one does not.
type Reader struct {
	endpoints []string
	preferred atomic.Int32
	client    *http.Client
}

// NewReader takes one JSON-RPC URL, or several separated by commas.
func NewReader(endpoints string) (*Reader, error) {
	r := &Reader{client: &http.Client{Timeout: 10 * time.Second}}
	for _, one := range strings.Split(endpoints, ",") {
		if one = strings.TrimSpace(one); one == "" {
			continue
		}
		if !strings.HasPrefix(one, "https://") && !strings.HasPrefix(one, "http://") {
			return nil, fmt.Errorf("a Stellar endpoint must be http or https, got %q", one)
		}
		r.endpoints = append(r.endpoints, one)
	}
	if len(r.endpoints) == 0 {
		return nil, errors.New("a Stellar endpoint is required")
	}
	return r, nil
}

// Entries reads the journal from an entry on, up to its end or most entries.
func (r *Reader) Entries(ctx context.Context, contract string, first uint64, most int) ([]journal.Entry, error) {
	id, err := ParseContract(contract)
	if err != nil {
		return nil, err
	}
	keys := make([][]byte, min(most, maxKeys))
	names := make([]string, len(keys))
	for index := range keys {
		keys[index] = entryKey(id, first+uint64(index))
		names[index] = base64.StdEncoding.EncodeToString(keys[index])
	}
	var found struct {
		Entries []struct {
			Key string `json:"key"`
			XDR string `json:"xdr"`
		} `json:"entries"`
	}
	if err := r.call(ctx, "getLedgerEntries", map[string]any{"keys": names}, &found); err != nil {
		return nil, err
	}
	values := make(map[string]string, len(found.Entries))
	for _, entry := range found.Entries {
		values[entry.Key] = entry.XDR
	}
	var out []journal.Entry
	for index, name := range names {
		value, there := values[name]
		if !there {
			break // the end, or an endpoint that has not seen the next yet
		}
		raw, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return nil, fmt.Errorf("journal entry %d: %w", first+uint64(index), err)
		}
		entry := journal.Entry{}
		if entry.Account, entry.Total, err = decodeEntry(raw, keys[index]); err != nil {
			return nil, fmt.Errorf("journal entry %d: %w", first+uint64(index), err)
		}
		out = append(out, entry)
	}
	return out, nil
}

func (r *Reader) call(ctx context.Context, method string, params, out any) error {
	payload, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return err
	}
	start := int(r.preferred.Load())
	var failures []error
	for turn := range r.endpoints {
		at := (start + turn) % len(r.endpoints)
		if err := r.ask(ctx, r.endpoints[at], payload, out); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", r.endpoints[at], err))
			if ctx.Err() != nil {
				break
			}
			continue
		}
		r.preferred.Store(int32(at))
		return nil
	}
	return errors.Join(failures...)
}

func (r *Reader) ask(ctx context.Context, endpoint string, payload []byte, out any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := r.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil {
		return err
	}
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("it answered %s", response.Status)
	}
	var answer struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		return fmt.Errorf("it answered something else than JSON: %w", err)
	}
	if answer.Error != nil {
		return errors.New(answer.Error.Message)
	}
	if len(answer.Result) == 0 {
		return errors.New("it answered nothing")
	}
	return json.Unmarshal(answer.Result, out)
}
