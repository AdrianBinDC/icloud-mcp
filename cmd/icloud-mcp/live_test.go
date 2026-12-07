//go:build live

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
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

	t.Run("Calendar CalDAV ListEvents", func(t *testing.T) {
		svc := calendar.NewService(cfg)
		res, err := svc.ListEvents(ctx, calendar.ListEventsRequest{Limit: 25})
		if err != nil {
			t.Fatalf("ListEvents: %v", err)
		}
		for i, ev := range res.Events {
			if ev.EventPath == "" {
				t.Errorf("event[%d] has empty EventPath (uid=%q summary=%q)", i, ev.UID, ev.Summary)
			}
			if ev.UID == "" {
				t.Errorf("event[%d] has empty UID (path=%q summary=%q)", i, ev.EventPath, ev.Summary)
			}
			if ev.CalendarName == "" {
				t.Errorf("event[%d] has empty CalendarName (path=%q uid=%q)", i, ev.EventPath, ev.UID)
			}
		}
		t.Logf("list events (default 7d window): count=%d total_matched=%d has_more=%v warnings=%d",
			res.Count, res.TotalMatched, res.HasMore, len(res.Warnings))
	})

	t.Run("Contacts CardDAV ListAddressBooks", func(t *testing.T) {
		svc := contacts.NewService(cfg)
		books, err := svc.ListAddressBooks(ctx)
		if err != nil {
			t.Fatalf("ListAddressBooks: %v", err)
		}
		t.Logf("pod=%s found %d address books", svc.PodHost(), len(books))
	})

	t.Run("Contacts CardDAV SearchContacts", func(t *testing.T) {
		svc := contacts.NewService(cfg)
		res, err := svc.SearchContacts(ctx, contacts.SearchContactsRequest{Limit: 5})
		if err != nil {
			t.Fatalf("SearchContacts: %v", err)
		}
		for i, c := range res.Contacts {
			if c.ContactPath == "" {
				t.Errorf("contact[%d] has empty ContactPath", i)
			}
			if c.UID == "" {
				t.Errorf("contact[%d] has empty UID", i)
			}
			if c.FullName == "" {
				t.Errorf("contact[%d] has empty FullName", i)
			}
		}
		t.Logf("search contacts: count=%d total_matched=%d has_more=%v warnings=%d",
			res.Count, res.TotalMatched, res.HasMore, len(res.Warnings))
	})
}

// TestLiveCalendarCRUD runs a double-gated, self-cleaning CalDAV write round-trip
// against a real iCloud calendar. Invoke explicitly with:
//
//	ICLOUD_LIVE_WRITE_CALENDAR="Test" go test -tags=live -v ./cmd/icloud-mcp -run TestLiveCalendarCRUD
func TestLiveCalendarCRUD(t *testing.T) {
	calPath := strings.TrimSpace(os.Getenv("ICLOUD_LIVE_WRITE_CALENDAR_PATH"))
	targetCalName := strings.TrimSpace(os.Getenv("ICLOUD_LIVE_WRITE_CALENDAR"))
	if calPath == "" && targetCalName == "" {
		t.Skip("set ICLOUD_LIVE_WRITE_CALENDAR_PATH or ICLOUD_LIVE_WRITE_CALENDAR to run opt-in live Calendar write round-trip test")
	}

	cfg, err := config.LoadWithEnvFiles(".env", filepath.Join("..", "..", ".env"))
	if err != nil {
		t.Fatalf("load live config: %v", err)
	}
	if cfg.ReadOnly {
		t.Skip("skipping live Calendar write round-trip test: ICLOUD_READ_ONLY is enabled")
	}

	timeout := cfg.OpTimeout * 4
	if timeout < 2*time.Minute {
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	svc := calendar.NewService(cfg)

	if calPath == "" {
		cals, err := svc.ListCalendars(ctx)
		if err != nil {
			t.Fatalf("ListCalendars: %v", err)
		}
		var names []string
		var matched *calendar.Calendar
		for i := range cals {
			names = append(names, cals[i].Name)
			if strings.EqualFold(strings.TrimSpace(cals[i].Name), targetCalName) {
				matched = &cals[i]
				break
			}
		}
		if matched == nil {
			t.Fatalf("calendar %q (ICLOUD_LIVE_WRITE_CALENDAR) not found; available calendars: %s",
				targetCalName, strings.Join(names, ", "))
		}
		if matched.ReadOnly {
			t.Fatalf("calendar %q (%s) is read-only; choose a writable calendar for ICLOUD_LIVE_WRITE_CALENDAR",
				matched.Name, matched.Path)
		}
		calPath = matched.Path
		t.Logf("resolved ICLOUD_LIVE_WRITE_CALENDAR=%q to path=%q (pod=%s)", matched.Name, calPath, svc.PodHost())
	} else {
		t.Logf("using ICLOUD_LIVE_WRITE_CALENDAR_PATH=%q", calPath)
	}

	registerCleanup := func(t *testing.T, eventPath string, deleted *bool) {
		t.Helper()
		t.Cleanup(func() {
			if deleted != nil && *deleted {
				return
			}
			cleanTimeout := cfg.OpTimeout
			if cleanTimeout < 30*time.Second {
				cleanTimeout = 30 * time.Second
			}
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), cleanTimeout)
			defer cleanCancel()
			if _, delErr := svc.DeleteEvent(cleanCtx, calendar.DeleteEventRequest{
				EventPath:    eventPath,
				DeleteSeries: true,
			}); delErr != nil {
				t.Logf("cleanup DeleteEvent(%q): %v", eventPath, delErr)
			} else {
				t.Logf("cleanup deleted leftover test event %q", eventPath)
			}
		})
	}

	t.Run("Timed event CRUD and ETag conflict", func(t *testing.T) {
		nyLoc, err := time.LoadLocation("America/New_York")
		if err != nil {
			t.Fatalf("load America/New_York timezone: %v", err)
		}
		futureDay := time.Now().In(nyLoc).AddDate(0, 0, 30)
		startTime := time.Date(futureDay.Year(), futureDay.Month(), futureDay.Day(), 14, 0, 0, 0, nyLoc)
		endTime := startTime.Add(time.Hour)

		created, err := svc.CreateEvent(ctx, calendar.CreateEventRequest{
			CalendarPath:        calPath,
			Summary:             "[icloud-mcp live test] Timed",
			Start:               startTime.Format(time.RFC3339),
			End:                 endTime.Format(time.RFC3339),
			Timezone:            "America/New_York",
			Location:            "Live Test Room 101",
			Transparency:        "free",
			ReminderMinutesList: []int{30, 10},
		})
		if err != nil {
			t.Fatalf("CreateEvent(timed): %v", err)
		}
		deleted := false
		registerCleanup(t, created.EventPath, &deleted)
		t.Logf("created timed event: path=%q uid=%q etag=%q", created.EventPath, created.UID, created.ETag)

		if created.EventPath == "" || created.UID == "" {
			t.Fatalf("expected non-empty EventPath and UID, got path=%q uid=%q", created.EventPath, created.UID)
		}
		if created.Transparency != "TRANSPARENT" {
			t.Errorf("created.Transparency = %q, want TRANSPARENT", created.Transparency)
		}
		if len(created.Alarms) != 2 {
			t.Errorf("len(created.Alarms) = %d (%v), want 2", len(created.Alarms), created.Alarms)
		}

		byPath, err := svc.GetEvent(ctx, calendar.GetEventRequest{EventPath: created.EventPath})
		if err != nil {
			t.Fatalf("GetEvent(by path): %v", err)
		}
		if byPath.UID != created.UID {
			t.Errorf("GetEvent(by path).UID = %q, want %q", byPath.UID, created.UID)
		}
		if byPath.Summary != "[icloud-mcp live test] Timed" {
			t.Errorf("GetEvent(by path).Summary = %q, want %q", byPath.Summary, "[icloud-mcp live test] Timed")
		}
		if byPath.Location != "Live Test Room 101" {
			t.Errorf("GetEvent(by path).Location = %q, want %q", byPath.Location, "Live Test Room 101")
		}
		if byPath.Transparency != "TRANSPARENT" {
			t.Errorf("GetEvent(by path).Transparency = %q, want TRANSPARENT", byPath.Transparency)
		}
		if len(byPath.Alarms) != 2 {
			t.Errorf("len(GetEvent(by path).Alarms) = %d (%v), want 2", len(byPath.Alarms), byPath.Alarms)
		}
		t.Logf("fetched by path: tz=%q seq=%d etag=%q alarms=%v", byPath.Timezone, byPath.Sequence, byPath.ETag, byPath.Alarms)

		byUID, err := svc.GetEvent(ctx, calendar.GetEventRequest{
			CalendarPath: calPath,
			UID:          created.UID,
		})
		if err != nil {
			t.Fatalf("GetEvent(by UID): %v", err)
		}
		if byUID.EventPath != created.EventPath || byUID.UID != created.UID {
			t.Errorf("GetEvent(by UID) mismatch: path=%q uid=%q, want path=%q uid=%q",
				byUID.EventPath, byUID.UID, created.EventPath, created.UID)
		}

		updatedSummary := "[icloud-mcp live test] Timed Updated"
		shiftedStart := startTime.Add(2 * time.Hour)
		shiftedStartStr := shiftedStart.Format(time.RFC3339)
		updated, err := svc.UpdateEvent(ctx, calendar.UpdateEventRequest{
			EventPath: created.EventPath,
			ETag:      byPath.ETag,
			Summary:   &updatedSummary,
			Start:     &shiftedStartStr,
		})
		if err != nil {
			t.Fatalf("UpdateEvent(timed): %v", err)
		}
		if updated.Summary != updatedSummary {
			t.Errorf("updated.Summary = %q, want %q", updated.Summary, updatedSummary)
		}
		if updated.Sequence < 1 {
			t.Errorf("updated.Sequence = %d, want >= 1", updated.Sequence)
		}

		afterUpdate, err := svc.GetEvent(ctx, calendar.GetEventRequest{EventPath: created.EventPath})
		if err != nil {
			t.Fatalf("GetEvent(after update): %v", err)
		}
		if afterUpdate.Summary != updatedSummary {
			t.Errorf("afterUpdate.Summary = %q, want %q", afterUpdate.Summary, updatedSummary)
		}
		if afterUpdate.Sequence < 1 {
			t.Errorf("afterUpdate.Sequence = %d, want >= 1", afterUpdate.Sequence)
		}
		if gotStart, parseErr := time.Parse(time.RFC3339, afterUpdate.Start); parseErr != nil {
			t.Errorf("parse afterUpdate.Start %q: %v", afterUpdate.Start, parseErr)
		} else if !gotStart.Equal(shiftedStart) {
			t.Errorf("afterUpdate.Start = %s, want %s", gotStart.Format(time.RFC3339), shiftedStart.Format(time.RFC3339))
		} else if gotEnd, endErr := time.Parse(time.RFC3339, afterUpdate.End); endErr != nil {
			t.Errorf("parse afterUpdate.End %q: %v", afterUpdate.End, endErr)
		} else if gotEnd.Sub(gotStart) != time.Hour {
			t.Errorf("afterUpdate duration = %v, want %v", gotEnd.Sub(gotStart), time.Hour)
		}
		t.Logf("updated timed event: seq=%d start=%s end=%s etag=%q",
			afterUpdate.Sequence, afterUpdate.Start, afterUpdate.End, afterUpdate.ETag)

		conflictSummary := "[icloud-mcp live test] Stale ETag Should Fail"
		_, err = svc.UpdateEvent(ctx, calendar.UpdateEventRequest{
			EventPath: created.EventPath,
			ETag:      "stale-etag",
			Summary:   &conflictSummary,
		})
		if !errors.Is(err, calendar.ErrConflict) {
			t.Fatalf("UpdateEvent(stale ETag): got err=%v, want errors.Is(_, calendar.ErrConflict)", err)
		}
		t.Logf("verified stale ETag conflict error: %v", err)

		dryDel, err := svc.DeleteEvent(ctx, calendar.DeleteEventRequest{
			EventPath: created.EventPath,
			DryRun:    true,
		})
		if err != nil {
			t.Fatalf("DeleteEvent(dry_run=true): %v", err)
		}
		if !dryDel.DryRun || dryDel.Deleted || dryDel.Action != "delete_event" {
			t.Errorf("DeleteEvent(dry_run=true) unexpected result: %+v", dryDel)
		}

		delRes, err := svc.DeleteEvent(ctx, calendar.DeleteEventRequest{
			EventPath: created.EventPath,
			DryRun:    false,
		})
		if err != nil {
			t.Fatalf("DeleteEvent(dry_run=false): %v", err)
		}
		if !delRes.Deleted || delRes.DryRun || delRes.Action != "delete_event" {
			t.Errorf("DeleteEvent(dry_run=false) unexpected result: %+v", delRes)
		}
		deleted = true
		t.Logf("deleted timed event: action=%q path=%q", delRes.Action, delRes.EventPath)
	})

	t.Run("All-day start-only update", func(t *testing.T) {
		baseDate := time.Now().UTC().AddDate(0, 0, 35)
		startDate := time.Date(baseDate.Year(), baseDate.Month(), baseDate.Day(), 0, 0, 0, 0, time.UTC)
		endDate := startDate.AddDate(0, 0, 2)

		created, err := svc.CreateEvent(ctx, calendar.CreateEventRequest{
			CalendarPath: calPath,
			Summary:      "[icloud-mcp live test] All-Day 2-Day",
			Start:        startDate.Format("2006-01-02"),
			End:          endDate.Format("2006-01-02"),
			AllDay:       true,
		})
		if err != nil {
			t.Fatalf("CreateEvent(all-day): %v", err)
		}
		deleted := false
		registerCleanup(t, created.EventPath, &deleted)
		t.Logf("created 2-day all-day event: path=%q start=%s end=%s", created.EventPath, created.Start, created.End)

		shiftedStart := startDate.AddDate(0, 0, 3)
		shiftedStartStr := shiftedStart.Format("2006-01-02")
		expectedEndStr := shiftedStart.AddDate(0, 0, 2).Format("2006-01-02")

		updated, err := svc.UpdateEvent(ctx, calendar.UpdateEventRequest{
			EventPath: created.EventPath,
			Start:     &shiftedStartStr,
		})
		if err != nil {
			t.Fatalf("UpdateEvent(all-day start-only): %v", err)
		}
		if !updated.AllDay {
			t.Errorf("updated.AllDay = false, want true")
		}
		if updated.Start != shiftedStartStr || updated.End != expectedEndStr {
			t.Errorf("updated all-day span = [%s, %s), want [%s, %s)",
				updated.Start, updated.End, shiftedStartStr, expectedEndStr)
		}

		fetched, err := svc.GetEvent(ctx, calendar.GetEventRequest{EventPath: created.EventPath})
		if err != nil {
			t.Fatalf("GetEvent(all-day after update): %v", err)
		}
		if !fetched.AllDay {
			t.Errorf("fetched.AllDay = false, want true")
		}
		if fetched.Start != shiftedStartStr || fetched.End != expectedEndStr {
			t.Errorf("fetched all-day span = [%s, %s), want [%s, %s)",
				fetched.Start, fetched.End, shiftedStartStr, expectedEndStr)
		}
		t.Logf("verified all-day shift preserved 2-day span: start=%s end=%s all_day=%v",
			fetched.Start, fetched.End, fetched.AllDay)

		delRes, err := svc.DeleteEvent(ctx, calendar.DeleteEventRequest{
			EventPath: created.EventPath,
		})
		if err != nil {
			t.Fatalf("DeleteEvent(all-day): %v", err)
		}
		if !delRes.Deleted {
			t.Errorf("DeleteEvent(all-day).Deleted = false, want true")
		}
		deleted = true
	})

	t.Run("Recurring event single-instance edit EXDATE and series guard", func(t *testing.T) {
		baseDay := time.Now().UTC().AddDate(0, 0, 40)
		seriesStart := time.Date(baseDay.Year(), baseDay.Month(), baseDay.Day(), 15, 0, 0, 0, time.UTC)
		seriesEnd := seriesStart.Add(time.Hour)
		seriesPrefix := "[icloud-mcp live test] Weekly"

		created, err := svc.CreateEvent(ctx, calendar.CreateEventRequest{
			CalendarPath: calPath,
			Summary:      seriesPrefix,
			Start:        seriesStart.Format(time.RFC3339),
			End:          seriesEnd.Format(time.RFC3339),
			RRule:        "FREQ=WEEKLY;COUNT=3",
		})
		if err != nil {
			t.Fatalf("CreateEvent(recurring): %v", err)
		}
		deleted := false
		registerCleanup(t, created.EventPath, &deleted)
		t.Logf("created recurring event: path=%q uid=%q rrule=%q", created.EventPath, created.UID, created.RRule)

		winStart := seriesStart.AddDate(0, 0, -1)
		winEnd := winStart.AddDate(0, 0, 30)

		listSeriesOccurrences := func() []calendar.EventSummary {
			t.Helper()
			res, listErr := svc.ListEvents(ctx, calendar.ListEventsRequest{
				CalendarPath: calPath,
				Start:        winStart.Format(time.RFC3339),
				End:          winEnd.Format(time.RFC3339),
				Query:        seriesPrefix,
				Limit:        100,
			})
			if listErr != nil {
				t.Fatalf("ListEvents(recurring window): %v", listErr)
			}
			var matched []calendar.EventSummary
			for _, ev := range res.Events {
				if ev.UID == created.UID {
					matched = append(matched, ev)
				}
			}
			return matched
		}

		occurrences := listSeriesOccurrences()
		if len(occurrences) != 3 {
			t.Fatalf("expected 3 expanded occurrences, got %d: %+v", len(occurrences), occurrences)
		}
		for i, occ := range occurrences {
			if occ.RecurrenceID == "" {
				t.Errorf("occurrence[%d] has empty RecurrenceID", i)
			}
			if !occ.IsRecurring {
				t.Errorf("occurrence[%d].IsRecurring = false, want true", i)
			}
			t.Logf("initial occurrence[%d]: start=%s recurrence_id=%q summary=%q",
				i, occ.Start, occ.RecurrenceID, occ.Summary)
		}

		occ2 := occurrences[1]
		editedSummary := seriesPrefix + " (Edited #2)"
		editedLocation := "Override Room 2"
		if _, err := svc.UpdateEvent(ctx, calendar.UpdateEventRequest{
			EventPath:    created.EventPath,
			RecurrenceID: occ2.RecurrenceID,
			Summary:      &editedSummary,
			Location:     &editedLocation,
		}); err != nil {
			t.Fatalf("UpdateEvent(occurrence #2 %q): %v", occ2.RecurrenceID, err)
		}
		t.Logf("edited occurrence #2 (recurrence_id=%q)", occ2.RecurrenceID)

		occ3 := occurrences[2]
		delOcc, err := svc.DeleteEvent(ctx, calendar.DeleteEventRequest{
			EventPath:    created.EventPath,
			RecurrenceID: occ3.RecurrenceID,
		})
		if err != nil {
			t.Fatalf("DeleteEvent(occurrence #3 %q): %v", occ3.RecurrenceID, err)
		}
		if !delOcc.Deleted || delOcc.Action != "exclude_instance" {
			t.Errorf("DeleteEvent(occurrence #3) unexpected result: %+v", delOcc)
		}
		t.Logf("excluded occurrence #3 (recurrence_id=%q, action=%q)", delOcc.RecurrenceID, delOcc.Action)

		afterOccurrences := listSeriesOccurrences()
		if len(afterOccurrences) != 2 {
			t.Fatalf("expected 2 expanded occurrences after EXDATE, got %d: %+v", len(afterOccurrences), afterOccurrences)
		}
		if afterOccurrences[1].Summary != editedSummary || !afterOccurrences[1].IsOverride {
			t.Errorf("occurrence #2 after edit: summary=%q is_override=%v, want summary=%q is_override=true",
				afterOccurrences[1].Summary, afterOccurrences[1].IsOverride, editedSummary)
		}

		detail, err := svc.GetEvent(ctx, calendar.GetEventRequest{EventPath: created.EventPath})
		if err != nil {
			t.Fatalf("GetEvent(recurring detail): %v", err)
		}
		if !detail.IsRecurring {
			t.Errorf("detail.IsRecurring = false, want true")
		}
		if len(detail.ExDates) == 0 {
			t.Errorf("expected non-empty detail.ExDates after excluding occurrence #3")
		}
		if len(detail.Overrides) == 0 {
			t.Errorf("expected non-empty detail.Overrides after editing occurrence #2")
		} else if detail.Overrides[0].Summary != editedSummary {
			t.Errorf("detail.Overrides[0].Summary = %q, want %q", detail.Overrides[0].Summary, editedSummary)
		}
		t.Logf("recurring detail after edits: exdates=%v overrides=%+v", detail.ExDates, detail.Overrides)

		if _, err := svc.DeleteEvent(ctx, calendar.DeleteEventRequest{
			EventPath: created.EventPath,
		}); err == nil {
			t.Fatal("expected DeleteEvent without DeleteSeries=true on recurring event to fail, but it succeeded")
		} else {
			t.Logf("verified recurring series delete guard: %v", err)
		}

		delSeries, err := svc.DeleteEvent(ctx, calendar.DeleteEventRequest{
			EventPath:    created.EventPath,
			DeleteSeries: true,
		})
		if err != nil {
			t.Fatalf("DeleteEvent(DeleteSeries=true): %v", err)
		}
		if !delSeries.Deleted || delSeries.Action != "delete_series" {
			t.Errorf("DeleteEvent(DeleteSeries=true) unexpected result: %+v", delSeries)
		}
		deleted = true
		t.Logf("deleted recurring series: action=%q path=%q", delSeries.Action, delSeries.EventPath)
	})
}

// TestLiveContactsCRUD runs a double-gated, self-cleaning CardDAV write round-trip
// against a real iCloud address book. Invoke explicitly with:
//
//	ICLOUD_LIVE_WRITE_CONTACTS=1 go test -tags=live -v ./cmd/icloud-mcp -run TestLiveContactsCRUD
func TestLiveContactsCRUD(t *testing.T) {
	writeFlag := strings.TrimSpace(os.Getenv("ICLOUD_LIVE_WRITE_CONTACTS"))
	if writeFlag != "1" && !strings.EqualFold(writeFlag, "true") {
		t.Skip("set ICLOUD_LIVE_WRITE_CONTACTS=1 to run opt-in live Contacts write round-trip test")
	}

	cfg, err := config.LoadWithEnvFiles(".env", filepath.Join("..", "..", ".env"))
	if err != nil {
		t.Fatalf("load live config: %v", err)
	}
	if cfg.ReadOnly {
		t.Skip("skipping live Contacts write round-trip test: ICLOUD_READ_ONLY is enabled")
	}

	timeout := cfg.OpTimeout * 4
	if timeout < 2*time.Minute {
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	svc := contacts.NewService(cfg)

	bookPath := strings.TrimSpace(os.Getenv("ICLOUD_LIVE_WRITE_ADDRESS_BOOK_PATH"))
	if bookPath == "" {
		books, err := svc.ListAddressBooks(ctx)
		if err != nil {
			t.Fatalf("ListAddressBooks: %v", err)
		}
		for _, b := range books {
			if !b.ReadOnly {
				bookPath = b.Path
				t.Logf("resolved default writable address book path=%q (pod=%s)", bookPath, svc.PodHost())
				break
			}
		}
		if bookPath == "" {
			t.Fatal("no writable address book found for live Contacts write test")
		}
	} else {
		t.Logf("using ICLOUD_LIVE_WRITE_ADDRESS_BOOK_PATH=%q", bookPath)
	}

	const liveTestPrefix = "[icloud-mcp live test]"

	registerCleanup := func(t *testing.T, contactPath string, confirmName *string, deleted *bool) {
		t.Helper()
		t.Cleanup(func() {
			if deleted != nil && *deleted {
				return
			}
			cleanTimeout := cfg.OpTimeout
			if cleanTimeout < 30*time.Second {
				cleanTimeout = 30 * time.Second
			}
			cleanCtx, cleanCancel := context.WithTimeout(context.Background(), cleanTimeout)
			defer cleanCancel()

			name := ""
			if confirmName != nil {
				name = *confirmName
			}
			_, delErr := svc.DeleteContact(cleanCtx, contacts.DeleteContactRequest{
				ContactPath: contactPath,
				ConfirmName: name,
			})
			if errors.Is(delErr, contacts.ErrConfirmationRequired) {
				if cur, getErr := svc.GetContact(cleanCtx, contacts.GetContactRequest{
					ContactPath: contactPath,
				}); getErr == nil && strings.HasPrefix(cur.FullName, liveTestPrefix) {
					_, delErr = svc.DeleteContact(cleanCtx, contacts.DeleteContactRequest{
						ContactPath: contactPath,
						ConfirmName: cur.FullName,
					})
				}
			}
			if delErr != nil && !errors.Is(delErr, contacts.ErrNotFound) {
				t.Logf("cleanup DeleteContact(%q): %v", contactPath, delErr)
			} else if delErr == nil {
				t.Logf("cleanup deleted leftover test contact %q", contactPath)
			}
		})
	}

	findLabeledValue := func(items []contacts.LabeledValue, value string) (contacts.LabeledValue, bool) {
		for _, item := range items {
			if item.Value == value {
				return item, true
			}
		}
		return contacts.LabeledValue{}, false
	}

	t.Run("Person contact CRUD, yearless birthday, custom labels, dry-run, ETag conflict and confirm_name guard", func(t *testing.T) {
		const (
			givenName       = liveTestPrefix + " Ada"
			familyName      = "Lovelace"
			expectedFN      = liveTestPrefix + " Ada Lovelace"
			origTitle       = "Research Engineer"
			updatedTitle    = "Principal Engineer"
			origBirthday    = "--12-10"
			updatedBirthday = "1990-12-10"
			billingEmail    = "live-test-billing@example.com"
			billingLabel    = "Billing Desk"
			mobilePhone     = "+1 (415) 555-0192"
			dispatchPhone   = "+1 (415) 555-0193"
			dispatchLabel   = "Dispatch Line"
			city            = "Zurichville"
			testURL         = "https://example.com/icloud-mcp-live-test"
			origNote        = "First line; with semicolon\nSecond line; still clean"
		)

		created, err := svc.CreateContact(ctx, contacts.CreateContactRequest{
			AddressBookPath: bookPath,
			GivenName:       givenName,
			FamilyName:      familyName,
			Title:           origTitle,
			Birthday:        origBirthday,
			Emails: []contacts.LabeledValue{
				{Type: "work", Label: billingLabel, Value: billingEmail},
			},
			Phones: []contacts.LabeledValue{
				{Type: "mobile", Value: mobilePhone},
				{Type: "work", Label: dispatchLabel, Value: dispatchPhone},
			},
			Addresses: []contacts.PostalAddress{
				{
					Type:       "work",
					Street:     "100 Live Test Plaza",
					City:       city,
					Region:     "CA",
					PostalCode: "94105",
					Country:    "USA",
				},
			},
			URLs: []string{testURL},
			Note: origNote,
		})
		if err != nil {
			t.Fatalf("CreateContact(person): %v", err)
		}
		confirmName := created.FullName
		deleted := false
		registerCleanup(t, created.ContactPath, &confirmName, &deleted)
		t.Logf("created person contact: path=%q uid=%q etag=%q", created.ContactPath, created.UID, created.ETag)

		if created.ContactPath == "" || created.UID == "" {
			t.Fatalf("expected non-empty ContactPath and UID, got path=%q uid=%q", created.ContactPath, created.UID)
		}
		if created.FullName != expectedFN {
			t.Errorf("created.FullName = %q, want %q", created.FullName, expectedFN)
		}

		verifyPersonDetail := func(stage string, got *contacts.ContactDetail, wantTitle, wantBirthday string) {
			t.Helper()
			if got.UID != created.UID {
				t.Errorf("%s: UID = %q, want %q", stage, got.UID, created.UID)
			}
			if got.FullName != expectedFN {
				t.Errorf("%s: FullName = %q, want %q", stage, got.FullName, expectedFN)
			}
			if got.Title != wantTitle {
				t.Errorf("%s: Title = %q, want %q", stage, got.Title, wantTitle)
			}
			if got.Birthday != wantBirthday {
				t.Errorf("%s: Birthday = %q, want %q", stage, got.Birthday, wantBirthday)
			}
			if got.Note != origNote {
				t.Errorf("%s: Note = %q, want %q", stage, got.Note, origNote)
			}
			if strings.Contains(got.Note, `\;`) {
				t.Errorf("%s: Note contains escaped semicolon: %q", stage, got.Note)
			}

			if em, ok := findLabeledValue(got.Emails, billingEmail); !ok {
				t.Errorf("%s: missing email %q in %+v", stage, billingEmail, got.Emails)
			} else if em.Label != billingLabel {
				t.Errorf("%s: email label = %q, want %q", stage, em.Label, billingLabel)
			}

			if ph, ok := findLabeledValue(got.Phones, mobilePhone); !ok {
				t.Errorf("%s: missing mobile phone %q in %+v", stage, mobilePhone, got.Phones)
			} else if ph.Type != "cell" {
				t.Errorf("%s: mobile phone type = %q, want %q", stage, ph.Type, "cell")
			}

			if ph, ok := findLabeledValue(got.Phones, dispatchPhone); !ok {
				t.Errorf("%s: missing custom-labeled phone %q in %+v", stage, dispatchPhone, got.Phones)
			} else if ph.Label != dispatchLabel {
				t.Errorf("%s: custom phone label = %q, want %q", stage, ph.Label, dispatchLabel)
			}

			foundAddr := false
			for _, addr := range got.Addresses {
				if addr.City == city {
					foundAddr = true
					break
				}
			}
			if !foundAddr {
				t.Errorf("%s: missing postal address with city %q in %+v", stage, city, got.Addresses)
			}

			foundURL := false
			for _, u := range got.URLs {
				if u == testURL {
					foundURL = true
					break
				}
			}
			if !foundURL {
				t.Errorf("%s: missing URL %q in %+v", stage, testURL, got.URLs)
			}
		}

		byPath, err := svc.GetContact(ctx, contacts.GetContactRequest{ContactPath: created.ContactPath})
		if err != nil {
			t.Fatalf("GetContact(by path): %v", err)
		}
		verifyPersonDetail("GetContact(by path)", byPath, origTitle, origBirthday)
		t.Logf("fetched by path: uid=%q etag=%q birthday=%q", byPath.UID, byPath.ETag, byPath.Birthday)

		byUID, err := svc.GetContact(ctx, contacts.GetContactRequest{
			AddressBookPath: bookPath,
			UID:             created.UID,
		})
		if err != nil {
			t.Fatalf("GetContact(by UID): %v", err)
		}
		if byUID.ContactPath != created.ContactPath {
			t.Errorf("GetContact(by UID).ContactPath = %q, want %q", byUID.ContactPath, created.ContactPath)
		}
		verifyPersonDetail("GetContact(by UID)", byUID, origTitle, origBirthday)

		assertSearchFindsCreated := func(label, query string) {
			t.Helper()
			res, searchErr := svc.SearchContacts(ctx, contacts.SearchContactsRequest{
				AddressBookPath: bookPath,
				Query:           query,
				Limit:           25,
			})
			if searchErr != nil {
				t.Fatalf("SearchContacts(%s): %v", label, searchErr)
			}
			for _, c := range res.Contacts {
				if c.UID == created.UID {
					return
				}
			}
			t.Errorf("SearchContacts(%s, query=%q) did not return created UID %q (matched=%d)",
				label, query, created.UID, res.TotalMatched)
		}
		assertSearchFindsCreated("phone digits", "4155550192")
		assertSearchFindsCreated("multi-token prefix+city", liveTestPrefix+" "+city)

		dryTitle := "Dry Run Should Not Persist"
		dryUpdate, err := svc.UpdateContact(ctx, contacts.UpdateContactRequest{
			ContactPath: created.ContactPath,
			ETag:        byPath.ETag,
			DryRun:      true,
			Title:       &dryTitle,
		})
		if err != nil {
			t.Fatalf("UpdateContact(dry_run=true): %v", err)
		}
		if !dryUpdate.DryRun || dryUpdate.Title != dryTitle {
			t.Errorf("UpdateContact(dry_run=true) unexpected preview: dry_run=%v title=%q", dryUpdate.DryRun, dryUpdate.Title)
		}
		afterDry, err := svc.GetContact(ctx, contacts.GetContactRequest{ContactPath: created.ContactPath})
		if err != nil {
			t.Fatalf("GetContact(after dry_run update): %v", err)
		}
		if afterDry.Title != origTitle {
			t.Errorf("dry_run UpdateContact mutated server Title to %q, want %q", afterDry.Title, origTitle)
		}

		newTitle := updatedTitle
		newBirthday := updatedBirthday
		updated, err := svc.UpdateContact(ctx, contacts.UpdateContactRequest{
			ContactPath: created.ContactPath,
			ETag:        byPath.ETag,
			Title:       &newTitle,
			Birthday:    &newBirthday,
		})
		if err != nil {
			t.Fatalf("UpdateContact(person): %v", err)
		}
		if updated.DryRun {
			t.Errorf("UpdateContact(person).DryRun = true, want false")
		}
		if updated.Title != updatedTitle || updated.Birthday != updatedBirthday {
			t.Errorf("updated fields mismatch: title=%q birthday=%q, want title=%q birthday=%q",
				updated.Title, updated.Birthday, updatedTitle, updatedBirthday)
		}

		afterUpdate, err := svc.GetContact(ctx, contacts.GetContactRequest{ContactPath: created.ContactPath})
		if err != nil {
			t.Fatalf("GetContact(after update): %v", err)
		}
		verifyPersonDetail("GetContact(after update)", afterUpdate, updatedTitle, updatedBirthday)
		if afterUpdate.ETag == "" {
			t.Errorf("expected non-empty ETag after UpdateContact")
		} else if byPath.ETag != "" && afterUpdate.ETag == byPath.ETag {
			t.Errorf("expected ETag to change after UpdateContact, still %q", afterUpdate.ETag)
		}
		t.Logf("updated person contact: birthday=%q old_etag=%q new_etag=%q",
			afterUpdate.Birthday, byPath.ETag, afterUpdate.ETag)

		staleETag := byPath.ETag
		if staleETag == "" || staleETag == afterUpdate.ETag {
			staleETag = "stale-etag"
		}
		conflictTitle := "Stale ETag Should Fail"
		_, err = svc.UpdateContact(ctx, contacts.UpdateContactRequest{
			ContactPath: created.ContactPath,
			ETag:        staleETag,
			Title:       &conflictTitle,
		})
		if !errors.Is(err, contacts.ErrConflict) {
			t.Fatalf("UpdateContact(stale ETag): got err=%v, want errors.Is(_, contacts.ErrConflict)", err)
		}
		t.Logf("verified stale ETag conflict error: %v", err)

		_, err = svc.DeleteContact(ctx, contacts.DeleteContactRequest{
			ContactPath: created.ContactPath,
		})
		if !errors.Is(err, contacts.ErrConfirmationRequired) {
			t.Fatalf("DeleteContact(without confirm_name): got err=%v, want errors.Is(_, contacts.ErrConfirmationRequired)", err)
		}
		t.Logf("verified confirm_name guard error: %v", err)

		dryDel, err := svc.DeleteContact(ctx, contacts.DeleteContactRequest{
			ContactPath: created.ContactPath,
			DryRun:      true,
		})
		if err != nil {
			t.Fatalf("DeleteContact(dry_run=true): %v", err)
		}
		if !dryDel.DryRun || dryDel.Deleted || dryDel.ContactPath != created.ContactPath {
			t.Errorf("DeleteContact(dry_run=true) unexpected result: %+v", dryDel)
		}

		delRes, err := svc.DeleteContact(ctx, contacts.DeleteContactRequest{
			ContactPath: created.ContactPath,
			ConfirmName: afterUpdate.FullName,
			ETag:        afterUpdate.ETag,
		})
		if err != nil {
			t.Fatalf("DeleteContact(with confirm_name and ETag): %v", err)
		}
		if !delRes.Deleted || delRes.DryRun {
			t.Errorf("DeleteContact(person) unexpected result: %+v", delRes)
		}
		deleted = true
		t.Logf("deleted person contact: path=%q uid=%q", delRes.ContactPath, delRes.UID)

		_, err = svc.GetContact(ctx, contacts.GetContactRequest{ContactPath: created.ContactPath})
		if !errors.Is(err, contacts.ErrNotFound) {
			t.Fatalf("GetContact(after delete): got err=%v, want errors.Is(_, contacts.ErrNotFound)", err)
		}
	})

	t.Run("Org-only contact FN sync and UID delete", func(t *testing.T) {
		const (
			origOrg    = liveTestPrefix + " Widgets LLC"
			updatedOrg = liveTestPrefix + " Widgets Global"
		)

		created, err := svc.CreateContact(ctx, contacts.CreateContactRequest{
			AddressBookPath: bookPath,
			Organization:    origOrg,
		})
		if err != nil {
			t.Fatalf("CreateContact(org-only): %v", err)
		}
		confirmName := created.FullName
		deleted := false
		registerCleanup(t, created.ContactPath, &confirmName, &deleted)
		t.Logf("created org-only contact: path=%q uid=%q fn=%q", created.ContactPath, created.UID, created.FullName)

		if created.FullName != origOrg || created.Organization != origOrg {
			t.Errorf("created org-only contact mismatch: fn=%q org=%q, want %q",
				created.FullName, created.Organization, origOrg)
		}

		newOrg := updatedOrg
		updated, err := svc.UpdateContact(ctx, contacts.UpdateContactRequest{
			ContactPath:  created.ContactPath,
			ETag:         created.ETag,
			Organization: &newOrg,
		})
		if err != nil {
			t.Fatalf("UpdateContact(org-only): %v", err)
		}
		if updated.FullName != "" {
			confirmName = updated.FullName
		}
		if updated.Organization != updatedOrg || updated.FullName != updatedOrg {
			t.Errorf("updated org-only contact mismatch: fn=%q org=%q, want %q",
				updated.FullName, updated.Organization, updatedOrg)
		}

		fetched, err := svc.GetContact(ctx, contacts.GetContactRequest{ContactPath: created.ContactPath})
		if err != nil {
			t.Fatalf("GetContact(org-only after update): %v", err)
		}
		if fetched.FullName != "" {
			confirmName = fetched.FullName
		}
		if fetched.Organization != updatedOrg || fetched.FullName != updatedOrg {
			t.Errorf("fetched org-only contact mismatch: fn=%q org=%q, want %q",
				fetched.FullName, fetched.Organization, updatedOrg)
		}
		t.Logf("verified org-only FN sync: org=%q fn=%q", fetched.Organization, fetched.FullName)

		delRes, err := svc.DeleteContact(ctx, contacts.DeleteContactRequest{
			AddressBookPath: bookPath,
			UID:             created.UID,
			ConfirmName:     fetched.FullName,
		})
		if err != nil {
			t.Fatalf("DeleteContact(org-only by UID): %v", err)
		}
		if !delRes.Deleted || delRes.DryRun || delRes.UID != created.UID {
			t.Errorf("DeleteContact(org-only by UID) unexpected result: %+v", delRes)
		}
		deleted = true
		t.Logf("deleted org-only contact by UID: uid=%q path=%q", delRes.UID, delRes.ContactPath)

		_, err = svc.GetContact(ctx, contacts.GetContactRequest{ContactPath: created.ContactPath})
		if !errors.Is(err, contacts.ErrNotFound) {
			t.Fatalf("GetContact(org-only after delete): got err=%v, want errors.Is(_, contacts.ErrNotFound)", err)
		}
	})
}
