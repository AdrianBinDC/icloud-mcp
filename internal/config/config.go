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
	DefaultHTTPAddr   = "127.0.0.1:8080"
	DefaultIMAPAddr   = "imap.mail.me.com:993"
	DefaultSMTPHost   = "smtp.mail.me.com"
	DefaultSMTPPort   = 587
	DefaultCalDAVURL  = "https://caldav.icloud.com"
	DefaultCardDAVURL = "https://contacts.icloud.com"
	DefaultOpTimeout  = 30 * time.Second
)

// Config holds runtime configuration for the iCloud MCP server.
type Config struct {
	Email       string
	AppPassword string
	FromEmail   string
	FromName    string

	HTTPAddr  string
	AuthToken string
	Stateless bool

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
		Email:       strings.TrimSpace(os.Getenv("ICLOUD_EMAIL")),
		AppPassword: strings.TrimSpace(os.Getenv("ICLOUD_APP_PASSWORD")),
		FromEmail:   strings.TrimSpace(os.Getenv("ICLOUD_FROM_EMAIL")),
		FromName:    strings.TrimSpace(os.Getenv("ICLOUD_FROM_NAME")),
		HTTPAddr:    envOrDefault("MCP_HTTP_ADDR", DefaultHTTPAddr),
		AuthToken:   strings.TrimSpace(os.Getenv("MCP_AUTH_TOKEN")),
		IMAPAddr:    envOrDefault("ICLOUD_IMAP_ADDR", DefaultIMAPAddr),
		SMTPHost:    envOrDefault("ICLOUD_SMTP_HOST", DefaultSMTPHost),
		SMTPPort:    DefaultSMTPPort,
		CalDAVURL:   envOrDefault("ICLOUD_CALDAV_URL", DefaultCalDAVURL),
		CardDAVURL:  envOrDefault("ICLOUD_CARDDAV_URL", DefaultCardDAVURL),
		OpTimeout:   DefaultOpTimeout,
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
	if cfg.Stateless, err = parseBoolEnv("MCP_STATELESS", false); err != nil {
		return Config{}, err
	}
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

// HealthcheckURL builds the local /healthz URL corresponding to MCP_HTTP_ADDR.
func HealthcheckURL(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		addr = DefaultHTTPAddr
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "http://127.0.0.1:8080/healthz"
	}
	host = strings.TrimSpace(strings.Trim(host, "[]"))
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return fmt.Sprintf("http://%s/healthz", net.JoinHostPort(host, port))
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
