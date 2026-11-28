package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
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

func startTestCalDAV(t *testing.T) *httptest.Server {
	t.Helper()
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
			w.Header().Set("Content-Type", "application/xml; charset=utf-8")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav">
  <d:response>
    <d:href>/calendars/home/</d:href>
    <d:propstat>
      <d:prop>
        <d:resourcetype><d:collection/><c:calendar/></d:resourcetype>
        <d:displayname>Home</d:displayname>
        <c:supported-calendar-component-set><c:comp name="VEVENT"/></c:supported-calendar-component-set>
      </d:prop>
      <d:status>HTTP/1.1 200 OK</d:status>
    </d:propstat>
  </d:response>
</d:multistatus>`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

func startTestCardDAV(t *testing.T) *httptest.Server {
	t.Helper()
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

	// 3. Connect authenticated Streamable HTTP MCP client and list all 21 tools.
	session := connectMCPClient(t, ts.URL+"/mcp", "test-bearer-token")
	ctx := context.Background()

	listRes, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(listRes.Tools) != 23 {
		t.Fatalf("ListTools count = %d, want 23", len(listRes.Tools))
	}
	toolNames := make(map[string]bool, len(listRes.Tools))
	for _, tool := range listRes.Tools {
		toolNames[tool.Name] = true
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
		"contacts_list_address_books", "contacts_search_contacts", "contacts_get_contact",
		"contacts_create_contact", "contacts_update_contact", "contacts_delete_contact",
	} {
		if !toolNames[expected] {
			t.Errorf("expected tool %q not registered", expected)
		}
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
		if !strings.Contains(extractText(t, res), "Home") {
			t.Errorf("expected Home calendar in output: %s", extractText(t, res))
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
			{"contacts_create_contact", map[string]any{"full_name": "Jane Doe"}},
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
		Contacts: contacts.NewService(cfg),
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

	logs := logBuf.String()

	// Verify rich operational telemetry is present.
	for _, want := range []string{
		`msg="mcp tool call"`,
		"tool=mail_search_messages",
		"tool=mail_get_message",
		"tool=mail_unsubscribe",
		"tool=mail_create_draft",
		"outcome=ok",
		"outcome=blocked",
		"response_bytes=",
		"approx_tokens=",
		"body_chars=",
		"unsub_method=one_click_post",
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
		"test-bearer-token",
		pass,
	} {
		if strings.Contains(logs, forbidden) {
			t.Errorf("sensitive value %q leaked into logs!\nfull logs:\n%s", forbidden, logs)
		}
	}
}
