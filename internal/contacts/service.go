package contacts

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AdrianBinDC/icloud-mcp/internal/config"
	"github.com/AdrianBinDC/icloud-mcp/internal/httpx"
	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav"
	"github.com/emersion/go-webdav/carddav"
)

const defaultFetchRetryBackoff = 150 * time.Millisecond

var (
	// ErrReadOnly is returned when a write operation is attempted while ICLOUD_READ_ONLY is enabled.
	ErrReadOnly = errors.New("contacts: write operations are disabled while ICLOUD_READ_ONLY is enabled")

	// ErrConflict is returned when an ETag / If-Match / If-None-Match precondition fails due to a concurrent modification.
	ErrConflict = errors.New("contacts: contact was modified concurrently (ETag mismatch); re-fetch and retry")

	// ErrNotFound is returned when a requested contact resource or UID does not exist.
	ErrNotFound = errors.New("contacts: contact not found")

	// ErrValidation is returned when a request fails client-side schema, path, or value validation.
	ErrValidation = errors.New("contacts: invalid request")

	// ErrConfirmationRequired is returned when a destructive operation lacks explicit user confirmation.
	ErrConfirmationRequired = errors.New("contacts: explicit deletion confirmation required")

	// ErrGroupProtected is returned when attempting to delete an Apple Contacts group/list vCard.
	ErrGroupProtected = errors.New("contacts: refusing to delete Apple Contacts group card")
)

// ErrorKind classifies a Contacts error into a concise, zero-PII category for structured telemetry.
func ErrorKind(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, ErrReadOnly):
		return "read_only"
	case errors.Is(err, ErrConfirmationRequired):
		return "confirmation_required"
	case errors.Is(err, ErrGroupProtected):
		return "group_protected"
	case errors.Is(err, ErrValidation):
		return "validation"
	case errors.Is(err, ErrConflict):
		return "conflict"
	case errors.Is(err, ErrNotFound):
		return "not_found"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	}

	if code, ok := extractHTTPStatusCode(err); ok {
		switch {
		case code == http.StatusUnauthorized || code == http.StatusForbidden:
			return "unauthorized"
		case code == http.StatusNotFound:
			return "not_found"
		case code == http.StatusPreconditionFailed || code == http.StatusConflict:
			return "conflict"
		case code >= 500:
			return "upstream_5xx"
		case code >= 400:
			return "upstream_4xx"
		}
	}

	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return "transport"
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return "transport"
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "transport"
	}
	return "internal"
}

// ServiceOption customizes a Contacts Service.
type ServiceOption func(*Service)

// WithLogger attaches a structured logger for strictly zero-PII diagnostic events
// (retries, pod rediscovery, partial decode warnings, and upstream protocol errors).
func WithLogger(logger *slog.Logger) ServiceOption {
	return func(s *Service) {
		s.logger = logger
	}
}

// WithRetryBackoff overrides the transient-fetch retry delay (primarily for fast deterministic tests).
func WithRetryBackoff(d time.Duration) ServiceOption {
	return func(s *Service) {
		if d >= 0 {
			s.retryBackoff = d
		}
	}
}

type cardDAVSession struct {
	client      *carddav.Client
	homeSetPath string
	podHost     string
	podOrigin   string
}

// Service manages iCloud CardDAV discovery, regional pod caching, and contact operations.
type Service struct {
	cfg          config.Config
	httpClient   *http.Client
	logger       *slog.Logger
	retryBackoff time.Duration

	mu      sync.RWMutex
	session *cardDAVSession
}

// NewService constructs a Contacts Service using the iCloud-aware DAV HTTP client.
func NewService(cfg config.Config, opts ...ServiceOption) *Service {
	httpClient := httpx.NewDAVHTTPClient(cfg.CardDAVURL, cfg.Email, cfg.AppPassword, cfg.OpTimeout)
	return NewServiceWithHTTPClient(cfg, httpClient, opts...)
}

// NewServiceWithHTTPClient constructs a Contacts Service with a custom *http.Client.
// If httpClient is nil, it falls back to httpx.NewDAVHTTPClient.
func NewServiceWithHTTPClient(cfg config.Config, httpClient *http.Client, opts ...ServiceOption) *Service {
	if httpClient == nil {
		httpClient = httpx.NewDAVHTTPClient(cfg.CardDAVURL, cfg.Email, cfg.AppPassword, cfg.OpTimeout)
	}
	s := &Service{
		cfg:          cfg,
		httpClient:   httpClient,
		retryBackoff: defaultFetchRetryBackoff,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// PodHost returns the discovered regional CardDAV pod host (empty until first discovery).
func (s *Service) PodHost() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.session == nil {
		return ""
	}
	return s.session.podHost
}

func (s *Service) hasSession() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.session != nil
}

func (s *Service) getSession(ctx context.Context) (*cardDAVSession, error) {
	s.mu.RLock()
	if s.session != nil {
		sess := s.session
		s.mu.RUnlock()
		return sess, nil
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.session != nil {
		return s.session, nil
	}

	sess, err := s.discoverSession(ctx)
	if err != nil {
		return nil, err
	}
	s.session = sess
	return sess, nil
}

func (s *Service) resetSession(failed *cardDAVSession) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if failed == nil || s.session == failed {
		s.session = nil
	}
}

func (s *Service) discoverSession(ctx context.Context) (*cardDAVSession, error) {
	baseURL, err := url.Parse(s.cfg.CardDAVURL)
	if err != nil || baseURL.Scheme == "" || baseURL.Host == "" {
		return nil, fmt.Errorf("contacts: invalid CardDAV URL: %w", ErrValidation)
	}

	spy := &discoveryHTTPClient{base: s.httpClient}
	discoveryClient, err := carddav.NewClient(spy, s.cfg.CardDAVURL)
	if err != nil {
		return nil, fmt.Errorf("contacts: create discovery client: %w", err)
	}

	principal, err := discoveryClient.FindCurrentUserPrincipal(ctx)
	if err != nil {
		return nil, fmt.Errorf("contacts: discover current user principal: %w", err)
	}

	// If current-user-principal returned a full URL on a different host, follow it for home-set discovery.
	homeClient := discoveryClient
	principalPath := principal
	if rawPrincipal := spy.getPrincipalHref(); rawPrincipal != "" {
		if pu, parseErr := url.Parse(rawPrincipal); parseErr == nil && pu.Scheme != "" && pu.Host != "" {
			if !strings.EqualFold(pu.Host, baseURL.Host) {
				if rebound, clientErr := carddav.NewClient(spy, pu.Scheme+"://"+pu.Host); clientErr == nil {
					homeClient = rebound
					if pu.Path != "" {
						principalPath = pu.Path
					}
				}
			}
		}
	}

	spy.clearHomeSetHref()
	homeSet, err := homeClient.FindAddressBookHomeSet(ctx, principalPath)
	if err != nil {
		return nil, fmt.Errorf("contacts: discover addressbook home-set: %w", err)
	}

	// Prefer the raw XML <addressbook-home-set><href> value because go-webdav v0.8.0's
	// FindAddressBookHomeSet returns prop.Href.Path (dropping scheme and host).
	effectiveHomeSet := homeSet
	if xmlHref := spy.getHomeSetHref(); xmlHref != "" {
		effectiveHomeSet = xmlHref
	}

	podOrigin := baseURL.Scheme + "://" + baseURL.Host
	podHost := baseURL.Host
	homePath := homeSet

	if u, parseErr := url.Parse(effectiveHomeSet); parseErr == nil && u.Scheme != "" && u.Host != "" {
		podOrigin = u.Scheme + "://" + u.Host
		podHost = u.Host
		if u.Path != "" {
			homePath = u.Path
		} else {
			homePath = "/"
		}
	} else if lastURL := spy.getLastRespURL(); lastURL != nil && lastURL.Scheme != "" && lastURL.Host != "" &&
		!strings.EqualFold(lastURL.Host, baseURL.Host) {
		// Handle cross-host HTTP 301/302/307/308 redirect during discovery.
		podOrigin = lastURL.Scheme + "://" + lastURL.Host
		podHost = lastURL.Host
	}

	if homePath == "" {
		homePath = "/"
	}

	podClient, err := carddav.NewClient(s.httpClient, podOrigin)
	if err != nil {
		return nil, fmt.Errorf("contacts: create pod client for %q: %w", podOrigin, err)
	}

	return &cardDAVSession{
		client:      podClient,
		homeSetPath: homePath,
		podHost:     podHost,
		podOrigin:   podOrigin,
	}, nil
}

// withSession runs fn with a cached or freshly discovered pod session and attaches a
// per-call DAV error recorder so upstream protocol error details are surfaced and logged
// without leaking PII. HTTP 404 is NOT treated as a pod migration here because missing
// .vcf objects legitimately return 404.
func withSession[T any](ctx context.Context, s *Service, fn func(rctx context.Context, sess *cardDAVSession) (T, error)) (T, error) {
	return withSessionOpts(ctx, s, false, fn)
}

// withSessionRetry404 is like withSession but also triggers one-time pod rediscovery on
// HTTP 404 (appropriate strictly for collection-level discovery such as ListAddressBooks).
func withSessionRetry404[T any](ctx context.Context, s *Service, fn func(rctx context.Context, sess *cardDAVSession) (T, error)) (T, error) {
	return withSessionOpts(ctx, s, true, fn)
}

func withSessionOpts[T any](ctx context.Context, s *Service, retryOn404 bool, fn func(rctx context.Context, sess *cardDAVSession) (T, error)) (T, error) {
	var zero T
	recCtx := httpx.WithDAVErrorRecorder(ctx)

	wasCached := s.hasSession()
	sess, err := s.getSession(recCtx)
	if err != nil {
		s.logDAVError(recCtx, "carddav_discovery_failed", "", err)
		return zero, formatSafeDAVError(recCtx, err)
	}

	res, err := fn(recCtx, sess)
	if err == nil {
		return res, nil
	}
	if !wasCached || !isRetryablePodError(recCtx, err, retryOn404) {
		s.logDAVError(recCtx, "carddav_operation_failed", sess.podHost, err)
		return zero, formatSafeDAVError(recCtx, err)
	}

	s.logDAVError(recCtx, "carddav_pod_rediscovery_triggered", sess.podHost, err)

	// One-time reset + re-discovery + retry on cached pod migration / auth / transport errors.
	s.resetSession(sess)
	httpx.ResetDAVError(recCtx)
	newSess, rediscoverErr := s.getSession(recCtx)
	if rediscoverErr != nil {
		s.logDAVError(recCtx, "carddav_pod_rediscovery_failed", sess.podHost, rediscoverErr)
		return zero, fmt.Errorf("contacts: re-discover CardDAV pod: %w", formatSafeDAVError(recCtx, rediscoverErr))
	}

	httpx.ResetDAVError(recCtx)
	res, retryErr := fn(recCtx, newSess)
	if retryErr != nil {
		s.logDAVError(recCtx, "carddav_operation_failed_after_rediscovery", newSess.podHost, retryErr)
		return zero, formatSafeDAVError(recCtx, retryErr)
	}
	return res, nil
}

// getAddressObjectWithRetry fetches a single .vcf object and retries once after a short
// cancellable backoff if iCloud returns a transient HTTP 400 Bad Request on the first GET.
func (s *Service) getAddressObjectWithRetry(ctx context.Context, sess *cardDAVSession, contactPath string) (*carddav.AddressObject, error) {
	obj, err := s.fetchAddressObject(ctx, sess, contactPath)
	if err == nil {
		return obj, nil
	}
	if !isBadRequest(err) || ctx.Err() != nil {
		return nil, err
	}

	s.logDAVError(ctx, "carddav_transient_400_retry", sess.podHost, err)

	if s.retryBackoff > 0 {
		timer := time.NewTimer(s.retryBackoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}

	httpx.ResetDAVError(ctx)
	retryObj, retryErr := s.fetchAddressObject(ctx, sess, contactPath)
	if retryErr != nil {
		s.logDAVError(ctx, "carddav_fetch_failed_after_400_retry", sess.podHost, retryErr)
		return nil, retryErr
	}
	return retryObj, nil
}

// fetchAddressObject executes a direct CardDAV GET for contactPath on sess.podOrigin.
// Unlike emersion/go-webdav v0.8.0's Client.GetAddressObject (which rejects any
// Content-Type other than exact "text/vcard"), Apple iCloud CardDAV serves direct .vcf
// GET responses with "Content-Type: text/plain" (or "text/x-vcard"). We accept
// text/vcard, text/x-vcard, text/plain, or an empty Content-Type and decode with go-vcard.
func (s *Service) fetchAddressObject(ctx context.Context, sess *cardDAVSession, contactPath string) (*carddav.AddressObject, error) {
	origin := strings.TrimRight(sess.podOrigin, "/")
	if origin == "" {
		return nil, fmt.Errorf("contacts: missing CardDAV pod origin")
	}
	targetURL := origin + "/" + strings.TrimLeft(contactPath, "/")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build GET request: %w", err)
	}
	req.Header.Set("Accept", "text/vcard, text/x-vcard;q=0.9, text/plain;q=0.8")

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if statusText := http.StatusText(resp.StatusCode); statusText != "" {
			return nil, fmt.Errorf("%d %s", resp.StatusCode, statusText)
		}
		return nil, fmt.Errorf("%d", resp.StatusCode)
	}

	if ct := strings.TrimSpace(resp.Header.Get("Content-Type")); ct != "" {
		mediaType, _, parseErr := mime.ParseMediaType(ct)
		if parseErr != nil {
			return nil, fmt.Errorf("carddav: invalid Content-Type %q: %w", ct, parseErr)
		}
		if !isAcceptableVCardMediaType(mediaType) {
			return nil, fmt.Errorf("carddav: unexpected Content-Type %q for vCard resource", mediaType)
		}
	}

	// Cap vCard payload defensively at 16 MiB (accommodating high-res embedded PHOTO blobs).
	const maxVCardBytes = 16 << 20
	card, err := vcard.NewDecoder(io.LimitReader(resp.Body, maxVCardBytes)).Decode()
	if err != nil {
		return nil, fmt.Errorf("carddav: decode vCard: %w", err)
	}

	resolvedPath := contactPath
	if resp.Request != nil && resp.Request.URL != nil && resp.Request.URL.Path != "" {
		resolvedPath = resp.Request.URL.Path
	}

	ao := &carddav.AddressObject{
		Path: resolvedPath,
		ETag: normalizeETag(resp.Header.Get("ETag")),
		Card: card,
	}
	if lm := strings.TrimSpace(resp.Header.Get("Last-Modified")); lm != "" {
		if t, parseErr := http.ParseTime(lm); parseErr == nil {
			ao.ModTime = t
		}
	}
	return ao, nil
}

func isAcceptableVCardMediaType(mediaType string) bool {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case vcard.MIMEType, "text/x-vcard", "text/plain":
		return true
	default:
		return false
	}
}

func (s *Service) logWarn(ctx context.Context, msg string, attrs ...slog.Attr) {
	if s.logger == nil {
		return
	}
	all := make([]slog.Attr, 0, len(attrs)+1)
	if reqID := httpx.RequestIDFromContext(ctx); reqID != "" {
		all = append(all, slog.String("request_id", reqID))
	}
	all = append(all, attrs...)
	s.logger.LogAttrs(ctx, slog.LevelWarn, msg, all...)
}

// logDAVError emits a concise, strictly zero-PII diagnostic warning for CardDAV errors.
// It logs protocol-level metadata only (event, error_kind, pod_host, dav_method, dav_status,
// and XML dav_conditions) and intentionally omits dav_body and raw contact details.
func (s *Service) logDAVError(ctx context.Context, event, podHost string, err error) {
	if s.logger == nil || err == nil {
		return
	}
	attrs := []slog.Attr{
		slog.String("event", event),
		slog.String("error_kind", ErrorKind(err)),
	}
	if podHost != "" {
		attrs = append(attrs, slog.String("pod_host", podHost))
	}
	if detail, ok := httpx.LastDAVError(ctx); ok {
		attrs = append(attrs,
			slog.String("dav_method", detail.Method),
			slog.Int("dav_status", detail.StatusCode),
		)
		if len(detail.XMLConditions) > 0 {
			attrs = append(attrs, slog.String("dav_conditions", strings.Join(detail.XMLConditions, ",")))
		}
	} else if code, ok := extractHTTPStatusCode(err); ok {
		attrs = append(attrs, slog.Int("dav_status", code))
	}
	s.logWarn(ctx, "carddav diagnostic", attrs...)
}

// formatSafeDAVError attaches recorded DAV XML error condition tag names (e.g.
// valid-address-data, no-uid-conflict) without appending raw upstream response body
// snippets that could accidentally leak contact PII into error logs.
func formatSafeDAVError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	detail, ok := httpx.LastDAVError(ctx)
	if !ok || len(detail.XMLConditions) == 0 {
		return err
	}
	summary := strings.Join(detail.XMLConditions, ", ")
	if summary == "" || strings.Contains(err.Error(), summary) {
		return err
	}
	return fmt.Errorf("%w (upstream: %s)", err, summary)
}

func isRetryablePodError(ctx context.Context, err error, retryOn404 bool) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}

	if code, ok := extractHTTPStatusCode(err); ok {
		if code == http.StatusNotFound {
			return retryOn404
		}
		return code == http.StatusUnauthorized || (code >= 500 && code <= 599)
	}

	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	return false
}

// extractHTTPStatusCode detects HTTP status codes produced by emersion/go-webdav's
// unexported internal.HTTPError (which formats as "<code> <StatusText>" or "<code> <StatusText>: ..."),
// traversing both single-error Unwrap() and multi-error errors.Join Unwrap() chains.
func extractHTTPStatusCode(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	if code, ok := parseLeadingHTTPStatus(err.Error()); ok {
		return code, true
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range multi.Unwrap() {
			if code, found := extractHTTPStatusCode(child); found {
				return code, true
			}
		}
		return 0, false
	}
	if next := errors.Unwrap(err); next != nil {
		if code, ok := extractHTTPStatusCode(next); ok {
			return code, true
		}
	}
	if tail := lastColonSegment(err.Error()); tail != "" {
		if code, ok := parseLeadingHTTPStatus(tail); ok {
			return code, true
		}
	}
	return 0, false
}

func parseLeadingHTTPStatus(s string) (int, bool) {
	msg := strings.TrimSpace(s)
	if len(msg) < 3 {
		return 0, false
	}
	code, parseErr := strconv.Atoi(msg[:3])
	if parseErr != nil || code < 100 || code > 599 {
		return 0, false
	}
	if len(msg) == 3 || msg[3] == ' ' || msg[3] == ':' {
		return code, true
	}
	return 0, false
}

func lastColonSegment(s string) string {
	idx := strings.LastIndex(s, ":")
	if idx < 0 || idx+1 >= len(s) {
		return ""
	}
	return s[idx+1:]
}

func isBadRequest(err error) bool {
	code, ok := extractHTTPStatusCode(err)
	return ok && code == http.StatusBadRequest
}

func isNotFound(err error) bool {
	code, ok := extractHTTPStatusCode(err)
	return ok && code == http.StatusNotFound
}

func isPreconditionFailed(err error) bool {
	code, ok := extractHTTPStatusCode(err)
	return ok && code == http.StatusPreconditionFailed
}

func normalizeETag(etag string) string {
	s := strings.TrimSpace(etag)
	if strings.HasPrefix(s, "W/") || strings.HasPrefix(s, "w/") {
		s = strings.TrimSpace(s[2:])
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	return s
}

func etagsEqual(a, b string) bool {
	na := normalizeETag(a)
	nb := normalizeETag(b)
	return na != "" && nb != "" && na == nb
}

func conditionalMatchETag(etag string) webdav.ConditionalMatch {
	s := strings.TrimSpace(etag)
	if s == "" {
		return ""
	}
	if s == "*" {
		return webdav.ConditionalMatch("*")
	}
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) && len(s) >= 2 {
		return webdav.ConditionalMatch(s)
	}
	if (strings.HasPrefix(s, `W/"`) || strings.HasPrefix(s, `w/"`)) && strings.HasSuffix(s, `"`) && len(s) >= 4 {
		return webdav.ConditionalMatch(`"` + s[3:len(s)-1] + `"`)
	}
	return webdav.ConditionalMatch(`"` + normalizeETag(s) + `"`)
}

// discoveryHTTPClient wraps an *http.Client during CardDAV bootstrap so we can:
//  1. Observe cross-host HTTP redirects (via resp.Request.URL).
//  2. Capture full <addressbook-home-set><href> and <current-user-principal><href>
//     URLs from WebDAV XML responses before go-webdav strips scheme/host via Href.Path.
type discoveryHTTPClient struct {
	base *http.Client

	mu            sync.Mutex
	lastRespURL   *url.URL
	principalHref string
	homeSetHref   string
}

func (d *discoveryHTTPClient) Do(req *http.Request) (*http.Response, error) {
	resp, err := d.base.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.Request != nil && resp.Request.URL != nil {
		u := *resp.Request.URL
		d.mu.Lock()
		d.lastRespURL = &u
		d.mu.Unlock()
	}
	if resp.Body == nil || resp.StatusCode/100 != 2 {
		return resp, nil
	}

	// Discovery multistatus payloads are tiny XML documents; cap buffering defensively at 1 MiB.
	const maxInspectBytes = 1 << 20
	bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, maxInspectBytes))
	if readErr != nil {
		_ = resp.Body.Close()
		return nil, readErr
	}
	// Preserve any remaining unread bytes if the response unexpectedly exceeded maxInspectBytes.
	origBody := resp.Body
	resp.Body = struct {
		io.Reader
		io.Closer
	}{
		Reader: io.MultiReader(bytes.NewReader(bodyBytes), origBody),
		Closer: origBody,
	}

	pHref := extractDAVPropertyHref(bodyBytes, "current-user-principal")
	hHref := extractDAVPropertyHref(bodyBytes, "addressbook-home-set")
	if pHref != "" || hHref != "" {
		d.mu.Lock()
		if pHref != "" {
			d.principalHref = pHref
		}
		if hHref != "" {
			d.homeSetHref = hHref
		}
		d.mu.Unlock()
	}

	return resp, nil
}

func (d *discoveryHTTPClient) clearHomeSetHref() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.homeSetHref = ""
}

func (d *discoveryHTTPClient) getPrincipalHref() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.principalHref
}

func (d *discoveryHTTPClient) getHomeSetHref() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.homeSetHref
}

func (d *discoveryHTTPClient) getLastRespURL() *url.URL {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lastRespURL == nil {
		return nil
	}
	u := *d.lastRespURL
	return &u
}

// extractDAVPropertyHref extracts the first <href> text inside the named DAV/CardDAV
// XML element (matching by local element name regardless of XML namespace prefix).
func extractDAVPropertyHref(xmlBytes []byte, containerLocalName string) string {
	dec := xml.NewDecoder(bytes.NewReader(xmlBytes))
	inContainer := false
	containerDepth := 0

	for {
		tok, err := dec.Token()
		if err != nil {
			return ""
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if !inContainer && strings.EqualFold(t.Name.Local, containerLocalName) {
				inContainer = true
				containerDepth = 1
				continue
			}
			if inContainer {
				containerDepth++
				if strings.EqualFold(t.Name.Local, "href") {
					var val string
					if err := dec.DecodeElement(&val, &t); err == nil {
						return strings.TrimSpace(val)
					}
					return ""
				}
			}
		case xml.EndElement:
			if inContainer {
				containerDepth--
				if containerDepth <= 0 {
					inContainer = false
				}
			}
		}
	}
}
