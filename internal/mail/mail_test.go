package mail

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AdrianBinDC/icloud-mcp/internal/config"
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	gomail "github.com/wneessen/go-mail"
)

const (
	testEmail    = "alice@icloud.com"
	testPassword = "abcd-efgh-ijkl-mnop"
)

// testIMAPHarness runs an in-memory IMAP server over real TCP sockets.
type testIMAPHarness struct {
	addr string
	user *imapmemserver.User
	srv  *imapserver.Server
}

func startTestIMAP(t *testing.T, withSpecialUseAttrs bool) *testIMAPHarness {
	t.Helper()

	memSrv := imapmemserver.New()
	user := imapmemserver.NewUser(testEmail, testPassword)
	memSrv.AddUser(user)

	// Create standard iCloud mailbox layout.
	mustCreateMailbox := func(name string, attr imap.MailboxAttr) {
		var opts *imap.CreateOptions
		if withSpecialUseAttrs && attr != "" {
			opts = &imap.CreateOptions{SpecialUse: []imap.MailboxAttr{attr}}
		}
		if err := user.Create(name, opts); err != nil {
			t.Fatalf("create mailbox %q: %v", name, err)
		}
	}
	mustCreateMailbox("INBOX", "")
	mustCreateMailbox("Sent Messages", imap.MailboxAttrSent)
	mustCreateMailbox("Drafts", imap.MailboxAttrDrafts)
	mustCreateMailbox("Deleted Messages", imap.MailboxAttrTrash)
	mustCreateMailbox("Archive", imap.MailboxAttrArchive)
	mustCreateMailbox("Junk", imap.MailboxAttrJunk)
	mustCreateMailbox("Work", "")

	caps := imap.CapSet{
		imap.CapIMAP4rev1:        {},
		imap.CapIMAP4rev2:        {},
		imap.CapMove:             {},
		imap.CapUIDPlus:          {},
		imap.CapListStatus:       {},
		imap.CapSpecialUse:       {},
		imap.CapCreateSpecialUse: {},
	}

	srv := imapserver.New(&imapserver.Options{
		NewSession: func(conn *imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return memSrv.NewSession(), nil, nil
		},
		Caps:         caps,
		InsecureAuth: true,
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen IMAP: %v", err)
	}

	go func() {
		_ = srv.Serve(ln)
	}()

	t.Cleanup(func() {
		_ = srv.Close()
		_ = ln.Close()
	})

	return &testIMAPHarness{
		addr: ln.Addr().String(),
		user: user,
		srv:  srv,
	}
}

func (h *testIMAPHarness) appendMessage(t *testing.T, mailbox string, raw string, flags ...imap.Flag) uint32 {
	t.Helper()
	lr := &bytesLiteralReader{Reader: bytes.NewReader([]byte(raw)), size: int64(len(raw))}
	data, err := h.user.Append(mailbox, lr, &imap.AppendOptions{
		Flags: flags,
		Time:  time.Now(),
	})
	if err != nil {
		t.Fatalf("append to %q: %v", mailbox, err)
	}
	return uint32(data.UID)
}

type bytesLiteralReader struct {
	*bytes.Reader
	size int64
}

func (b *bytesLiteralReader) Size() int64 { return b.size }

func baseTestConfig(imapAddr string) config.Config {
	return config.Config{
		Email:       testEmail,
		AppPassword: testPassword,
		FromEmail:   testEmail,
		FromName:    "Alice Tester",
		IMAPAddr:    imapAddr,
		SMTPHost:    "127.0.0.1",
		SMTPPort:    587,
		OpTimeout:   10 * time.Second,
	}
}

// mockSMTPMessage records a message received by mockSMTPServer.
type mockSMTPMessage struct {
	MailFrom string
	RcptTo   []string
	Data     string
}

// mockSMTPServer is a minimal STARTTLS + AUTH PLAIN SMTP test server.
type mockSMTPServer struct {
	host        string
	port        int
	tlsConfig   *tls.Config
	mu          sync.Mutex
	messages    []mockSMTPMessage
	authCount   int
	rejectAuth  bool
	ln          net.Listener
}

func startMockSMTPServer(t *testing.T) *mockSMTPServer {
	t.Helper()

	cert := generateSelfSignedCert(t)
	srvTLS := &tls.Config{Certificates: []tls.Certificate{cert}}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen SMTP: %v", err)
	}
	host, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)

	s := &mockSMTPServer{
		host:      host,
		port:      port,
		tlsConfig: srvTLS,
		ln:        ln,
	}

	go s.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return s
}

func (s *mockSMTPServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handleConn(conn)
	}
}

func (s *mockSMTPServer) handleConn(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

	rw := bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
	writeLine := func(line string) error {
		_, err := rw.WriteString(line + "\r\n")
		if err != nil {
			return err
		}
		return rw.Flush()
	}

	_ = writeLine("220 mock.smtp.local ESMTP ready")

	var (
		inTLS   bool
		curMsg  mockSMTPMessage
		inData  bool
		dataBuf strings.Builder
	)

	for {
		line, err := rw.ReadString('\n')
		if err != nil {
			return
		}
		trimmed := strings.TrimRight(line, "\r\n")

		if inData {
			if trimmed == "." {
				inData = false
				curMsg.Data = dataBuf.String()
				s.mu.Lock()
				s.messages = append(s.messages, curMsg)
				s.mu.Unlock()
				curMsg = mockSMTPMessage{}
				dataBuf.Reset()
				_ = writeLine("250 2.0.0 OK queued")
				continue
			}
			if strings.HasPrefix(trimmed, "..") {
				trimmed = trimmed[1:]
			}
			dataBuf.WriteString(trimmed + "\r\n")
			continue
		}

		upper := strings.ToUpper(trimmed)
		switch {
		case strings.HasPrefix(upper, "EHLO") || strings.HasPrefix(upper, "HELO"):
			_ = writeLine("250-mock.smtp.local")
			if !inTLS {
				_ = writeLine("250-STARTTLS")
			}
			_ = writeLine("250-AUTH PLAIN LOGIN")
			_ = writeLine("250 OK")

		case upper == "STARTTLS":
			_ = writeLine("220 Ready to start TLS")
			tlsConn := tls.Server(conn, s.tlsConfig)
			if err := tlsConn.Handshake(); err != nil {
				return
			}
			conn = tlsConn
			rw = bufio.NewReadWriter(bufio.NewReader(conn), bufio.NewWriter(conn))
			inTLS = true

		case strings.HasPrefix(upper, "AUTH PLAIN"):
			parts := strings.SplitN(trimmed, " ", 3)
			var payload string
			if len(parts) == 3 {
				payload = parts[2]
			} else {
				_ = writeLine("334 ")
				next, err := rw.ReadString('\n')
				if err != nil {
					return
				}
				payload = strings.TrimSpace(next)
			}
			raw, err := base64.StdEncoding.DecodeString(payload)
			s.mu.Lock()
			reject := s.rejectAuth
			s.mu.Unlock()
			if err != nil || reject || !bytes.Contains(raw, []byte(testPassword)) {
				_ = writeLine("535 5.7.8 Authentication credentials invalid")
				continue
			}
			s.mu.Lock()
			s.authCount++
			s.mu.Unlock()
			_ = writeLine("235 2.7.0 Authentication successful")

		case strings.HasPrefix(upper, "MAIL FROM:"):
			curMsg = mockSMTPMessage{MailFrom: strings.TrimSpace(trimmed[len("MAIL FROM:"):])}
			_ = writeLine("250 OK")

		case strings.HasPrefix(upper, "RCPT TO:"):
			curMsg.RcptTo = append(curMsg.RcptTo, strings.TrimSpace(trimmed[len("RCPT TO:"):]))
			_ = writeLine("250 OK")

		case upper == "DATA":
			inData = true
			dataBuf.Reset()
			_ = writeLine("354 Start mail input; end with <CRLF>.<CRLF>")

		case upper == "RSET":
			curMsg = mockSMTPMessage{}
			_ = writeLine("250 OK")

		case upper == "NOOP":
			_ = writeLine("250 OK")

		case upper == "QUIT":
			_ = writeLine("221 Bye")
			return

		default:
			_ = writeLine("502 Command not implemented")
		}
	}
}

func (s *mockSMTPServer) snapshot() (int, []mockSMTPMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := make([]mockSMTPMessage, len(s.messages))
	copy(copied, s.messages)
	return s.authCount, copied
}

func generateSelfSignedCert(t *testing.T) tls.Certificate {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
	}
}

func TestListMailboxesAndSpecialUseResolution(t *testing.T) {
	for _, withAttrs := range []bool{true, false} {
		name := "with_special_use_attrs"
		if !withAttrs {
			name = "icloud_name_fallback"
		}
		t.Run(name, func(t *testing.T) {
			harness := startTestIMAP(t, withAttrs)
			harness.appendMessage(t, "INBOX", "From: bob@example.com\r\nSubject: Hi\r\n\r\nBody\r\n")
			harness.appendMessage(t, "INBOX", "From: carol@example.com\r\nSubject: Read\r\n\r\nBody\r\n", imap.FlagSeen)

			svc := NewService(baseTestConfig(harness.addr), WithAllowPlainIMAP(true))
			mboxes, err := svc.ListMailboxes(context.Background(), true)
			if err != nil {
				t.Fatalf("ListMailboxes: %v", err)
			}

			roles := make(map[string]Mailbox)
			for _, mb := range mboxes {
				roles[mb.Name] = mb
			}

			wantRoles := map[string]string{
				"INBOX":            "inbox",
				"Sent Messages":    "sent",
				"Drafts":           "drafts",
				"Deleted Messages": "trash",
				"Archive":          "archive",
				"Junk":             "junk",
				"Work":             "custom",
			}
			for mboxName, wantRole := range wantRoles {
				got, ok := roles[mboxName]
				if !ok {
					t.Fatalf("missing mailbox %q in ListMailboxes result", mboxName)
				}
				if got.Role != wantRole {
					t.Errorf("mailbox %q role = %q, want %q", mboxName, got.Role, wantRole)
				}
			}

			inbox := roles["INBOX"]
			if inbox.NumMessages == nil || *inbox.NumMessages != 2 {
				t.Errorf("INBOX NumMessages = %v, want 2", inbox.NumMessages)
			}
			if inbox.NumUnseen == nil || *inbox.NumUnseen != 1 {
				t.Errorf("INBOX NumUnseen = %v, want 1", inbox.NumUnseen)
			}
		})
	}
}

func TestSearchMessagesNewslettersOnlyBeforeLimit(t *testing.T) {
	harness := startTestIMAP(t, true)

	// Append 2 older newsletters first (UIDs 1 & 2).
	uidNews1 := harness.appendMessage(t, "INBOX",
		"From: Weekly News <news@example.com>\r\n"+
			"To: alice@icloud.com\r\n"+
			"Subject: Issue 1\r\n"+
			"Date: Mon, 01 Jan 2024 10:00:00 +0000\r\n"+
			"List-Unsubscribe: <https://news.example.com/unsub?id=1>\r\n"+
			"List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n"+
			"List-ID: <weekly.example.com>\r\n"+
			"\r\nHello newsletter 1\r\n")

	uidNews2 := harness.appendMessage(t, "INBOX",
		"From: Digest <digest@example.com>\r\n"+
			"To: alice@icloud.com\r\n"+
			"Subject: Digest 2\r\n"+
			"Date: Tue, 02 Jan 2024 10:00:00 +0000\r\n"+
			"List-ID: <digest.example.com>\r\n"+
			"\r\nHello newsletter 2\r\n")

	// Append 5 newer regular emails (UIDs 3..7) so naive post-limit filtering would return 0 newsletters.
	for i := 1; i <= 5; i++ {
		flags := []imap.Flag{}
		if i%2 == 0 {
			flags = append(flags, imap.FlagSeen)
		}
		if i == 5 {
			flags = append(flags, imap.FlagFlagged)
		}
		harness.appendMessage(t, "INBOX",
			fmt.Sprintf("From: friend%d@example.com\r\nTo: alice@icloud.com\r\nSubject: Regular %d\r\nDate: Wed, 03 Jan 2024 10:0%d:00 +0000\r\n\r\nRegular mail %d\r\n", i, i, i, i),
			flags...)
	}

	svc := NewService(baseTestConfig(harness.addr), WithAllowPlainIMAP(true))

	got, err := svc.SearchMessages(context.Background(), SearchRequest{
		Mailbox:         "INBOX",
		NewslettersOnly: true,
		Limit:           2,
	})
	if err != nil {
		t.Fatalf("SearchMessages newsletters_only: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 newsletters before limit, got %d: %+v", len(got), got)
	}
	// Newest UID first: uidNews2 then uidNews1.
	if got[0].UID != uidNews2 || got[1].UID != uidNews1 {
		t.Fatalf("UID order = [%d, %d], want [%d, %d]", got[0].UID, got[1].UID, uidNews2, uidNews1)
	}
	if !got[0].IsNewsletter || got[0].HasOneClickUnsubscribe || got[0].ListID != "<digest.example.com>" {
		t.Errorf("unexpected summary[0]: %+v", got[0])
	}
	if !got[1].IsNewsletter || !got[1].HasOneClickUnsubscribe || got[1].ListID != "<weekly.example.com>" {
		t.Errorf("unexpected summary[1]: %+v", got[1])
	}

	// Verify flagged_only filter.
	flagged, err := svc.SearchMessages(context.Background(), SearchRequest{FlaggedOnly: true})
	if err != nil {
		t.Fatalf("SearchMessages flagged_only: %v", err)
	}
	if len(flagged) != 1 || flagged[0].Subject != "Regular 5" || !flagged[0].Flagged {
		t.Errorf("unexpected flagged search result: %+v", flagged)
	}
}

func TestGetMessageBodyPeekCharsetHTMLTruncationAttachments(t *testing.T) {
	harness := startTestIMAP(t, true)
	svc := NewService(baseTestConfig(harness.addr), WithAllowPlainIMAP(true))
	ctx := context.Background()

	// 1. ISO-8859-1 unread message -> verify BODY.PEEK does NOT set \Seen and decodes "café".
	isoMsg := "From: Pierre <pierre@example.fr>\r\n" +
		"To: alice@icloud.com\r\n" +
		"Subject: Cafe\r\n" +
		"Message-ID: <iso-1@example.fr>\r\n" +
		"Content-Type: text/plain; charset=iso-8859-1\r\n" +
		"Content-Transfer-Encoding: 8bit\r\n" +
		"\r\n" +
		"Bonjour, un caf\xe9 s'il vous pla\xeet!\r\n"
	uidISO := harness.appendMessage(t, "INBOX", isoMsg)

	detail, err := svc.GetMessage(ctx, GetMessageRequest{UID: uidISO, MarkAsRead: false})
	if err != nil {
		t.Fatalf("GetMessage ISO: %v", err)
	}
	if !strings.Contains(detail.Body, "café") || !strings.Contains(detail.Body, "plaît") {
		t.Errorf("ISO-8859-1 decoding failed, got body %q", detail.Body)
	}

	// Confirm message is still unread (BODY.PEEK did not mark \Seen).
	summaries, err := svc.SearchMessages(ctx, SearchRequest{UnreadOnly: true})
	if err != nil {
		t.Fatalf("SearchMessages unread: %v", err)
	}
	foundUnread := false
	for _, s := range summaries {
		if s.UID == uidISO && s.Unread {
			foundUnread = true
		}
	}
	if !foundUnread {
		t.Fatalf("BODY.PEEK unexpectedly marked UID %d as \\Seen", uidISO)
	}

	// Now fetch with MarkAsRead: true and confirm \Seen is set.
	if _, err := svc.GetMessage(ctx, GetMessageRequest{UID: uidISO, MarkAsRead: true}); err != nil {
		t.Fatalf("GetMessage MarkAsRead: %v", err)
	}
	summariesAfter, err := svc.SearchMessages(ctx, SearchRequest{UnreadOnly: true})
	if err != nil {
		t.Fatalf("SearchMessages unread after MarkAsRead: %v", err)
	}
	for _, s := range summariesAfter {
		if s.UID == uidISO {
			t.Fatalf("expected UID %d to be marked \\Seen after MarkAsRead=true", uidISO)
		}
	}

	// 2. HTML-only message with <script> and <style> plus truncation + optional RawHTML.
	htmlMsg := "From: Shop <shop@example.com>\r\n" +
		"To: alice@icloud.com\r\n" +
		"Subject: HTML Promo\r\n" +
		"Content-Type: text/html; charset=utf-8\r\n" +
		"\r\n" +
		"<html><head><style>.hidden{display:none;color:#fff;}</style></head>" +
		"<body><script>evilCode();</script><h1>Big Sale</h1><p>Save <b>50%</b> today on all items!</p></body></html>\r\n"
	uidHTML := harness.appendMessage(t, "INBOX", htmlMsg)

	htmlDetail, err := svc.GetMessage(ctx, GetMessageRequest{
		UID:            uidHTML,
		IncludeRawHTML: false,
		MaxBodyChars:   20,
	})
	if err != nil {
		t.Fatalf("GetMessage HTML: %v", err)
	}
	if strings.Contains(htmlDetail.Body, "evilCode") || strings.Contains(htmlDetail.Body, "display:none") {
		t.Errorf("script/style leaked into stripped body: %q", htmlDetail.Body)
	}
	if !strings.Contains(htmlDetail.Body, "Big Sale") {
		t.Errorf("expected stripped HTML text, got: %q", htmlDetail.Body)
	}
	if !htmlDetail.BodyTruncated || !strings.Contains(htmlDetail.Body, "[truncated ") {
		t.Errorf("expected truncation marker, got truncated=%v body=%q", htmlDetail.BodyTruncated, htmlDetail.Body)
	}
	if htmlDetail.RawHTML != "" {
		t.Errorf("expected empty RawHTML when IncludeRawHTML=false")
	}

	htmlRawDetail, err := svc.GetMessage(ctx, GetMessageRequest{
		UID:            uidHTML,
		IncludeRawHTML: true,
	})
	if err != nil {
		t.Fatalf("GetMessage IncludeRawHTML: %v", err)
	}
	if !strings.Contains(htmlRawDetail.RawHTML, "<h1>Big Sale</h1>") {
		t.Errorf("expected RawHTML populated, got %q", htmlRawDetail.RawHTML)
	}

	// 3. Multipart message with attachment metadata.
	attMsg := "From: Reports <reports@example.com>\r\n" +
		"To: alice@icloud.com\r\n" +
		"Subject: Q4 Report\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/mixed; boundary=\"BOUND123\"\r\n" +
		"\r\n" +
		"--BOUND123\r\n" +
		"Content-Type: text/plain; charset=utf-8\r\n\r\n" +
		"See attached PDF.\r\n" +
		"--BOUND123\r\n" +
		"Content-Type: application/pdf; name=\"report.pdf\"\r\n" +
		"Content-Disposition: attachment; filename=\"report.pdf\"\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" +
		base64.StdEncoding.EncodeToString([]byte("PDF-BYTES-12345")) + "\r\n" +
		"--BOUND123--\r\n"
	uidAtt := harness.appendMessage(t, "INBOX", attMsg)

	attDetail, err := svc.GetMessage(ctx, GetMessageRequest{UID: uidAtt})
	if err != nil {
		t.Fatalf("GetMessage attachment: %v", err)
	}
	if len(attDetail.Attachments) != 1 {
		t.Fatalf("expected 1 attachment, got %+v", attDetail.Attachments)
	}
	att := attDetail.Attachments[0]
	if att.Filename != "report.pdf" || att.ContentType != "application/pdf" || att.SizeBytes != int64(len("PDF-BYTES-12345")) {
		t.Errorf("unexpected attachment metadata: %+v", att)
	}
}

func TestCreateDraft(t *testing.T) {
	harness := startTestIMAP(t, true)
	svc := NewService(baseTestConfig(harness.addr), WithAllowPlainIMAP(true))
	ctx := context.Background()

	res, err := svc.CreateDraft(ctx, CreateDraftRequest{
		To:         []string{"bob@example.com"},
		Cc:         []string{"carol@example.com"},
		Subject:    "Draft Proposal",
		Body:       "Plain draft body",
		HTMLBody:   "<p>HTML draft body</p>",
		InReplyTo:  "orig-1@example.com",
		References: []string{"<root-0@example.com>", "orig-1@example.com"},
	})
	if err != nil {
		t.Fatalf("CreateDraft: %v", err)
	}
	if res.Mailbox != "Drafts" || res.MessageID == "" {
		t.Fatalf("unexpected DraftResult: %+v", res)
	}

	drafts, err := svc.SearchMessages(ctx, SearchRequest{Mailbox: "drafts"})
	if err != nil {
		t.Fatalf("SearchMessages drafts: %v", err)
	}
	if len(drafts) != 1 {
		t.Fatalf("expected 1 draft, got %d", len(drafts))
	}

	hasDraft, hasSeen := false, false
	for _, f := range drafts[0].Flags {
		if f == string(imap.FlagDraft) {
			hasDraft = true
		}
		if f == string(imap.FlagSeen) {
			hasSeen = true
		}
	}
	if !hasDraft || !hasSeen {
		t.Errorf("draft flags = %v, want both \\Draft and \\Seen", drafts[0].Flags)
	}

	detail, err := svc.GetMessage(ctx, GetMessageRequest{Mailbox: "drafts", UID: drafts[0].UID, IncludeRawHTML: true})
	if err != nil {
		t.Fatalf("GetMessage draft: %v", err)
	}
	if detail.Subject != "Draft Proposal" || detail.InReplyTo != "<orig-1@example.com>" || len(detail.References) != 2 {
		t.Errorf("unexpected draft detail: %+v", detail)
	}
	if !strings.Contains(detail.Body, "Plain draft body") || !strings.Contains(detail.RawHTML, "HTML draft body") {
		t.Errorf("unexpected draft body/html: body=%q html=%q", detail.Body, detail.RawHTML)
	}
}

func TestSendMessageCheckSMTPNoDuplicateSentAppendAndGuards(t *testing.T) {
	harness := startTestIMAP(t, true)
	smtpSrv := startMockSMTPServer(t)

	cfg := baseTestConfig(harness.addr)
	cfg.SMTPHost = smtpSrv.host
	cfg.SMTPPort = smtpSrv.port

	clientTLS := &tls.Config{InsecureSkipVerify: true}
	svc := NewService(cfg, WithAllowPlainIMAP(true), WithTLSConfig(clientTLS))
	ctx := context.Background()

	// 1. CheckSMTP authenticates over STARTTLS without sending any message.
	if err := svc.CheckSMTP(ctx); err != nil {
		t.Fatalf("CheckSMTP: %v", err)
	}
	authCount, sentMsgs := smtpSrv.snapshot()
	if authCount != 1 || len(sentMsgs) != 0 {
		t.Fatalf("after CheckSMTP: authCount=%d sentMsgs=%d, want 1 and 0", authCount, len(sentMsgs))
	}

	// 2. SendMessage delivers via SMTP STARTTLS and does NOT IMAP APPEND to Sent Messages.
	sendRes, err := svc.SendMessage(ctx, SendMessageRequest{
		To:        []string{"bob@example.com"},
		Cc:        []string{"carol@example.com"},
		Bcc:       []string{"secret@example.com"},
		Subject:   "Hello via STARTTLS",
		Body:      "Body text here",
		InReplyTo: "<parent@example.com>",
	})
	if err != nil {
		t.Fatalf("SendMessage: %v", err)
	}
	if !sendRes.Sent || sendRes.MessageID == "" || sendRes.BccCount != 1 {
		t.Fatalf("unexpected SendResult: %+v", sendRes)
	}

	_, sentMsgs = smtpSrv.snapshot()
	if len(sentMsgs) != 1 {
		t.Fatalf("expected 1 SMTP message delivered, got %d", len(sentMsgs))
	}
	if !strings.Contains(sentMsgs[0].Data, "Subject: Hello via STARTTLS") ||
		!strings.Contains(sentMsgs[0].Data, "In-Reply-To: <parent@example.com>") {
		t.Errorf("unexpected SMTP payload:\n%s", sentMsgs[0].Data)
	}

	// Verify Sent Messages in IMAP is STILL EMPTY (no duplicate IMAP APPEND!).
	sentFolder, err := svc.SearchMessages(ctx, SearchRequest{Mailbox: "sent"})
	if err != nil {
		t.Fatalf("SearchMessages sent: %v", err)
	}
	if len(sentFolder) != 0 {
		t.Fatalf("Sent Messages has %d messages; SendMessage MUST NOT IMAP APPEND duplicates", len(sentFolder))
	}

	// 3. ICLOUD_DISABLE_SEND blocks SendMessage while still allowing CreateDraft.
	noSendCfg := cfg
	noSendCfg.DisableSend = true
	noSendSvc := NewService(noSendCfg, WithAllowPlainIMAP(true), WithTLSConfig(clientTLS))

	_, err = noSendSvc.SendMessage(ctx, SendMessageRequest{
		To:      []string{"bob@example.com"},
		Subject: "Blocked",
		Body:    "Should not send",
	})
	if !errors.Is(err, ErrSendDisabled) {
		t.Fatalf("expected ErrSendDisabled, got %v", err)
	}
	if _, err := noSendSvc.CreateDraft(ctx, CreateDraftRequest{Subject: "Allowed Draft", Body: "ok"}); err != nil {
		t.Fatalf("CreateDraft should succeed when DisableSend=true, got %v", err)
	}

	// 4. ICLOUD_READ_ONLY blocks all mutating operations.
	roCfg := cfg
	roCfg.ReadOnly = true
	roSvc := NewService(roCfg, WithAllowPlainIMAP(true), WithTLSConfig(clientTLS))
	seen := true
	if _, err := roSvc.SendMessage(ctx, SendMessageRequest{To: []string{"a@b.com"}, Subject: "s", Body: "b"}); !errors.Is(err, ErrReadOnly) {
		t.Errorf("ReadOnly SendMessage err = %v", err)
	}
	if _, err := roSvc.CreateDraft(ctx, CreateDraftRequest{Subject: "s", Body: "b"}); !errors.Is(err, ErrReadOnly) {
		t.Errorf("ReadOnly CreateDraft err = %v", err)
	}
	if err := roSvc.UpdateFlags(ctx, UpdateFlagsRequest{UIDs: []uint32{1}, Seen: &seen}); !errors.Is(err, ErrReadOnly) {
		t.Errorf("ReadOnly UpdateFlags err = %v", err)
	}
	if err := roSvc.MoveMessage(ctx, MoveMessageRequest{UIDs: []uint32{1}, DestinationMailbox: "archive"}); !errors.Is(err, ErrReadOnly) {
		t.Errorf("ReadOnly MoveMessage err = %v", err)
	}
	if err := roSvc.DeleteMessage(ctx, DeleteMessageRequest{UIDs: []uint32{1}}); !errors.Is(err, ErrReadOnly) {
		t.Errorf("ReadOnly DeleteMessage err = %v", err)
	}
}

func TestUpdateFlagsMoveAndDelete(t *testing.T) {
	harness := startTestIMAP(t, true)
	svc := NewService(baseTestConfig(harness.addr), WithAllowPlainIMAP(true))
	ctx := context.Background()

	uid1 := harness.appendMessage(t, "INBOX", "From: a@example.com\r\nSubject: Msg 1\r\n\r\nOne\r\n")
	uid2 := harness.appendMessage(t, "INBOX", "From: b@example.com\r\nSubject: Msg 2\r\n\r\nTwo\r\n")

	// UpdateFlags: set seen + flagged.
	tr, fa := true, false
	if err := svc.UpdateFlags(ctx, UpdateFlagsRequest{
		Mailbox: "INBOX",
		UIDs:    []uint32{uid1},
		Seen:    &tr,
		Flagged: &tr,
	}); err != nil {
		t.Fatalf("UpdateFlags add: %v", err)
	}
	msgs, err := svc.SearchMessages(ctx, SearchRequest{Mailbox: "INBOX", FlaggedOnly: true})
	if err != nil || len(msgs) != 1 || msgs[0].UID != uid1 || msgs[0].Unread {
		t.Fatalf("after UpdateFlags add: msgs=%+v err=%v", msgs, err)
	}

	// Remove seen flag.
	if err := svc.UpdateFlags(ctx, UpdateFlagsRequest{
		Mailbox: "INBOX",
		UIDs:    []uint32{uid1},
		Seen:    &fa,
	}); err != nil {
		t.Fatalf("UpdateFlags remove: %v", err)
	}
	msgs, err = svc.SearchMessages(ctx, SearchRequest{Mailbox: "INBOX", UnreadOnly: true})
	if err != nil || len(msgs) != 2 {
		t.Fatalf("expected 2 unread messages after removing \\Seen, got %+v err=%v", msgs, err)
	}

	// MoveMessage uid1 to "archive" alias.
	if err := svc.MoveMessage(ctx, MoveMessageRequest{
		SourceMailbox:      "INBOX",
		UIDs:               []uint32{uid1},
		DestinationMailbox: "archive",
	}); err != nil {
		t.Fatalf("MoveMessage: %v", err)
	}
	archived, err := svc.SearchMessages(ctx, SearchRequest{Mailbox: "archive"})
	if err != nil || len(archived) != 1 || archived[0].Subject != "Msg 1" {
		t.Fatalf("expected Msg 1 in Archive, got %+v err=%v", archived, err)
	}

	// DeleteMessage (non-permanent) moves uid2 to Deleted Messages (Trash).
	if err := svc.DeleteMessage(ctx, DeleteMessageRequest{
		Mailbox:   "INBOX",
		UIDs:      []uint32{uid2},
		Permanent: false,
	}); err != nil {
		t.Fatalf("DeleteMessage trash: %v", err)
	}
	inboxAfter, _ := svc.SearchMessages(ctx, SearchRequest{Mailbox: "INBOX"})
	if len(inboxAfter) != 0 {
		t.Fatalf("expected INBOX empty, got %d", len(inboxAfter))
	}
	trashMsgs, err := svc.SearchMessages(ctx, SearchRequest{Mailbox: "trash"})
	if err != nil || len(trashMsgs) != 1 || trashMsgs[0].Subject != "Msg 2" {
		t.Fatalf("expected Msg 2 in Deleted Messages, got %+v err=%v", trashMsgs, err)
	}

	// DeleteMessage (permanent) expunges from Deleted Messages.
	if err := svc.DeleteMessage(ctx, DeleteMessageRequest{
		Mailbox:   "trash",
		UIDs:      []uint32{trashMsgs[0].UID},
		Permanent: true,
	}); err != nil {
		t.Fatalf("DeleteMessage permanent: %v", err)
	}
	trashAfter, err := svc.SearchMessages(ctx, SearchRequest{Mailbox: "trash"})
	if err != nil || len(trashAfter) != 0 {
		t.Fatalf("expected Trash empty after permanent delete, got %+v err=%v", trashAfter, err)
	}
}

func TestUnsubscribeWorkflows(t *testing.T) {
	harness := startTestIMAP(t, true)
	ctx := context.Background()

	// 1. Tier 1: RFC 8058 One-Click POST + commas inside <...> + archive_after.
	var (
		gotMethod      string
		gotContentType string
		gotBody        string
		gotQuery       string
		postCalls      atomic.Int32
	)
	oneClickSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		postCalls.Add(1)
		gotMethod = r.Method
		gotContentType = r.Header.Get("Content-Type")
		gotQuery = r.URL.RawQuery
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusOK)
	}))
	defer oneClickSrv.Close()

	oneClickURLWithCommas := oneClickSrv.URL + "/unsub?ids=1,2,3&token=abc,def"
	uidOneClick := harness.appendMessage(t, "INBOX",
		"From: News <news@example.com>\r\n"+
			"Subject: One Click News\r\n"+
			"List-Unsubscribe: <"+oneClickURLWithCommas+">, <mailto:unsub@example.com?subject=Leave>\r\n"+
			"List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n"+
			"\r\nNewsletter body\r\n")

	svc := NewService(
		baseTestConfig(harness.addr),
		WithAllowPlainIMAP(true),
		WithAllowLocalUnsubscribe(true),
		WithUnsubscribeHTTPClient(oneClickSrv.Client()),
	)

	// DryRun allowed even in ReadOnly mode and triggers ZERO HTTP requests.
	roCfg := baseTestConfig(harness.addr)
	roCfg.ReadOnly = true
	roSvc := NewService(
		roCfg,
		WithAllowPlainIMAP(true),
		WithAllowLocalUnsubscribe(true),
		WithUnsubscribeHTTPClient(oneClickSrv.Client()),
	)
	dryRes, err := roSvc.Unsubscribe(ctx, UnsubscribeRequest{UID: uidOneClick, DryRun: true})
	if err != nil {
		t.Fatalf("Unsubscribe dry_run in read-only: %v", err)
	}
	if dryRes.Status != "dry_run" || dryRes.Method != "one_click_post" || dryRes.Target != oneClickURLWithCommas {
		t.Fatalf("unexpected dry_run result: %+v", dryRes)
	}
	if postCalls.Load() != 0 {
		t.Fatalf("dry_run unexpectedly performed HTTP POST")
	}
	if _, err := roSvc.Unsubscribe(ctx, UnsubscribeRequest{UID: uidOneClick, DryRun: false}); !errors.Is(err, ErrReadOnly) {
		t.Fatalf("expected ErrReadOnly for non-dry-run unsubscribe in read-only mode, got %v", err)
	}

	// Real Tier 1 execution with archive_after: true.
	res, err := svc.Unsubscribe(ctx, UnsubscribeRequest{UID: uidOneClick, ArchiveAfter: true})
	if err != nil {
		t.Fatalf("Unsubscribe one_click_post: %v", err)
	}
	if res.Status != "unsubscribed" || res.Method != "one_click_post" || !res.Archived {
		t.Fatalf("unexpected one-click result: %+v", res)
	}
	if gotMethod != http.MethodPost || gotContentType != "application/x-www-form-urlencoded" || gotBody != "List-Unsubscribe=One-Click" {
		t.Errorf("unexpected POST request: method=%q ct=%q body=%q", gotMethod, gotContentType, gotBody)
	}
	if gotQuery != "ids=1,2,3&token=abc,def" {
		t.Errorf("commas inside <...> were mangled: query=%q", gotQuery)
	}
	archived, err := svc.SearchMessages(ctx, SearchRequest{Mailbox: "archive"})
	if err != nil || len(archived) != 1 || archived[0].Subject != "One Click News" {
		t.Fatalf("expected message archived after unsubscribe, got %+v err=%v", archived, err)
	}

	// 2. Tier 2: mailto: unsubscribe (including fallback when Tier 1 returns 500).
	failingOneClickSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer failingOneClickSrv.Close()

	var sentMailtoMsg *gomail.Msg
	svcMailto := NewService(
		baseTestConfig(harness.addr),
		WithAllowPlainIMAP(true),
		WithAllowLocalUnsubscribe(true),
		WithUnsubscribeHTTPClient(failingOneClickSrv.Client()),
		WithSMTPSender(func(ctx context.Context, msg *gomail.Msg) error {
			sentMailtoMsg = msg
			return nil
		}),
	)

	uidMailto := harness.appendMessage(t, "INBOX",
		"From: List <list@example.com>\r\n"+
			"Subject: Mailto Fallback\r\n"+
			"List-Unsubscribe: <"+failingOneClickSrv.URL+"/broken>, <mailto:remove@example.com?subject=Remove%20Me&body=Please%20remove>\r\n"+
			"List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n"+
			"\r\nBody\r\n")

	mailtoRes, err := svcMailto.Unsubscribe(ctx, UnsubscribeRequest{UID: uidMailto})
	if err != nil {
		t.Fatalf("Unsubscribe mailto fallback: %v", err)
	}
	if mailtoRes.Status != "unsubscribed" || mailtoRes.Method != "mailto" || mailtoRes.Target != "remove@example.com" {
		t.Fatalf("unexpected mailto result: %+v", mailtoRes)
	}
	if sentMailtoMsg == nil {
		t.Fatalf("expected SMTP sender to be called for mailto unsubscribe")
	}
	var rawBuf bytes.Buffer
	if _, err := sentMailtoMsg.WriteTo(&rawBuf); err != nil {
		t.Fatalf("serialize mailto msg: %v", err)
	}
	serialized := rawBuf.String()
	if !strings.Contains(serialized, "<remove@example.com>") ||
		!strings.Contains(serialized, "Subject: Remove Me") ||
		!strings.Contains(serialized, "Please remove") {
		t.Errorf("unexpected mailto SMTP payload:\n%s", serialized)
	}

	// Verify ICLOUD_DISABLE_SEND blocks mailto unsubscribe.
	noSendCfg := baseTestConfig(harness.addr)
	noSendCfg.DisableSend = true
	noSendSvc := NewService(
		noSendCfg,
		WithAllowPlainIMAP(true),
		WithAllowLocalUnsubscribe(true),
		WithUnsubscribeHTTPClient(failingOneClickSrv.Client()),
	)
	if _, err := noSendSvc.Unsubscribe(ctx, UnsubscribeRequest{UID: uidMailto}); !errors.Is(err, ErrSendDisabled) {
		t.Fatalf("expected ErrSendDisabled for mailto unsubscribe, got %v", err)
	}

	// 3. Tier 3: HTML link fallback — NEVER blind-GETs the URL!
	var blindGetCalls atomic.Int32
	noTouchSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		blindGetCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer noTouchSrv.Close()

	footerURL := noTouchSrv.URL + "/preferences/unsubscribe?u=42"
	uidHTMLOnly := harness.appendMessage(t, "INBOX",
		"From: Promo <promo@example.com>\r\n"+
			"Subject: Footer Link Only\r\n"+
			"Content-Type: text/html; charset=utf-8\r\n"+
			"\r\n"+
			`<html><body><p>Read our <a href="https://example.com/blog">blog</a> or <a href="`+footerURL+`">Unsubscribe</a> anytime.</p></body></html>`+"\r\n")

	webRes, err := svc.Unsubscribe(ctx, UnsubscribeRequest{UID: uidHTMLOnly})
	if err != nil {
		t.Fatalf("Unsubscribe HTML fallback: %v", err)
	}
	if webRes.Status != "manual_action_required" || webRes.Method != "web_link" || webRes.UnsubscribeURL != footerURL {
		t.Fatalf("unexpected web_link result: %+v", webRes)
	}
	if blindGetCalls.Load() != 0 {
		t.Fatalf("Tier 3 MUST NOT perform HTTP GET, got %d requests", blindGetCalls.Load())
	}

	// 4. Message with no unsubscribe options returns not_found.
	uidPlain := harness.appendMessage(t, "INBOX",
		"From: Mom <mom@example.com>\r\nSubject: Dinner\r\n\r\nSee you Sunday!\r\n")
	notFoundRes, err := svc.Unsubscribe(ctx, UnsubscribeRequest{UID: uidPlain})
	if err != nil {
		t.Fatalf("Unsubscribe plain: %v", err)
	}
	if notFoundRes.Status != "not_found" || notFoundRes.Method != "none" {
		t.Fatalf("unexpected not_found result: %+v", notFoundRes)
	}
}

func TestUnsubscribeSSRFBlocking(t *testing.T) {
	// Unit checks on validatePublicAddr across all forbidden ranges.
	blockedIPs := []string{
		"127.0.0.1",
		"127.1.2.3",
		"10.0.0.1",
		"10.255.255.254",
		"172.16.0.1",
		"192.168.1.1",
		"169.254.169.254",
		"100.64.0.1",
		"0.0.0.0",
		"224.0.0.1",
		"255.255.255.255",
		"::1",
		"fc00::1",
		"fe80::1",
		"::",
		"::ffff:127.0.0.1",
		"::ffff:169.254.169.254",
	}
	for _, ipStr := range blockedIPs {
		addr := netip.MustParseAddr(ipStr)
		if err := validatePublicAddr(addr); !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("validatePublicAddr(%s) = %v, want ErrSSRFBlocked", ipStr, err)
		}
	}

	allowedIPs := []string{
		"93.184.216.34",
		"1.1.1.1",
		"2606:2800:220:1:248:1893:25c8:1946",
	}
	for _, ipStr := range allowedIPs {
		addr := netip.MustParseAddr(ipStr)
		if err := validatePublicAddr(addr); err != nil {
			t.Errorf("validatePublicAddr(%s) = %v, want nil", ipStr, err)
		}
	}

	// End-to-end SSRF rejection via Unsubscribe with default SSRF-protected client (allowLocal=false).
	harness := startTestIMAP(t, true)
	svc := NewService(baseTestConfig(harness.addr), WithAllowPlainIMAP(true)) // default SSRF protection active!
	ctx := context.Background()

	// Spin up a real local TLS server so even if dialer were bypassed we'd detect a hit.
	var hitCount atomic.Int32
	localSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCount.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer localSrv.Close()
	_, localPort, _ := net.SplitHostPort(strings.TrimPrefix(localSrv.URL, "https://"))

	ssrfTargets := []struct {
		name string
		url  string
	}{
		{"loopback_ip", "https://127.0.0.1:" + localPort + "/unsub"},
		{"loopback_dns_localhost", "https://localhost:" + localPort + "/unsub"},
		{"rfc1918_10", "https://10.0.0.1/unsub"},
		{"aws_metadata_link_local", "https://169.254.169.254/latest/meta-data/"},
		{"ipv6_loopback", "https://[::1]:" + localPort + "/unsub"},
	}

	for _, tc := range ssrfTargets {
		t.Run(tc.name, func(t *testing.T) {
			uid := harness.appendMessage(t, "INBOX",
				"From: Evil <evil@example.com>\r\n"+
					"Subject: SSRF "+tc.name+"\r\n"+
					"List-Unsubscribe: <"+tc.url+">\r\n"+
					"List-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n"+
					"\r\nClick\r\n")

			_, err := svc.Unsubscribe(ctx, UnsubscribeRequest{UID: uid})
			if !errors.Is(err, ErrSSRFBlocked) {
				t.Fatalf("SSRF target %q: expected ErrSSRFBlocked, got %v", tc.url, err)
			}
		})
	}

	if hitCount.Load() != 0 {
		t.Fatalf("local server received %d hits despite SSRF protection!", hitCount.Load())
	}

	// Non-HTTPS scheme must be rejected by postOneClickUnsubscribe as well.
	if _, err := svc.postOneClickUnsubscribe(ctx, "http://example.com/unsub"); !errors.Is(err, ErrSSRFBlocked) {
		t.Fatalf("expected ErrSSRFBlocked for http:// scheme, got %v", err)
	}
}

func TestParseMailtoURIDefaults(t *testing.T) {
	to, subj, body, err := parseMailtoURI("mailto:unsub@lists.example.com")
	if err != nil {
		t.Fatalf("parseMailtoURI: %v", err)
	}
	if to != "unsub@lists.example.com" || subj != "Unsubscribe" || body != "Unsubscribe" {
		t.Errorf("got (%q, %q, %q), want defaults", to, subj, body)
	}

	to, subj, body, err = parseMailtoURI("mailto:unsub@lists.example.com?SUBJECT=Opt%20Out&Body=Stop")
	if err != nil {
		t.Fatalf("parseMailtoURI with query: %v", err)
	}
	if to != "unsub@lists.example.com" || subj != "Opt Out" || body != "Stop" {
		t.Errorf("got (%q, %q, %q)", to, subj, body)
	}
}
