//go:build live

package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/AdrianBinDC/icloud-mcp/internal/calendar"
	"github.com/AdrianBinDC/icloud-mcp/internal/config"
	"github.com/AdrianBinDC/icloud-mcp/internal/contacts"
	"github.com/AdrianBinDC/icloud-mcp/internal/mail"
)

// TestLiveSmoke runs strictly read-only checks against a real iCloud account.
// Invoke explicitly with: go test -tags=live -v ./cmd/icloud-mcp -run TestLiveSmoke
func TestLiveSmoke(t *testing.T) {
	cfg, err := config.LoadWithEnvFiles(".env", filepath.Join("..", "..", ".env"))
	if err != nil {
		t.Fatalf("load live config: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), cfg.OpTimeout)
	defer cancel()

	t.Run("Mail IMAP ListMailboxes", func(t *testing.T) {
		svc := mail.NewService(cfg)
		boxes, err := svc.ListMailboxes(ctx, false)
		if err != nil {
			t.Fatalf("ListMailboxes: %v", err)
		}
		if len(boxes) == 0 {
			t.Fatal("expected at least 1 IMAP mailbox")
		}
		t.Logf("found %d mailboxes", len(boxes))
	})

	t.Run("Mail SMTP CheckSMTP", func(t *testing.T) {
		svc := mail.NewService(cfg)
		if err := svc.CheckSMTP(ctx); err != nil {
			t.Fatalf("CheckSMTP: %v", err)
		}
	})

	t.Run("Calendar CalDAV ListCalendars", func(t *testing.T) {
		svc := calendar.NewService(cfg)
		cals, err := svc.ListCalendars(ctx)
		if err != nil {
			t.Fatalf("ListCalendars: %v", err)
		}
		t.Logf("pod=%s found %d event calendars", svc.PodHost(), len(cals))
	})

	t.Run("Contacts CardDAV ListAddressBooks", func(t *testing.T) {
		svc := contacts.NewService(cfg)
		books, err := svc.ListAddressBooks(ctx)
		if err != nil {
			t.Fatalf("ListAddressBooks: %v", err)
		}
		t.Logf("pod=%s found %d address books", svc.PodHost(), len(books))
	})
}
