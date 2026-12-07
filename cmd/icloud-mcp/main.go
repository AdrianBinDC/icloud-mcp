package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/AdrianBinDC/icloud-mcp/internal/calendar"
	"github.com/AdrianBinDC/icloud-mcp/internal/config"
	"github.com/AdrianBinDC/icloud-mcp/internal/contacts"
	"github.com/AdrianBinDC/icloud-mcp/internal/mail"
	"github.com/AdrianBinDC/icloud-mcp/internal/mcpserver"
)

func main() {
	checkFlag := flag.Bool("check", false, "Verify live iCloud IMAP, SMTP, CalDAV, and CardDAV connectivity and exit")
	healthcheckFlag := flag.Bool("healthcheck", false, "Probe local /healthz endpoint and exit 0 on 200 OK (for Docker HEALTHCHECK)")
	versionFlag := flag.Bool("version", false, "Print version and exit")
	flag.Parse()

	if *versionFlag {
		fmt.Printf("%s %s\n", mcpserver.ServerName, mcpserver.ServerVersion)
		return
	}

	if *healthcheckFlag {
		addr := config.HealthcheckAddrFromEnv()
		if err := runHealthcheck(context.Background(), addr); err != nil {
			fmt.Fprintf(os.Stderr, "healthcheck failed: %v\n", err)
			os.Exit(1)
		}
		return
	}

	cfg, err := config.Load()
	if err != nil {
		slog.New(slog.NewTextHandler(os.Stderr, nil)).Error("failed to load configuration", "error", err)
		os.Exit(1)
	}

	logger := newLogger(os.Stderr, cfg.LogLevel, cfg.LogFormat)

	mailSvc := mail.NewService(cfg)
	calSvc := calendar.NewService(cfg, calendar.WithLogger(logger))
	cardSvc := contacts.NewService(cfg, contacts.WithLogger(logger))

	if *checkFlag {
		if err := runCheck(context.Background(), os.Stdout, cfg, mailSvc, calSvc, cardSvc); err != nil {
			os.Exit(1)
		}
		return
	}

	if cfg.AuthToken == "" && !config.IsLoopbackAddr(cfg.HTTPAddr) {
		logger.Warn("MCP_AUTH_TOKEN is empty while binding to a non-loopback address; consider setting MCP_AUTH_TOKEN or binding to 127.0.0.1",
			"addr", cfg.HTTPAddr)
	}

	handler := mcpserver.NewHTTPHandler(mcpserver.Deps{
		Config:   cfg,
		Mail:     mailSvc,
		Calendar: calSvc,
		Contacts: cardSvc,
		Logger:   logger,
	})

	srv := &http.Server{
		Addr:              cfg.HTTPAddr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("starting icloud-mcp HTTP server",
			"addr", cfg.HTTPAddr,
			"version", mcpserver.ServerVersion,
			"auth_enabled", cfg.AuthToken != "",
			"stateless", cfg.Stateless,
			"log_level", cfg.LogLevel,
			"log_format", cfg.LogFormat,
			"read_only", cfg.ReadOnly,
			"disable_send", cfg.DisableSend,
		)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			logger.Error("HTTP server failed", "error", err)
			os.Exit(1)
		}
	case <-ctx.Done():
		logger.Info("shutting down icloud-mcp HTTP server")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Error("graceful shutdown failed", "error", err)
			os.Exit(1)
		}
	}
}

func newLogger(w io.Writer, levelStr, format string) *slog.Logger {
	var level slog.Level
	switch levelStr {
	case "debug":
		level = slog.LevelDebug
	case "warn":
		level = slog.LevelWarn
	case "error":
		level = slog.LevelError
	default:
		level = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: level}
	if format == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}

func runHealthcheck(ctx context.Context, httpAddr string) error {
	target := config.HealthcheckURL(httpAddr)
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, target, nil)
	if err != nil {
		return fmt.Errorf("build healthcheck request: %w", err)
	}
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("request %s: %w", target, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s returned HTTP %d", target, resp.StatusCode)
	}
	return nil
}

func runCheck(
	ctx context.Context,
	out io.Writer,
	cfg config.Config,
	mailSvc *mail.Service,
	calSvc *calendar.Service,
	cardSvc *contacts.Service,
) error {
	timeout := cfg.OpTimeout
	if timeout <= 0 {
		timeout = config.DefaultOpTimeout
	}

	var failed int

	// 1. Mail IMAP
	{
		cctx, cancel := context.WithTimeout(ctx, timeout)
		boxes, err := mailSvc.ListMailboxes(cctx, false)
		cancel()
		if err != nil {
			failed++
			_, _ = fmt.Fprintf(out, "[FAIL] Mail IMAP (%s): %v\n", cfg.IMAPAddr, err)
		} else {
			_, _ = fmt.Fprintf(out, "[PASS] Mail IMAP (%s): authenticated, %d mailboxes found\n", cfg.IMAPAddr, len(boxes))
		}
	}

	// 2. Mail SMTP (auth-only, no email sent)
	{
		cctx, cancel := context.WithTimeout(ctx, timeout)
		err := mailSvc.CheckSMTP(cctx)
		cancel()
		if err != nil {
			failed++
			_, _ = fmt.Fprintf(out, "[FAIL] Mail SMTP (%s:%d): %v\n", cfg.SMTPHost, cfg.SMTPPort, err)
		} else {
			_, _ = fmt.Fprintf(out, "[PASS] Mail SMTP (%s:%d): STARTTLS + auth succeeded\n", cfg.SMTPHost, cfg.SMTPPort)
		}
	}

	// 3. Calendar CalDAV
	{
		cctx, cancel := context.WithTimeout(ctx, timeout)
		cals, err := calSvc.ListCalendars(cctx)
		cancel()
		if err != nil {
			failed++
			_, _ = fmt.Fprintf(out, "[FAIL] Calendar CalDAV (%s): %v\n", cfg.CalDAVURL, err)
		} else {
			pod := calSvc.PodHost()
			if pod == "" {
				pod = cfg.CalDAVURL
			}
			_, _ = fmt.Fprintf(out, "[PASS] Calendar CalDAV: pod %s, %d event calendars found\n", pod, len(cals))
		}
	}

	// 4. Contacts CardDAV
	{
		cctx, cancel := context.WithTimeout(ctx, timeout)
		books, err := cardSvc.ListAddressBooks(cctx)
		cancel()
		if err != nil {
			failed++
			_, _ = fmt.Fprintf(out, "[FAIL] Contacts CardDAV (%s): %v\n", cfg.CardDAVURL, err)
		} else {
			pod := cardSvc.PodHost()
			if pod == "" {
				pod = cfg.CardDAVURL
			}
			_, _ = fmt.Fprintf(out, "[PASS] Contacts CardDAV: pod %s, %d address books found\n", pod, len(books))
		}
	}

	if failed > 0 {
		return fmt.Errorf("%d of 4 preflight checks failed", failed)
	}
	return nil
}
