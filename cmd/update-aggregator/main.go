// Command update-aggregator is the central service update-detector agents
// push their status to: it holds new agents as "pending" until approved on
// its /admin page, and exposes /widgets/* JSON for a Homepage dashboard.
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"update-detector/internal/aggregator"
	"update-detector/internal/aggregatorconfig"
	"update-detector/internal/notifier"
	"update-detector/internal/selfupdate"
	"update-detector/internal/telegrambot"
	"update-detector/internal/version"
)

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-version" || os.Args[1] == "version") {
		fmt.Printf("update-aggregator %s\n", version.Version)
		return
	}
	if err := start(); err != nil {
		log.Fatal(err)
	}
}

// runInteractive runs the main loop until an OS interrupt/terminate
// signal arrives -- correct as-is on every platform except when running
// as a genuine Windows Service (see start_windows.go), which never
// receives those signals from SCM at all.
func runInteractive() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return run(ctx)
}

func run(ctx context.Context) error {
	log.Printf("update-aggregator %s", version.Version)

	cfg, err := aggregatorconfig.Load()
	if err != nil {
		return err
	}

	registry := aggregator.NewRegistry(cfg.RegistryFile)
	if err := registry.Load(); err != nil {
		return err
	}

	// Fleet-wide alert switch + grace period, editable from /admin at
	// runtime. Seeded from the environment on first start (so upgrading
	// keeps the old OFFLINE_ALERT_AFTER behavior); the file wins after
	// that. The watcher always runs now — even with OFFLINE_ALERT_AFTER=0
	// — and simply stays silent until the switch is turned on in /admin.
	alertStore := aggregator.NewAlertStore(
		filepath.Join(filepath.Dir(cfg.RegistryFile), "alert-settings.json"),
		cfg.OfflineAlertAfter > 0, cfg.OfflineAlertAfter)
	if err := alertStore.Load(); err != nil {
		return err
	}

	var notifiers []notifier.Notifier
	if cfg.TelegramBotToken != "" && cfg.TelegramChatID != "" {
		notifiers = append(notifiers, notifier.NewTelegram(cfg.TelegramBotToken, cfg.TelegramChatID))
		log.Println("telegram notifications enabled")
	} else {
		log.Println("telegram notifications disabled (TELEGRAM_BOT_TOKEN/TELEGRAM_CHAT_ID not set)")
	}
	notifyMgr := notifier.NewManager(notifiers...)

	if cfg.AdminApplySharedSecret == "" {
		log.Println("apply endpoint disabled (ADMIN_APPLY_SHARED_SECRET not set)")
	} else {
		log.Println("apply endpoint enabled")
	}

	selfUpdateClient := selfupdate.New("", cfg.SelfUpdateChannel)
	log.Printf("self-update check enabled (channel=%s, interval=%s)",
		cfg.SelfUpdateChannel, cfg.SelfUpdateCheckInterval)

	// Per-host Telegram targets, editable from /admin/notifications. A
	// missing file is fine (every host falls back to the fleet-wide bot
	// above); the file holds live bot tokens, hence 0600 (see
	// NotifyStore).
	notifyStore := aggregator.NewNotifyStore(
		filepath.Join(filepath.Dir(cfg.RegistryFile), "notify.json"))
	if err := notifyStore.Load(); err != nil {
		return err
	}

	// Presence audit trail: every observed online/offline transition,
	// including silenced ones, for /admin/audit.
	auditLog := aggregator.NewAuditLog(
		filepath.Join(filepath.Dir(cfg.RegistryFile), "audit.jsonl"))
	if err := auditLog.Load(); err != nil {
		return err
	}

	hub := aggregator.NewCompanionHub()
	outputHub := aggregator.NewOutputHub()
	if alertStore.Get().Enabled {
		log.Printf("offline alerts enabled (after %s of continuous disconnection)", mustAlertAfter(alertStore))
	} else {
		log.Println("offline alerts disabled (fleet switch off — toggle in /admin)")
	}
	srv := aggregator.NewServer(ctx, registry, hub, notifyMgr, cfg.AdminApplySharedSecret, selfUpdateClient, outputHub)
	switch cfg.AdminAuth {
	case "tailscale":
		if _, err := os.Stat(cfg.TailscaledSocket); err != nil {
			log.Printf("warning: ADMIN_AUTH=tailscale but tailscaled socket %s is not accessible: %v", cfg.TailscaledSocket, err)
		}
		srv.SetAdminTailscaleAuth(
			aggregator.NewTailscaleResolver(cfg.TailscaledSocket, cfg.TailnetPrefixes, cfg.TailscaleAuthTimeout),
			cfg.AdminTrustedProxies,
		)
		log.Printf("admin auth: tailscale whois via %s (no other provider)", cfg.TailscaledSocket)
	case "wz-auth":
		srv.SetAdminWZAuthHeaders(cfg.AdminTrustedProxies)
		log.Println("admin auth: wz-auth headers from trusted proxies (tailscale only, no clerk)")
	default:
		log.Println("admin auth: none (ADMIN_AUTH=none -- the network path is trusted)")
	}
	srv.SetNotifyStore(notifyStore)
	srv.SetAuditLog(auditLog)
	if n := len(notifyStore.Snapshot()); n > 0 {
		log.Printf("per-host telegram: %d host(s) configured (see /admin/notifications)", n)
	}

	// The watcher routes each alert through the server so a host with its
	// own bot gets its own message; set before Run to avoid racing it.
	watcher := aggregator.NewPresenceWatcher(registry, hub, notifyMgr, cfg.OfflineAlertAfter, alertStore)
	watcher.SetHostNotifier(srv)
	watcher.SetAuditLog(auditLog)
	go watcher.Run(ctx)

	// The agents attach the button to their own update alerts, but only
	// this process polls the bot for presses (Telegram delivers each
	// update to exactly one getUpdates caller). Without an apply secret
	// there is nothing the press could legally do, so don't offer it.
	if cfg.TelegramApplyButtons && cfg.TelegramBotToken != "" && cfg.TelegramChatID != "" {
		if cfg.AdminApplySharedSecret == "" {
			log.Println("telegram apply buttons disabled (ADMIN_APPLY_SHARED_SECRET is not set)")
		} else {
			bot := telegrambot.New(cfg.TelegramBotToken, cfg.TelegramChatID, cfg.TelegramApplyUserIDs)
			go bot.Run(ctx, func(ctx context.Context, agentID string) (string, error) {
				_, hostname, err := srv.PushApply(agentID, aggregator.ActionUpgrade, nil)
				return hostname, err
			})
			log.Printf("telegram apply buttons enabled (chat %s, %d allowed user(s))",
				cfg.TelegramChatID, len(cfg.TelegramApplyUserIDs))
		}
	}
	srv.SetAlertInfo(cfg.OfflineAlertAfter, notifyMgr.Names())
	srv.SetAlertStore(alertStore)
	httpSrv := &http.Server{
		Addr:    cfg.ListenAddr,
		Handler: srv.Handler(),
	}

	go func() {
		log.Printf("listening on %s", cfg.ListenAddr)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Printf("http server: %v", err)
		}
	}()

	go selfupdate.Run(ctx, selfUpdateClient, cfg.SelfUpdateCheckInterval, func(err error) {
		log.Printf("self-update: checking for a new release: %v", err)
	})

	<-ctx.Done()
	log.Println("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return httpSrv.Shutdown(shutdownCtx)
}

// mustAlertAfter resolves the seeded grace period for the startup log:
// the store's own value (just loaded, so valid unless hand-edited), else
// the 5m default. Only cosmetic — the watcher re-resolves every round.
func mustAlertAfter(store *aggregator.AlertStore) time.Duration {
	if d, ok := store.Get().AfterDuration(); ok {
		return d
	}
	return 5 * time.Minute
}
