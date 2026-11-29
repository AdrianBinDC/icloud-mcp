package mail

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"
)

func TestSearchMessagesPageCursorAndModes(t *testing.T) {
	ts := startTestIMAP(t, true)
	for i := 1; i <= 5; i++ {
		raw := fmt.Sprintf("From: Promo <promo@shop.example>\r\nTo: alice@icloud.com\r\nSubject: Deal #%d\r\nList-Unsubscribe: <https://shop.example/unsub/%d>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n\r\nBody %d", i, i, i)
		ts.appendMessage(t, "INBOX", raw)
	}

	svc := NewService(baseTestConfig(ts.addr), WithAllowPlainIMAP(true))
	ctx := context.Background()

	// Page 1: limit 2 of 5 -> UIDs 5, 4
	p1, err := svc.SearchMessagesPage(ctx, SearchRequest{From: "shop.example", Limit: 2})
	if err != nil {
		t.Fatalf("page 1 error: %v", err)
	}
	if p1.TotalMatched != 5 || p1.Count != 2 || !p1.HasMore || p1.NextBeforeUID != 4 {
		t.Fatalf("unexpected page 1 metadata: %+v", p1)
	}
	if p1.Messages[0].UID != 5 || p1.Messages[1].UID != 4 {
		t.Fatalf("unexpected page 1 UIDs: %+v", p1.Messages)
	}

	// Page 2: before_uid=4, limit 2 -> UIDs 3, 2
	p2, err := svc.SearchMessagesPage(ctx, SearchRequest{From: "shop.example", BeforeUID: p1.NextBeforeUID, Limit: 2})
	if err != nil {
		t.Fatalf("page 2 error: %v", err)
	}
	if p2.TotalMatched != 3 || p2.Count != 2 || !p2.HasMore || p2.NextBeforeUID != 2 {
		t.Fatalf("unexpected page 2 metadata: %+v", p2)
	}
	if p2.Messages[0].UID != 3 || p2.Messages[1].UID != 2 {
		t.Fatalf("unexpected page 2 UIDs: %+v", p2.Messages)
	}

	// Page 3: before_uid=2, limit 2 -> UID 1, has_more=false
	p3, err := svc.SearchMessagesPage(ctx, SearchRequest{From: "shop.example", BeforeUID: p2.NextBeforeUID, Limit: 2})
	if err != nil {
		t.Fatalf("page 3 error: %v", err)
	}
	if p3.TotalMatched != 1 || p3.Count != 1 || p3.HasMore || p3.NextBeforeUID != 0 {
		t.Fatalf("unexpected page 3 metadata: %+v", p3)
	}
	if p3.Messages[0].UID != 1 {
		t.Fatalf("unexpected page 3 UID: %+v", p3.Messages)
	}

	// SinceUID filter: > 3 -> UIDs 5, 4
	sinceRes, err := svc.SearchMessagesPage(ctx, SearchRequest{From: "shop.example", SinceUID: 3, Mode: "uids_only"})
	if err != nil {
		t.Fatalf("uids_only error: %v", err)
	}
	if sinceRes.TotalMatched != 2 || len(sinceRes.UIDs) != 2 || sinceRes.Messages != nil {
		t.Fatalf("unexpected uids_only result: %+v", sinceRes)
	}
	if sinceRes.UIDs[0] != 5 || sinceRes.UIDs[1] != 4 {
		t.Fatalf("unexpected uids_only order: %v", sinceRes.UIDs)
	}

	// Lite mode skips newsletter header peek & size/flags list.
	liteRes, err := svc.SearchMessagesPage(ctx, SearchRequest{From: "shop.example", Mode: "lite", Limit: 2})
	if err != nil {
		t.Fatalf("lite mode error: %v", err)
	}
	if len(liteRes.Messages) != 2 {
		t.Fatalf("lite count = %d, want 2", len(liteRes.Messages))
	}
	if liteRes.Messages[0].SizeBytes != 0 || len(liteRes.Messages[0].Flags) != 0 || liteRes.Messages[0].IsNewsletter {
		t.Errorf("lite mode should skip size/flags/newsletter headers, got %+v", liteRes.Messages[0])
	}
}

func TestDeleteMessageWithResultPerUIDOutcomesAndExpectedFrom(t *testing.T) {
	ts := startTestIMAP(t, true)
	ts.appendMessage(t, "INBOX", "From: Promo <promo@brand.example>\r\nTo: alice@icloud.com\r\nSubject: Sale\r\n\r\nBuy now")
	ts.appendMessage(t, "INBOX", "From: Security <auth@other.example>\r\nTo: alice@icloud.com\r\nSubject: 2FA\r\n\r\nCode 1234")

	// Dry-run works even under ReadOnly=true and classifies matching, skipped, and missing UIDs.
	roCfg := baseTestConfig(ts.addr)
	roCfg.ReadOnly = true
	roSvc := NewService(roCfg, WithAllowPlainIMAP(true))
	dryRes, err := roSvc.DeleteMessageWithResult(context.Background(), DeleteMessageRequest{
		UIDs:         []uint32{1, 2, 999},
		ExpectedFrom: "brand.example",
		DryRun:       true,
	})
	if err != nil {
		t.Fatalf("dry-run delete failed under read-only: %v", err)
	}
	if !dryRes.DryRun || dryRes.DeletedCount != 1 || len(dryRes.SkippedUIDs) != 1 || dryRes.SkippedUIDs[0] != 2 || len(dryRes.MissingUIDs) != 1 || dryRes.MissingUIDs[0] != 999 {
		t.Fatalf("unexpected dry-run delete result: %+v", dryRes)
	}

	// Execute real delete with ExpectedFrom guard: only UID 1 moves to Trash; UID 2 stays in INBOX.
	rwSvc := NewService(baseTestConfig(ts.addr), WithAllowPlainIMAP(true))
	res, err := rwSvc.DeleteMessageWithResult(context.Background(), DeleteMessageRequest{
		UIDs:         []uint32{1, 2, 999},
		ExpectedFrom: "brand.example",
	})
	if err != nil {
		t.Fatalf("execute delete error: %v", err)
	}
	if res.DeletedCount != 1 || len(res.DeletedUIDs) != 1 || res.DeletedUIDs[0] != 1 {
		t.Fatalf("unexpected deleted UIDs: %+v", res)
	}
	if len(res.SkippedUIDs) != 1 || res.SkippedUIDs[0] != 2 || len(res.MissingUIDs) != 1 || res.MissingUIDs[0] != 999 {
		t.Fatalf("unexpected skipped/missing UIDs: %+v", res)
	}

	remaining, err := rwSvc.SearchMessagesPage(context.Background(), SearchRequest{Mailbox: "INBOX", Mode: "uids_only"})
	if err != nil {
		t.Fatalf("search INBOX after delete: %v", err)
	}
	if len(remaining.UIDs) != 1 || remaining.UIDs[0] != 2 {
		t.Fatalf("expected only UID 2 remaining in INBOX, got %v", remaining.UIDs)
	}
}

func TestBulkDeleteAndMoveByFilter(t *testing.T) {
	ts := startTestIMAP(t, true)
	for i := 1; i <= 3; i++ {
		ts.appendMessage(t, "INBOX", fmt.Sprintf("From: Promo <promo@ecobee.example>\r\nTo: alice@icloud.com\r\nSubject: Offer %d\r\n\r\nBody", i), imap.FlagSeen)
	}
	ts.appendMessage(t, "INBOX", "From: Auth <no-reply@auth.ecobee.example>\r\nTo: alice@icloud.com\r\nSubject: Verification Code\r\n\r\n999999")
	ts.appendMessage(t, "INBOX", "From: Friend <friend@personal.example>\r\nTo: alice@icloud.com\r\nSubject: Dinner?\r\n\r\nTonight")

	svc := NewService(baseTestConfig(ts.addr), WithAllowPlainIMAP(true))
	ctx := context.Background()

	// Empty filter must be rejected so an accidental {} call can never wipe an inbox.
	if _, err := svc.DeleteByFilter(ctx, BulkFilterRequest{DryRun: true}); err == nil {
		t.Fatal("expected error for empty bulk filter")
	}

	// Dry-run preview returns exact sender breakdown (revealing auth.ecobee.example!).
	preview, err := svc.DeleteByFilter(ctx, BulkFilterRequest{
		From:   "ecobee.example",
		DryRun: true,
	})
	if err != nil {
		t.Fatalf("dry-run DeleteByFilter error: %v", err)
	}
	if !preview.DryRun || preview.TotalMatched != 4 || preview.AffectedCount != 0 || len(preview.Senders) != 2 {
		t.Fatalf("unexpected dry-run preview: %+v", preview)
	}
	if !strings.Contains(preview.Senders[0].From, "promo@ecobee.example") || preview.Senders[0].Count != 3 {
		t.Errorf("expected top sender promo@ecobee.example (3), got %+v", preview.Senders)
	}

	// ReadOnly blocks DryRun=false.
	roCfg := baseTestConfig(ts.addr)
	roCfg.ReadOnly = true
	roSvc := NewService(roCfg, WithAllowPlainIMAP(true))
	if _, err := roSvc.DeleteByFilter(ctx, BulkFilterRequest{From: "ecobee.example", DryRun: false}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("expected ErrReadOnly, got %v", err)
	}

	// Execute bulk delete with ExcludeFrom protecting auth.ecobee.example.
	delRes, err := svc.DeleteByFilter(ctx, BulkFilterRequest{
		From:        "ecobee.example",
		ExcludeFrom: []string{"auth.ecobee.example"},
		DryRun:      false,
	})
	if err != nil {
		t.Fatalf("DeleteByFilter execute error: %v", err)
	}
	if delRes.TotalMatched != 3 || delRes.ExcludedCount != 1 || delRes.AffectedCount != 3 {
		t.Fatalf("unexpected DeleteByFilter result: %+v", delRes)
	}

	// MoveByFilter archives friend's message.
	moveRes, err := svc.MoveByFilter(ctx, BulkFilterRequest{
		From:               "friend@personal.example",
		DestinationMailbox: "archive",
		DryRun:             false,
	})
	if err != nil {
		t.Fatalf("MoveByFilter error: %v", err)
	}
	if moveRes.AffectedCount != 1 || moveRes.Destination != "Archive" {
		t.Fatalf("unexpected MoveByFilter result: %+v", moveRes)
	}

	// Only the 2FA email (auth.ecobee.example) remains in INBOX!
	remaining, err := svc.SearchMessagesPage(ctx, SearchRequest{Mailbox: "INBOX"})
	if err != nil {
		t.Fatalf("search INBOX: %v", err)
	}
	if remaining.TotalMatched != 1 || !strings.Contains(remaining.Messages[0].From, "auth.ecobee.example") {
		t.Fatalf("expected only auth.ecobee.example remaining in INBOX, got %+v", remaining.Messages)
	}
}

func TestBuildSearchCriteriaOmitsNewsletterHeaders(t *testing.T) {
	criteria, err := buildSearchCriteria(SearchRequest{
		From:            "example.com",
		NewslettersOnly: true,
	})
	if err != nil {
		t.Fatalf("buildSearchCriteria: %v", err)
	}
	if len(criteria.Or) != 0 {
		t.Fatalf("expected no OR criteria for newsletters_only (iCloud rejects HEADER List-Unsubscribe/List-ID), got %+v", criteria.Or)
	}
	for _, h := range criteria.Header {
		if strings.EqualFold(h.Key, "List-Unsubscribe") || strings.EqualFold(h.Key, "List-ID") {
			t.Fatalf("unexpected newsletter header in IMAP SEARCH criteria: %+v", h)
		}
	}
}

func TestSearchMessagesPageNewslettersOnlyMultiChunkPagination(t *testing.T) {
	ts := startTestIMAP(t, true)

	// Interleave newsletters (List-Unsubscribe or List-ID) and regular mail across UIDs 1..8.
	// Newsletters are UIDs 1 (List-Unsubscribe), 3 (List-ID), 6 (List-Unsubscribe), 7 (List-ID).
	uid1 := ts.appendMessage(t, "INBOX", "From: News <n1@example.com>\r\nTo: alice@icloud.com\r\nSubject: N1\r\nList-Unsubscribe: <https://example.com/u/1>\r\n\r\nBody 1")
	ts.appendMessage(t, "INBOX", "From: Friend <f2@example.com>\r\nTo: alice@icloud.com\r\nSubject: R2\r\n\r\nBody 2")
	uid3 := ts.appendMessage(t, "INBOX", "From: List <n3@example.com>\r\nTo: alice@icloud.com\r\nSubject: N3\r\nList-ID: <list3.example.com>\r\n\r\nBody 3")
	ts.appendMessage(t, "INBOX", "From: Friend <f4@example.com>\r\nTo: alice@icloud.com\r\nSubject: R4\r\n\r\nBody 4")
	ts.appendMessage(t, "INBOX", "From: Friend <f5@example.com>\r\nTo: alice@icloud.com\r\nSubject: R5\r\n\r\nBody 5")
	uid6 := ts.appendMessage(t, "INBOX", "From: News <n6@example.com>\r\nTo: alice@icloud.com\r\nSubject: N6\r\nList-Unsubscribe: <mailto:unsub@example.com>\r\n\r\nBody 6")
	uid7 := ts.appendMessage(t, "INBOX", "From: List <n7@example.com>\r\nTo: alice@icloud.com\r\nSubject: N7\r\nList-Id: <list7.example.com>\r\n\r\nBody 7")
	ts.appendMessage(t, "INBOX", "From: Friend <f8@example.com>\r\nTo: alice@icloud.com\r\nSubject: R8\r\n\r\nBody 8")

	// Force multi-chunk scanning (batchSize=2) to exercise chunk ordering and early stopping.
	origBatch := newsletterScanBatchSize
	newsletterScanBatchSize = 2
	t.Cleanup(func() { newsletterScanBatchSize = origBatch })

	svc := NewService(baseTestConfig(ts.addr), WithAllowPlainIMAP(true))
	ctx := context.Background()

	// Page 1 (lite mode, limit 2): should return UIDs [7, 6], has_more=true, next_before_uid=6.
	p1, err := svc.SearchMessagesPage(ctx, SearchRequest{
		Mailbox:         "INBOX",
		NewslettersOnly: true,
		Mode:            "lite",
		Limit:           2,
	})
	if err != nil {
		t.Fatalf("page 1 error: %v", err)
	}
	if p1.Count != 2 || !p1.HasMore || p1.NextBeforeUID != uid6 {
		t.Fatalf("unexpected page 1 metadata: %+v", p1)
	}
	if p1.Messages[0].UID != uid7 || p1.Messages[1].UID != uid6 {
		t.Fatalf("page 1 UIDs = [%d, %d], want [%d, %d]", p1.Messages[0].UID, p1.Messages[1].UID, uid7, uid6)
	}

	// Page 2 (uids_only, before_uid=6, limit 2): should return UIDs [3, 1], has_more=false.
	p2, err := svc.SearchMessagesPage(ctx, SearchRequest{
		Mailbox:         "INBOX",
		NewslettersOnly: true,
		Mode:            "uids_only",
		BeforeUID:       p1.NextBeforeUID,
		Limit:           2,
	})
	if err != nil {
		t.Fatalf("page 2 error: %v", err)
	}
	if p2.Count != 2 || p2.TotalMatched != 2 || p2.HasMore || p2.NextBeforeUID != 0 {
		t.Fatalf("unexpected page 2 metadata: %+v", p2)
	}
	if len(p2.UIDs) != 2 || p2.UIDs[0] != uid3 || p2.UIDs[1] != uid1 {
		t.Fatalf("page 2 UIDs = %v, want [%d, %d]", p2.UIDs, uid3, uid1)
	}
}

func TestBulkDeleteAndMoveByFilterNewslettersOnly(t *testing.T) {
	ts := startTestIMAP(t, true)

	// Same domain ("brand.example") has:
	// - 2 newsletters from promo@brand.example (List-Unsubscribe / List-ID)
	// - 1 newsletter from digest@brand.example (protected via ExcludeFrom)
	// - 1 non-newsletter 2FA email from auth@brand.example (no List-Unsubscribe/List-ID)
	ts.appendMessage(t, "INBOX", "From: Promo <promo@brand.example>\r\nTo: alice@icloud.com\r\nSubject: Deal 1\r\nList-Unsubscribe: <https://brand.example/u/1>\r\n\r\nDeal 1")
	ts.appendMessage(t, "INBOX", "From: Promo <promo@brand.example>\r\nTo: alice@icloud.com\r\nSubject: Deal 2\r\nList-ID: <promo.brand.example>\r\n\r\nDeal 2")
	ts.appendMessage(t, "INBOX", "From: Digest <digest@brand.example>\r\nTo: alice@icloud.com\r\nSubject: Weekly Digest\r\nList-Unsubscribe: <https://brand.example/u/3>\r\n\r\nDigest")
	ts.appendMessage(t, "INBOX", "From: Auth <auth@brand.example>\r\nTo: alice@icloud.com\r\nSubject: Login Code\r\n\r\n123456")

	svc := NewService(baseTestConfig(ts.addr), WithAllowPlainIMAP(true))
	ctx := context.Background()

	// 1. Dry-run preview with newsletters_only=true must match only the 3 newsletters, NOT auth@brand.example.
	preview, err := svc.DeleteByFilter(ctx, BulkFilterRequest{
		From:            "brand.example",
		NewslettersOnly: true,
		DryRun:          true,
	})
	if err != nil {
		t.Fatalf("dry-run DeleteByFilter newsletters_only: %v", err)
	}
	if preview.TotalMatched != 3 || preview.AffectedCount != 0 || preview.ExcludedCount != 0 {
		t.Fatalf("unexpected preview counts: %+v", preview)
	}
	for _, s := range preview.Senders {
		if strings.Contains(s.From, "auth@brand.example") {
			t.Fatalf("non-newsletter sender leaked into preview: %+v", preview.Senders)
		}
	}

	// 2. Execute DeleteByFilter with newsletters_only=true + ExcludeFrom protecting digest@brand.example.
	// Only the 2 promo newsletters should be deleted; digest (excluded) and auth (non-newsletter) must remain.
	delRes, err := svc.DeleteByFilter(ctx, BulkFilterRequest{
		From:            "brand.example",
		NewslettersOnly: true,
		ExcludeFrom:     []string{"digest@brand.example"},
		DryRun:          false,
	})
	if err != nil {
		t.Fatalf("DeleteByFilter newsletters_only + exclude: %v", err)
	}
	if delRes.TotalMatched != 2 || delRes.ExcludedCount != 1 || delRes.AffectedCount != 2 {
		t.Fatalf("unexpected DeleteByFilter result: %+v", delRes)
	}

	// 3. Execute MoveByFilter with newsletters_only=true and NO ExcludeFrom (exercises the non-envelope header-only path).
	// Should archive digest@brand.example and leave auth@brand.example untouched in INBOX.
	moveRes, err := svc.MoveByFilter(ctx, BulkFilterRequest{
		From:               "brand.example",
		NewslettersOnly:    true,
		DestinationMailbox: "archive",
		DryRun:             false,
	})
	if err != nil {
		t.Fatalf("MoveByFilter newsletters_only: %v", err)
	}
	if moveRes.TotalMatched != 1 || moveRes.AffectedCount != 1 {
		t.Fatalf("unexpected MoveByFilter result: %+v", moveRes)
	}

	remaining, err := svc.SearchMessagesPage(ctx, SearchRequest{Mailbox: "INBOX"})
	if err != nil {
		t.Fatalf("search INBOX after bulk newsletter actions: %v", err)
	}
	if remaining.TotalMatched != 1 || !strings.Contains(remaining.Messages[0].From, "auth@brand.example") {
		t.Fatalf("expected only non-newsletter auth@brand.example remaining in INBOX, got %+v", remaining.Messages)
	}
}
