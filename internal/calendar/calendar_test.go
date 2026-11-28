package calendar

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/AdrianBinDC/icloud-mcp/internal/config"
	"github.com/emersion/go-ical"
)

type mockCalendarCollection struct {
	Path                  string
	Name                  string
	Description           string
	Color                 string
	SupportedComponentSet []string
}

type mockCalDAVPod struct {
	mu          sync.RWMutex
	calendars   []mockCalendarCollection
	objects     map[string]string // eventPath -> raw .ics
	etags       map[string]string
	failNext    int // HTTP status to return on next request (0 = normal)
	reqCount    atomic.Int32
	expectUser  string
	expectPass  string
	authFailure atomic.Bool
}

func newMockCalDAVPod(user, pass string) *mockCalDAVPod {
	return &mockCalDAVPod{
		objects:    make(map[string]string),
		etags:      make(map[string]string),
		expectUser: user,
		expectPass: pass,
		calendars: []mockCalendarCollection{
			{
				Path:                  "/123456/calendars/home/",
				Name:                  "Home",
				Description:           "Personal events",
				Color:                 "#1BADF8FF",
				SupportedComponentSet: []string{"VEVENT"},
			},
			{
				Path:                  "/123456/calendars/work/",
				Name:                  "Work",
				Color:                 "#FF9500FF",
				SupportedComponentSet: []string{"VEVENT", "VTODO"},
			},
			{
				Path:                  "/123456/calendars/inbox/",
				Name:                  "Inbox",
				SupportedComponentSet: []string{"VEVENT"},
			},
			{
				Path:                  "/123456/calendars/outbox/",
				Name:                  "Outbox",
				SupportedComponentSet: []string{"VEVENT"},
			},
			{
				Path:                  "/123456/calendars/notification/",
				Name:                  "Notifications",
				SupportedComponentSet: []string{"VEVENT"},
			},
			{
				Path:                  "/123456/calendars/reminders/",
				Name:                  "Reminders",
				SupportedComponentSet: []string{"VTODO"},
			},
		},
	}
}

func (p *mockCalDAVPod) setObject(eventPath, ics string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.objects[eventPath] = ics
	p.etags[eventPath] = fmt.Sprintf(`"etag-%d"`, len(ics))
}

func (p *mockCalDAVPod) getObject(eventPath string) (string, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	v, ok := p.objects[eventPath]
	return v, ok
}

func (p *mockCalDAVPod) setFailNext(status int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failNext = status
}

func (p *mockCalDAVPod) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.reqCount.Add(1)

	u, pass, ok := r.BasicAuth()
	if !ok || u != p.expectUser || pass != p.expectPass {
		p.authFailure.Store(true)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	p.mu.Lock()
	failStatus := p.failNext
	p.failNext = 0
	p.mu.Unlock()
	if failStatus != 0 {
		w.WriteHeader(failStatus)
		return
	}

	switch r.Method {
	case "PROPFIND":
		p.handlePropfind(w, r)
	case "REPORT":
		p.handleReport(w, r)
	case http.MethodGet:
		p.handleGet(w, r)
	case http.MethodPut:
		p.handlePut(w, r)
	case http.MethodDelete:
		p.handleDelete(w, r)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (p *mockCalDAVPod) handlePropfind(w http.ResponseWriter, r *http.Request) {
	p.mu.RLock()
	cals := append([]mockCalendarCollection(nil), p.calendars...)
	p.mu.RUnlock()

	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="utf-8"?>`)
	buf.WriteString(`<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav" xmlns:A="http://apple.com/ns/ical/">`)
	// Home-set collection itself (not a calendar).
	buf.WriteString(`<D:response><D:href>/123456/calendars/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
	for _, c := range cals {
		buf.WriteString(`<D:response>`)
		buf.WriteString(`<D:href>` + xmlEscape(c.Path) + `</D:href>`)
		buf.WriteString(`<D:propstat><D:prop>`)
		buf.WriteString(`<D:resourcetype><D:collection/><C:calendar/></D:resourcetype>`)
		buf.WriteString(`<D:displayname>` + xmlEscape(c.Name) + `</D:displayname>`)
		if c.Description != "" {
			buf.WriteString(`<C:calendar-description>` + xmlEscape(c.Description) + `</C:calendar-description>`)
		}
		if c.Color != "" {
			buf.WriteString(`<A:calendar-color>` + xmlEscape(c.Color) + `</A:calendar-color>`)
		}
		if len(c.SupportedComponentSet) > 0 {
			buf.WriteString(`<C:supported-calendar-component-set>`)
			for _, comp := range c.SupportedComponentSet {
				buf.WriteString(`<C:comp name="` + xmlEscape(comp) + `"/>`)
			}
			buf.WriteString(`</C:supported-calendar-component-set>`)
		}
		buf.WriteString(`</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>`)
		buf.WriteString(`</D:response>`)
	}
	buf.WriteString(`</D:multistatus>`)

	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = w.Write(buf.Bytes())
}

func (p *mockCalDAVPod) handleReport(w http.ResponseWriter, r *http.Request) {
	bodyBytes, _ := io.ReadAll(r.Body)
	bodyStr := string(bodyBytes)

	calPrefix := strings.TrimRight(r.URL.Path, "/") + "/"

	p.mu.RLock()
	defer p.mu.RUnlock()

	var buf bytes.Buffer
	buf.WriteString(`<?xml version="1.0" encoding="utf-8"?>`)
	buf.WriteString(`<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">`)
	for objPath, ics := range p.objects {
		if !strings.HasPrefix(objPath, calPrefix) {
			continue
		}
		// If the REPORT contains a UID text-match filter, honor it simply.
		if strings.Contains(bodyStr, `name="UID"`) && strings.Contains(bodyStr, "text-match") {
			uidNeedle := extractXMLTagValue(bodyStr, "text-match")
			if uidNeedle != "" && !strings.Contains(ics, "UID:"+uidNeedle) {
				continue
			}
		}
		etag := p.etags[objPath]
		buf.WriteString(`<D:response>`)
		buf.WriteString(`<D:href>` + xmlEscape(objPath) + `</D:href>`)
		buf.WriteString(`<D:propstat><D:prop>`)
		buf.WriteString(`<D:getetag>` + xmlEscape(etag) + `</D:getetag>`)
		buf.WriteString(`<C:calendar-data>` + xmlEscape(ics) + `</C:calendar-data>`)
		buf.WriteString(`</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>`)
		buf.WriteString(`</D:response>`)
	}
	buf.WriteString(`</D:multistatus>`)

	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = w.Write(buf.Bytes())
}

func (p *mockCalDAVPod) handleGet(w http.ResponseWriter, r *http.Request) {
	p.mu.RLock()
	ics, ok := p.objects[r.URL.Path]
	etag := p.etags[r.URL.Path]
	p.mu.RUnlock()

	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "text/calendar; charset=utf-8")
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, ics)
}

func (p *mockCalDAVPod) handlePut(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	p.mu.Lock()
	_, existed := p.objects[r.URL.Path]
	p.objects[r.URL.Path] = string(body)
	etag := fmt.Sprintf(`"etag-put-%d"`, len(body))
	p.etags[r.URL.Path] = etag
	p.mu.Unlock()

	w.Header().Set("ETag", etag)
	if existed {
		w.WriteHeader(http.StatusNoContent)
	} else {
		w.WriteHeader(http.StatusCreated)
	}
}

func (p *mockCalDAVPod) handleDelete(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	_, existed := p.objects[r.URL.Path]
	delete(p.objects, r.URL.Path)
	delete(p.etags, r.URL.Path)
	p.mu.Unlock()

	if !existed {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type mockDiscoveryServer struct {
	mu           sync.RWMutex
	podURL       string
	expectUser   string
	expectPass   string
	propfindHits atomic.Int32
	authFailure  atomic.Bool
}

func (d *mockDiscoveryServer) setPodURL(u string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.podURL = u
}

func (d *mockDiscoveryServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	u, pass, ok := r.BasicAuth()
	if !ok || u != d.expectUser || pass != d.expectPass {
		d.authFailure.Store(true)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	d.propfindHits.Add(1)
	d.mu.RLock()
	podURL := d.podURL
	d.mu.RUnlock()

	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)

	if strings.Contains(r.URL.Path, "principal") {
		homeSet := strings.TrimRight(podURL, "/") + "/123456/calendars/"
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav">
  <D:response>
    <D:href>/123456/principal/</D:href>
    <D:propstat>
      <D:prop>
        <C:calendar-home-set>
          <D:href>%s</D:href>
        </C:calendar-home-set>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`, xmlEscape(homeSet))
		return
	}

	_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/</D:href>
    <D:propstat>
      <D:prop>
        <D:current-user-principal>
          <D:href>/123456/principal/</D:href>
        </D:current-user-principal>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func extractXMLTagValue(xmlStr, localName string) string {
	dec := xml.NewDecoder(strings.NewReader(xmlStr))
	for {
		tok, err := dec.Token()
		if err != nil {
			return ""
		}
		if se, ok := tok.(xml.StartElement); ok && strings.EqualFold(se.Name.Local, localName) {
			var v string
			if err := dec.DecodeElement(&v, &se); err == nil {
				return strings.TrimSpace(v)
			}
		}
	}
}

func newTestHarness(t *testing.T, readOnly bool) (*Service, *mockDiscoveryServer, *mockCalDAVPod, *httptest.Server) {
	t.Helper()
	const user = "alice@icloud.com"
	const pass = "abcd-efgh-ijkl-mnop"

	pod := newMockCalDAVPod(user, pass)
	podSrv := httptest.NewServer(pod)
	t.Cleanup(podSrv.Close)

	disc := &mockDiscoveryServer{
		podURL:     podSrv.URL,
		expectUser: user,
		expectPass: pass,
	}
	discSrv := httptest.NewServer(disc)
	t.Cleanup(discSrv.Close)

	cfg := config.Config{
		Email:       user,
		AppPassword: pass,
		CalDAVURL:   discSrv.URL,
		OpTimeout:   5 * time.Second,
		ReadOnly:    readOnly,
	}

	svc := NewService(cfg)
	return svc, disc, pod, podSrv
}

func TestPodDiscoveryCachingAndRediscovery(t *testing.T) {
	svc, disc, pod1, podSrv1 := newTestHarness(t, false)
	ctx := context.Background()

	if svc.PodHost() != "" {
		t.Fatalf("expected empty PodHost before lazy discovery, got %q", svc.PodHost())
	}

	cals, err := svc.ListCalendars(ctx)
	if err != nil {
		t.Fatalf("ListCalendars() error: %v", err)
	}
	if len(cals) != 2 {
		t.Fatalf("len(cals) = %d, want 2 (got %+v)", len(cals), cals)
	}

	u1, _ := url.Parse(podSrv1.URL)
	if svc.PodHost() != u1.Host {
		t.Errorf("PodHost() = %q, want %q", svc.PodHost(), u1.Host)
	}
	if disc.authFailure.Load() || pod1.authFailure.Load() {
		t.Fatal("Basic Auth failed on discovery or pod host")
	}

	firstDiscoveryHits := disc.propfindHits.Load()
	if firstDiscoveryHits != 2 {
		t.Errorf("initial discovery PROPFIND hits = %d, want 2 (principal + home-set)", firstDiscoveryHits)
	}

	// Second call must reuse cached pod session without hitting discovery again.
	if _, err := svc.ListCalendars(ctx); err != nil {
		t.Fatalf("second ListCalendars() error: %v", err)
	}
	if disc.propfindHits.Load() != firstDiscoveryHits {
		t.Errorf("discovery hits increased from %d to %d; session was not cached", firstDiscoveryHits, disc.propfindHits.Load())
	}

	// Simulate pod migration: pod1 returns 503 and discovery now points to pod2.
	pod2 := newMockCalDAVPod("alice@icloud.com", "abcd-efgh-ijkl-mnop")
	podSrv2 := httptest.NewServer(pod2)
	t.Cleanup(podSrv2.Close)

	disc.setPodURL(podSrv2.URL)
	pod1.setFailNext(http.StatusServiceUnavailable)

	calsAfterRetry, err := svc.ListCalendars(ctx)
	if err != nil {
		t.Fatalf("ListCalendars() after pod error should recover via rediscovery, got error: %v", err)
	}
	if len(calsAfterRetry) != 2 {
		t.Fatalf("len(calsAfterRetry) = %d, want 2", len(calsAfterRetry))
	}

	u2, _ := url.Parse(podSrv2.URL)
	if svc.PodHost() != u2.Host {
		t.Errorf("PodHost() after rediscovery = %q, want %q", svc.PodHost(), u2.Host)
	}
	if disc.propfindHits.Load() != firstDiscoveryHits+2 {
		t.Errorf("expected rediscovery to add 2 PROPFIND hits; got %d total", disc.propfindHits.Load())
	}
	if pod2.reqCount.Load() == 0 {
		t.Errorf("expected pod2 to receive requests after rediscovery")
	}
}

func TestListCalendarsFiltersNonEventCollections(t *testing.T) {
	svc, _, _, _ := newTestHarness(t, false)

	cals, err := svc.ListCalendars(context.Background())
	if err != nil {
		t.Fatalf("ListCalendars() error: %v", err)
	}

	if len(cals) != 2 {
		t.Fatalf("expected 2 VEVENT calendars, got %d: %+v", len(cals), cals)
	}
	if cals[0].Name != "Home" || cals[0].Path != "/123456/calendars/home/" {
		t.Errorf("cals[0] = %+v, want Home", cals[0])
	}
	if cals[1].Name != "Work" || cals[1].Path != "/123456/calendars/work/" {
		t.Errorf("cals[1] = %+v, want Work", cals[1])
	}
	for _, c := range cals {
		for _, forbidden := range []string{"/inbox/", "/outbox/", "/notification/", "/reminders/"} {
			if strings.Contains(c.Path, forbidden) {
				t.Errorf("calendar %q should have been filtered out", c.Path)
			}
		}
	}
}

func TestListEventsRRuleExpansionExdateTZIDAndOverrides(t *testing.T) {
	svc, _, pod, _ := newTestHarness(t, false)

	// Weekly standup in America/New_York every Monday 09:00-09:45 starting 2026-01-05.
	// - EXDATE skips Monday 2026-06-08.
	// - RECURRENCE-ID overrides Monday 2026-06-15 to Tuesday 2026-06-16 11:00-11:45 with a new summary.
	weeklyICS := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//Test//EN",
		"BEGIN:VEVENT",
		"UID:weekly-standup",
		"DTSTAMP:20260101T000000Z",
		"DTSTART;TZID=America/New_York:20260105T090000",
		"DTEND;TZID=America/New_York:20260105T094500",
		"RRULE:FREQ=WEEKLY;BYDAY=MO",
		"EXDATE;TZID=America/New_York:20260608T090000",
		"SUMMARY:Engineering Standup",
		"LOCATION:Zoom Room A",
		"DESCRIPTION:Weekly sync on platform roadmap",
		"ATTENDEE;CN=Bob Engineer:mailto:bob@example.com",
		"END:VEVENT",
		"BEGIN:VEVENT",
		"UID:weekly-standup",
		"RECURRENCE-ID;TZID=America/New_York:20260615T090000",
		"DTSTAMP:20260601T000000Z",
		"DTSTART;TZID=America/New_York:20260616T110000",
		"DTEND;TZID=America/New_York:20260616T114500",
		"SUMMARY:Engineering Standup (Moved to Tue)",
		"LOCATION:Zoom Room B",
		"END:VEVENT",
		"END:VCALENDAR",
		"",
	}, "\r\n")

	// Monthly billing review on the 15th of each month at 14:00-15:00 UTC.
	monthlyICS := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//Test//EN",
		"BEGIN:VEVENT",
		"UID:monthly-billing",
		"DTSTAMP:20260101T000000Z",
		"DTSTART:20260115T140000Z",
		"DTEND:20260115T150000Z",
		"RRULE:FREQ=MONTHLY;BYMONTHDAY=15",
		"SUMMARY:Monthly Billing Review",
		"DESCRIPTION:Finance check-in",
		"END:VEVENT",
		"END:VCALENDAR",
		"",
	}, "\r\n")

	// Exotic unparseable RRULE: must fall back gracefully without failing ListEvents.
	exoticICS := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//Test//EN",
		"BEGIN:VEVENT",
		"UID:exotic-rule",
		"DTSTAMP:20260101T000000Z",
		"DTSTART:20260620T100000Z",
		"DTEND:20260620T110000Z",
		"RRULE:FREQ=BOGUS_EXOTIC_FREQ",
		"SUMMARY:Exotic Recurrence Fallback",
		"END:VEVENT",
		"END:VCALENDAR",
		"",
	}, "\r\n")

	pod.setObject("/123456/calendars/work/weekly.ics", weeklyICS)
	pod.setObject("/123456/calendars/work/monthly.ics", monthlyICS)
	pod.setObject("/123456/calendars/work/exotic.ics", exoticICS)

	events, err := svc.ListEvents(context.Background(), ListEventsRequest{
		CalendarPath: "/123456/calendars/work/",
		Start:        "2026-06-01T00:00:00Z",
		End:          "2026-06-25T00:00:00Z",
	})
	if err != nil {
		t.Fatalf("ListEvents() error: %v", err)
	}

	// Expected occurrences in [2026-06-01, 2026-06-25):
	// 1) 2026-06-01 09:00-04:00 -> 09:45-04:00 (Standup)
	//    (2026-06-08 skipped by EXDATE!)
	// 2) 2026-06-15 14:00Z -> 15:00Z (Monthly Billing Review)
	// 3) 2026-06-16 11:00-04:00 -> 11:45-04:00 (Standup override)
	// 4) 2026-06-20 10:00Z -> 11:00Z (Exotic fallback)
	// 5) 2026-06-22 09:00-04:00 -> 09:45-04:00 (Standup)
	if len(events) != 5 {
		t.Fatalf("expected 5 expanded events, got %d: %+v", len(events), events)
	}

	wantStarts := []string{
		"2026-06-01T09:00:00-04:00",
		"2026-06-15T14:00:00Z",
		"2026-06-16T11:00:00-04:00",
		"2026-06-20T10:00:00Z",
		"2026-06-22T09:00:00-04:00",
	}
	wantEnds := []string{
		"2026-06-01T09:45:00-04:00",
		"2026-06-15T15:00:00Z",
		"2026-06-16T11:45:00-04:00",
		"2026-06-20T11:00:00Z",
		"2026-06-22T09:45:00-04:00",
	}
	for i := range wantStarts {
		if events[i].Start != wantStarts[i] || events[i].End != wantEnds[i] {
			t.Errorf("events[%d] = (%s .. %s), want (%s .. %s) [summary=%q]",
				i, events[i].Start, events[i].End, wantStarts[i], wantEnds[i], events[i].Summary)
		}
		if !events[i].IsRecurring {
			t.Errorf("events[%d] (%q) expected IsRecurring=true", i, events[i].Summary)
		}
		if events[i].RRule == "" {
			t.Errorf("events[%d] (%q) expected non-empty RRule", i, events[i].Summary)
		}
	}
	if events[2].Summary != "Engineering Standup (Moved to Tue)" {
		t.Errorf("events[2].Summary = %q, want override summary", events[2].Summary)
	}

	// Verify case-insensitive Query filtering across attendee / description.
	filteredByAttendee, err := svc.ListEvents(context.Background(), ListEventsRequest{
		CalendarPath: "/123456/calendars/work/",
		Start:        "2026-06-01T00:00:00Z",
		End:          "2026-06-25T00:00:00Z",
		Query:        "BOB@EXAMPLE.COM",
	})
	if err != nil {
		t.Fatalf("ListEvents(query attendee) error: %v", err)
	}
	if len(filteredByAttendee) != 2 {
		t.Fatalf("expected 2 standup instances matching attendee query, got %d: %+v", len(filteredByAttendee), filteredByAttendee)
	}

	filteredByDesc, err := svc.ListEvents(context.Background(), ListEventsRequest{
		CalendarPath: "/123456/calendars/work/",
		Start:        "2026-06-01T00:00:00Z",
		End:          "2026-06-25T00:00:00Z",
		Query:        "finance check-in",
	})
	if err != nil {
		t.Fatalf("ListEvents(query description) error: %v", err)
	}
	if len(filteredByDesc) != 1 || filteredByDesc[0].UID != "monthly-billing" {
		t.Fatalf("expected monthly-billing match, got %+v", filteredByDesc)
	}
}

func TestCreateGetAndDeleteEventRoundTrip(t *testing.T) {
	svc, _, pod, _ := newTestHarness(t, false)
	ctx := context.Background()

	reminder := 15
	created, err := svc.CreateEvent(ctx, CreateEventRequest{
		CalendarPath:    "/123456/calendars/home/",
		Summary:         "Dentist Appointment",
		Start:           "2026-07-10T10:00:00-04:00",
		End:             "2026-07-10T11:00:00-04:00",
		Timezone:        "America/New_York",
		Location:        "123 Main St",
		Description:     "Routine checkup",
		URL:             "https://dentist.example.com/visit",
		Attendees:       []string{"Dr. Smith <drsmith@example.com>"},
		ReminderMinutes: &reminder,
	})
	if err != nil {
		t.Fatalf("CreateEvent() error: %v", err)
	}
	if created.UID == "" || !strings.HasSuffix(created.EventPath, created.UID+".ics") {
		t.Fatalf("unexpected EventPath/UID: path=%q uid=%q", created.EventPath, created.UID)
	}
	if created.Timezone != "America/New_York" {
		t.Errorf("Timezone = %q, want America/New_York", created.Timezone)
	}
	if len(created.Alarms) != 1 || created.Alarms[0] != "-PT15M" {
		t.Errorf("Alarms = %v, want [-PT15M]", created.Alarms)
	}

	// Verify raw stored .ics has required RFC 5545 headers and VALARM.
	rawICS, ok := pod.getObject(created.EventPath)
	if !ok {
		t.Fatalf("expected created event at %q in mock pod", created.EventPath)
	}
	for _, wantSubstr := range []string{"VERSION:2.0", "PRODID:-//icloud-mcp//EN", "BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT15M", "TZID=America/New_York"} {
		if !strings.Contains(rawICS, wantSubstr) {
			t.Errorf("stored .ics missing %q:\n%s", wantSubstr, rawICS)
		}
	}

	// GetEvent by EventPath.
	byPath, err := svc.GetEvent(ctx, GetEventRequest{EventPath: created.EventPath})
	if err != nil {
		t.Fatalf("GetEvent(EventPath) error: %v", err)
	}
	if byPath.Summary != "Dentist Appointment" || byPath.Location != "123 Main St" || byPath.URL != "https://dentist.example.com/visit" {
		t.Errorf("unexpected GetEvent(EventPath) result: %+v", byPath)
	}
	if len(byPath.Attendees) != 1 || byPath.Attendees[0].Email != "drsmith@example.com" || byPath.Attendees[0].Name != "Dr. Smith" {
		t.Errorf("unexpected attendees: %+v", byPath.Attendees)
	}

	// GetEvent by CalendarPath + UID.
	byUID, err := svc.GetEvent(ctx, GetEventRequest{
		CalendarPath: "/123456/calendars/home/",
		UID:          created.UID,
	})
	if err != nil {
		t.Fatalf("GetEvent(UID) error: %v", err)
	}
	if byUID.EventPath != created.EventPath || byUID.UID != created.UID {
		t.Errorf("GetEvent(UID) mismatch: got %+v", byUID)
	}

	// Create all-day event and verify VALUE=DATE.
	allDay, err := svc.CreateEvent(ctx, CreateEventRequest{
		CalendarPath: "/123456/calendars/home/",
		Summary:      "Company Holiday",
		Start:        "2026-07-04",
		End:          "2026-07-05",
		AllDay:       true,
	})
	if err != nil {
		t.Fatalf("CreateEvent(allDay) error: %v", err)
	}
	if !allDay.AllDay || allDay.Start != "2026-07-04" || allDay.End != "2026-07-05" {
		t.Errorf("unexpected all-day event: %+v", allDay)
	}
	allDayRaw, _ := pod.getObject(allDay.EventPath)
	if !strings.Contains(allDayRaw, "DTSTART;VALUE=DATE:20260704") {
		t.Errorf("expected VALUE=DATE on DTSTART, got:\n%s", allDayRaw)
	}

	// DeleteEvent and confirm removal.
	if err := svc.DeleteEvent(ctx, created.EventPath); err != nil {
		t.Fatalf("DeleteEvent() error: %v", err)
	}
	if _, err := svc.GetEvent(ctx, GetEventRequest{EventPath: created.EventPath}); err == nil {
		t.Fatal("expected GetEvent after DeleteEvent to fail")
	}
}

func TestNonDestructiveUpdateEventPreservesApplePropsAndSequence(t *testing.T) {
	svc, _, pod, _ := newTestHarness(t, false)
	ctx := context.Background()

	eventPath := "/123456/calendars/home/apple-event.ics"
	originalICS := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//Apple Inc.//macOS 15.0//EN",
		"BEGIN:VEVENT",
		"UID:apple-uid-42",
		"DTSTAMP:20260501T120000Z",
		"CREATED:20260501T120000Z",
		"LAST-MODIFIED:20260501T120000Z",
		"SEQUENCE:2",
		"DTSTART;TZID=America/Los_Angeles:20260801T140000",
		"DTEND;TZID=America/Los_Angeles:20260801T150000",
		"SUMMARY:Apple Park Visit",
		"LOCATION:One Apple Park Way, Cupertino, CA",
		`X-APPLE-STRUCTURED-LOCATION;VALUE=URI;X-ADDRESS="One Apple Park Way";X-TITLE="Apple Park":geo:37.334600,-122.009000`,
		"X-CUSTOM-PRESERVE:must-survive",
		"ATTENDEE;CN=Jane Doe;PARTSTAT=ACCEPTED:mailto:jane@example.com",
		"BEGIN:VALARM",
		"ACTION:DISPLAY",
		"DESCRIPTION:Reminder",
		"TRIGGER:-PT30M",
		"END:VALARM",
		"END:VEVENT",
		"END:VCALENDAR",
		"",
	}, "\r\n")
	pod.setObject(eventPath, originalICS)

	// Patch ONLY Summary: Attendees is nil (leave unchanged), ReminderMinutes is nil (leave unchanged).
	newSummary := "Apple Park Keynote Visit"
	updated, err := svc.UpdateEvent(ctx, UpdateEventRequest{
		EventPath: eventPath,
		Summary:   &newSummary,
	})
	if err != nil {
		t.Fatalf("UpdateEvent() error: %v", err)
	}
	if updated.Summary != newSummary {
		t.Errorf("Summary = %q, want %q", updated.Summary, newSummary)
	}
	if updated.Sequence != 3 {
		t.Errorf("Sequence = %d, want 3", updated.Sequence)
	}
	if updated.UID != "apple-uid-42" {
		t.Errorf("UID = %q, want apple-uid-42", updated.UID)
	}
	if len(updated.Attendees) != 1 || updated.Attendees[0].Email != "jane@example.com" {
		t.Errorf("expected nil Attendees slice to leave attendees unchanged, got %+v", updated.Attendees)
	}
	if len(updated.Alarms) != 1 || updated.Alarms[0] != "-PT30M" {
		t.Errorf("expected untouched VALARM, got %+v", updated.Alarms)
	}

	storedRaw, ok := pod.getObject(eventPath)
	if !ok {
		t.Fatal("updated event missing from pod")
	}
	cal, err := ical.NewDecoder(strings.NewReader(storedRaw)).Decode()
	if err != nil {
		t.Fatalf("decode updated .ics: %v", err)
	}
	comp := findMasterEventComponent(cal)
	if comp == nil {
		t.Fatal("missing VEVENT in updated .ics")
	}

	appleLoc := comp.Props.Get("X-APPLE-STRUCTURED-LOCATION")
	if appleLoc == nil || !strings.Contains(appleLoc.Value, "geo:37.334600,-122.009000") {
		t.Fatalf("X-APPLE-STRUCTURED-LOCATION was lost or mangled: %+v", appleLoc)
	}
	if gotTitle := appleLoc.Params.Get("X-TITLE"); gotTitle != "Apple Park" {
		t.Errorf("X-APPLE-STRUCTURED-LOCATION X-TITLE = %q, want Apple Park", gotTitle)
	}
	if custom := comp.Props.Get("X-CUSTOM-PRESERVE"); custom == nil || custom.Value != "must-survive" {
		t.Errorf("X-CUSTOM-PRESERVE was lost: %+v", custom)
	}
	if seq := comp.Props.Get(ical.PropSequence); seq == nil || seq.Value != "3" {
		t.Errorf("SEQUENCE = %+v, want 3", seq)
	}
	if lastMod := comp.Props.Get(ical.PropLastModified); lastMod == nil || lastMod.Value == "20260501T120000Z" {
		t.Errorf("LAST-MODIFIED was not updated: %+v", lastMod)
	}

	// Second update with non-nil empty Attendees slice clears attendees while still preserving X-* props.
	updated2, err := svc.UpdateEvent(ctx, UpdateEventRequest{
		EventPath: eventPath,
		Attendees: []string{},
	})
	if err != nil {
		t.Fatalf("UpdateEvent(clear attendees) error: %v", err)
	}
	if len(updated2.Attendees) != 0 {
		t.Errorf("expected non-nil empty Attendees slice to clear attendees, got %+v", updated2.Attendees)
	}
	if updated2.Sequence != 4 {
		t.Errorf("Sequence = %d, want 4", updated2.Sequence)
	}
	storedRaw2, _ := pod.getObject(eventPath)
	if !strings.Contains(storedRaw2, "X-APPLE-STRUCTURED-LOCATION") {
		t.Errorf("X-APPLE-STRUCTURED-LOCATION lost after second update:\n%s", storedRaw2)
	}
}

func TestReadOnlyModeBlocksWritesAllowsReads(t *testing.T) {
	svc, _, pod, _ := newTestHarness(t, true)
	ctx := context.Background()

	// Reads succeed.
	cals, err := svc.ListCalendars(ctx)
	if err != nil {
		t.Fatalf("ListCalendars in read-only mode failed: %v", err)
	}
	if len(cals) != 2 {
		t.Fatalf("expected 2 calendars, got %d", len(cals))
	}

	reqsBefore := pod.reqCount.Load()

	// All write methods return ErrReadOnly without contacting the server.
	if _, err := svc.CreateEvent(ctx, CreateEventRequest{
		CalendarPath: "/123456/calendars/home/",
		Summary:      "Blocked",
		Start:        "2026-08-01T10:00:00Z",
		End:          "2026-08-01T11:00:00Z",
	}); !errors.Is(err, ErrReadOnly) {
		t.Errorf("CreateEvent error = %v, want ErrReadOnly", err)
	}

	newTitle := "Blocked Edit"
	if _, err := svc.UpdateEvent(ctx, UpdateEventRequest{
		EventPath: "/123456/calendars/home/any.ics",
		Summary:   &newTitle,
	}); !errors.Is(err, ErrReadOnly) {
		t.Errorf("UpdateEvent error = %v, want ErrReadOnly", err)
	}

	if err := svc.DeleteEvent(ctx, "/123456/calendars/home/any.ics"); !errors.Is(err, ErrReadOnly) {
		t.Errorf("DeleteEvent error = %v, want ErrReadOnly", err)
	}

	if pod.reqCount.Load() != reqsBefore {
		t.Errorf("write operations should not hit pod server in read-only mode (before=%d, after=%d)", reqsBefore, pod.reqCount.Load())
	}
}
