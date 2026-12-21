// Command thorswapapi serves a 1Click-compatible swap API backed by THORChain.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/coldtill/thorswapapi/internal/api"
	"github.com/coldtill/thorswapapi/internal/config"
	"github.com/coldtill/thorswapapi/internal/midgard"
	"github.com/coldtill/thorswapapi/internal/store"
	"github.com/coldtill/thorswapapi/internal/swap"
	"github.com/coldtill/thorswapapi/internal/thornode"
	"github.com/coldtill/thorswapapi/internal/wallet"
)

var version = "dev"

const usage = `ThorSwap API - 1Click-compatible swap API on THORChain

Usage:
  thorswapapi [serve]   run the API server (configured through environment variables)
  thorswapapi keygen    generate a new THORChain wallet key for registering swaps
  thorswapapi address   print the address of the configured wallet
  thorswapapi version   print the version
`

func main() {
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve()
	case "keygen":
		err = keygen()
	case "address":
		err = address()
	case "version":
		fmt.Println(version)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func loadWallet(cfg *config.Config) (*wallet.Wallet, error) {
	switch {
	case cfg.PrivateKey != "":
		return wallet.FromPrivateKeyHex(cfg.PrivateKey, cfg.AddressHRP)
	case cfg.Mnemonic != "":
		return wallet.FromMnemonic(cfg.Mnemonic, "", cfg.AddressHRP)
	}
	return nil, nil
}

func keygen() error {
	w, key, err := wallet.Generate(config.EnvOr("THOR_ADDRESS_PREFIX", wallet.DefaultHRP))
	if err != nil {
		return err
	}
	fmt.Printf("THOR_PRIVATE_KEY=%s\n", key)
	fmt.Fprintf(os.Stderr, "\nAddress: %s\n", w.Address())
	fmt.Fprintln(os.Stderr, "Keep the key secret. Send a little RUNE to the address: each issued quote costs about 0.04 RUNE.")
	return nil
}

func address() error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	w, err := loadWallet(cfg)
	if err != nil {
		return err
	}
	if w == nil {
		return errors.New("no wallet configured: set THOR_PRIVATE_KEY or THOR_MNEMONIC")
	}
	fmt.Println(w.Address())
	return nil
}

func serve() error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("invalid configuration:\n%w", err)
	}
	level := slog.LevelInfo
	_ = level.UnmarshalText([]byte(cfg.LogLevel))
	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: level}))

	w, err := loadWallet(cfg)
	if err != nil {
		return fmt.Errorf("loading wallet: %w", err)
	}
	db, err := store.Open(cfg.DatabasePath)
	if err != nil {
		return fmt.Errorf("opening database: %w", err)
	}
	defer db.Close()

	svc := swap.New(cfg, thornode.New(cfg.ThornodeURL, cfg.HTTPTimeout), midgard.New(cfg.MidgardURL, cfg.HTTPTimeout), db, w, log)
	if w == nil {
		log.Warn("no wallet configured: only dry quotes can be answered; set THOR_PRIVATE_KEY or THOR_MNEMONIC")
	} else {
		log.Info("registration wallet loaded", "address", w.Address())
	}
	if len(cfg.APIKeys) == 0 {
		log.Warn("API_KEYS is empty: the API is open, and every non-dry quote spends RUNE from the wallet")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		svc.Run(ctx)
	}()

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           api.New(svc, cfg.APIKeys, log),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      5 * time.Minute, // quotes wait for THORChain blocks
		IdleTimeout:       2 * time.Minute,
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	log.Info("listening", "addr", cfg.ListenAddr, "version", version, "thornode", cfg.ThornodeURL, "midgard", cfg.MidgardURL)

	select {
	case err := <-serveErr:
		stop()
		<-monitorDone
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	err = srv.Shutdown(shutdownCtx)
	<-monitorDone
	return err
}
