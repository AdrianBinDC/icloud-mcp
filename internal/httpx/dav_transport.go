package httpx

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	maxDAVErrorPeekBytes    = 8192
	maxDAVErrorSnippetRunes = 300
)

type davErrorRecorderKey struct{}

// DAVErrorDetail captures upstream HTTP error details from a CalDAV/CardDAV response.
type DAVErrorDetail struct {
	Method        string
	StatusCode    int
	Status        string
	BodySnippet   string
	XMLConditions []string
}

type davErrorRecorder struct {
	mu     sync.Mutex
	hasErr bool
	detail DAVErrorDetail
}

func (r *davErrorRecorder) record(d DAVErrorDetail) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(d.XMLConditions) > 0 {
		conds := make([]string, len(d.XMLConditions))
		copy(conds, d.XMLConditions)
		d.XMLConditions = conds
	}
	r.detail = d
	r.hasErr = true
}

func (r *davErrorRecorder) last() (DAVErrorDetail, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.hasErr {
		return DAVErrorDetail{}, false
	}
	d := r.detail
	if len(d.XMLConditions) > 0 {
		conds := make([]string, len(d.XMLConditions))
		copy(conds, d.XMLConditions)
		d.XMLConditions = conds
	}
	return d, true
}

func (r *davErrorRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.detail = DAVErrorDetail{}
	r.hasErr = false
}

func davErrorRecorderFromContext(ctx context.Context) *davErrorRecorder {
	if ctx == nil {
		return nil
	}
	rec, _ := ctx.Value(davErrorRecorderKey{}).(*davErrorRecorder)
	return rec
}

// WithDAVErrorRecorder returns a context carrying a fresh per-context recorder
// for capturing upstream HTTP >= 400 DAV response details.
func WithDAVErrorRecorder(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, davErrorRecorderKey{}, &davErrorRecorder{})
}

// ResetDAVError clears any previously recorded DAV error detail on ctx.
func ResetDAVError(ctx context.Context) {
	if rec := davErrorRecorderFromContext(ctx); rec != nil {
		rec.reset()
	}
}

// LastDAVError returns the most recent HTTP >= 400 DAV response recorded on ctx.
func LastDAVError(ctx context.Context) (DAVErrorDetail, bool) {
	rec := davErrorRecorderFromContext(ctx)
	if rec == nil {
		return DAVErrorDetail{}, false
	}
	return rec.last()
}

// FormatDAVError wraps err with any recorded upstream DAV error summary on ctx,
// preserving errors.Is / errors.As unwrapping.
func FormatDAVError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	detail, ok := LastDAVError(ctx)
	if !ok {
		return err
	}
	summary := formatDAVErrorSummary(detail)
	if summary == "" || strings.Contains(err.Error(), summary) {
		return err
	}
	return fmt.Errorf("%w (upstream: %s)", err, summary)
}

func formatDAVErrorSummary(detail DAVErrorDetail) string {
	if len(detail.XMLConditions) > 0 {
		summary := strings.Join(detail.XMLConditions, ", ")
		snippet := strings.TrimSpace(detail.BodySnippet)
		if snippet != "" && !strings.HasPrefix(snippet, "<") && !strings.Contains(summary, snippet) {
			snippet = collapseAndTruncate(snippet, 120)
			if snippet != "" {
				return summary + ": " + snippet
			}
		}
		return summary
	}
	return collapseAndTruncate(detail.BodySnippet, maxDAVErrorSnippetRunes)
}

type peekReadCloser struct {
	io.Reader
	io.Closer
}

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
	resp, err := t.base.RoundTrip(cloned)
	if err == nil && resp != nil && resp.StatusCode >= 400 {
		if rec := davErrorRecorderFromContext(req.Context()); rec != nil {
			var peek []byte
			if resp.Body != nil {
				origBody := resp.Body
				peek, _ = io.ReadAll(io.LimitReader(origBody, maxDAVErrorPeekBytes))
				resp.Body = &peekReadCloser{
					Reader: io.MultiReader(bytes.NewReader(peek), origBody),
					Closer: origBody,
				}
			}
			status := resp.Status
			if status == "" {
				if text := http.StatusText(resp.StatusCode); text != "" {
					status = fmt.Sprintf("%d %s", resp.StatusCode, text)
				} else {
					status = fmt.Sprintf("%d", resp.StatusCode)
				}
			}
			rec.record(DAVErrorDetail{
				Method:        cloned.Method,
				StatusCode:    resp.StatusCode,
				Status:        status,
				BodySnippet:   collapseAndTruncate(string(peek), maxDAVErrorSnippetRunes),
				XMLConditions: parseDAVXMLConditions(peek),
			})
		}
	}
	return resp, err
}

func parseDAVXMLConditions(body []byte) []string {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")))
	if !bytes.HasPrefix(trimmed, []byte("<")) {
		return nil
	}

	dec := xml.NewDecoder(bytes.NewReader(trimmed))
	var (
		conditions []string
		seen       map[string]struct{}
		depth      int
		inError    bool
		errorDepth int
	)

	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			depth++
			local := strings.TrimSpace(t.Name.Local)
			if !inError {
				if strings.EqualFold(local, "error") {
					inError = true
					errorDepth = depth
				}
				continue
			}
			if depth == errorDepth+1 {
				lower := strings.ToLower(local)
				if lower == "" || lower == "href" || lower == "error" {
					continue
				}
				if seen == nil {
					seen = make(map[string]struct{})
				}
				if _, dup := seen[local]; !dup {
					seen[local] = struct{}{}
					conditions = append(conditions, local)
				}
			}
		case xml.EndElement:
			if inError && depth == errorDepth {
				inError = false
				errorDepth = 0
			}
			depth--
		}
	}

	return conditions
}

func collapseAndTruncate(s string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(s), " ")
	if collapsed == "" || maxRunes <= 0 {
		return ""
	}
	runes := []rune(collapsed)
	if len(runes) <= maxRunes {
		return collapsed
	}
	if maxRunes <= 3 {
		return string(runes[:maxRunes])
	}
	return string(runes[:maxRunes-3]) + "..."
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
