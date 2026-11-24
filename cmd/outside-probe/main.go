// Command outside-probe watches a host from another machine. Every interval
// it GETs a deep health URL; after a few failures in a row it posts to a
// Discord channel as a bot, repeats while the host stays down, and posts once when it
// recovers. It is the alert path for when the watched host is too sick to
// send its own.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	loaded, err := loadSettings(os.Args[1:], os.Getenv)
	if err != nil {
		log.Fatalf("outside-probe: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	probe, err := newProber(loaded, log.Printf)
	if err != nil {
		log.Fatalf("outside-probe: %v", err)
	}
	log.Printf("probing %s every %s (timeout %s, alert after %d failures, repeat every %s); alerts post as a bot to channel %s",
		loaded.url, loaded.interval, loaded.timeout, loaded.failuresBeforeAlert, loaded.repeatEvery, loaded.discordChannelID)
	probe.run(ctx)
}
