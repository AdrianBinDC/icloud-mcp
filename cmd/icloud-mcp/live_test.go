//go:build live

package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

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

	t.Run("Mail IMAP NewslettersOnly Search and DryRun Bulk", func(t *testing.T) {
		svc := mail.NewService(cfg)
		page, err := svc.SearchMessagesPage(ctx, mail.SearchRequest{
			Mailbox:         "INBOX",
			NewslettersOnly: true,
			Mode:            "full",
			Limit:           3,
		})
		if err != nil {
			t.Fatalf("SearchMessagesPage newsletters_only: %v", err)
		}
		for _, m := range page.Messages {
			if !m.IsNewsletter {
				t.Errorf("returned non-newsletter UID %d from newsletters_only search", m.UID)
			}
		}
		t.Logf("search newsletters_only: count=%d total_matched>=%d has_more=%v", page.Count, page.TotalMatched, page.HasMore)

		since := time.Now().UTC().AddDate(0, 0, -7).Format("2006-01-02")
		dry, err := svc.DeleteByFilter(ctx, mail.BulkFilterRequest{
			Mailbox:         "INBOX",
			Since:           since,
			NewslettersOnly: true,
			DryRun:          true,
		})
		if err != nil {
			t.Fatalf("DeleteByFilter dry_run newsletters_only: %v", err)
		}
		t.Logf("bulk dry_run newsletters_only (since %s): total_matched=%d senders=%d", since, dry.TotalMatched, len(dry.Senders))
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
