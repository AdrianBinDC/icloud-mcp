package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/AdrianBinDC/icloud-mcp/internal/calendar"
	"github.com/AdrianBinDC/icloud-mcp/internal/config"
	"github.com/AdrianBinDC/icloud-mcp/internal/contacts"
	"github.com/AdrianBinDC/icloud-mcp/internal/httpx"
	"github.com/AdrianBinDC/icloud-mcp/internal/mail"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	ServerName    = "icloud-mcp"
	ServerVersion = "0.1.0"
)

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

// NewServer constructs an *mcp.Server with all 21 iCloud tools registered.
func NewServer(deps Deps) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    ServerName,
		Version: ServerVersion,
	}, nil)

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
		&mcp.StreamableHTTPOptions{
			Stateless: deps.Config.Stateless,
			Logger:    deps.Logger,
		},
	)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", httpx.HealthzHandler(ServerVersion))
	mux.Handle("/mcp", httpx.RequestLogger(deps.Logger, httpx.BearerAuth(deps.Config.AuthToken, streamable)))

	return mux
}

func withOpTimeout(ctx context.Context, cfg config.Config) (context.Context, context.CancelFunc) {
	timeout := cfg.OpTimeout
	if timeout <= 0 {
		timeout = config.DefaultOpTimeout
	}
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return context.WithTimeout(ctx, timeout)
	}
	return context.WithTimeout(ctx, timeout)
}

func jsonResult(v any) (*mcp.CallToolResult, any, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, nil, fmt.Errorf("marshal tool result: %w", err)
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: string(data)},
		},
	}, nil, nil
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
