package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/P-HOW/linkis/chain"
	"github.com/P-HOW/linkis/chain/l2"
)

// runStake reads what the asset layer says about an address, the same way
// genesis does. It exists so an operator can check a seat's standing without
// having to trust a node's view of it.
func runStake(args []string) error {
	flags := flag.NewFlagSet("stake", flag.ExitOnError)
	evm := flags.String("evm", "", "asset-layer JSON-RPC endpoint")
	contract := flags.String("contract", "", "StakeVault address")
	at := flags.Uint64("at", 0, "asset-layer block; 0 means latest")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *evm == "" || *contract == "" {
		return errors.New("--evm and --contract are required")
	}
	accounts := flags.Args()
	if len(accounts) == 0 {
		return errors.New("name at least one account")
	}
	reader, err := l2.NewReader(*evm, *contract)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	height := *at
	if height == 0 {
		if height, err = reader.Head(ctx); err != nil {
			return err
		}
	}
	unit, err := reader.Unit(ctx, height)
	if err != nil {
		return err
	}
	fmt.Printf("asset-layer block %d, %s wei per unit of voting power\n\n", height, unit.String())
	whole := new(big.Float).SetInt(unit)
	for _, account := range accounts {
		position, err := reader.Position(ctx, strings.TrimSpace(account), height)
		if err != nil {
			fmt.Printf("%-44s %v\n", account, err)
			continue
		}
		tokens := new(big.Float).Quo(new(big.Float).SetInt(position.Staked), whole)
		fmt.Printf("%s\n  staked    %s wei (%s units' worth)\n  units     %d\n  available %d, reserved %d\n  unlock at %d\n",
			position.Account, position.Staked.String(), tokens.Text('f', 3),
			position.Units, position.Available, position.Reserved, position.UnlockAt)
	}
	return nil
}

// runAddress derives the asset-layer address a key controls, so an operator
// can confirm which account a key file belongs to without ever reading it out.
func runAddress(args []string) error {
	flags := flag.NewFlagSet("address", flag.ExitOnError)
	evmKey := flags.String("evm-key", "", "file holding an asset-layer private key")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *evmKey == "" {
		return errors.New("--evm-key is required")
	}
	key, err := loadEVMKey(*evmKey)
	if err != nil {
		return err
	}
	address, err := chain.EVMAddressOf(key)
	if err != nil {
		return err
	}
	fmt.Println(address)
	return nil
}
