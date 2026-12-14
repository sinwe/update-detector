// Command update-detector runs a long-lived detection loop: on a timer, it
// checks for available package/security updates, pending-reboot state, and
// OS release upgrades, serves the result over HTTP for Gatus to poll, and
// notifies configured channels (Telegram today) on meaningful changes.
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"update-detector/internal/agentstream"
	"update-detector/internal/aggregator"
	"update-detector/internal/aggregatorclient"
	"update-detector/internal/checker"
	"update-detector/internal/companion"
	"update-detector/internal/companiontoken"
	"update-detector/internal/config"
	"update-detector/internal/hostflavor"
	"update-detector/internal/httpserver"
	"update-detector/internal/notifier"
	"update-detector/internal/state"
	"update-detector/internal/version"
)

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-version" || os.Args[1] == "version") {
		fmt.Printf("update-detector %s\n", version.Version)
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
	log.Printf("update-detector %s", version.Version)

	cfg, err := config.Load()
	if err != nil {
		return err
	}

	// The agent runs inside an Ubuntu-based container regardless of the
	// host it's deployed on, so detection must be driven by the *host's*
	// os-release (host-mounted), not the container's own. This is how a
	// Raspberry Pi OS / plain Debian host gets its own checker, rather than
	// Ubuntu-only tooling (apt-check) that doesn't exist there.
	flavor := hostflavor.Detect(cfg.OSReleaseFile)
	log.Printf("detected host OS flavor: %s", flavor)

	// Which platform packages are even available to select here is
	// decided entirely by which of platforms_unix.go/platforms_windows.go
	// got compiled in (their own build tags, blank-importing ubuntu/debian
	// or windows for their init()-time checker.Register calls) -- main.go
	// itself no longer names any platform package directly, so it compiles
	// identically regardless of GOOS.
	chk, err := checker.New(flavor, cfg.CheckerFields())
	if err != nil {
		return err
	}
	checker.SetCVEEnabled(cfg.CVEEnabled)

	var notifiers []notifier.Notifier
	if cfg.TelegramBotToken != "" && cfg.TelegramChatID != "" {
		notifiers = append(notifiers, notifier.NewTelegram(cfg.TelegramBotToken, cfg.TelegramChatID))
		log.Println("telegram notifications enabled")
	} else {
		log.Println("telegram notifications disabled (TELEGRAM_BOT_TOKEN/TELEGRAM_CHAT_ID not set)")
	}
	notifyMgr := notifier.NewManager(notifiers...)

	// notifyUpdates is the aggregator's per-host update-alert toggle,
	// learned from each report response (same desired-state channel as
	// CVE). Defaults on -- including until the first report lands after
	// a restart, so a silenced host can still send one startup-cycle
	// message before the preference is re-learned.
	var notifyUpdates atomic.Bool
	notifyUpdates.Store(true)

	var aggClient *aggregatorclient.Client
	var companionSrv *companiontoken.Server
	var identity aggregatorclient.Identity
	if cfg.AggregatorURL != "" {
		var err error
		identity, err = aggregatorclient.LoadOrCreateIdentity(cfg.AgentIdentityFile)
		if err != nil {
			return err
		}
		aggClient = aggregatorclient.New(cfg.AggregatorURL, identity)
		log.Printf("aggregator push enabled (%s), agent id %s", cfg.AggregatorURL, identity.AgentID)

		// Only worth serving once there's an aggregator/identity for a
		// companion to actually use.
		companionSrv, err = companiontoken.Listen(cfg.CompanionSocketPath, identity)
		if err != nil {
			return err
		}
		go func() {
			if err := companionSrv.Serve(); err != nil && err != http.ErrServerClosed {
				log.Printf("companion token socket: %v", err)
			}
		}()
		log.Printf("companion token socket listening on %s", cfg.CompanionSocketPath)
	} else {
		log.Println("aggregator push disabled (AGGREGATOR_URL not set)")
	}

	store := state.NewStore(cfg.StateFile)
	previous, err := store.Load()
	if err != nil {
		log.Printf("state: %v (starting fresh)", err)
		previous = nil
	}

	srv := httpserver.New()
	if previous != nil {
		srv.SetStatus(*previous)
	}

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

	// checkMu serializes every actual detection cycle -- the ticker-driven
	// background loop below and a synchronous, admin-triggered recheck
	// (see onAction's ActionRecheck case) must never run concurrently:
	// they'd otherwise race on `previous` and risk two overlapping
	// apt-get invocations against the same host state.
	var checkMu sync.Mutex

	// runCheck runs one detection cycle. lineSink, if non-nil, is attached
	// to the check's own context for the duration of this call only (see
	// checker.WithLineSink) -- a verbose recheck's real-command-output
	// tap; the periodic ticker-driven cycle always passes nil, so its
	// behavior is completely unchanged by this parameter's existence.
	// Returns the resulting Status and chk.Check's own error, so a caller
	// invoking this synchronously (onAction's ActionRecheck case) can
	// build a real ActionResult instead of always claiming success.
	runCheck := func(first bool, lineSink func(string)) (checker.Status, error) {
		checkMu.Lock()
		defer checkMu.Unlock()

		checkCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		if lineSink != nil {
			checkCtx = checker.WithLineSink(checkCtx, lineSink)
		}
		status, err := chk.Check(checkCtx, previous)
		cancel()
		if err != nil {
			log.Printf("check failed: %v", err)
			return status, err
		}
		if len(status.Errors) > 0 {
			log.Printf("check completed with errors: %v", status.Errors)
		}
		status.AgentVersion = version.Version

		changes := state.Diff(previous, status)
		if notifyUpdates.Load() && (len(changes) > 0 || (first && cfg.NotifyOnStartup)) {
			notifyChanges := changes
			if first && cfg.NotifyOnStartup {
				notifyChanges = append([]string{"agent started"}, changes...)
			}
			// Offer the Telegram "apply all" button only when pressing
			// it can do something: real pending updates, the operator
			// hasn't switched buttons off, and this agent has an
			// aggregator identity for the press to target (the
			// aggregator is what pushes the apply back down).
			applyID := ""
			if cfg.TelegramApplyButtons && identity.AgentID != "" &&
				(status.Packages.UpgradableTotal > 0 || status.OS.UpdateAvailable) {
				applyID = identity.AgentID
			}
			notifyMgr.Send(ctx, notifier.Event{
				Hostname:     cfg.Hostname,
				Kind:         notifier.KindUpdate,
				Status:       status,
				Previous:     previous,
				Changes:      notifyChanges,
				ApplyAgentID: applyID,
			})
		}

		if err := store.Save(status); err != nil {
			log.Printf("state: saving: %v", err)
		}

		if aggClient != nil {
			reportCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			if desired, err := aggClient.Report(reportCtx, status); err != nil {
				log.Printf("aggregator: report failed: %v", err)
			} else {
				checker.SetCVEEnabled(desired.CVEEnabled)
				notifyUpdates.Store(desired.NotifyUpdates)
			}
			cancel()
		}

		srv.SetStatus(status)
		previous = &status
		return status, nil
	}

	ticker := time.NewTicker(cfg.CheckInterval)
	defer ticker.Stop()

	if aggClient != nil {
		// Holds the aggregator's stream connection whenever no companion
		// is running (or hasn't connected yet) -- the aggregator's
		// CompanionHub always lets a companion preempt this, since only
		// it can carry out apply-type actions; this only ever receives
		// (and can only ever receive, per that same server-side gate)
		// ActionRecheck. Handled in-process, unlike the companion's own
		// loopback HTTP call, since the agent already is that process.
		onAction := func(action aggregator.Action) {
			switch action.Type {
			case aggregator.ActionRecheck:
				// Streams this recheck's output back to the aggregator
				// exactly like the companion binary streams an apply's --
				// same sink/StreamOutput/report-before-close pattern (see
				// cmd/update-detector-companion/main.go), so "Force
				// recheck" gets a live console whether or not a companion
				// is even installed on this host.
				sink := companion.NewOutputSink(1000)
				streamCtx, cancelStream := context.WithCancel(ctx)
				go func() {
					if err := companion.StreamOutput(streamCtx, cfg.AggregatorURL, identity, action.ID, sink); err != nil {
						log.Printf("aggregator: streaming recheck output for %s: %v", action.ID, err)
					}
				}()

				var lineSink func(string)
				if action.Verbose {
					lineSink = sink.Push
				} else {
					sink.Push("Running detection cycle...")
				}

				status, checkErr := runCheck(false, lineSink)
				ticker.Reset(cfg.CheckInterval) // same as the srv.Recheck() case below

				success := checkErr == nil
				message := "recheck complete"
				switch {
				case checkErr != nil:
					message = fmt.Sprintf("recheck failed: %v", checkErr)
				case !action.Verbose:
					message = fmt.Sprintf("Recheck complete: %d upgradable (%d security)",
						status.Packages.UpgradableTotal, status.Packages.UpgradableSecurity)
					sink.Push(message)
				}

				// Reported *before* closing the sink/stream, deliberately
				// -- OutputHub.End's "first call wins" race means this
				// must land as EventDone before the /companion/output
				// body closing would otherwise mark it EventDisconnected.
				resultCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				if err := aggClient.ReportActionResult(resultCtx, action.ID, success, message); err != nil {
					log.Printf("aggregator: reporting recheck result for %s: %v", action.ID, err)
				}
				cancel()

				sink.Close()
				cancelStream()
			case aggregator.ActionCompleteCompanionSwap:
				// CompleteCompanionSwap already calls emitFromContext(ctx)
				// and runCapped throughout (stop/swap/start the service) --
				// it was always ready to stream, it just never had a sink
				// attached to actually stream to. Same sink/StreamOutput/
				// report-before-close pattern as ActionRecheck above.
				sink := companion.NewOutputSink(1000)
				streamCtx, cancelStream := context.WithCancel(ctx)
				go func() {
					if err := companion.StreamOutput(streamCtx, cfg.AggregatorURL, identity, action.ID, sink); err != nil {
						log.Printf("aggregator: streaming companion-swap output for %s: %v", action.ID, err)
					}
				}()

				result := companion.CompleteCompanionSwap(companion.WithOutputSink(ctx, sink), action)

				resultCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				if err := aggClient.ReportActionResult(resultCtx, action.ID, result.Success, result.Message); err != nil {
					log.Printf("aggregator: reporting companion swap result for %s: %v", action.ID, err)
				}
				cancel()

				sink.Close()
				cancelStream()
			default:
				log.Printf("aggregator: ignoring unexpected action type %q on agent stream", action.Type)
			}
		}
		// aggregatorPresent is meaningless for a plain agent connection
		// (only a companion ever runs the aggregator-colocation check --
		// see CompanionHub.SetAggregatorPresent), so always false here.
		go agentstream.Run(ctx, cfg.AggregatorURL, identity, aggregator.KindAgent, false, false, onAction, func() {
			log.Println("aggregator stream reconnected, running out-of-band check")
			runCheck(false, nil)
			ticker.Reset(cfg.CheckInterval)
		})
	}

	if aggClient != nil {
		enrollCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		aggStatus, err := aggClient.Enroll(enrollCtx, cfg.Hostname)
		cancel()
		if err != nil {
			log.Printf("aggregator: enroll failed (will retry on next report): %v", err)
		} else {
			log.Printf("aggregator: enrollment status: %s", aggStatus)
		}
	}

	runCheck(true, nil)

	// On macOS, a sleeping (lid-closed) Mac occasionally wakes briefly;
	// use that window to run an out-of-band check instead of waiting for
	// the next scheduled tick. Detected by watching wall-clock jumps: a
	// sleep suspends time.Sleep, so a gap much larger than the poll
	// interval means the system was asleep. Harmless on other platforms
	// (no such jumps occur on a server), but only wired up on darwin.
	wakeCh := make(chan struct{}, 1)
	if runtime.GOOS == "darwin" {
		go func() {
			const poll = 30 * time.Second
			last := time.Now()
			for {
				select {
				case <-ctx.Done():
					return
				case <-time.After(poll):
				}
				now := time.Now()
				if now.Sub(last) > 3*poll {
					select {
					case wakeCh <- struct{}{}:
					default:
					}
				}
				last = now
			}
		}()
	}

	for {
		select {
		case <-ctx.Done():
			log.Println("shutting down")
			if companionSrv != nil {
				_ = companionSrv.Close()
			}
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			return httpSrv.Shutdown(shutdownCtx)
		case <-ticker.C:
			runCheck(false, nil)
		case <-srv.Recheck():
			log.Println("out-of-band recheck requested")
			runCheck(false, nil)
			ticker.Reset(cfg.CheckInterval)
		case <-wakeCh:
			log.Println("system wake detected, running out-of-band check")
			runCheck(false, nil)
			ticker.Reset(cfg.CheckInterval)
		}
	}
}
