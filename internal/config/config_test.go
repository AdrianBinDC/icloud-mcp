package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func clearConfigEnv(t *testing.T) {
	t.Helper()
	keys := []string{
		"ICLOUD_EMAIL",
		"ICLOUD_APP_PASSWORD",
		"ICLOUD_FROM_EMAIL",
		"ICLOUD_FROM_NAME",
		"MCP_PORT",
		"MCP_BIND_HOST",
		"MCP_HTTP_ADDR",
		"MCP_AUTH_TOKEN",
		"MCP_LOG_LEVEL",
		"MCP_LOG_FORMAT",
		"MCP_RATE_LIMIT_RPS",
		"MCP_RATE_LIMIT_BURST",
		"ICLOUD_READ_ONLY",
		"ICLOUD_DISABLE_SEND",
		"ICLOUD_IMAP_ADDR",
		"ICLOUD_SMTP_HOST",
		"ICLOUD_SMTP_PORT",
		"ICLOUD_CALDAV_URL",
		"ICLOUD_CARDDAV_URL",
		"ICLOUD_OP_TIMEOUT",
	}
	for _, k := range keys {
		t.Setenv(k, "")
	}
}

func TestLoadFromEnvDefaults(t *testing.T) {
	clearConfigEnv(t)
	t.Setenv("ICLOUD_EMAIL", "alice@icloud.com")
	t.Setenv("ICLOUD_APP_PASSWORD", "abcd-efgh-ijkl-mnop")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() unexpected error: %v", err)
	}

	if cfg.Email != "alice@icloud.com" {
		t.Errorf("Email = %q, want alice@icloud.com", cfg.Email)
	}
	if cfg.FromEmail != "alice@icloud.com" {
		t.Errorf("FromEmail = %q, want alice@icloud.com", cfg.FromEmail)
	}
	if cfg.HTTPAddr != DefaultHTTPAddr {
		t.Errorf("HTTPAddr = %q, want %q", cfg.HTTPAddr, DefaultHTTPAddr)
	}
	if cfg.IMAPAddr != DefaultIMAPAddr {
		t.Errorf("IMAPAddr = %q, want %q", cfg.IMAPAddr, DefaultIMAPAddr)
	}
	if cfg.SMTPHost != DefaultSMTPHost || cfg.SMTPPort != DefaultSMTPPort {
		t.Errorf("SMTP = %s:%d, want %s:%d", cfg.SMTPHost, cfg.SMTPPort, DefaultSMTPHost, DefaultSMTPPort)
	}
	if cfg.CalDAVURL != DefaultCalDAVURL || cfg.CardDAVURL != DefaultCardDAVURL {
		t.Errorf("DAV URLs = %q, %q", cfg.CalDAVURL, cfg.CardDAVURL)
	}
	if cfg.OpTimeout != DefaultOpTimeout {
		t.Errorf("OpTimeout = %v, want %v", cfg.OpTimeout, DefaultOpTimeout)
	}
	if cfg.ReadOnly || cfg.DisableSend {
		t.Errorf("expected safety flags false by default, got readOnly=%v disableSend=%v",
			cfg.ReadOnly, cfg.DisableSend)
	}
	if cfg.RateLimitRPS != DefaultRateLimitRPS || cfg.RateLimitBurst != DefaultRateLimitBurst {
		t.Errorf("rate limit defaults = %v/%d, want %v/%d",
			cfg.RateLimitRPS, cfg.RateLimitBurst, DefaultRateLimitRPS, DefaultRateLimitBurst)
	}
}

func TestLoadFromEnvValidation(t *testing.T) {
	t.Run("missing email", func(t *testing.T) {
		clearConfigEnv(t)
		t.Setenv("ICLOUD_APP_PASSWORD", "secret")
		if _, err := LoadFromEnv(); err == nil {
			t.Fatal("expected error for missing ICLOUD_EMAIL")
		}
	})

	t.Run("missing password", func(t *testing.T) {
		clearConfigEnv(t)
		t.Setenv("ICLOUD_EMAIL", "alice@icloud.com")
		if _, err := LoadFromEnv(); err == nil {
			t.Fatal("expected error for missing ICLOUD_APP_PASSWORD")
		}
	})

	t.Run("invalid bool", func(t *testing.T) {
		clearConfigEnv(t)
		t.Setenv("ICLOUD_EMAIL", "alice@icloud.com")
		t.Setenv("ICLOUD_APP_PASSWORD", "secret")
		t.Setenv("ICLOUD_READ_ONLY", "notabool")
		if _, err := LoadFromEnv(); err == nil {
			t.Fatal("expected error for invalid ICLOUD_READ_ONLY")
		}
	})

	t.Run("invalid smtp port", func(t *testing.T) {
		clearConfigEnv(t)
		t.Setenv("ICLOUD_EMAIL", "alice@icloud.com")
		t.Setenv("ICLOUD_APP_PASSWORD", "secret")
		t.Setenv("ICLOUD_SMTP_PORT", "70000")
		if _, err := LoadFromEnv(); err == nil {
			t.Fatal("expected error for invalid ICLOUD_SMTP_PORT")
		}
	})

	t.Run("invalid timeout", func(t *testing.T) {
		clearConfigEnv(t)
		t.Setenv("ICLOUD_EMAIL", "alice@icloud.com")
		t.Setenv("ICLOUD_APP_PASSWORD", "secret")
		t.Setenv("ICLOUD_OP_TIMEOUT", "-5s")
		if _, err := LoadFromEnv(); err == nil {
			t.Fatal("expected error for negative ICLOUD_OP_TIMEOUT")
		}
	})

	t.Run("invalid caldav url", func(t *testing.T) {
		clearConfigEnv(t)
		t.Setenv("ICLOUD_EMAIL", "alice@icloud.com")
		t.Setenv("ICLOUD_APP_PASSWORD", "secret")
		t.Setenv("ICLOUD_CALDAV_URL", "ftp://invalid")
		if _, err := LoadFromEnv(); err == nil {
			t.Fatal("expected error for invalid ICLOUD_CALDAV_URL")
		}
	})
}

func TestLoadWithEnvFilesDoesNotOverrideOSEnv(t *testing.T) {
	clearConfigEnv(t)
	// Ensure keys are actually unset (not just empty string) for godotenv.Load semantics.
	for _, k := range []string{"ICLOUD_EMAIL", "ICLOUD_APP_PASSWORD", "ICLOUD_READ_ONLY", "ICLOUD_DISABLE_SEND", "ICLOUD_OP_TIMEOUT"} {
		_ = os.Unsetenv(k)
	}
	t.Setenv("ICLOUD_EMAIL", "override@icloud.com")

	envFile := filepath.Join(t.TempDir(), ".env")
	content := "ICLOUD_EMAIL=file@icloud.com\nICLOUD_APP_PASSWORD=file-pass\nICLOUD_READ_ONLY=true\nICLOUD_DISABLE_SEND=true\nICLOUD_OP_TIMEOUT=45s\n"
	if err := os.WriteFile(envFile, []byte(content), 0o600); err != nil {
		t.Fatalf("write temp env file: %v", err)
	}

	cfg, err := LoadWithEnvFiles(envFile)
	if err != nil {
		t.Fatalf("LoadWithEnvFiles() unexpected error: %v", err)
	}

	if cfg.Email != "override@icloud.com" {
		t.Errorf("Email = %q, want override@icloud.com (OS env must take precedence)", cfg.Email)
	}
	if cfg.AppPassword != "file-pass" {
		t.Errorf("AppPassword = %q, want file-pass", cfg.AppPassword)
	}
	if !cfg.ReadOnly || !cfg.DisableSend {
		t.Errorf("expected ReadOnly=true and DisableSend=true, got %v, %v", cfg.ReadOnly, cfg.DisableSend)
	}
	if cfg.OpTimeout != 45*time.Second {
		t.Errorf("OpTimeout = %v, want 45s", cfg.OpTimeout)
	}
}

func TestIsLoopbackAddrAndHealthcheckURL(t *testing.T) {
	loopbackCases := map[string]bool{
		"127.0.0.1:8080": true,
		"localhost:8080": true,
		"[::1]:8080":     true,
		":8080":          false,
		"0.0.0.0:8080":   false,
		"192.168.1.5:80": false,
	}
	for addr, want := range loopbackCases {
		if got := IsLoopbackAddr(addr); got != want {
			t.Errorf("IsLoopbackAddr(%q) = %v, want %v", addr, got, want)
		}
	}

	urlCases := map[string]string{
		"":               "http://127.0.0.1:18420/healthz",
		":8080":          "http://127.0.0.1:8080/healthz",
		"0.0.0.0:9090":   "http://127.0.0.1:9090/healthz",
		"[::]:8081":      "http://127.0.0.1:8081/healthz",
		"127.0.0.1:8888": "http://127.0.0.1:8888/healthz",
	}
	for addr, want := range urlCases {
		if got := HealthcheckURL(addr); got != want {
			t.Errorf("HealthcheckURL(%q) = %q, want %q", addr, got, want)
		}
	}
}

func TestMCPPortSingleSourceOfTruth(t *testing.T) {
	t.Run("MCP_PORT overrides legacy MCP_HTTP_ADDR and pairs with MCP_BIND_HOST", func(t *testing.T) {
		clearConfigEnv(t)
		t.Setenv("ICLOUD_EMAIL", "alice@icloud.com")
		t.Setenv("ICLOUD_APP_PASSWORD", "secret")
		t.Setenv("MCP_HTTP_ADDR", "127.0.0.1:8080")
		t.Setenv("MCP_BIND_HOST", "0.0.0.0")
		t.Setenv("MCP_PORT", "19420")

		cfg, err := LoadFromEnv()
		if err != nil {
			t.Fatalf("LoadFromEnv() error: %v", err)
		}
		if cfg.Port != 19420 {
			t.Errorf("Port = %d, want 19420", cfg.Port)
		}
		if cfg.HTTPAddr != "0.0.0.0:19420" {
			t.Errorf("HTTPAddr = %q, want 0.0.0.0:19420", cfg.HTTPAddr)
		}
		if got := HealthcheckURL(HealthcheckAddrFromEnv()); got != "http://127.0.0.1:19420/healthz" {
			t.Errorf("HealthcheckURL = %q, want http://127.0.0.1:19420/healthz", got)
		}
	})

	t.Run("MCP_BIND_HOST with default MCP_PORT ignores legacy MCP_HTTP_ADDR in Docker", func(t *testing.T) {
		clearConfigEnv(t)
		t.Setenv("ICLOUD_EMAIL", "alice@icloud.com")
		t.Setenv("ICLOUD_APP_PASSWORD", "secret")
		t.Setenv("MCP_HTTP_ADDR", "127.0.0.1:8080")
		t.Setenv("MCP_BIND_HOST", "0.0.0.0")

		cfg, err := LoadFromEnv()
		if err != nil {
			t.Fatalf("LoadFromEnv() error: %v", err)
		}
		if cfg.HTTPAddr != "0.0.0.0:18420" {
			t.Errorf("HTTPAddr = %q, want 0.0.0.0:18420", cfg.HTTPAddr)
		}
		if got := HealthcheckURL(HealthcheckAddrFromEnv()); got != "http://127.0.0.1:18420/healthz" {
			t.Errorf("HealthcheckURL = %q, want http://127.0.0.1:18420/healthz", got)
		}
	})

	t.Run("invalid MCP_PORT rejected", func(t *testing.T) {
		clearConfigEnv(t)
		t.Setenv("ICLOUD_EMAIL", "alice@icloud.com")
		t.Setenv("ICLOUD_APP_PASSWORD", "secret")
		t.Setenv("MCP_PORT", "99999")
		if _, err := LoadFromEnv(); err == nil {
			t.Fatal("expected error for invalid MCP_PORT")
		}
	})

	t.Run("rate limit env parsing", func(t *testing.T) {
		clearConfigEnv(t)
		t.Setenv("ICLOUD_EMAIL", "alice@icloud.com")
		t.Setenv("ICLOUD_APP_PASSWORD", "secret")
		t.Setenv("MCP_RATE_LIMIT_RPS", "5.5")
		t.Setenv("MCP_RATE_LIMIT_BURST", "10")
		cfg, err := LoadFromEnv()
		if err != nil {
			t.Fatalf("LoadFromEnv() error: %v", err)
		}
		if cfg.RateLimitRPS != 5.5 || cfg.RateLimitBurst != 10 {
			t.Errorf("rate limit = %v/%d, want 5.5/10", cfg.RateLimitRPS, cfg.RateLimitBurst)
		}
		for _, kv := range [][2]string{{"MCP_RATE_LIMIT_RPS", "0"}, {"MCP_RATE_LIMIT_RPS", "fast"}, {"MCP_RATE_LIMIT_BURST", "-1"}, {"MCP_RATE_LIMIT_BURST", "1.5"}} {
			t.Setenv(kv[0], kv[1])
			if _, err := LoadFromEnv(); err == nil {
				t.Errorf("expected error for %s=%q", kv[0], kv[1])
			}
			t.Setenv(kv[0], "")
		}
	})

	t.Run("legacy MCP_STATELESS is ignored (stateless-only)", func(t *testing.T) {
		clearConfigEnv(t)
		t.Setenv("ICLOUD_EMAIL", "alice@icloud.com")
		t.Setenv("ICLOUD_APP_PASSWORD", "secret")
		// Even a stateful request (or garbage) must not fail config load:
		// the server is always stateless.
		for _, v := range []string{"false", "not-a-bool"} {
			t.Setenv("MCP_STATELESS", v)
			if _, err := LoadFromEnv(); err != nil {
				t.Fatalf("LoadFromEnv() with MCP_STATELESS=%q: unexpected error: %v", v, err)
			}
		}
	})

	t.Run("MCP_LOG_LEVEL and MCP_LOG_FORMAT defaults and validation", func(t *testing.T) {
		clearConfigEnv(t)
		t.Setenv("ICLOUD_EMAIL", "alice@icloud.com")
		t.Setenv("ICLOUD_APP_PASSWORD", "secret")
		cfg, err := LoadFromEnv()
		if err != nil {
			t.Fatalf("LoadFromEnv() error: %v", err)
		}
		if cfg.LogLevel != "info" || cfg.LogFormat != "text" {
			t.Errorf("got log (%q, %q), want (info, text)", cfg.LogLevel, cfg.LogFormat)
		}

		t.Setenv("MCP_LOG_LEVEL", "DEBUG")
		t.Setenv("MCP_LOG_FORMAT", "JSON")
		cfg, err = LoadFromEnv()
		if err != nil {
			t.Fatalf("LoadFromEnv() debug/json error: %v", err)
		}
		if cfg.LogLevel != "debug" || cfg.LogFormat != "json" {
			t.Errorf("got log (%q, %q), want (debug, json)", cfg.LogLevel, cfg.LogFormat)
		}

		t.Setenv("MCP_LOG_LEVEL", "verbose")
		if _, err := LoadFromEnv(); err == nil {
			t.Fatal("expected error for invalid MCP_LOG_LEVEL")
		}
		t.Setenv("MCP_LOG_LEVEL", "info")
		t.Setenv("MCP_LOG_FORMAT", "yaml")
		if _, err := LoadFromEnv(); err == nil {
			t.Fatal("expected error for invalid MCP_LOG_FORMAT")
		}
	})
}
