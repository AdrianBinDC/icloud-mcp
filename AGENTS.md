# AGENTS.md — `icloud-mcp` Engineering Guide

`icloud-mcp` is a standalone Go Streamable HTTP MCP server (`cmd/icloud-mcp`) providing Mail (IMAP/SMTP), Calendar (CalDAV), and Contacts (CardDAV) access to Apple iCloud using an App-Specific Password.

## Security & Privacy Rules (Non-Negotiable)
- **Never read, log, commit, or overwrite `.env`** (contains live Apple credentials and `MCP_AUTH_TOKEN`). Use `.env.example` for reference.
- **Zero PII in logs:** Structured `slog` logs (`internal/mcpserver`, `internal/calendar`, `internal/httpx`) must never log email subjects/bodies, event summaries/locations, contact fields, search queries, attendee emails, calendar names, or tokens. Correlate errors via `request_id` (`httpx.NewRequestID`) and protocol-level metadata only.
- **Respect server-side safety switches:** Every mutating tool must enforce `ICLOUD_READ_ONLY` (allowing `dry_run: true` previews). Any SMTP send (`mail_send_message`, `mailto:` unsubscribe) must enforce `ICLOUD_DISABLE_SEND`.
- **SSRF & credential boundaries:** Never relax `internal/httpx/dav_transport.go` host trust (`*.icloud.com` + configured base host) or `internal/mail/unsubscribe.go` public-IP dialer controls (`ErrSSRFBlocked`). Never perform blind HTTP `GET` on unsubscribe links.

## Critical iCloud Protocol Quirks
- **Mail SMTP:** Do **not** `IMAP APPEND` to `Sent Messages` after SMTP send — `smtp.mail.me.com` saves sent copies automatically. (Drafts *do* use `IMAP APPEND` to `Drafts`.)
- **Mail IMAP:** Use short-lived per-tool IMAP sessions; iCloud IMAP drops idle connections. Filter `newsletters_only` headers client-side where iCloud `SEARCH` ignores header criteria.
- **Calendar CalDAV (`internal/calendar`):**
  - `go-webdav` strips quotes from `ETag` values; always quote ETags via `conditionalMatchETag` before sending `If-Match`.
  - `go-webdav` strips scheme/host from `<calendar-home-set><href>`; preserve the XML pod host observer in `service.go`.
  - **Cross-calendar moves:** iCloud enforces `CALDAV:no-uid-conflict` across calendars in a home-set. Try native atomic WebDAV `MOVE` first; on fallback, mint a fresh `UID` across master and all `RECURRENCE-ID` overrides before `PUT`, and only `DELETE` source after destination `PUT` succeeds.
  - **Pod rediscovery:** Never trigger pod rediscovery on single-object HTTP `404`s (missing `.ics` events legitimately return `404`); restrict `404` rediscovery to collection-level `ListCalendars`.
  - **Non-destructive `.ics` edits:** Fetch-then-patch preserving Apple `X-*` properties, **except** delete stale `X-APPLE-STRUCTURED-LOCATION` when `location` is explicitly changed or cleared. Keep per-component RFC 5545 `SEQUENCE` semantics (`overrides[].sequence` advances to `max(master, override) + 1`).
- **Contacts CardDAV (`internal/contacts`):** Always emit vCard 3.0 (`VERSION:3.0`, `UID`, `FN`, `N`). Preserve `PHOTO`, `UID`, and `X-AB*` properties on updates.
- **HTTP Server (`cmd/icloud-mcp/main.go`):** Never set a short `http.Server.WriteTimeout` (breaks long-lived MCP SSE streams). Bound per-tool work via `cfg.OpTimeout`.

## Architecture & Conventions
- **Packages:** `internal/config`, `internal/httpx`, `internal/mail`, `internal/calendar`, `internal/contacts`, `internal/mcpserver`.
- **Slice patch semantics on update requests:** `nil` (omitted) = leave unchanged; non-nil empty `[]` = clear field; non-empty = replace.
- **Versioning:** Keep `// x-release-please-version` on `var ServerVersion` in `internal/mcpserver/server.go`. Use **Conventional Commits** (`feat:`, `fix:`, `docs:`, `chore:`, `test:`) because `.github/workflows/release-please.yml` parses them automatically.
- **Branch protection:** `main` requires PRs with all 4 CI jobs passing (`Lint`, `Test`, `Build`, `Docker Build`).

## Verification Commands
```bash
# Formatting, vet, race-enabled offline suite (Go 1.27+):
gofmt -l .
go vet ./... && go vet -tags=live ./...
go test -race -count=1 ./...

# Same checks via Docker when Go isn't installed on the host PATH:
docker run --rm -v "$PWD":/src -w /src golang:1.27-alpine sh -c \
  "apk add --no-cache gcc musl-dev >/dev/null && go vet ./... && go test -race -count=1 ./..."

# Container build:
docker compose build
```
- **Live tests (`cmd/icloud-mcp/live_test.go`):** Strictly opt-in (`-tags=live`). `TestLiveSmoke` is read-only; `TestLiveCalendarCRUD` is double-gated behind `ICLOUD_LIVE_WRITE_CALENDAR` / `ICLOUD_LIVE_WRITE_CALENDAR_PATH`. Never run live write tests unprompted.
