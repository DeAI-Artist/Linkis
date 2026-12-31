package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/P-HOW/linkis/chain"
	"github.com/P-HOW/linkis/chain/l2"
)

// seatSpec collects repeated --seat flags.
type seatSpec []chain.Seat

func (s *seatSpec) String() string { return fmt.Sprintf("%d seats", len(*s)) }

// Set parses key=...,stake=...,endpoint=...,moniker=...
func (s *seatSpec) Set(value string) error {
	seat := chain.Seat{}
	for _, field := range strings.Split(value, ",") {
		name, content, found := strings.Cut(strings.TrimSpace(field), "=")
		if !found {
			return fmt.Errorf("seat field %q must be name=value", field)
		}
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "key", "pubkey":
			seat.PubKey = strings.TrimSpace(content)
		case "stake", "l2", "address":
			seat.L2Address = strings.TrimSpace(content)
		case "endpoint":
			seat.Endpoint = strings.TrimSpace(content)
		case "moniker", "name":
			seat.Moniker = strings.TrimSpace(content)
		default:
			return fmt.Errorf("unknown seat field %q", name)
		}
	}
	seat = seat.Normalized()
	if err := seat.Validate(); err != nil {
		return err
	}
	*s = append(*s, seat)
	return nil
}

func runGenesis(args []string) error {
	flags := flag.NewFlagSet("genesis", flag.ExitOnError)
	chainID := flags.String("chain-id", "", "chain identifier")
	evm := flags.String("evm", "", "asset-layer JSON-RPC endpoint")
	contract := flags.String("contract", "", "StakeVault address")
	confirmations := flags.Uint64("confirmations", 8, "asset-layer blocks to wait before anchoring one")
	interval := flags.Duration("block-interval", 2*time.Second, "target time between blocks")
	maxTxs := flags.Int("max-txs", 512, "most transactions in one block")
	retention := flags.Duration("retention", chain.DefaultRetention, "how long state keeps a finished record "+
		"(a result, a closed session or request, an expired cashout); 0 keeps everything")
	anchorAt := flags.Uint64("anchor", 0, "asset-layer block to start from; 0 means the latest confirmed one")
	out := flags.String("out", "genesis.json", "file to write")
	var seats seatSpec
	flags.Var(&seats, "seat", "key=<hex>,stake=<address>,endpoint=<host:port>,moniker=<name>")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *chainID == "" || *evm == "" || *contract == "" {
		return errors.New("--chain-id, --evm and --contract are required")
	}
	if len(seats) == 0 {
		return errors.New("at least one --seat is required")
	}
	reader, err := l2.NewReader(*evm, *contract)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	head, err := reader.Head(ctx)
	if err != nil {
		return fmt.Errorf("reading the asset layer: %w", err)
	}
	anchor := *anchorAt
	if anchor == 0 {
		if head <= *confirmations {
			return fmt.Errorf("asset layer is only at block %d", head)
		}
		anchor = head - *confirmations
	}
	if anchor > head {
		return fmt.Errorf("asset layer is at block %d, behind the requested anchor %d", head, anchor)
	}
	anchorHash, err := reader.BlockHash(ctx, anchor)
	if err != nil {
		return err
	}
	// The unit is read from the contract rather than configured, so this
	// chain's idea of what a balance is worth cannot drift from the asset
	// layer's own.
	unit, err := reader.Unit(ctx, anchor)
	if err != nil {
		return fmt.Errorf("reading the contract's stake unit: %w", err)
	}
	fmt.Printf("asset layer at block %d, anchoring %d (%s)\n", head, anchor, anchorHash)
	fmt.Printf("stake unit %s wei per unit of voting power\n", unit.String())

	genesis := chain.Genesis{
		Params: chain.Params{
			ChainID: *chainID, StakeContract: reader.Contract(), StakeUnit: unit.String(),
			L2Confirmations: *confirmations, BlockIntervalMillis: interval.Milliseconds(),
			MaxTxsPerBlock: *maxTxs,
		},
		Time:   time.Now().UnixMilli(),
		Anchor: chain.AnchorHead{Contract: reader.Contract(), Height: anchor, Hash: anchorHash},
		Seats:  seats,
	}
	if *retention > 0 {
		// A new chain expires finished records from its first block.
		genesis.Params.StateExpiry = &chain.StateExpiry{From: genesis.Time, RetentionMillis: retention.Milliseconds()}
	}
	seen := make(map[string]struct{}, len(seats))
	for _, seat := range seats {
		if _, clash := seen[seat.L2Address]; clash {
			continue
		}
		seen[seat.L2Address] = struct{}{}
		position, err := reader.Position(ctx, seat.L2Address, anchor)
		if err != nil {
			return err
		}
		genesis.Stake = append(genesis.Stake, chain.StakeAccount{
			Address: position.Account, Staked: position.Staked.String(), Units: position.Units,
			Available: position.Available, Reserved: position.Reserved,
			UnlockAt: position.UnlockAt, Block: anchor,
		})
		fmt.Printf("  seat %s  stake %s  %d units  unlock %d\n",
			seat.ID().Short(), position.Staked.String(), position.Units, position.UnlockAt)
	}
	if err := genesis.Validate(); err != nil {
		return fmt.Errorf("the genesis this produced is not usable: %w", err)
	}
	set, err := genesis.SeatSet()
	if err != nil {
		return err
	}
	hash, err := genesis.Hash()
	if err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(genesis, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(*out, append(encoded, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Printf("\n%d seats holding %d power, quorum %d\n", set.Len(), set.Total(), set.Quorum())
	fmt.Printf("genesis hash %s\nwritten to %s\n", hash, *out)
	return nil
}

// httpJSON is the one HTTP helper the tool uses.
func httpJSON(ctx context.Context, method, url string, body any, into any) error {
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(raw)
	}
	request, err := http.NewRequestWithContext(ctx, method, url, payload)
	if err != nil {
		return err
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: 30 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 16<<20))
	if err != nil {
		return err
	}
	if response.StatusCode >= 400 {
		var failure struct{ Error string }
		if json.Unmarshal(raw, &failure) == nil && failure.Error != "" {
			return fmt.Errorf("%s: %s", url, failure.Error)
		}
		return fmt.Errorf("%s returned HTTP %d", url, response.StatusCode)
	}
	if into == nil {
		return nil
	}
	return json.Unmarshal(raw, into)
}
