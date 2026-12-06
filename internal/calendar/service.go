package calendar

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AdrianBinDC/icloud-mcp/internal/config"
	"github.com/AdrianBinDC/icloud-mcp/internal/httpx"
	"github.com/emersion/go-webdav"
	"github.com/emersion/go-webdav/caldav"
)

const defaultFetchRetryBackoff = 150 * time.Millisecond

// ErrReadOnly is returned when a mutating calendar operation is attempted while ICLOUD_READ_ONLY is true.
var ErrReadOnly = errors.New("calendar write blocked: ICLOUD_READ_ONLY is enabled")

// ErrConflict is returned when an ETag / If-Match precondition fails due to a concurrent modification.
var ErrConflict = errors.New("calendar event was modified concurrently (ETag mismatch); re-fetch and retry")

// ServiceOption customizes a calendar Service.
type ServiceOption func(*Service)

// WithLogger attaches a structured logger for non-PII diagnostic events (retries, fallbacks, upstream errors).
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

// Service provides high-level CalDAV calendar operations against Apple iCloud.
type Service struct {
	cfg          config.Config
	httpClient   *http.Client
	logger       *slog.Logger
	retryBackoff time.Duration

	mu          sync.RWMutex
	podClient   *caldav.Client
	homeSetPath string
	podHost     string
	podOrigin   string
}

type session struct {
	client      *caldav.Client
	homeSetPath string
	podHost     string
	podOrigin   string
}

// NewService constructs a Calendar Service using the iCloud-aware DAV HTTP client.
func NewService(cfg config.Config, opts ...ServiceOption) *Service {
	httpClient := httpx.NewDAVHTTPClient(cfg.CalDAVURL, cfg.Email, cfg.AppPassword, cfg.OpTimeout)
	return NewServiceWithHTTPClient(cfg, httpClient, opts...)
}

// NewServiceWithHTTPClient constructs a Calendar Service with a custom *http.Client (useful for tests).
func NewServiceWithHTTPClient(cfg config.Config, httpClient *http.Client, opts ...ServiceOption) *Service {
	if httpClient == nil {
		httpClient = httpx.NewDAVHTTPClient(cfg.CalDAVURL, cfg.Email, cfg.AppPassword, cfg.OpTimeout)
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

// PodHost returns the discovered regional CalDAV pod host (empty until first discovery).
func (s *Service) PodHost() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.podHost
}

func (s *Service) hasSession() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.podClient != nil
}

func (s *Service) resetSession() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.podClient = nil
	s.homeSetPath = ""
	s.podHost = ""
	s.podOrigin = ""
}

func (s *Service) getSession(ctx context.Context) (session, error) {
	s.mu.RLock()
	if s.podClient != nil {
		sess := session{
			client:      s.podClient,
			homeSetPath: s.homeSetPath,
			podHost:     s.podHost,
			podOrigin:   s.podOrigin,
		}
		s.mu.RUnlock()
		return sess, nil
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.podClient != nil {
		return session{
			client:      s.podClient,
			homeSetPath: s.homeSetPath,
			podHost:     s.podHost,
			podOrigin:   s.podOrigin,
		}, nil
	}

	sess, err := s.discoverSession(ctx)
	if err != nil {
		return session{}, err
	}
	s.podClient = sess.client
	s.homeSetPath = sess.homeSetPath
	s.podHost = sess.podHost
	s.podOrigin = sess.podOrigin
	return sess, nil
}

func (s *Service) discoverSession(ctx context.Context) (session, error) {
	baseURL, err := url.Parse(s.cfg.CalDAVURL)
	if err != nil || baseURL.Scheme == "" || baseURL.Host == "" {
		return session{}, fmt.Errorf("invalid CalDAV URL %q: %w", s.cfg.CalDAVURL, err)
	}

	observer := &discoveryHTTPClient{base: s.httpClient}
	discoveryClient, err := caldav.NewClient(observer, s.cfg.CalDAVURL)
	if err != nil {
		return session{}, fmt.Errorf("create CalDAV discovery client: %w", err)
	}

	principal, err := discoveryClient.FindCurrentUserPrincipal(ctx)
	if err != nil {
		return session{}, fmt.Errorf("discover CalDAV current-user-principal: %w", err)
	}

	observer.clearHomeSetURL()
	homeSet, err := discoveryClient.FindCalendarHomeSet(ctx, principal)
	if err != nil {
		return session{}, fmt.Errorf("discover CalDAV calendar-home-set: %w", err)
	}

	podOrigin := baseURL.Scheme + "://" + baseURL.Host
	podHost := baseURL.Host
	homeSetPath := homeSet

	// Case 1: FindCalendarHomeSet returned a full URL (scheme + host).
	if parsed, parseErr := url.Parse(homeSet); parseErr == nil && parsed.Scheme != "" && parsed.Host != "" {
		podOrigin = parsed.Scheme + "://" + parsed.Host
		podHost = parsed.Host
		homeSetPath = parsed.Path
	} else if xmlURL := observer.homeSetURL(); xmlURL != nil && xmlURL.Scheme != "" && xmlURL.Host != "" {
		// Case 2: go-webdav v0.8.0 strips scheme/host from <calendar-home-set><href> full URLs;
		// use the full URL observed in the PROPFIND XML response.
		podOrigin = xmlURL.Scheme + "://" + xmlURL.Host
		podHost = xmlURL.Host
		if xmlURL.Path != "" {
			homeSetPath = xmlURL.Path
		}
	} else if finalURL := observer.lastURL(); finalURL != nil && finalURL.Scheme != "" && finalURL.Host != "" && !strings.EqualFold(finalURL.Host, baseURL.Host) {
		// Case 3: HTTP redirect moved discovery requests onto a regional pod host.
		podOrigin = finalURL.Scheme + "://" + finalURL.Host
		podHost = finalURL.Host
	}

	if homeSetPath == "" {
		homeSetPath = "/"
	}

	podClient, err := caldav.NewClient(s.httpClient, podOrigin)
	if err != nil {
		return session{}, fmt.Errorf("create pod-bound CalDAV client for %q: %w", podOrigin, err)
	}

	return session{
		client:      podClient,
		homeSetPath: homeSetPath,
		podHost:     podHost,
		podOrigin:   podOrigin,
	}, nil
}

// doWithSession runs fn with a cached or freshly discovered pod session and attaches a
// per-call DAV error recorder so upstream HTTP error details are surfaced and logged.
// If a cached pod call fails with HTTP 401/5xx or a transport error, it resets
// the cached session, re-discovers once, and retries fn. HTTP 404 is NOT treated as
// a pod migration here because missing .ics objects legitimately return 404.
func (s *Service) doWithSession(ctx context.Context, fn func(context.Context, session) error) error {
	return s.doWithSessionOpts(ctx, false, fn)
}

// doWithSessionRetry404 is like doWithSession but also triggers pod rediscovery on HTTP 404
// (appropriate for home-set collection discovery such as ListCalendars).
func (s *Service) doWithSessionRetry404(ctx context.Context, fn func(context.Context, session) error) error {
	return s.doWithSessionOpts(ctx, true, fn)
}

func (s *Service) doWithSessionOpts(ctx context.Context, retryOn404 bool, fn func(context.Context, session) error) error {
	recCtx := httpx.WithDAVErrorRecorder(ctx)

	wasCached := s.hasSession()
	sess, err := s.getSession(recCtx)
	if err != nil {
		s.logDAVError(recCtx, "caldav_discovery_failed", "", err)
		return httpx.FormatDAVError(recCtx, err)
	}

	err = fn(recCtx, sess)
	if err == nil {
		return nil
	}
	if !wasCached || !isRetryablePodError(recCtx, err, retryOn404) {
		s.logDAVError(recCtx, "caldav_operation_failed", sess.podHost, err)
		return httpx.FormatDAVError(recCtx, err)
	}

	s.logDAVError(recCtx, "caldav_pod_rediscovery_triggered", sess.podHost, err)

	s.resetSession()
	httpx.ResetDAVError(recCtx)
	newSess, rediscoverErr := s.getSession(recCtx)
	if rediscoverErr != nil {
		s.logDAVError(recCtx, "caldav_pod_rediscovery_failed", sess.podHost, rediscoverErr)
		return fmt.Errorf("re-discover CalDAV pod after error (%v): %w", err, httpx.FormatDAVError(recCtx, rediscoverErr))
	}
	httpx.ResetDAVError(recCtx)
	if retryErr := fn(recCtx, newSess); retryErr != nil {
		s.logDAVError(recCtx, "caldav_operation_failed_after_rediscovery", newSess.podHost, retryErr)
		return httpx.FormatDAVError(recCtx, retryErr)
	}
	return nil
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

func (s *Service) logDAVError(ctx context.Context, event, podHost string, err error) {
	if s.logger == nil || err == nil {
		return
	}
	attrs := []slog.Attr{
		slog.String("event", event),
		slog.String("error", err.Error()),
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
		if detail.BodySnippet != "" {
			attrs = append(attrs, slog.String("dav_body", detail.BodySnippet))
		}
	}
	s.logWarn(ctx, "caldav diagnostic", attrs...)
}

// moveCalendarObject executes a native WebDAV MOVE request (RFC 4918 §9.9) from srcPath
// to destPath on the active pod, returning the HTTP status code and any error.
func (s *Service) moveCalendarObject(ctx context.Context, sess session, srcPath, destPath, ifMatchETag string) (int, error) {
	origin := strings.TrimRight(sess.podOrigin, "/")
	if origin == "" {
		return 0, fmt.Errorf("missing CalDAV pod origin for MOVE")
	}
	srcURL := origin + "/" + strings.TrimLeft(srcPath, "/")
	destURL := origin + "/" + strings.TrimLeft(destPath, "/")

	req, err := http.NewRequestWithContext(ctx, "MOVE", srcURL, nil)
	if err != nil {
		return 0, fmt.Errorf("build MOVE request: %w", err)
	}
	req.Header.Set("Destination", destURL)
	req.Header.Set("Overwrite", "F")
	if match := conditionalMatchETag(ifMatchETag); match.IsSet() {
		req.Header.Set("If-Match", string(match))
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, fmt.Errorf("%d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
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

// extractHTTPStatusCode extracts an HTTP status code from go-webdav's internal.HTTPError string
// (formatted as "401 Unauthorized", "404 Not Found: ...", "502 Bad Gateway", etc.).
func extractHTTPStatusCode(err error) (int, bool) {
	msg := strings.TrimSpace(err.Error())
	for _, candidate := range []string{msg, lastColonSegment(msg)} {
		candidate = strings.TrimSpace(candidate)
		if len(candidate) < 3 {
			continue
		}
		code, parseErr := strconv.Atoi(candidate[:3])
		if parseErr != nil || code < 100 || code > 599 {
			continue
		}
		if len(candidate) == 3 || candidate[3] == ' ' {
			return code, true
		}
	}
	return 0, false
}

func isBadRequest(err error) bool {
	if err == nil {
		return false
	}
	code, ok := extractHTTPStatusCode(err)
	return ok && code == http.StatusBadRequest
}

func isPreconditionFailed(err error) bool {
	if err == nil {
		return false
	}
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

func lastColonSegment(s string) string {
	idx := strings.LastIndex(s, ":")
	if idx < 0 || idx+1 >= len(s) {
		return ""
	}
	return s[idx+1:]
}

// discoveryHTTPClient wraps *http.Client strictly during discovery so we can capture:
//   - final redirected URLs (HTTP 301/302/307/308 pod redirects), and
//   - full absolute URLs inside <calendar-home-set><href> XML elements (which go-webdav v0.8.0 strips to Path).
type discoveryHTTPClient struct {
	base *http.Client

	mu       sync.Mutex
	finalURL *url.URL
	homeURL  *url.URL
}

func (d *discoveryHTTPClient) Do(req *http.Request) (*http.Response, error) {
	resp, err := d.base.Do(req)
	if err != nil {
		return nil, err
	}

	d.mu.Lock()
	if resp.Request != nil && resp.Request.URL != nil {
		u := *resp.Request.URL
		d.finalURL = &u
	}
	d.mu.Unlock()

	if strings.EqualFold(req.Method, "PROPFIND") && resp.StatusCode >= 200 && resp.StatusCode < 300 && resp.Body != nil {
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		resp.Body = io.NopCloser(bytes.NewReader(body))
		if readErr == nil {
			if u := extractCalendarHomeSetURL(body); u != nil {
				d.mu.Lock()
				d.homeURL = u
				d.mu.Unlock()
			}
		}
	}

	return resp, nil
}

func (d *discoveryHTTPClient) clearHomeSetURL() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.homeURL = nil
}

func (d *discoveryHTTPClient) homeSetURL() *url.URL {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.homeURL == nil {
		return nil
	}
	u := *d.homeURL
	return &u
}

func (d *discoveryHTTPClient) lastURL() *url.URL {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.finalURL == nil {
		return nil
	}
	u := *d.finalURL
	return &u
}

func extractCalendarHomeSetURL(xmlBody []byte) *url.URL {
	dec := xml.NewDecoder(bytes.NewReader(xmlBody))
	inHomeSet := false
	homeSetDepth := 0

	for {
		tok, err := dec.Token()
		if err != nil {
			return nil
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if strings.EqualFold(t.Name.Local, "calendar-home-set") {
				inHomeSet = true
				homeSetDepth = 1
				continue
			}
			if inHomeSet {
				homeSetDepth++
				if strings.EqualFold(t.Name.Local, "href") {
					var hrefText string
					if err := dec.DecodeElement(&hrefText, &t); err == nil {
						homeSetDepth-- // DecodeElement consumed the matching EndElement.
						raw := strings.TrimSpace(hrefText)
						if u, parseErr := url.Parse(raw); parseErr == nil && u.Scheme != "" && u.Host != "" {
							return u
						}
					}
				}
			}
		case xml.EndElement:
			if inHomeSet {
				homeSetDepth--
				if homeSetDepth <= 0 {
					inHomeSet = false
					homeSetDepth = 0
				}
			}
		}
	}
}
