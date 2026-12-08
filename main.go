package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/kayushkin/healthcheck/alerter"
	"github.com/kayushkin/healthcheck/checker"
	"github.com/kayushkin/healthcheck/internal/discordbot"
	"github.com/kayushkin/healthcheck/server"
)

func main() {
	configPath := flag.String("config", "config.yaml", "path to config file")
	flag.Parse()

	cfg, err := checker.LoadConfig(*configPath)
	if err != nil {
		log.Fatalf("Failed to load config: %v", err)
	}

	for _, check := range cfg.SwitchedOffChecks {
		log.Printf("check %s is switched off: %s is not true", check.Name, check.EnvironmentVariable)
	}

	a, err := alerter.New(cfg.LogFile, cfg.NatsURL, cfg.LLMBridgeURL)
	if err != nil {
		log.Fatalf("Failed to create alerter: %v", err)
	}

	c := checker.New(cfg)
	switch {
	case cfg.DiscordDeliveryOn():
		hostLabel, err := os.Hostname()
		if err != nil {
			log.Fatalf("Failed to read the hostname for Discord alerts: %v", err)
		}
		bot, err := discordbot.New(discordbot.DefaultAPIBaseURL, cfg.DiscordBotToken, cfg.DiscordChannelID, &http.Client{Timeout: 10 * time.Second})
		if err != nil {
			log.Fatalf("Failed to set up Discord alerts: %v", err)
		}
		if err := a.EnableDiscord(bot, cfg.DiscordAlerts.Checks, hostLabel, c.DescribeCheck, cfg.DiscordAlerts.PostedOutagesFile); err != nil {
			log.Fatalf("Failed to set up Discord alerts: %v", err)
		}
		log.Printf("Discord alerts on: %d checks post as a bot to channel %s", len(cfg.DiscordAlerts.Checks), bot.ChannelID())
	case cfg.DiscordAlerts != nil:
		log.Printf("Discord alerts off: HEALTHCHECK_DISCORD_BOT_TOKEN and HEALTHCHECK_DISCORD_CHANNEL_ID are not set")
	}
	c.OnChange(a.OnStatusChange)
	c.OnRestart(a.OnRestart)
	c.OnPersistentAlert(a.OnPersistentAlert)
	c.OnCCAgentExhausted(a.OnCCAgentExhausted)

	srv := server.New(c, cfg.ListenAddr)
	srv.OnEscalate(a.OnCCAgentExhausted)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go c.Run(ctx)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigCh
		log.Println("shutting down...")
		cancel()
		os.Exit(0)
	}()

	log.Fatal(srv.Run())
}
