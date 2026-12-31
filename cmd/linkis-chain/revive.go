package main

import (
	"encoding/json"
	"errors"
	"flag"
	"os"
	"time"

	"github.com/P-HOW/linkis/chain"
)

// runInspect says what the home of a stopped node holds, and that it is whole.
func runInspect(args []string) error {
	flags := flag.NewFlagSet("inspect", flag.ExitOnError)
	home := flags.String("home", "", "the home of a node that is not running")
	genesisPath := flags.String("genesis", "", "genesis file")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *home == "" || *genesisPath == "" {
		return errors.New("--home and --genesis are required")
	}
	genesis, err := loadGenesis(*genesisPath)
	if err != nil {
		return err
	}
	found, err := chain.InspectHome(*home, genesis)
	if err != nil {
		return err
	}
	return printJSON(found)
}

// runRevive prepares a copy of a home for a seat of a chain whose machines are
// all gone.
func runRevive(args []string) error {
	flags := flag.NewFlagSet("revive", flag.ExitOnError)
	home := flags.String("home", "", "the copy of a home to prepare; its record of votes is replaced")
	genesisPath := flags.String("genesis", "", "genesis file")
	at := flags.Int64("at", 0, "time of the revival in Unix milliseconds, the same for every seat (default now)")
	gone := flags.Bool("old-machines-are-gone", false, "the seats' former machines will never vote again")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *home == "" || *genesisPath == "" {
		return errors.New("--home and --genesis are required")
	}
	if !*gone {
		return errors.New("a seat brought back while its former machine still runs votes twice and loses its stake; " +
			"pass --old-machines-are-gone once they are stopped for good")
	}
	genesis, err := loadGenesis(*genesisPath)
	if err != nil {
		return err
	}
	when := time.Now()
	if *at != 0 {
		when = time.UnixMilli(*at)
	}
	if when.After(time.Now().Add(time.Minute)) {
		return errors.New("--at is still to come")
	}
	revived, err := chain.ReviveHome(*home, genesis, when)
	if err != nil {
		return err
	}
	return printJSON(revived)
}

func printJSON(value any) error {
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}
