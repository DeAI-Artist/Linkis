package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/P-HOW/linkis/internal/login"
)

// runLogin serves one node's share of the wallets that Google and Apple
// accounts open; see internal/login.
func runLogin(args []string) error {
	flags := flag.NewFlagSet("login", flag.ContinueOnError)
	share := flags.String("share", "", "this node's share, as login-deal writes it")
	providers := flags.String("providers", "", `the sites' client IDs, {"google":{"clients":["..."]},"apple":{"clients":["..."]}}`)
	listen := flags.String("listen", ":26704", "where browsers ask, at /login")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *share == "" || *providers == "" {
		return errors.New("-share and -providers are required")
	}
	service, err := login.NewService(*share, *providers)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.Handle("/login", service)
	server := &http.Server{Addr: *listen, Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: time.Minute}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		closing, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(closing)
	}()
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// runLoginDeal makes the secret behind all those wallets, once, and writes it
// down in shares. Dealing again gives every account another address, so it
// never writes over shares that are there.
func runLoginDeal(args []string) error {
	flags := flag.NewFlagSet("login-deal", flag.ContinueOnError)
	nodes := flags.Int("nodes", 4, "how many nodes hold a share")
	need := flags.Int("need", 3, "how many of them it takes to open a wallet")
	out := flags.String("out", "", "new directory for share-<node>.json, one for each node, and public.json for the sites")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *out == "" {
		return errors.New("-out is required")
	}
	shares, public, err := login.Deal(*nodes, *need)
	if err != nil {
		return err
	}
	if err := os.Mkdir(*out, 0o700); errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%s exists; shares are never dealt over others", *out)
	} else if err != nil {
		return err
	}
	write := func(name string, value any) error {
		raw, err := json.MarshalIndent(value, "", "  ")
		if err != nil {
			return err
		}
		return replaceFile(filepath.Join(*out, name), append(raw, '\n'))
	}
	for _, share := range shares {
		if err := write(fmt.Sprintf("share-%d.json", share.Node), share); err != nil {
			return err
		}
	}
	return write("public.json", public)
}
