package server_test

import (
	"context"
	"log"
	"os"
	"os/signal"

	"github.com/kanurag94/go-reverse-proxy/pkg/server"
)

// Run serves a config file until the process is interrupted. A program that
// embeds the proxy registers its plugins with hook.Register before calling it.
func ExampleRun() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	err := server.Run(ctx, "config.json")
	stop()
	if err != nil {
		log.Fatal(err)
	}
}
