package mail

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/AdrianBinDC/icloud-mcp/internal/config"
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/charset"
	gomail "github.com/wneessen/go-mail"
	"mime"
)

// ErrReadOnly is returned when a mutating operation is attempted while ICLOUD_READ_ONLY is enabled.
var ErrReadOnly = errors.New("read-only mode is enabled (ICLOUD_READ_ONLY=true)")

// ErrSendDisabled is returned when an SMTP send operation is attempted while ICLOUD_DISABLE_SEND is enabled.
var ErrSendDisabled = errors.New("sending email is disabled (ICLOUD_DISABLE_SEND=true)")

// IMAPDialFunc dials an IMAP server and returns a ready (unauthenticated) client.
type IMAPDialFunc func(ctx context.Context, addr string) (*imapclient.Client, error)

// SMTPSendFunc sends an already-constructed RFC 5322 message via SMTP.
type SMTPSendFunc func(ctx context.Context, msg *gomail.Msg) error

// SMTPCheckFunc verifies SMTP authentication without sending any message.
type SMTPCheckFunc func(ctx context.Context) error

// Option configures optional dependencies or test hooks on a Service.
type Option func(*Service)

// WithIMAPDialFunc overrides how IMAP connections are dialed.
func WithIMAPDialFunc(fn IMAPDialFunc) Option {
	return func(s *Service) {
		s.imapDialFunc = fn
	}
}

// WithTLSConfig sets a custom TLS configuration for IMAP and SMTP connections.
func WithTLSConfig(cfg *tls.Config) Option {
	return func(s *Service) {
		s.tlsConfig = cfg
	}
}

// WithAllowPlainIMAP allows dialing IMAP over plaintext TCP (intended for local tests).
func WithAllowPlainIMAP(allow bool) Option {
	return func(s *Service) {
		s.allowPlainIMAP = allow
	}
}

// WithSMTPSender overrides SMTP message delivery (intended for tests).
func WithSMTPSender(fn SMTPSendFunc) Option {
	return func(s *Service) {
		s.smtpSender = fn
	}
}

// WithSMTPChecker overrides the auth-only SMTP check (intended for tests).
func WithSMTPChecker(fn SMTPCheckFunc) Option {
	return func(s *Service) {
		s.smtpChecker = fn
	}
}

// WithSMTPOptions appends additional wneessen/go-mail client options (e.g., for local test servers).
func WithSMTPOptions(opts ...gomail.Option) Option {
	return func(s *Service) {
		s.smtpExtraOpts = append(s.smtpExtraOpts, opts...)
	}
}

// WithUnsubscribeHTTPClient overrides the HTTP client used for Tier 1 RFC 8058 One-Click POST requests.
func WithUnsubscribeHTTPClient(client *http.Client) Option {
	return func(s *Service) {
		s.unsubHTTPClient = client
	}
}

// WithAllowLocalUnsubscribe toggles SSRF blocking of loopback/private IPs for unit tests.
// By default (false), all private/loopback/link-local/multicast/unspecified IPs are strictly blocked.
func WithAllowLocalUnsubscribe(allow bool) Option {
	return func(s *Service) {
		s.allowLocalUnsubscribe = allow
	}
}

// Service provides Apple iCloud Mail operations over IMAP and SMTP.
type Service struct {
	cfg                   config.Config
	tlsConfig             *tls.Config
	allowPlainIMAP        bool
	imapDialFunc          IMAPDialFunc
	smtpSender            SMTPSendFunc
	smtpChecker           SMTPCheckFunc
	smtpExtraOpts         []gomail.Option
	unsubHTTPClient       *http.Client
	allowLocalUnsubscribe bool
}

// NewService constructs a new Mail Service using the provided configuration and optional hooks.
func NewService(cfg config.Config, opts ...Option) *Service {
	if cfg.FromEmail == "" {
		cfg.FromEmail = cfg.Email
	}
	if cfg.IMAPAddr == "" {
		cfg.IMAPAddr = config.DefaultIMAPAddr
	}
	if cfg.SMTPHost == "" {
		cfg.SMTPHost = config.DefaultSMTPHost
	}
	if cfg.SMTPPort == 0 {
		cfg.SMTPPort = config.DefaultSMTPPort
	}
	if cfg.OpTimeout <= 0 {
		cfg.OpTimeout = config.DefaultOpTimeout
	}

	s := &Service{cfg: cfg}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	if s.unsubHTTPClient == nil {
		s.unsubHTTPClient = newUnsubscribeHTTPClient(s.allowLocalUnsubscribe)
	}
	return s
}

// Config returns a copy of the service's effective configuration.
func (s *Service) Config() config.Config {
	return s.cfg
}

// withIMAP establishes a short-lived IMAP connection, authenticates, runs fn, and closes cleanly.
func (s *Service) withIMAP(ctx context.Context, fn func(c *imapclient.Client) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	var (
		c   *imapclient.Client
		err error
	)
	if s.imapDialFunc != nil {
		c, err = s.imapDialFunc(ctx, s.cfg.IMAPAddr)
	} else {
		c, err = s.defaultDialIMAP(ctx, s.cfg.IMAPAddr)
	}
	if err != nil {
		return fmt.Errorf("dial IMAP %s: %w", s.cfg.IMAPAddr, err)
	}

	// Ensure cancellation unblocks any in-flight IMAP network I/O.
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = c.Close()
		case <-done:
		}
	}()

	defer func() {
		close(done)
		if ctx.Err() == nil {
			_ = c.Logout().Wait()
		}
		_ = c.Close()
	}()

	if err := c.Login(s.cfg.Email, s.cfg.AppPassword).Wait(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("IMAP login: %w", ctxErr)
		}
		return fmt.Errorf("IMAP login failed: %w", err)
	}

	return fn(c)
}

func (s *Service) defaultDialIMAP(ctx context.Context, addr string) (*imapclient.Client, error) {
	netDialer := &net.Dialer{Timeout: s.opTimeout(ctx)}
	var (
		conn net.Conn
		err  error
	)
	if s.allowPlainIMAP {
		conn, err = netDialer.DialContext(ctx, "tcp", addr)
	} else {
		var tlsCfg *tls.Config
		if s.tlsConfig != nil {
			tlsCfg = s.tlsConfig.Clone()
		} else {
			host, _, splitErr := net.SplitHostPort(addr)
			if splitErr != nil {
				host = addr
			}
			tlsCfg = &tls.Config{
				ServerName: host,
				MinVersion: tls.VersionTLS12,
			}
		}
		if tlsCfg.ServerName == "" {
			if host, _, splitErr := net.SplitHostPort(addr); splitErr == nil {
				tlsCfg.ServerName = host
			}
		}
		tlsDialer := &tls.Dialer{
			NetDialer: netDialer,
			Config:    tlsCfg,
		}
		conn, err = tlsDialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, err
	}

	opts := &imapclient.Options{
		WordDecoder: &mime.WordDecoder{CharsetReader: charset.Reader},
	}
	client := imapclient.New(conn, opts)
	if err := client.WaitGreeting(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("IMAP greeting: %w", err)
	}
	return client, nil
}

func (s *Service) opTimeout(ctx context.Context) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining > 0 {
			return remaining
		}
		return time.Second
	}
	if s.cfg.OpTimeout > 0 {
		return s.cfg.OpTimeout
	}
	return config.DefaultOpTimeout
}

// CheckSMTP verifies SMTP STARTTLS connectivity and authentication without sending any email.
func (s *Service) CheckSMTP(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.smtpChecker != nil {
		return s.smtpChecker(ctx)
	}

	client, err := s.newSMTPClient(ctx)
	if err != nil {
		return fmt.Errorf("init SMTP client: %w", err)
	}
	if err := client.DialWithContext(ctx); err != nil {
		return fmt.Errorf("SMTP STARTTLS/auth failed (%s:%d): %w", s.cfg.SMTPHost, s.cfg.SMTPPort, err)
	}
	_ = client.Close()
	return nil
}

// sendSMTP delivers msg via SMTP STARTTLS. It NEVER appends to IMAP Sent Messages because
// iCloud's smtp.mail.me.com automatically saves sent messages server-side.
func (s *Service) sendSMTP(ctx context.Context, msg *gomail.Msg) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.smtpSender != nil {
		return s.smtpSender(ctx, msg)
	}

	client, err := s.newSMTPClient(ctx)
	if err != nil {
		return fmt.Errorf("init SMTP client: %w", err)
	}
	if err := client.DialAndSendWithContext(ctx, msg); err != nil {
		return fmt.Errorf("SMTP send failed (%s:%d): %w", s.cfg.SMTPHost, s.cfg.SMTPPort, err)
	}
	return nil
}

func (s *Service) newSMTPClient(ctx context.Context) (*gomail.Client, error) {
	opts := []gomail.Option{
		gomail.WithPort(s.cfg.SMTPPort),
		gomail.WithTimeout(s.opTimeout(ctx)),
		gomail.WithTLSPolicy(gomail.TLSMandatory),
		gomail.WithOpportunisticSMTPAuth(gomail.SMTPAuthPlain, gomail.SMTPAuthLogin),
		gomail.WithUsername(s.cfg.Email),
		gomail.WithPassword(s.cfg.AppPassword),
	}
	if s.tlsConfig != nil {
		opts = append(opts, gomail.WithTLSConfig(s.tlsConfig.Clone()))
	}
	opts = append(opts, s.smtpExtraOpts...)
	return gomail.NewClient(s.cfg.SMTPHost, opts...)
}

type specialMailboxSpec struct {
	attr         imap.MailboxAttr
	icloudName   string
	altNames     []string
	canonicalKey string
}

var specialMailboxAliases = map[string]specialMailboxSpec{
	"sent": {
		attr:         imap.MailboxAttrSent,
		icloudName:   "Sent Messages",
		altNames:     []string{"Sent Messages", "Sent", "Sent Mail"},
		canonicalKey: "sent",
	},
	"drafts": {
		attr:         imap.MailboxAttrDrafts,
		icloudName:   "Drafts",
		altNames:     []string{"Drafts", "Draft"},
		canonicalKey: "drafts",
	},
	"trash": {
		attr:         imap.MailboxAttrTrash,
		icloudName:   "Deleted Messages",
		altNames:     []string{"Deleted Messages", "Trash", "Deleted Items", "Bin"},
		canonicalKey: "trash",
	},
	"archive": {
		attr:         imap.MailboxAttrArchive,
		icloudName:   "Archive",
		altNames:     []string{"Archive", "All Mail"},
		canonicalKey: "archive",
	},
	"junk": {
		attr:         imap.MailboxAttrJunk,
		icloudName:   "Junk",
		altNames:     []string{"Junk", "Junk E-mail", "Spam"},
		canonicalKey: "junk",
	},
	"spam": {
		attr:         imap.MailboxAttrJunk,
		icloudName:   "Junk",
		altNames:     []string{"Junk", "Spam", "Junk E-mail"},
		canonicalKey: "junk",
	},
}

// resolveMailbox resolves convenience aliases ("inbox", "sent", "drafts", "trash", "archive", "junk")
// using IMAP LIST special-use attributes first and iCloud server folder names as fallback.
// Non-alias names are returned unchanged.
func resolveMailbox(c *imapclient.Client, name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || strings.EqualFold(trimmed, "inbox") {
		return "INBOX", nil
	}

	spec, isAlias := specialMailboxAliases[strings.ToLower(trimmed)]
	if !isAlias {
		return trimmed, nil
	}

	mailboxes, err := listAllMailboxes(c, false)
	if err != nil {
		return "", fmt.Errorf("list mailboxes to resolve %q: %w", name, err)
	}

	// Priority 1: Match by IMAP SPECIAL-USE attribute.
	for _, mbox := range mailboxes {
		if hasMailboxAttr(mbox.Attrs, spec.attr) {
			return mbox.Mailbox, nil
		}
	}

	// Priority 2: Match by iCloud / common folder name (case-insensitive).
	for _, candidate := range spec.altNames {
		for _, mbox := range mailboxes {
			if strings.EqualFold(mbox.Mailbox, candidate) {
				return mbox.Mailbox, nil
			}
		}
	}

	// Priority 3: Fallback to iCloud's exact canonical name.
	return spec.icloudName, nil
}

func listAllMailboxes(c *imapclient.Client, includeStatus bool) ([]*imap.ListData, error) {
	var opts *imap.ListOptions
	caps := c.Caps()

	wantSpecialUse := caps.Has(imap.CapSpecialUse)
	wantStatus := includeStatus && (caps.Has(imap.CapIMAP4rev2) || caps.Has(imap.CapListStatus))
	if wantSpecialUse || wantStatus {
		opts = &imap.ListOptions{
			ReturnSpecialUse: wantSpecialUse,
		}
		if wantStatus {
			opts.ReturnStatus = &imap.StatusOptions{
				NumMessages: true,
				NumUnseen:   true,
			}
		}
	}

	return c.List("", "*", opts).Collect()
}

func hasMailboxAttr(attrs []imap.MailboxAttr, target imap.MailboxAttr) bool {
	for _, a := range attrs {
		if strings.EqualFold(string(a), string(target)) {
			return true
		}
	}
	return false
}

func mailboxRole(data *imap.ListData) string {
	if strings.EqualFold(data.Mailbox, "INBOX") {
		return "inbox"
	}
	switch {
	case hasMailboxAttr(data.Attrs, imap.MailboxAttrSent):
		return "sent"
	case hasMailboxAttr(data.Attrs, imap.MailboxAttrDrafts):
		return "drafts"
	case hasMailboxAttr(data.Attrs, imap.MailboxAttrTrash):
		return "trash"
	case hasMailboxAttr(data.Attrs, imap.MailboxAttrArchive):
		return "archive"
	case hasMailboxAttr(data.Attrs, imap.MailboxAttrJunk):
		return "junk"
	}

	switch strings.ToLower(data.Mailbox) {
	case "sent messages", "sent", "sent mail":
		return "sent"
	case "drafts", "draft":
		return "drafts"
	case "deleted messages", "trash", "deleted items":
		return "trash"
	case "archive":
		return "archive"
	case "junk", "spam", "junk e-mail":
		return "junk"
	default:
		return "custom"
	}
}
