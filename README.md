# icloud-mcp

A standalone, hardened **Streamable HTTP Model Context Protocol (MCP) server in Go** for **Apple iCloud Mail, Calendar, and Contacts**. Runs natively on Linux and in Docker (`~15–20 MB` distroless image) using standard protocols (**IMAP/SMTP**, **CalDAV**, **CardDAV**) and an **Apple App-Specific Password** — no macOS, AppleScript, or headless browser required.

### Highlights
- **21 MCP Tools** across Mail (including newsletter detection + 3-tier RFC 8058/2369 automated `mail_unsubscribe`), Calendar (with RFC 5545 `RRULE` recurrence expansion + non-destructive updates), and Contacts (vCard 3.0 + non-destructive updates preserving `PHOTO` and Apple `X-AB*` properties).
- **Credential Isolation:** Keep your Apple App-Specific Password strictly inside this server/container while MCP clients (like Hermes Agent) authenticate only with a revocable `MCP_AUTH_TOKEN` Bearer token.
- **Safety Kill-Switches:** Optional `ICLOUD_READ_ONLY=true` and `ICLOUD_DISABLE_SEND=true` server-side toggles.
- **Built-in Preflight & Healthcheck:** `icloud-mcp --check` verifies IMAP, SMTP (auth-only), CalDAV, and CardDAV before connecting any client; `icloud-mcp --healthcheck` powers Docker's native `HEALTHCHECK`.

---

## 4-Step Quickstart

### 1. Generate an Apple App-Specific Password
Standard Apple Account passwords do not work with IMAP/CalDAV/CardDAV.
1. Sign in at [https://account.apple.com](https://account.apple.com).
2. Navigate to **Sign-In and Security → App-Specific Passwords**.
3. Click **Generate an app-specific password**, name it `icloud-mcp`, and copy the `xxxx-xxxx-xxxx-xxxx` code.

### 2. Configure `.env`
```bash
cp .env.example .env
openssl rand -hex 32   # paste output into MCP_AUTH_TOKEN in .env
```
Fill in `ICLOUD_EMAIL`, `ICLOUD_APP_PASSWORD`, and `MCP_AUTH_TOKEN` inside `.env` (`.env` is gitignored and excluded from Docker build contexts).

### 3. Build & Verify Credentials (`--check`)

**With Docker (Recommended):**
```bash
docker compose build
docker compose run --rm icloud-mcp --check
```

**Or bare-metal Go (`go 1.27+`):**
```bash
go build -o bin/icloud-mcp ./cmd/icloud-mcp
./bin/icloud-mcp --check
```

Expected output:
```text
[PASS] Mail IMAP (imap.mail.me.com:993): authenticated, 6 mailboxes found
[PASS] Mail SMTP (smtp.mail.me.com:587): STARTTLS + auth succeeded
[PASS] Calendar CalDAV: pod p42-caldav.icloud.com:443, 3 event calendars found
[PASS] Contacts CardDAV: pod p42-contacts.icloud.com:443, 1 address books found
```

### 4. Start the Server
```bash
# Docker (always-on, hardened, loopback-only on host 127.0.0.1:${MCP_PORT:-18420})
docker compose up -d

# Or bare-metal
./bin/icloud-mcp
```

Verify health:
```bash
curl -s http://127.0.0.1:18420/healthz
# {"status":"ok","version":"0.1.0"}
```

---

## Docker Deployment

The included [Dockerfile](Dockerfile) builds a static `CGO_ENABLED=0` binary (with embedded IANA `time/tzdata`) into `gcr.io/distroless/static-debian12:nonroot` (no shell, non-root UID `65532`, Mozilla CA certs included). [compose.yaml](compose.yaml) runs it with `read_only: true`, `cap_drop: [ALL]`, `no-new-privileges:true`, and uses `MCP_PORT` (default `18420`) as the single source of truth for container, host (`127.0.0.1:${MCP_PORT}:${MCP_PORT}`), and `--healthcheck`.

```bash
docker compose run --rm icloud-mcp --check   # Test all 4 iCloud services
docker compose up -d                         # Start always-on container
docker compose ps                            # Check healthy status
docker compose logs -f                       # Follow logs
docker compose down                          # Stop & remove container
```

---

## MCP Client Configuration

### Hermes Agent (`~/.hermes/config.yaml` + `~/.hermes/.env`)

Add your Bearer token to `~/.hermes/.env` (Hermes never needs your Apple App-Specific Password):
```env
ICLOUD_MCP_TOKEN=<same value as MCP_AUTH_TOKEN>
```

Add the Streamable HTTP server under `mcp_servers` in `~/.hermes/config.yaml`:
```yaml
mcp_servers:
  icloud:
    url: "http://127.0.0.1:18420/mcp"
    headers:
      Authorization: "Bearer ${ICLOUD_MCP_TOKEN}"
    enabled: true
    timeout: 120
    connect_timeout: 30
```

Verify from the Hermes CLI (or run `/reload-mcp` in an active Hermes session):
```bash
hermes mcp test icloud
```

### Generic Streamable HTTP MCP Client (JSON)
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

## Alternative: Bare-Metal Linux Service (`systemd --user`)

If you prefer running the compiled Go binary directly without Docker:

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

---

## Environment Variables & Safety Kill-Switches

| Variable | Required | Default | Description |
|---|---|---|---|
| `ICLOUD_EMAIL` | Yes | — | Apple Account email for IMAP, SMTP, CalDAV, CardDAV auth |
| `ICLOUD_APP_PASSWORD` | Yes | — | Apple App-Specific Password |
| `ICLOUD_FROM_EMAIL` | No | `ICLOUD_EMAIL` | Sender address (`@icloud.com`, `@me.com`, or Custom Domain alias) |
| `ICLOUD_FROM_NAME` | No | `""` | Display name for outgoing mail/drafts |
| `MCP_PORT` | No | `18420` | Single source of truth for the HTTP port across Go, Docker, and `--healthcheck` |
| `MCP_BIND_HOST` | No | `127.0.0.1` | Bind host (`compose.yaml` overrides to `0.0.0.0` inside Docker while publishing `127.0.0.1` only) |
| `MCP_AUTH_TOKEN` | No | `""` | Bearer token required on `/mcp` when set |
| `MCP_STATELESS` | No | `false` | Enables stateless Streamable HTTP mode |
| `ICLOUD_READ_ONLY` | No | `false` | When `true`, blocks all mutating tools across Mail, Calendar, and Contacts |
| `ICLOUD_DISABLE_SEND` | No | `false` | When `true`, blocks `mail_send_message` and `mailto:` unsubscribe sends (drafts/calendar/contacts writes remain allowed) |
| `ICLOUD_OP_TIMEOUT` | No | `30s` | Per-tool upstream operation timeout |

---

## Tool Reference (21 Tools)

### Mail (9 Tools)
| Tool | Mode | Description |
|---|---|---|
| `mail_list_mailboxes` | Read | List IMAP mailboxes, special-use roles, and message/unread counts |
| `mail_search_messages` | Read | Search newest-first with `newsletters_only`, `is_newsletter`, `has_one_click_unsubscribe`, and `list_id` |
| `mail_get_message` | Read | Non-destructive `BODY.PEEK` read returning headers, cleaned text, unsubscribe info, and attachments |
| `mail_send_message` | Send | Send email via `smtp.mail.me.com:587` STARTTLS with reply threading (`in_reply_to`/`references`) |
| `mail_create_draft` | Write | Save RFC 5322 draft into iCloud `Drafts` with `\Draft` and `\Seen` flags |
| `mail_update_flags` | Write | Toggle `seen`, `flagged`, or `answered` flags by UID |
| `mail_move_message` | Write | Move messages by UID (supports aliases: `inbox`, `archive`, `trash`, `junk`, `sent`, `drafts`) |
| `mail_delete_message` | Write | Move to `Deleted Messages` (default) or permanently expunge (`permanent: true`) |
| `mail_unsubscribe` | Write* | 3-tier unsubscribe: RFC 8058 One-Click `POST` (SSRF-protected) → RFC 2369 `mailto:` → manual web link fallback; supports `dry_run` (*allowed in read-only*) and `archive_after` |

### Calendar (6 Tools)
| Tool | Mode | Description |
|---|---|---|
| `calendar_list_calendars` | Read | Discover `VEVENT`-capable calendars (filters out scheduling `/inbox/`, `/outbox/`, and legacy `VTODO` lists) |
| `calendar_list_events` | Read | Time-range query with RFC 5545 `RRULE`/`EXDATE`/`TZID` expansion into concrete occurrences |
| `calendar_get_event` | Read | Fetch full event details by `event_path` or `calendar_path` + `uid` |
| `calendar_create_event` | Write | Create a `VEVENT` with optional timezone, attendees, `RRULE`, and `VALARM` reminder |
| `calendar_update_event` | Write | Non-destructive patch preserving Apple `X-*` properties and incrementing `SEQUENCE` |
| `calendar_delete_event` | Write | Delete an event `.ics` object via CalDAV |

### Contacts (6 Tools)
| Tool | Mode | Description |
|---|---|---|
| `contacts_list_address_books` | Read | Discover CardDAV address books |
| `contacts_search_contacts` | Read | Case-insensitive and phone-digits-normalized contact search |
| `contacts_get_contact` | Read | Fetch full vCard details by `contact_path` or `uid` |
| `contacts_create_contact` | Write | Create a valid vCard 3.0 contact (`VERSION:3.0`, `UID`, `FN`, `N`) |
| `contacts_update_contact` | Write | Non-destructive patch preserving `PHOTO`, `UID`, and Apple `X-AB*` fields |
| `contacts_delete_contact` | Write | Delete a contact `.vcf` object via CardDAV |

---

## Testing & Verification

### Full Offline Unit, Protocol & E2E Test Suite (No Live Credentials Needed)
```bash
go vet ./...
go test -race -count=1 ./...
```

### Opt-In Read-Only Live iCloud Smoke Test
```bash
go test -tags=live -v ./cmd/icloud-mcp -run TestLiveSmoke
```
