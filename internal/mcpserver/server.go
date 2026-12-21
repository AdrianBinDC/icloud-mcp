package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/AdrianBinDC/icloud-mcp/internal/calendar"
	"github.com/AdrianBinDC/icloud-mcp/internal/config"
	"github.com/AdrianBinDC/icloud-mcp/internal/contacts"
	"github.com/AdrianBinDC/icloud-mcp/internal/httpx"
	"github.com/AdrianBinDC/icloud-mcp/internal/mail"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	ServerName = "icloud-mcp"

	// largeResponseWarnBytes triggers a warning log (~8k tokens) so context-heavy
	// responses are immediately visible in server logs.
	largeResponseWarnBytes = 32 * 1024
)

// ServerVersion is the reported MCP server and /healthz version. It is a var (not const)
// so release builds can optionally override it via -ldflags "-X .../mcpserver.ServerVersion=...".
var ServerVersion = "0.3.0" // x-release-please-version

var (
	errReadOnlyBlocked     = errors.New("operation blocked: ICLOUD_READ_ONLY is enabled")
	errSendDisabledBlocked = errors.New("operation blocked: ICLOUD_DISABLE_SEND is enabled")
)

// Deps bundles dependencies required to construct the MCP server and HTTP handler.
type Deps struct {
	Config   config.Config
	Mail     *mail.Service
	Calendar *calendar.Service
	Contacts *contacts.Service
	Logger   *slog.Logger
}

// toolMeta collects strictly non-PII operational attributes for structured tool call logs.
type toolMeta struct {
	attrs []slog.Attr
}

func (m *toolMeta) Add(attr slog.Attr) {
	m.attrs = append(m.attrs, attr)
}

// NewServer constructs an *mcp.Server with all 26 iCloud tools registered.
func NewServer(deps Deps) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    ServerName,
		Version: ServerVersion,
	}, &mcp.ServerOptions{
		Instructions: "Apple iCloud Mail (11 tools), Calendar (9 tools), and Contacts (6 tools) over Streamable HTTP. " +
			"Mutating tools are blocked server-side when ICLOUD_READ_ONLY is enabled; sends (mail_send_message and mailto: unsubscribe) are additionally blocked when ICLOUD_DISABLE_SEND is enabled. " +
			"Prefer dry_run previews for destructive operations. This server exposes tools only: no resources, prompts, or extensions.",
		// Explicit tools-only capabilities: the tool set is static, so
		// listChanged is false, and no deprecated logging capability is
		// advertised (the nil-options SDK default advertises logging: {}).
		Capabilities: &mcp.ServerCapabilities{
			Tools: &mcp.ToolCapabilities{ListChanged: false},
		},
		// Pin every SDK protocol version explicitly (dual-era) so a future
		// SDK default change cannot silently drop a version.
		SupportedProtocolVersions: mcp.SupportedProtocolVersions(),
		// SetCacheable is only consulted for server/discover and the list
		// methods (this server registers no prompts/resources, so the only
		// cacheable results are discover and tools/list). The tool list is
		// identical for every caller (single shared token, no per-user
		// filtering), so the hints are public.
		SetCacheable: func(_ context.Context, _ mcp.Request, c *mcp.Cacheable) {
			c.TTLMs = 300_000
			c.CacheScope = "public"
		},
	})

	registerMailTools(srv, deps)
	registerCalendarTools(srv, deps)
	registerContactsTools(srv, deps)

	return srv
}

// NewHTTPHandler constructs the HTTP mux exposing unauthenticated GET /healthz
// and Streamable HTTP /mcp wrapped in Bearer auth and safe request logging.
func NewHTTPHandler(deps Deps) http.Handler {
	srv := NewServer(deps)

	streamable := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server {
			return srv
		},
		// Stateless-only: 2026-07-28 is stateless and the SDK rejects modern
		// requests on a stateful server. EventStore stays nil and
		// JSONResponse unset (SSE responses allowed).
		&mcp.StreamableHTTPOptions{
			Stateless:                    true,
			PropagateRequestCancellation: true,
			Logger:                       deps.Logger,
		},
	)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", httpx.HealthzHandler(ServerVersion))
	// OriginGuard is outermost: a present-but-invalid Origin gets 403 before
	// auth runs (missing/same-origin Origins proceed to Bearer auth).
	// Rate limiting wraps /mcp only (never /healthz). Hand-built Config
	// values with zero rate-limit fields get the config defaults.
	rps, burst := deps.Config.RateLimitRPS, deps.Config.RateLimitBurst
	if rps <= 0 {
		rps = config.DefaultRateLimitRPS
	}
	if burst <= 0 {
		burst = config.DefaultRateLimitBurst
	}
	mux.Handle("/mcp", httpx.OriginGuard(httpx.RequestLogger(
		deps.Logger,
		httpx.RateLimitMiddleware(httpx.NewRateLimiter(rps, burst), deps.Logger,
			httpx.BearerAuthWithLogger(deps.Config.AuthToken, deps.Logger, streamable)),
	)))

	return mux
}

// addLoggedTool registers fn as a typed tool: the SDK infers an outputSchema
// from Out and populates structuredContent, while the JSON TextContent
// mirror below is preserved for clients that ignore structured output.
// Handlers returning (any, error) get Out=any and no outputSchema; every
// family converts to a concrete Out in the structured-output PRs.
func addLoggedTool[In, Out any](
	srv *mcp.Server,
	deps Deps,
	tool *mcp.Tool,
	fn func(ctx context.Context, args In, meta *toolMeta) (Out, error),
) {
	mcp.AddTool(srv, tool, func(ctx context.Context, _ *mcp.CallToolRequest, args In) (*mcp.CallToolResult, Out, error) {
		start := time.Now()
		meta := &toolMeta{}
		// Always mint a fresh per-tool-call request_id (never reuse an
		// initialize/request-scoped ID from the SDK session).
		reqID := httpx.NewRequestID()
		ctx = httpx.WithRequestID(ctx, reqID)

		out, err := fn(ctx, args, meta)
		durationMs := time.Since(start).Milliseconds()
		var zero Out

		if err != nil {
			outcome := "error"
			if errors.Is(err, errReadOnlyBlocked) || errors.Is(err, errSendDisabledBlocked) {
				outcome = "blocked"
			}
			logToolCall(deps.Logger, slog.LevelWarn, reqID, tool.Name, outcome, durationMs, 0, err, meta.attrs)
			return nil, zero, err
		}

		data, marshalErr := json.Marshal(out)
		if marshalErr != nil {
			logToolCall(deps.Logger, slog.LevelError, reqID, tool.Name, "error", durationMs, 0, marshalErr, meta.attrs)
			return nil, zero, fmt.Errorf("marshal tool result: %w", marshalErr)
		}

		logToolCall(deps.Logger, slog.LevelInfo, reqID, tool.Name, "ok", durationMs, len(data), nil, meta.attrs)
		if len(data) >= largeResponseWarnBytes && deps.Logger != nil {
			deps.Logger.Warn("large mcp tool response",
				"request_id", reqID,
				"tool", tool.Name,
				"response_bytes", len(data),
				"approx_tokens", len(data)/4,
			)
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: string(data)}},
		}, out, nil
	})
}

func logToolCall(
	logger *slog.Logger,
	level slog.Level,
	requestID string,
	toolName string,
	outcome string,
	durationMs int64,
	responseBytes int,
	err error,
	extra []slog.Attr,
) {
	if logger == nil {
		return
	}
	attrs := make([]slog.Attr, 0, 7+len(extra))
	attrs = append(attrs,
		slog.String("request_id", requestID),
		slog.String("tool", toolName),
		slog.String("outcome", outcome),
		slog.Int64("duration_ms", durationMs),
		slog.Int("response_bytes", responseBytes),
		slog.Int("approx_tokens", responseBytes/4),
	)
	if err != nil {
		attrs = append(attrs, slog.String("error", err.Error()))
	}
	attrs = append(attrs, extra...)
	logger.LogAttrs(context.Background(), level, "mcp tool call", attrs...)
}

func withOpTimeout(ctx context.Context, cfg config.Config) (context.Context, context.CancelFunc) {
	timeout := cfg.OpTimeout
	if timeout <= 0 {
		timeout = config.DefaultOpTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

func checkWritable(cfg config.Config) error {
	if cfg.ReadOnly {
		return errReadOnlyBlocked
	}
	return nil
}

func checkSendAllowed(cfg config.Config) error {
	if cfg.ReadOnly {
		return errReadOnlyBlocked
	}
	if cfg.DisableSend {
		return errSendDisabledBlocked
	}
	return nil
}
