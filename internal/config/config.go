package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

const (
	DefaultBindHost   = "127.0.0.1"
	DefaultPort       = 18420
	DefaultHTTPAddr   = "127.0.0.1:18420"
	DefaultLogLevel   = "info"
	DefaultLogFormat  = "text"
	DefaultIMAPAddr   = "imap.mail.me.com:993"
	DefaultSMTPHost   = "smtp.mail.me.com"
	DefaultSMTPPort   = 587
	DefaultCalDAVURL  = "https://caldav.icloud.com"
	DefaultCardDAVURL = "https://contacts.icloud.com"
	DefaultOpTimeout  = 30 * time.Second
	// Per-client-IP token bucket for /mcp. Burst is large enough that
	// ordinary client bursts are never throttled.
	DefaultRateLimitRPS   = 20.0
	DefaultRateLimitBurst = 100
)

// Config holds runtime configuration for the iCloud MCP server.
type Config struct {
	Email       string
	AppPassword string
	FromEmail   string
	FromName    string

	BindHost  string
	Port      int
	HTTPAddr  string
	AuthToken string
	LogLevel  string
	LogFormat string

	RateLimitRPS   float64
	RateLimitBurst int

	ReadOnly    bool
	DisableSend bool

	IMAPAddr   string
	SMTPHost   string
	SMTPPort   int
	CalDAVURL  string
	CardDAVURL string
	OpTimeout  time.Duration
}

// Load loads configuration from an optional local .env file (without overriding
// already-set environment variables) and then parses and validates process env vars.
func Load() (Config, error) {
	return LoadWithEnvFiles(".env")
}

// LoadWithEnvFiles loads the specified env files if present (ignoring missing files
// and never overriding existing OS env vars), then parses and validates configuration.
func LoadWithEnvFiles(files ...string) (Config, error) {
	for _, f := range files {
		if _, err := os.Stat(f); err == nil {
			if err := godotenv.Load(f); err != nil {
				return Config{}, fmt.Errorf("load env file %q: %w", f, err)
			}
		}
	}
	return LoadFromEnv()
}

// LoadFromEnv parses and validates configuration strictly from current process environment variables.
func LoadFromEnv() (Config, error) {
	cfg := Config{
		Email:          strings.TrimSpace(os.Getenv("ICLOUD_EMAIL")),
		AppPassword:    strings.TrimSpace(os.Getenv("ICLOUD_APP_PASSWORD")),
		FromEmail:      strings.TrimSpace(os.Getenv("ICLOUD_FROM_EMAIL")),
		FromName:       strings.TrimSpace(os.Getenv("ICLOUD_FROM_NAME")),
		BindHost:       envOrDefault("MCP_BIND_HOST", DefaultBindHost),
		Port:           DefaultPort,
		AuthToken:      strings.TrimSpace(os.Getenv("MCP_AUTH_TOKEN")),
		LogLevel:       strings.ToLower(envOrDefault("MCP_LOG_LEVEL", DefaultLogLevel)),
		LogFormat:      strings.ToLower(envOrDefault("MCP_LOG_FORMAT", DefaultLogFormat)),
		IMAPAddr:       envOrDefault("ICLOUD_IMAP_ADDR", DefaultIMAPAddr),
		SMTPHost:       envOrDefault("ICLOUD_SMTP_HOST", DefaultSMTPHost),
		SMTPPort:       DefaultSMTPPort,
		CalDAVURL:      envOrDefault("ICLOUD_CALDAV_URL", DefaultCalDAVURL),
		CardDAVURL:     envOrDefault("ICLOUD_CARDDAV_URL", DefaultCardDAVURL),
		OpTimeout:      DefaultOpTimeout,
		RateLimitRPS:   DefaultRateLimitRPS,
		RateLimitBurst: DefaultRateLimitBurst,
	}

	rawMCPPort := strings.TrimSpace(os.Getenv("MCP_PORT"))
	rawBindHost := strings.TrimSpace(os.Getenv("MCP_BIND_HOST"))
	rawHTTPAddr := strings.TrimSpace(os.Getenv("MCP_HTTP_ADDR"))

	if rawMCPPort != "" {
		port, err := strconv.Atoi(rawMCPPort)
		if err != nil || port < 1 || port > 65535 {
			return Config{}, fmt.Errorf("invalid MCP_PORT %q: must be 1-65535", rawMCPPort)
		}
		cfg.Port = port
	}

	if rawMCPPort == "" && rawBindHost == "" && rawHTTPAddr != "" {
		cfg.HTTPAddr = rawHTTPAddr
		if h, p, err := net.SplitHostPort(rawHTTPAddr); err == nil {
			if h != "" {
				cfg.BindHost = strings.Trim(h, "[]")
			}
			if parsedPort, perr := strconv.Atoi(p); perr == nil && parsedPort >= 1 && parsedPort <= 65535 {
				cfg.Port = parsedPort
			}
		}
	} else {
		cfg.HTTPAddr = net.JoinHostPort(cfg.BindHost, strconv.Itoa(cfg.Port))
	}

	if cfg.Email == "" {
		return Config{}, fmt.Errorf("ICLOUD_EMAIL is required")
	}
	if cfg.AppPassword == "" {
		return Config{}, fmt.Errorf("ICLOUD_APP_PASSWORD is required")
	}
	if cfg.FromEmail == "" {
		cfg.FromEmail = cfg.Email
	}

	var err error
	// Stateless-only: the 2026-07-28 protocol is stateless, so there is no
	// MCP_STATELESS option. A legacy MCP_STATELESS value in the environment
	// is ignored (never parsed) — the server always runs stateless.
	if cfg.ReadOnly, err = parseBoolEnv("ICLOUD_READ_ONLY", false); err != nil {
		return Config{}, err
	}
	if cfg.DisableSend, err = parseBoolEnv("ICLOUD_DISABLE_SEND", false); err != nil {
		return Config{}, err
	}

	if rawPort := strings.TrimSpace(os.Getenv("ICLOUD_SMTP_PORT")); rawPort != "" {
		port, err := strconv.Atoi(rawPort)
		if err != nil || port < 1 || port > 65535 {
			return Config{}, fmt.Errorf("invalid ICLOUD_SMTP_PORT %q: must be 1-65535", rawPort)
		}
		cfg.SMTPPort = port
	}

	if rawRPS := strings.TrimSpace(os.Getenv("MCP_RATE_LIMIT_RPS")); rawRPS != "" {
		rps, err := strconv.ParseFloat(rawRPS, 64)
		if err != nil || rps <= 0 {
			return Config{}, fmt.Errorf("invalid MCP_RATE_LIMIT_RPS %q: must be a positive number", rawRPS)
		}
		cfg.RateLimitRPS = rps
	}
	if rawBurst := strings.TrimSpace(os.Getenv("MCP_RATE_LIMIT_BURST")); rawBurst != "" {
		burst, err := strconv.Atoi(rawBurst)
		if err != nil || burst <= 0 {
			return Config{}, fmt.Errorf("invalid MCP_RATE_LIMIT_BURST %q: must be a positive integer", rawBurst)
		}
		cfg.RateLimitBurst = burst
	}

	if rawTimeout := strings.TrimSpace(os.Getenv("ICLOUD_OP_TIMEOUT")); rawTimeout != "" {
		d, err := time.ParseDuration(rawTimeout)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("invalid ICLOUD_OP_TIMEOUT %q: must be a positive duration", rawTimeout)
		}
		cfg.OpTimeout = d
	}

	if err := validateHTTPURL("ICLOUD_CALDAV_URL", cfg.CalDAVURL); err != nil {
		return Config{}, err
	}
	if err := validateHTTPURL("ICLOUD_CARDDAV_URL", cfg.CardDAVURL); err != nil {
		return Config{}, err
	}
	switch cfg.LogLevel {
	case "debug", "info", "warn", "error":
	default:
		return Config{}, fmt.Errorf("invalid MCP_LOG_LEVEL %q: must be debug, info, warn, or error", cfg.LogLevel)
	}
	switch cfg.LogFormat {
	case "text", "json":
	default:
		return Config{}, fmt.Errorf("invalid MCP_LOG_FORMAT %q: must be text or json", cfg.LogFormat)
	}

	return cfg, nil
}

// IsLoopbackAddr reports whether addr binds strictly to a loopback interface.
func IsLoopbackAddr(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	host = strings.TrimSpace(strings.Trim(host, "[]"))
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// HealthcheckURL builds the local /healthz URL corresponding to addr.
func HealthcheckURL(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		addr = DefaultHTTPAddr
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Sprintf("http://127.0.0.1:%d/healthz", DefaultPort)
	}
	host = strings.TrimSpace(strings.Trim(host, "[]"))
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return fmt.Sprintf("http://%s/healthz", net.JoinHostPort(host, port))
}

// HealthcheckAddrFromEnv resolves the local listen address for --healthcheck using
// MCP_PORT (the single source of truth), falling back to legacy MCP_HTTP_ADDR or DefaultHTTPAddr.
func HealthcheckAddrFromEnv() string {
	rawPort := strings.TrimSpace(os.Getenv("MCP_PORT"))
	rawBind := strings.TrimSpace(os.Getenv("MCP_BIND_HOST"))
	rawAddr := strings.TrimSpace(os.Getenv("MCP_HTTP_ADDR"))

	if rawPort != "" {
		return net.JoinHostPort("127.0.0.1", rawPort)
	}
	if rawBind == "" && rawAddr != "" {
		return rawAddr
	}
	return DefaultHTTPAddr
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func parseBoolEnv(key string, fallback bool) (bool, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("invalid %s %q: %w", key, raw, err)
	}
	return b, nil
}

func validateHTTPURL(name, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("invalid %s %q: must be a valid http(s) URL", name, raw)
	}
	return nil
}
