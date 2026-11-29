// Command proxy runs the reverse proxy described by a JSON config file, named by
// the -config flag (default config.json). It drains in-flight requests and exits
// on SIGINT or SIGTERM.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/kanurag94/go-reverse-proxy/pkg/server"
)

func main() {
	path := flag.String("config", "config.json", "path to the JSON config")
	flag.Parse()
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	if err := run(*path); err != nil {
		slog.Error("proxy stopped", "err", err)
		os.Exit(1)
	}
}

// run serves the config at path until the process is interrupted or terminated.
func run(path string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return server.Run(ctx, path)
}
