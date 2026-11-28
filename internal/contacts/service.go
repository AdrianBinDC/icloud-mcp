package contacts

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
	"github.com/emersion/go-webdav/carddav"
)

// ErrReadOnly is returned when a write operation is attempted while ICLOUD_READ_ONLY is enabled.
var ErrReadOnly = errors.New("contacts: write operations are disabled while ICLOUD_READ_ONLY is enabled")

type cardDAVSession struct {
	client      *carddav.Client
	homeSetPath string
	podHost     string
	podOrigin   string
}

// Service manages iCloud CardDAV discovery, regional pod caching, and contact operations.
type Service struct {
	cfg        config.Config
	httpClient *http.Client

	mu      sync.RWMutex
	session *cardDAVSession
}

// NewService constructs a Contacts Service using the iCloud-aware DAV HTTP client.
func NewService(cfg config.Config) *Service {
	httpClient := httpx.NewDAVHTTPClient(cfg.CardDAVURL, cfg.Email, cfg.AppPassword, cfg.OpTimeout)
	return NewServiceWithHTTPClient(cfg, httpClient)
}

// NewServiceWithHTTPClient constructs a Contacts Service with a custom *http.Client.
// If httpClient is nil, it falls back to httpx.NewDAVHTTPClient.
func NewServiceWithHTTPClient(cfg config.Config, httpClient *http.Client) *Service {
	if httpClient == nil {
		httpClient = httpx.NewDAVHTTPClient(cfg.CardDAVURL, cfg.Email, cfg.AppPassword, cfg.OpTimeout)
	}
	return &Service{
		cfg:        cfg,
		httpClient: httpClient,
	}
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
	if err != nil {
		return nil, fmt.Errorf("contacts: parse CardDAV URL %q: %w", s.cfg.CardDAVURL, err)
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
	if rawPrincipal := spy.principalHref; rawPrincipal != "" {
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

	homeSet, err := homeClient.FindAddressBookHomeSet(ctx, principalPath)
	if err != nil {
		return nil, fmt.Errorf("contacts: discover addressbook home-set: %w", err)
	}

	// Prefer the raw XML <addressbook-home-set><href> value because go-webdav v0.8.0's
	// FindAddressBookHomeSet returns prop.Href.Path (dropping scheme and host).
	effectiveHomeSet := homeSet
	if spy.homeSetHref != "" {
		effectiveHomeSet = spy.homeSetHref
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
	} else if spy.lastRespURL != nil && spy.lastRespURL.Scheme != "" && spy.lastRespURL.Host != "" &&
		!strings.EqualFold(spy.lastRespURL.Host, baseURL.Host) {
		// Handle cross-host HTTP 301/302/307/308 redirect during discovery.
		podOrigin = spy.lastRespURL.Scheme + "://" + spy.lastRespURL.Host
		podHost = spy.lastRespURL.Host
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

func withSession[T any](ctx context.Context, s *Service, fn func(sess *cardDAVSession) (T, error)) (T, error) {
	var zero T
	sess, err := s.getSession(ctx)
	if err != nil {
		return zero, err
	}

	res, err := fn(sess)
	if err == nil {
		return res, nil
	}
	if ctx.Err() != nil || !shouldRetrySessionError(err) {
		return zero, err
	}

	// One-time reset + re-discovery + retry on pod migration / auth / transport errors.
	s.resetSession(sess)
	sess, err = s.getSession(ctx)
	if err != nil {
		return zero, err
	}
	return fn(sess)
}

func shouldRetrySessionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}

	if code, ok := extractHTTPStatusCode(err); ok {
		return code == http.StatusUnauthorized || code == http.StatusNotFound || code >= 500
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
// unexported internal.HTTPError (which formats as "<code> <StatusText>" or "<code> <StatusText>: ...").
func extractHTTPStatusCode(err error) (int, bool) {
	for cur := err; cur != nil; cur = errors.Unwrap(cur) {
		msg := strings.TrimSpace(cur.Error())
		if len(msg) >= 3 {
			code, parseErr := strconv.Atoi(msg[:3])
			if parseErr == nil && code >= 100 && code <= 599 {
				if len(msg) == 3 || msg[3] == ' ' || msg[3] == ':' {
					return code, true
				}
			}
		}
	}
	return 0, false
}

// discoveryHTTPClient wraps an *http.Client during CardDAV bootstrap so we can:
//  1. Observe cross-host HTTP redirects (via resp.Request.URL).
//  2. Capture full <addressbook-home-set><href> and <current-user-principal><href>
//     URLs from WebDAV XML responses before go-webdav strips scheme/host via Href.Path.
type discoveryHTTPClient struct {
	base          *http.Client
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
		d.lastRespURL = &u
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

	if pHref := extractDAVPropertyHref(bodyBytes, "current-user-principal"); pHref != "" {
		d.principalHref = pHref
	}
	if hHref := extractDAVPropertyHref(bodyBytes, "addressbook-home-set"); hHref != "" {
		d.homeSetHref = hHref
	}

	return resp, nil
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
