// Command forum-keeper polls V2EX notifications and runs the daily check-in for
// V2EX and 2libra, pushing everything to a Feishu bot webhook.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/Sunyin0818/forum-keeper/internal/app"
	"github.com/Sunyin0818/forum-keeper/internal/config"
	"github.com/Sunyin0818/forum-keeper/internal/v2ex"
)

// version is overridden at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	var (
		once          = flag.Bool("once", false, "run a single poll and exit")
		checkin       = flag.Bool("checkin", false, "run the daily check-in once and exit")
		ptMessages    = flag.Bool("pt-messages", false, "poll PT inboxes once and exit")
		checkConfig   = flag.Bool("check-config", false, "validate configuration and print the resolved sites, then exit")
		dryRun        = flag.Bool("dry-run", false, "log what would be pushed without sending or mutating state")
		notifyStartup = flag.Bool("notify-startup", false, "send the startup message and exit (webhook smoke test)")
		libraAuth     = flag.Bool("libra-auth", false, "authorize 2libra OAuth once, store the token, then exit")
		showVersion   = flag.Bool("version", false, "print version and exit")
	)
	flag.Parse()

	if *showVersion {
		fmt.Println("forum-keeper", version)
		return
	}

	cfg, err := config.Load(configFile())
	if err != nil {
		fmt.Fprintln(os.Stderr, "config error:", err)
		os.Exit(2)
	}

	// The configuration owns the time zone: the schedule, the card timestamps
	// and the log timestamps all follow checkin.timezone.
	if loc, err := cfg.Location(); err == nil {
		time.Local = loc
	}

	logger := newLogger(cfg.Server.LogLevel)
	slog.SetDefault(logger)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *libraAuth {
		if err := runLibraAuth(ctx, cfg, logger); err != nil {
			logger.Error("2libra authorization failed", "err", err)
			os.Exit(1)
		}
		return
	}

	service, err := app.New(cfg, logger, *dryRun)
	if err != nil {
		logger.Error("startup failed", "err", err)
		os.Exit(1)
	}
	defer func() {
		if err := service.Close(); err != nil {
			logger.Warn("closing state store", "err", err)
		}
	}()
	service.SetVersion(version)

	if *checkConfig {
		if err := service.CheckConfig(); err != nil {
			logger.Error("config check failed", "err", err)
			os.Exit(1)
		}
		return
	}

	// Fail fast on an invalid token; tolerate transient API outages. Skipped
	// when reminders are off (no V2EX_TOKEN), so a check-in-only deployment
	// does not fail on a credential it does not use.
	if service.RemindersEnabled() && !*ptMessages {
		if err := service.CheckToken(ctx); err != nil {
			if errors.Is(err, v2ex.ErrUnauthorized) {
				logger.Error("V2EX rejected the token; rotate V2EX_TOKEN", "err", err)
				os.Exit(1)
			}
			logger.Warn("could not verify token at startup, continuing", "err", err)
		}
	}

	if *notifyStartup {
		if err := service.NotifyStartup(ctx, true); err != nil {
			logger.Error("startup message failed", "err", err)
			os.Exit(1)
		}
		return
	}

	if *once {
		polled := false
		if service.RemindersEnabled() {
			polled = true
			if _, err := service.PollOnce(ctx); err != nil {
				logger.Error("V2EX poll failed", "err", err)
				os.Exit(1)
			}
		}
		if service.LibraRemindersEnabled() {
			polled = true
			if _, err := service.PollLibraOnce(ctx); err != nil {
				logger.Error("2libra poll failed", "err", err)
				os.Exit(1)
			}
		}
		if service.LibraFollowsEnabled() {
			polled = true
			if _, err := service.PollLibraFollowsOnce(ctx); err != nil {
				logger.Error("2libra follow poll failed", "err", err)
				os.Exit(1)
			}
		}
		if !polled {
			logger.Info("no reminder source is configured; nothing to poll")
		}
		return
	}

	if *checkin {
		if err := service.RunCheckins(ctx); err != nil {
			logger.Error("check-in failed", "err", err)
			os.Exit(1)
		}
		return
	}

	if *ptMessages {
		if err := service.PollPTMessages(ctx); err != nil {
			logger.Error("PT message poll failed", "err", err)
			os.Exit(1)
		}
		return
	}

	if err := service.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
		logger.Error("service stopped", "err", err)
		os.Exit(1)
	}
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(level) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	handler := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: lvl})
	return slog.New(handler)
}

// configFile returns the path of the configuration file. CONFIG_FILE points at
// it; without it the conventional locations are tried.
func configFile() string {
	if p := strings.TrimSpace(os.Getenv("CONFIG_FILE")); p != "" {
		return p
	}
	for _, p := range []string{"config.yaml", "config/config.yaml", "/config/config.yaml"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}
