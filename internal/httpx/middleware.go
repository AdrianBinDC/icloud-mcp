package httpx

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

type requestIDKey struct{}

// NewRequestID generates a compact, non-PII correlation ID for tracing logs across HTTP,
// MCP tool calls, and upstream CalDAV/CardDAV retries or errors.
func NewRequestID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "req-fallback"
	}
	return "req-" + hex.EncodeToString(b[:])
}

// WithRequestID attaches a correlation request ID to ctx.
func WithRequestID(ctx context.Context, id string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, requestIDKey{}, strings.TrimSpace(id))
}

// RequestIDFromContext returns the correlation request ID attached to ctx, or "".
func RequestIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if id, ok := ctx.Value(requestIDKey{}).(string); ok {
		return id
	}
	return ""
}

// BearerAuth wraps next and enforces Authorization: Bearer <token> when token is non-empty.
func BearerAuth(token string, next http.Handler) http.Handler {
	return BearerAuthWithLogger(token, nil, next)
}

// BearerAuthWithLogger enforces Bearer authentication and logs rejected attempts without
// disclosing any credentials or Authorization header values.
func BearerAuthWithLogger(token string, logger *slog.Logger, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	expected := []byte(token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimSpace(r.Header.Get("Authorization"))
		if auth == "" {
			logAuthFailure(logger, r, "missing_header")
			writeUnauthorized(w)
			return
		}
		parts := strings.SplitN(auth, " ", 2)
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
			logAuthFailure(logger, r, "invalid_scheme")
			writeUnauthorized(w)
			return
		}
		provided := []byte(strings.TrimSpace(parts[1]))
		if subtle.ConstantTimeCompare(provided, expected) != 1 {
			logAuthFailure(logger, r, "invalid_token")
			writeUnauthorized(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func logAuthFailure(logger *slog.Logger, r *http.Request, reason string) {
	if logger == nil {
		return
	}
	logger.Warn("mcp auth rejected",
		"method", r.Method,
		"path", r.URL.Path,
		"remote_addr", r.RemoteAddr,
		"reason", reason,
	)
}

func writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
}

type statusRecorder struct {
	http.ResponseWriter
	status       int
	bytesWritten int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Write(p []byte) (int, error) {
	n, err := sr.ResponseWriter.Write(p)
	sr.bytesWritten += n
	return n, err
}

func (sr *statusRecorder) Flush() {
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (sr *statusRecorder) Unwrap() http.ResponseWriter {
	return sr.ResponseWriter
}

// OriginGuard validates the Origin header on unsafe (non-GET/HEAD/OPTIONS)
// requests: a present Origin whose host does not match the request Host is
// rejected with 403. Requests with no Origin (non-browser clients) and
// same-origin requests pass through. This is the stdlib
// CrossOriginProtection the go-sdk recommends wrapping the Streamable HTTP
// handler with instead of its deprecated CrossOriginProtection option.
func OriginGuard(next http.Handler) http.Handler {
	return http.NewCrossOriginProtection().Handler(next)
}

// RequestLogger logs basic request metadata and response byte count without logging sensitive headers or bodies.
func RequestLogger(logger *slog.Logger, next http.Handler) http.Handler {
	if logger == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		reqID := RequestIDFromContext(r.Context())
		if reqID == "" {
			reqID = NewRequestID()
			r = r.WithContext(WithRequestID(r.Context(), reqID))
		}
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		logger.Info("http request",
			"request_id", reqID,
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"response_bytes", rec.bytesWritten,
			"duration_ms", time.Since(start).Milliseconds(),
			"remote_addr", r.RemoteAddr,
		)
	})
}

// HealthzHandler returns a JSON health check handler.
func HealthzHandler(version string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"status":  "ok",
			"version": version,
		})
	}
}
