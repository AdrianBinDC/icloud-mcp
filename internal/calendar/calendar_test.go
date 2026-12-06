package calendar

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
	"github.com/AdrianBinDC/icloud-mcp/internal/httpx"
	"github.com/emersion/go-ical"
)

type mockCalendarCollection struct {
	Path                  string
	Name                  string
	Description           string
	Color                 string
	ReadOnly              bool
	SupportedComponentSet []string
}

type mockFailure struct {
	status int
	body   string
}

type mockCalDAVPod struct {
	mu               sync.RWMutex
	calendars        []mockCalendarCollection
	objects          map[string]string // eventPath -> raw .ics
	etags            map[string]string
	etagSeq          int
	failNext         int            // HTTP status to return on next request (0 = normal)
	failNextBody     string         // optional response body for failNext
	failQueue        []mockFailure  // optional queued consecutive HTTP failures
	failPaths        map[string]int // path -> persistent HTTP failure status
	disableMove      bool           // when true, MOVE returns 405 Method Not Allowed
	enforceUniqueUID bool           // when true, PUT with a UID existing at another path returns 412 no-uid-conflict
	afterGetOnce     func(eventPath string)
	reqCount         atomic.Int32
	expectUser       string
	expectPass       string
	authFailure      atomic.Bool
}

func newMockCalDAVPod(user, pass string) *mockCalDAVPod {
	return &mockCalDAVPod{
		objects:    make(map[string]string),
		etags:      make(map[string]string),
		failPaths:  make(map[string]int),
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

func (p *mockCalDAVPod) nextETagLocked() string {
	p.etagSeq++
	return fmt.Sprintf(`"etag-%d"`, p.etagSeq)
}

func (p *mockCalDAVPod) setObject(eventPath, ics string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.objects[eventPath] = ics
	etag := p.nextETagLocked()
	p.etags[eventPath] = etag
	return etag
}

func (p *mockCalDAVPod) getObject(eventPath string) (string, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	v, ok := p.objects[eventPath]
	return v, ok
}

func (p *mockCalDAVPod) getETag(eventPath string) string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.etags[eventPath]
}

func (p *mockCalDAVPod) setFailNext(status int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failNext = status
	p.failNextBody = ""
}

func (p *mockCalDAVPod) setFailNextWithBody(status int, body string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failNext = status
	p.failNextBody = body
}

func (p *mockCalDAVPod) enqueueFail(status int, body string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failQueue = append(p.failQueue, mockFailure{status: status, body: body})
}

func (p *mockCalDAVPod) setDisableMove(disabled bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.disableMove = disabled
}

func (p *mockCalDAVPod) setEnforceUniqueUID(enforce bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.enforceUniqueUID = enforce
}

func (p *mockCalDAVPod) objectPathsWithPrefix(prefix string) []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var paths []string
	for k := range p.objects {
		if strings.HasPrefix(k, prefix) {
			paths = append(paths, k)
		}
	}
	return paths
}

func (p *mockCalDAVPod) setFailPath(path string, status int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if status == 0 {
		delete(p.failPaths, path)
		return
	}
	p.failPaths[path] = status
}

func (p *mockCalDAVPod) setAfterGetOnce(fn func(eventPath string)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.afterGetOnce = fn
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
	failBody := p.failNextBody
	p.failNext = 0
	p.failNextBody = ""
	if failStatus == 0 && len(p.failQueue) > 0 {
		nextFail := p.failQueue[0]
		p.failQueue = p.failQueue[1:]
		failStatus = nextFail.status
		failBody = nextFail.body
	}
	if failStatus == 0 {
		if st, found := p.failPaths[r.URL.Path]; found {
			failStatus = st
		} else if trimmed := strings.TrimRight(r.URL.Path, "/"); trimmed != r.URL.Path {
			if st, found := p.failPaths[trimmed]; found {
				failStatus = st
			}
		} else if st, found := p.failPaths[r.URL.Path+"/"]; found {
			failStatus = st
		}
	}
	p.mu.Unlock()
	if failStatus != 0 {
		if failBody != "" {
			trimmedBody := strings.ToLower(strings.TrimSpace(failBody))
			switch {
			case strings.HasPrefix(trimmedBody, "{"):
				w.Header().Set("Content-Type", "application/json")
			case strings.HasPrefix(trimmedBody, "<html") || strings.HasPrefix(trimmedBody, "<!doctype"):
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
			case strings.HasPrefix(trimmedBody, "<"):
				w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			default:
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			}
		}
		w.WriteHeader(failStatus)
		if failBody != "" {
			_, _ = io.WriteString(w, failBody)
		}
		return
	}

	switch r.Method {
	case "PROPFIND":
		p.handlePropfind(w, r)
	case "REPORT":
		p.handleReport(w, r)
	case "MOVE":
		p.handleMove(w, r)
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
		if c.ReadOnly {
			buf.WriteString(`<D:current-user-privilege-set><D:privilege><D:read/></D:privilege></D:current-user-privilege-set>`)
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
	p.mu.Lock()
	ics, ok := p.objects[r.URL.Path]
	etag := p.etags[r.URL.Path]
	var hook func(string)
	if ok && p.afterGetOnce != nil {
		hook = p.afterGetOnce
		p.afterGetOnce = nil
	}
	p.mu.Unlock()

	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if hook != nil {
		hook(r.URL.Path)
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

	ifNoneMatch := strings.TrimSpace(r.Header.Get("If-None-Match"))
	ifMatch := strings.TrimSpace(r.Header.Get("If-Match"))

	p.mu.Lock()
	_, existed := p.objects[r.URL.Path]
	currentETag := p.etags[r.URL.Path]

	if ifNoneMatch != "" {
		if ifNoneMatch == "*" && existed {
			p.mu.Unlock()
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		if existed && etagsEqual(ifNoneMatch, currentETag) {
			p.mu.Unlock()
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
	}
	if ifMatch != "" {
		if !existed || (ifMatch != "*" && !etagsEqual(ifMatch, currentETag)) {
			p.mu.Unlock()
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
	}
	if p.enforceUniqueUID {
		if newUID := extractICSUID(string(body)); newUID != "" {
			for otherPath, otherICS := range p.objects {
				if otherPath == r.URL.Path {
					continue
				}
				if extractICSUID(otherICS) == newUID {
					p.mu.Unlock()
					w.Header().Set("Content-Type", "application/xml; charset=utf-8")
					w.WriteHeader(http.StatusPreconditionFailed)
					_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8"?><D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:no-uid-conflict><D:href>%s</D:href></C:no-uid-conflict></D:error>`, xmlEscape(otherPath))
					return
				}
			}
		}
	}

	p.objects[r.URL.Path] = string(body)
	etag := p.nextETagLocked()
	p.etags[r.URL.Path] = etag
	p.mu.Unlock()

	w.Header().Set("ETag", etag)
	if existed {
		w.WriteHeader(http.StatusNoContent)
	} else {
		w.WriteHeader(http.StatusCreated)
	}
}

func (p *mockCalDAVPod) handleMove(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	if p.disableMove {
		p.mu.Unlock()
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	destHeader := strings.TrimSpace(r.Header.Get("Destination"))
	destURL, err := url.Parse(destHeader)
	if err != nil || destURL.Path == "" {
		p.mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	destPath := destURL.Path

	ics, existed := p.objects[r.URL.Path]
	currentETag := p.etags[r.URL.Path]
	if !existed {
		p.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		return
	}

	ifMatch := strings.TrimSpace(r.Header.Get("If-Match"))
	if ifMatch != "" && ifMatch != "*" && !etagsEqual(ifMatch, currentETag) {
		p.mu.Unlock()
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}

	_, destExisted := p.objects[destPath]
	overwrite := strings.TrimSpace(r.Header.Get("Overwrite"))
	if strings.EqualFold(overwrite, "F") && destExisted {
		p.mu.Unlock()
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}

	delete(p.objects, r.URL.Path)
	delete(p.etags, r.URL.Path)
	p.objects[destPath] = ics
	etag := p.nextETagLocked()
	p.etags[destPath] = etag
	p.mu.Unlock()

	w.Header().Set("ETag", etag)
	if destExisted {
		w.WriteHeader(http.StatusNoContent)
	} else {
		w.WriteHeader(http.StatusCreated)
	}
}

func (p *mockCalDAVPod) handleDelete(w http.ResponseWriter, r *http.Request) {
	ifMatch := strings.TrimSpace(r.Header.Get("If-Match"))

	p.mu.Lock()
	normReqPath := strings.TrimRight(r.URL.Path, "/")
	for i, cal := range p.calendars {
		if strings.TrimRight(cal.Path, "/") == normReqPath {
			p.calendars = append(p.calendars[:i], p.calendars[i+1:]...)
			prefix := normReqPath + "/"
			for objPath := range p.objects {
				if strings.HasPrefix(objPath, prefix) {
					delete(p.objects, objPath)
					delete(p.etags, objPath)
				}
			}
			p.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}

	_, existed := p.objects[r.URL.Path]
	currentETag := p.etags[r.URL.Path]
	if existed && ifMatch != "" && ifMatch != "*" && !etagsEqual(ifMatch, currentETag) {
		p.mu.Unlock()
		w.WriteHeader(http.StatusPreconditionFailed)
		return
	}
	delete(p.objects, r.URL.Path)
	delete(p.etags, r.URL.Path)
	p.mu.Unlock()

	if !existed {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func extractICSUID(rawICS string) string {
	if cal, err := ical.NewDecoder(strings.NewReader(rawICS)).Decode(); err == nil {
		if comp := findMasterEventComponent(cal); comp != nil {
			if uid := strings.TrimSpace(propTextValue(comp, ical.PropUID)); uid != "" {
				return uid
			}
		}
	}
	for _, line := range strings.Split(strings.ReplaceAll(rawICS, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, "UID:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "UID:"))
		}
	}
	return ""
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

func newTestHarness(t *testing.T, readOnly bool, opts ...ServiceOption) (*Service, *mockDiscoveryServer, *mockCalDAVPod, *httptest.Server) {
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

	allOpts := append([]ServiceOption{WithRetryBackoff(0)}, opts...)
	svc := NewService(cfg, allOpts...)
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

	listRes, err := svc.ListEvents(context.Background(), ListEventsRequest{
		CalendarPath: "/123456/calendars/work/",
		Start:        "2026-06-01T00:00:00Z",
		End:          "2026-06-25T00:00:00Z",
	})
	if err != nil {
		t.Fatalf("ListEvents() error: %v", err)
	}
	events := listRes.Events

	// Expected occurrences in [2026-06-01, 2026-06-25):
	// 1) 2026-06-01 09:00-04:00 -> 09:45-04:00 (Standup)
	//    (2026-06-08 skipped by EXDATE!)
	// 2) 2026-06-15 14:00Z -> 15:00Z (Monthly Billing Review)
	// 3) 2026-06-16 11:00-04:00 -> 11:45-04:00 (Standup override)
	// 4) 2026-06-20 10:00Z -> 11:00Z (Exotic fallback)
	// 5) 2026-06-22 09:00-04:00 -> 09:45-04:00 (Standup)
	if len(events) != 5 || listRes.Count != 5 || listRes.TotalMatched != 5 || listRes.HasMore {
		t.Fatalf("expected 5 expanded events (no truncation), got result=%+v", listRes)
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
	if !events[2].IsOverride || events[2].RecurrenceID != "2026-06-15T09:00:00-04:00" {
		t.Errorf("events[2] override metadata mismatch: is_override=%v recurrence_id=%q", events[2].IsOverride, events[2].RecurrenceID)
	}

	// Verify case-insensitive Query filtering across attendee / description.
	filteredByAttendeeRes, err := svc.ListEvents(context.Background(), ListEventsRequest{
		CalendarPath: "/123456/calendars/work/",
		Start:        "2026-06-01T00:00:00Z",
		End:          "2026-06-25T00:00:00Z",
		Query:        "BOB@EXAMPLE.COM",
	})
	if err != nil {
		t.Fatalf("ListEvents(query attendee) error: %v", err)
	}
	filteredByAttendee := filteredByAttendeeRes.Events
	if len(filteredByAttendee) != 2 {
		t.Fatalf("expected 2 standup instances matching attendee query, got %d: %+v", len(filteredByAttendee), filteredByAttendee)
	}

	filteredByDescRes, err := svc.ListEvents(context.Background(), ListEventsRequest{
		CalendarPath: "/123456/calendars/work/",
		Start:        "2026-06-01T00:00:00Z",
		End:          "2026-06-25T00:00:00Z",
		Query:        "finance check-in",
	})
	if err != nil {
		t.Fatalf("ListEvents(query description) error: %v", err)
	}
	filteredByDesc := filteredByDescRes.Events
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
	delRes, err := svc.DeleteEvent(ctx, DeleteEventRequest{EventPath: created.EventPath})
	if err != nil {
		t.Fatalf("DeleteEvent() error: %v", err)
	}
	if !delRes.Deleted || delRes.Action != "delete_event" || delRes.IsRecurring {
		t.Errorf("unexpected DeleteEvent result: %+v", delRes)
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

	eventPath := "/123456/calendars/home/readonly-event.ics"
	pod.setObject(eventPath, simpleTimedEventICS(
		"readonly-uid",
		"Read-Only Check",
		"20260801T100000Z",
		"20260801T110000Z",
	))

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
		EventPath: eventPath,
		Summary:   &newTitle,
	}); !errors.Is(err, ErrReadOnly) {
		t.Errorf("UpdateEvent error = %v, want ErrReadOnly", err)
	}

	if _, err := svc.DeleteEvent(ctx, DeleteEventRequest{
		EventPath: eventPath,
	}); !errors.Is(err, ErrReadOnly) {
		t.Errorf("DeleteEvent error = %v, want ErrReadOnly", err)
	}

	if _, err := svc.MoveEvent(ctx, MoveEventRequest{
		EventPath:               eventPath,
		DestinationCalendarPath: "/123456/calendars/work/",
	}); !errors.Is(err, ErrReadOnly) {
		t.Errorf("MoveEvent error = %v, want ErrReadOnly", err)
	}

	if _, err := svc.RespondEvent(ctx, RespondEventRequest{
		EventPath: eventPath,
		Response:  "accepted",
	}); !errors.Is(err, ErrReadOnly) {
		t.Errorf("RespondEvent error = %v, want ErrReadOnly", err)
	}

	if pod.reqCount.Load() != reqsBefore {
		t.Errorf("write operations should not hit pod server in read-only mode (before=%d, after=%d)", reqsBefore, pod.reqCount.Load())
	}

	// DeleteEvent with DryRun=true IS allowed in read-only mode and must not delete the event.
	dryRes, err := svc.DeleteEvent(ctx, DeleteEventRequest{
		EventPath: eventPath,
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("DeleteEvent(DryRun=true) in read-only mode failed: %v", err)
	}
	if !dryRes.DryRun || dryRes.Deleted || dryRes.Action != "delete_event" || dryRes.EventPath != eventPath {
		t.Errorf("unexpected DryRun result: %+v", dryRes)
	}
	if _, ok := pod.getObject(eventPath); !ok {
		t.Fatal("DryRun delete must not remove event from pod")
	}
}

func strPtr(s string) *string { return &s }

func intPtr(v int) *int { return &v }

func simpleTimedEventICS(uid, summary, dtstart, dtend string) string {
	return strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//Test//EN",
		"BEGIN:VEVENT",
		"UID:" + uid,
		"DTSTAMP:20260101T000000Z",
		"DTSTART:" + dtstart,
		"DTEND:" + dtend,
		"SUMMARY:" + summary,
		"END:VEVENT",
		"END:VCALENDAR",
		"",
	}, "\r\n")
}

func countVEvents(t *testing.T, rawICS string) []*ical.Component {
	t.Helper()
	cal, err := ical.NewDecoder(strings.NewReader(rawICS)).Decode()
	if err != nil {
		t.Fatalf("decode .ics: %v", err)
	}
	var out []*ical.Component
	for _, child := range cal.Children {
		if child.Name == ical.CompEvent {
			out = append(out, child)
		}
	}
	return out
}

func TestListEventsDateOnlyInclusiveEndAndTimezone(t *testing.T) {
	svc, _, pod, _ := newTestHarness(t, false)
	ctx := context.Background()

	// early-utc: 2026-07-10 01:00-02:00 UTC (2026-07-09 21:00-22:00 America/New_York)
	pod.setObject("/123456/calendars/home/early.ics", simpleTimedEventICS(
		"early-utc", "Early UTC Event", "20260710T010000Z", "20260710T020000Z",
	))
	// midday: 2026-07-10 15:00-16:00 UTC (2026-07-10 11:00-12:00 America/New_York)
	pod.setObject("/123456/calendars/home/midday.ics", simpleTimedEventICS(
		"midday", "Midday Event", "20260710T150000Z", "20260710T160000Z",
	))
	// late-ny: 2026-07-11 01:00-02:00 UTC (2026-07-10 21:00-22:00 America/New_York)
	pod.setObject("/123456/calendars/home/late-ny.ics", simpleTimedEventICS(
		"late-ny", "Late NY Evening Event", "20260711T010000Z", "20260711T020000Z",
	))

	// UTC date-only start=end="2026-07-10" includes [2026-07-10T00:00Z, 2026-07-11T00:00Z).
	utcRes, err := svc.ListEvents(ctx, ListEventsRequest{
		CalendarPath: "/123456/calendars/home/",
		Start:        "2026-07-10",
		End:          "2026-07-10",
	})
	if err != nil {
		t.Fatalf("ListEvents(UTC date-only) error: %v", err)
	}
	if len(utcRes.Events) != 2 || utcRes.Events[0].UID != "early-utc" || utcRes.Events[1].UID != "midday" {
		t.Fatalf("UTC date-only events = %+v, want [early-utc, midday]", utcRes.Events)
	}

	// America/New_York (EDT = UTC-4) shifts July 10 to [2026-07-10T04:00Z, 2026-07-11T04:00Z).
	nyRes, err := svc.ListEvents(ctx, ListEventsRequest{
		CalendarPath: "/123456/calendars/home/",
		Start:        "2026-07-10",
		End:          "2026-07-10",
		Timezone:     "America/New_York",
	})
	if err != nil {
		t.Fatalf("ListEvents(America/New_York date-only) error: %v", err)
	}
	if len(nyRes.Events) != 2 || nyRes.Events[0].UID != "midday" || nyRes.Events[1].UID != "late-ny" {
		t.Fatalf("America/New_York date-only events = %+v, want [midday, late-ny]", nyRes.Events)
	}
}

func TestListEventsMultiCalendarPartialFailureAndLimit(t *testing.T) {
	svc, _, pod, _ := newTestHarness(t, false)
	ctx := context.Background()

	pod.setObject("/123456/calendars/home/e1.ics", simpleTimedEventICS(
		"evt-1", "Morning Coffee", "20260712T090000Z", "20260712T093000Z",
	))
	pod.setObject("/123456/calendars/home/e2.ics", simpleTimedEventICS(
		"evt-2", "Lunch", "20260712T120000Z", "20260712T130000Z",
	))
	pod.setObject("/123456/calendars/home/e3.ics", simpleTimedEventICS(
		"evt-3", "Dinner", "20260712T180000Z", "20260712T190000Z",
	))
	pod.setObject("/123456/calendars/work/w1.ics", simpleTimedEventICS(
		"work-1", "Work Sync", "20260712T100000Z", "20260712T110000Z",
	))

	// Fail only the Work calendar during multi-calendar query.
	pod.setFailPath("/123456/calendars/work/", http.StatusForbidden)

	res, err := svc.ListEvents(ctx, ListEventsRequest{
		Start: "2026-07-12",
		End:   "2026-07-12",
		Limit: 2,
	})
	if err != nil {
		t.Fatalf("ListEvents(all calendars with 1 failing) error: %v", err)
	}

	if res.Count != 2 || len(res.Events) != 2 {
		t.Fatalf("Count/len(Events) = %d/%d, want 2", res.Count, len(res.Events))
	}
	if res.TotalMatched != 3 {
		t.Errorf("TotalMatched = %d, want 3", res.TotalMatched)
	}
	if !res.HasMore {
		t.Errorf("HasMore = false, want true")
	}
	if res.Events[0].UID != "evt-1" || res.Events[1].UID != "evt-2" {
		t.Errorf("unexpected truncated events order: %+v", res.Events)
	}
	for i, ev := range res.Events {
		if ev.CalendarName != "Home" || ev.CalendarPath != "/123456/calendars/home/" {
			t.Errorf("Events[%d] calendar metadata = (%q, %q), want (Home, /123456/calendars/home/)", i, ev.CalendarName, ev.CalendarPath)
		}
	}

	if len(res.Warnings) != 1 {
		t.Fatalf("len(Warnings) = %d, want 1 (%+v)", len(res.Warnings), res.Warnings)
	}
	if res.Warnings[0].CalendarPath != "/123456/calendars/work/" || res.Warnings[0].CalendarName != "Work" || res.Warnings[0].Error == "" {
		t.Errorf("unexpected warning: %+v", res.Warnings[0])
	}

	// Explicit query against the failing calendar must still return an error.
	if _, err := svc.ListEvents(ctx, ListEventsRequest{
		CalendarPath: "/123456/calendars/work/",
		Start:        "2026-07-12",
		End:          "2026-07-12",
	}); err == nil {
		t.Error("expected explicit query against failing calendar to return error")
	}
}

func TestUpdateAllDayStartOnlyPreservesDurationAndLocationClearsApplePin(t *testing.T) {
	svc, _, pod, _ := newTestHarness(t, false)
	ctx := context.Background()

	eventPath := "/123456/calendars/home/retreat.ics"
	originalICS := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//Apple Inc.//macOS 15.0//EN",
		"BEGIN:VEVENT",
		"UID:retreat-3day",
		"DTSTAMP:20260501T120000Z",
		"DTSTART;VALUE=DATE:20260710",
		"DTEND;VALUE=DATE:20260713",
		"SUMMARY:Summer Retreat",
		"LOCATION:Old Mountain Lodge",
		`X-APPLE-STRUCTURED-LOCATION;VALUE=URI;X-ADDRESS="Old Mountain Lodge";X-TITLE="Old Mountain Lodge":geo:39.096800,-120.032400`,
		"END:VEVENT",
		"END:VCALENDAR",
		"",
	}, "\r\n")
	pod.setObject(eventPath, originalICS)

	// Move Start forward past the old End (2026-07-13): must preserve 3-day span without error.
	movedFwd, err := svc.UpdateEvent(ctx, UpdateEventRequest{
		EventPath: eventPath,
		Start:     strPtr("2026-07-20"),
	})
	if err != nil {
		t.Fatalf("UpdateEvent(move all-day forward) error: %v", err)
	}
	if !movedFwd.AllDay || movedFwd.Start != "2026-07-20" || movedFwd.End != "2026-07-23" {
		t.Fatalf("forward move = (allDay=%v %s..%s), want (true 2026-07-20..2026-07-23)", movedFwd.AllDay, movedFwd.Start, movedFwd.End)
	}

	// Move Start backward: must still preserve 3-day span.
	movedBack, err := svc.UpdateEvent(ctx, UpdateEventRequest{
		EventPath: eventPath,
		Start:     strPtr("2026-07-01"),
	})
	if err != nil {
		t.Fatalf("UpdateEvent(move all-day backward) error: %v", err)
	}
	if !movedBack.AllDay || movedBack.Start != "2026-07-01" || movedBack.End != "2026-07-04" {
		t.Fatalf("backward move = (allDay=%v %s..%s), want (true 2026-07-01..2026-07-04)", movedBack.AllDay, movedBack.Start, movedBack.End)
	}

	// Updating Summary alone must preserve X-APPLE-STRUCTURED-LOCATION.
	renamed, err := svc.UpdateEvent(ctx, UpdateEventRequest{
		EventPath: eventPath,
		Summary:   strPtr("Autumn Retreat"),
	})
	if err != nil {
		t.Fatalf("UpdateEvent(summary only) error: %v", err)
	}
	if renamed.Summary != "Autumn Retreat" || renamed.Start != "2026-07-01" || renamed.End != "2026-07-04" {
		t.Errorf("unexpected renamed event: %+v", renamed)
	}
	rawAfterSummary, _ := pod.getObject(eventPath)
	if !strings.Contains(rawAfterSummary, "X-APPLE-STRUCTURED-LOCATION") {
		t.Fatalf("X-APPLE-STRUCTURED-LOCATION should be preserved when only Summary changes:\n%s", rawAfterSummary)
	}

	// Updating Location must remove stale X-APPLE-STRUCTURED-LOCATION.
	relocated, err := svc.UpdateEvent(ctx, UpdateEventRequest{
		EventPath: eventPath,
		Location:  strPtr("New Beach Resort"),
	})
	if err != nil {
		t.Fatalf("UpdateEvent(location) error: %v", err)
	}
	if relocated.Location != "New Beach Resort" {
		t.Errorf("Location = %q, want New Beach Resort", relocated.Location)
	}
	rawAfterLoc, _ := pod.getObject(eventPath)
	if strings.Contains(rawAfterLoc, "X-APPLE-STRUCTURED-LOCATION") {
		t.Errorf("stale X-APPLE-STRUCTURED-LOCATION should be removed after Location update:\n%s", rawAfterLoc)
	}
}

func TestCreateAndUpdateMetadataMultipleRemindersAndDefaultCalendar(t *testing.T) {
	svc, _, pod, _ := newTestHarness(t, false)
	ctx := context.Background()

	// Add an alphabetically-earlier calendar so selecting "Home" proves preference over index 0.
	pod.mu.Lock()
	pod.calendars = append([]mockCalendarCollection{{
		Path:                  "/123456/calendars/alpha/",
		Name:                  "Alpha",
		SupportedComponentSet: []string{"VEVENT"},
	}}, pod.calendars...)
	pod.mu.Unlock()

	created, err := svc.CreateEvent(ctx, CreateEventRequest{
		CalendarPath:        "", // omitted -> auto-select "Home"
		Summary:             "Product Launch",
		Start:               "2026-08-10T10:00:00Z",
		End:                 "2026-08-10T11:00:00Z",
		Status:              "TENTATIVE",
		Transparency:        "free",
		ReminderMinutesList: []int{1440, 15},
	})
	if err != nil {
		t.Fatalf("CreateEvent() error: %v", err)
	}
	if created.CalendarPath != "/123456/calendars/home/" || created.CalendarName != "Home" {
		t.Errorf("default calendar = (%q, %q), want (/123456/calendars/home/, Home)", created.CalendarPath, created.CalendarName)
	}
	if !strings.HasPrefix(created.EventPath, "/123456/calendars/home/") {
		t.Errorf("EventPath = %q, want prefix /123456/calendars/home/", created.EventPath)
	}
	if created.Status != "TENTATIVE" {
		t.Errorf("Status = %q, want TENTATIVE", created.Status)
	}
	if created.Transparency != "TRANSPARENT" {
		t.Errorf("Transparency = %q, want TRANSPARENT", created.Transparency)
	}
	if len(created.Alarms) != 2 || created.Alarms[0] != "-PT1440M" || created.Alarms[1] != "-PT15M" {
		t.Errorf("Alarms = %v, want [-PT1440M -PT15M]", created.Alarms)
	}

	rawICS, ok := pod.getObject(created.EventPath)
	if !ok {
		t.Fatalf("created event missing from pod at %q", created.EventPath)
	}
	if gotAlarms := strings.Count(rawICS, "BEGIN:VALARM"); gotAlarms != 2 {
		t.Errorf("VALARM count = %d, want 2:\n%s", gotAlarms, rawICS)
	}
	for _, want := range []string{"STATUS:TENTATIVE", "TRANSP:TRANSPARENT", "TRIGGER:-PT1440M", "TRIGGER:-PT15M"} {
		if !strings.Contains(rawICS, want) {
			t.Errorf("stored .ics missing %q:\n%s", want, rawICS)
		}
	}

	// Update with ReminderMinutesList: []int{} clears all alarms; also verify Status/Transparency update.
	updated, err := svc.UpdateEvent(ctx, UpdateEventRequest{
		EventPath:           created.EventPath,
		Status:              strPtr("CONFIRMED"),
		Transparency:        strPtr("busy"),
		ReminderMinutesList: []int{},
	})
	if err != nil {
		t.Fatalf("UpdateEvent(clear alarms) error: %v", err)
	}
	if len(updated.Alarms) != 0 {
		t.Errorf("expected empty Alarms after clearing, got %v", updated.Alarms)
	}
	if updated.Status != "CONFIRMED" || updated.Transparency != "OPAQUE" {
		t.Errorf("updated metadata = (status=%q, transp=%q), want (CONFIRMED, OPAQUE)", updated.Status, updated.Transparency)
	}
	rawAfterUpdate, _ := pod.getObject(created.EventPath)
	if strings.Contains(rawAfterUpdate, "BEGIN:VALARM") {
		t.Errorf("expected all VALARM components to be removed:\n%s", rawAfterUpdate)
	}

	// Specifying both ReminderMinutes and ReminderMinutesList must fail on CreateEvent and UpdateEvent.
	if _, err := svc.CreateEvent(ctx, CreateEventRequest{
		CalendarPath:        "/123456/calendars/home/",
		Summary:             "Bad Reminders",
		Start:               "2026-08-11T10:00:00Z",
		End:                 "2026-08-11T11:00:00Z",
		ReminderMinutes:     intPtr(10),
		ReminderMinutesList: []int{15, 30},
	}); err == nil {
		t.Error("CreateEvent with both ReminderMinutes and ReminderMinutesList should fail")
	}
	if _, err := svc.UpdateEvent(ctx, UpdateEventRequest{
		EventPath:           created.EventPath,
		ReminderMinutes:     intPtr(10),
		ReminderMinutesList: []int{15},
	}); err == nil {
		t.Error("UpdateEvent with both ReminderMinutes and ReminderMinutesList should fail")
	}
}

func TestRecurringSingleInstanceUpdateAndDetailVisibility(t *testing.T) {
	svc, _, pod, _ := newTestHarness(t, false)
	ctx := context.Background()

	created, err := svc.CreateEvent(ctx, CreateEventRequest{
		CalendarPath: "/123456/calendars/work/",
		Summary:      "Weekly Sync",
		Start:        "2026-09-07T09:00:00-04:00",
		End:          "2026-09-07T09:30:00-04:00",
		Timezone:     "America/New_York",
		RRule:        "FREQ=WEEKLY;BYDAY=MO",
	})
	if err != nil {
		t.Fatalf("CreateEvent(recurring) error: %v", err)
	}

	listed, err := svc.ListEvents(ctx, ListEventsRequest{
		CalendarPath: "/123456/calendars/work/",
		Start:        "2026-09-07",
		End:          "2026-09-21",
		Timezone:     "America/New_York",
	})
	if err != nil {
		t.Fatalf("ListEvents() error: %v", err)
	}
	if len(listed.Events) != 3 {
		t.Fatalf("expected 3 weekly instances, got %d: %+v", len(listed.Events), listed.Events)
	}
	wantRecIDs := []string{
		"2026-09-07T09:00:00-04:00",
		"2026-09-14T09:00:00-04:00",
		"2026-09-21T09:00:00-04:00",
	}
	for i, want := range wantRecIDs {
		if listed.Events[i].RecurrenceID != want {
			t.Errorf("Events[%d].RecurrenceID = %q, want %q", i, listed.Events[i].RecurrenceID, want)
		}
		if listed.Events[i].IsOverride {
			t.Errorf("Events[%d].IsOverride = true, want false before override", i)
		}
	}

	targetRecID := listed.Events[1].RecurrenceID

	// Patch only the second occurrence (reschedule + rename).
	if _, err := svc.UpdateEvent(ctx, UpdateEventRequest{
		EventPath:    created.EventPath,
		RecurrenceID: targetRecID,
		Summary:      strPtr("Weekly Sync (Rescheduled)"),
		Start:        strPtr("2026-09-15T11:00:00-04:00"),
		End:          strPtr("2026-09-15T11:45:00-04:00"),
	}); err != nil {
		t.Fatalf("UpdateEvent(RecurrenceID) error: %v", err)
	}

	rawAfterFirst, _ := pod.getObject(created.EventPath)
	vevents := countVEvents(t, rawAfterFirst)
	if len(vevents) != 2 {
		t.Fatalf("expected 2 VEVENTs (master + override), got %d:\n%s", len(vevents), rawAfterFirst)
	}

	detail, err := svc.GetEvent(ctx, GetEventRequest{EventPath: created.EventPath})
	if err != nil {
		t.Fatalf("GetEvent() error: %v", err)
	}
	if detail.Summary != "Weekly Sync" || detail.RRule != "FREQ=WEEKLY;BYDAY=MO" {
		t.Errorf("master event was unexpectedly mutated: summary=%q rrule=%q", detail.Summary, detail.RRule)
	}
	if len(detail.Overrides) != 1 {
		t.Fatalf("expected 1 override in GetEvent detail, got %+v", detail.Overrides)
	}
	ov := detail.Overrides[0]
	if ov.RecurrenceID != targetRecID || ov.Summary != "Weekly Sync (Rescheduled)" ||
		ov.Start != "2026-09-15T11:00:00-04:00" || ov.End != "2026-09-15T11:45:00-04:00" {
		t.Errorf("unexpected override summary: %+v", ov)
	}

	// Patch the SAME RecurrenceID a second time: must update override in place without duplicating it.
	if _, err := svc.UpdateEvent(ctx, UpdateEventRequest{
		EventPath:    created.EventPath,
		RecurrenceID: targetRecID,
		Location:     strPtr("Room 404"),
	}); err != nil {
		t.Fatalf("second UpdateEvent(RecurrenceID) error: %v", err)
	}

	rawAfterSecond, _ := pod.getObject(created.EventPath)
	vevents2 := countVEvents(t, rawAfterSecond)
	if len(vevents2) != 2 {
		t.Fatalf("expected still 2 VEVENTs (override updated in place, not duplicated), got %d:\n%s", len(vevents2), rawAfterSecond)
	}

	detail2, err := svc.GetEvent(ctx, GetEventRequest{EventPath: created.EventPath})
	if err != nil {
		t.Fatalf("GetEvent() after second override patch error: %v", err)
	}
	if len(detail2.Overrides) != 1 {
		t.Fatalf("expected 1 override after second patch, got %+v", detail2.Overrides)
	}
	if detail2.Overrides[0].Summary != "Weekly Sync (Rescheduled)" || detail2.Overrides[0].Location != "Room 404" {
		t.Errorf("override not updated in place cleanly: %+v", detail2.Overrides[0])
	}

	// Attempting to set RRule alongside RecurrenceID must fail.
	if _, err := svc.UpdateEvent(ctx, UpdateEventRequest{
		EventPath:    created.EventPath,
		RecurrenceID: targetRecID,
		RRule:        strPtr("FREQ=DAILY"),
	}); err == nil {
		t.Error("UpdateEvent with both RRule and RecurrenceID should fail")
	}
}

func TestDeleteEventRecurringGuardSingleInstanceDryRunAndUID(t *testing.T) {
	svc, _, pod, _ := newTestHarness(t, false)
	ctx := context.Background()

	// Seed a weekly recurring event with an existing override on 2026-10-12.
	recPath := "/123456/calendars/work/recurring-guard.ics"
	recICS := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//Test//EN",
		"BEGIN:VEVENT",
		"UID:rec-guard-uid",
		"DTSTAMP:20260101T000000Z",
		"DTSTART:20261005T100000Z",
		"DTEND:20261005T110000Z",
		"RRULE:FREQ=WEEKLY;BYDAY=MO",
		"SUMMARY:Monday Ops Review",
		"END:VEVENT",
		"BEGIN:VEVENT",
		"UID:rec-guard-uid",
		"RECURRENCE-ID:20261012T100000Z",
		"DTSTAMP:20260102T000000Z",
		"DTSTART:20261012T140000Z",
		"DTEND:20261012T150000Z",
		"SUMMARY:Monday Ops Review (Afternoon)",
		"END:VEVENT",
		"END:VCALENDAR",
		"",
	}, "\r\n")
	pod.setObject(recPath, recICS)

	// 1. Guard: deleting a recurring event without RecurrenceID or DeleteSeries=true must fail.
	if _, err := svc.DeleteEvent(ctx, DeleteEventRequest{
		EventPath: recPath,
	}); err == nil {
		t.Fatal("expected DeleteEvent on recurring series without confirmation to fail")
	} else if !strings.Contains(err.Error(), "delete_series") || !strings.Contains(err.Error(), "recurrence_id") {
		t.Errorf("expected helpful recurring guard error mentioning delete_series and recurrence_id, got: %v", err)
	}
	if _, ok := pod.getObject(recPath); !ok {
		t.Fatal("guarded recurring event should still exist")
	}

	// 2. DryRun succeeds (including under ReadOnly=true) and reports IsRecurring + Action.
	drySeries, err := svc.DeleteEvent(ctx, DeleteEventRequest{
		EventPath: recPath,
		DryRun:    true,
	})
	if err != nil {
		t.Fatalf("DeleteEvent(DryRun series) error: %v", err)
	}
	if !drySeries.DryRun || drySeries.Deleted || !drySeries.IsRecurring || drySeries.Action != "delete_series" {
		t.Errorf("unexpected DryRun series result: %+v", drySeries)
	}

	roCfg := svc.cfg
	roCfg.ReadOnly = true
	roSvc := NewService(roCfg)
	dryRO, err := roSvc.DeleteEvent(ctx, DeleteEventRequest{
		EventPath:    recPath,
		RecurrenceID: "2026-10-12T10:00:00Z",
		DryRun:       true,
	})
	if err != nil {
		t.Fatalf("DeleteEvent(DryRun under ReadOnly=true) error: %v", err)
	}
	if !dryRO.DryRun || dryRO.Deleted || !dryRO.IsRecurring || dryRO.Action != "exclude_instance" {
		t.Errorf("unexpected ReadOnly DryRun result: %+v", dryRO)
	}

	// 3. Delete single occurrence via RecurrenceID: adds EXDATE and removes matching override VEVENT.
	exRes, err := svc.DeleteEvent(ctx, DeleteEventRequest{
		EventPath:    recPath,
		RecurrenceID: "2026-10-12T10:00:00Z",
	})
	if err != nil {
		t.Fatalf("DeleteEvent(RecurrenceID) error: %v", err)
	}
	if !exRes.Deleted || exRes.Action != "exclude_instance" || !exRes.IsRecurring || exRes.RecurrenceID != "2026-10-12T10:00:00Z" {
		t.Errorf("unexpected exclude_instance result: %+v", exRes)
	}

	rawAfterEx, ok := pod.getObject(recPath)
	if !ok {
		t.Fatal("series .ics should still exist after single-instance exclusion")
	}
	if vevents := countVEvents(t, rawAfterEx); len(vevents) != 1 {
		t.Errorf("expected matching override VEVENT to be removed, leaving 1 VEVENT, got %d:\n%s", len(vevents), rawAfterEx)
	}

	detail, err := svc.GetEvent(ctx, GetEventRequest{EventPath: recPath})
	if err != nil {
		t.Fatalf("GetEvent() after EXDATE error: %v", err)
	}
	if len(detail.ExDates) != 1 || detail.ExDates[0] != "2026-10-12T10:00:00Z" {
		t.Errorf("ExDates = %v, want [2026-10-12T10:00:00Z]", detail.ExDates)
	}
	if len(detail.Overrides) != 0 {
		t.Errorf("expected Overrides to be empty after excluding overridden date, got %+v", detail.Overrides)
	}

	listed, err := svc.ListEvents(ctx, ListEventsRequest{
		CalendarPath: "/123456/calendars/work/",
		Start:        "2026-10-05",
		End:          "2026-10-19",
	})
	if err != nil {
		t.Fatalf("ListEvents() after EXDATE error: %v", err)
	}
	if len(listed.Events) != 2 ||
		listed.Events[0].Start != "2026-10-05T10:00:00Z" ||
		listed.Events[1].Start != "2026-10-19T10:00:00Z" {
		t.Errorf("expected 2026-10-12 skipped, got %+v", listed.Events)
	}

	// 4. Delete entire series with DeleteSeries=true.
	delSeriesRes, err := svc.DeleteEvent(ctx, DeleteEventRequest{
		EventPath:    recPath,
		DeleteSeries: true,
	})
	if err != nil {
		t.Fatalf("DeleteEvent(DeleteSeries=true) error: %v", err)
	}
	if !delSeriesRes.Deleted || delSeriesRes.Action != "delete_series" || !delSeriesRes.IsRecurring {
		t.Errorf("unexpected DeleteSeries result: %+v", delSeriesRes)
	}
	if _, exists := pod.getObject(recPath); exists {
		t.Fatal("expected recurring .ics to be deleted from pod")
	}

	// 5. Delete a non-recurring event by CalendarPath + UID.
	single, err := svc.CreateEvent(ctx, CreateEventRequest{
		CalendarPath: "/123456/calendars/home/",
		Summary:      "Delete By UID",
		Start:        "2026-10-20T12:00:00Z",
		End:          "2026-10-20T13:00:00Z",
	})
	if err != nil {
		t.Fatalf("CreateEvent(single) error: %v", err)
	}
	delUIDRes, err := svc.DeleteEvent(ctx, DeleteEventRequest{
		CalendarPath: "/123456/calendars/home/",
		UID:          single.UID,
	})
	if err != nil {
		t.Fatalf("DeleteEvent(by CalendarPath + UID) error: %v", err)
	}
	if !delUIDRes.Deleted || delUIDRes.Action != "delete_event" || delUIDRes.IsRecurring || delUIDRes.UID != single.UID {
		t.Errorf("unexpected DeleteEvent(by UID) result: %+v", delUIDRes)
	}
	if _, exists := pod.getObject(single.EventPath); exists {
		t.Fatal("expected event deleted by UID to be removed from pod")
	}
}

func TestOptimisticConcurrencyETagConflict(t *testing.T) {
	svc, _, pod, _ := newTestHarness(t, false)
	ctx := context.Background()

	eventPath := "/123456/calendars/home/etag-conflict.ics"
	baseICS := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//Test//EN",
		"BEGIN:VEVENT",
		"UID:etag-uid-1",
		"DTSTAMP:20260101T000000Z",
		"DTSTART:20261101T100000Z",
		"DTEND:20261101T110000Z",
		"SUMMARY:ETag Protected Event",
		"ATTENDEE;CN=Alice;ROLE=REQ-PARTICIPANT;PARTSTAT=NEEDS-ACTION:mailto:alice@icloud.com",
		"END:VEVENT",
		"END:VCALENDAR",
		"",
	}, "\r\n")
	staleETag := pod.setObject(eventPath, baseICS)
	// Bump server ETag with an identical-length payload to verify monotonic ETags.
	pod.setObject(eventPath, strings.Replace(baseICS, "ETag Protected Event", "ETag Protected Evnt!", 1))
	if currentETag := pod.getETag(eventPath); currentETag == "" || currentETag == staleETag {
		t.Fatalf("expected monotonic distinct ETag after update, stale=%q current=%q", staleETag, currentETag)
	}

	if _, err := svc.UpdateEvent(ctx, UpdateEventRequest{
		EventPath: eventPath,
		ETag:      staleETag,
		Summary:   strPtr("Should Conflict"),
	}); !errors.Is(err, ErrConflict) {
		t.Errorf("UpdateEvent with stale ETag: got err=%v, want ErrConflict", err)
	}

	if _, err := svc.DeleteEvent(ctx, DeleteEventRequest{
		EventPath: eventPath,
		ETag:      staleETag,
	}); !errors.Is(err, ErrConflict) {
		t.Errorf("DeleteEvent with stale ETag: got err=%v, want ErrConflict", err)
	}

	if _, err := svc.MoveEvent(ctx, MoveEventRequest{
		EventPath:               eventPath,
		DestinationCalendarPath: "/123456/calendars/work/",
		ETag:                    staleETag,
	}); !errors.Is(err, ErrConflict) {
		t.Errorf("MoveEvent with stale ETag: got err=%v, want ErrConflict", err)
	}

	if _, err := svc.RespondEvent(ctx, RespondEventRequest{
		EventPath: eventPath,
		Response:  "accepted",
		ETag:      staleETag,
	}); !errors.Is(err, ErrConflict) {
		t.Errorf("RespondEvent with stale ETag: got err=%v, want ErrConflict", err)
	}

	// Simulate mid-flight server ETag change between GET and PUT (no caller ETag provided).
	pod.setAfterGetOnce(func(path string) {
		if path == eventPath {
			pod.setObject(eventPath, strings.Replace(baseICS, "ETag Protected Event", "Concurrent Writer", 1))
		}
	})
	if _, err := svc.UpdateEvent(ctx, UpdateEventRequest{
		EventPath: eventPath,
		Summary:   strPtr("Lost Race Update"),
	}); !errors.Is(err, ErrConflict) {
		t.Errorf("UpdateEvent with mid-flight ETag change: got err=%v, want ErrConflict", err)
	}

	// Simulate mid-flight server ETag change between GET and DELETE.
	pod.setAfterGetOnce(func(path string) {
		if path == eventPath {
			pod.setObject(eventPath, strings.Replace(baseICS, "ETag Protected Event", "Concurrent Writer 2", 1))
		}
	})
	if _, err := svc.DeleteEvent(ctx, DeleteEventRequest{
		EventPath: eventPath,
	}); !errors.Is(err, ErrConflict) {
		t.Errorf("DeleteEvent with mid-flight ETag change: got err=%v, want ErrConflict", err)
	}
	if _, exists := pod.getObject(eventPath); !exists {
		t.Fatal("event must not be deleted when mid-flight If-Match fails")
	}

	// Simulate mid-flight server ETag change between GET and native WebDAV MOVE.
	pod.setAfterGetOnce(func(path string) {
		if path == eventPath {
			pod.setObject(eventPath, strings.Replace(baseICS, "ETag Protected Event", "Concurrent Writer 3", 1))
		}
	})
	if _, err := svc.MoveEvent(ctx, MoveEventRequest{
		EventPath:               eventPath,
		DestinationCalendarPath: "/123456/calendars/work/",
	}); !errors.Is(err, ErrConflict) {
		t.Errorf("MoveEvent with mid-flight ETag change: got err=%v, want ErrConflict", err)
	}
	if _, exists := pod.getObject(eventPath); !exists {
		t.Fatal("event must remain at source when mid-flight MOVE If-Match fails")
	}
	if _, exists := pod.getObject("/123456/calendars/work/etag-conflict.ics"); exists {
		t.Fatal("destination event must not be created when mid-flight MOVE If-Match fails")
	}
}

func TestMoveEventLossless(t *testing.T) {
	svc, _, pod, _ := newTestHarness(t, false)
	ctx := context.Background()

	srcPath := "/123456/calendars/home/move-me.ics"
	ics := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//Apple Inc.//macOS 15.0//EN",
		"BEGIN:VEVENT",
		"UID:move-uid-1",
		"DTSTAMP:20260501T120000Z",
		"DTSTART:20260805T150000Z",
		"DTEND:20260805T160000Z",
		"RRULE:FREQ=WEEKLY;BYDAY=WE",
		"SUMMARY:Apple Park Review",
		"LOCATION:One Apple Park Way, Cupertino, CA",
		`X-APPLE-STRUCTURED-LOCATION;VALUE=URI;X-ADDRESS="One Apple Park Way";X-TITLE="Apple Park":geo:37.334600,-122.009000`,
		"X-CUSTOM-APPLE-PROP:keep-intact",
		"BEGIN:VALARM",
		"ACTION:DISPLAY",
		"DESCRIPTION:Reminder",
		"TRIGGER:-PT15M",
		"END:VALARM",
		"END:VEVENT",
		"BEGIN:VEVENT",
		"UID:move-uid-1",
		"RECURRENCE-ID:20260812T150000Z",
		"DTSTAMP:20260502T120000Z",
		"DTSTART:20260813T160000Z",
		"DTEND:20260813T170000Z",
		"SUMMARY:Apple Park Review (Moved to Thu)",
		"END:VEVENT",
		"END:VCALENDAR",
		"",
	}, "\r\n")
	pod.setObject(srcPath, ics)

	// Same-calendar move must be rejected.
	if _, err := svc.MoveEvent(ctx, MoveEventRequest{
		EventPath:               srcPath,
		DestinationCalendarPath: "/123456/calendars/home/",
	}); err == nil {
		t.Fatal("expected same-calendar MoveEvent to return an error")
	}
	if _, exists := pod.getObject(srcPath); !exists {
		t.Fatal("source event must remain after rejected same-calendar move")
	}

	// Move from home to work.
	res, err := svc.MoveEvent(ctx, MoveEventRequest{
		EventPath:               srcPath,
		DestinationCalendarPath: "/123456/calendars/work/",
	})
	if err != nil {
		t.Fatalf("MoveEvent() error: %v", err)
	}
	if !res.Moved || res.SourceEventPath != srcPath || res.DestinationCalendarPath != "/123456/calendars/work/" {
		t.Fatalf("unexpected MoveEvent result: %+v", res)
	}
	if res.DestinationEventPath != "/123456/calendars/work/move-me.ics" {
		t.Errorf("DestinationEventPath = %q, want /123456/calendars/work/move-me.ics", res.DestinationEventPath)
	}
	if res.Event == nil || res.Event.UID != "move-uid-1" || len(res.Event.Overrides) != 1 {
		t.Errorf("unexpected moved EventDetail: %+v", res.Event)
	}

	if _, exists := pod.getObject(srcPath); exists {
		t.Fatal("source event was not removed after move")
	}
	destRaw, exists := pod.getObject(res.DestinationEventPath)
	if !exists {
		t.Fatalf("destination event missing at %q", res.DestinationEventPath)
	}

	vevents := countVEvents(t, destRaw)
	if len(vevents) != 2 {
		t.Fatalf("expected 2 VEVENTs (master + override) in moved .ics, got %d:\n%s", len(vevents), destRaw)
	}

	cal, err := ical.NewDecoder(strings.NewReader(destRaw)).Decode()
	if err != nil {
		t.Fatalf("decode moved .ics: %v", err)
	}
	master := findMasterEventComponent(cal)
	if master == nil {
		t.Fatal("missing master VEVENT in moved .ics")
	}
	appleLoc := master.Props.Get("X-APPLE-STRUCTURED-LOCATION")
	if appleLoc == nil || !strings.Contains(appleLoc.Value, "geo:37.334600,-122.009000") || appleLoc.Params.Get("X-TITLE") != "Apple Park" {
		t.Errorf("X-APPLE-STRUCTURED-LOCATION was lost or mangled during move: %+v", appleLoc)
	}
	if custom := master.Props.Get("X-CUSTOM-APPLE-PROP"); custom == nil || custom.Value != "keep-intact" {
		t.Errorf("X-CUSTOM-APPLE-PROP was lost during move: %+v", custom)
	}
	if len(extractAlarms(master)) != 1 {
		t.Errorf("VALARM was lost during move: %v", extractAlarms(master))
	}
}

func TestRespondEventRSVP(t *testing.T) {
	svc, _, pod, _ := newTestHarness(t, false)
	ctx := context.Background()

	// 1. Single invite: accepted -> tentative -> declined while preserving CN, ROLE, and other attendees.
	invitePath := "/123456/calendars/home/invite.ics"
	inviteICS := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//Test//EN",
		"BEGIN:VEVENT",
		"UID:invite-uid-1",
		"DTSTAMP:20260101T000000Z",
		"DTSTART:20261105T150000Z",
		"DTEND:20261105T160000Z",
		"SUMMARY:Design Review",
		"ORGANIZER;CN=Boss:mailto:boss@example.com",
		"ATTENDEE;CN=Alice Smith;ROLE=REQ-PARTICIPANT;PARTSTAT=NEEDS-ACTION:mailto:alice@icloud.com",
		"ATTENDEE;CN=Bob Jones;ROLE=OPT-PARTICIPANT;PARTSTAT=ACCEPTED:mailto:bob@example.com",
		"END:VEVENT",
		"END:VCALENDAR",
		"",
	}, "\r\n")
	pod.setObject(invitePath, inviteICS)

	for _, tc := range []struct {
		resp         string
		wantPartStat string
	}{
		{"accepted", "ACCEPTED"},
		{"tentative", "TENTATIVE"},
		{"declined", "DECLINED"},
	} {
		res, err := svc.RespondEvent(ctx, RespondEventRequest{
			EventPath: invitePath,
			Response:  tc.resp,
		})
		if err != nil {
			t.Fatalf("RespondEvent(%s) error: %v", tc.resp, err)
		}
		if !res.Updated || res.AttendeeEmail != "alice@icloud.com" || res.Response != tc.resp || res.PartStat != tc.wantPartStat {
			t.Fatalf("RespondEvent(%s) result = %+v", tc.resp, res)
		}
		if res.Event == nil || len(res.Event.Attendees) != 2 {
			t.Fatalf("RespondEvent(%s) expected 2 attendees, got %+v", tc.resp, res.Event)
		}
		alice := res.Event.Attendees[0]
		bob := res.Event.Attendees[1]
		if alice.Email != "alice@icloud.com" || alice.Status != tc.wantPartStat || alice.Name != "Alice Smith" || alice.Role != "REQ-PARTICIPANT" {
			t.Errorf("RespondEvent(%s) Alice attendee = %+v", tc.resp, alice)
		}
		if bob.Email != "bob@example.com" || bob.Status != "ACCEPTED" || bob.Name != "Bob Jones" || bob.Role != "OPT-PARTICIPANT" {
			t.Errorf("RespondEvent(%s) Bob attendee mutated = %+v", tc.resp, bob)
		}
	}

	// 2. Single-instance RSVP with RecurrenceID on a recurring invite.
	recInvitePath := "/123456/calendars/work/rec-invite.ics"
	recInviteICS := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//Test//EN",
		"BEGIN:VEVENT",
		"UID:rec-invite-uid",
		"DTSTAMP:20260101T000000Z",
		"DTSTART:20261102T150000Z",
		"DTEND:20261102T160000Z",
		"RRULE:FREQ=WEEKLY;BYDAY=MO",
		"SUMMARY:Recurring All-Hands",
		"ORGANIZER;CN=Lead:mailto:lead@example.com",
		"ATTENDEE;CN=Alice Smith;ROLE=REQ-PARTICIPANT;PARTSTAT=ACCEPTED:mailto:alice@icloud.com",
		"ATTENDEE;CN=Bob Jones;ROLE=REQ-PARTICIPANT;PARTSTAT=ACCEPTED:mailto:bob@example.com",
		"END:VEVENT",
		"END:VCALENDAR",
		"",
	}, "\r\n")
	pod.setObject(recInvitePath, recInviteICS)

	recRes, err := svc.RespondEvent(ctx, RespondEventRequest{
		EventPath:    recInvitePath,
		Response:     "declined",
		RecurrenceID: "2026-11-09T15:00:00Z",
	})
	if err != nil {
		t.Fatalf("RespondEvent(recurring RecurrenceID) error: %v", err)
	}
	if !recRes.Updated || recRes.PartStat != "DECLINED" || recRes.RecurrenceID != "2026-11-09T15:00:00Z" {
		t.Fatalf("unexpected recurring RSVP result: %+v", recRes)
	}
	if recRes.Event == nil || len(recRes.Event.Overrides) != 1 {
		t.Fatalf("expected 1 override on recurring RSVP detail, got %+v", recRes.Event)
	}
	// Master must remain ACCEPTED while the override VEVENT has DECLINED for Alice.
	rawRec, _ := pod.getObject(recInvitePath)
	recCal, err := ical.NewDecoder(strings.NewReader(rawRec)).Decode()
	if err != nil {
		t.Fatalf("decode recurring RSVP .ics: %v", err)
	}
	master := findMasterEventComponent(recCal)
	if master == nil {
		t.Fatal("missing master VEVENT after recurring RSVP")
	}
	masterAtts := extractAttendees(master)
	if len(masterAtts) != 2 || masterAtts[0].Status != "ACCEPTED" {
		t.Errorf("master attendee PARTSTAT should remain ACCEPTED, got %+v", masterAtts)
	}
	var overrideComp *ical.Component
	for _, child := range recCal.Children {
		if child.Name == ical.CompEvent && child.Props.Get(ical.PropRecurrenceID) != nil {
			overrideComp = child
			break
		}
	}
	if overrideComp == nil {
		t.Fatalf("expected RECURRENCE-ID override VEVENT in stored .ics:\n%s", rawRec)
	}
	ovAtts := extractAttendees(overrideComp)
	if len(ovAtts) != 2 || ovAtts[0].Email != "alice@icloud.com" || ovAtts[0].Status != "DECLINED" || ovAtts[1].Status != "ACCEPTED" {
		t.Errorf("unexpected override attendees after RSVP: %+v", ovAtts)
	}

	// 3. Explicit AttendeeEmail alias override and error when user is not an attendee.
	aliasInvitePath := "/123456/calendars/home/alias-invite.ics"
	aliasInviteICS := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//Test//EN",
		"BEGIN:VEVENT",
		"UID:alias-invite-uid",
		"DTSTAMP:20260101T000000Z",
		"DTSTART:20261110T150000Z",
		"DTEND:20261110T160000Z",
		"SUMMARY:Alias Invite",
		"ATTENDEE;CN=Alice Alias;ROLE=REQ-PARTICIPANT;PARTSTAT=NEEDS-ACTION:mailto:alice.alias@me.com",
		"END:VEVENT",
		"END:VCALENDAR",
		"",
	}, "\r\n")
	pod.setObject(aliasInvitePath, aliasInviteICS)

	if _, err := svc.RespondEvent(ctx, RespondEventRequest{
		EventPath: aliasInvitePath,
		Response:  "accepted",
	}); err == nil {
		t.Fatal("expected RespondEvent to fail when configured user email is not an attendee")
	}

	aliasRes, err := svc.RespondEvent(ctx, RespondEventRequest{
		EventPath:     aliasInvitePath,
		Response:      "accepted",
		AttendeeEmail: "alice.alias@me.com",
	})
	if err != nil {
		t.Fatalf("RespondEvent(explicit AttendeeEmail) error: %v", err)
	}
	if !aliasRes.Updated || aliasRes.AttendeeEmail != "alice.alias@me.com" || aliasRes.PartStat != "ACCEPTED" {
		t.Errorf("unexpected alias RSVP result: %+v", aliasRes)
	}
	if aliasRes.Event == nil || len(aliasRes.Event.Attendees) != 1 ||
		aliasRes.Event.Attendees[0].Status != "ACCEPTED" || aliasRes.Event.Attendees[0].Name != "Alice Alias" {
		t.Errorf("unexpected alias RSVP attendees: %+v", aliasRes.Event)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func TestTransient400FetchRetryAndUpstreamErrorDiagnostics(t *testing.T) {
	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc, _, pod, _ := newTestHarness(t, false, WithLogger(logger))

	eventPath := "/123456/calendars/home/offsite.ics"
	offsiteICS := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//Test//EN",
		"BEGIN:VEVENT",
		"UID:offsite-uid-1",
		"DTSTAMP:20261201T000000Z",
		"SEQUENCE:0",
		"DTSTART;VALUE=DATE:20261215",
		"DTEND;VALUE=DATE:20261217",
		"SUMMARY:Team Offsite",
		"END:VEVENT",
		"END:VCALENDAR",
		"",
	}, "\r\n")
	origETag := pod.setObject(eventPath, offsiteICS)

	// Part A: Single transient 400 with body before UpdateEvent -> retries once,
	// preserves 2-day all-day duration, and emits a correlated diagnostic warning log.
	pod.setFailNextWithBody(http.StatusBadRequest, "transient gateway error")
	ctxA := httpx.WithRequestID(context.Background(), "req-test-400")
	updated, err := svc.UpdateEvent(ctxA, UpdateEventRequest{
		EventPath: eventPath,
		ETag:      origETag,
		Start:     strPtr("2026-12-18"),
		End:       nil,
	})
	if err != nil {
		t.Fatalf("UpdateEvent() should recover from single transient 400, got error: %v", err)
	}
	if !updated.AllDay || updated.Start != "2026-12-18" || updated.End != "2026-12-20" || updated.Sequence != 1 {
		t.Errorf("unexpected updated event after transient 400 retry: %+v", updated)
	}

	logsA := logBuf.String()
	for _, want := range []string{"request_id=req-test-400", "transient CalDAV 400", "dav_status=400", "transient gateway error"} {
		if !strings.Contains(logsA, want) {
			t.Errorf("expected diagnostic log to contain %q, got:\n%s", want, logsA)
		}
	}

	// Part B: Two consecutive 400 Bad Request responses (plain text + DAV XML) -> GetEvent fails
	// and surfaces the upstream error detail without duplicating plain-text bodies already echoed by go-webdav.
	logBuf.Reset()
	pod.enqueueFail(http.StatusBadRequest, "invalid resource header")
	pod.enqueueFail(http.StatusBadRequest, "invalid resource header")

	ctxB := httpx.WithRequestID(context.Background(), "req-test-400-fail")
	_, err = svc.GetEvent(ctxB, GetEventRequest{EventPath: eventPath})
	if err == nil {
		t.Fatal("expected GetEvent() to fail after two consecutive 400 responses")
	}
	if !strings.Contains(err.Error(), "invalid resource header") {
		t.Errorf("GetEvent() error = %q, want substring %q", err.Error(), "invalid resource header")
	}
	logsB := logBuf.String()
	for _, want := range []string{"request_id=req-test-400-fail", "invalid resource header"} {
		if !strings.Contains(logsB, want) {
			t.Errorf("expected failure log to contain %q, got:\n%s", want, logsB)
		}
	}

	// Part C: DAV XML 400 body captures structured XML condition in diagnostic logs and error.
	logBuf.Reset()
	xml400 := `<?xml version="1.0" encoding="utf-8"?><D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:valid-calendar-data/></D:error>`
	pod.enqueueFail(http.StatusBadRequest, xml400)
	pod.enqueueFail(http.StatusBadRequest, xml400)

	ctxC := httpx.WithRequestID(context.Background(), "req-test-400-xml")
	_, err = svc.GetEvent(ctxC, GetEventRequest{EventPath: eventPath})
	if err == nil {
		t.Fatal("expected GetEvent() to fail after two consecutive XML 400 responses")
	}
	if !strings.Contains(err.Error(), "valid-calendar-data") {
		t.Errorf("GetEvent() XML error = %q, want substring %q", err.Error(), "valid-calendar-data")
	}
	logsC := logBuf.String()
	for _, want := range []string{"request_id=req-test-400-xml", "dav_conditions=valid-calendar-data"} {
		if !strings.Contains(logsC, want) {
			t.Errorf("expected XML failure log to contain %q, got:\n%s", want, logsC)
		}
	}

	// Part D: Non-text/XML JSON 400 body (which go-webdav drops to bare "400 Bad Request")
	// is surfaced via FormatDAVError as "(upstream: ...)".
	logBuf.Reset()
	json400 := `{"reason":"stale proxy header"}`
	pod.enqueueFail(http.StatusBadRequest, json400)
	pod.enqueueFail(http.StatusBadRequest, json400)

	ctxD := httpx.WithRequestID(context.Background(), "req-test-400-json")
	_, err = svc.GetEvent(ctxD, GetEventRequest{EventPath: eventPath})
	if err == nil {
		t.Fatal("expected GetEvent() to fail after two consecutive JSON 400 responses")
	}
	if !strings.Contains(err.Error(), `(upstream: {"reason":"stale proxy header"})`) {
		t.Errorf("GetEvent() JSON error = %q, want upstream snippet", err.Error())
	}
	logsD := logBuf.String()
	for _, want := range []string{"request_id=req-test-400-json", "stale proxy header"} {
		if !strings.Contains(logsD, want) {
			t.Errorf("expected JSON failure log to contain %q, got:\n%s", want, logsD)
		}
	}
}

func TestMoveEventNativeMoveAndNoUIDConflictFallbackAndDryRun(t *testing.T) {
	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc, _, pod, _ := newTestHarness(t, false, WithLogger(logger))
	ctx := context.Background()

	srcPath := "/123456/calendars/home/move-rich.ics"
	richICS := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//Apple Inc.//macOS 15.0//EN",
		"BEGIN:VEVENT",
		"UID:move-rich-uid",
		"DTSTAMP:20260501T120000Z",
		"DTSTART:20260804T150000Z",
		"DTEND:20260804T160000Z",
		"RRULE:FREQ=WEEKLY;BYDAY=TU",
		"SUMMARY:Infinite Loop Sync",
		"LOCATION:1 Infinite Loop, Cupertino, CA",
		`X-APPLE-STRUCTURED-LOCATION;VALUE=URI;X-ADDRESS="1 Infinite Loop";X-TITLE="Infinite Loop":geo:37.331800,-122.031200`,
		"BEGIN:VALARM",
		"ACTION:DISPLAY",
		"DESCRIPTION:Reminder",
		"TRIGGER:-PT15M",
		"END:VALARM",
		"END:VEVENT",
		"BEGIN:VEVENT",
		"UID:move-rich-uid",
		"RECURRENCE-ID:20260811T150000Z",
		"DTSTAMP:20260502T120000Z",
		"DTSTART:20260812T170000Z",
		"DTEND:20260812T180000Z",
		"SUMMARY:Infinite Loop Sync (Moved to Wed)",
		"END:VEVENT",
		"END:VCALENDAR",
		"",
	}, "\r\n")
	pod.setObject(srcPath, richICS)

	// Part A: DryRun=true previews destination without moving (including under ReadOnly=true).
	dryRes, err := svc.MoveEvent(ctx, MoveEventRequest{
		EventPath:               srcPath,
		DestinationCalendarPath: "/123456/calendars/work/",
		DryRun:                  true,
	})
	if err != nil {
		t.Fatalf("MoveEvent(DryRun=true) error: %v", err)
	}
	if dryRes.Moved || !dryRes.DryRun || dryRes.Method != "dry_run" || dryRes.UIDReassigned {
		t.Errorf("unexpected DryRun MoveEventResult: %+v", dryRes)
	}
	if dryRes.DestinationEventPath != "/123456/calendars/work/move-rich.ics" || dryRes.Event == nil || dryRes.Event.UID != "move-rich-uid" {
		t.Errorf("unexpected DryRun destination/event: %+v", dryRes)
	}
	if _, exists := pod.getObject(srcPath); !exists {
		t.Fatal("DryRun move must not remove source event")
	}
	if _, exists := pod.getObject(dryRes.DestinationEventPath); exists {
		t.Fatal("DryRun move must not create destination event")
	}

	roCfg := svc.cfg
	roCfg.ReadOnly = true
	roSvc := NewService(roCfg, WithRetryBackoff(0))
	roDryRes, err := roSvc.MoveEvent(ctx, MoveEventRequest{
		EventPath:               srcPath,
		DestinationCalendarPath: "/123456/calendars/work/",
		DryRun:                  true,
	})
	if err != nil {
		t.Fatalf("MoveEvent(DryRun=true in ReadOnly mode) error: %v", err)
	}
	if roDryRes.Moved || !roDryRes.DryRun || roDryRes.Method != "dry_run" || roDryRes.DestinationEventPath != "/123456/calendars/work/move-rich.ics" {
		t.Errorf("unexpected ReadOnly DryRun MoveEventResult: %+v", roDryRes)
	}

	// Part B: Native WebDAV MOVE preserves exact UID, X-APPLE-STRUCTURED-LOCATION, and overrides atomically.
	moveRes, err := svc.MoveEvent(ctx, MoveEventRequest{
		EventPath:               srcPath,
		DestinationCalendarPath: "/123456/calendars/work/",
	})
	if err != nil {
		t.Fatalf("MoveEvent(native MOVE) error: %v", err)
	}
	if !moveRes.Moved || moveRes.DryRun || moveRes.Method != "move" || moveRes.UIDReassigned {
		t.Fatalf("unexpected native MoveEventResult: %+v", moveRes)
	}
	if moveRes.DestinationEventPath != "/123456/calendars/work/move-rich.ics" {
		t.Errorf("DestinationEventPath = %q, want /123456/calendars/work/move-rich.ics", moveRes.DestinationEventPath)
	}
	if moveRes.Event == nil || moveRes.Event.UID != "move-rich-uid" || len(moveRes.Event.Overrides) != 1 {
		t.Fatalf("unexpected native MoveEvent EventDetail: %+v", moveRes.Event)
	}
	if _, exists := pod.getObject(srcPath); exists {
		t.Fatal("source event should be removed after native MOVE")
	}
	movedRaw, exists := pod.getObject(moveRes.DestinationEventPath)
	if !exists {
		t.Fatalf("destination event missing at %q", moveRes.DestinationEventPath)
	}
	movedVEvents := countVEvents(t, movedRaw)
	if len(movedVEvents) != 2 {
		t.Fatalf("expected 2 VEVENTs after native MOVE, got %d:\n%s", len(movedVEvents), movedRaw)
	}
	for i, ve := range movedVEvents {
		if gotUID := propTextValue(ve, ical.PropUID); gotUID != "move-rich-uid" {
			t.Errorf("native MOVE VEVENT[%d] UID = %q, want move-rich-uid", i, gotUID)
		}
	}
	movedCal, err := ical.NewDecoder(strings.NewReader(movedRaw)).Decode()
	if err != nil {
		t.Fatalf("decode native-moved .ics: %v", err)
	}
	movedMaster := findMasterEventComponent(movedCal)
	if appleLoc := movedMaster.Props.Get(propAppleStructuredLocation); appleLoc == nil || !strings.Contains(appleLoc.Value, "geo:37.331800,-122.031200") {
		t.Errorf("X-APPLE-STRUCTURED-LOCATION lost during native MOVE: %+v", appleLoc)
	}

	// Part C: iCloud CALDAV:no-uid-conflict fallback (MOVE disabled + unique UID enforced across calendars).
	pod.setDisableMove(true)
	pod.setEnforceUniqueUID(true)
	logBuf.Reset()

	fbSrc := moveRes.DestinationEventPath
	fbRes, err := svc.MoveEvent(ctx, MoveEventRequest{
		EventPath:               fbSrc,
		DestinationCalendarPath: "/123456/calendars/home/",
	})
	if err != nil {
		t.Fatalf("MoveEvent(no-uid-conflict fallback) error: %v", err)
	}
	if !fbRes.Moved || fbRes.DryRun || fbRes.Method != "copy_new_uid_delete" || !fbRes.UIDReassigned {
		t.Fatalf("unexpected fallback MoveEventResult: %+v", fbRes)
	}
	if fbRes.Event == nil || fbRes.Event.UID == "" || fbRes.Event.UID == "move-rich-uid" {
		t.Fatalf("expected fresh reassigned UID, got %+v", fbRes.Event)
	}
	wantDestPath := "/123456/calendars/home/" + fbRes.Event.UID + ".ics"
	if fbRes.DestinationEventPath != wantDestPath {
		t.Errorf("DestinationEventPath = %q, want %q", fbRes.DestinationEventPath, wantDestPath)
	}
	if _, exists := pod.getObject(fbSrc); exists {
		t.Fatal("source event should be deleted after fallback destination write succeeds")
	}

	fbRaw, exists := pod.getObject(fbRes.DestinationEventPath)
	if !exists {
		t.Fatalf("fallback destination event missing at %q", fbRes.DestinationEventPath)
	}
	fbVEvents := countVEvents(t, fbRaw)
	if len(fbVEvents) != 2 {
		t.Fatalf("expected 2 VEVENTs (master + override) after fallback move, got %d:\n%s", len(fbVEvents), fbRaw)
	}
	for i, ve := range fbVEvents {
		if gotUID := propTextValue(ve, ical.PropUID); gotUID != fbRes.Event.UID {
			t.Errorf("fallback VEVENT[%d] UID = %q, want reassigned UID %q", i, gotUID, fbRes.Event.UID)
		}
	}
	fbCal, err := ical.NewDecoder(strings.NewReader(fbRaw)).Decode()
	if err != nil {
		t.Fatalf("decode fallback-moved .ics: %v", err)
	}
	fbMaster := findMasterEventComponent(fbCal)
	if fbMaster == nil {
		t.Fatal("missing master VEVENT after fallback move")
	}
	if appleLoc := fbMaster.Props.Get(propAppleStructuredLocation); appleLoc == nil ||
		!strings.Contains(appleLoc.Value, "geo:37.331800,-122.031200") ||
		appleLoc.Params.Get("X-TITLE") != "Infinite Loop" {
		t.Errorf("X-APPLE-STRUCTURED-LOCATION lost/mangled during fallback move: %+v", appleLoc)
	}
	if alarms := extractAlarms(fbMaster); len(alarms) != 1 || alarms[0] != "-PT15M" {
		t.Errorf("VALARM lost during fallback move: got %v, want [-PT15M]", alarms)
	}
	if len(fbRes.Event.Overrides) != 1 || fbRes.Event.Overrides[0].Summary != "Infinite Loop Sync (Moved to Wed)" {
		t.Errorf("RECURRENCE-ID override not preserved during fallback move: %+v", fbRes.Event.Overrides)
	}

	fbLogs := logBuf.String()
	for _, want := range []string{
		"caldav MOVE failed; falling back to copy-delete",
		"caldav move destination PUT returned 412; retrying with fresh UID",
		"no-uid-conflict",
	} {
		if !strings.Contains(fbLogs, want) {
			t.Errorf("expected fallback warning log to contain %q, got:\n%s", want, fbLogs)
		}
	}

	// Part D: Mid-flight source conflict during copy-delete cleans up destination copy and returns ErrConflict.
	conflictSrc := fbRes.DestinationEventPath
	origConflictRaw, _ := pod.getObject(conflictSrc)
	pod.setAfterGetOnce(func(path string) {
		if path == conflictSrc {
			pod.setObject(conflictSrc, strings.Replace(origConflictRaw, "Infinite Loop Sync", "Concurrent Remote Edit", 1))
		}
	})
	if _, err := svc.MoveEvent(ctx, MoveEventRequest{
		EventPath:               conflictSrc,
		DestinationCalendarPath: "/123456/calendars/work/",
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("MoveEvent(mid-flight copy-delete conflict) error = %v, want ErrConflict", err)
	}
	afterConflictRaw, exists := pod.getObject(conflictSrc)
	if !exists || !strings.Contains(afterConflictRaw, "Concurrent Remote Edit") {
		t.Fatalf("source event should remain intact with concurrent edit after conflict; exists=%v", exists)
	}
	if leftovers := pod.objectPathsWithPrefix("/123456/calendars/work/"); len(leftovers) != 0 {
		t.Errorf("expected destination copy to be cleaned up on mid-flight source conflict, found leftovers: %v", leftovers)
	}
}

func TestRecurrenceOverrideSequenceMetadataAndDSTCrossing(t *testing.T) {
	svc, _, pod, _ := newTestHarness(t, false)
	ctx := context.Background()

	// Part A: Override metadata (Status, Transparency, Description, multiple Alarms) and monotonic SEQUENCE.
	created, err := svc.CreateEvent(ctx, CreateEventRequest{
		CalendarPath: "/123456/calendars/work/",
		Summary:      "Weekly Check-in",
		Start:        "2026-09-07T14:00:00-04:00",
		End:          "2026-09-07T14:30:00-04:00",
		Timezone:     "America/New_York",
		RRule:        "FREQ=WEEKLY;BYDAY=MO",
	})
	if err != nil {
		t.Fatalf("CreateEvent(recurring) error: %v", err)
	}
	if created.Sequence != 0 {
		t.Fatalf("initial master Sequence = %d, want 0", created.Sequence)
	}

	targetRecID := "2026-09-14T14:00:00-04:00"
	if _, err := svc.UpdateEvent(ctx, UpdateEventRequest{
		EventPath:           created.EventPath,
		RecurrenceID:        targetRecID,
		Summary:             strPtr("Weekly Check-in (Extended)"),
		Description:         strPtr("Agenda: Q3 roadmap"),
		Status:              strPtr("TENTATIVE"),
		Transparency:        strPtr("free"),
		ReminderMinutesList: []int{30, 5},
	}); err != nil {
		t.Fatalf("first UpdateEvent(RecurrenceID) error: %v", err)
	}

	detail1, err := svc.GetEvent(ctx, GetEventRequest{EventPath: created.EventPath})
	if err != nil {
		t.Fatalf("GetEvent() after 1st override patch error: %v", err)
	}
	if detail1.Sequence != 0 {
		t.Errorf("master Sequence after 1st override patch = %d, want 0", detail1.Sequence)
	}
	if len(detail1.Overrides) != 1 {
		t.Fatalf("expected 1 override, got %+v", detail1.Overrides)
	}
	ov1 := detail1.Overrides[0]
	if ov1.Sequence != 1 {
		t.Errorf("Overrides[0].Sequence = %d, want 1", ov1.Sequence)
	}
	if ov1.Summary != "Weekly Check-in (Extended)" ||
		ov1.Status != "TENTATIVE" ||
		ov1.Transparency != "TRANSPARENT" ||
		ov1.Description != "Agenda: Q3 roadmap" {
		t.Errorf("unexpected override metadata: %+v", ov1)
	}
	if len(ov1.Alarms) != 2 || ov1.Alarms[0] != "-PT30M" || ov1.Alarms[1] != "-PT5M" {
		t.Errorf("Overrides[0].Alarms = %v, want [-PT30M -PT5M]", ov1.Alarms)
	}

	// Patch the same occurrence a second time -> Override Sequence increments to 2.
	if _, err := svc.UpdateEvent(ctx, UpdateEventRequest{
		EventPath:    created.EventPath,
		RecurrenceID: targetRecID,
		Status:       strPtr("CONFIRMED"),
	}); err != nil {
		t.Fatalf("second UpdateEvent(RecurrenceID) error: %v", err)
	}
	detail2, err := svc.GetEvent(ctx, GetEventRequest{EventPath: created.EventPath})
	if err != nil {
		t.Fatalf("GetEvent() after 2nd override patch error: %v", err)
	}
	if detail2.Sequence != 0 {
		t.Errorf("master Sequence after 2nd override patch = %d, want 0", detail2.Sequence)
	}
	if len(detail2.Overrides) != 1 || detail2.Overrides[0].Sequence != 2 || detail2.Overrides[0].Status != "CONFIRMED" {
		t.Errorf("unexpected override after 2nd patch: %+v", detail2.Overrides)
	}

	// Exclude a different date via EXDATE -> bumps master Sequence to 1.
	if _, err := svc.DeleteEvent(ctx, DeleteEventRequest{
		EventPath:    created.EventPath,
		RecurrenceID: "2026-09-21T14:00:00-04:00",
	}); err != nil {
		t.Fatalf("DeleteEvent(EXDATE) error: %v", err)
	}
	detailAfterEx, err := svc.GetEvent(ctx, GetEventRequest{EventPath: created.EventPath})
	if err != nil {
		t.Fatalf("GetEvent() after EXDATE error: %v", err)
	}
	if detailAfterEx.Sequence != 1 {
		t.Errorf("master Sequence after EXDATE = %d, want 1", detailAfterEx.Sequence)
	}

	// Patch the override a third time -> Override Sequence becomes 3 (monotonic max(master=1, override=2)+1).
	if _, err := svc.UpdateEvent(ctx, UpdateEventRequest{
		EventPath:    created.EventPath,
		RecurrenceID: targetRecID,
		Description:  strPtr("Agenda: Q3 roadmap + budget"),
	}); err != nil {
		t.Fatalf("third UpdateEvent(RecurrenceID) error: %v", err)
	}
	detail3, err := svc.GetEvent(ctx, GetEventRequest{EventPath: created.EventPath})
	if err != nil {
		t.Fatalf("GetEvent() after 3rd override patch error: %v", err)
	}
	if detail3.Sequence != 1 {
		t.Errorf("master Sequence after 3rd override patch = %d, want 1", detail3.Sequence)
	}
	if len(detail3.Overrides) != 1 || detail3.Overrides[0].Sequence != 3 {
		t.Errorf("Overrides[0].Sequence after 3rd patch = %+v, want Sequence=3", detail3.Overrides)
	}

	// Advance master Sequence past override (1 -> 4), then patch override -> jumps to max(4, 3)+1 = 5.
	for i := 0; i < 3; i++ {
		if _, err := svc.UpdateEvent(ctx, UpdateEventRequest{
			EventPath: created.EventPath,
			Summary:   strPtr(fmt.Sprintf("Weekly Check-in v%d", i+2)),
		}); err != nil {
			t.Fatalf("master UpdateEvent #%d error: %v", i+1, err)
		}
	}
	if _, err := svc.UpdateEvent(ctx, UpdateEventRequest{
		EventPath:    created.EventPath,
		RecurrenceID: targetRecID,
		Location:     strPtr("Boardroom B"),
	}); err != nil {
		t.Fatalf("fourth UpdateEvent(RecurrenceID) error: %v", err)
	}
	detail4, err := svc.GetEvent(ctx, GetEventRequest{EventPath: created.EventPath})
	if err != nil {
		t.Fatalf("GetEvent() after 4th override patch error: %v", err)
	}
	if detail4.Sequence != 4 {
		t.Errorf("master Sequence = %d, want 4", detail4.Sequence)
	}
	if len(detail4.Overrides) != 1 || detail4.Overrides[0].Sequence != 5 {
		t.Errorf("Overrides[0].Sequence after master overtake = %+v, want Sequence=5", detail4.Overrides)
	}

	// Part B: DST-crossing recurrence preserves local wall-clock 09:00-09:30 across March 8, 2026 spring-forward.
	dstICS := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"PRODID:-//Test//EN",
		"BEGIN:VEVENT",
		"UID:dst-weekly-ny",
		"DTSTAMP:20260101T000000Z",
		"DTSTART;TZID=America/New_York:20260302T090000",
		"DTEND;TZID=America/New_York:20260302T093000",
		"RRULE:FREQ=WEEKLY;BYDAY=MO",
		"SUMMARY:DST Wall-Clock Standup",
		"END:VEVENT",
		"END:VCALENDAR",
		"",
	}, "\r\n")
	pod.setObject("/123456/calendars/home/dst-weekly.ics", dstICS)

	dstRes, err := svc.ListEvents(ctx, ListEventsRequest{
		CalendarPath: "/123456/calendars/home/",
		Start:        "2026-03-01",
		End:          "2026-03-15",
		Timezone:     "America/New_York",
	})
	if err != nil {
		t.Fatalf("ListEvents(DST crossing) error: %v", err)
	}
	if len(dstRes.Events) != 2 {
		t.Fatalf("expected 2 DST-crossing occurrences, got %d: %+v", len(dstRes.Events), dstRes.Events)
	}
	if dstRes.Events[0].Start != "2026-03-02T09:00:00-05:00" || dstRes.Events[0].End != "2026-03-02T09:30:00-05:00" {
		t.Errorf("pre-DST occurrence = (%s .. %s), want (2026-03-02T09:00:00-05:00 .. 2026-03-02T09:30:00-05:00)", dstRes.Events[0].Start, dstRes.Events[0].End)
	}
	if dstRes.Events[1].Start != "2026-03-09T09:00:00-04:00" || dstRes.Events[1].End != "2026-03-09T09:30:00-04:00" {
		t.Errorf("post-DST occurrence = (%s .. %s), want (2026-03-09T09:00:00-04:00 .. 2026-03-09T09:30:00-04:00)", dstRes.Events[1].Start, dstRes.Events[1].End)
	}
}

func TestDeleteCalendarGuardsAndExecution(t *testing.T) {
	svc, _, pod, _ := newTestHarness(t, false)
	ctx := context.Background()

	// Add a read-only calendar and seed an event in Work to verify child cleanup.
	pod.mu.Lock()
	pod.calendars = append(pod.calendars, mockCalendarCollection{
		Path:                  "/123456/calendars/holidays/",
		Name:                  "Subscribed Holidays",
		ReadOnly:              true,
		SupportedComponentSet: []string{"VEVENT"},
	})
	pod.mu.Unlock()
	pod.setObject("/123456/calendars/work/work-item.ics", simpleTimedEventICS(
		"work-item-uid", "Work Item", "20260901T100000Z", "20260901T110000Z",
	))

	// 1. DryRun=true works (including under ReadOnly=true) and returns metadata without deleting.
	dryRes, err := svc.DeleteCalendar(ctx, DeleteCalendarRequest{
		CalendarPath: "/123456/calendars/work/",
		DryRun:       true,
	})
	if err != nil {
		t.Fatalf("DeleteCalendar(DryRun=true) error: %v", err)
	}
	if dryRes.Deleted || !dryRes.DryRun || dryRes.CalendarPath != "/123456/calendars/work/" || dryRes.CalendarName != "Work" || dryRes.ReadOnly {
		t.Errorf("unexpected DeleteCalendar(DryRun) result: %+v", dryRes)
	}

	roCfg := svc.cfg
	roCfg.ReadOnly = true
	roSvc := NewService(roCfg, WithRetryBackoff(0))
	roDryRes, err := roSvc.DeleteCalendar(ctx, DeleteCalendarRequest{
		CalendarPath: "/123456/calendars/work/",
		DryRun:       true,
	})
	if err != nil {
		t.Fatalf("DeleteCalendar(DryRun=true under ReadOnly=true) error: %v", err)
	}
	if roDryRes.Deleted || !roDryRes.DryRun || roDryRes.CalendarName != "Work" {
		t.Errorf("unexpected ReadOnly DryRun DeleteCalendar result: %+v", roDryRes)
	}

	// 2. ReadOnly=true blocks DeleteCalendar when DryRun=false.
	if _, err := roSvc.DeleteCalendar(ctx, DeleteCalendarRequest{
		CalendarPath:        "/123456/calendars/work/",
		ConfirmCalendarName: "Work",
	}); !errors.Is(err, ErrReadOnly) {
		t.Errorf("DeleteCalendar under ReadOnly=true error = %v, want ErrReadOnly", err)
	}

	// 3. Missing or mismatched ConfirmCalendarName fails cleanly.
	if _, err := svc.DeleteCalendar(ctx, DeleteCalendarRequest{
		CalendarPath: "/123456/calendars/work/",
	}); err == nil {
		t.Error("expected DeleteCalendar with empty ConfirmCalendarName to fail")
	}
	if _, err := svc.DeleteCalendar(ctx, DeleteCalendarRequest{
		CalendarPath:        "/123456/calendars/work/",
		ConfirmCalendarName: "NotWork",
	}); err == nil {
		t.Error("expected DeleteCalendar with mismatched ConfirmCalendarName to fail")
	}

	// 4. Deleting a ReadOnly calendar fails cleanly.
	if _, err := svc.DeleteCalendar(ctx, DeleteCalendarRequest{
		CalendarPath:        "/123456/calendars/holidays/",
		ConfirmCalendarName: "Subscribed Holidays",
	}); err == nil {
		t.Error("expected DeleteCalendar on ReadOnly calendar to fail")
	}

	// 5. Valid case-insensitive ConfirmCalendarName deletes Work and removes it from ListCalendars.
	delRes, err := svc.DeleteCalendar(ctx, DeleteCalendarRequest{
		CalendarPath:        "/123456/calendars/work/",
		ConfirmCalendarName: "wOrK",
	})
	if err != nil {
		t.Fatalf("DeleteCalendar(Work) error: %v", err)
	}
	if !delRes.Deleted || delRes.DryRun || delRes.CalendarPath != "/123456/calendars/work/" || delRes.CalendarName != "Work" || delRes.ReadOnly {
		t.Errorf("unexpected DeleteCalendar(Work) result: %+v", delRes)
	}
	if _, exists := pod.getObject("/123456/calendars/work/work-item.ics"); exists {
		t.Error("expected child objects under deleted Work calendar to be removed")
	}

	calsAfter, err := svc.ListCalendars(ctx)
	if err != nil {
		t.Fatalf("ListCalendars() after deleting Work error: %v", err)
	}
	if len(calsAfter) != 2 {
		t.Fatalf("expected 2 calendars remaining (Home + Subscribed Holidays), got %d: %+v", len(calsAfter), calsAfter)
	}
	for _, c := range calsAfter {
		if c.Path == "/123456/calendars/work/" {
			t.Errorf("deleted Work calendar still returned by ListCalendars: %+v", calsAfter)
		}
	}

	// 6. Attempting to delete Home afterwards fails because it is the last remaining writable calendar.
	if _, err := svc.DeleteCalendar(ctx, DeleteCalendarRequest{
		CalendarPath:        "/123456/calendars/home/",
		ConfirmCalendarName: "Home",
	}); err == nil {
		t.Fatal("expected DeleteCalendar on last remaining writable calendar (Home) to fail")
	}
	calsFinal, err := svc.ListCalendars(ctx)
	if err != nil {
		t.Fatalf("ListCalendars() final error: %v", err)
	}
	foundHome := false
	for _, c := range calsFinal {
		if c.Path == "/123456/calendars/home/" {
			foundHome = true
		}
	}
	if !foundHome {
		t.Errorf("Home calendar should still exist after guarded delete attempt: %+v", calsFinal)
	}
}

func TestGetEvent404DoesNotTriggerPodRediscovery(t *testing.T) {
	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc, disc, _, _ := newTestHarness(t, false, WithLogger(logger))
	ctx := context.Background()

	// Warm the cached pod session.
	if _, err := svc.ListCalendars(ctx); err != nil {
		t.Fatalf("ListCalendars() warm-up error: %v", err)
	}
	discHitsBefore := disc.propfindHits.Load()

	// Fetching a deleted/missing .ics object returns 404 without triggering pod rediscovery.
	_, err := svc.GetEvent(ctx, GetEventRequest{EventPath: "/123456/calendars/home/does-not-exist.ics"})
	if err == nil {
		t.Fatal("expected GetEvent() on missing path to fail with 404")
	}
	if disc.propfindHits.Load() != discHitsBefore {
		t.Errorf("404 on GetEvent triggered pod rediscovery (PROPFIND hits went from %d to %d)", discHitsBefore, disc.propfindHits.Load())
	}
	if strings.Contains(logBuf.String(), "caldav_pod_rediscovery_triggered") {
		t.Errorf("unexpected pod rediscovery log on 404 GetEvent:\n%s", logBuf.String())
	}
}
