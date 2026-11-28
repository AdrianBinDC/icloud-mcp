# iCloud HTTP MCP Server — Implementation Handoff Specification

## 1. Project Goal & Scope

Build a standalone, production-grade **Streamable HTTP Model Context Protocol (MCP) server in Go** (`icloud-mcp`) that runs natively on Linux and in Docker (no macOS / AppleScript / headless browser dependencies) and provides **Read + Write** access to three Apple iCloud services using an **Apple App-Specific Password**:

1. **Apple Mail** via **IMAP4rev2 / IMAP4rev1** (`imap.mail.me.com:993`) and **SMTP STARTTLS** (`smtp.mail.me.com:587`)
2. **Apple Calendar** via **CalDAV** (`https://caldav.icloud.com`)
3. **Apple Contacts** via **CardDAV** (`https://contacts.icloud.com`)

The binary, HTTP server, and Docker image must expose:
- `/mcp`: Official MCP **Streamable HTTP** endpoint, protected by optional **Bearer token middleware** (`MCP_AUTH_TOKEN`).
- `GET /healthz`: Unauthenticated JSON health check endpoint (`{"status":"ok"}`).
- `icloud-mcp --check`: Built-in CLI preflight/doctor mode that tests live IMAP, SMTP (auth-only, no email sent), CalDAV, and CardDAV authentication and exits `0` (all pass) or `1` (any failure).
- `icloud-mcp --healthcheck`: Built-in zero-dependency HTTP health probe against local `/healthz` (exits `0`/`1`) so the minimal `distroless` Docker image has a native `HEALTHCHECK` without `curl` or `/bin/sh`.

---

## 2. Technology Stack & Go Dependencies

Initialize the Go module as **`github.com/AdrianBinDC/icloud-mcp`** (matching the public GitHub repository `https://github.com/AdrianBinDC/icloud-mcp`) targeting installed Go (`1.27+`):

| Capability | Go Package | Purpose |
|---|---|---|
| MCP Server & Streamable HTTP | `github.com/modelcontextprotocol/go-sdk/mcp` | Official MCP Go SDK (`NewServer`, `AddTool`, `NewStreamableHTTPHandler`) |
| Mail (IMAP Client) | `github.com/emersion/go-imap/v2` & `.../imapclient` | Mailbox listing, UID search, message fetch, draft append, flags, move/delete |
| Mail (MIME & Charsets) | `github.com/emersion/go-message` & `.../charset` | RFC 5322 / MIME parsing and non-UTF8 charset decoding |
| HTML Tokenizing | `golang.org/x/net/html` | Stripping HTML emails to clean text and extracting footer unsubscribe links |
| Mail (SMTP & RFC 5322 Builder) | `github.com/wneessen/go-mail` | Sending emails over STARTTLS (`:587`) and serializing RFC 5322 drafts |
| Calendar (CalDAV) | `github.com/emersion/go-webdav/caldav` | Principal/home-set discovery, `REPORT` queries, `PUT`/`DELETE` `.ics` objects |
| Calendar (iCalendar) | `github.com/emersion/go-ical` | Parsing and mutating `VCALENDAR` / `VEVENT` / `VALARM` components |
| Calendar (Recurrence Expansion) | `github.com/teambition/rrule-go` | Expanding RFC 5545 `RRULE` recurrences into `[start, end]` windows |
| Contacts (CardDAV) | `github.com/emersion/go-webdav/carddav` | Principal/home-set discovery, address book queries, `PUT`/`DELETE` `.vcf` objects |
| Contacts (vCard) | `github.com/emersion/go-vcard` | Parsing and mutating vCard 3.0 records while preserving custom `X-AB*` fields |
| UUID Generation | `github.com/google/uuid` | Generating RFC-compliant `UID`s for new `.ics` events, `.vcf` contacts, and `Message-ID`s |
| `.env` Loader | `github.com/joho/godotenv` | Auto-loading local `.env` file when present without overriding explicit OS env vars |
| Embedded IANA Timezones | `time/tzdata` (stdlib) | Blank-imported in `main.go` so `time.LoadLocation` works inside `distroless` |
| Testing (IMAP) | `github.com/emersion/go-imap/v2/imapserver` & `.../imapmemserver` | Local in-memory IMAP server for fast, deterministic tests without live credentials |

> **IMPORTANT — First Step Before Coding Against Dependencies:**
> Immediately after running `go get`, run `go doc` on the installed versions to verify exact function signatures and struct tag conventions before writing handlers:
> ```bash
> go doc github.com/modelcontextprotocol/go-sdk/mcp.AddTool
> go doc github.com/modelcontextprotocol/go-sdk/mcp.NewStreamableHTTPHandler
> go doc github.com/modelcontextprotocol/go-sdk/mcp.StreamableHTTPOptions
> go doc github.com/emersion/go-imap/v2/imapclient.Client
> go doc github.com/emersion/go-webdav/caldav.Client
> go doc github.com/emersion/go-webdav/carddav.Client
> go doc github.com/teambition/rrule-go.StrToRRuleSet
> ```

---

## 3. Target Repository Layout

```text
icloud-mcp/
├── cmd/
│   └── icloud-mcp/
│       ├── main.go                 # Config load, service init, --check, --healthcheck, HTTP server, graceful shutdown
│       ├── main_test.go            # Unit tests for --check and --healthcheck modes
│       └── live_test.go            # Opt-in read-only live iCloud smoke tests (//go:build live)
├── internal/
│   ├── config/
│   │   ├── config.go               # Environment variable parsing, validation, defaults, safety toggles
│   │   └── config_test.go
│   ├── httpx/
│   │   ├── middleware.go           # Constant-time Bearer auth + safe request logging
│   │   ├── dav_transport.go        # iCloud-aware BasicAuth RoundTripper + redirect policy
│   │   └── httpx_test.go
│   ├── mail/
│   │   ├── service.go              # IMAP dial/session helper, special-use mailbox resolver, SMTP sender & CheckAuth
│   │   ├── mime.go                 # MIME parser (plain/HTML extraction, truncation, attachments) & builder
│   │   ├── unsubscribe.go          # RFC 8058 One-Click POST, RFC 2369 mailto, SSRF-safe dialer, HTML link fallback
│   │   ├── operations.go           # Mail domain methods (list, search, get, send, draft, flags, move, delete, unsub)
│   │   └── mail_test.go            # Tests using imapserver/imapmemserver + local test SMTP & HTTP unsub servers
│   ├── calendar/
│   │   ├── service.go              # CalDAV bootstrap, regional pod rebinding & cached home-set
│   │   ├── ical_mapper.go          # VEVENT <-> DTO mapping + non-destructive property patching
│   │   ├── rrule.go                # RFC 5545 RRULE / EXDATE recurrence expansion into [start, end]
│   │   ├── operations.go           # Calendar domain methods (list, query, get, create, update, delete)
│   │   └── calendar_test.go        # Tests using httptest CalDAV server (pod redirect, RRULE, non-destructive edit)
│   ├── contacts/
│   │   ├── service.go              # CardDAV bootstrap, regional pod rebinding & cached home-set
│   │   ├── vcard_mapper.go         # vCard 3.0 <-> DTO mapping + non-destructive property patching
│   │   ├── operations.go           # Contacts domain methods (list, search, get, create, update, delete)
│   │   └── contacts_test.go        # Tests using httptest CardDAV server (pod redirect, vCard 3.0, non-destructive edit)
│   └── mcpserver/
│       ├── server.go               # MCP Server constructor, HTTP mux (/mcp + /healthz), read-only/send guards
│       ├── tools_mail.go           # 9 Mail MCP tools + JSON Schema input structs
│       ├── tools_calendar.go       # 6 Calendar MCP tools + JSON Schema input structs
│       ├── tools_contacts.go       # 6 Contacts MCP tools + JSON Schema input structs
│       └── server_test.go          # End-to-end Streamable HTTP client <-> server integration tests
├── Dockerfile                      # Multi-stage golang -> gcr.io/distroless/static-debian12:nonroot
├── .dockerignore                   # Excludes .env, .git, bin/, docs, etc. from build context
├── compose.yaml                    # Hardened Docker Compose service (127.0.0.1:8080:8080, read_only, cap_drop)
├── .env                            # Live local secrets (gitignored — DO NOT read, log, or overwrite!)
├── .env.example                    # Committed template documenting all supported env vars
├── .gitignore                      # Ignores .env, .env.* (!.env.example), bin/, etc.
├── README.md
└── HANDOFF.md
```

---

## 4. Configuration Specification (`internal/config`)

Load configuration from environment variables, calling `_ = godotenv.Load()` at the start of `config.Load()` so a local `.env` file is automatically loaded in local development (without failing when `.env` is absent in Docker/systemd, and without overriding already-set OS environment variables):

| Env Var | Required | Default | Description |
|---|---|---|---|
| `ICLOUD_EMAIL` | **Yes** | — | Apple Account email used for IMAP, SMTP, CalDAV, and CardDAV auth |
| `ICLOUD_APP_PASSWORD` | **Yes** | — | Apple App-Specific Password (`xxxx-xxxx-xxxx-xxxx`) |
| `ICLOUD_FROM_EMAIL` | No | `ICLOUD_EMAIL` | `From` address for SMTP/Drafts (supports `@icloud.com`, `@me.com`, or iCloud Custom Domain aliases) |
| `ICLOUD_FROM_NAME` | No | `""` | Optional display name for outgoing `From` header |
| `MCP_HTTP_ADDR` | No | `127.0.0.1:8080` | Listen address (safe loopback default for bare-metal; `compose.yaml` overrides to `:8080` inside Docker) |
| `MCP_AUTH_TOKEN` | No | `""` | If non-empty, requests to `/mcp` must supply `Authorization: Bearer <token>` |
| `MCP_STATELESS` | No | `true` | Passed to `mcp.StreamableHTTPOptions{Stateless: ...}` (transparent across restarts) |
| `ICLOUD_READ_ONLY` | No | `false` | Hard server-side kill-switch: when `true`, blocks all write/mutating tools across Mail, Calendar, and Contacts |
| `ICLOUD_DISABLE_SEND` | No | `false` | Hard server-side kill-switch: when `true`, blocks `mail_send_message` and `mailto:` unsubscribe sends while still allowing drafts/calendar/contacts writes |
| `ICLOUD_IMAP_ADDR` | No | `imap.mail.me.com:993` | IMAP TLS host:port |
| `ICLOUD_SMTP_HOST` | No | `smtp.mail.me.com` | SMTP STARTTLS host |
| `ICLOUD_SMTP_PORT` | No | `587` | SMTP port |
| `ICLOUD_CALDAV_URL` | No | `https://caldav.icloud.com` | CalDAV discovery endpoint |
| `ICLOUD_CARDDAV_URL` | No | `https://contacts.icloud.com` | CardDAV discovery endpoint |
| `ICLOUD_OP_TIMEOUT` | No | `30s` | Per-tool upstream operation timeout (`time.ParseDuration`) |

Startup behavior:
- Fail fast at startup if `ICLOUD_EMAIL` or `ICLOUD_APP_PASSWORD` is missing (except `--healthcheck`, which only reads `MCP_HTTP_ADDR` and hits `/healthz`).
- Do **not** fail startup if iCloud is temporarily unreachable; perform DAV discovery lazily on first tool use (and cache it), so the HTTP server starts cleanly under Docker/systemd.
- Log a clear warning at startup if `MCP_AUTH_TOKEN` is empty and `MCP_HTTP_ADDR` is not bound to `localhost` / `127.0.0.1` / `::1`.

---

## 5. Critical iCloud Protocol Quirks & Must-Follow Patterns

Apple's iCloud DAV and Mail servers have several sharp edges that break naive Go clients. Follow every rule below carefully.

### 5.1 CalDAV & CardDAV Cross-Host Redirects & Regional Pod Rebinding (`internal/httpx/dav_transport.go`)

When connecting to `https://caldav.icloud.com` or `https://contacts.icloud.com`, iCloud routes accounts onto regional partition pods such as `https://p42-caldav.icloud.com:443/<dsid>/calendars/` or `https://p42-contacts.icloud.com:443/<dsid>/carddavhome/`.

**Trap A — Stripped `Authorization` Headers:**
Go's standard `http.Client` strips the `Authorization` header whenever an HTTP redirect crosses hosts (`contacts.icloud.com` -> `p42-contacts.icloud.com`), causing immediate `401 Unauthorized` errors.
- **Fix:** Implement a custom `http.RoundTripper` + `CheckRedirect` on the DAV `http.Client` that injects HTTP Basic Auth **only when the request host matches the configured base host or ends with `.icloud.com`** (allowing `localhost`/`127.0.0.1` when the configured base URL is loopback for tests). Never forward credentials to arbitrary third-party domains.

**Trap B — HTTP 301/302 Downgrading `PROPFIND` to `GET`:**
Go's `http.Client` rewrites non-`GET`/`HEAD` methods (like `PROPFIND` or `REPORT`) into `GET` on `301`/`302` redirects unless handled.
- **Fix:** In `CheckRedirect(req, via)`:
  1. Cap redirects at 10.
  2. Verify target host is trusted (configured host or `*.icloud.com`).
  3. If `len(via) > 0` and `req.Method == http.MethodGet && via[0].Method != http.MethodGet`, restore `req.Method = via[0].Method` (and replay body via `via[0].GetBody` if non-nil).

**Trap C — Pod Origin Mismatch in `emersion/go-webdav`:**
`FindCalendarHomeSet` and `FindAddressBookHomeSet` on iCloud often return a **full URL** pointing to the regional pod (e.g. `https://p42-contacts.icloud.com:443/123456789/carddavhome/`). If you keep calling methods on a `carddav.Client` whose endpoint is still `https://contacts.icloud.com`, relative paths resolved later may hit the wrong host or trigger redundant redirects.
- **Fix (Bootstrap + Cache Pattern):**
  1. Create discovery client against `cfg.CalDAVURL` / `cfg.CardDAVURL`.
  2. Call `principal, err := discoveryClient.FindCurrentUserPrincipal(ctx)`.
  3. Call `homeSet, err := discoveryClient.FindCalendarHomeSet(ctx, principal)` (or `FindAddressBookHomeSet`).
  4. Parse `homeSet` with `url.Parse(homeSet)`. If `u.Scheme != "" && u.Host != ""`, build `podOrigin := u.Scheme + "://" + u.Host`, create a **pod-bound** `caldav.NewClient(httpClient, podOrigin)` (or `carddav.NewClient`), and store `(podClient, u.Path, podOrigin)` behind a `sync.RWMutex`.
  5. Provide a `resetSession()` helper if a subsequent call fails with `401`/`404`/`5xx` pod migration errors so it can re-discover once automatically.

### 5.2 Calendar Collection Filtering & RRULE Expansion (`internal/calendar`)

- **Filtering Non-Event Collections:** `FindCalendars` on iCloud returns scheduling collections (`inbox`, `outbox`, `notification`) and legacy `VTODO` reminder lists alongside actual calendars.
  - Skip collections whose path ends with `/inbox/`, `/outbox/`, or `/notification/`.
  - If `len(cal.SupportedComponentSet) > 0`, only include calendars that list `"VEVENT"` in `SupportedComponentSet`.
  - Note for tool descriptions: Apple moved modern upgraded iCloud Reminders off CalDAV onto private CloudKit APIs, so `calendar_*` tools strictly manage `VEVENT` calendar events.
- **Expanding Recurring Events (`internal/calendar/rrule.go`):**
  - CalDAV `QueryCalendar` returns the master `VEVENT` with its original `DTSTART` (which may be years in the past) plus an `RRULE` property — not expanded occurrences for `[start, end]`.
  - In `calendar_list_events`, when a `VEVENT` has an `RRULE`, expand occurrences intersecting `[start, end]` using `github.com/teambition/rrule-go` (respecting `EXDATE` exclusions, `TZID` via embedded `time/tzdata`, and `RECURRENCE-ID` override `VEVENT`s present in the same `.ics` object). Compute each instance's `end` using the master event's duration (`DTEND - DTSTART`), and include both the concrete occurrence `start`/`end` and the raw `rrule` + `is_recurring: true` in each returned event summary. If an unusual `RRULE` fails to parse, fall back gracefully to returning the unexpanded master event rather than failing the whole query.

### 5.3 Non-Destructive Updates for `.ics` Events and `.vcf` Contacts

iCloud events and contacts frequently contain Apple-specific properties (`X-APPLE-STRUCTURED-LOCATION`, `X-ABLabel`, `X-ABUID`, `PHOTO`, alarms, attendee partstats) that our MCP input structs won't model exhaustively.
- **`calendar_update_event`:** Fetch the existing `CalendarObject` via `GetCalendarObject(ctx, eventPath)` first, mutate only the fields explicitly supplied in the update request on the existing `*ical.Calendar` / `VEVENT`, increment `SEQUENCE`, update `DTSTAMP` / `LAST-MODIFIED`, and write back with `PutCalendarObject(ctx, eventPath, cal)`.
- **`contacts_update_contact`:** Fetch the existing `AddressObject` via `GetAddressObject(ctx, contactPath)` first, mutate only the fields explicitly supplied in the update request on the existing `vcard.Card` (preserving `PHOTO`, `X-AB*`, `UID`, etc.), update `REV`, and write back with `PutAddressObject(ctx, contactPath, card)`.
- **Slice Patch Semantics:** For slice fields on update requests (`attendees`, `emails`, `phones`, `addresses`, `urls`), treat a `nil` (omitted) slice as "leave unchanged" and a non-nil empty slice `[]` as "clear field".
- **vCard 3.0 Requirement on iCloud:** When creating new contacts in `contacts_create_contact`, emit **vCard 3.0** (`VERSION:3.0`) and **always set both `FN` (Formatted Name) and `N` (Structured Name: `Family;Given;Additional;Prefix;Suffix`)**, plus `PRODID` and `UID`. iCloud CardDAV rejects or mangles vCards missing `VERSION`, `UID`, `FN`, or `N`.

### 5.4 iCloud Mail IMAP & SMTP Quirks (`internal/mail`)

1. **DO NOT `IMAP APPEND` to `Sent Messages` after SMTP send!**
   `smtp.mail.me.com` **automatically** saves a copy of every sent email into iCloud's `Sent Messages` folder on the server. Performing an explicit `IMAP APPEND` after SMTP delivery will create duplicate messages in `Sent Messages`.
2. **Drafts DO use `IMAP APPEND`:**
   `mail_create_draft` builds an RFC 5322 message (using `wneessen/go-mail`'s `WriteTo(&buf)`) and `APPEND`s it to the Drafts mailbox with flags `[]imap.Flag{imap.FlagDraft, imap.FlagSeen}`.
3. **Special-Use Mailbox Discovery with iCloud Name Fallbacks:**
   When resolving system folders (`sent`, `drafts`, `trash`, `archive`, `junk`), inspect `LIST` attributes from `go-imap/v2` first (`\Sent`, `\Drafts`, `\Trash`, `\Archive`, `\Junk`), falling back to iCloud's exact server-side folder names:
   - Sent: `"Sent Messages"`
   - Drafts: `"Drafts"`
   - Trash: `"Deleted Messages"`
   - Archive: `"Archive"`
   - Junk: `"Junk"`
4. **Connection Lifecycle:**
   Use short-lived per-tool-call IMAP connections (dial with TLS + `ctx` deadline, `Login`, execute command(s), `Logout`/`Close` in `defer`). Long-lived idle IMAP connections drop silently behind NATs between sporadic MCP tool calls.
5. **Newsletter Filtering Before `limit`:**
   When `mail_search_messages` is called with `newsletters_only: true`, include IMAP `SEARCH` header criteria (`Or` of `Header: List-Unsubscribe ""` and `Header: List-ID ""`) **before** sorting and slicing to `limit`, so non-newsletter messages don't crowd out the requested `limit`.
6. **MIME Charset & Body Extraction:**
   - Blank-import `_ "github.com/emersion/go-message/charset"` in `internal/mail/mime.go` so `iso-8859-1`, `windows-1252`, etc. parse cleanly.
   - Prefer `text/plain` inline body parts; if an email only has `text/html`, strip `<script>`/`<style>` blocks and HTML tags (`golang.org/x/net/html` tokenizer) into readable plain text so LLM clients aren't flooded with raw CSS/HTML tables (also allow an `include_raw_html: bool` flag on `mail_get_message` if needed).
   - Cap returned body text at `max_body_chars` (default `20000`, configurable per call) with a `[truncated ...]` marker.
7. **Automated Unsubscribe & Mandatory SSRF Protection (`internal/mail/unsubscribe.go`):**
   - **Header Parsing (RFC 2369 & RFC 8058):** Parse `List-Unsubscribe` by extracting `<...>` tokens rather than naively splitting on `,` (since URLs inside `<...>` may contain commas in query parameters). Check `List-Unsubscribe-Post` case-insensitively for `List-Unsubscribe=One-Click`.
   - **3-Tier Strategy:**
     1. **Tier 1 — RFC 8058 One-Click HTTPS POST (Preferred):** When `List-Unsubscribe-Post` contains `List-Unsubscribe=One-Click` and `List-Unsubscribe` includes an `https://` URI, send an HTTP `POST` with `Content-Type: application/x-www-form-urlencoded` and body `List-Unsubscribe=One-Click`. Treat `2xx` responses as `"unsubscribed"`.
     2. **Tier 2 — RFC 2369 `mailto:` Fallback:** When a `mailto:` URI is present in `List-Unsubscribe` (and Tier 1 is unavailable or returned non-`2xx`), parse the target email address plus `?subject=` and `?body=` query parameters (defaulting empty subject/body to `"Unsubscribe"`) and send via the configured iCloud SMTP sender (respecting `ICLOUD_DISABLE_SEND`).
     3. **Tier 3 — Manual Web-Link Fallback (Never Blind-`GET`!):** Do **not** automatically perform HTTP `GET` requests against `List-Unsubscribe` URLs or body links (many senders require interactive form confirmation on `GET`, and malicious emails use `GET` URLs as tracking beacons). Instead, extract the `https://` `List-Unsubscribe` URL—or scan `<a href="https://...">` tags via `golang.org/x/net/html` where anchor text or URL contains `"unsubscribe"`, `"opt-out"`, or `"manage preferences"`—and return `status: "manual_action_required"` with `unsubscribe_url` so the agent can ask the user or open a browser if desired.
   - **SSRF Protection:** Because `List-Unsubscribe` headers come from untrusted external senders, the HTTP client used for Tier 1 `POST` requests **must** validate resolved `netip.Addr` IPs inside a custom `net.Dialer.Control` (defeating DNS rebinding) and block loopback, private (`RFC 1918` / `RFC 4193`), link-local (`169.254.0.0/16` / `fe80::/10`), multicast, and unspecified addresses, allowing only `https://` (expose a package-internal `allowLocalForTests` toggle strictly for unit tests).

### 5.5 HTTP Server Timeouts & Security (`internal/httpx` & `cmd/icloud-mcp`)

- **Do NOT set a short `http.Server.WriteTimeout`!** MCP Streamable HTTP uses long-lived Server-Sent Events (SSE) streams when needed; a short `WriteTimeout` kills active MCP streams mid-session. Instead configure:
  - `ReadHeaderTimeout: 10 * time.Second`
  - `IdleTimeout: 120 * time.Second`
  - Enforce `cfg.OpTimeout` (default `30s`) via `context.WithTimeout(ctx, cfg.OpTimeout)` inside each tool handler.
- **Bearer Token Middleware:**
  - When `cfg.MCPAuthToken != ""`, extract `Authorization` header, require `Bearer ` prefix (case-insensitive scheme check), and compare token bytes using `crypto/subtle.ConstantTimeCompare`. Return `401 Unauthorized` with `WWW-Authenticate: Bearer` on mismatch.
  - Never log `Authorization` headers, `ICLOUD_APP_PASSWORD`, or full email bodies at default `INFO` log level (`log/slog`).

### 5.6 Built-In CLI Preflight (`--check`) & Health Probe (`--healthcheck`)

Support both flags via standard `flag` in `cmd/icloud-mcp/main.go`:
- **`--check`:** Runs all 4 checks (each bounded by `cfg.OpTimeout`, running all 4 even if an earlier check fails):
  1. **Mail (IMAP):** Dial `cfg.IMAPAddr`, authenticate, and list mailboxes (`[PASS] Mail IMAP (<addr>): authenticated, <N> mailboxes found`).
  2. **Mail (SMTP):** Auth-only handshake against `cfg.SMTPHost:cfg.SMTPPort` (`DialWithContext` + `Close`, **without** sending any message) (`[PASS] Mail SMTP (<host>:<port>): STARTTLS + auth succeeded`).
  3. **Calendar (CalDAV):** Principal + home-set discovery, pod rebinding, and `ListCalendars` (`[PASS] Calendar CalDAV: pod <host>, <N> event calendars found`).
  4. **Contacts (CardDAV):** Principal + home-set discovery, pod rebinding, and `ListAddressBooks` (`[PASS] Contacts CardDAV: pod <host>, <N> address books found`).
  - Print `[PASS]` / `[FAIL]` lines (never printing `ICLOUD_APP_PASSWORD`) and exit `0` only if all 4 pass (`os.Exit(1)` otherwise).
- **`--healthcheck`:** Reads `MCP_HTTP_ADDR` (default `127.0.0.1:8080`; if host is empty/`0.0.0.0`/`::`, targets `127.0.0.1:<port>`), performs `GET http://127.0.0.1:<port>/healthz` with a 3s timeout, and exits `0` on `200 OK` or `1` otherwise. Does **not** require `ICLOUD_EMAIL` / `ICLOUD_APP_PASSWORD` to run.

### 5.7 Docker Containerization & Hardening (`Dockerfile`, `.dockerignore`, `compose.yaml`)

- **Multi-stage `Dockerfile`:**
  - Builder stage: `golang:1.27-alpine` with `CGO_ENABLED=0` building `-trimpath -ldflags="-s -w" -o /out/icloud-mcp ./cmd/icloud-mcp`.
  - Runtime stage: `gcr.io/distroless/static-debian12:nonroot` (includes Mozilla CA root certificates, runs as non-root UID `65532`, zero shell/package manager, ~15–20 MB total).
  - Embed timezone database in the Go binary via `import _ "time/tzdata"` in `cmd/icloud-mcp/main.go` so `time.LoadLocation` works inside `distroless`.
  - `EXPOSE 8080`
  - `HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 CMD ["/icloud-mcp", "--healthcheck"]`
  - `ENTRYPOINT ["/icloud-mcp"]`
- **`.dockerignore`:** Exclude `.git`, `.env`, `.env.*`, `bin/`, `*.md`, coverage files so secrets are **never** copied into the Docker build context.
- **`compose.yaml`:**
  - Build `.` as `icloud-mcp:local`, `restart: unless-stopped`.
  - `env_file: [.env]`
  - **Critical bind override:** Set `environment: { MCP_HTTP_ADDR: ":8080" }` inside `compose.yaml` so the container listens on all container interfaces even when `.env` has `MCP_HTTP_ADDR=127.0.0.1:8080` for bare-metal runs.
  - Publish loopback-only on the host: `ports: ["127.0.0.1:8080:8080"]`.
  - Harden container: `read_only: true`, `cap_drop: [ALL]`, `security_opt: ["no-new-privileges:true"]`.

---

## 6. Complete MCP Tool Catalog (21 Tools)

Use `mcp.AddTool` with typed Go input structs (`json` + `jsonschema` struct tags). Enforce `ICLOUD_READ_ONLY` on all mutating tools (returning an actionable error when enabled) and `ICLOUD_DISABLE_SEND` on `mail_send_message` and `mailto:` unsubscribe sends.

### 6.1 Mail Tools (`internal/mcpserver/tools_mail.go`)

1. **`mail_list_mailboxes`** *(read)*
   - **Args:** `{ include_counts?: bool (default true) }`
   - **Behavior:** Lists all IMAP mailboxes with name, delimiter, special-use role (`inbox`, `sent`, `drafts`, `trash`, `archive`, `junk`, or `custom`), and (if `include_counts`) total/unseen message counts.

2. **`mail_search_messages`** *(read)*
   - **Args:** `{ mailbox?: string (default "INBOX"), query?: string, from?: string, to?: string, subject?: string, since?: string (YYYY-MM-DD or RFC3339), before?: string, unread_only?: bool, flagged_only?: bool, newsletters_only?: bool, limit?: int (default 25, max 100) }`
   - **Behavior:** Runs `UIDSearch` with `imap.SearchCriteria` (including IMAP `HEADER` search criteria for `List-Unsubscribe` / `List-ID` **before** slicing when `newsletters_only == true`), sorts UIDs descending (newest first), slices up to `limit`, and `Fetch`es `UID`, `Flags`, `InternalDate`, `RFC822.SIZE`, `Envelope`, **plus** `BODY.PEEK[HEADER.FIELDS (LIST-UNSUBSCRIBE LIST-UNSUBSCRIBE-POST LIST-ID)]`. Each summary includes `is_newsletter`, `has_one_click_unsubscribe`, and `list_id`.

3. **`mail_get_message`** *(read)*
   - **Args:** `{ mailbox?: string (default "INBOX"), uid: uint32, mark_as_read?: bool (default false), include_raw_html?: bool (default false), max_body_chars?: int (default 20000) }`
   - **Behavior:** Fetches message by UID using `BODY.PEEK[]` (when `mark_as_read == false`, so reading an email does **not** implicitly mark it read). Returns headers (`From`, `To`, `Cc`, `Reply-To`, `Subject`, `Date`, `Message-ID`, `In-Reply-To`, `References`), flags, `unsubscribe` metadata (`can_unsubscribe`, `method`: `"one_click_post" | "mailto" | "web_link" | "none"`, `list_id`, `web_url`), extracted body text, optional raw HTML, and attachment list (`filename`, `content_type`, `size_bytes`).

4. **`mail_send_message`** *(write / send)*
   - **Args:** `{ to: []string, cc?: []string, bcc?: []string, subject: string, body: string, html_body?: string, reply_to?: string, in_reply_to?: string, references?: []string }`
   - **Behavior:** Blocked if `ICLOUD_READ_ONLY` or `ICLOUD_DISABLE_SEND`. Validates recipients and non-empty subject/body, sets `From`, attaches `In-Reply-To` / `References`, and sends via `smtp.mail.me.com:587` with STARTTLS. Does **not** `IMAP APPEND` to `Sent Messages`.

5. **`mail_create_draft`** *(write)*
   - **Args:** `{ to?: []string, cc?: []string, bcc?: []string, subject: string, body: string, html_body?: string, in_reply_to?: string, references?: []string }`
   - **Behavior:** Builds RFC 5322 MIME message and `APPEND`s to the resolved `Drafts` mailbox with `\Draft` and `\Seen` flags.

6. **`mail_update_flags`** *(write)*
   - **Args:** `{ mailbox?: string (default "INBOX"), uids: []uint32, seen?: *bool, flagged?: *bool, answered?: *bool }`
   - **Behavior:** Uses `UID STORE` (`+FLAGS.SILENT` / `-FLAGS.SILENT`) on `imap.UIDSet` for each non-nil boolean flag.

7. **`mail_move_message`** *(write)*
   - **Args:** `{ source_mailbox?: string (default "INBOX"), uids: []uint32, destination_mailbox: string }`
   - **Behavior:** Resolves aliases (`"trash"`, `"archive"`, `"junk"`, `"inbox"`) or exact mailbox name, and executes `UID MOVE`.

8. **`mail_delete_message`** *(write)*
   - **Args:** `{ mailbox?: string (default "INBOX"), uids: []uint32, permanent?: bool (default false) }`
   - **Behavior:** If `permanent == false` and `mailbox` is not already Trash (`Deleted Messages`), moves UIDs to Trash. If `permanent == true`, marks `\Deleted` via `Store` and calls `UID EXPUNGE` (or `Expunge`).

9. **`mail_unsubscribe`** *(write; `dry_run: true` allowed in read-only)*
   - **Args:** `{ mailbox?: string (default "INBOX"), uid: uint32, dry_run?: bool (default false), archive_after?: bool (default false) }`
   - **Behavior:** Fetches the message via `BODY.PEEK[]` and executes the 3-tier unsubscribe workflow from Section 5.4.7 (`one_click_post` -> `mailto` -> `manual_action_required` web link fallback, respecting `dry_run`). If `archive_after == true` and automated unsubscribe succeeded (`status == "unsubscribed"`), moves the message to `Archive`. Returns `{ status: "unsubscribed" | "dry_run" | "manual_action_required" | "not_found", method, target, from, subject, archived }`.

### 6.2 Calendar Tools (`internal/mcpserver/tools_calendar.go`)

1. **`calendar_list_calendars`** *(read)* — `{}`
2. **`calendar_list_events`** *(read)* — `{ calendar_path?: string, start?: string (RFC3339, default now), end?: string (RFC3339, default start + 7d), query?: string }`. Queries CalDAV time-range, expands `RRULE` occurrences into `[start, end]` (Section 5.2), filters optional `query` substring, and returns sorted event summaries (`event_path`, `calendar_path`, `uid`, `summary`, `start`, `end`, `all_day`, `location`, `status`, `rrule`, `is_recurring`).
3. **`calendar_get_event`** *(read)* — `{ event_path?: string, calendar_path?: string, uid?: string }`. Full event details including attendees, organizer, alarms, `rrule`, timezone, description, URL.
4. **`calendar_create_event`** *(write)* — `{ calendar_path: string, summary: string, start: string, end: string, all_day?: bool, timezone?: string, location?: string, description?: string, url?: string, attendees?: []string, rrule?: string, reminder_minutes?: *int }`.
5. **`calendar_update_event`** *(write)* — `{ event_path: string, summary?: *string, start?: *string, end?: *string, all_day?: *bool, timezone?: *string, location?: *string, description?: *string, url?: *string, attendees?: []string, rrule?: *string, reminder_minutes?: *int }`. Non-destructive fetch-and-patch.
6. **`calendar_delete_event`** *(write)* — `{ event_path: string }`.

### 6.3 Contacts Tools (`internal/mcpserver/tools_contacts.go`)

1. **`contacts_list_address_books`** *(read)* — `{}`
2. **`contacts_search_contacts`** *(read)* — `{ query?: string, address_book_path?: string, limit?: int (default 50, max 200) }`. Case-insensitive + phone-digits-normalized matching across `FN`, `N`, `EMAIL`, `TEL`, `ORG`, `NICKNAME`, `NOTE`.
3. **`contacts_get_contact`** *(read)* — `{ contact_path?: string, uid?: string }`.
4. **`contacts_create_contact`** *(write)* — `{ address_book_path?: string, given_name?: string, family_name?: string, full_name?: string, organization?: string, title?: string, emails?: []LabeledValue, phones?: []LabeledValue, addresses?: []PostalAddress, birthday?: string, urls?: []string, note?: string }`. Emits valid vCard 3.0 with `VERSION:3.0`, `UID`, `FN`, and `N`.
5. **`contacts_update_contact`** *(write)* — `{ contact_path: string, ... }`. Non-destructive fetch-and-patch preserving `PHOTO` and `X-AB*`.
6. **`contacts_delete_contact`** *(write)* — `{ contact_path: string }`.

---

## 7. Testing & Regression Strategy

Every package must ship with fast, deterministic, **offline** tests that run without live iCloud credentials via `go test -race -count=1 ./...`.

### 7.1 Required Offline Unit & Protocol Integration Tests

| Package | Test Harness | Required Regression Coverage |
|---|---|---|
| `internal/config` | `t.Setenv` + `t.TempDir()` `.env` fixtures | Missing `ICLOUD_EMAIL`/`ICLOUD_APP_PASSWORD` errors; default `MCP_HTTP_ADDR=127.0.0.1:8080`; `.env` auto-load does not override explicit OS env vars; `ICLOUD_READ_ONLY`, `ICLOUD_DISABLE_SEND`, `ICLOUD_OP_TIMEOUT` parsing |
| `internal/httpx` | `httptest.Server` + redirect chains | Bearer middleware (`200` valid, `401` missing/wrong/bad-scheme, `/healthz` unauthenticated, disabled when token empty); DAV transport preserves `Authorization` across `*.icloud.com` redirects, blocks/strips auth on untrusted hosts (`evil.example.com`), preserves `PROPFIND`/`REPORT` method + body across `301`/`302` redirects |
| `internal/mail` | `emersion/go-imap/v2/imapserver` + `imapmemserver` (real IMAP wire protocol), local mock SMTP server, `httptest.Server` | Special-use mailbox discovery (`Sent Messages`, `Deleted Messages`, `Drafts`); `mail_search_messages` with `newsletters_only: true` filtering before `limit`; `mail_get_message` verifying `BODY.PEEK` does NOT add `\Seen`, ISO-8859-1 charset decoding, HTML stripping, truncation; `mail_create_draft` (`\Draft` + `\Seen`); `mail_send_message` (SMTP delivery, NO duplicate IMAP append, `ICLOUD_DISABLE_SEND` enforcement); `mail_update_flags`, `mail_move_message`, `mail_delete_message` (trash vs permanent); `mail_unsubscribe` (RFC 8058 One-Click `POST`, RFC 2369 `mailto:`, commas inside `<...>`, HTML link fallback without blind `GET`, `dry_run`, `archive_after`, and **SSRF rejection of `127.0.0.1`, `10.0.0.1`, `169.254.169.254`**) |
| `internal/calendar` | Two `httptest.Server` instances (discovery host -> regional pod host) | Cross-host pod discovery + caching + re-discovery on error; skipping `/inbox/`, `/outbox/`, and `VTODO`-only calendars; `RRULE` weekly/monthly expansion into `[start, end]` with `EXDATE` and `TZID`; create/get/delete; **non-destructive `update_event` preserving `X-APPLE-STRUCTURED-LOCATION` and incrementing `SEQUENCE`** |
| `internal/contacts` | Two `httptest.Server` instances (discovery host -> regional pod host) | Cross-host pod discovery + caching; vCard 3.0 create (`VERSION:3.0`, `UID`, `FN`, `N`); phone-digit-normalized search (`(555) 123-4567` matches `5551234567`); **non-destructive `update_contact` preserving `PHOTO` and `X-ABLabel`**; delete |
| `internal/mcpserver` | Full `httptest.Server` + official SDK `mcp.NewClient` + `mcp.StreamableClientTransport` | `/healthz` returns `200` without auth; `/mcp` rejects missing/bad Bearer token (`401`) and accepts valid token; `ListTools` returns all **21** tools with valid JSON schemas; end-to-end tool calls across Mail, Calendar, and Contacts; `ICLOUD_READ_ONLY=true` blocks write tools; `ICLOUD_DISABLE_SEND=true` blocks `mail_send_message` |
| `cmd/icloud-mcp` | Local test servers | `--check` returns exit `0` when all 4 pass and exit `1` when any single service fails; `--healthcheck` returns `0` against healthy `/healthz` and `1` when down |

### 7.2 Opt-In Live iCloud Smoke Tests (`cmd/icloud-mcp/live_test.go`)

Add a build-tagged test file (`//go:build live`) that **never runs** during standard `go test ./...`, invoked manually via:
```bash
go test -tags=live -v ./cmd/icloud-mcp -run TestLiveSmoke
```
It loads `.env` and performs **strictly read-only** checks (`ListMailboxes`, `ListCalendars`, `ListAddressBooks`) against your live iCloud account so you can verify Apple hasn't changed DAV/IMAP behavior after any future upgrade.

### 7.3 Full Regression Verification Command

```bash
go vet ./... && go test -race -count=1 ./... && go build -o bin/icloud-mcp ./cmd/icloud-mcp
```
If Docker is available on the host, also verify image build:
```bash
docker build -t icloud-mcp:local .
```

---

## 8. Parallel Multi-Agent Execution Plan & Discrete Commit Strategy

**CRITICAL RULE: Never create one giant blob commit.** Every logical task must land as its own discrete, self-contained conventional commit that compiles and passes `go vet` + relevant `go test -race` checks before committing.

To maximize speed, work in **3 stages** where Stage 2 fans out across **3 parallel subagents** owning strictly disjoint packages (zero merge conflicts):

```text
Stage 1 (Sequential Foundation)
  ├── Commit 1: chore: initialize go module and add core dependencies
  └── Commit 2: feat(core): add config loader, safety flags, and HTTP/DAV transport
         │
         ▼
Stage 2 (Parallel Fan-Out — 3 Subagents, Strictly Disjoint Packages)
  ├── Agent A [internal/mail/*]     ──► Commit 3: feat(mail): implement IMAP/SMTP service, MIME parser, and unsubscribe
  ├── Agent B [internal/calendar/*] ──► Commit 4: feat(calendar): implement CalDAV client, RRULE expansion, and event ops
  └── Agent C [internal/contacts/*] ──► Commit 5: feat(contacts): implement CardDAV client and vCard 3.0 ops
         │
         ▼
Stage 3 (Sequential Integration, CLI, Docker & Docs)
  ├── Commit 6: feat(mcp): register 21 iCloud tools and Streamable HTTP server
  ├── Commit 7: feat(cli): add entrypoint, --check preflight, --healthcheck, and live smoke test
  ├── Commit 8: feat(docker): add multi-stage distroless Dockerfile and compose.yaml
  └── Commit 9: docs: add README with quickstart, Docker, Hermes config, and tool reference
```

### Interface Contracts Between Stage 1, Stage 2, and Stage 3

To guarantee Agent A, Agent B, and Agent C compile cleanly together when Stage 3 wires them into `internal/mcpserver` and `cmd/icloud-mcp`:
- **Shared Config (`internal/config.Config`):** Passed into `mail.NewService(cfg)`, `calendar.NewService(cfg)`, and `contacts.NewService(cfg)`.
- **Shared DAV HTTP Client (`internal/httpx.NewDAVHTTPClient(baseURL, username, password string, timeout time.Duration) *http.Client`):** Used by both `calendar.NewService` and `contacts.NewService`.
- **Preflight Methods:**
  - `mail.Service`: `ListMailboxes(ctx, includeCounts) ([]Mailbox, error)` and `CheckSMTP(ctx) error`
  - `calendar.Service`: `ListCalendars(ctx) ([]Calendar, error)` and `PodHost() string`
  - `contacts.Service`: `ListAddressBooks(ctx) ([]AddressBook, error)` and `PodHost() string`
- **File Ownership Rules for Parallel Agents (Stage 2):**
  - Agents in Stage 2 **must not** modify `go.mod`, `go.sum`, `internal/config/`, `internal/httpx/`, or `.env` (all dependencies from Section 2 are installed in Commit 1!).
  - Each agent writes only within its assigned directory (`internal/mail/`, `internal/calendar/`, or `internal/contacts/`), runs `go test -race -v ./internal/<pkg>`, and hands back to the coordinator to commit each package discretely (Commits 3, 4, and 5).
- **README Requirements (Commit 9):**
  1. **4-Step Quickstart** (Apple App-Specific Password click-path at `https://account.apple.com`, `cp .env.example .env` + `openssl rand -hex 32`, Docker or bare-metal build, `--check` preflight).
  2. **Docker Deployment** (`docker compose run --rm icloud-mcp --check`, `docker compose up -d`, `docker compose logs -f`, `docker compose down`).
  3. **Hermes Agent & Generic MCP Client Configuration:** Copy-pasteable `~/.hermes/config.yaml` + `~/.hermes/.env` + `hermes mcp test icloud`, plus generic Streamable HTTP MCP JSON.
  4. **Alternative Bare-Metal Service (`systemd --user`):** Copy-pasteable `~/.config/systemd/user/icloud-mcp.service` unit file + `loginctl enable-linger $USER`.
  5. **Tool Reference Table & Testing Commands:** All 21 tools + `go test -race ./...` and `go test -tags=live`.
- **Workspace Safety Reminder:** `.gitignore`, `.env.example`, and a live gitignored `.env` already exist—**never read, log, overwrite, or commit `.env`**.
