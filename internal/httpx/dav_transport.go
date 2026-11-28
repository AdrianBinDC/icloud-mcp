package httpx

import (
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// NewDAVHTTPClient returns an *http.Client tailored for iCloud CalDAV/CardDAV:
//   - Injects HTTP Basic Auth only for the configured base host and *.icloud.com
//     (plus loopback hosts when baseURL is loopback for local tests).
//   - Preserves Authorization and WebDAV methods (PROPFIND/REPORT) across redirects
//     to trusted regional pods (e.g. p42-caldav.icloud.com).
//   - Refuses redirects to untrusted third-party domains.
func NewDAVHTTPClient(baseURL, username, password string, timeout time.Duration) *http.Client {
	return NewDAVHTTPClientWithTransport(baseURL, username, password, timeout, nil)
}

// NewDAVHTTPClientWithTransport is like NewDAVHTTPClient but allows specifying a base http.RoundTripper.
func NewDAVHTTPClientWithTransport(baseURL, username, password string, timeout time.Duration, baseTransport http.RoundTripper) *http.Client {
	baseHost := extractHost(baseURL)
	allowLoopback := isLoopbackHost(baseHost)

	if baseTransport == nil {
		if dt, ok := http.DefaultTransport.(*http.Transport); ok {
			baseTransport = dt.Clone()
		} else {
			baseTransport = http.DefaultTransport
		}
	}

	policy := &davHostPolicy{
		baseHost:      baseHost,
		allowLoopback: allowLoopback,
	}

	return &http.Client{
		Timeout: timeout,
		Transport: &davAuthTransport{
			base:     baseTransport,
			username: username,
			password: password,
			policy:   policy,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			if !policy.isTrusted(req.URL.Host) {
				return fmt.Errorf("refusing DAV redirect to untrusted host %q", req.URL.Hostname())
			}
			if len(via) > 0 {
				orig := via[0]
				if req.Method == http.MethodGet && orig.Method != http.MethodGet && orig.Method != http.MethodHead {
					req.Method = orig.Method
					if orig.GetBody != nil {
						body, err := orig.GetBody()
						if err != nil {
							return fmt.Errorf("replay redirected DAV request body: %w", err)
						}
						req.Body = body
						req.ContentLength = orig.ContentLength
						req.GetBody = orig.GetBody
					}
				}
				for _, h := range []string{"Depth", "Content-Type", "Prefer"} {
					if req.Header.Get(h) == "" {
						if val := orig.Header.Get(h); val != "" {
							req.Header.Set(h, val)
						}
					}
				}
			}
			req.SetBasicAuth(username, password)
			return nil
		},
	}
}

type davHostPolicy struct {
	baseHost      string
	allowLoopback bool
}

func (p *davHostPolicy) isTrusted(hostport string) bool {
	h := normalizeHost(hostport)
	if h == "" {
		return false
	}
	if p.baseHost != "" && h == p.baseHost {
		return true
	}
	if h == "icloud.com" || strings.HasSuffix(h, ".icloud.com") {
		return true
	}
	if p.allowLoopback && isLoopbackHost(h) {
		return true
	}
	return false
}

type davAuthTransport struct {
	base     http.RoundTripper
	username string
	password string
	policy   *davHostPolicy
}

func (t *davAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	if t.policy.isTrusted(cloned.URL.Host) {
		cloned.SetBasicAuth(t.username, t.password)
	} else {
		cloned.Header.Del("Authorization")
	}
	return t.base.RoundTrip(cloned)
}

func extractHost(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return normalizeHost(u.Host)
}

func normalizeHost(hostport string) string {
	hostport = strings.TrimSpace(hostport)
	if hostport == "" {
		return ""
	}
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		hostport = h
	}
	hostport = strings.Trim(hostport, "[]")
	return strings.ToLower(hostport)
}

func isLoopbackHost(host string) bool {
	h := normalizeHost(host)
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}
