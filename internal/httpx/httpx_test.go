package httpx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestBearerAuthMiddleware(t *testing.T) {
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	protected := BearerAuth("super-secret-token", okHandler)

	tests := []struct {
		name       string
		authHeader string
		wantStatus int
	}{
		{name: "missing header", authHeader: "", wantStatus: http.StatusUnauthorized},
		{name: "wrong scheme", authHeader: "Basic dXNlcjpwYXNz", wantStatus: http.StatusUnauthorized},
		{name: "wrong token", authHeader: "Bearer wrong-token", wantStatus: http.StatusUnauthorized},
		{name: "valid token", authHeader: "Bearer super-secret-token", wantStatus: http.StatusOK},
		{name: "case-insensitive scheme", authHeader: "bearer super-secret-token", wantStatus: http.StatusOK},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			if tc.authHeader != "" {
				req.Header.Set("Authorization", tc.authHeader)
			}
			rec := httptest.NewRecorder()
			protected.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
			if tc.wantStatus == http.StatusUnauthorized && rec.Header().Get("WWW-Authenticate") != "Bearer" {
				t.Errorf("missing WWW-Authenticate: Bearer header")
			}
		})
	}

	t.Run("empty token disables auth", func(t *testing.T) {
		unprotected := BearerAuth("", okHandler)
		req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		rec := httptest.NewRecorder()
		unprotected.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
	})
}

func TestHealthzAndLoggerPreserveFlusher(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	var flushed bool
	h := RequestLogger(logger, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
			flushed = true
		}
		HealthzHandler("1.2.3")(w, r)
	}))

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set("Authorization", "Bearer top-secret-do-not-log")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if !flushed {
		t.Errorf("expected RequestLogger response writer to implement http.Flusher")
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var payload map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal healthz json: %v", err)
	}
	if payload["status"] != "ok" || payload["version"] != "1.2.3" {
		t.Errorf("unexpected healthz payload: %+v", payload)
	}
	if strings.Contains(logBuf.String(), "top-secret-do-not-log") {
		t.Errorf("Authorization header leaked into logs: %s", logBuf.String())
	}
	if !strings.Contains(logBuf.String(), "response_bytes=") {
		t.Errorf("expected response_bytes in HTTP request log: %s", logBuf.String())
	}
}

func TestBearerAuthWithLoggerDoesNotLeakToken(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))

	protected := BearerAuthWithLogger("real-secret-token", logger, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.Header.Set("Authorization", "Bearer wrong-attempt-secret")
	rec := httptest.NewRecorder()
	protected.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "mcp auth rejected") || !strings.Contains(logs, "reason=invalid_token") {
		t.Errorf("expected auth rejection log with reason=invalid_token, got: %s", logs)
	}
	if strings.Contains(logs, "wrong-attempt-secret") || strings.Contains(logs, "real-secret-token") {
		t.Errorf("token leaked into auth rejection logs: %s", logs)
	}
}

func TestOriginGuard(t *testing.T) {
	guarded := OriginGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	cases := []struct {
		name       string
		method     string
		headers    map[string]string
		wantStatus int
	}{
		{name: "missing Origin (non-browser)", method: http.MethodPost, wantStatus: http.StatusOK},
		// httptest.NewRequest defaults Host to example.com.
		{name: "same-origin Origin", method: http.MethodPost, headers: map[string]string{"Origin": "http://example.com"}, wantStatus: http.StatusOK},
		{name: "cross-origin Origin", method: http.MethodPost, headers: map[string]string{"Origin": "https://evil.example"}, wantStatus: http.StatusForbidden},
		{name: "cross-site Sec-Fetch-Site", method: http.MethodPost, headers: map[string]string{"Sec-Fetch-Site": "cross-site"}, wantStatus: http.StatusForbidden},
		{name: "same-origin Sec-Fetch-Site", method: http.MethodPost, headers: map[string]string{"Sec-Fetch-Site": "same-origin"}, wantStatus: http.StatusOK},
		{name: "safe method ignores Origin", method: http.MethodGet, headers: map[string]string{"Origin": "https://evil.example"}, wantStatus: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/mcp", nil)
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			guarded.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", rec.Code, tc.wantStatus)
			}
		})
	}
}

func TestRateLimiterBurstAndRefill(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	l := NewRateLimiter(1, 2) // 1 token/sec, burst 2
	l.now = func() time.Time { return now }

	if ok, _ := l.Allow("127.0.0.1"); !ok {
		t.Fatal("first request should be allowed")
	}
	if ok, _ := l.Allow("127.0.0.1"); !ok {
		t.Fatal("burst request should be allowed")
	}
	if ok, retryAfter := l.Allow("127.0.0.1"); ok || retryAfter != 1 {
		t.Fatalf("third request: ok=%v retryAfter=%d, want false/1", ok, retryAfter)
	}
	// A different client IP has its own bucket.
	if ok, _ := l.Allow("127.0.0.2"); !ok {
		t.Fatal("other IP should be allowed")
	}
	// Refill after one second.
	now = now.Add(time.Second)
	if ok, _ := l.Allow("127.0.0.1"); !ok {
		t.Fatal("request after refill should be allowed")
	}
	if NewRateLimiter(0, 5) != nil || NewRateLimiter(5, 0) != nil {
		t.Fatal("non-positive rps/burst must disable the limiter (nil)")
	}
}

func TestRateLimitMiddleware(t *testing.T) {
	guarded := RateLimitMiddleware(NewRateLimiter(1, 1), nil, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	rec := httptest.NewRecorder()
	guarded.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("first status = %d, want 200", rec.Code)
	}
	rec = httptest.NewRecorder()
	guarded.ServeHTTP(rec, req)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("second status = %d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("429 response missing Retry-After header")
	}
	if RateLimitMiddleware(nil, nil, guarded) == nil {
		t.Error("nil limiter must pass through to next handler")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestDAVHTTPClientRedirectsAndSecurity(t *testing.T) {
	t.Run("preserves auth, method, depth, and body across iCloud regional pod 301 redirect", func(t *testing.T) {
		var sawPodReq bool
		var gotMethod, gotDepth, gotBody, gotUser, gotPass string

		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Host {
			case "caldav.icloud.com":
				u, p, ok := r.BasicAuth()
				if !ok || u != "alice@icloud.com" || p != "app-pass" {
					t.Errorf("initial request missing basic auth")
				}
				return &http.Response{
					StatusCode: http.StatusMovedPermanently,
					Header:     http.Header{"Location": []string{"https://p42-caldav.icloud.com/12345/calendars/"}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    r,
				}, nil
			case "p42-caldav.icloud.com":
				sawPodReq = true
				gotMethod = r.Method
				gotDepth = r.Header.Get("Depth")
				b, _ := io.ReadAll(r.Body)
				gotBody = string(b)
				gotUser, gotPass, _ = r.BasicAuth()
				return &http.Response{
					StatusCode: http.StatusMultiStatus,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader("<multistatus/>")),
					Request:    r,
				}, nil
			default:
				t.Fatalf("unexpected host %q", r.URL.Host)
				return nil, nil
			}
		})

		client := NewDAVHTTPClientWithTransport("https://caldav.icloud.com", "alice@icloud.com", "app-pass", 5*time.Second, rt)
		xmlBody := "<d:propfind xmlns:d=\"DAV:\"/>"
		req, err := http.NewRequest("PROPFIND", "https://caldav.icloud.com/.well-known/caldav", strings.NewReader(xmlBody))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		req.Header.Set("Depth", "0")
		req.Header.Set("Content-Type", "application/xml")

		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("client.Do() error: %v", err)
		}
		defer resp.Body.Close()

		if !sawPodReq {
			t.Fatal("expected redirected request to reach p42-caldav.icloud.com")
		}
		if gotMethod != "PROPFIND" {
			t.Errorf("redirected method = %q, want PROPFIND", gotMethod)
		}
		if gotDepth != "0" {
			t.Errorf("redirected Depth = %q, want 0", gotDepth)
		}
		if gotBody != xmlBody {
			t.Errorf("redirected body = %q, want %q", gotBody, xmlBody)
		}
		if gotUser != "alice@icloud.com" || gotPass != "app-pass" {
			t.Errorf("redirected basic auth = (%q, %q), want (alice@icloud.com, app-pass)", gotUser, gotPass)
		}
	})

	t.Run("refuses redirect to untrusted third-party domain", func(t *testing.T) {
		var hitEvil bool
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "evil.example.com" {
				hitEvil = true
			}
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://evil.example.com/steal"}},
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    r,
			}, nil
		})

		client := NewDAVHTTPClientWithTransport("https://caldav.icloud.com", "alice@icloud.com", "app-pass", 5*time.Second, rt)
		req, _ := http.NewRequest("PROPFIND", "https://caldav.icloud.com/", nil)
		resp, err := client.Do(req)
		if err == nil {
			resp.Body.Close()
			t.Fatal("expected error when redirecting to untrusted host evil.example.com")
		}
		if hitEvil {
			t.Fatal("client must never send request to untrusted redirect host")
		}
	})

	t.Run("strips Authorization if called directly against untrusted host", func(t *testing.T) {
		var sawAuth string
		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			sawAuth = r.Header.Get("Authorization")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("ok")),
				Request:    r,
			}, nil
		})

		client := NewDAVHTTPClientWithTransport("https://caldav.icloud.com", "alice@icloud.com", "app-pass", 5*time.Second, rt)
		req, _ := http.NewRequest(http.MethodGet, "https://evil.example.com/", nil)
		req.Header.Set("Authorization", "Basic leaked")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		resp.Body.Close()
		if sawAuth != "" {
			t.Errorf("expected Authorization header stripped for untrusted host, got %q", sawAuth)
		}
	})
}

type trackingReadCloser struct {
	io.Reader
	closed bool
}

func (c *trackingReadCloser) Close() error {
	c.closed = true
	return nil
}

func TestDAVErrorRecordingAndFormatting(t *testing.T) {
	t.Run("captures DAV XML error conditions and leaves response body readable", func(t *testing.T) {
		xmlBody := `<D:error xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:caldav"><C:no-uid-conflict><D:href>/cal/a.ics</D:href></C:no-uid-conflict></D:error>`
		origBody := &trackingReadCloser{Reader: strings.NewReader(xmlBody)}

		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusPreconditionFailed,
				Status:     "412 Precondition Failed",
				Header:     http.Header{"Content-Type": []string{"application/xml"}},
				Body:       origBody,
				Request:    r,
			}, nil
		})

		client := NewDAVHTTPClientWithTransport("https://caldav.icloud.com", "alice@icloud.com", "app-pass", 5*time.Second, rt)
		ctx := WithDAVErrorRecorder(context.Background())
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, "https://caldav.icloud.com/cal/a.ics", strings.NewReader("BEGIN:VCALENDAR"))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}

		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("client.Do() error: %v", err)
		}
		gotBody, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read response body: %v", err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Fatalf("close response body: %v", err)
		}
		if !origBody.closed {
			t.Errorf("expected underlying response body to be closed")
		}
		if string(gotBody) != xmlBody {
			t.Errorf("downstream response body = %q, want %q", string(gotBody), xmlBody)
		}

		detail, ok := LastDAVError(ctx)
		if !ok {
			t.Fatal("expected DAV error detail to be recorded")
		}
		if detail.Method != http.MethodPut {
			t.Errorf("detail.Method = %q, want PUT", detail.Method)
		}
		if detail.StatusCode != http.StatusPreconditionFailed {
			t.Errorf("detail.StatusCode = %d, want 412", detail.StatusCode)
		}
		if detail.Status != "412 Precondition Failed" {
			t.Errorf("detail.Status = %q, want %q", detail.Status, "412 Precondition Failed")
		}
		if len(detail.XMLConditions) != 1 || detail.XMLConditions[0] != "no-uid-conflict" {
			t.Errorf("detail.XMLConditions = %v, want [no-uid-conflict]", detail.XMLConditions)
		}

		baseErr := errors.New("412 Precondition Failed")
		wrapped := FormatDAVError(ctx, baseErr)
		if !errors.Is(wrapped, baseErr) {
			t.Errorf("expected FormatDAVError to preserve errors.Is unwrapping")
		}
		if !strings.Contains(wrapped.Error(), "(upstream: no-uid-conflict)") {
			t.Errorf("formatted error = %q, want substring %q", wrapped.Error(), "(upstream: no-uid-conflict)")
		}
		if again := FormatDAVError(ctx, wrapped); again.Error() != wrapped.Error() {
			t.Errorf("expected FormatDAVError not to duplicate upstream detail, got %q", again.Error())
		}
		if FormatDAVError(ctx, nil) != nil {
			t.Errorf("expected FormatDAVError(ctx, nil) == nil")
		}

		nestedCtx := WithDAVErrorRecorder(ctx)
		if _, hasNested := LastDAVError(nestedCtx); hasNested {
			t.Errorf("expected nested WithDAVErrorRecorder context to start fresh")
		}
		if _, stillHasParent := LastDAVError(ctx); !stillHasParent {
			t.Errorf("expected parent context error to remain intact")
		}

		ResetDAVError(ctx)
		if _, hasAfterReset := LastDAVError(ctx); hasAfterReset {
			t.Errorf("expected ResetDAVError to clear recorded error")
		}
	})

	t.Run("captures plain-text 400 Bad Request body and truncates long bodies cleanly", func(t *testing.T) {
		longBody := "  Invalid\n\tcalendar   payload: " + strings.Repeat("a", 9000) + "-END"

		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Status:     "400 Bad Request",
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
				Body:       io.NopCloser(strings.NewReader(longBody)),
				Request:    r,
			}, nil
		})

		client := NewDAVHTTPClientWithTransport("https://caldav.icloud.com", "alice@icloud.com", "app-pass", 5*time.Second, rt)
		ctx := WithDAVErrorRecorder(context.Background())
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, "https://caldav.icloud.com/cal/bad.ics", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}

		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("client.Do() error: %v", err)
		}
		gotBody, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read response body: %v", err)
		}
		_ = resp.Body.Close()

		if string(gotBody) != longBody {
			t.Errorf("downstream response body length = %d, want %d", len(gotBody), len(longBody))
		}

		detail, ok := LastDAVError(ctx)
		if !ok {
			t.Fatal("expected DAV error detail to be recorded")
		}
		if detail.StatusCode != http.StatusBadRequest {
			t.Errorf("detail.StatusCode = %d, want 400", detail.StatusCode)
		}
		if len(detail.XMLConditions) != 0 {
			t.Errorf("expected no XMLConditions for plain text, got %v", detail.XMLConditions)
		}
		if !strings.HasPrefix(detail.BodySnippet, "Invalid calendar payload: a") {
			t.Errorf("expected whitespace-collapsed BodySnippet prefix, got %q", detail.BodySnippet)
		}
		if gotRunes := utf8.RuneCountInString(detail.BodySnippet); gotRunes != 300 {
			t.Errorf("BodySnippet rune count = %d, want 300", gotRunes)
		}
		if !strings.HasSuffix(detail.BodySnippet, "...") {
			t.Errorf("expected truncated BodySnippet to end with ..., got %q", detail.BodySnippet[len(detail.BodySnippet)-10:])
		}

		baseErr := errors.New("400 Bad Request")
		wrapped := FormatDAVError(ctx, baseErr)
		if !errors.Is(wrapped, baseErr) {
			t.Errorf("expected FormatDAVError to preserve errors.Is unwrapping")
		}
		if !strings.Contains(wrapped.Error(), "(upstream: Invalid calendar payload: ") {
			t.Errorf("formatted error = %q, want upstream plain-text snippet", wrapped.Error())
		}
	})

	t.Run("works cleanly when no recorder is attached to context", func(t *testing.T) {
		bodyText := "upstream failure without recorder"
		origBody := &trackingReadCloser{Reader: strings.NewReader(bodyText)}

		rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Status:     "500 Internal Server Error",
				Header:     make(http.Header),
				Body:       origBody,
				Request:    r,
			}, nil
		})

		client := NewDAVHTTPClientWithTransport("https://caldav.icloud.com", "alice@icloud.com", "app-pass", 5*time.Second, rt)
		ctx := context.Background()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://caldav.icloud.com/cal/", nil)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}

		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("client.Do() error: %v", err)
		}
		gotBody, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read response body: %v", err)
		}
		_ = resp.Body.Close()

		if string(gotBody) != bodyText {
			t.Errorf("downstream response body = %q, want %q", string(gotBody), bodyText)
		}
		if !origBody.closed {
			t.Errorf("expected underlying response body to be closed")
		}
		if _, ok := LastDAVError(ctx); ok {
			t.Errorf("expected no recorded DAV error when no recorder is attached")
		}
		baseErr := errors.New("server error")
		if got := FormatDAVError(ctx, baseErr); got != baseErr {
			t.Errorf("expected FormatDAVError without recorder to return original error, got %v", got)
		}
	})
}
