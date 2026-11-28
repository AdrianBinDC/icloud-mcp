package calendar

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/AdrianBinDC/icloud-mcp/internal/config"
	"github.com/AdrianBinDC/icloud-mcp/internal/httpx"
	"github.com/emersion/go-webdav/caldav"
)

// ErrReadOnly is returned when a mutating calendar operation is attempted while ICLOUD_READ_ONLY is true.
var ErrReadOnly = errors.New("calendar write blocked: ICLOUD_READ_ONLY is enabled")

// Service provides high-level CalDAV calendar operations against Apple iCloud.
type Service struct {
	cfg        config.Config
	httpClient *http.Client

	mu          sync.RWMutex
	podClient   *caldav.Client
	homeSetPath string
	podHost     string
}

type session struct {
	client      *caldav.Client
	homeSetPath string
	podHost     string
}

// NewService constructs a Calendar Service using the iCloud-aware DAV HTTP client.
func NewService(cfg config.Config) *Service {
	httpClient := httpx.NewDAVHTTPClient(cfg.CalDAVURL, cfg.Email, cfg.AppPassword, cfg.OpTimeout)
	return NewServiceWithHTTPClient(cfg, httpClient)
}

// NewServiceWithHTTPClient constructs a Calendar Service with a custom *http.Client (useful for tests).
func NewServiceWithHTTPClient(cfg config.Config, httpClient *http.Client) *Service {
	if httpClient == nil {
		httpClient = httpx.NewDAVHTTPClient(cfg.CalDAVURL, cfg.Email, cfg.AppPassword, cfg.OpTimeout)
	}
	return &Service{
		cfg:        cfg,
		httpClient: httpClient,
	}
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
}

func (s *Service) getSession(ctx context.Context) (session, error) {
	s.mu.RLock()
	if s.podClient != nil {
		sess := session{
			client:      s.podClient,
			homeSetPath: s.homeSetPath,
			podHost:     s.podHost,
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
		}, nil
	}

	sess, err := s.discoverSession(ctx)
	if err != nil {
		return session{}, err
	}
	s.podClient = sess.client
	s.homeSetPath = sess.homeSetPath
	s.podHost = sess.podHost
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
	}, nil
}

// doWithSession runs fn with a cached or freshly discovered pod session.
// If a cached pod call fails with HTTP 401/404/5xx or a transport error, it resets
// the cached session, re-discovers once, and retries fn.
func (s *Service) doWithSession(ctx context.Context, fn func(session) error) error {
	wasCached := s.hasSession()
	sess, err := s.getSession(ctx)
	if err != nil {
		return err
	}

	err = fn(sess)
	if err == nil {
		return nil
	}
	if !wasCached || !isRetryablePodError(ctx, err) {
		return err
	}

	s.resetSession()
	sess, rediscoverErr := s.getSession(ctx)
	if rediscoverErr != nil {
		return fmt.Errorf("re-discover CalDAV pod after error (%v): %w", err, rediscoverErr)
	}
	return fn(sess)
}

func isRetryablePodError(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}

	if code, ok := extractHTTPStatusCode(err); ok {
		return code == http.StatusUnauthorized || code == http.StatusNotFound || (code >= 500 && code <= 599)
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
