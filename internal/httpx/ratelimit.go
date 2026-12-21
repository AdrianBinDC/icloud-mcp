package httpx

import (
	"encoding/json"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

type rateBucket struct {
	tokens float64
	last   time.Time
}

// RateLimiter is a per-key token bucket. It is in-memory only, consistent
// with the server's statelessness: a restart resets every bucket.
type RateLimiter struct {
	mu      sync.Mutex
	rps     float64
	burst   int
	buckets map[string]*rateBucket
	now     func() time.Time
}

// NewRateLimiter builds a limiter allowing rps tokens per second up to a
// burst of tokens. Non-positive rps or burst disables limiting.
func NewRateLimiter(rps float64, burst int) *RateLimiter {
	if rps <= 0 || burst <= 0 {
		return nil
	}
	return &RateLimiter{rps: rps, burst: burst, buckets: map[string]*rateBucket{}, now: time.Now}
}

// Allow reports whether key may make one request now, consuming a token.
// retryAfter is the minimum whole seconds until a token is available when
// Allow returns false.
func (l *RateLimiter) Allow(key string) (bool, int) {
	if l == nil {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) > 1024 {
			// Bound memory: drop buckets idle for over 10 minutes before
			// admitting a new key.
			for k, old := range l.buckets {
				if now.Sub(old.last) > 10*time.Minute {
					delete(l.buckets, k)
				}
			}
		}
		b = &rateBucket{tokens: float64(l.burst), last: now}
		l.buckets[key] = b
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = min(float64(l.burst), b.tokens+elapsed*l.rps)
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, max(1, int(math.Ceil((1-b.tokens)/l.rps)))
}

func clientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}

// RateLimitMiddleware throttles requests by client IP. Over-limit requests
// get 429 + Retry-After and a structured log line carrying only request_id,
// method, path, and status — never headers or bodies.
func RateLimitMiddleware(l *RateLimiter, logger *slog.Logger, next http.Handler) http.Handler {
	if l == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		allowed, retryAfter := l.Allow(clientIP(r))
		if !allowed {
			if logger != nil {
				logger.Warn("rate limit exceeded",
					"request_id", RequestIDFromContext(r.Context()),
					"method", r.Method,
					"path", r.URL.Path,
					"status", http.StatusTooManyRequests,
				)
			}
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "rate limit exceeded"})
			return
		}
		next.ServeHTTP(w, r)
	})
}
