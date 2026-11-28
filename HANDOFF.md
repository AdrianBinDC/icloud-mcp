# iCloud HTTP MCP Server — Implementation Handoff Specification

## 1. Project Goal & Scope

Build a standalone, production-grade **Streamable HTTP Model Context Protocol (MCP) server in Go** (`icloud-mcp`) that runs natively on Linux (no macOS / AppleScript / headless browser dependencies) and provides **Read + Write** access to three Apple iCloud services using an **Apple App-Specific Password**:

1. **Apple Mail** via **IMAP4rev2 / IMAP4rev1** (`imap.mail.me.com:993`) and **SMTP STARTTLS** (`smtp.mail.me.com:587`)
2. **Apple Calendar** via **CalDAV** (`https://caldav.icloud.com`)
3. **Apple Contacts** via **CardDAV** (`https://contacts.icloud.com`)

The binary and HTTP server must expose:
- `/mcp`: Official MCP **Streamable HTTP** endpoint, protected by optional **Bearer token middleware** (`MCP_AUTH_TOKEN`).
- `GET /healthz`: Unauthenticated JSON health check endpoint (`{"status":"ok"}`).
- `icloud-mcp --check`: Built-in CLI preflight/doctor mode that tests live IMAP, SMTP (auth-only, no email sent), CalDAV, and CardDAV authentication and exits `0` (all pass) or `1` (any failure).

---

## 2. Technology Stack & Go Dependencies

Initialize the module (check `git remote -v` first; if no remote is configured, use `github.com/abolinger/icloud-mcp`) targeting installed Go (`1.27+`):

| Capability | Go Package | Purpose |
|---|---|---|
| MCP Server & Streamable HTTP | `github.com/modelcontextprotocol/go-sdk/mcp` | Official MCP Go SDK (`NewServer`, `AddTool`, `NewStreamableHTTPHandler`) |
| Mail (IMAP Client) | `github.com/emersion/go-imap/v2` & `.../imapclient` | Mailbox listing, UID search, message fetch, draft append, flags, move/delete |
| Mail (MIME & Charsets) | `github.com/emersion/go-message` & `.../charset` | RFC 5322 / MIME parsing and non-UTF8 charset decoding |
| HTML Tokenizing | `golang.org/x/net/html` | Stripping HTML emails to clean text and extracting footer unsubscribe links |
| Mail (SMTP & RFC 5322 Builder) | `github.com/wneessen/go-mail` | Sending emails over STARTTLS (`:587`) and serializing RFC 5322 drafts |
| Calendar (CalDAV) | `github.com/emersion/go-webdav/caldav` | Principal/home-set discovery, `REPORT` queries, `PUT`/`DELETE` `.ics` objects |
| Calendar (iCalendar) | `github.com/emersion/go-ical` | Parsing and mutating `VCALENDAR` / `VEVENT` / `VALARM` components |
| Contacts (CardDAV) | `github.com/emersion/go-webdav/carddav` | Principal/home-set discovery, address book queries, `PUT`/`DELETE` `.vcf` objects |
| Contacts (vCard) | `github.com/emersion/go-vcard` | Parsing and mutating vCard 3.0 records while preserving custom `X-AB*` fields |
| UUID Generation | `github.com/google/uuid` | Generating RFC-compliant `UID`s for new `.ics` events, `.vcf` contacts, and `Message-ID`s |
| `.env` Loader | `github.com/joho/godotenv` | Auto-loading local `.env` file when present without overriding explicit OS env vars |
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
> ```

---

## 3. Target Repository Layout

```text
icloud-mcp/
├── cmd/
│   └── icloud-mcp/
│       └── main.go                 # Config load, service init, HTTP server, graceful shutdown
├── internal/
│   ├── config/
│   │   ├── config.go               # Environment variable parsing, validation, defaults
│   │   └── config_test.go
│   ├── httpx/
│   │   ├── middleware.go           # Constant-time Bearer auth + safe request logging
│   │   ├── dav_transport.go        # iCloud-aware BasicAuth RoundTripper + redirect policy
│   │   └── httpx_test.go
│   ├── mail/
│   │   ├── service.go              # IMAP dial/session helper, special-use mailbox resolver, SMTP sender
│   │   ├── mime.go                 # MIME parser (plain/HTML extraction, truncation, attachments) & builder
│   │   ├── unsubscribe.go          # RFC 8058 One-Click POST, RFC 2369 mailto, SSRF-safe dialer, HTML link fallback
│   │   ├── operations.go           # Mail domain methods (list, search, get, send, draft, flags, move, delete, unsub)
│   │   └── mail_test.go            # Tests using imapserver/imapmemserver + local test SMTP & HTTP unsub servers
│   ├── calendar/
│   │   ├── service.go              # CalDAV bootstrap, regional pod rebinding & cached home-set
│   │   ├── ical_mapper.go          # VEVENT <-> DTO mapping + non-destructive property patching
│   │   ├── operations.go           # Calendar domain methods (list, query, get, create, update, delete)
│   │   └── calendar_test.go        # Tests using httptest CalDAV server (including cross-host pod redirect)
│   ├── contacts/
│   │   ├── service.go              # CardDAV bootstrap, regional pod rebinding & cached home-set
│   │   ├── vcard_mapper.go         # vCard 3.0 <-> DTO mapping + non-destructive property patching
│   │   ├── operations.go           # Contacts domain methods (list, search, get, create, update, delete)
│   │   └── contacts_test.go        # Tests using httptest CardDAV server (including cross-host pod redirect)
│   └── mcpserver/
│       ├── server.go               # MCP Server constructor, HTTP mux (/mcp + /healthz)
│       ├── tools_mail.go           # 9 Mail MCP tools + JSON Schema input structs
│       ├── tools_calendar.go       # 6 Calendar MCP tools + JSON Schema input structs
│       ├── tools_contacts.go       # 6 Contacts MCP tools + JSON Schema input structs
│       └── server_test.go          # End-to-end Streamable HTTP client <-> server integration tests
├── .env                        # Live local secrets (gitignored — DO NOT read, log, or overwrite!)
├── .env.example                # Committed template documenting all supported env vars
├── .gitignore                  # Ignores .env, .env.* (!.env.example), bin/, etc.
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
| `MCP_HTTP_ADDR` | No | `:8080` | Listen address (`127.0.0.1:8080` or `:8080`) |
| `MCP_AUTH_TOKEN` | No | `""` | If non-empty, requests to `/mcp` must supply `Authorization: Bearer <token>` |
| `MCP_STATELESS` | No | `false` | Passed to `mcp.StreamableHTTPOptions{Stateless: ...}` |
| `ICLOUD_IMAP_ADDR` | No | `imap.mail.me.com:993` | IMAP TLS host:port |
| `ICLOUD_SMTP_HOST` | No | `smtp.mail.me.com` | SMTP STARTTLS host |
| `ICLOUD_SMTP_PORT` | No | `587` | SMTP port |
| `ICLOUD_CALDAV_URL` | No | `https://caldav.icloud.com` | CalDAV discovery endpoint |
| `ICLOUD_CARDDAV_URL` | No | `https://contacts.icloud.com` | CardDAV discovery endpoint |
| `ICLOUD_OP_TIMEOUT` | No | `30s` | Per-tool upstream operation timeout (`time.ParseDuration`) |

Startup behavior:
- Fail fast at startup if `ICLOUD_EMAIL` or `ICLOUD_APP_PASSWORD` is missing.
- Do **not** fail startup if iCloud is temporarily unreachable; perform DAV discovery lazily on first tool use (and cache it), so the HTTP server starts cleanly under systemd/Docker.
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
  4. Parse `homeSet` with `url.Parse(homeSet)`. If `u.Scheme != "" && u.Host != ""`, build `podOrigin := u.Scheme + "://" + u.Host`, create a **pod-bound** `caldav.NewClient(httpClient, podOrigin)` (or `carddav.NewClient`), and store `(podClient, u.Path)` behind a `sync.RWMutex`.
  5. Provide a `resetSession()` helper if a subsequent call fails with `401`/`404`/`5xx` pod migration errors so it can re-discover once automatically.

### 5.2 Filtering Non-Event CalDAV Collections (`internal/calendar`)

`FindCalendars` on iCloud returns scheduling collections (`inbox`, `outbox`, `notification`) and legacy `VTODO` reminder lists alongside actual calendars.
- Filter `FindCalendars` results:
  - Skip collections whose path ends with `/inbox/`, `/outbox/`, or `/notification/`.
  - If `len(cal.SupportedComponentSet) > 0`, only include calendars that list `"VEVENT"` in `SupportedComponentSet`.
- Note for tool descriptions: Apple moved modern upgraded iCloud Reminders off CalDAV onto private CloudKit APIs, so `calendar_*` tools strictly manage `VEVENT` calendar events.

### 5.3 Non-Destructive Updates for `.ics` Events and `.vcf` Contacts

iCloud events and contacts frequently contain Apple-specific properties (`X-APPLE-STRUCTURED-LOCATION`, `X-ABLabel`, `X-ABUID`, `PHOTO`, alarms, attendee partstats) that our MCP input structs won't model exhaustively.
- **`calendar_update_event`:** Fetch the existing `CalendarObject` via `GetCalendarObject(ctx, eventPath)` first, mutate only the fields explicitly supplied in the update request on the existing `*ical.Calendar` / `VEVENT`, increment `SEQUENCE`, update `DTSTAMP` / `LAST-MODIFIED`, and write back with `PutCalendarObject(ctx, eventPath, cal)`.
- **`contacts_update_contact`:** Fetch the existing `AddressObject` via `GetAddressObject(ctx, contactPath)` first, mutate only the fields explicitly supplied in the update request on the existing `vcard.Card` (preserving `PHOTO`, `X-AB*`, `UID`, etc.), update `REV`, and write back with `PutAddressObject(ctx, contactPath, card)`.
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
5. **MIME Charset & Body Extraction:**
   - Blank-import `_ "github.com/emersion/go-message/charset"` in `internal/mail/mime.go` so `iso-8859-1`, `windows-1252`, etc. parse cleanly.
   - Prefer `text/plain` inline body parts; if an email only has `text/html`, strip `<script>`/`<style>` blocks and HTML tags (`golang.org/x/net/html` tokenizer) into readable plain text so LLM clients aren't flooded with raw CSS/HTML tables (also allow an `include_raw_html: bool` flag on `mail_get_message` if needed).
   - Cap returned body text at `max_body_chars` (default `20000`, configurable per call) with a `[truncated ...]` marker.
6. **Automated Unsubscribe & Mandatory SSRF Protection (`internal/mail/unsubscribe.go`):**
   - **Header Parsing (RFC 2369 & RFC 8058):** Parse `List-Unsubscribe` by extracting `<...>` tokens rather than naively splitting on `,` (since URLs inside `<...>` may contain commas in query parameters). Check `List-Unsubscribe-Post` case-insensitively for `List-Unsubscribe=One-Click`.
   - **3-Tier Strategy:**
     1. **Tier 1 — RFC 8058 One-Click HTTPS POST (Preferred):** When `List-Unsubscribe-Post` contains `List-Unsubscribe=One-Click` and `List-Unsubscribe` includes an `https://` URI, send an HTTP `POST` with `Content-Type: application/x-www-form-urlencoded` and body `List-Unsubscribe=One-Click`. Treat `2xx` responses as `"unsubscribed"`.
     2. **Tier 2 — RFC 2369 `mailto:` Fallback:** When a `mailto:` URI is present in `List-Unsubscribe` (and Tier 1 is unavailable or returned non-`2xx`), parse the target email address plus `?subject=` and `?body=` query parameters (defaulting empty subject/body to `"Unsubscribe"`) and send via the configured iCloud SMTP sender.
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

### 5.6 Built-In CLI Connection Smoke-Test (`icloud-mcp --check`)

Support `--check` (via standard `flag` package in `cmd/icloud-mcp/main.go`) so the user can verify credentials and network connectivity from the terminal before wiring up an MCP client:
- Execute all 4 checks sequentially (or concurrently with ordered output), each bounded by `cfg.OpTimeout`, and run **all** 4 even if an earlier check fails so the user gets complete diagnostics in one run:
  1. **Mail (IMAP):** Dial `cfg.IMAPAddr`, authenticate, and list mailboxes (`[PASS] Mail IMAP (<addr>): authenticated, <N> mailboxes found`).
  2. **Mail (SMTP):** Perform an auth-only handshake against `cfg.SMTPHost:cfg.SMTPPort` (STARTTLS + SMTP `PLAIN`/`LOGIN` auth via `wneessen/go-mail`'s `DialWithContext` + `Close`, **without** sending any message) (`[PASS] Mail SMTP (<host>:<port>): STARTTLS + auth succeeded`).
  3. **Calendar (CalDAV):** Run principal + home-set discovery, pod rebinding, and `ListCalendars` (`[PASS] Calendar CalDAV: pod <host>, <N> event calendars found`).
  4. **Contacts (CardDAV):** Run principal + home-set discovery, pod rebinding, and `ListAddressBooks` (`[PASS] Contacts CardDAV: pod <host>, <N> address books found`).
- Print clear `[PASS]` / `[FAIL]` lines to stdout/stderr (never printing `ICLOUD_APP_PASSWORD`) and exit `0` only if all 4 pass (`os.Exit(1)` otherwise).

---

## 6. Complete MCP Tool Catalog (21 Tools)

Use `mcp.AddTool` with typed Go input structs (`json` + `jsonschema` struct tags). Return domain/upstream errors as tool error results (`IsError: true` or SDK-idiomatic error return—verify how `go-sdk` formats handler errors via `go doc mcp.AddTool`) with clear, actionable messages for the LLM.

### 6.1 Mail Tools (`internal/mcpserver/tools_mail.go`)

1. **`mail_list_mailboxes`**
   - **Args:** `{ include_counts?: bool (default true) }`
   - **Behavior:** Lists all IMAP mailboxes with name, delimiter, special-use role (`inbox`, `sent`, `drafts`, `trash`, `archive`, `junk`, or `custom`), and (if `include_counts`) total/unseen message counts.

2. **`mail_search_messages`**
   - **Args:** `{ mailbox?: string (default "INBOX"), query?: string, from?: string, to?: string, subject?: string, since?: string (YYYY-MM-DD or RFC3339), before?: string, unread_only?: bool, flagged_only?: bool, newsletters_only?: bool, limit?: int (default 25, max 100) }`
   - **Behavior:** Runs `UIDSearch` with `imap.SearchCriteria`, sorts UIDs descending (newest first), slices up to `limit`, and `Fetch`es `UID`, `Flags`, `InternalDate`, `RFC822.SIZE`, `Envelope` (Subject, From, To, Cc, Date, Message-ID), **plus** `BODY.PEEK[HEADER.FIELDS (LIST-UNSUBSCRIBE LIST-UNSUBSCRIBE-POST LIST-ID)]`. Each summary includes `is_newsletter` (`true` when `List-Unsubscribe` or `List-ID` is present), `has_one_click_unsubscribe` (`bool`), and `list_id` (making inbox triage & newsletter summarization fast in a single call). If `newsletters_only == true`, filters results to messages with `is_newsletter == true`.

3. **`mail_get_message`**
   - **Args:** `{ mailbox?: string (default "INBOX"), uid: uint32, mark_as_read?: bool (default false), include_raw_html?: bool (default false), max_body_chars?: int (default 20000) }`
   - **Behavior:** Fetches message by UID using `BODY.PEEK[]` (when `mark_as_read == false`, so reading an email does **not** implicitly mark it read unless requested!). Returns headers (`From`, `To`, `Cc`, `Reply-To`, `Subject`, `Date`, `Message-ID`, `In-Reply-To`, `References`), flags, `unsubscribe` metadata (`can_unsubscribe`, `method`: `"one_click_post" | "mailto" | "web_link" | "none"`, `list_id`, `web_url`), extracted body text, optional raw HTML, and attachment list (`filename`, `content_type`, `size_bytes`).

4. **`mail_send_message`**
   - **Args:** `{ to: []string, cc?: []string, bcc?: []string, subject: string, body: string, html_body?: string, reply_to?: string, in_reply_to?: string, references?: []string }`
   - **Behavior:** Validates recipients and non-empty subject/body, sets `From` (`ICLOUD_FROM_EMAIL` / `ICLOUD_FROM_NAME`), attaches `In-Reply-To` / `References` headers when replying in a thread, and sends via `smtp.mail.me.com:587` with STARTTLS + SMTP `PLAIN`/`LOGIN` auth. Does **not** `IMAP APPEND` to `Sent Messages`.

5. **`mail_create_draft`**
   - **Args:** `{ to?: []string, cc?: []string, bcc?: []string, subject: string, body: string, html_body?: string, in_reply_to?: string, references?: []string }`
   - **Behavior:** Builds RFC 5322 MIME message and `APPEND`s to the resolved `Drafts` mailbox with `\Draft` and `\Seen` flags. Returns the target mailbox and (if `APPENDUID` is returned) the assigned UID.

6. **`mail_update_flags`**
   - **Args:** `{ mailbox?: string (default "INBOX"), uids: []uint32, seen?: *bool, flagged?: *bool, answered?: *bool }`
   - **Behavior:** Uses `UID STORE` (`+FLAGS.SILENT` / `-FLAGS.SILENT`) on `imap.UIDSet` for each non-nil boolean flag.

7. **`mail_move_message`**
   - **Args:** `{ source_mailbox?: string (default "INBOX"), uids: []uint32, destination_mailbox: string }`
   - **Behavior:** Resolves aliases (`"trash"`, `"archive"`, `"junk"`, `"inbox"`) or exact mailbox name, and executes `UID MOVE` (via `client.Move(uidSet, dest)`).

8. **`mail_delete_message`**
   - **Args:** `{ mailbox?: string (default "INBOX"), uids: []uint32, permanent?: bool (default false) }`
   - **Behavior:** If `permanent == false` and `mailbox` is not already Trash (`Deleted Messages`), moves the UIDs to Trash. If `permanent == true` (or already in Trash with `permanent == true`), marks `\Deleted` via `Store` and calls `UID EXPUNGE` (or `Expunge`).

9. **`mail_unsubscribe`**
   - **Args:** `{ mailbox?: string (default "INBOX"), uid: uint32, dry_run?: bool (default false), archive_after?: bool (default false) }`
   - **Behavior:** Fetches the message via `BODY.PEEK[]` and executes the 3-tier unsubscribe workflow from Section 5.4.6 (`one_click_post` -> `mailto` -> `manual_action_required` web link fallback, respecting `dry_run` when `true`). If `archive_after == true` and automated unsubscribe succeeded (`status == "unsubscribed"`), moves the message to `Archive`. Returns `{ status: "unsubscribed" | "dry_run" | "manual_action_required" | "not_found", method, target, from, subject, archived }`.

### 6.2 Calendar Tools (`internal/mcpserver/tools_calendar.go`)

1. **`calendar_list_calendars`**
   - **Args:** `{}`
   - **Behavior:** Discovers event-supporting CalDAV calendars and returns `path` (identifier), `name`, `description`, and `read_only`.

2. **`calendar_list_events`**
   - **Args:** `{ calendar_path?: string (optional; queries all calendars if omitted), start?: string (RFC3339, default now), end?: string (RFC3339, default start + 7d), query?: string }`
   - **Behavior:** Executes `QueryCalendar` with `CompFilter` (`VCALENDAR` -> `VEVENT` with `Start`/`End` time-range filter). Optionally filters client-side by case-insensitive `query` substring across `SUMMARY`, `DESCRIPTION`, `LOCATION`, and `ATTENDEE`. Returns sorted event summaries (`event_path`, `calendar_path`, `uid`, `summary`, `start`, `end`, `all_day`, `location`, `status`, `rrule`, `is_recurring`).

3. **`calendar_get_event`**
   - **Args:** `{ event_path?: string, calendar_path?: string, uid?: string }` *(accept either `event_path` directly, or `calendar_path` + `uid` lookup)*
   - **Behavior:** Returns full event details including `uid`, `event_path`, `summary`, `description`, `location`, `url`, `start`, `end`, `timezone`, `all_day`, `status`, `rrule`, `organizer`, `attendees` (`email`, `name`, `partstat`), and `reminders_minutes`.

4. **`calendar_create_event`**
   - **Args:** `{ calendar_path: string, summary: string, start: string (RFC3339 or YYYY-MM-DD when all_day), end: string (RFC3339 or YYYY-MM-DD when all_day), all_day?: bool, timezone?: string, location?: string, description?: string, url?: string, attendees?: []string, rrule?: string, reminder_minutes?: *int }`
   - **Behavior:** Generates `uid := uuid.NewString()`, builds `VCALENDAR` (`VERSION:2.0`, `PRODID:-//icloud-mcp//EN`) + `VEVENT` (+ optional `VALARM` with `ACTION:DISPLAY` and `-PT<N>M` trigger), and writes via `PutCalendarObject` to `<calendar_path>/<uid>.ics`. Returns created `event_path` and `uid`.

5. **`calendar_update_event`**
   - **Args:** `{ event_path: string, summary?: *string, start?: *string, end?: *string, all_day?: *bool, timezone?: *string, location?: *string, description?: *string, url?: *string, attendees?: []string, rrule?: *string, reminder_minutes?: *int }`
   - **Behavior:** Fetches existing `.ics` at `event_path`, patches only non-nil fields while preserving all other iCal properties, increments `SEQUENCE`, updates `LAST-MODIFIED`/`DTSTAMP`, and saves via `PutCalendarObject`.

6. **`calendar_delete_event`**
   - **Args:** `{ event_path: string }`
   - **Behavior:** Deletes the event via `caldavClient.RemoveAll(ctx, eventPath)`.

### 6.3 Contacts Tools (`internal/mcpserver/tools_contacts.go`)

1. **`contacts_list_address_books`**
   - **Args:** `{}`
   - **Behavior:** Lists CardDAV address books (`path`, `name`, `description`).

2. **`contacts_search_contacts`**
   - **Args:** `{ query?: string, address_book_path?: string (optional; defaults to primary/all address books), limit?: int (default 50, max 200) }`
   - **Behavior:** Queries address book(s) (using CardDAV `AddressBookQuery` or fetching vCards and matching case-insensitively in Go across `FN`, `N`, `EMAIL`, `TEL` digits-normalized, `ORG`, `NICKNAME`, and `NOTE` — client-side matching over returned vCards is recommended as a fallback because iCloud's XML `text-match` filter on phone formatting can miss punctuation differences). Returns concise contact summaries (`contact_path`, `uid`, `full_name`, `emails`, `phones`, `organization`).

3. **`contacts_get_contact`**
   - **Args:** `{ contact_path?: string, uid?: string }`
   - **Behavior:** Fetches and parses full vCard details (`contact_path`, `uid`, `full_name`, `given_name`, `family_name`, `middle_name`, `prefix`, `suffix`, `nickname`, `organization`, `title`, `emails` with type/label, `phones` with type/label, `addresses` with type/street/city/region/postal_code/country, `birthday`, `urls`, `note`).

4. **`contacts_create_contact`**
   - **Args:** `{ address_book_path?: string (optional; auto-selects default address book if omitted), given_name?: string, family_name?: string, full_name?: string, organization?: string, title?: string, emails?: []LabeledValue, phones?: []LabeledValue, addresses?: []PostalAddress, birthday?: string (YYYY-MM-DD), urls?: []string, note?: string }`
   - **Behavior:** Generates `uid := uuid.NewString()`, constructs a valid **vCard 3.0** (`VERSION:3.0`, `PRODID`, `UID`, computed `FN` if omitted, structured `N` even if one of given/family is blank), and writes via `PutAddressObject` to `<address_book_path>/<uid>.vcf`.

5. **`contacts_update_contact`**
   - **Args:** `{ contact_path: string, given_name?: *string, family_name?: *string, full_name?: *string, organization?: *string, title?: *string, emails?: []LabeledValue, phones?: []LabeledValue, addresses?: []PostalAddress, birthday?: *string, urls?: []string, note?: *string }`
   - **Behavior:** Fetches existing `.vcf` at `contact_path`, updates only provided fields (recomputing `FN` cleanly if `given_name`/`family_name` changed and `full_name` wasn't explicitly overridden, while keeping `PHOTO` and `X-AB*` intact), and saves via `PutAddressObject`.

6. **`contacts_delete_contact`**
   - **Args:** `{ contact_path: string }`
   - **Behavior:** Deletes the `.vcf` resource via `carddavClient.RemoveAll(ctx, contactPath)`.

---

## 7. Step-by-Step Execution & Verification Checklist for Coding Agent

Execute the implementation in these ordered phases:

### Phase 1: Module Init & API Inspection
1. Check `git remote -v`. Initialize `go.mod`, add all dependencies from Section 2, and run `go doc` on `mcp`, `imapclient`, `caldav`, `carddav`, `ical`, `vcard`, and `go-mail` to confirm exact type signatures.
2. Implement `internal/config` + unit tests (`config_test.go`).
3. Implement `internal/httpx` (`middleware.go` for constant-time Bearer auth + `/healthz` + logging; `dav_transport.go` for `.icloud.com`-scoped BasicAuth preservation & redirect method preservation) + unit tests (`httpx_test.go`, explicitly testing cross-subdomain redirect to `p42-caldav.icloud.com` vs untrusted redirect to `evil.example.com`).

### Phase 2: Domain Services & Local Protocol Tests
4. Implement `internal/mail` (`mime.go`, `unsubscribe.go`, `service.go`, `operations.go`) + `mail_test.go` using `emersion/go-imap/v2/imapserver` + `imapmemserver` (and lightweight local test SMTP + HTTP servers) to test mailbox discovery, newsletter header search, `BODY.PEEK` non-destructive read, draft creation, flag updates, move/delete, and `mail_unsubscribe` (RFC 8058 One-Click `POST`, RFC 2369 `mailto:`, angle-bracket comma parsing, HTML link fallback, and SSRF private-IP rejection).
5. Implement `internal/calendar` (`service.go`, `ical_mapper.go`, `operations.go`) + `calendar_test.go` using an `httptest.Server` simulating CalDAV discovery -> regional pod redirect -> `QueryCalendar` / `PutCalendarObject` (including verifying non-destructive `update_event` preserves unknown `X-APPLE-*` properties).
6. Implement `internal/contacts` (`service.go`, `vcard_mapper.go`, `operations.go`) + `contacts_test.go` using an `httptest.Server` simulating CardDAV discovery -> regional pod redirect -> vCard 3.0 create/search/non-destructive update (verifying `PHOTO` and `X-AB*` preservation).

### Phase 3: MCP Server Wiring, Docs & End-to-End Verification
7. Implement `internal/mcpserver` registering all 21 tools on `*mcp.Server` and wiring `mcp.NewStreamableHTTPHandler` + Bearer middleware + `/healthz`.
8. Write `internal/mcpserver/server_test.go` spinning up an `httptest.Server` of the full MCP HTTP mux and connecting to it with the official SDK's `mcp.NewClient` + `mcp.StreamableClientTransport`:
   - Verify `/healthz` returns `200 OK` without auth.
   - Verify `/mcp` returns `401 Unauthorized` without Bearer token and `200 OK` with valid Bearer token.
   - Verify `ListTools` returns all 21 tools with valid JSON schemas.
   - Execute at least one tool call per domain (`mail_list_mailboxes`, `calendar_list_calendars`, `contacts_list_address_books`) end-to-end over Streamable HTTP.
9. Implement `cmd/icloud-mcp/main.go` (including `--check` preflight mode + normal HTTP server mode with `SIGINT`/`SIGTERM` graceful shutdown) and `README.md`.
   - `README.md` must include:
     1. **4-Step Quickstart:** (a) generating an Apple App-Specific Password at `https://account.apple.com` (*Sign-In and Security → App-Specific Passwords*), (b) `cp .env.example .env` + `openssl rand -hex 32` for `MCP_AUTH_TOKEN`, (c) `go build -o bin/icloud-mcp ./cmd/icloud-mcp`, and (d) `./bin/icloud-mcp --check` followed by `./bin/icloud-mcp`.
     2. **Hermes Agent & Generic MCP Client Configuration:**
        - **Hermes Agent (`~/.hermes/config.yaml` + `~/.hermes/.env`):** Copy-pasteable `mcp_servers.icloud` YAML snippet (`url: "http://127.0.0.1:8080/mcp"`, `headers.Authorization: "Bearer ${ICLOUD_MCP_TOKEN}"`, `enabled: true`) plus `hermes mcp test icloud` verification command.
        - **Generic Streamable HTTP MCP JSON:** Copy-pasteable JSON snippet for other MCP hosts (Antigravity, Claude, MCP Inspector).
     3. **Running Always-On as a Linux Service (`systemd --user`):** Copy-pasteable `~/.config/systemd/user/icloud-mcp.service` unit file using `EnvironmentFile`, `ExecStart`, `Restart=on-failure`, plus `systemctl --user daemon-reload && systemctl --user enable --now icloud-mcp` and `loginctl enable-linger $USER`.
     4. **Tool Reference Table:** Brief summary of all 21 tools across Mail (including `mail_unsubscribe`), Calendar, and Contacts.
   - Note: `.gitignore`, `.env.example`, and a live gitignored `.env` already exist in the workspace—keep `.env.example` in sync with `internal/config`, and **never read, overwrite, or delete `.env`**.
10. Run final verification in a single command:
    ```bash
    go vet ./... && go test -race -v ./... && go build -o bin/icloud-mcp ./cmd/icloud-mcp
    ```
