package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/AdrianBinDC/icloud-mcp/internal/calendar"
	"github.com/AdrianBinDC/icloud-mcp/internal/config"
	"github.com/AdrianBinDC/icloud-mcp/internal/contacts"
	"github.com/AdrianBinDC/icloud-mcp/internal/httpx"
	"github.com/AdrianBinDC/icloud-mcp/internal/mail"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
)

func startLocalIMAP(t *testing.T, email, pass string) string {
	t.Helper()
	mem := imapmemserver.New()
	u := imapmemserver.NewUser(email, pass)
	if err := u.Create("INBOX", nil); err != nil {
		t.Fatalf("create INBOX: %v", err)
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

func startLocalDAV(t *testing.T, kind string) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		switch {
		case r.Method == "PROPFIND" && (r.URL.Path == "/" || strings.HasPrefix(r.URL.Path, "/.well-known/")):
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:"><d:response><d:href>/</d:href><d:propstat><d:prop><d:current-user-principal><d:href>/principal/</d:href></d:current-user-principal></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`)
		case r.Method == "PROPFIND" && r.URL.Path == "/principal/" && kind == "caldav":
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:response><d:href>/principal/</d:href><d:propstat><d:prop><c:calendar-home-set><d:href>/calendars/</d:href></c:calendar-home-set></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`)
		case r.Method == "PROPFIND" && r.URL.Path == "/calendars/" && kind == "caldav":
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:" xmlns:c="urn:ietf:params:xml:ns:caldav"><d:response><d:href>/calendars/home/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/><c:calendar/></d:resourcetype><d:displayname>Home</d:displayname><c:supported-calendar-component-set><c:comp name="VEVENT"/></c:supported-calendar-component-set></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`)
		case r.Method == "PROPFIND" && r.URL.Path == "/principal/" && kind == "carddav":
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:" xmlns:card="urn:ietf:params:xml:ns:carddav"><d:response><d:href>/principal/</d:href><d:propstat><d:prop><card:addressbook-home-set><d:href>/carddavhome/</d:href></card:addressbook-home-set></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`)
		case r.Method == "PROPFIND" && r.URL.Path == "/carddavhome/" && kind == "carddav":
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8"?>
<d:multistatus xmlns:d="DAV:" xmlns:card="urn:ietf:params:xml:ns:carddav"><d:response><d:href>/carddavhome/card/</d:href><d:propstat><d:prop><d:resourcetype><d:collection/><card:addressbook/></d:resourcetype><d:displayname>Contacts</d:displayname></d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response></d:multistatus>`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestRunCheckAllPassAndPartialFailure(t *testing.T) {
	email := "alice@icloud.com"
	pass := "secret-pass"
	imapAddr := startLocalIMAP(t, email, pass)
	calTS := startLocalDAV(t, "caldav")
	cardTS := startLocalDAV(t, "carddav")

	cfg := config.Config{
		Email:       email,
		AppPassword: pass,
		FromEmail:   email,
		IMAPAddr:    imapAddr,
		SMTPHost:    "smtp.mail.me.com",
		SMTPPort:    587,
		CalDAVURL:   calTS.URL,
		CardDAVURL:  cardTS.URL,
		OpTimeout:   5 * time.Second,
	}

	dialPlain := mail.WithIMAPDialFunc(func(_ context.Context, addr string) (*imapclient.Client, error) {
		return imapclient.DialInsecure(addr, nil)
	})

	t.Run("all 4 checks pass", func(t *testing.T) {
		mailSvc := mail.NewService(cfg, dialPlain, mail.WithSMTPChecker(func(context.Context) error { return nil }))
		calSvc := calendar.NewService(cfg)
		cardSvc := contacts.NewService(cfg)

		var buf bytes.Buffer
		if err := runCheck(context.Background(), &buf, cfg, mailSvc, calSvc, cardSvc); err != nil {
			t.Fatalf("runCheck() unexpected error: %v\noutput:\n%s", err, buf.String())
		}
		out := buf.String()
		for _, want := range []string{
			"[PASS] Mail IMAP",
			"[PASS] Mail SMTP",
			"[PASS] Calendar CalDAV",
			"[PASS] Contacts CardDAV",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("expected output to contain %q, got:\n%s", want, out)
			}
		}
		if strings.Contains(out, pass) {
			t.Errorf("password leaked into check output")
		}
	})

	t.Run("partial failure still executes all 4 checks and returns error", func(t *testing.T) {
		mailSvc := mail.NewService(cfg, dialPlain, mail.WithSMTPChecker(func(context.Context) error {
			return errors.New("smtp auth rejected")
		}))
		calSvc := calendar.NewService(cfg)
		cardSvc := contacts.NewService(cfg)

		var buf bytes.Buffer
		err := runCheck(context.Background(), &buf, cfg, mailSvc, calSvc, cardSvc)
		if err == nil {
			t.Fatalf("expected error when SMTP check fails")
		}
		out := buf.String()
		if !strings.Contains(out, "[FAIL] Mail SMTP") {
			t.Errorf("expected [FAIL] Mail SMTP in output, got:\n%s", out)
		}
		if !strings.Contains(out, "[PASS] Calendar CalDAV") || !strings.Contains(out, "[PASS] Contacts CardDAV") {
			t.Errorf("expected remaining checks to run after SMTP failure, got:\n%s", out)
		}
	})
}

func TestRunHealthcheck(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", httpx.HealthzHandler("test"))
	ts := httptest.NewServer(mux)
	defer ts.Close()

	addr := strings.TrimPrefix(ts.URL, "http://")
	if err := runHealthcheck(context.Background(), addr); err != nil {
		t.Fatalf("runHealthcheck(%q) unexpected error: %v", addr, err)
	}

	failTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer failTS.Close()

	failAddr := strings.TrimPrefix(failTS.URL, "http://")
	if err := runHealthcheck(context.Background(), failAddr); err == nil {
		t.Fatalf("expected runHealthcheck to fail on 503 response")
	}
}
