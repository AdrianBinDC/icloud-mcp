# ☁️ icloud-mcp

> **Your Apple iCloud Mail, Calendar, and Contacts — natively on Linux, in a 14 MB Go container, over Streamable HTTP MCP.**

**Protocol:** Streamable HTTP (stateless only), dual-era — protocol versions `2026-07-28`, `2025-11-25`, `2025-06-18`, `2025-03-26`, and `2024-11-05`. Modern clients negotiate via `server/discover`; `tools/list` and `server/discover` carry cache hints (`ttlMs: 300000`, `cacheScope: "public"`). The server exposes **tools only** — no resources, prompts, elicitation, sampling, roots, completion, logging notifications, Tasks/Apps/Skills extensions, or stdio transport — and its capabilities advertise nothing else.

`icloud-mcp` gives AI agents like **Hermes**, Claude, and any MCP-compatible client fast, secure, always-on access to your Apple iCloud account using open standards (**IMAP/SMTP**, **CalDAV**, **CardDAV**) and an **Apple App-Specific Password** — **no macOS, no AppleScript, and no headless browser required.**

---

## ✨ Why `icloud-mcp`?

- **📬 Smarter Mail & One-Click Unsubscribe** — Built-in newsletter detection (`List-Unsubscribe` / `List-ID`) lets agents triage your inbox in a single call and automatically unsubscribe via **RFC 8058 One-Click `POST`** (with SSRF protection) or **RFC 2369 `mailto:`** — no browser needed.
- **📅 Real Recurring Calendar Support** — Expands RFC 5545 `RRULE`, `EXDATE`, `RECURRENCE-ID`, and `TZID` occurrences into concrete dates so *"what's on my calendar today?"* actually works, with single-instance edits/cancellations, cross-calendar moves, RSVP responses, ETag locking, and preserved Apple `X-*` properties.
- **📇 Lossless vCard 3.0 Contacts** — Fast multi-token & phone-digit-normalized search with pagination and Apple group filtering, non-destructive updates preserving `PHOTO`s and Apple `X-AB*` fields, ETag locking, `dry_run` previews, and explicit `confirm_name` deletion guards.
- **🔒 Built for Autonomous Agents** — Keeps your Apple App-Specific Password locked inside a hardened, read-only, non-root `distroless` container (`~14 MB`), while clients only see a revocable `MCP_AUTH_TOKEN` Bearer token. Includes server-side `ICLOUD_READ_ONLY` and `ICLOUD_DISABLE_SEND` kill-switches.
- **🩺 Zero-Guesswork Diagnostics** — Run `icloud-mcp --check` to test IMAP, SMTP STARTTLS, CalDAV pod discovery, and CardDAV in 2 seconds before hooking up a client.

### 💬 Things You Can Ask Your Agent
- *"Summarize my unread emails from today and separate real people from newsletters."*
- *"Show me the newsletters from the past week and unsubscribe from these three (dry run first)."*
- *"What's on my calendar tomorrow, and add a 30-minute dentist appointment Friday at 2 PM with a 15-minute reminder?"*
- *"Look up Sarah's phone number and email from my Contacts and draft a reply to her last message."*

---

## 🚀 Quickstart (4 Steps)

### 1. Create an Apple App-Specific Password
Standard Apple Account passwords cannot be used with IMAP/CalDAV/CardDAV.
1. Sign in at [account.apple.com](https://account.apple.com).
2. Go to **Sign-In and Security → App-Specific Passwords**.
3. Click **Generate an app-specific password**, name it `icloud-mcp`, and copy the `xxxx-xxxx-xxxx-xxxx` code.

### 2. Configure `.env`
```bash
cp .env.example .env
openssl rand -hex 32   # paste into MCP_AUTH_TOKEN in .env
```
Fill in `ICLOUD_EMAIL`, `ICLOUD_APP_PASSWORD`, and `MCP_AUTH_TOKEN` in `.env` (gitignored and excluded from Docker builds).

> **`MCP_PORT` is the single source of truth** (default `18420`). Change it once in `.env` and Go, Docker port mapping, and `--healthcheck` all follow automatically.

### 3. Build & Verify Connectivity (`--check`)

**With Docker (Recommended):**
```bash
docker compose build
docker compose run --rm icloud-mcp --check
```

**Or bare-metal Go (`1.27+`):**
```bash
go build -o bin/icloud-mcp ./cmd/icloud-mcp
./bin/icloud-mcp --check
```

You should see all four protocols pass:
```text
[PASS] Mail IMAP (imap.mail.me.com:993): authenticated, 7 mailboxes found
[PASS] Mail SMTP (smtp.mail.me.com:587): STARTTLS + auth succeeded
[PASS] Calendar CalDAV: pod p51-caldav.icloud.com:443, 10 event calendars found
[PASS] Contacts CardDAV: pod p51-contacts.icloud.com:443, 1 address books found
```

### 4. Start the Server
```bash
docker compose up -d
curl -s http://127.0.0.1:18420/healthz
# {"status":"ok","version":"0.2.0"}
```

---

## 🐳 Docker Deployment

[Dockerfile](Dockerfile) builds a static `CGO_ENABLED=0` binary (with embedded IANA `time/tzdata`) into `gcr.io/distroless/static-debian12:nonroot` (~14 MB, non-root UID `65532`, Mozilla CA certs, zero shell). [compose.yaml](compose.yaml) runs with `read_only: true`, `cap_drop: [ALL]`, `no-new-privileges:true`, and binds strictly to `127.0.0.1:${MCP_PORT:-18420}`.

```bash
docker compose run --rm icloud-mcp --check   # Preflight all 4 iCloud services
docker compose up -d                         # Start always-on container
docker compose ps                            # Confirm (healthy) status
docker compose logs -f                       # Stream logs
docker compose down                          # Stop & remove container
```

---

## 🔌 Connecting MCP Clients

### Hermes Agent (Recommended: `hermes mcp add`)
Register the server via the Hermes CLI (Hermes only ever holds your `MCP_AUTH_TOKEN`, never your Apple credentials):

```bash
hermes mcp add icloud --url http://127.0.0.1:18420/mcp --auth header
```

Hermes stores the Bearer token in `~/.hermes/.env` as `MCP_ICLOUD_API_KEY` and writes the `${MCP_ICLOUD_API_KEY}` template into `~/.hermes/config.yaml`.

Verify & refresh Hermes:
```bash
hermes mcp test icloud
hermes gateway restart   # if running the Hermes messaging gateway so it picks up updated tool schemas
```

### Any Streamable HTTP MCP Client (JSON)
```json
{
  "mcpServers": {
    "icloud": {
      "url": "http://127.0.0.1:18420/mcp",
      "headers": {
        "Authorization": "Bearer <MCP_AUTH_TOKEN>"
      }
    }
  }
}
```

---

## 🔐 Authentication Model

`icloud-mcp` uses a **custom static Bearer token** (`MCP_AUTH_TOKEN`), not OAuth. Authorization is optional in the MCP authorization spec and custom strategies are allowed, so no OAuth Protected Resource Metadata endpoint is served and clients must not expect a `resource_metadata`/`scope` challenge: unauthenticated requests to `/mcp` get `401` with `WWW-Authenticate: Bearer`. Send the token as `Authorization: Bearer <MCP_AUTH_TOKEN>` on every `/mcp` request (`/healthz` is unauthenticated). Requests with a present-but-invalid `Origin` header are rejected with `403` before auth runs; non-browser clients send no `Origin` and are unaffected. Keep the token secret — it is the only credential MCP clients ever see; your Apple App-Specific Password never leaves the server.

---

## ⚙️ Configuration & Safety Switches

| Variable | Required | Default | Description |
|---|---|---|---|
| `ICLOUD_EMAIL` | **Yes** | — | Apple Account email for IMAP, SMTP, CalDAV, CardDAV |
| `ICLOUD_APP_PASSWORD` | **Yes** | — | Apple App-Specific Password |
| `ICLOUD_FROM_EMAIL` | No | `ICLOUD_EMAIL` | Sender address (`@icloud.com`, `@me.com`, or Custom Domain alias) |
| `ICLOUD_FROM_NAME` | No | `""` | Display name for outgoing mail/drafts |
| `MCP_PORT` | No | `18420` | Single source of truth for HTTP port (Go, Docker, `--healthcheck`) |
| `MCP_BIND_HOST` | No | `127.0.0.1` | Bind host (`compose.yaml` sets `0.0.0.0` inside Docker; host stays `127.0.0.1`) |
| `MCP_AUTH_TOKEN` | No | `""` | Bearer token required on `/mcp` when set |
| `MCP_RATE_LIMIT_RPS` | No | `20` | `/mcp` token-bucket refill rate per client IP (requests/sec); `/healthz` is never throttled |
| `MCP_RATE_LIMIT_BURST` | No | `100` | `/mcp` token-bucket burst capacity per client IP; over-limit requests get `429` + `Retry-After` |
| `MCP_LOG_LEVEL` | No | `info` | Structured log verbosity (`debug`, `info`, `warn`, `error`); never logs message contents or secrets |
| `MCP_LOG_FORMAT` | No | `text` | Log output format (`text` or `json`) |
| `ICLOUD_READ_ONLY` | No | `false` | **Kill-switch:** blocks all mutating tools across Mail, Calendar, and Contacts |
| `ICLOUD_DISABLE_SEND` | No | `false` | **Kill-switch:** blocks `mail_send_message` and `mailto:` unsubscribe sends (drafts/calendar/contacts writes stay allowed) |
| `ICLOUD_OP_TIMEOUT` | No | `30s` | Per-tool upstream operation timeout |

---

## 🛠️ Tool Reference (26 Tools)

### 📬 Mail (11 Tools)
| Tool | Mode | What it does |
|---|---|---|
| `mail_list_mailboxes` | Read | List IMAP folders, special-use roles, and message/unread counts |
| `mail_search_messages` | Read | Search newest-first by UID with `total_matched`, `has_more`, `before_uid` cursor pagination, `mode` (`full`/`lite`/`uids_only`), and newsletter detection |
| `mail_get_message` | Read | Non-destructive `BODY.PEEK` read (headers, cleaned text, unsubscribe info, attachments) |
| `mail_send_message` | Send | Send via `smtp.mail.me.com:587` STARTTLS with reply threading (`in_reply_to`/`references`) |
| `mail_create_draft` | Write | Save RFC 5322 draft into iCloud `Drafts` (`\Draft`, `\Seen`) |
| `mail_update_flags` | Write | Toggle `seen`, `flagged`, or `answered` flags by UID |
| `mail_move_message` | Write | Move by UID (supports aliases: `inbox`, `archive`, `trash`, `junk`, `sent`, `drafts`) |
| `mail_delete_message` | Write* | Delete specific UIDs with `dry_run` (*read-only safe*), `expected_from` sender-scope guard, and exact `deleted`/`missing`/`skipped` UIDs |
| `mail_delete_by_filter` | Write* | Server-side bulk delete by filter (`from`, `newsletters_only`, `exclude_from`) with `dry_run` grouped sender breakdown — zero UIDs in LLM context |
| `mail_move_by_filter` | Write* | Server-side bulk move by filter to `destination_mailbox` with `dry_run` grouped sender breakdown |
| `mail_unsubscribe` | Write* | 3-tier unsubscribe: RFC 8058 One-Click `POST` (SSRF-safe) → RFC 2369 `mailto:` → manual link; supports `dry_run` (*read-only safe*) and `archive_after` |

### 📅 Calendar (9 Tools)
| Tool | Mode | What it does |
|---|---|---|
| `calendar_list_calendars` | Read | Discover `VEVENT`-capable calendars (skips `/inbox/`, `/outbox/`, and legacy `VTODO` lists) |
| `calendar_list_events` | Read | Parallel multi-calendar time-range query with RFC 5545 `RRULE`/`EXDATE`/`RECURRENCE-ID`/`TZID` expansion, `timezone`, `limit`, `total_matched`/`has_more`, and partial-failure `warnings` |
| `calendar_get_event` | Read | Fetch full event details (including `exdates`, `overrides`, `status`, `transparency`, `etag`) by `event_path` or `calendar_path` + `uid` |
| `calendar_create_event` | Write | Create a `VEVENT` (auto-selects default writable calendar if omitted) with timezone, `status`, `transparency`, attendees, `RRULE`, and single or multiple `VALARM` reminders |
| `calendar_update_event` | Write | Non-destructive patch preserving Apple `X-*` properties and incrementing `SEQUENCE`; supports single-instance `recurrence_id` overrides, ETag locking, `status`/`transparency`, and clearing/replacing reminders |
| `calendar_delete_event` | Write* | Delete by `event_path` or `uid` with `dry_run` (*read-only safe*), single-occurrence `recurrence_id` exclusion (`EXDATE`), `delete_series` guard, and ETag locking |
| `calendar_move_event` | Write* | Losslessly move an event `.ics` (including overrides, alarms, and Apple `X-*` properties) to another calendar with `dry_run` (*read-only safe*) and ETag locking |
| `calendar_delete_calendar` | Write* | Delete an entire calendar collection and all its events with `dry_run` (*read-only safe*), `confirm_calendar_name` guard, and read-only / last-writable-calendar protection |
| `calendar_respond_event` | Write | RSVP (`accepted`, `declined`, `tentative`) to an invitation or a single recurring occurrence (`recurrence_id`) via `ATTENDEE` `PARTSTAT` update |

### 📇 Contacts (6 Tools)
| Tool | Mode | What it does |
|---|---|---|
| `contacts_list_address_books` | Read | Discover CardDAV address books sorted deterministically by name then path |
| `contacts_search_contacts` | Read | Multi-token search across `FN`/`N`/`EMAIL`/`TEL`/`ORG`/`TITLE`/`NICKNAME`/`NOTE`/`ADR`/`URL`/`CATEGORIES`/`X-ABLABEL` + phone-digit normalization, with `limit`/`offset`/`total_matched`/`has_more`/`next_offset` pagination, default Apple group-card filtering (`include_groups`), scoped props (`AllProp` fallback), and partial-failure `warnings` |
| `contacts_get_contact` | Read | Fetch full vCard details (including yearless `--MM-DD` birthdays, `etag`, `address_book_path`, `is_group`, `has_photo`) by `contact_path` or `uid` (server-side `PropFilter` with case-insensitive fallback) |
| `contacts_create_contact` | Write | Create a vCard 3.0 contact (`If-None-Match: *`) in a writable address book with `YYYY-MM-DD`/`--MM-DD` birthday validation (`X-APPLE-OMIT-YEAR=1604`), `mobile` → `CELL` normalization, and `X-ABSHOWAS:COMPANY` for org-only cards |
| `contacts_update_contact` | Write* | Non-destructive patch with `dry_run` (*read-only safe*), ETag `If-Match` locking, preserved `PHOTO`/Apple `X-*` fields, orphaned `X-ABLABEL`/`X-ABADR` pruning, `\;` escape hygiene, org-only `FN` sync, and no-op / blank-item guards |
| `contacts_delete_contact` | Write* | Delete by `contact_path` or `uid` with `dry_run` (*read-only safe*), explicit `confirm_name` guard, ETag `If-Match` locking, collection-path rejection, and Apple group-card protection |

---

## 🧪 Testing & Bare-Metal Service

### Offline Test Suite (No Live Credentials Needed)
Every package ships with local protocol tests (`imapmemserver`, mock SMTP, dual-host CalDAV/CardDAV redirect servers, SSRF tests, and end-to-end Streamable HTTP MCP client tests):
```bash
go vet ./...
go test -race -count=1 ./...
```

### Opt-In Read-Only Live Smoke Test
```bash
go test -tags=live -v ./cmd/icloud-mcp -run TestLiveSmoke
```

<details>
<summary><strong>Alternative: Run Bare-Metal via <code>systemd --user</code> (click to expand)</strong></summary>

Create `~/.config/systemd/user/icloud-mcp.service`:
```ini
[Unit]
Description=iCloud Streamable HTTP MCP Server
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=%h/dev/icloud-mcp
EnvironmentFile=%h/dev/icloud-mcp/.env
ExecStart=%h/dev/icloud-mcp/bin/icloud-mcp
Restart=on-failure
RestartSec=5s

[Install]
WantedBy=default.target
```

Enable and keep running after logout:
```bash
systemctl --user daemon-reload
systemctl --user enable --now icloud-mcp
loginctl enable-linger "$USER"
journalctl --user -u icloud-mcp -f
```
</details>

---

## 📚 Architecture & Design Spec
See [docs/HANDOFF.md](docs/HANDOFF.md) for the full architecture specification, iCloud CalDAV/CardDAV/IMAP protocol quirks, and testing design.
