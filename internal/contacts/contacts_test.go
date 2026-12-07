package contacts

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

	"github.com/AdrianBinDC/icloud-mcp/internal/config"
	"github.com/AdrianBinDC/icloud-mcp/internal/httpx"
	"github.com/emersion/go-vcard"
)

const (
	testEmail       = "alice@icloud.com"
	testAppPassword = "test-app-password"
	testHomeSetPath = "/123456789/carddavhome/"
	testBookPath    = "/123456789/carddavhome/card/"
)

type storedCard struct {
	raw     string
	etag    string
	modTime time.Time
}

type mockPodServer struct {
	server *httptest.Server

	mu                 sync.Mutex
	cards              map[string]storedCard
	books              []AddressBook
	nextStatusErr      int
	nextErrBody        string
	noETagOnPut        bool
	rejectScopedProps  bool
	getContentType     string
	omitGetContentType bool
	bookErrors         map[string]int
	lastPutIfMatch     string
	lastPutIfNoneMatch string
	lastDelIfMatch     string
	writeCount         atomic.Int32
	requestCount       atomic.Int32
	etagSeq            int
}

func newMockPodServer(t *testing.T, books []AddressBook) *mockPodServer {
	t.Helper()
	if len(books) == 0 {
		books = []AddressBook{
			{Path: testBookPath, Name: "Contacts", Description: "Default iCloud Address Book"},
		}
	}
	m := &mockPodServer{
		cards:      make(map[string]storedCard),
		books:      books,
		bookErrors: make(map[string]int),
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.serveHTTP))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockPodServer) seedCard(path, raw string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.etagSeq++
	m.cards[path] = storedCard{
		raw:     raw,
		etag:    fmt.Sprintf(`"etag-%d"`, m.etagSeq),
		modTime: time.Now().UTC(),
	}
}

func (m *mockPodServer) rawCard(path string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.cards[path]
	return c.raw, ok
}

func (m *mockPodServer) setNextError(status int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextStatusErr = status
	m.nextErrBody = ""
}

func (m *mockPodServer) setNextErrorWithBody(status int, body string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nextStatusErr = status
	m.nextErrBody = body
}

func (m *mockPodServer) host() string {
	u, _ := url.Parse(m.server.URL)
	return u.Host
}

func (m *mockPodServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	m.requestCount.Add(1)

	user, pass, ok := r.BasicAuth()
	if !ok || user != testEmail || pass != testAppPassword {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	m.mu.Lock()
	if m.nextStatusErr != 0 {
		code := m.nextStatusErr
		body := m.nextErrBody
		m.nextStatusErr = 0
		m.nextErrBody = ""
		m.mu.Unlock()
		if body != "" {
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		}
		w.WriteHeader(code)
		if body != "" {
			_, _ = io.WriteString(w, body)
		}
		return
	}
	m.mu.Unlock()

	switch r.Method {
	case "PROPFIND":
		if r.URL.Path == testHomeSetPath {
			m.handlePropFindHomeSet(w)
			return
		}
		w.WriteHeader(http.StatusNotFound)

	case "REPORT":
		reqBody, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		bookErr := m.bookErrors[r.URL.Path]
		rejectScoped := m.rejectScopedProps
		m.mu.Unlock()
		if bookErr != 0 {
			w.WriteHeader(bookErr)
			return
		}
		if rejectScoped && !strings.Contains(string(reqBody), "allprop") && strings.Contains(string(reqBody), "<prop") {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		m.handleReportAddressBook(w, r.URL.Path)

	case http.MethodGet:
		m.mu.Lock()
		c, exists := m.cards[r.URL.Path]
		ct := m.getContentType
		omitCT := m.omitGetContentType
		m.mu.Unlock()
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if !omitCT {
			if ct == "" {
				ct = "text/vcard; charset=utf-8"
			}
			w.Header().Set("Content-Type", ct)
		}
		w.Header().Set("ETag", c.etag)
		w.Header().Set("Last-Modified", c.modTime.UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, c.raw)

	case http.MethodPut:
		m.writeCount.Add(1)
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		ifMatch := strings.TrimSpace(r.Header.Get("If-Match"))
		ifNoneMatch := strings.TrimSpace(r.Header.Get("If-None-Match"))

		m.mu.Lock()
		m.lastPutIfMatch = ifMatch
		m.lastPutIfNoneMatch = ifNoneMatch
		existing, existed := m.cards[r.URL.Path]
		if ifNoneMatch == "*" && existed {
			m.mu.Unlock()
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		if ifMatch != "" && ifMatch != "*" {
			// Enforce strict RFC 7232 quoted ETag check just like iCloud CardDAV.
			if !strings.HasPrefix(ifMatch, `"`) || !strings.HasSuffix(ifMatch, `"`) {
				m.mu.Unlock()
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			if existed && existing.etag != "" && ifMatch != existing.etag {
				m.mu.Unlock()
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
		}
		m.etagSeq++
		etag := fmt.Sprintf(`"etag-%d"`, m.etagSeq)
		m.cards[r.URL.Path] = storedCard{
			raw:     string(body),
			etag:    etag,
			modTime: time.Now().UTC(),
		}
		omitETag := m.noETagOnPut
		m.mu.Unlock()
		if !omitETag {
			w.Header().Set("ETag", etag)
		}
		if existed {
			w.WriteHeader(http.StatusNoContent)
		} else {
			w.WriteHeader(http.StatusCreated)
		}

	case http.MethodDelete:
		m.writeCount.Add(1)
		ifMatch := strings.TrimSpace(r.Header.Get("If-Match"))
		m.mu.Lock()
		m.lastDelIfMatch = ifMatch
		existing, exists := m.cards[r.URL.Path]
		if !exists {
			m.mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if ifMatch != "" && ifMatch != "*" {
			if !strings.HasPrefix(ifMatch, `"`) || !strings.HasSuffix(ifMatch, `"`) || (existing.etag != "" && ifMatch != existing.etag) {
				m.mu.Unlock()
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
		}
		delete(m.cards, r.URL.Path)
		m.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)

	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (m *mockPodServer) handlePropFindHomeSet(w http.ResponseWriter) {
	m.mu.Lock()
	books := append([]AddressBook(nil), m.books...)
	m.mu.Unlock()

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?>`)
	b.WriteString(`<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav">`)
	// Include the home-set collection itself (not an addressbook) to ensure filtering works.
	b.WriteString(`<D:response><D:href>` + testHomeSetPath + `</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
	for _, book := range books {
		b.WriteString(`<D:response>`)
		b.WriteString(`<D:href>` + book.Path + `</D:href>`)
		b.WriteString(`<D:propstat><D:prop>`)
		b.WriteString(`<D:resourcetype><D:collection/><C:addressbook/></D:resourcetype>`)
		b.WriteString(`<D:displayname>` + xmlEscape(book.Name) + `</D:displayname>`)
		if book.Description != "" {
			b.WriteString(`<C:addressbook-description>` + xmlEscape(book.Description) + `</C:addressbook-description>`)
		}
		if book.ReadOnly {
			b.WriteString(`<D:current-user-privilege-set><D:privilege><D:read/></D:privilege></D:current-user-privilege-set>`)
		}
		b.WriteString(`</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>`)
		b.WriteString(`</D:response>`)
	}
	b.WriteString(`</D:multistatus>`)

	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = io.WriteString(w, b.String())
}

func (m *mockPodServer) handleReportAddressBook(w http.ResponseWriter, bookPath string) {
	prefix := strings.TrimRight(bookPath, "/") + "/"
	m.mu.Lock()
	defer m.mu.Unlock()

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?>`)
	b.WriteString(`<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav">`)
	for p, c := range m.cards {
		if !strings.HasPrefix(p, prefix) {
			continue
		}
		b.WriteString(`<D:response>`)
		b.WriteString(`<D:href>` + xmlEscape(p) + `</D:href>`)
		b.WriteString(`<D:propstat><D:prop>`)
		b.WriteString(`<D:getetag>` + xmlEscape(c.etag) + `</D:getetag>`)
		b.WriteString(`<D:getlastmodified>` + c.modTime.UTC().Format(http.TimeFormat) + `</D:getlastmodified>`)
		b.WriteString(`<C:address-data>` + xmlEscape(c.raw) + `</C:address-data>`)
		b.WriteString(`</D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>`)
		b.WriteString(`</D:response>`)
	}
	b.WriteString(`</D:multistatus>`)

	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	_, _ = io.WriteString(w, b.String())
}

type mockDiscoveryServer struct {
	server *httptest.Server

	mu            sync.RWMutex
	targetPodURL  string
	principalHits atomic.Int32
	homeSetHits   atomic.Int32
}

func newMockDiscoveryServer(t *testing.T, initialPodURL string) *mockDiscoveryServer {
	t.Helper()
	d := &mockDiscoveryServer{targetPodURL: initialPodURL}
	d.server = httptest.NewServer(http.HandlerFunc(d.serveHTTP))
	t.Cleanup(d.server.Close)
	return d
}

func (d *mockDiscoveryServer) setTargetPodURL(podURL string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.targetPodURL = podURL
}

func (d *mockDiscoveryServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	user, pass, ok := r.BasicAuth()
	if !ok || user != testEmail || pass != testAppPassword {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.Method != "PROPFIND" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}

	switch r.URL.Path {
	case "/":
		d.principalHits.Add(1)
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:">
  <D:response>
    <D:href>/</D:href>
    <D:propstat>
      <D:prop>
        <D:current-user-principal>
          <D:href>/123456789/principal/</D:href>
        </D:current-user-principal>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`)

	case "/123456789/principal/":
		d.homeSetHits.Add(1)
		d.mu.RLock()
		podURL := strings.TrimRight(d.targetPodURL, "/")
		d.mu.RUnlock()
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?>
<D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav">
  <D:response>
    <D:href>/123456789/principal/</D:href>
    <D:propstat>
      <D:prop>
        <C:addressbook-home-set>
          <D:href>%s%s</D:href>
        </C:addressbook-home-set>
      </D:prop>
      <D:status>HTTP/1.1 200 OK</D:status>
    </D:propstat>
  </D:response>
</D:multistatus>`, podURL, testHomeSetPath))

	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

func testConfig(discoveryURL string, readOnly bool) config.Config {
	return config.Config{
		Email:       testEmail,
		AppPassword: testAppPassword,
		CardDAVURL:  discoveryURL,
		OpTimeout:   5 * time.Second,
		ReadOnly:    readOnly,
	}
}

func strPtr(s string) *string { return &s }

func TestPodDiscoveryCachingAndRediscoveryOnError(t *testing.T) {
	pod1 := newMockPodServer(t, []AddressBook{
		{Path: testBookPath, Name: "Pod1 Contacts"},
	})
	pod2 := newMockPodServer(t, []AddressBook{
		{Path: testBookPath, Name: "Pod2 Contacts"},
	})
	disc := newMockDiscoveryServer(t, pod1.server.URL)

	svc := NewService(testConfig(disc.server.URL, false))
	if svc.PodHost() != "" {
		t.Fatalf("expected empty PodHost before lazy discovery, got %q", svc.PodHost())
	}

	ctx := context.Background()

	// 1. First call discovers pod1.
	books, err := svc.ListAddressBooks(ctx)
	if err != nil {
		t.Fatalf("first ListAddressBooks failed: %v", err)
	}
	if len(books) != 1 || books[0].Name != "Pod1 Contacts" {
		t.Fatalf("unexpected books from pod1: %+v", books)
	}
	if svc.PodHost() != pod1.host() {
		t.Fatalf("expected PodHost %q, got %q", pod1.host(), svc.PodHost())
	}
	if disc.principalHits.Load() != 1 || disc.homeSetHits.Load() != 1 {
		t.Fatalf("expected 1 discovery round-trip, got principal=%d homeSet=%d",
			disc.principalHits.Load(), disc.homeSetHits.Load())
	}

	// 2. Second call uses cached pod1 without re-hitting discovery server.
	books, err = svc.ListAddressBooks(ctx)
	if err != nil {
		t.Fatalf("cached ListAddressBooks failed: %v", err)
	}
	if len(books) != 1 || books[0].Name != "Pod1 Contacts" {
		t.Fatalf("unexpected cached books: %+v", books)
	}
	if disc.principalHits.Load() != 1 || disc.homeSetHits.Load() != 1 {
		t.Fatalf("expected cached session (no new discovery hits), got principal=%d homeSet=%d",
			disc.principalHits.Load(), disc.homeSetHits.Load())
	}

	// 3. Simulate pod1 returning 503 while discovery now routes to pod2.
	pod1.setNextError(http.StatusServiceUnavailable)
	disc.setTargetPodURL(pod2.server.URL)

	books, err = svc.ListAddressBooks(ctx)
	if err != nil {
		t.Fatalf("ListAddressBooks after pod migration failed: %v", err)
	}
	if len(books) != 1 || books[0].Name != "Pod2 Contacts" {
		t.Fatalf("expected books from pod2 after re-discovery, got %+v", books)
	}
	if svc.PodHost() != pod2.host() {
		t.Fatalf("expected updated PodHost %q, got %q", pod2.host(), svc.PodHost())
	}
	if disc.principalHits.Load() != 2 || disc.homeSetHits.Load() != 2 {
		t.Fatalf("expected 2 discovery round-trips after reset, got principal=%d homeSet=%d",
			disc.principalHits.Load(), disc.homeSetHits.Load())
	}

	// 4. Verify 401 on cached pod also triggers one-time re-discovery.
	pod2.setNextError(http.StatusUnauthorized)
	books, err = svc.ListAddressBooks(ctx)
	if err != nil {
		t.Fatalf("ListAddressBooks after 401 retry failed: %v", err)
	}
	if len(books) != 1 || books[0].Name != "Pod2 Contacts" {
		t.Fatalf("unexpected books after 401 retry: %+v", books)
	}
	if disc.principalHits.Load() != 3 {
		t.Fatalf("expected 3rd discovery round-trip on 401, got %d", disc.principalHits.Load())
	}
}

func TestCreateContactVCard30(t *testing.T) {
	pod := newMockPodServer(t, nil)
	disc := newMockDiscoveryServer(t, pod.server.URL)
	svc := NewService(testConfig(disc.server.URL, false))

	ctx := context.Background()
	created, err := svc.CreateContact(ctx, CreateContactRequest{
		GivenName:    "Jane",
		FamilyName:   "Doe",
		Organization: "Acme Corp",
		Title:        "Principal Engineer",
		Emails: []LabeledValue{
			{Type: "work", Value: "jane@acme.example"},
		},
		Phones: []LabeledValue{
			{Type: "cell", Value: "(555) 123-4567"},
		},
		Addresses: []PostalAddress{
			{Type: "work", Street: "123 Main St", City: "Cupertino", Region: "CA", PostalCode: "95014", Country: "USA"},
		},
		Birthday: "1990-05-15",
		URLs:     []string{"https://acme.example/jane"},
		Note:     "Met at conference",
	})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	if created.UID == "" {
		t.Fatal("expected generated UID")
	}
	if created.FullName != "Jane Doe" {
		t.Fatalf("expected computed FullName 'Jane Doe', got %q", created.FullName)
	}
	if !strings.HasPrefix(created.ContactPath, testBookPath) || !strings.HasSuffix(created.ContactPath, created.UID+".vcf") {
		t.Fatalf("unexpected ContactPath %q", created.ContactPath)
	}

	raw, ok := pod.rawCard(created.ContactPath)
	if !ok {
		t.Fatalf("contact not stored at %q", created.ContactPath)
	}

	// Verify raw vCard 3.0 compliance required by iCloud CardDAV.
	for _, mustContain := range []string{
		"BEGIN:VCARD",
		"VERSION:3.0",
		"PRODID:-//icloud-mcp//EN",
		"UID:" + created.UID,
		"FN:Jane Doe",
		"N:Doe;Jane;;;",
		"ORG:Acme Corp",
		"TITLE:Principal Engineer",
		"BDAY:1990-05-15",
		"NOTE:Met at conference",
		"REV:",
		"END:VCARD",
	} {
		if !strings.Contains(raw, mustContain) {
			t.Errorf("stored vCard missing %q:\n%s", mustContain, raw)
		}
	}

	// Verify round-trip decoding with go-vcard.
	decoded, err := vcard.NewDecoder(strings.NewReader(raw)).Decode()
	if err != nil {
		t.Fatalf("decode stored vCard: %v", err)
	}
	if decoded.Value(vcard.FieldVersion) != "3.0" {
		t.Errorf("expected VERSION 3.0, got %q", decoded.Value(vcard.FieldVersion))
	}
	if decoded.Value(vcard.FieldFormattedName) != "Jane Doe" {
		t.Errorf("expected FN 'Jane Doe', got %q", decoded.Value(vcard.FieldFormattedName))
	}
	if n := decoded.Name(); n == nil || n.GivenName != "Jane" || n.FamilyName != "Doe" {
		t.Errorf("unexpected decoded N: %+v", n)
	}

	// Also verify org-only contact still emits BOTH FN and structured N:;;;;.
	orgOnly, err := svc.CreateContact(ctx, CreateContactRequest{
		Organization: "Cloud Widgets LLC",
	})
	if err != nil {
		t.Fatalf("CreateContact (org-only) failed: %v", err)
	}
	orgRaw, ok := pod.rawCard(orgOnly.ContactPath)
	if !ok {
		t.Fatalf("org-only contact not stored")
	}
	if !strings.Contains(orgRaw, "FN:Cloud Widgets LLC") || !strings.Contains(orgRaw, "N:;;;;") {
		t.Fatalf("expected FN and empty structured N:;;;; in org-only vCard:\n%s", orgRaw)
	}
}

func TestSearchContactsCaseInsensitiveAndPhoneNormalized(t *testing.T) {
	pod := newMockPodServer(t, nil)
	pod.seedCard(testBookPath+"u1.vcf", strings.Join([]string{
		"BEGIN:VCARD",
		"VERSION:3.0",
		"UID:u1",
		"N:Zebra;Zoe;;;",
		"FN:Zoe Zebra",
		"NICKNAME:Zed",
		"ORG:Beta Labs",
		"EMAIL;TYPE=WORK:zoe@betalabs.example",
		"TEL;TYPE=CELL:(555) 123-4567",
		"NOTE:Likes espresso",
		"END:VCARD",
	}, "\r\n")+"\r\n")

	pod.seedCard(testBookPath+"u2.vcf", strings.Join([]string{
		"BEGIN:VCARD",
		"VERSION:3.0",
		"UID:u2",
		"N:Alpha;Alice;;;",
		"FN:Alice Alpha",
		"ORG:Acme Corp",
		"EMAIL;TYPE=HOME:alice@example.com",
		"TEL;TYPE=WORK:+1 (800) 555-0199",
		"NOTE:Project sponsor",
		"END:VCARD",
	}, "\r\n")+"\r\n")

	pod.seedCard(testBookPath+"u3.vcf", strings.Join([]string{
		"BEGIN:VCARD",
		"VERSION:3.0",
		"UID:u3",
		"N:Middle;Morgan;;;",
		"FN:Morgan Middle",
		"EMAIL;TYPE=WORK:morgan@example.com",
		"TEL;TYPE=HOME:212-555-0000",
		"END:VCARD",
	}, "\r\n")+"\r\n")

	disc := newMockDiscoveryServer(t, pod.server.URL)
	svc := NewService(testConfig(disc.server.URL, false))
	ctx := context.Background()

	// 1. Phone-digits-normalized search: "(555) 123-4567" matches "5551234567".
	res, err := svc.SearchContacts(ctx, SearchContactsRequest{Query: "5551234567"})
	if err != nil {
		t.Fatalf("phone digits search failed: %v", err)
	}
	if len(res.Contacts) != 1 || res.Contacts[0].UID != "u1" {
		t.Fatalf("expected u1 for phone query '5551234567', got %+v", res)
	}

	// 2. Formatted phone query matches international format too.
	res, err = svc.SearchContacts(ctx, SearchContactsRequest{Query: "800-555-0199"})
	if err != nil {
		t.Fatalf("formatted phone search failed: %v", err)
	}
	if len(res.Contacts) != 1 || res.Contacts[0].UID != "u2" {
		t.Fatalf("expected u2 for phone query '800-555-0199', got %+v", res)
	}

	// 3. Case-insensitive matching across EMAIL, ORG, NICKNAME, NOTE.
	for _, tc := range []struct {
		query   string
		wantUID string
	}{
		{"ALICE@EXAMPLE.COM", "u2"},
		{"beta labs", "u1"},
		{"zed", "u1"},
		{"ESPRESSO", "u1"},
		{"sponsor", "u2"},
	} {
		res, err := svc.SearchContacts(ctx, SearchContactsRequest{Query: tc.query})
		if err != nil {
			t.Fatalf("search %q failed: %v", tc.query, err)
		}
		if len(res.Contacts) != 1 || res.Contacts[0].UID != tc.wantUID {
			t.Errorf("search %q: expected UID %q, got %+v", tc.query, tc.wantUID, res)
		}
	}

	// 4. Alphanumeric query with a digit should NOT spuriously match phone numbers.
	res, err = svc.SearchContacts(ctx, SearchContactsRequest{Query: "nobody5"})
	if err != nil {
		t.Fatalf("alphanumeric search failed: %v", err)
	}
	if len(res.Contacts) != 0 {
		t.Fatalf("expected 0 matches for 'nobody5', got %+v", res)
	}

	// 5. Empty query returns all sorted deterministically by FullName, respecting Limit & Offset.
	res, err = svc.SearchContacts(ctx, SearchContactsRequest{Limit: 2})
	if err != nil {
		t.Fatalf("empty search failed: %v", err)
	}
	if len(res.Contacts) != 2 || res.TotalMatched != 3 || !res.HasMore || res.NextOffset != 2 ||
		res.Contacts[0].FullName != "Alice Alpha" || res.Contacts[1].FullName != "Morgan Middle" {
		t.Fatalf("expected deterministic alphabetical top 2 [Alice Alpha, Morgan Middle] with pagination, got %+v", res)
	}

	page2, err := svc.SearchContacts(ctx, SearchContactsRequest{Limit: 2, Offset: res.NextOffset})
	if err != nil {
		t.Fatalf("page 2 search failed: %v", err)
	}
	if len(page2.Contacts) != 1 || page2.TotalMatched != 3 || page2.HasMore || page2.Contacts[0].FullName != "Zoe Zebra" {
		t.Fatalf("expected page 2 [Zoe Zebra], got %+v", page2)
	}
}

func TestGetContactByPathAndUID(t *testing.T) {
	pod := newMockPodServer(t, nil)
	contactPath := testBookPath + "uid-lookup.vcf"
	pod.seedCard(contactPath, strings.Join([]string{
		"BEGIN:VCARD",
		"VERSION:3.0",
		"UID:uid-lookup-123",
		"N:Hopper;Grace;;;",
		"FN:Grace Hopper",
		"item1.EMAIL;TYPE=INTERNET;TYPE=pref:grace@navy.mil",
		"item1.X-ABLabel:Command",
		"END:VCARD",
	}, "\r\n")+"\r\n")

	disc := newMockDiscoveryServer(t, pod.server.URL)
	svc := NewService(testConfig(disc.server.URL, false))
	ctx := context.Background()

	// By direct path.
	byPath, err := svc.GetContact(ctx, GetContactRequest{ContactPath: contactPath})
	if err != nil {
		t.Fatalf("GetContact by path failed: %v", err)
	}
	if byPath.FullName != "Grace Hopper" || byPath.UID != "uid-lookup-123" {
		t.Fatalf("unexpected contact by path: %+v", byPath)
	}
	if len(byPath.Emails) != 1 || byPath.Emails[0].Label != "Command" {
		t.Fatalf("expected Apple X-ABLabel 'Command' on email, got %+v", byPath.Emails)
	}

	// By UID lookup.
	byUID, err := svc.GetContact(ctx, GetContactRequest{UID: "uid-lookup-123"})
	if err != nil {
		t.Fatalf("GetContact by UID failed: %v", err)
	}
	if byUID.ContactPath != contactPath || byUID.FullName != "Grace Hopper" {
		t.Fatalf("unexpected contact by UID: %+v", byUID)
	}
}

func TestUpdateContactNonDestructivePreservesPhotoAndXABLabel(t *testing.T) {
	pod := newMockPodServer(t, nil)
	contactPath := testBookPath + "ada.vcf"
	const photoB64 = "/9j/4AAQSkZJRgABAQAAAQABAAD/2wBDAAgGBgcGBQgHBwcJCQgKDBQNDAsLDBkSEw8U"

	pod.seedCard(contactPath, strings.Join([]string{
		"BEGIN:VCARD",
		"VERSION:3.0",
		"PRODID:-//Apple Inc.//iCloud Web Address Book 2400//EN",
		"UID:ada-uid-001",
		"REV:20250101T000000Z",
		"N:Lovelace;Ada;;;",
		"FN:Ada Lovelace",
		"ORG:Analytical Engine",
		"TITLE:Mathematician",
		"item1.EMAIL;TYPE=INTERNET;TYPE=pref:ada@lovelace.example",
		"item1.X-ABLabel:Research",
		"URL:https://old.example",
		"PHOTO;ENCODING=b;TYPE=JPEG:" + photoB64,
		"X-ABUID:APPLE-CUSTOM-ABUID-999",
		"NOTE:Original note",
		"END:VCARD",
	}, "\r\n")+"\r\n")

	disc := newMockDiscoveryServer(t, pod.server.URL)
	svc := NewService(testConfig(disc.server.URL, false))
	ctx := context.Background()

	// Update FamilyName, Title, Note, and explicitly clear URLs with non-nil empty slice,
	// while leaving Emails (nil), PHOTO, UID, and Apple X-AB* untouched.
	updated, err := svc.UpdateContact(ctx, UpdateContactRequest{
		ContactPath: contactPath,
		FamilyName:  strPtr("King"),
		Title:       strPtr("Countess of Lovelace"),
		Note:        strPtr("Updated note"),
		URLs:        []string{}, // non-nil empty slice => clear URLs
	})
	if err != nil {
		t.Fatalf("UpdateContact failed: %v", err)
	}

	if updated.FullName != "Ada King" {
		t.Fatalf("expected FN recomputed to 'Ada King', got %q", updated.FullName)
	}
	if updated.Title != "Countess of Lovelace" || updated.Note != "Updated note" {
		t.Fatalf("unexpected updated scalar fields: %+v", updated)
	}
	if !updated.HasPhoto {
		t.Fatal("expected HasPhoto to remain true")
	}
	if len(updated.URLs) != 0 {
		t.Fatalf("expected URLs to be cleared by empty slice, got %v", updated.URLs)
	}
	if len(updated.Emails) != 1 || updated.Emails[0].Value != "ada@lovelace.example" || updated.Emails[0].Label != "Research" {
		t.Fatalf("expected untouched email + X-ABLabel to survive, got %+v", updated.Emails)
	}
	if updated.Revision == "20250101T000000Z" || updated.Revision == "" {
		t.Fatalf("expected REV to be refreshed, got %q", updated.Revision)
	}

	// Inspect raw stored vCard bytes directly.
	raw, ok := pod.rawCard(contactPath)
	if !ok {
		t.Fatal("updated contact missing from store")
	}
	for _, mustKeep := range []string{
		"VERSION:3.0",
		"UID:ada-uid-001",
		"FN:Ada King",
		"N:King;Ada;;;",
		"PHOTO;ENCODING=b;TYPE=JPEG:" + photoB64,
		"item1.EMAIL;",
		"item1.X-ABLABEL:Research",
		"X-ABUID:APPLE-CUSTOM-ABUID-999",
		"ORG:Analytical Engine",
		"TITLE:Countess of Lovelace",
		"NOTE:Updated note",
	} {
		if !strings.Contains(raw, mustKeep) {
			t.Errorf("updated raw vCard missing %q:\n%s", mustKeep, raw)
		}
	}
	if strings.Contains(raw, "https://old.example") {
		t.Errorf("expected old URL to be cleared:\n%s", raw)
	}
}

func TestDeleteContactRoundTrip(t *testing.T) {
	pod := newMockPodServer(t, nil)
	disc := newMockDiscoveryServer(t, pod.server.URL)
	svc := NewService(testConfig(disc.server.URL, false))
	ctx := context.Background()

	created, err := svc.CreateContact(ctx, CreateContactRequest{
		GivenName:  "Temp",
		FamilyName: "Contact",
	})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}

	if _, err := svc.GetContact(ctx, GetContactRequest{ContactPath: created.ContactPath}); err != nil {
		t.Fatalf("GetContact before delete failed: %v", err)
	}

	if _, err := svc.DeleteContact(ctx, DeleteContactRequest{
		ContactPath: created.ContactPath,
		ConfirmName: "Temp Contact",
	}); err != nil {
		t.Fatalf("DeleteContact failed: %v", err)
	}

	if _, err := svc.GetContact(ctx, GetContactRequest{ContactPath: created.ContactPath}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
}

func TestReadOnlyBlocksWrites(t *testing.T) {
	pod := newMockPodServer(t, nil)
	contactPath := testBookPath + "ro.vcf"
	pod.seedCard(contactPath, "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:ro-1\r\nN:Read;Only;;;\r\nFN:Only Read\r\nEND:VCARD\r\n")

	disc := newMockDiscoveryServer(t, pod.server.URL)
	svc := NewService(testConfig(disc.server.URL, true))
	ctx := context.Background()

	// Read operations still work.
	if _, err := svc.ListAddressBooks(ctx); err != nil {
		t.Fatalf("ListAddressBooks should succeed in read-only mode: %v", err)
	}
	if _, err := svc.SearchContacts(ctx, SearchContactsRequest{Query: "Only"}); err != nil {
		t.Fatalf("SearchContacts should succeed in read-only mode: %v", err)
	}
	if _, err := svc.GetContact(ctx, GetContactRequest{ContactPath: contactPath}); err != nil {
		t.Fatalf("GetContact should succeed in read-only mode: %v", err)
	}

	// Write operations must be blocked with ErrReadOnly without hitting the server.
	if _, err := svc.CreateContact(ctx, CreateContactRequest{FullName: "Blocked"}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("expected ErrReadOnly on CreateContact, got %v", err)
	}
	if _, err := svc.UpdateContact(ctx, UpdateContactRequest{ContactPath: contactPath, Note: strPtr("Blocked")}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("expected ErrReadOnly on UpdateContact, got %v", err)
	}
	if _, err := svc.DeleteContact(ctx, DeleteContactRequest{ContactPath: contactPath, ConfirmName: "Only Read"}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("expected ErrReadOnly on DeleteContact, got %v", err)
	}
	// DryRun previews MUST succeed in read-only mode without issuing any writes.
	dryUpdate, err := svc.UpdateContact(ctx, UpdateContactRequest{
		ContactPath: contactPath,
		Note:        strPtr("Preview"),
		DryRun:      true,
	})
	if err != nil || !dryUpdate.DryRun || dryUpdate.Note != "Preview" {
		t.Fatalf("UpdateContact(dry_run=true) should succeed in read-only mode, got (%+v, %v)", dryUpdate, err)
	}
	dryDel, err := svc.DeleteContact(ctx, DeleteContactRequest{
		ContactPath: contactPath,
		DryRun:      true,
	})
	if err != nil || !dryDel.DryRun || dryDel.Deleted || dryDel.FullName != "Only Read" {
		t.Fatalf("DeleteContact(dry_run=true) should succeed in read-only mode, got (%+v, %v)", dryDel, err)
	}
	if pod.writeCount.Load() != 0 {
		t.Fatalf("expected 0 write HTTP calls in read-only mode, got %d", pod.writeCount.Load())
	}
}

func TestSingleObject404DoesNotTriggerPodRediscovery(t *testing.T) {
	pod1 := newMockPodServer(t, nil)
	pod2 := newMockPodServer(t, nil)
	disc := newMockDiscoveryServer(t, pod1.server.URL)
	svc := NewService(testConfig(disc.server.URL, false))
	ctx := context.Background()

	// Prime cached pod1 session.
	if _, err := svc.ListAddressBooks(ctx); err != nil {
		t.Fatalf("initial ListAddressBooks failed: %v", err)
	}
	if disc.principalHits.Load() != 1 {
		t.Fatalf("expected 1 discovery hit, got %d", disc.principalHits.Load())
	}

	// Single-object 404 must NOT reset session or re-discover.
	disc.setTargetPodURL(pod2.server.URL)
	if _, err := svc.GetContact(ctx, GetContactRequest{ContactPath: testBookPath + "missing.vcf"}); err == nil {
		t.Fatal("expected error for missing contact")
	}
	if disc.principalHits.Load() != 1 {
		t.Fatalf("expected no pod rediscovery on single-object 404, got %d discovery hits", disc.principalHits.Load())
	}
	if svc.PodHost() != pod1.host() {
		t.Fatalf("expected cached pod1 host %q to remain intact, got %q", pod1.host(), svc.PodHost())
	}

	// Collection-level 404 on ListAddressBooks DOES trigger one-time rediscovery.
	pod1.setNextError(http.StatusNotFound)
	if _, err := svc.ListAddressBooks(ctx); err != nil {
		t.Fatalf("ListAddressBooks after 404 pod migration failed: %v", err)
	}
	if disc.principalHits.Load() != 2 {
		t.Fatalf("expected 2nd discovery hit on collection-level 404, got %d", disc.principalHits.Load())
	}
	if svc.PodHost() != pod2.host() {
		t.Fatalf("expected PodHost %q after rediscovery, got %q", pod2.host(), svc.PodHost())
	}
}

func TestTransient400GetRetryAndZeroPIILogging(t *testing.T) {
	pod := newMockPodServer(t, nil)
	contactPath := testBookPath + "retry.vcf"
	pod.seedCard(contactPath, "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:retry-1\r\nN:Secret;Person;;;\r\nFN:Secret Person\r\nEMAIL:secret@example.com\r\nEND:VCARD\r\n")
	disc := newMockDiscoveryServer(t, pod.server.URL)

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc := NewService(testConfig(disc.server.URL, false), WithLogger(logger), WithRetryBackoff(0))

	ctx := httpx.WithRequestID(context.Background(), "req-test-400")
	// Prime session.
	if _, err := svc.ListAddressBooks(ctx); err != nil {
		t.Fatalf("ListAddressBooks: %v", err)
	}

	// Inject a transient 400 with an XML condition AND a fake PII leak in the body.
	pod.setNextErrorWithBody(http.StatusBadRequest, `<?xml version="1.0"?><D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav"><C:valid-address-data/>Secret Person secret@example.com</D:error>`)

	got, err := svc.GetContact(ctx, GetContactRequest{ContactPath: contactPath})
	if err != nil {
		t.Fatalf("GetContact should recover from transient 400: %v", err)
	}
	if got.FullName != "Secret Person" {
		t.Fatalf("unexpected contact after retry: %+v", got)
	}

	logged := logBuf.String()
	for _, want := range []string{"request_id=req-test-400", "carddav_transient_400_retry", "error_kind=upstream_4xx", "dav_status=400", "dav_conditions=valid-address-data"} {
		if !strings.Contains(logged, want) {
			t.Errorf("expected log to contain %q, got:\n%s", want, logged)
		}
	}
	for _, forbidden := range []string{"Secret Person", "secret@example.com", "dav_body"} {
		if strings.Contains(logged, forbidden) {
			t.Errorf("log must NOT contain %q (zero-PII rule), got:\n%s", forbidden, logged)
		}
	}
}

func TestETagAndErrorKindHelpers(t *testing.T) {
	if got := string(conditionalMatchETag("abc123")); got != `"abc123"` {
		t.Errorf("conditionalMatchETag unquoted = %q, want %q", got, `"abc123"`)
	}
	if got := string(conditionalMatchETag(`W/"abc123"`)); got != `"abc123"` {
		t.Errorf("conditionalMatchETag weak = %q, want %q", got, `"abc123"`)
	}
	if got := string(conditionalMatchETag("*")); got != "*" {
		t.Errorf("conditionalMatchETag star = %q, want *", got)
	}
	if !etagsEqual(`"abc"`, `W/"abc"`) || !etagsEqual("abc", `"abc"`) || etagsEqual("", "") {
		t.Errorf("etagsEqual check failed")
	}

	joined := errors.Join(errors.New("unrelated"), errors.New("412 Precondition Failed"))
	if code, ok := extractHTTPStatusCode(joined); !ok || code != http.StatusPreconditionFailed {
		t.Errorf("extractHTTPStatusCode(errors.Join) = (%d, %v), want (412, true)", code, ok)
	}

	cases := []struct {
		err  error
		want string
	}{
		{ErrReadOnly, "read_only"},
		{ErrConflict, "conflict"},
		{ErrNotFound, "not_found"},
		{ErrValidation, "validation"},
		{ErrConfirmationRequired, "confirmation_required"},
		{ErrGroupProtected, "group_protected"},
		{context.DeadlineExceeded, "timeout"},
		{errors.New("401 Unauthorized"), "unauthorized"},
		{errors.New("503 Service Unavailable"), "upstream_5xx"},
	}
	for _, tc := range cases {
		if got := ErrorKind(tc.err); got != tc.want {
			t.Errorf("ErrorKind(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestVCard30OrphanLabelPruningAndModernIOSPreservation(t *testing.T) {
	pod := newMockPodServer(t, nil)
	contactPath := testBookPath + "ios18.vcf"
	const photoB64 = "/9j/4AAQSkZJRgABAQAAAQABAAD/2wBDAAgGBgcGBQgHBwcJCQgKDBQNDAsLDBkSEw8U"

	pod.seedCard(contactPath, strings.Join([]string{
		"BEGIN:VCARD",
		"VERSION:3.0",
		"PRODID:-//Apple Inc.//iOS 18.0//EN",
		"UID:ios18-uid-001",
		"N:Lovelace;Ada;;;",
		"FN:Ada Lovelace",
		"item1.EMAIL;TYPE=INTERNET:old@research.example",
		"item1.X-ABLabel:OldEmailLabel",
		"item2.ADR;TYPE=WORK:;;100 Main;Cupertino;CA;95014;USA",
		"item2.X-ABLabel:OldOffice",
		"item2.X-ABADR:us",
		"item3.TEL;TYPE=CELL:+1-555-000-1111",
		"item3.X-ABLabel:KeepThisPhoneLabel",
		"PHOTO;ENCODING=b;TYPE=JPEG:" + photoB64,
		"X-SHARED-PHOTO-DISPLAY-PREF:ALWAYS_ASK",
		"X-SOCIALPROFILE;TYPE=twitter:http://twitter.com/ada",
		"IMPP;X-SERVICE-TYPE=iMessage:mailto:ada@icloud.com",
		"X-ABRELATEDNAMES;TYPE=pref:Lord Byron",
		"X-ABDATE:1835-07-08",
		"X-PRONOUNS:she/her",
		"X-ABUID:IOS18-CUSTOM-999",
		"CATEGORIES:Founders,VIP",
		"END:VCARD",
	}, "\r\n")+"\r\n")

	disc := newMockDiscoveryServer(t, pod.server.URL)
	svc := NewService(testConfig(disc.server.URL, false))
	ctx := context.Background()

	// Replace emails and addresses (leaving phones untouched).
	updated, err := svc.UpdateContact(ctx, UpdateContactRequest{
		ContactPath: contactPath,
		Emails: []LabeledValue{
			{Type: "work", Label: "NewLab", Value: "ada@newlab.example"},
		},
		Addresses: []PostalAddress{}, // clear addresses
	})
	if err != nil {
		t.Fatalf("UpdateContact failed: %v", err)
	}
	if len(updated.Emails) != 1 || updated.Emails[0].Label != "NewLab" {
		t.Fatalf("expected updated email with NewLab, got %+v", updated.Emails)
	}
	if len(updated.Phones) != 1 || updated.Phones[0].Label != "KeepThisPhoneLabel" {
		t.Fatalf("expected untouched phone label preserved, got %+v", updated.Phones)
	}
	if len(updated.Addresses) != 0 {
		t.Fatalf("expected cleared addresses, got %+v", updated.Addresses)
	}

	raw, ok := pod.rawCard(contactPath)
	if !ok {
		t.Fatal("updated contact missing")
	}

	// Orphaned labels/X-ABADR from replaced email and cleared address must be pruned.
	for _, mustNotContain := range []string{"OldEmailLabel", "OldOffice", "X-ABADR:us"} {
		if strings.Contains(raw, mustNotContain) {
			t.Errorf("expected orphaned property %q to be pruned:\n%s", mustNotContain, raw)
		}
	}

	// Untouched phone label and every modern iOS/iCloud property must survive intact.
	for _, mustKeep := range []string{
		"UID:ios18-uid-001",
		"KeepThisPhoneLabel",
		"NewLab",
		"PHOTO;ENCODING=b;TYPE=JPEG:" + photoB64,
		"X-SHARED-PHOTO-DISPLAY-PREF:ALWAYS_ASK",
		"X-SOCIALPROFILE;TYPE=twitter:http://twitter.com/ada",
		"IMPP;X-SERVICE-TYPE=iMessage:mailto:ada@icloud.com",
		"X-ABRELATEDNAMES;TYPE=pref:Lord Byron",
		"X-ABDATE:1835-07-08",
		"X-PRONOUNS:she/her",
		"X-ABUID:IOS18-CUSTOM-999",
		"CATEGORIES:Founders\\,VIP",
	} {
		if !strings.Contains(raw, mustKeep) {
			t.Errorf("expected modern iOS property %q to survive update:\n%s", mustKeep, raw)
		}
	}
}

func TestVCard30EscapingBirthdayTypesAndOrgOnly(t *testing.T) {
	pod := newMockPodServer(t, nil)
	disc := newMockDiscoveryServer(t, pod.server.URL)
	svc := NewService(testConfig(disc.server.URL, false))
	ctx := context.Background()

	// 1. Create with yearless birthday, mobile phone, comma-separated type, semicolon in street & note.
	created, err := svc.CreateContact(ctx, CreateContactRequest{
		GivenName:  "Ada; Marie",
		FamilyName: "Byron",
		Emails: []LabeledValue{
			{Type: "internet,work", Value: "ada@example.com"},
		},
		Phones: []LabeledValue{
			{Type: "mobile", Value: "+1 555 234 5678"},
			{Type: "work,fax", Value: "+1 555 000 9999"},
		},
		Addresses: []PostalAddress{
			{Type: "work", Street: "100 Main; Suite 4", City: "Cupertino", Region: "CA", PostalCode: "95014", Country: "USA"},
		},
		Birthday: "--12-10",
		Note:     "Line 1; semicolon\nLine 2, comma",
	})
	if err != nil {
		t.Fatalf("CreateContact failed: %v", err)
	}
	if created.Birthday != "--12-10" {
		t.Errorf("created.Birthday = %q, want --12-10", created.Birthday)
	}
	if created.Phones[0].Type != "cell" {
		t.Errorf("mobile phone should normalize to 'cell', got %q", created.Phones[0].Type)
	}
	if len(created.Addresses) != 1 || created.Addresses[0].City != "Cupertino" || created.Addresses[0].Country != "USA" {
		t.Errorf("semicolon in street must not shift ADR columns: %+v", created.Addresses)
	}

	raw, _ := pod.rawCard(created.ContactPath)
	if !strings.Contains(raw, "X-APPLE-OMIT-YEAR=1604") || !strings.Contains(raw, "1604-12-10") {
		t.Errorf("expected Apple yearless birthday encoding, got:\n%s", raw)
	}
	if strings.Contains(raw, "TYPE=MOBILE") {
		t.Errorf("should emit TYPE=CELL instead of TYPE=MOBILE:\n%s", raw)
	}
	if strings.Count(raw, "TYPE=INTERNET") != 1 {
		t.Errorf("should not duplicate TYPE=INTERNET on email:\n%s", raw)
	}

	// 2. Round-trip an iCloud card containing RFC 2426 "\;" in NOTE across 2 updates without "\\" doubling.
	semiPath := testBookPath + "semi.vcf"
	pod.seedCard(semiPath, "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:semi-1\r\nN:Semi;Test;;;\r\nFN:Test Semi\r\nNOTE:First\\; Second\r\nEND:VCARD\r\n")
	for i := 0; i < 2; i++ {
		u, uErr := svc.UpdateContact(ctx, UpdateContactRequest{
			ContactPath: semiPath,
			Title:       strPtr(fmt.Sprintf("Pass %d", i+1)),
		})
		if uErr != nil {
			t.Fatalf("UpdateContact pass %d failed: %v", i+1, uErr)
		}
		if u.Note != "First; Second" {
			t.Fatalf("pass %d: Note = %q, want %q", i+1, u.Note, "First; Second")
		}
		semiRaw, _ := pod.rawCard(semiPath)
		if strings.Contains(semiRaw, `\\;`) {
			t.Fatalf("pass %d: raw vCard doubled backslashes before semicolon:\n%s", i+1, semiRaw)
		}
	}

	// 3. Invalid birthday fails with ErrValidation and does NOT echo raw input (zero-PII).
	_, err = svc.CreateContact(ctx, CreateContactRequest{
		FullName: "Bad Bday",
		Birthday: "December 10, 1815",
	})
	if !errors.Is(err, ErrValidation) {
		t.Fatalf("expected ErrValidation for bad birthday, got %v", err)
	}
	if strings.Contains(err.Error(), "December 10") {
		t.Errorf("validation error must not echo raw birthday input: %v", err)
	}

	// 4. Org-only contact sets X-ABSHOWAS:COMPANY and updates FN when Organization changes.
	orgCard, err := svc.CreateContact(ctx, CreateContactRequest{
		Organization: "Widgets LLC",
	})
	if err != nil {
		t.Fatalf("CreateContact(org-only): %v", err)
	}
	orgRaw, _ := pod.rawCard(orgCard.ContactPath)
	if !strings.Contains(orgRaw, "X-ABSHOWAS:COMPANY") {
		t.Errorf("expected X-ABSHOWAS:COMPANY on org-only card:\n%s", orgRaw)
	}
	orgUpdated, err := svc.UpdateContact(ctx, UpdateContactRequest{
		ContactPath:  orgCard.ContactPath,
		Organization: strPtr("Widgets Global"),
	})
	if err != nil {
		t.Fatalf("UpdateContact(org-only): %v", err)
	}
	if orgUpdated.FullName != "Widgets Global" {
		t.Errorf("org-only FullName = %q, want %q", orgUpdated.FullName, "Widgets Global")
	}
}

func TestValidationAndExpandedMultiTokenSearch(t *testing.T) {
	// Path safety validation.
	for _, bad := range []string{"", "relative.vcf", testBookPath, "/a/../b.vcf", "https://evil.test/a.vcf", "/a/b.vcf?x=1"} {
		if _, err := validateDAVResourcePath(bad); !errors.Is(err, ErrValidation) {
			t.Errorf("validateDAVResourcePath(%q) = %v, want ErrValidation", bad, err)
		}
	}

	// No-op update and blank replacement slice elements rejected.
	if err := validateUpdateRequest(UpdateContactRequest{ContactPath: testBookPath + "a.vcf"}); !errors.Is(err, ErrValidation) {
		t.Errorf("empty UpdateContactRequest = %v, want ErrValidation", err)
	}
	if err := validateUpdateRequest(UpdateContactRequest{
		ContactPath: testBookPath + "a.vcf",
		Emails:      []LabeledValue{{Type: "work", Value: ""}},
	}); !errors.Is(err, ErrValidation) {
		t.Errorf("blank email item = %v, want ErrValidation", err)
	}
	// Explicit empty slice [] is valid (intentional clear).
	if err := validateUpdateRequest(UpdateContactRequest{
		ContactPath: testBookPath + "a.vcf",
		Emails:      []LabeledValue{},
	}); err != nil {
		t.Errorf("empty slice clear should be valid, got %v", err)
	}

	// Group card detection.
	groupCard, _ := vcard.NewDecoder(strings.NewReader("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:grp-1\r\nFN:Family\r\nX-ADDRESSBOOKSERVER-KIND:group\r\nEND:VCARD\r\n")).Decode()
	if !isGroupCard(groupCard) {
		t.Error("expected X-ADDRESSBOOKSERVER-KIND:group to be detected as group card")
	}

	// Multi-token cross-field & expanded field matching.
	card, _ := vcard.NewDecoder(strings.NewReader(strings.Join([]string{
		"BEGIN:VCARD",
		"VERSION:3.0",
		"UID:search-1",
		"N:Byron;Ada;;;",
		"FN:Ada Byron",
		"ORG:Analytical Engines",
		"TITLE:Chief Architect",
		"ADR;TYPE=WORK:;;100 Main St;Cupertino;CA;95014;USA",
		"URL:https://github.com/adabyron",
		"CATEGORIES:Founders,Engineering",
		"TEL;TYPE=CELL:+1 (555) 234-5678",
		"END:VCARD",
	}, "\r\n") + "\r\n")).Decode()

	for _, q := range []string{
		"Chief Architect",
		"Cupertino",
		"github.com/adabyron",
		"Founders",
		"Ada Cupertino",
		"Byron Architect",
		"Ada 5552345678",
	} {
		if !matchesContactQuery(card, q) {
			t.Errorf("expected matchesContactQuery(%q) = true", q)
		}
	}
	if matchesContactQuery(card, "Ada Nonexistent") {
		t.Error("expected matchesContactQuery('Ada Nonexistent') = false")
	}
}

func TestETagConcurrencyIfMatchAndNoStaleETagFallback(t *testing.T) {
	pod := newMockPodServer(t, nil)
	disc := newMockDiscoveryServer(t, pod.server.URL)
	svc := NewService(testConfig(disc.server.URL, false))
	ctx := context.Background()

	// 1. CreateContact sends If-None-Match: *.
	created, err := svc.CreateContact(ctx, CreateContactRequest{GivenName: "Grace", FamilyName: "Hopper"})
	if err != nil {
		t.Fatalf("CreateContact: %v", err)
	}
	pod.mu.Lock()
	ifNoneMatch := pod.lastPutIfNoneMatch
	pod.mu.Unlock()
	if ifNoneMatch != "*" {
		t.Fatalf("CreateContact If-None-Match = %q, want *", ifNoneMatch)
	}
	if created.ETag == "" {
		t.Fatal("expected non-empty ETag after CreateContact")
	}

	// 2. UpdateContact with matching ETag sends quoted If-Match and returns new ETag.
	updated, err := svc.UpdateContact(ctx, UpdateContactRequest{
		ContactPath: created.ContactPath,
		ETag:        created.ETag,
		Title:       strPtr("Rear Admiral"),
	})
	if err != nil {
		t.Fatalf("UpdateContact: %v", err)
	}
	pod.mu.Lock()
	putIfMatch := pod.lastPutIfMatch
	pod.mu.Unlock()
	if !strings.HasPrefix(putIfMatch, `"`) || !strings.HasSuffix(putIfMatch, `"`) {
		t.Fatalf("UpdateContact must send quoted If-Match, got %q", putIfMatch)
	}
	if etagsEqual(updated.ETag, created.ETag) || updated.ETag == "" {
		t.Fatalf("expected refreshed ETag != %q, got %q", created.ETag, updated.ETag)
	}

	// 3. Stale ETag on UpdateContact fails with ErrConflict.
	if _, err := svc.UpdateContact(ctx, UpdateContactRequest{
		ContactPath: created.ContactPath,
		ETag:        created.ETag, // now stale
		Note:        strPtr("Should conflict"),
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on stale ETag update, got %v", err)
	}

	// 4. When server omits ETag on PUT 204, UpdateContact refreshes true ETag instead of returning stale ETag.
	pod.mu.Lock()
	pod.noETagOnPut = true
	pod.mu.Unlock()
	prevETag := updated.ETag
	updated2, err := svc.UpdateContact(ctx, UpdateContactRequest{
		ContactPath: created.ContactPath,
		ETag:        prevETag,
		Note:        strPtr("Second update"),
	})
	if err != nil {
		t.Fatalf("UpdateContact (noETagOnPut): %v", err)
	}
	if updated2.ETag == "" || etagsEqual(updated2.ETag, prevETag) {
		t.Fatalf("expected refreshed post-PUT ETag != %q, got %q", prevETag, updated2.ETag)
	}

	// 5. DeleteContact rejects stale ETag and sends quoted If-Match on valid delete.
	if _, err := svc.DeleteContact(ctx, DeleteContactRequest{
		ContactPath: created.ContactPath,
		ConfirmName: "Grace Hopper",
		ETag:        prevETag, // stale
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on stale ETag delete, got %v", err)
	}
	delRes, err := svc.DeleteContact(ctx, DeleteContactRequest{
		ContactPath: created.ContactPath,
		ConfirmName: "grace hopper", // case-insensitive match
		ETag:        updated2.ETag,
	})
	if err != nil || !delRes.Deleted || delRes.FullName != "Grace Hopper" {
		t.Fatalf("DeleteContact with valid ETag+ConfirmName failed: (%+v, %v)", delRes, err)
	}
	pod.mu.Lock()
	delIfMatch := pod.lastDelIfMatch
	pod.mu.Unlock()
	if !strings.HasPrefix(delIfMatch, `"`) || !strings.HasSuffix(delIfMatch, `"`) {
		t.Fatalf("DeleteContact must send quoted If-Match, got %q", delIfMatch)
	}
}

func TestDeleteGuardsAndGroupProtection(t *testing.T) {
	pod := newMockPodServer(t, nil)
	personPath := testBookPath + "person.vcf"
	groupPath := testBookPath + "family-group.vcf"
	pod.seedCard(personPath, "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:p-1\r\nN:Doe;Jane;;;\r\nFN:Jane Doe\r\nEND:VCARD\r\n")
	pod.seedCard(groupPath, "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:g-1\r\nFN:Family List\r\nX-ADDRESSBOOKSERVER-KIND:group\r\nEND:VCARD\r\n")

	disc := newMockDiscoveryServer(t, pod.server.URL)
	svc := NewService(testConfig(disc.server.URL, false))
	ctx := context.Background()

	// 1. Collection path (ending in "/") must be rejected before any HTTP call.
	if _, err := svc.DeleteContact(ctx, DeleteContactRequest{ContactPath: testBookPath, ConfirmName: "Contacts"}); !errors.Is(err, ErrValidation) {
		t.Fatalf("expected ErrValidation when passing collection path to DeleteContact, got %v", err)
	}

	// 2. Missing ConfirmName must fail fast BEFORE any HTTP call (0 requests, zero PII in error!).
	reqsBefore := pod.requestCount.Load()
	_, err := svc.DeleteContact(ctx, DeleteContactRequest{ContactPath: personPath})
	if !errors.Is(err, ErrConfirmationRequired) {
		t.Fatalf("expected ErrConfirmationRequired without ConfirmName, got %v", err)
	}
	if pod.requestCount.Load() != reqsBefore {
		t.Fatalf("expected 0 HTTP requests on missing ConfirmName, got %d", pod.requestCount.Load()-reqsBefore)
	}
	if strings.Contains(err.Error(), "Jane Doe") {
		t.Errorf("ErrConfirmationRequired must not leak contact FullName into error string: %v", err)
	}

	// Missing ConfirmName with UID must also fail fast before any HTTP call.
	_, err = svc.DeleteContact(ctx, DeleteContactRequest{UID: "p-1"})
	if !errors.Is(err, ErrConfirmationRequired) {
		t.Fatalf("expected ErrConfirmationRequired without ConfirmName (by UID), got %v", err)
	}
	if pod.requestCount.Load() != reqsBefore {
		t.Fatalf("expected 0 HTTP requests on missing ConfirmName (by UID), got %d", pod.requestCount.Load()-reqsBefore)
	}

	_, err = svc.DeleteContact(ctx, DeleteContactRequest{ContactPath: personPath, ConfirmName: "Wrong Name"})
	if !errors.Is(err, ErrConfirmationRequired) {
		t.Fatalf("expected ErrConfirmationRequired with wrong ConfirmName, got %v", err)
	}
	if strings.Contains(err.Error(), "Jane Doe") || strings.Contains(err.Error(), "Wrong Name") {
		t.Errorf("ErrConfirmationRequired must not echo names into error string: %v", err)
	}

	// 3. Apple Group card must be protected from deletion.
	if _, err := svc.DeleteContact(ctx, DeleteContactRequest{ContactPath: groupPath, ConfirmName: "Family List"}); !errors.Is(err, ErrGroupProtected) {
		t.Fatalf("expected ErrGroupProtected for group vCard, got %v", err)
	}
	// DryRun preview on group card still succeeds and reports IsGroup=true.
	dryGrp, err := svc.DeleteContact(ctx, DeleteContactRequest{ContactPath: groupPath, DryRun: true})
	if err != nil || !dryGrp.DryRun || !dryGrp.IsGroup {
		t.Fatalf("expected dry_run preview of group card to report IsGroup=true, got (%+v, %v)", dryGrp, err)
	}

	// 4. UID-based delete with matching ConfirmName succeeds.
	delRes, err := svc.DeleteContact(ctx, DeleteContactRequest{UID: "p-1", ConfirmName: "Jane Doe"})
	if err != nil || !delRes.Deleted || delRes.ContactPath != personPath {
		t.Fatalf("DeleteContact by UID failed: (%+v, %v)", delRes, err)
	}
}

func TestSearchGroupFilterScopedFallbackPartialDecodeAndMultiBookWarnings(t *testing.T) {
	book2Path := "/123456789/carddavhome/shared/"
	pod := newMockPodServer(t, []AddressBook{
		{Path: testBookPath, Name: "Contacts"},
		{Path: book2Path, Name: "Shared"},
	})
	pod.seedCard(testBookPath+"valid.vcf", "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:v1\r\nN:Valid;Vera;;;\r\nFN:Vera Valid\r\nEND:VCARD\r\n")
	pod.seedCard(testBookPath+"group.vcf", "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:g1\r\nFN:VIP Group\r\nX-ADDRESSBOOKSERVER-KIND:group\r\nEND:VCARD\r\n")
	// Seed a corrupt vCard alongside valid.vcf to verify partial-decode tolerance!
	pod.seedCard(testBookPath+"corrupt.vcf", "NOT A VALID VCARD PAYLOAD")

	pod.mu.Lock()
	pod.rejectScopedProps = true // Force fallback from scoped Props to AllProp: true
	pod.bookErrors[book2Path] = http.StatusInternalServerError
	pod.mu.Unlock()

	disc := newMockDiscoveryServer(t, pod.server.URL)
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	svc := NewService(testConfig(disc.server.URL, false), WithLogger(logger))
	ctx := httpx.WithRequestID(context.Background(), "req-search-resilience")

	// Default search excludes group cards, recovers from scoped-props 400, tolerates corrupt vCard + failed secondary book.
	res, err := svc.SearchContacts(ctx, SearchContactsRequest{})
	if err != nil {
		t.Fatalf("SearchContacts should survive partial decode and secondary book error: %v", err)
	}
	if len(res.Contacts) != 1 || res.Contacts[0].UID != "v1" {
		t.Fatalf("expected only Vera Valid (group excluded), got %+v", res.Contacts)
	}
	if len(res.Warnings) < 2 {
		t.Fatalf("expected warnings for partial decode and secondary book failure, got %+v", res.Warnings)
	}

	// IncludeGroups=true surfaces the Apple group card with IsGroup=true.
	withGroups, err := svc.SearchContacts(ctx, SearchContactsRequest{AddressBookPath: testBookPath, IncludeGroups: true})
	if err != nil {
		t.Fatalf("SearchContacts(IncludeGroups=true): %v", err)
	}
	if len(withGroups.Contacts) != 2 {
		t.Fatalf("expected 2 entries with IncludeGroups=true, got %+v", withGroups.Contacts)
	}

	// Verify logs contain request_id & decode_partial/fallback events with zero PII.
	logged := logBuf.String()
	if !strings.Contains(logged, "carddav_scoped_props_fallback") || !strings.Contains(logged, "carddav_partial_decode_warning") {
		t.Errorf("expected diagnostic fallback & partial decode logs, got:\n%s", logged)
	}
	if strings.Contains(logged, "Vera Valid") || strings.Contains(logged, "VIP Group") {
		t.Errorf("logs must not contain contact names:\n%s", logged)
	}

	// All-read-only address books fail fast on CreateContact without issuing PUT.
	roPod := newMockPodServer(t, []AddressBook{
		{Path: testBookPath, Name: "ReadOnly Book", ReadOnly: true},
	})
	roDisc := newMockDiscoveryServer(t, roPod.server.URL)
	roSvc := NewService(testConfig(roDisc.server.URL, false))
	if _, err := roSvc.CreateContact(ctx, CreateContactRequest{FullName: "Test"}); !errors.Is(err, ErrValidation) {
		t.Fatalf("expected ErrValidation when all address books are read-only, got %v", err)
	}
	if roPod.writeCount.Load() != 0 {
		t.Fatalf("expected 0 PUT calls when all address books are read-only, got %d", roPod.writeCount.Load())
	}
}

func TestGetUpdateDeleteAcceptsICloudTextPlainContentType(t *testing.T) {
	pod := newMockPodServer(t, nil)
	disc := newMockDiscoveryServer(t, pod.server.URL)
	svc := NewService(testConfig(disc.server.URL, false))
	ctx := context.Background()

	contactPath := testBookPath + "icloud-plain.vcf"
	pod.seedCard(contactPath, "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:plain-1\r\nN:Byron;Ada;;;\r\nFN:Ada Byron\r\nTITLE:Engineer\r\nEND:VCARD\r\n")

	// Apple iCloud CardDAV serves direct GET of .vcf resources as text/plain (or text/x-vcard).
	for _, tc := range []struct {
		name   string
		ct     string
		omitCT bool
	}{
		{name: "text/plain", ct: "text/plain"},
		{name: "text/plain with charset", ct: "text/plain; charset=utf-8"},
		{name: "text/x-vcard", ct: "text/x-vcard; charset=utf-8"},
		{name: "omitted Content-Type", omitCT: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pod.mu.Lock()
			pod.getContentType = tc.ct
			pod.omitGetContentType = tc.omitCT
			pod.mu.Unlock()

			got, err := svc.GetContact(ctx, GetContactRequest{ContactPath: contactPath})
			if err != nil {
				t.Fatalf("GetContact failed for %s: %v", tc.name, err)
			}
			if got.FullName != "Ada Byron" || got.ETag == "" {
				t.Fatalf("unexpected GetContact result for %s: %+v", tc.name, got)
			}
		})
	}

	// Non-vCard Content-Type (e.g. HTML error/captive page) must still be rejected.
	pod.mu.Lock()
	pod.getContentType = "text/html; charset=utf-8"
	pod.omitGetContentType = false
	pod.mu.Unlock()
	if _, err := svc.GetContact(ctx, GetContactRequest{ContactPath: contactPath}); err == nil || !strings.Contains(err.Error(), "unexpected Content-Type") {
		t.Fatalf("expected unexpected Content-Type error for text/html, got %v", err)
	}

	// Verify full Update (dry_run + real) and Delete (dry_run + real) work under text/plain.
	pod.mu.Lock()
	pod.getContentType = "text/plain"
	pod.mu.Unlock()

	dryUpd, err := svc.UpdateContact(ctx, UpdateContactRequest{
		ContactPath: contactPath,
		Title:       strPtr("Architect"),
		DryRun:      true,
	})
	if err != nil || !dryUpd.DryRun || dryUpd.Title != "Architect" {
		t.Fatalf("UpdateContact(dry_run) under text/plain failed: (%+v, %v)", dryUpd, err)
	}

	upd, err := svc.UpdateContact(ctx, UpdateContactRequest{
		ContactPath: contactPath,
		ETag:        dryUpd.ETag,
		Title:       strPtr("Architect"),
	})
	if err != nil || upd.Title != "Architect" {
		t.Fatalf("UpdateContact under text/plain failed: (%+v, %v)", upd, err)
	}

	dryDel, err := svc.DeleteContact(ctx, DeleteContactRequest{
		ContactPath: contactPath,
		DryRun:      true,
	})
	if err != nil || !dryDel.DryRun || dryDel.Deleted {
		t.Fatalf("DeleteContact(dry_run) under text/plain failed: (%+v, %v)", dryDel, err)
	}

	del, err := svc.DeleteContact(ctx, DeleteContactRequest{
		ContactPath: contactPath,
		ConfirmName: "Ada Byron",
		ETag:        upd.ETag,
	})
	if err != nil || !del.Deleted {
		t.Fatalf("DeleteContact under text/plain failed: (%+v, %v)", del, err)
	}
}
