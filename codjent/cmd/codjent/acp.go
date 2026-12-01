package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/ijaidev/gojent/codjent/internal/acp"
	"github.com/ijaidev/gojent/codjent/internal/config"
)

// runACP serves ACP v2 over stdio. All diagnostics go to stderr; stdout carries
// only newline-delimited JSON-RPC frames.
func runACP(args []string) error {
	cfg, err := config.Parse(args, os.Stderr)
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return err
	}

	service, providerCatalog, err := newService(context.Background(), cfg)
	if err != nil {
		return err
	}

	server, err := acp.New(service, os.Stdin, os.Stdout,
		acp.WithLogger(log.New(os.Stderr, "acp: ", log.LstdFlags)),
		acp.WithProviderCatalog(providerCatalog))
	if err != nil {
		return errors.Join(err, closeService(service))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The reader blocks on stdin, so close it when a termination signal
	// arrives. Serve then cancels active runs before returning.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = os.Stdin.Close()
		case <-done:
		}
	}()

	serveErr := server.Serve(ctx)
	closeErr := closeService(service)
	return errors.Join(serveErr, closeErr)
}

func closeService(service interface{ Close(context.Context) error }) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return service.Close(ctx)
}
