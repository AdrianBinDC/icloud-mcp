package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AdrianBinDC/icloud-mcp/internal/calendar"
	"github.com/AdrianBinDC/icloud-mcp/internal/config"
	"github.com/AdrianBinDC/icloud-mcp/internal/contacts"
	"github.com/AdrianBinDC/icloud-mcp/internal/mail"
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	gomail "github.com/wneessen/go-mail"
)

type bearerTransport struct {
	base  http.RoundTripper
	token string
}

func (t *bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	if t.token != "" {
		cloned.Header.Set("Authorization", "Bearer "+t.token)
	}
	return t.base.RoundTrip(cloned)
}

func startTestIMAP(t *testing.T, email, pass string) string {
	t.Helper()
	mem := imapmemserver.New()
	u := imapmemserver.NewUser(email, pass)
	if err := u.Create("INBOX", nil); err != nil {
		t.Fatalf("create INBOX: %v", err)
	}
	if err := u.Create("Drafts", nil); err != nil {
		t.Fatalf("create Drafts: %v", err)
	}
	rawMsg := "From: News <news@example.com>\r\nTo: " + email + "\r\nSubject: Weekly Digest\r\nList-Unsubscribe: <https://example.com/unsub>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n\r\nHello newsletter!"
	if _, err := u.Append("INBOX", strings.NewReader(rawMsg), &imap.AppendOptions{}); err != nil {
		t.Fatalf("append test email: %v", err)
	}
	mem.AddUser(u)

	srv := imapserver.New(&imapserver.Options{
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return mem.NewSession(), nil, nil
		},
		InsecureAuth: true,
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen imap: %v", err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return ln.Addr().String()
}

func xmlEscapeTest(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func startTestCalDAV(t *testing.T) *httptest.Server {
	t.Helper()
	type mockCal struct {
		path string
		name string
	}
	var mu sync.RWMutex
	nextETag := 1
	calendars := []mockCal{
		{path: "/calendars/home/", name: "Home"},
		{path: "/calendars/work/", name: "Work"},
	}
	objects := map[string]string{
		"/calendars/home/invite.ics": strings.Join([]string{
			"BEGIN:VCALENDAR",
			"VERSION:2.0",
			"PRODID:-//test//EN",
			"BEGIN:VEVENT",
			"UID:invite-uid-1",
			"DTSTAMP:20261201T120000Z",
			"DTSTART:20261215T150000Z",
			"DTEND:20261215T160000Z",
			"SUMMARY:Quarterly Planning Invite",
			"ORGANIZER;CN=Boss:mailto:boss@example.com",
			"ATTENDEE;CN=Alice;ROLE=REQ-PARTICIPANT;PARTSTAT=NEEDS-ACTION:mailto:alice@icloud.com",
			"END:VEVENT",
			"END:VCALENDAR",
		}, "\r\n") + "\r\n",
	}
	etags := map[string]string{
		"/calendars/home/invite.ics": `"etag-invite-1"`,
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PROPFIND" && (r.URL.Path == "/" || r.URL.Path == "/.well-known/caldav"):
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:">
  <d:response>
    <d:href>/</d:href>
    <d:propstat>
      <d:prop><d:current-user-principal><d:href>/principal/</d:href></d:current-user-principal></d:prop>
      <d:status>HTTP/1.1 200 OK</d:status>
    </d:propstat>
  </d:response>
</d:multistatus>`)
		case r.Method == "PROPFIND" && r.URL.Path == "/principal/":
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:response>
    <d:href>/principal/</d:href>
    <d:propstat>
      <d:prop><c:calendar-home-set><d:href>/calendars/</d:href></c:calendar-home-set></d:prop>
      <d:status>HTTP/1.1 200 OK</d:status>
    </d:propstat>
  </d:response>
</d:multistatus>`)
		case r.Method == "PROPFIND" && r.URL.Path == "/calendars/":
			mu.RLock()
			var buf bytes.Buffer
			buf.WriteString(`<?xml version="1.0" encoding="utf-8"?>`)
			buf.WriteString(`<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">`)
			for _, cal := range calendars {
				buf.WriteString(`<d:response>`)
				buf.WriteString(`<d:href>` + xmlEscapeTest(cal.path) + `</d:href>`)
				buf.WriteString(`<d:propstat><d:prop>`)
				buf.WriteString(`<d:resourcetype><d:collection/><c:calendar/></d:resourcetype>`)
				buf.WriteString(`<d:displayname>` + xmlEscapeTest(cal.name) + `</d:displayname>`)
				buf.WriteString(`<c:supported-calendar-component-set><c:comp name="VEVENT"/></c:supported-calendar-component-set>`)
				buf.WriteString(`</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>`)
				buf.WriteString(`</d:response>`)
			}
			buf.WriteString(`</d:multistatus>`)
			mu.RUnlock()
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = w.Write(buf.Bytes())
		case r.Method == "REPORT":
			prefix := strings.TrimRight(r.URL.Path, "/") + "/"
			mu.RLock()
			var buf bytes.Buffer
			buf.WriteString(`<?xml version="1.0" encoding="utf-8"?>`)
			buf.WriteString(`<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">`)
			for p, ics := range objects {
				if !strings.HasPrefix(p, prefix) {
					continue
				}
				buf.WriteString(`<d:response>`)
				buf.WriteString(`<d:href>` + xmlEscapeTest(p) + `</d:href>`)
				buf.WriteString(`<d:propstat><d:prop>`)
				buf.WriteString(`<d:getetag>` + xmlEscapeTest(etags[p]) + `</d:getetag>`)
				buf.WriteString(`<c:calendar-data>` + xmlEscapeTest(ics) + `</c:calendar-data>`)
				buf.WriteString(`</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>`)
				buf.WriteString(`</d:response>`)
			}
			buf.WriteString(`</d:multistatus>`)
			mu.RUnlock()
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = w.Write(buf.Bytes())
		case r.Method == http.MethodGet:
			mu.RLock()
			ics, ok := objects[r.URL.Path]
			etag := etags[r.URL.Path]
			mu.RUnlock()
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
		case r.Method == http.MethodPut:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			_, existed := objects[r.URL.Path]
			curETag := etags[r.URL.Path]
			if strings.TrimSpace(r.Header.Get("If-None-Match")) == "*" && existed {
				mu.Unlock()
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			if ifMatch := strings.TrimSpace(r.Header.Get("If-Match")); ifMatch != "" && ifMatch != "*" && existed && curETag != "" && strings.Trim(ifMatch, `"`) != strings.Trim(curETag, `"`) {
				mu.Unlock()
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			nextETag++
			newETag := fmt.Sprintf(`"etag-put-%d"`, nextETag)
			objects[r.URL.Path] = string(body)
			etags[r.URL.Path] = newETag
			mu.Unlock()
			w.Header().Set("ETag", newETag)
			if existed {
				w.WriteHeader(http.StatusNoContent)
			} else {
				w.WriteHeader(http.StatusCreated)
			}
		case r.Method == "MOVE":
			destHeader := strings.TrimSpace(r.Header.Get("Destination"))
			destURL, parseErr := url.Parse(destHeader)
			if parseErr != nil || destURL.Path == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			destPath := destURL.Path
			mu.Lock()
			srcICS, existed := objects[r.URL.Path]
			curETag := etags[r.URL.Path]
			if !existed {
				mu.Unlock()
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if ifMatch := strings.TrimSpace(r.Header.Get("If-Match")); ifMatch != "" && ifMatch != "*" && curETag != "" && strings.Trim(ifMatch, `"`) != strings.Trim(curETag, `"`) {
				mu.Unlock()
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			_, destExisted := objects[destPath]
			if strings.EqualFold(strings.TrimSpace(r.Header.Get("Overwrite")), "F") && destExisted {
				mu.Unlock()
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			nextETag++
			newETag := fmt.Sprintf(`"etag-move-%d"`, nextETag)
			objects[destPath] = srcICS
			etags[destPath] = newETag
			delete(objects, r.URL.Path)
			delete(etags, r.URL.Path)
			mu.Unlock()
			w.Header().Set("ETag", newETag)
			if destExisted {
				w.WriteHeader(http.StatusNoContent)
			} else {
				w.WriteHeader(http.StatusCreated)
			}
		case r.Method == http.MethodDelete:
			mu.Lock()
			if _, existed := objects[r.URL.Path]; existed {
				curETag := etags[r.URL.Path]
				if ifMatch := strings.TrimSpace(r.Header.Get("If-Match")); ifMatch != "" && ifMatch != "*" && curETag != "" && strings.Trim(ifMatch, `"`) != strings.Trim(curETag, `"`) {
					mu.Unlock()
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
				delete(objects, r.URL.Path)
				delete(etags, r.URL.Path)
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
			normTarget := strings.TrimRight(r.URL.Path, "/") + "/"
			calIdx := -1
			for i, cal := range calendars {
				if strings.TrimRight(cal.path, "/")+"/" == normTarget {
					calIdx = i
					break
				}
			}
			if calIdx >= 0 {
				calendars = append(calendars[:calIdx], calendars[calIdx+1:]...)
				for p := range objects {
					if strings.HasPrefix(p, normTarget) {
						delete(objects, p)
						delete(etags, p)
					}
				}
				mu.Unlock()
				w.WriteHeader(http.StatusNoContent)
				return
			}
			mu.Unlock()
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

func startTestCardDAV(t *testing.T) *httptest.Server {
	t.Helper()
	var mu sync.RWMutex
	nextETag := 1
	objects := map[string]string{
		"/carddavhome/card/seed-contact-1.vcf": strings.Join([]string{
			"BEGIN:VCARD",
			"VERSION:3.0",
			"UID:seed-contact-uid-1",
			"FN:Seed Contact",
			"N:Contact;Seed;;;",
			"ORG:Seed Corp",
			"EMAIL;TYPE=INTERNET,WORK:seed.contact@example.com",
			"TEL;TYPE=CELL:+1-555-0100",
			"END:VCARD",
		}, "\r\n") + "\r\n",
	}
	etags := map[string]string{
		"/carddavhome/card/seed-contact-1.vcf": `"etag-card-seed-1"`,
	}

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "PROPFIND" && (r.URL.Path == "/" || r.URL.Path == "/.well-known/carddav"):
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:">
  <d:response>
    <d:href>/</d:href>
    <d:propstat>
      <d:prop><d:current-user-principal><d:href>/principal/</d:href></d:current-user-principal></d:prop>
      <d:status>HTTP/1.1 200 OK</d:status>
    </d:propstat>
  </d:response>
</d:multistatus>`)
		case r.Method == "PROPFIND" && r.URL.Path == "/principal/":
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:" xmlns:card="urn:ietf:params:xml:ns:carddav">
  <d:response>
    <d:href>/principal/</d:href>
    <d:propstat>
      <d:prop><card:addressbook-home-set><d:href>/carddavhome/</d:href></card:addressbook-home-set></d:prop>
      <d:status>HTTP/1.1 200 OK</d:status>
    </d:propstat>
  </d:response>
</d:multistatus>`)
		case r.Method == "PROPFIND" && r.URL.Path == "/carddavhome/":
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:" xmlns:card="urn:ietf:params:xml:ns:carddav">
  <d:response>
    <d:href>/carddavhome/card/</d:href>
    <d:propstat>
      <d:prop>
        <d:resourcetype><d:collection/><card:addressbook/></d:resourcetype>
        <d:displayname>iCloud Contacts</d:displayname>
      </d:prop>
      <d:status>HTTP/1.1 200 OK</d:status>
    </d:propstat>
  </d:response>
</d:multistatus>`)
		case r.Method == "REPORT":
			prefix := strings.TrimRight(r.URL.Path, "/") + "/"
			mu.RLock()
			var buf bytes.Buffer
			buf.WriteString(`<?xml version="1.0" encoding="utf-8"?>`)
			buf.WriteString(`<d:multistatus xmlns:d="DAV:" xmlns:card="urn:ietf:params:xml:ns:carddav">`)
			for p, vcf := range objects {
				if !strings.HasPrefix(p, prefix) {
					continue
				}
				buf.WriteString(`<d:response>`)
				buf.WriteString(`<d:href>` + xmlEscapeTest(p) + `</d:href>`)
				buf.WriteString(`<d:propstat><d:prop>`)
				buf.WriteString(`<d:getetag>` + xmlEscapeTest(etags[p]) + `</d:getetag>`)
				buf.WriteString(`<card:address-data>` + xmlEscapeTest(vcf) + `</card:address-data>`)
				buf.WriteString(`</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat>`)
				buf.WriteString(`</d:response>`)
			}
			buf.WriteString(`</d:multistatus>`)
			mu.RUnlock()
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = w.Write(buf.Bytes())
		case r.Method == http.MethodGet:
			mu.RLock()
			vcf, ok := objects[r.URL.Path]
			etag := etags[r.URL.Path]
			mu.RUnlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "text/vcard; charset=utf-8")
			if etag != "" {
				w.Header().Set("ETag", etag)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, vcf)
		case r.Method == http.MethodPut:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			ifMatch := strings.TrimSpace(r.Header.Get("If-Match"))
			ifNoneMatch := strings.TrimSpace(r.Header.Get("If-None-Match"))

			mu.Lock()
			_, existed := objects[r.URL.Path]
			curETag := etags[r.URL.Path]
			if ifNoneMatch == "*" && existed {
				mu.Unlock()
				w.WriteHeader(http.StatusPreconditionFailed)
				return
			}
			if ifMatch != "" && ifMatch != "*" {
				if !strings.HasPrefix(ifMatch, `"`) || !strings.HasSuffix(ifMatch, `"`) || !existed || (curETag != "" && ifMatch != curETag) {
					mu.Unlock()
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
			}
			nextETag++
			newETag := fmt.Sprintf(`"etag-card-put-%d"`, nextETag)
			objects[r.URL.Path] = string(body)
			etags[r.URL.Path] = newETag
			mu.Unlock()
			w.Header().Set("ETag", newETag)
			if existed {
				w.WriteHeader(http.StatusNoContent)
			} else {
				w.WriteHeader(http.StatusCreated)
			}
		case r.Method == http.MethodDelete:
			ifMatch := strings.TrimSpace(r.Header.Get("If-Match"))
			mu.Lock()
			_, existed := objects[r.URL.Path]
			curETag := etags[r.URL.Path]
			if !existed {
				mu.Unlock()
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if ifMatch != "" && ifMatch != "*" {
				if !strings.HasPrefix(ifMatch, `"`) || !strings.HasSuffix(ifMatch, `"`) || (curETag != "" && ifMatch != curETag) {
					mu.Unlock()
					w.WriteHeader(http.StatusPreconditionFailed)
					return
				}
			}
			delete(objects, r.URL.Path)
			delete(etags, r.URL.Path)
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

func setupTestServer(t *testing.T, mutateCfg func(*config.Config)) (*httptest.Server, *int) {
	t.Helper()
	email := "alice@icloud.com"
	pass := "app-secret"

	imapAddr := startTestIMAP(t, email, pass)
	calTS := startTestCalDAV(t)
	cardTS := startTestCardDAV(t)

	cfg := config.Config{
		Email:       email,
		AppPassword: pass,
		FromEmail:   email,
		HTTPAddr:    "127.0.0.1:18420",
		AuthToken:   "test-bearer-token",
		Stateless:   true,
		IMAPAddr:    imapAddr,
		SMTPHost:    "127.0.0.1",
		SMTPPort:    587,
		CalDAVURL:   calTS.URL,
		CardDAVURL:  cardTS.URL,
		OpTimeout:   10 * time.Second,
	}
	if mutateCfg != nil {
		mutateCfg(&cfg)
	}

	sentCount := 0
	mailSvc := mail.NewService(
		cfg,
		mail.WithIMAPDialFunc(func(_ context.Context, addr string) (*imapclient.Client, error) {
			return imapclient.DialInsecure(addr, nil)
		}),
		mail.WithSMTPSender(func(_ context.Context, _ *gomail.Msg) error {
			sentCount++
			return nil
		}),
	)
	calSvc := calendar.NewService(cfg)
	cardSvc := contacts.NewService(cfg)

	handler := NewHTTPHandler(Deps{
		Config:   cfg,
		Mail:     mailSvc,
		Calendar: calSvc,
		Contacts: cardSvc,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts, &sentCount
}

func connectMCPClient(t *testing.T, endpoint, token string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0.0"}, nil)
	transport := &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		DisableStandaloneSSE: true,
		HTTPClient: &http.Client{
			Transport: &bearerTransport{
				base:  http.DefaultTransport,
				token: token,
			},
		},
	}
	session, err := client.Connect(context.Background(), transport, nil)
	if err != nil {
		t.Fatalf("connect MCP client: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func extractText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatal("empty tool result content")
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected *mcp.TextContent, got %T", res.Content[0])
	}
	return tc.Text
}

func TestStreamableHTTPEndToEnd(t *testing.T) {
	ts, _ := setupTestServer(t, nil)

	// 1. /healthz must work without auth.
	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/healthz status = %d, want 200", resp.StatusCode)
	}

	// 2. /mcp must return 401 without Bearer token.
	unauthResp, err := http.Post(ts.URL+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("POST /mcp unauth: %v", err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /mcp status = %d, want 401", unauthResp.StatusCode)
	}

	// 3. Connect authenticated Streamable HTTP MCP client and list all 26 tools.
	session := connectMCPClient(t, ts.URL+"/mcp", "test-bearer-token")
	ctx := context.Background()

	listRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(listRes.Tools) != 26 {
		t.Fatalf("ListTools count = %d, want 26", len(listRes.Tools))
	}
	toolNames := make(map[string]bool, len(listRes.Tools))
	toolsByName := make(map[string]*mcp.Tool, len(listRes.Tools))
	for _, tool := range listRes.Tools {
		toolNames[tool.Name] = true
		toolsByName[tool.Name] = tool
		if tool.InputSchema == nil {
			t.Errorf("tool %q missing InputSchema", tool.Name)
		}
	}
	for _, expected := range []string{
		"mail_list_mailboxes", "mail_search_messages", "mail_get_message",
		"mail_send_message", "mail_create_draft", "mail_update_flags",
		"mail_move_message", "mail_delete_message", "mail_delete_by_filter",
		"mail_move_by_filter", "mail_unsubscribe",
		"calendar_list_calendars", "calendar_list_events", "calendar_get_event",
		"calendar_create_event", "calendar_update_event", "calendar_delete_event",
		"calendar_move_event", "calendar_delete_calendar", "calendar_respond_event",
		"contacts_list_address_books", "contacts_search_contacts", "contacts_get_contact",
		"contacts_create_contact", "contacts_update_contact", "contacts_delete_contact",
	} {
		if !toolNames[expected] {
			t.Errorf("expected tool %q not registered", expected)
		}
	}

	// Verify ToolAnnotations on all 6 Contacts tools.
	for _, roName := range []string{"contacts_list_address_books", "contacts_search_contacts", "contacts_get_contact"} {
		tool := toolsByName[roName]
		if tool == nil || tool.Annotations == nil {
			t.Fatalf("expected Annotations on %q", roName)
		}
		if !tool.Annotations.ReadOnlyHint || !tool.Annotations.IdempotentHint {
			t.Errorf("expected ReadOnlyHint=true & IdempotentHint=true on %q, got %+v", roName, tool.Annotations)
		}
	}
	for _, nonDestructive := range []string{"contacts_create_contact", "contacts_update_contact"} {
		tool := toolsByName[nonDestructive]
		if tool == nil || tool.Annotations == nil || tool.Annotations.DestructiveHint == nil || *tool.Annotations.DestructiveHint {
			t.Errorf("expected DestructiveHint=false on %q, got %+v", nonDestructive, tool.Annotations)
		}
	}
	if delTool := toolsByName["contacts_delete_contact"]; delTool == nil || delTool.Annotations == nil || delTool.Annotations.DestructiveHint == nil || !*delTool.Annotations.DestructiveHint {
		t.Errorf("expected DestructiveHint=true on contacts_delete_contact, got %+v", delTool.Annotations)
	}

	// 4. End-to-end tool calls across Mail, Calendar, and Contacts.
	t.Run("mail_list_mailboxes", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "mail_list_mailboxes", Arguments: map[string]any{}})
		if err != nil {
			t.Fatalf("CallTool mail_list_mailboxes: %v", err)
		}
		if res.IsError {
			t.Fatalf("mail_list_mailboxes returned IsError: %s", extractText(t, res))
		}
		var out struct {
			Mailboxes []mail.Mailbox `json:"mailboxes"`
		}
		if err := json.Unmarshal([]byte(extractText(t, res)), &out); err != nil {
			t.Fatalf("unmarshal mailboxes: %v", err)
		}
		if len(out.Mailboxes) < 2 {
			t.Fatalf("expected >= 2 mailboxes, got %d", len(out.Mailboxes))
		}
	})

	t.Run("mail_search_messages", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "mail_search_messages",
			Arguments: map[string]any{"newsletters_only": true},
		})
		if err != nil {
			t.Fatalf("CallTool mail_search_messages: %v", err)
		}
		if res.IsError {
			t.Fatalf("mail_search_messages IsError: %s", extractText(t, res))
		}
		txt := extractText(t, res)
		if !strings.Contains(txt, "Weekly Digest") || !strings.Contains(txt, `"total_matched":1`) {
			t.Errorf("expected Weekly Digest and compact total_matched in search output: %s", txt)
		}
	})

	t.Run("mail_delete_by_filter dry_run", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "mail_delete_by_filter",
			Arguments: map[string]any{"from": "example.com", "dry_run": true},
		})
		if err != nil {
			t.Fatalf("CallTool mail_delete_by_filter: %v", err)
		}
		if res.IsError {
			t.Fatalf("mail_delete_by_filter IsError: %s", extractText(t, res))
		}
		txt := extractText(t, res)
		if !strings.Contains(txt, `"total_matched":1`) || !strings.Contains(txt, `"dry_run":true`) {
			t.Errorf("unexpected mail_delete_by_filter dry_run output: %s", txt)
		}
	})

	t.Run("calendar_list_calendars", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "calendar_list_calendars", Arguments: map[string]any{}})
		if err != nil {
			t.Fatalf("CallTool calendar_list_calendars: %v", err)
		}
		if res.IsError {
			t.Fatalf("calendar_list_calendars IsError: %s", extractText(t, res))
		}
		txt := extractText(t, res)
		if !strings.Contains(txt, "Home") || !strings.Contains(txt, "Work") {
			t.Errorf("expected Home and Work calendars in output: %s", txt)
		}
	})

	t.Run("calendar_list_events", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "calendar_list_events",
			Arguments: map[string]any{
				"start":    "2026-12-01",
				"end":      "2026-12-31",
				"timezone": "UTC",
				"limit":    10,
			},
		})
		if err != nil {
			t.Fatalf("CallTool calendar_list_events: %v", err)
		}
		if res.IsError {
			t.Fatalf("calendar_list_events IsError: %s", extractText(t, res))
		}
		var out calendar.ListEventsResult
		if err := json.Unmarshal([]byte(extractText(t, res)), &out); err != nil {
			t.Fatalf("unmarshal calendar_list_events: %v", err)
		}
		if out.Count != 1 || out.TotalMatched != 1 || out.HasMore || len(out.Events) != 1 {
			t.Fatalf("unexpected calendar_list_events result: %+v", out)
		}
		if out.Events[0].Summary != "Quarterly Planning Invite" || out.Events[0].EventPath != "/calendars/home/invite.ics" {
			t.Errorf("unexpected event summary: %+v", out.Events[0])
		}
	})

	t.Run("calendar_respond_event", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "calendar_respond_event",
			Arguments: map[string]any{
				"event_path": "/calendars/home/invite.ics",
				"response":   "accepted",
			},
		})
		if err != nil {
			t.Fatalf("CallTool calendar_respond_event: %v", err)
		}
		if res.IsError {
			t.Fatalf("calendar_respond_event IsError: %s", extractText(t, res))
		}
		var out calendar.RespondEventResult
		if err := json.Unmarshal([]byte(extractText(t, res)), &out); err != nil {
			t.Fatalf("unmarshal calendar_respond_event: %v", err)
		}
		if !out.Updated || out.PartStat != "ACCEPTED" || out.Response != "accepted" || out.AttendeeEmail != "alice@icloud.com" {
			t.Errorf("unexpected calendar_respond_event result: %+v", out)
		}
	})

	t.Run("calendar_move_event dry_run and move", func(t *testing.T) {
		dryRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "calendar_move_event",
			Arguments: map[string]any{
				"event_path":                "/calendars/home/invite.ics",
				"destination_calendar_path": "/calendars/work/",
				"dry_run":                   true,
			},
		})
		if err != nil {
			t.Fatalf("CallTool calendar_move_event dry_run: %v", err)
		}
		if dryRes.IsError {
			t.Fatalf("calendar_move_event dry_run IsError: %s", extractText(t, dryRes))
		}
		var dryOut calendar.MoveEventResult
		if err := json.Unmarshal([]byte(extractText(t, dryRes)), &dryOut); err != nil {
			t.Fatalf("unmarshal calendar_move_event dry_run: %v", err)
		}
		if dryOut.Moved || !dryOut.DryRun || dryOut.Method != "dry_run" || dryOut.SourceEventPath != "/calendars/home/invite.ics" || dryOut.DestinationEventPath != "/calendars/work/invite.ics" {
			t.Errorf("unexpected calendar_move_event dry_run result: %+v", dryOut)
		}

		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "calendar_move_event",
			Arguments: map[string]any{
				"event_path":                "/calendars/home/invite.ics",
				"destination_calendar_path": "/calendars/work/",
			},
		})
		if err != nil {
			t.Fatalf("CallTool calendar_move_event: %v", err)
		}
		if res.IsError {
			t.Fatalf("calendar_move_event IsError: %s", extractText(t, res))
		}
		var out calendar.MoveEventResult
		if err := json.Unmarshal([]byte(extractText(t, res)), &out); err != nil {
			t.Fatalf("unmarshal calendar_move_event: %v", err)
		}
		if !out.Moved || out.DryRun || out.Method != "move" || out.SourceEventPath != "/calendars/home/invite.ics" || out.DestinationEventPath != "/calendars/work/invite.ics" {
			t.Errorf("unexpected calendar_move_event result: %+v", out)
		}
	})

	t.Run("calendar_delete_event dry_run", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "calendar_delete_event",
			Arguments: map[string]any{
				"event_path": "/calendars/work/invite.ics",
				"dry_run":    true,
			},
		})
		if err != nil {
			t.Fatalf("CallTool calendar_delete_event dry_run: %v", err)
		}
		if res.IsError {
			t.Fatalf("calendar_delete_event dry_run IsError: %s", extractText(t, res))
		}
		var out calendar.DeleteEventResult
		if err := json.Unmarshal([]byte(extractText(t, res)), &out); err != nil {
			t.Fatalf("unmarshal calendar_delete_event: %v", err)
		}
		if out.Deleted || !out.DryRun || out.Action != "delete_event" || out.Summary != "Quarterly Planning Invite" {
			t.Errorf("unexpected calendar_delete_event dry_run result: %+v", out)
		}
	})

	t.Run("calendar_update_event end null preserves duration", func(t *testing.T) {
		createRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "calendar_create_event",
			Arguments: map[string]any{
				"calendar_path": "/calendars/home/",
				"summary":       "All-Day Retreat",
				"start":         "2026-12-15",
				"end":           "2026-12-17",
				"all_day":       true,
			},
		})
		if err != nil {
			t.Fatalf("CallTool calendar_create_event: %v", err)
		}
		if createRes.IsError {
			t.Fatalf("calendar_create_event IsError: %s", extractText(t, createRes))
		}
		var created calendar.EventDetail
		if err := json.Unmarshal([]byte(extractText(t, createRes)), &created); err != nil {
			t.Fatalf("unmarshal calendar_create_event: %v", err)
		}
		if created.EventPath == "" || !created.AllDay || created.Start != "2026-12-15" || created.End != "2026-12-17" {
			t.Fatalf("unexpected created all-day event: %+v", created)
		}

		// Explicitly pass JSON null for "end" alongside a new "start" to verify schema + duration preservation.
		updateRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "calendar_update_event",
			Arguments: map[string]any{
				"event_path": created.EventPath,
				"start":      "2026-12-18",
				"end":        nil,
			},
		})
		if err != nil {
			t.Fatalf("CallTool calendar_update_event with end=null: %v", err)
		}
		if updateRes.IsError {
			t.Fatalf("calendar_update_event with end=null IsError: %s", extractText(t, updateRes))
		}
		var updated calendar.EventDetail
		if err := json.Unmarshal([]byte(extractText(t, updateRes)), &updated); err != nil {
			t.Fatalf("unmarshal calendar_update_event: %v", err)
		}
		if !updated.AllDay || updated.Start != "2026-12-18" || updated.End != "2026-12-20" {
			t.Errorf("expected preserved 2-day all-day duration (2026-12-18 -> 2026-12-20), got: %+v", updated)
		}
	})

	t.Run("calendar_delete_calendar", func(t *testing.T) {
		previewRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "calendar_delete_calendar",
			Arguments: map[string]any{
				"calendar_path": "/calendars/work/",
				"dry_run":       true,
			},
		})
		if err != nil {
			t.Fatalf("CallTool calendar_delete_calendar dry_run: %v", err)
		}
		if previewRes.IsError {
			t.Fatalf("calendar_delete_calendar dry_run IsError: %s", extractText(t, previewRes))
		}
		var preview calendar.DeleteCalendarResult
		if err := json.Unmarshal([]byte(extractText(t, previewRes)), &preview); err != nil {
			t.Fatalf("unmarshal calendar_delete_calendar dry_run: %v", err)
		}
		if preview.Deleted || !preview.DryRun || preview.CalendarPath != "/calendars/work/" || preview.CalendarName != "Work" || preview.ReadOnly {
			t.Errorf("unexpected calendar_delete_calendar dry_run result: %+v", preview)
		}

		// Missing confirm_calendar_name must be rejected.
		missingConfirmRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "calendar_delete_calendar",
			Arguments: map[string]any{
				"calendar_path": "/calendars/work/",
				"dry_run":       false,
			},
		})
		if err != nil {
			t.Fatalf("CallTool calendar_delete_calendar missing confirm protocol error: %v", err)
		}
		if !missingConfirmRes.IsError {
			t.Fatalf("expected calendar_delete_calendar without confirm_calendar_name to fail, got: %s", extractText(t, missingConfirmRes))
		}

		// Valid confirm_calendar_name deletes the calendar.
		delRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "calendar_delete_calendar",
			Arguments: map[string]any{
				"calendar_path":         "/calendars/work/",
				"confirm_calendar_name": "work",
				"dry_run":               false,
			},
		})
		if err != nil {
			t.Fatalf("CallTool calendar_delete_calendar confirm: %v", err)
		}
		if delRes.IsError {
			t.Fatalf("calendar_delete_calendar confirm IsError: %s", extractText(t, delRes))
		}
		var delOut calendar.DeleteCalendarResult
		if err := json.Unmarshal([]byte(extractText(t, delRes)), &delOut); err != nil {
			t.Fatalf("unmarshal calendar_delete_calendar confirm: %v", err)
		}
		if !delOut.Deleted || delOut.DryRun || delOut.CalendarPath != "/calendars/work/" || delOut.CalendarName != "Work" {
			t.Errorf("unexpected calendar_delete_calendar confirm result: %+v", delOut)
		}

		listAfterRes, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "calendar_list_calendars", Arguments: map[string]any{}})
		if err != nil {
			t.Fatalf("CallTool calendar_list_calendars after delete: %v", err)
		}
		if listAfterRes.IsError {
			t.Fatalf("calendar_list_calendars after delete IsError: %s", extractText(t, listAfterRes))
		}
		afterTxt := extractText(t, listAfterRes)
		if strings.Contains(afterTxt, "Work") || !strings.Contains(afterTxt, "Home") {
			t.Errorf("expected Work removed and Home remaining after delete, got: %s", afterTxt)
		}
	})

	t.Run("contacts_list_address_books", func(t *testing.T) {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "contacts_list_address_books", Arguments: map[string]any{}})
		if err != nil {
			t.Fatalf("CallTool contacts_list_address_books: %v", err)
		}
		if res.IsError {
			t.Fatalf("contacts_list_address_books IsError: %s", extractText(t, res))
		}
		if !strings.Contains(extractText(t, res), "iCloud Contacts") {
			t.Errorf("expected iCloud Contacts in output: %s", extractText(t, res))
		}
	})
}

func TestSafetyKillSwitches(t *testing.T) {
	t.Run("ICLOUD_READ_ONLY blocks write tools but allows reads and dry_run unsubscribe", func(t *testing.T) {
		ts, _ := setupTestServer(t, func(c *config.Config) {
			c.ReadOnly = true
		})
		session := connectMCPClient(t, ts.URL+"/mcp", "test-bearer-token")
		ctx := context.Background()

		// Write tools blocked
		for _, tc := range []struct {
			name string
			args map[string]any
		}{
			{"mail_create_draft", map[string]any{"subject": "hi", "body": "hello"}},
			{"calendar_create_event", map[string]any{"calendar_path": "/calendars/home/", "summary": "Test", "start": "2026-12-01T10:00:00Z", "end": "2026-12-01T11:00:00Z"}},
			{"calendar_move_event", map[string]any{"event_path": "/calendars/home/invite.ics", "destination_calendar_path": "/calendars/work/"}},
			{"calendar_delete_calendar", map[string]any{"calendar_path": "/calendars/work/", "confirm_calendar_name": "Work", "dry_run": false}},
			{"calendar_respond_event", map[string]any{"event_path": "/calendars/home/invite.ics", "response": "accepted"}},
			{"contacts_create_contact", map[string]any{"full_name": "Jane Doe"}},
			{"contacts_update_contact", map[string]any{"contact_path": "/carddavhome/card/seed-contact-1.vcf", "title": "Blocked", "dry_run": false}},
			{"contacts_delete_contact", map[string]any{"contact_path": "/carddavhome/card/seed-contact-1.vcf", "confirm_name": "Seed Contact", "dry_run": false}},
		} {
			res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tc.name, Arguments: tc.args})
			if err != nil {
				t.Fatalf("CallTool %s protocol error: %v", tc.name, err)
			}
			if !res.IsError {
				t.Errorf("expected %s to return IsError=true under ICLOUD_READ_ONLY", tc.name)
			}
		}

		// dry_run unsubscribe still allowed
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "mail_unsubscribe",
			Arguments: map[string]any{"uid": 1, "dry_run": true},
		})
		if err != nil {
			t.Fatalf("CallTool mail_unsubscribe dry_run: %v", err)
		}
		if res.IsError {
			t.Fatalf("expected mail_unsubscribe dry_run allowed in read-only mode, got error: %s", extractText(t, res))
		}

		// dry_run calendar_delete_event still allowed
		calDelRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "calendar_delete_event",
			Arguments: map[string]any{"event_path": "/calendars/home/invite.ics", "dry_run": true},
		})
		if err != nil {
			t.Fatalf("CallTool calendar_delete_event dry_run: %v", err)
		}
		if calDelRes.IsError {
			t.Fatalf("expected calendar_delete_event dry_run allowed in read-only mode, got error: %s", extractText(t, calDelRes))
		}
		if txt := extractText(t, calDelRes); !strings.Contains(txt, `"dry_run":true`) || !strings.Contains(txt, `"deleted":false`) {
			t.Errorf("unexpected calendar_delete_event dry_run output: %s", txt)
		}

		// dry_run calendar_move_event still allowed
		calMoveRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "calendar_move_event",
			Arguments: map[string]any{
				"event_path":                "/calendars/home/invite.ics",
				"destination_calendar_path": "/calendars/work/",
				"dry_run":                   true,
			},
		})
		if err != nil {
			t.Fatalf("CallTool calendar_move_event dry_run: %v", err)
		}
		if calMoveRes.IsError {
			t.Fatalf("expected calendar_move_event dry_run allowed in read-only mode, got error: %s", extractText(t, calMoveRes))
		}
		if txt := extractText(t, calMoveRes); !strings.Contains(txt, `"dry_run":true`) || !strings.Contains(txt, `"moved":false`) {
			t.Errorf("unexpected calendar_move_event dry_run output: %s", txt)
		}

		// dry_run calendar_delete_calendar still allowed
		calDelCalRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "calendar_delete_calendar",
			Arguments: map[string]any{"calendar_path": "/calendars/work/", "dry_run": true},
		})
		if err != nil {
			t.Fatalf("CallTool calendar_delete_calendar dry_run: %v", err)
		}
		if calDelCalRes.IsError {
			t.Fatalf("expected calendar_delete_calendar dry_run allowed in read-only mode, got error: %s", extractText(t, calDelCalRes))
		}
		if txt := extractText(t, calDelCalRes); !strings.Contains(txt, `"dry_run":true`) || !strings.Contains(txt, `"deleted":false`) {
			t.Errorf("unexpected calendar_delete_calendar dry_run output: %s", txt)
		}

		// dry_run contacts_update_contact still allowed
		contactUpdateRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "contacts_update_contact",
			Arguments: map[string]any{
				"contact_path": "/carddavhome/card/seed-contact-1.vcf",
				"title":        "Preview Director",
				"dry_run":      true,
			},
		})
		if err != nil {
			t.Fatalf("CallTool contacts_update_contact dry_run: %v", err)
		}
		if contactUpdateRes.IsError {
			t.Fatalf("expected contacts_update_contact dry_run allowed in read-only mode, got error: %s", extractText(t, contactUpdateRes))
		}
		var contactUpdateOut contacts.ContactDetail
		if err := json.Unmarshal([]byte(extractText(t, contactUpdateRes)), &contactUpdateOut); err != nil {
			t.Fatalf("unmarshal contacts_update_contact dry_run: %v", err)
		}
		if !contactUpdateOut.DryRun || contactUpdateOut.Title != "Preview Director" {
			t.Errorf("unexpected contacts_update_contact dry_run result: %+v", contactUpdateOut)
		}

		// dry_run contacts_delete_contact still allowed
		contactDelRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "contacts_delete_contact",
			Arguments: map[string]any{
				"contact_path": "/carddavhome/card/seed-contact-1.vcf",
				"dry_run":      true,
			},
		})
		if err != nil {
			t.Fatalf("CallTool contacts_delete_contact dry_run: %v", err)
		}
		if contactDelRes.IsError {
			t.Fatalf("expected contacts_delete_contact dry_run allowed in read-only mode, got error: %s", extractText(t, contactDelRes))
		}
		var contactDelOut contacts.DeleteContactResult
		if err := json.Unmarshal([]byte(extractText(t, contactDelRes)), &contactDelOut); err != nil {
			t.Fatalf("unmarshal contacts_delete_contact dry_run: %v", err)
		}
		if contactDelOut.Deleted || !contactDelOut.DryRun || contactDelOut.FullName != "Seed Contact" {
			t.Errorf("unexpected contacts_delete_contact dry_run result: %+v", contactDelOut)
		}
	})

	t.Run("ICLOUD_DISABLE_SEND blocks mail_send_message but allows drafts", func(t *testing.T) {
		ts, sentCount := setupTestServer(t, func(c *config.Config) {
			c.DisableSend = true
		})
		session := connectMCPClient(t, ts.URL+"/mcp", "test-bearer-token")
		ctx := context.Background()

		sendRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "mail_send_message",
			Arguments: map[string]any{
				"to":      []string{"bob@example.com"},
				"subject": "Blocked",
				"body":    "Should not send",
			},
		})
		if err != nil {
			t.Fatalf("CallTool mail_send_message protocol error: %v", err)
		}
		if !sendRes.IsError {
			t.Fatal("expected mail_send_message to return IsError=true under ICLOUD_DISABLE_SEND")
		}
		if *sentCount != 0 {
			t.Fatalf("sentCount = %d, want 0", *sentCount)
		}

		draftRes, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name: "mail_create_draft",
			Arguments: map[string]any{
				"to":      []string{"bob@example.com"},
				"subject": "Draft OK",
				"body":    "Drafts still work",
			},
		})
		if err != nil {
			t.Fatalf("CallTool mail_create_draft: %v", err)
		}
		if draftRes.IsError {
			t.Fatalf("expected mail_create_draft allowed under ICLOUD_DISABLE_SEND, got: %s", extractText(t, draftRes))
		}
	})
}

func TestStatelessSurvivesServerRestart(t *testing.T) {
	email := "alice@icloud.com"
	pass := "app-secret"
	imapAddr := startTestIMAP(t, email, pass)
	calTS := startTestCalDAV(t)
	cardTS := startTestCardDAV(t)

	newHandler := func() http.Handler {
		cfg := config.Config{
			Email:       email,
			AppPassword: pass,
			FromEmail:   email,
			HTTPAddr:    "127.0.0.1:18420",
			AuthToken:   "test-bearer-token",
			Stateless:   true,
			IMAPAddr:    imapAddr,
			SMTPHost:    "127.0.0.1",
			SMTPPort:    587,
			CalDAVURL:   calTS.URL,
			CardDAVURL:  cardTS.URL,
			OpTimeout:   10 * time.Second,
		}
		mailSvc := mail.NewService(cfg, mail.WithIMAPDialFunc(func(_ context.Context, addr string) (*imapclient.Client, error) {
			return imapclient.DialInsecure(addr, nil)
		}))
		return NewHTTPHandler(Deps{
			Config:   cfg,
			Mail:     mailSvc,
			Calendar: calendar.NewService(cfg),
			Contacts: contacts.NewService(cfg),
			Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
	}

	var activeHandler atomic.Value
	activeHandler.Store(newHandler())

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		activeHandler.Load().(http.Handler).ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)

	session := connectMCPClient(t, ts.URL+"/mcp", "test-bearer-token")
	ctx := context.Background()

	// Call before simulated container restart.
	res1, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "calendar_list_calendars", Arguments: map[string]any{}})
	if err != nil || res1.IsError {
		t.Fatalf("pre-restart CallTool failed: err=%v res=%+v", err, res1)
	}

	// Simulate full server/container restart by swapping in a brand-new handler instance.
	activeHandler.Store(newHandler())

	// Same client session must succeed immediately with zero session-expired errors.
	res2, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "contacts_list_address_books", Arguments: map[string]any{}})
	if err != nil || res2.IsError {
		t.Fatalf("post-restart CallTool failed: err=%v res=%+v", err, res2)
	}
	if !strings.Contains(extractText(t, res2), "iCloud Contacts") {
		t.Errorf("unexpected post-restart response: %s", extractText(t, res2))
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

func TestToolLoggingTelemetryAndNoPIILeakage(t *testing.T) {
	email := "alice@icloud.com"
	pass := "app-secret"
	imapAddr := startTestIMAP(t, email, pass)
	calTS := startTestCalDAV(t)
	cardTS := startTestCardDAV(t)

	cfg := config.Config{
		Email:       email,
		AppPassword: pass,
		FromEmail:   email,
		HTTPAddr:    "127.0.0.1:18420",
		AuthToken:   "test-bearer-token",
		Stateless:   true,
		ReadOnly:    true,
		IMAPAddr:    imapAddr,
		SMTPHost:    "127.0.0.1",
		SMTPPort:    587,
		CalDAVURL:   calTS.URL,
		CardDAVURL:  cardTS.URL,
		OpTimeout:   10 * time.Second,
	}

	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	mailSvc := mail.NewService(cfg, mail.WithIMAPDialFunc(func(_ context.Context, addr string) (*imapclient.Client, error) {
		return imapclient.DialInsecure(addr, nil)
	}))
	handler := NewHTTPHandler(Deps{
		Config:   cfg,
		Mail:     mailSvc,
		Calendar: calendar.NewService(cfg),
		Contacts: contacts.NewService(cfg, contacts.WithLogger(logger)),
		Logger:   logger,
	})
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	session := connectMCPClient(t, ts.URL+"/mcp", "test-bearer-token")
	ctx := context.Background()

	// Search with sensitive query/from strings, read full message, dry-run unsubscribe, and hit a read-only block.
	_, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "mail_search_messages",
		Arguments: map[string]any{
			"from":             "news@example.com",
			"query":            "secret-search-term",
			"newsletters_only": true,
		},
	})
	if err != nil {
		t.Fatalf("mail_search_messages: %v", err)
	}

	_, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mail_get_message",
		Arguments: map[string]any{"uid": 1},
	})
	if err != nil {
		t.Fatalf("mail_get_message: %v", err)
	}

	_, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mail_unsubscribe",
		Arguments: map[string]any{"uid": 1, "dry_run": true},
	})
	if err != nil {
		t.Fatalf("mail_unsubscribe dry_run: %v", err)
	}

	_, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "mail_create_draft",
		Arguments: map[string]any{"subject": "Private Draft Subject", "body": "Top secret draft body"},
	})
	if err != nil {
		t.Fatalf("mail_create_draft: %v", err)
	}

	// Calendar calls: list with sensitive query, get event, dry_run delete, and blocked RSVP with attendee email.
	_, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name: "calendar_list_events",
		Arguments: map[string]any{
			"start": "2026-12-01",
			"end":   "2026-12-31",
			"query": "secret-calendar-query",
		},
	})
	if err != nil {
		t.Fatalf("calendar_list_events: %v", err)
	}

	_, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "calendar_get_event",
		Arguments: map[string]any{"event_path": "/calendars/home/invite.ics"},
	})
	if err != nil {
		t.Fatalf("calendar_get_event: %v", err)
	}

	_, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "calendar_delete_event",
		Arguments: map[string]any{"event_path": "/calendars/home/invite.ics", "dry_run": true},
	})
	if err != nil {
		t.Fatalf("calendar_delete_event dry_run: %v", err)
	}

	_, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name: "calendar_respond_event",
		Arguments: map[string]any{
			"event_path":     "/calendars/home/invite.ics",
			"response":       "accepted",
			"attendee_email": "private-attendee@example.com",
		},
	})
	if err != nil {
		t.Fatalf("calendar_respond_event: %v", err)
	}

	_, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name: "calendar_move_event",
		Arguments: map[string]any{
			"event_path":                "/calendars/home/invite.ics",
			"destination_calendar_path": "/calendars/work/",
			"dry_run":                   true,
		},
	})
	if err != nil {
		t.Fatalf("calendar_move_event dry_run: %v", err)
	}

	_, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "calendar_delete_calendar",
		Arguments: map[string]any{"calendar_path": "/calendars/work/", "dry_run": true},
	})
	if err != nil {
		t.Fatalf("calendar_delete_calendar dry_run: %v", err)
	}

	_, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name: "calendar_delete_calendar",
		Arguments: map[string]any{
			"calendar_path":         "/calendars/work/",
			"confirm_calendar_name": "Secret Calendar Confirm",
			"dry_run":               false,
		},
	})
	if err != nil {
		t.Fatalf("calendar_delete_calendar blocked: %v", err)
	}

	// Contacts calls: search with sensitive query, get contact, dry_run update/delete, and read-only blocked delete with confirm_name.
	_, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name: "contacts_search_contacts",
		Arguments: map[string]any{
			"query": "secret-contact-query",
		},
	})
	if err != nil {
		t.Fatalf("contacts_search_contacts: %v", err)
	}

	_, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "contacts_get_contact",
		Arguments: map[string]any{"contact_path": "/carddavhome/card/seed-contact-1.vcf"},
	})
	if err != nil {
		t.Fatalf("contacts_get_contact: %v", err)
	}

	_, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name: "contacts_update_contact",
		Arguments: map[string]any{
			"contact_path": "/carddavhome/card/seed-contact-1.vcf",
			"note":         "Secret Private Contact Note",
			"dry_run":      true,
		},
	})
	if err != nil {
		t.Fatalf("contacts_update_contact dry_run: %v", err)
	}

	_, err = session.CallTool(ctx, &mcp.CallToolParams{
		Name: "contacts_delete_contact",
		Arguments: map[string]any{
			"contact_path": "/carddavhome/card/seed-contact-1.vcf",
			"confirm_name": "Secret Contact Confirm",
			"dry_run":      false,
		},
	})
	if err != nil {
		t.Fatalf("contacts_delete_contact blocked: %v", err)
	}

	logs := logBuf.String()

	// Verify every mcp tool call log line carries a correlation request_id.
	toolLogLines := 0
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, `msg="mcp tool call"`) {
			toolLogLines++
			if !strings.Contains(line, "request_id=req-") {
				t.Errorf("mcp tool call log line missing request_id=req-: %s", line)
			}
		}
	}
	if toolLogLines == 0 {
		t.Fatalf("expected at least one mcp tool call log line\nfull logs:\n%s", logs)
	}

	// Verify rich operational telemetry is present.
	for _, want := range []string{
		`msg="mcp tool call"`,
		"request_id=req-",
		"tool=mail_search_messages",
		"tool=mail_get_message",
		"tool=mail_unsubscribe",
		"tool=mail_create_draft",
		"tool=calendar_list_events",
		"tool=calendar_get_event",
		"tool=calendar_delete_event",
		"tool=calendar_respond_event",
		"tool=calendar_move_event",
		"tool=calendar_delete_calendar",
		"tool=contacts_search_contacts",
		"tool=contacts_get_contact",
		"tool=contacts_update_contact",
		"tool=contacts_delete_contact",
		"error_kind=read_only",
		"has_confirm_name=true",
		"move_method=dry_run",
		"outcome=ok",
		"outcome=blocked",
		"response_bytes=",
		"approx_tokens=",
		"body_chars=",
		"unsub_method=one_click_post",
		"warning_count=0",
		"attendee_count=1",
		"action=delete_event",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("expected logs to contain %q\nfull logs:\n%s", want, logs)
		}
	}

	// Verify ZERO PII, message contents, search terms, or credentials leaked.
	for _, forbidden := range []string{
		"Weekly Digest",
		"news@example.com",
		"Hello newsletter!",
		"secret-search-term",
		"Private Draft Subject",
		"Top secret draft body",
		"Quarterly Planning Invite",
		"secret-calendar-query",
		"alice@icloud.com",
		"boss@example.com",
		"private-attendee@example.com",
		"Secret Calendar Confirm",
		"secret-contact-query",
		"Seed Contact",
		"seed.contact@example.com",
		"Secret Private Contact Note",
		"Secret Contact Confirm",
		"Work",
		"test-bearer-token",
		pass,
	} {
		if strings.Contains(logs, forbidden) {
			t.Errorf("sensitive value %q leaked into logs!\nfull logs:\n%s", forbidden, logs)
		}
	}
}

func TestStatefulSessionToolCallsGetDistinctRequestIDs(t *testing.T) {
	email := "alice@icloud.com"
	pass := "app-secret"
	imapAddr := startTestIMAP(t, email, pass)
	calTS := startTestCalDAV(t)
	cardTS := startTestCardDAV(t)

	cfg := config.Config{
		Email:       email,
		AppPassword: pass,
		FromEmail:   email,
		HTTPAddr:    "127.0.0.1:18420",
		AuthToken:   "test-bearer-token",
		Stateless:   false, // Stateful session mode reuses initialize request context in go-sdk.
		IMAPAddr:    imapAddr,
		SMTPHost:    "127.0.0.1",
		SMTPPort:    587,
		CalDAVURL:   calTS.URL,
		CardDAVURL:  cardTS.URL,
		OpTimeout:   10 * time.Second,
	}

	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	mailSvc := mail.NewService(cfg, mail.WithIMAPDialFunc(func(_ context.Context, addr string) (*imapclient.Client, error) {
		return imapclient.DialInsecure(addr, nil)
	}))
	handler := NewHTTPHandler(Deps{
		Config:   cfg,
		Mail:     mailSvc,
		Calendar: calendar.NewService(cfg, calendar.WithLogger(logger)),
		Contacts: contacts.NewService(cfg),
		Logger:   logger,
	})
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	session := connectMCPClient(t, ts.URL+"/mcp", "test-bearer-token")
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "calendar_list_calendars",
			Arguments: map[string]any{},
		})
		if err != nil || res.IsError {
			t.Fatalf("call %d calendar_list_calendars failed: err=%v res=%+v", i, err, res)
		}
	}

	var ids []string
	for _, line := range strings.Split(logBuf.String(), "\n") {
		if !strings.Contains(line, `msg="mcp tool call"`) {
			continue
		}
		for _, tok := range strings.Fields(line) {
			if strings.HasPrefix(tok, "request_id=") {
				ids = append(ids, strings.TrimPrefix(tok, "request_id="))
			}
		}
	}
	if len(ids) != 2 {
		t.Fatalf("expected 2 tool call request_ids, got %d (%v)\nlogs:\n%s", len(ids), ids, logBuf.String())
	}
	if ids[0] == "" || ids[1] == "" || ids[0] == ids[1] {
		t.Errorf("expected distinct per-call request_ids in stateful mode, got %v", ids)
	}
}

func TestContactsEndToEndCRUDAndTelemetry(t *testing.T) {
	email := "alice@icloud.com"
	pass := "app-secret"
	imapAddr := startTestIMAP(t, email, pass)
	calTS := startTestCalDAV(t)
	cardTS := startTestCardDAV(t)

	cfg := config.Config{
		Email:       email,
		AppPassword: pass,
		FromEmail:   email,
		HTTPAddr:    "127.0.0.1:18420",
		AuthToken:   "test-bearer-token",
		Stateless:   true,
		IMAPAddr:    imapAddr,
		SMTPHost:    "127.0.0.1",
		SMTPPort:    587,
		CalDAVURL:   calTS.URL,
		CardDAVURL:  cardTS.URL,
		OpTimeout:   10 * time.Second,
	}

	var logBuf syncBuffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	mailSvc := mail.NewService(cfg, mail.WithIMAPDialFunc(func(_ context.Context, addr string) (*imapclient.Client, error) {
		return imapclient.DialInsecure(addr, nil)
	}))
	handler := NewHTTPHandler(Deps{
		Config:   cfg,
		Mail:     mailSvc,
		Calendar: calendar.NewService(cfg, calendar.WithLogger(logger)),
		Contacts: contacts.NewService(cfg, contacts.WithLogger(logger)),
		Logger:   logger,
	})
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	session := connectMCPClient(t, ts.URL+"/mcp", "test-bearer-token")
	ctx := context.Background()

	// 1. Create 3 contacts in Acme Labs for pagination + CRUD tests.
	var aliceCreated contacts.ContactDetail
	for _, spec := range []struct {
		given    string
		family   string
		email    string
		phone    string
		birthday string
		note     string
	}{
		{"Alice", "Alpha", "alice.alpha@acmelabs.example", "+1-555-0101", "--05-15", "VIP engineering lead"},
		{"Bob", "Beta", "bob.beta@acmelabs.example", "+1-555-0102", "1988-09-20", "Design partner"},
		{"Carol", "Gamma", "carol.gamma@acmelabs.example", "+1-555-0103", "", "Operations contact"},
	} {
		args := map[string]any{
			"given_name":   spec.given,
			"family_name":  spec.family,
			"organization": "Acme Labs",
			"emails":       []map[string]any{{"type": "WORK", "value": spec.email}},
			"phones":       []map[string]any{{"type": "mobile", "value": spec.phone}},
			"note":         spec.note,
		}
		if spec.birthday != "" {
			args["birthday"] = spec.birthday
		}
		res, err := session.CallTool(ctx, &mcp.CallToolParams{
			Name:      "contacts_create_contact",
			Arguments: args,
		})
		if err != nil {
			t.Fatalf("CallTool contacts_create_contact (%s): %v", spec.given, err)
		}
		if res.IsError {
			t.Fatalf("contacts_create_contact (%s) IsError: %s", spec.given, extractText(t, res))
		}
		var created contacts.ContactDetail
		if err := json.Unmarshal([]byte(extractText(t, res)), &created); err != nil {
			t.Fatalf("unmarshal contacts_create_contact: %v", err)
		}
		if created.ContactPath == "" || created.UID == "" || created.ETag == "" {
			t.Fatalf("created contact missing path/uid/etag: %+v", created)
		}
		if spec.given == "Alice" {
			aliceCreated = created
		}
	}

	// 2. Search with pagination (limit=2, offset=0 then offset=2).
	page1Res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "contacts_search_contacts",
		Arguments: map[string]any{
			"query":  "Acme Labs",
			"limit":  2,
			"offset": 0,
		},
	})
	if err != nil || page1Res.IsError {
		t.Fatalf("contacts_search_contacts page 1 failed: err=%v res=%+v", err, page1Res)
	}
	var page1 contacts.SearchContactsResult
	if err := json.Unmarshal([]byte(extractText(t, page1Res)), &page1); err != nil {
		t.Fatalf("unmarshal search page 1: %v", err)
	}
	if page1.Count != 2 || page1.TotalMatched != 3 || !page1.HasMore || page1.NextOffset != 2 {
		t.Fatalf("unexpected page 1 pagination: %+v", page1)
	}
	if page1.Contacts[0].FullName != "Alice Alpha" || page1.Contacts[1].FullName != "Bob Beta" {
		t.Errorf("unexpected page 1 contacts: %+v", page1.Contacts)
	}

	page2Res, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "contacts_search_contacts",
		Arguments: map[string]any{
			"query":  "Acme Labs",
			"limit":  2,
			"offset": page1.NextOffset,
		},
	})
	if err != nil || page2Res.IsError {
		t.Fatalf("contacts_search_contacts page 2 failed: err=%v res=%+v", err, page2Res)
	}
	var page2 contacts.SearchContactsResult
	if err := json.Unmarshal([]byte(extractText(t, page2Res)), &page2); err != nil {
		t.Fatalf("unmarshal search page 2: %v", err)
	}
	if page2.Count != 1 || page2.TotalMatched != 3 || page2.HasMore || page2.NextOffset != 0 {
		t.Fatalf("unexpected page 2 pagination: %+v", page2)
	}
	if page2.Contacts[0].FullName != "Carol Gamma" {
		t.Errorf("unexpected page 2 contact: %+v", page2.Contacts[0])
	}

	// 3. Get contact by path and by UID.
	getByPathRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "contacts_get_contact",
		Arguments: map[string]any{"contact_path": aliceCreated.ContactPath},
	})
	if err != nil || getByPathRes.IsError {
		t.Fatalf("contacts_get_contact by path failed: err=%v res=%+v", err, getByPathRes)
	}
	var gotByPath contacts.ContactDetail
	if err := json.Unmarshal([]byte(extractText(t, getByPathRes)), &gotByPath); err != nil {
		t.Fatalf("unmarshal get by path: %v", err)
	}
	if gotByPath.FullName != "Alice Alpha" || gotByPath.Birthday != "--05-15" || gotByPath.UID != aliceCreated.UID {
		t.Errorf("unexpected get by path detail: %+v", gotByPath)
	}

	getByUIDRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "contacts_get_contact",
		Arguments: map[string]any{"uid": aliceCreated.UID},
	})
	if err != nil || getByUIDRes.IsError {
		t.Fatalf("contacts_get_contact by uid failed: err=%v res=%+v", err, getByUIDRes)
	}
	var gotByUID contacts.ContactDetail
	if err := json.Unmarshal([]byte(extractText(t, getByUIDRes)), &gotByUID); err != nil {
		t.Fatalf("unmarshal get by uid: %v", err)
	}
	if gotByUID.ContactPath != aliceCreated.ContactPath || gotByUID.FullName != "Alice Alpha" {
		t.Errorf("unexpected get by uid detail: %+v", gotByUID)
	}

	// 4. Update contact: dry_run preview, real update with ETag, stale ETag conflict, and no-op validation error.
	dryUpdateRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "contacts_update_contact",
		Arguments: map[string]any{
			"contact_path": aliceCreated.ContactPath,
			"etag":         aliceCreated.ETag,
			"dry_run":      true,
			"title":        "Staff Engineer Preview",
		},
	})
	if err != nil || dryUpdateRes.IsError {
		t.Fatalf("contacts_update_contact dry_run failed: err=%v res=%+v", err, dryUpdateRes)
	}
	var dryUpdated contacts.ContactDetail
	if err := json.Unmarshal([]byte(extractText(t, dryUpdateRes)), &dryUpdated); err != nil {
		t.Fatalf("unmarshal dry update: %v", err)
	}
	if !dryUpdated.DryRun || dryUpdated.Title != "Staff Engineer Preview" || dryUpdated.ETag != aliceCreated.ETag {
		t.Errorf("unexpected dry_run update detail: %+v", dryUpdated)
	}

	// Verify server copy was untouched by dry_run.
	afterDryGetRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "contacts_get_contact",
		Arguments: map[string]any{"contact_path": aliceCreated.ContactPath},
	})
	if err != nil || afterDryGetRes.IsError {
		t.Fatalf("get after dry_run failed: err=%v", err)
	}
	var afterDry contacts.ContactDetail
	if err := json.Unmarshal([]byte(extractText(t, afterDryGetRes)), &afterDry); err != nil {
		t.Fatalf("unmarshal get after dry_run: %v", err)
	}
	if afterDry.Title != "" || afterDry.ETag != aliceCreated.ETag {
		t.Errorf("dry_run unexpectedly mutated contact: %+v", afterDry)
	}

	// Real update with matching ETag.
	realUpdateRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "contacts_update_contact",
		Arguments: map[string]any{
			"contact_path": aliceCreated.ContactPath,
			"etag":         aliceCreated.ETag,
			"title":        "Principal Engineer",
		},
	})
	if err != nil || realUpdateRes.IsError {
		t.Fatalf("contacts_update_contact real failed: err=%v res=%+v", err, realUpdateRes)
	}
	var realUpdated contacts.ContactDetail
	if err := json.Unmarshal([]byte(extractText(t, realUpdateRes)), &realUpdated); err != nil {
		t.Fatalf("unmarshal real update: %v", err)
	}
	if realUpdated.DryRun || realUpdated.Title != "Principal Engineer" || realUpdated.ETag == "" || realUpdated.ETag == aliceCreated.ETag {
		t.Errorf("unexpected real update detail: %+v (old etag %q)", realUpdated, aliceCreated.ETag)
	}

	// Stale ETag must fail with conflict.
	staleUpdateRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "contacts_update_contact",
		Arguments: map[string]any{
			"contact_path": aliceCreated.ContactPath,
			"etag":         aliceCreated.ETag, // stale
			"title":        "Should Conflict",
		},
	})
	if err != nil {
		t.Fatalf("stale update protocol error: %v", err)
	}
	if !staleUpdateRes.IsError {
		t.Fatalf("expected stale ETag update to fail, got: %s", extractText(t, staleUpdateRes))
	}

	// No-op update (no fields) must fail with validation error.
	noopUpdateRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "contacts_update_contact",
		Arguments: map[string]any{
			"contact_path": aliceCreated.ContactPath,
		},
	})
	if err != nil {
		t.Fatalf("no-op update protocol error: %v", err)
	}
	if !noopUpdateRes.IsError {
		t.Fatalf("expected no-op update to fail, got: %s", extractText(t, noopUpdateRes))
	}

	// 5. Delete contact: missing confirm_name, collection path refusal, dry_run preview, and confirmed delete with ETag.
	noConfirmDelRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "contacts_delete_contact",
		Arguments: map[string]any{
			"contact_path": aliceCreated.ContactPath,
			"dry_run":      false,
		},
	})
	if err != nil {
		t.Fatalf("delete without confirm protocol error: %v", err)
	}
	if !noConfirmDelRes.IsError {
		t.Fatalf("expected delete without confirm_name to fail, got: %s", extractText(t, noConfirmDelRes))
	}

	collectionDelRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "contacts_delete_contact",
		Arguments: map[string]any{
			"contact_path": "/carddavhome/card/",
			"confirm_name": "iCloud Contacts",
			"dry_run":      false,
		},
	})
	if err != nil {
		t.Fatalf("collection delete protocol error: %v", err)
	}
	if !collectionDelRes.IsError {
		t.Fatalf("expected collection path delete to fail, got: %s", extractText(t, collectionDelRes))
	}

	dryDelRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "contacts_delete_contact",
		Arguments: map[string]any{
			"uid":     aliceCreated.UID,
			"dry_run": true,
		},
	})
	if err != nil || dryDelRes.IsError {
		t.Fatalf("contacts_delete_contact dry_run failed: err=%v res=%+v", err, dryDelRes)
	}
	var dryDel contacts.DeleteContactResult
	if err := json.Unmarshal([]byte(extractText(t, dryDelRes)), &dryDel); err != nil {
		t.Fatalf("unmarshal dry_run delete: %v", err)
	}
	if dryDel.Deleted || !dryDel.DryRun || dryDel.FullName != "Alice Alpha" || dryDel.ETag != realUpdated.ETag {
		t.Errorf("unexpected dry_run delete result: %+v", dryDel)
	}

	confirmedDelRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name: "contacts_delete_contact",
		Arguments: map[string]any{
			"contact_path": aliceCreated.ContactPath,
			"confirm_name": "alice alpha",
			"etag":         realUpdated.ETag,
			"dry_run":      false,
		},
	})
	if err != nil || confirmedDelRes.IsError {
		t.Fatalf("contacts_delete_contact confirmed failed: err=%v res=%+v", err, confirmedDelRes)
	}
	var confirmedDel contacts.DeleteContactResult
	if err := json.Unmarshal([]byte(extractText(t, confirmedDelRes)), &confirmedDel); err != nil {
		t.Fatalf("unmarshal confirmed delete: %v", err)
	}
	if !confirmedDel.Deleted || confirmedDel.DryRun || confirmedDel.FullName != "Alice Alpha" {
		t.Errorf("unexpected confirmed delete result: %+v", confirmedDel)
	}

	// Verify deleted contact now returns not_found.
	afterDelGetRes, err := session.CallTool(ctx, &mcp.CallToolParams{
		Name:      "contacts_get_contact",
		Arguments: map[string]any{"contact_path": aliceCreated.ContactPath},
	})
	if err != nil {
		t.Fatalf("get after delete protocol error: %v", err)
	}
	if !afterDelGetRes.IsError {
		t.Fatalf("expected deleted contact get to fail, got: %s", extractText(t, afterDelGetRes))
	}

	// 6. Verify structured telemetry and zero-PII logs.
	logs := logBuf.String()
	for _, want := range []string{
		"tool=contacts_create_contact",
		"tool=contacts_search_contacts",
		"tool=contacts_get_contact",
		"tool=contacts_update_contact",
		"tool=contacts_delete_contact",
		"error_kind=conflict",
		"error_kind=validation",
		"error_kind=confirmation_required",
		"error_kind=not_found",
		"total_matched=3",
		"has_more=true",
		"offset=2",
		"include_groups=false",
		"warning_count=0",
		"has_etag=true",
		"dry_run=true",
		"has_confirm_name=true",
		"deleted=true",
	} {
		if !strings.Contains(logs, want) {
			t.Errorf("expected logs to contain %q\nfull logs:\n%s", want, logs)
		}
	}

	for _, forbidden := range []string{
		"Alice Alpha",
		"alice alpha",
		"Bob Beta",
		"Carol Gamma",
		"Seed Contact",
		"alice.alpha@acmelabs.example",
		"bob.beta@acmelabs.example",
		"carol.gamma@acmelabs.example",
		"seed.contact@example.com",
		"+1-555-0101",
		"Acme Labs",
		"VIP engineering lead",
		"Staff Engineer Preview",
		"Principal Engineer",
		"iCloud Contacts",
		"test-bearer-token",
		pass,
	} {
		if strings.Contains(logs, forbidden) {
			t.Errorf("sensitive value %q leaked into logs!\nfull logs:\n%s", forbidden, logs)
		}
	}
}
