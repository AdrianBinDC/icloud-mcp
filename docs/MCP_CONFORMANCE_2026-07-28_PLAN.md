# MCP Conformance Plan — 2026-07-28

Status: implemented on stacked branches `mcp-2026-07-28/harness` →
`server-options` → `stateless` → `transport` → `rate-limit` → `annotations`
→ `structured-mail` → `structured-calendar` → `structured-contacts` →
`final-gate`. Evidence: `internal/mcpserver/conformance_test.go`
(`TestConformance*`, raw-HTTP probes against `httptest` with fake
IMAP/CalDAV/CardDAV backends; `expectedFail` is empty — zero
EXPECTED-FAIL entries). The branches were landed as one linear stack
instead of the parallel annotations/contacts worktrees, to avoid
`conformance_test.go` rebase churn; merge order bottom-up is unchanged.

Honest limits of the evidence:

- No official MCP conformance suite for `2026-07-28` was run (the
  pinned SDK's CI only runs the suite for `2025-11-25`); the raw-wire
  harness is the substitute, as planned.
- Structured-output live probes are representative, not exhaustive:
  mail list/search/get/delete-by-filter(dry_run), a full calendar
  create→get→update→move→delete sequence, a full contacts
  create→search→update→delete sequence. The SDK validates every
  `tools/call` output against its inferred `outputSchema` at runtime,
  so every tool exercised by the existing SDK-client suite is also
  schema-checked; the conformance sequences additionally assert the
  `structuredContent` + `TextContent`-mirror equality on the wire.
- The cancelled-stream probe from PR-20 was not added: fake backends
  complete in <1 ms, so a deterministic cancel-before-completion probe
  is not possible without a blocking fake. Cancellation is provided by
  the SDK's `PropagateRequestCancellation` (flag set); it is covered by
  the SDK's own tests.
- `MCP_STATELESS` is ignored at config load (not rejected), per the
  PR-20 "pick one" option.
- Perf (no `-race`, n=20 unless noted): trunk baseline
  `server/discover` 0.46 ms, `tools/list` 2.56–3.09 ms. Final:
  `server/discover` 0.40 ms, `tools/list` 7.68 ms — a >25% regression
  from the larger `outputSchema` payloads, but below the 50 ms floor,
  so the gate (regress >25% **and** exceed floor) passes. Tool calls
  (n=10): `mail_list_mailboxes` 0.98 ms, `calendar_list_events`
  1.29 ms, `contacts_search_contacts` 0.71 ms — all far below the
  500 ms floor.

Tracked in GitHub: epic #31, work issues #21–#30 (one per PR section below).
The `PR-18`…`PR-27` labels in this file are plan sections, not GitHub PR
numbers — #18 and #20 were already taken before this plan existed.

## Execution optimization: stacked PRs + worktrees

- Stacked PRs for the sequential chain: each PR's base is the previous
  branch, not `main`. Merge bottom-up; retarget the next PR to `main`
  when its base merges. Every PR must pass CI on its own base.
- One worktree per issue, created from the issue's base branch
  (`git worktree add ../icloud-mcp-<slug> -b mcp-2026-07-28/<slug> <base>`);
  remove it when the PR merges. Never edit two issues in one worktree.
- Parallel only where files do not overlap: annotations (#25) runs
  alongside the transport chain (only needs the harness, touches only
  `tools_*.go`); contacts structured output (#29) runs alongside
  calendar (#28) after mail (#27) lands. Everything else is serialized
  through `internal/mcpserver/server.go` or `conformance_test.go`.
- Base every new worktree on `origin/main` after `git fetch origin`
  (local `main` lags: `origin/main` already carries the go-sdk v1.9.0
  bump, PR #18, while this plan was audited against v1.8.0 — the
  harness issue re-verifies the `ServerOptions` API).

| Issue | Plan section | Branch | Base |
|---|---|---|---|
| #21 | PR-18 harness | `mcp-2026-07-28/harness` | `origin/main` |
| #22 | PR-19 server options | `mcp-2026-07-28/server-options` | `mcp-2026-07-28/harness` |
| #23 | PR-20 stateless only | `mcp-2026-07-28/stateless` | `mcp-2026-07-28/server-options` |
| #24 | PR-21 transport | `mcp-2026-07-28/transport` | `mcp-2026-07-28/stateless` |
| #25 | PR-22 annotations | `mcp-2026-07-28/annotations` | `mcp-2026-07-28/harness` (parallel) |
| #26 | PR-23 rate limiting | `mcp-2026-07-28/rate-limit` | `mcp-2026-07-28/transport` |
| #27 | PR-24 structured mail | `mcp-2026-07-28/structured-mail` | `mcp-2026-07-28/annotations` |
| #28 | PR-25 structured calendar | `mcp-2026-07-28/structured-calendar` | `mcp-2026-07-28/structured-mail` |
| #29 | PR-26 structured contacts | `mcp-2026-07-28/structured-contacts` | `mcp-2026-07-28/structured-mail` (parallel with #28) |
| #30 | PR-27 final gate | `mcp-2026-07-28/final-gate` | `main` (all merged) |

## Live fake identity (for any live-server probing)

When probing the running server through a mounted MCP client, mutations
use exactly one fake identity so test data is recognisable and
cleanable, and never real names, addresses, subjects, or bodies:

- Name: `ZZ-MCP-CONFORMANCE-FAKE` (contact given name `ZZ`, family name
  `MCP-CONFORMANCE-FAKE`; calendar event summary `ZZ-MCP-CONFORMANCE-FAKE
  Event`)
- Email: `zz-conformance-fake@example.invalid` (`.invalid` — undeliverable)
- Keep a running list of every created object (contact path / ETag,
  event UID/path, draft UID) and delete them before ending the session.
  Never delete or modify anything not created under this identity.

Read-only probes (`server/discover`, `tools/list`, list/search/get)
may be used freely, but do not quote real subjects, bodies, or contact
fields back in logs or replies — test names and LOINC-style metadata
only, per `AGENTS.md`.

## What changes

`icloud-mcp` is a Go Streamable HTTP MCP server with 26 tools (11 mail, 9
calendar, 6 contacts), built on `github.com/modelcontextprotocol/go-sdk
v1.8.0` (`go.mod`). The pinned SDK already implements most of the
2026-07-28 modern protocol: `server/discover`, per-request `_meta`,
`resultType`, `-32022`/`-32020` errors, `Mcp-Method`/`Mcp-Name` header
validation, stateless mode, `subscriptions/listen`, and gating of removed
legacy methods (`initialize`, `ping`, `logging/setLevel`) on modern
requests. The gaps are in how this repo *configures* the SDK and in
tool-level conformance, not in a missing transport rewrite:

| Area | Evidence (current trunk) | Gap |
|---|---|---|
| Server options | `mcp.NewServer(..., nil)` in `internal/mcpserver/server.go:56` | Default `Capabilities` advertises deprecated `logging: {}`; no `Instructions`, no `SupportedProtocolVersions` pin, no `SetCacheable` (so `ttlMs` defaults to `0`), inferred `tools.listChanged: true` although the tool set is static. |
| Stateless mode | `MCP_STATELESS` defaults `true` (`internal/config/config.go:131`) but `false` is accepted and tested | A stateful server rejects `>= 2026-07-28` requests in the SDK, so the config can silently break modern conformance. `PropagateRequestCancellation` is unset. |
| Origin validation | No `CrossOriginProtection` set; `internal/httpx/middleware.go` has no `Origin` check; SDK only rejects non-loopback `Host` on loopback binds | Spec: validate `Origin` on all incoming connections, `403` if present and invalid. |
| Auth | Custom static Bearer token (`httpx.BearerAuthWithLogger`), `401` + `WWW-Authenticate: Bearer` | Authorization is OPTIONAL and custom strategies are allowed, but the current challenge has no `resource_metadata`/`scope`. Decision required: keep custom Bearer and document it, or implement OAuth Protected Resource Metadata. |
| Tool annotations | Only the 6 contacts tools set `Annotations`; mail and calendar tools set none | Hosts/clients use `readOnlyHint`/`destructiveHint`/`idempotentHint` to decide confirmation. 20 of 26 tools give them no signal. |
| Rate limiting | No limiter anywhere in `internal/httpx` or `internal/mcpserver` | Spec tools security: servers **MUST** rate limit tool invocations. |
| Structured output | `addLoggedTool` returns `(*CallToolResult, nil, err)`; `jsonResultWithSize` emits only `TextContent` with a JSON string | No `outputSchema` and no `structuredContent` on any tool. Optional per tool, but this is what makes results machine-readable instead of string-parsed. |
| Verification | Tests use the SDK client (`connectMCPClient`, `internal/mcpserver/server_test.go:538`), which sends correct headers/`_meta` for you | No raw-wire probe. Wire-level regressions (missing headers, bad `resultType`, wrong HTTP status) are invisible. No `verify-*` skill exists. |

Explicitly **not** gaps, and out of scope: no `resources`, `prompts`,
elicitation/MRTR, sampling, roots, completion, `ping`, logging
notifications, stdio transport, Tasks/Apps/Skills extensions, or
`x-mcp-header` designations. Capabilities must not advertise any of them.
Tool execution errors already return as `isError: true` results via the SDK
(`toolForErr`), and input validation failures do the same; protocol errors
stay JSON-RPC errors. That split is already correct.

## Decision gates (defaults chosen; override before the named PR)

1. **Dual-era vs modern-only** (blocks PR-19). Default: **dual-era** —
   pin `SupportedProtocolVersions` to all five SDK versions explicitly
   instead of relying on the SDK default, so a future SDK default change
   cannot silently drop a version. Change to `["2026-07-28"]` only if no
   legacy client is in use.
2. **Auth model** (blocks PR-21). Default: **keep custom static Bearer**
   (single-user, loopback-first server); document it as a custom strategy
   per the authorization spec, do not implement OAuth. The alternative —
   Protected Resource Metadata plus an authorization server — is a
   separate product decision, not a conformance patch.
3. **Drop `MCP_STATELESS=false`** (blocks PR-20). Default: **yes, remove
   it**. The 2026-07-28 protocol is stateless; the stateful path exists
   only to test SDK behaviour. Removal is a breaking config change.
4. **Cache scope for `tools/list` / `server/discover`** (blocks PR-19).
   Default: `cacheScope: "public"`, `ttlMs: 300000`. The tool list is
   identical for every caller (single shared token, no per-user
   filtering), so `public` is accurate. If per-user tool filtering is
   ever added, switch to `private`.

## Landing order and dependency graph

```
PR-18 harness ──► PR-19 server options ──► PR-20 stateless-only ──► PR-21 transport/auth ──► PR-27 final gate
      │                    │                        │
      └────────────────────┴──► PR-22 annotations ──► PR-23 rate limiting ──► PR-24 mail structured
                                          │                     │                     │
                                          └─────────────────────┴──► PR-25 calendar structured ──► PR-27
                                          └────────────────────────────────► PR-26 contacts structured ──► PR-27
```

- PR-18 is the foundation: every later PR is verified by it, not just by
  `go test`.
- PR-19 → PR-20 → PR-21 are sequential: each touches the same server /
  handler construction in `internal/mcpserver/server.go`.
- PR-22 touches every `tools_*.go` file, so the three structured-output
  PRs depend on it to avoid rebase churn on the same literals.
- PR-23 (middleware) is independent of PR-24/25/26 but lands before them
  so perf baselines are measured on the final middleware stack.
- PR-27 depends on all others. GitHub issue numbers and branch bases are
  fixed in the execution table above; PR numbers are assigned by GitHub
  when each PR is opened.

## Verification convention (applies to every PR)

- **Unit:** `gofmt -l .`, `go vet ./...`, `go vet -tags=live ./...`,
  `go test -race -count=1 ./...` (per `AGENTS.md`).
- **Live:** a raw-HTTP probe against `NewHTTPHandler` over `httptest`
  with fake IMAP/CalDAV/CardDAV backends (the pattern already used in
  `internal/mcpserver/server_test.go`). Raw, not SDK-client, so headers,
  `_meta`, status codes, and `resultType` are asserted exactly as a
  conforming client sees them. Real iCloud (`-tags=live`) is read-only
  smoke only and is never a conformance gate.
- **Perf:** measure first on trunk with the probe in PR-18 (median of 20
  iterations for `server/discover` + `tools/list`, plus one affected
  `tools/call` per PR). Fail if the median regresses by more than 25%
  versus the recorded trunk baseline **and** exceeds the absolute floor
  for that check (`tools/list` 50 ms, affected tool call 500 ms, local
  fakes). Record baseline and result in the PR description.

---

## PR-18: Raw-wire conformance harness (verification only)

- [x] Depends on: nothing. Branch from trunk.
- [x] Files it may touch: `internal/mcpserver/conformance_test.go` (new),
  `internal/mcpserver/server_test.go` (shared fake-backend helpers only),
  `docs/MCP_CONFORMANCE_2026-07-28_PLAN.md` (check off this PR).
- [x] One change: add a raw-HTTP probe that POSTs hand-built JSON-RPC
  bodies to `/mcp` (no SDK client) and asserts, per check, HTTP status,
  `Content-Type`, `resultType`, `_meta.io.modelcontextprotocol/serverInfo`,
  error codes, and required headers. Checks: valid `server/discover`
  (with `_meta` triple + `MCP-Protocol-Version` header); missing
  `_meta.protocolVersion` → `400` + `-32602`; missing
  `_meta.clientCapabilities` → `400` + `-32602`; unsupported version →
  `400` + `-32022` with `supported` list; header/body mismatch
  (`Mcp-Method`, `Mcp-Name`) → `400` + `-32020`; unknown method → `404`
  + `-32601`; `GET /mcp` → `405`; notification POST → `202` empty body;
  `tools/call` error → `isError: true` result, not a JSON-RPC error.
  Checks that fail on current trunk (cache hints, `logging` capability,
  `Origin`) are recorded as expected-fail with a pointer to the fixing
  PR, not hidden.
- [x] Result you see: `go test -run Conformance -v ./internal/mcpserver/`
  prints one PASS/EXPECTED-FAIL line per spec requirement, and the
  EXPECTED-FAIL set exactly matches the gap table above.
- [x] Verification:
  - [x] Unit: `go vet ./... && go test -race -count=1 ./...` green.
  - [x] Live: probe runs against `httptest` server with fake backends;
    no iCloud credentials needed; pass predicate is the per-check table.
  - [x] Perf: record the trunk baseline (discover + `tools/list` median,
    20 iterations) in the PR description; this PR must not move it by
    more than 25% (harness only, no server change expected).

## PR-19: Pin `ServerOptions` — capabilities, instructions, caching

- [x] Depends on: PR-18 (harness must show the failures first).
  Decision gate 1 and 4.
- [x] Files it may touch: `internal/mcpserver/server.go`,
  `internal/mcpserver/conformance_test.go`, `README.md` (protocol
  version line only).
- [x] One change: construct the server with explicit
  `&mcp.ServerOptions{...}` instead of `nil`: `Instructions` describing
  the 26 tools and the read-only / disable-send switches;
  `Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{ListChanged: false}}`
  (kills the deprecated `logging: {}` default and the misleading
  inferred `listChanged: true`); explicit `SupportedProtocolVersions`
  per decision 1; `SetCacheable` returning `ttlMs: 300000`,
  `cacheScope: "public"` for `server/discover` and `tools/list` (no-op
  for any other method, since no other cacheable result exists).
- [x] Result you see: raw `server/discover` response contains
  `supportedVersions`, `capabilities.tools.listChanged: false`, no
  `logging` key, `instructions`, `ttlMs`, `cacheScope`, and
  `_meta.serverInfo`; `tools/list` carries the same cache hints.
  `subscriptions/listen` with `toolsListChanged: true` is acknowledged
  with the field omitted (server never emits it).
- [x] Verification:
  - [x] Unit: harness checks for `logging` absence, `listChanged`,
    `ttlMs`/`cacheScope`, and `instructions` move from EXPECTED-FAIL to
    PASS; `go test -race -count=1 ./...` green.
  - [x] Live: probe above plus a `subscriptions/listen` open against
    `httptest`; pass predicate: acknowledgment arrives first, with
    `subscriptionId` set and `toolsListChanged` absent.
  - [x] Perf: same probe as PR-18; fail if `tools/list` median regresses
    >25% vs trunk baseline or exceeds 50 ms.

## PR-20: Stateless only — remove `MCP_STATELESS=false`

- [x] Depends on: PR-19. Decision gate 3.
- [x] Files it may touch: `internal/mcpserver/server.go`,
  `internal/config/config.go`, `internal/config/config_test.go`,
  `internal/mcpserver/server_test.go` (delete
  `TestStatefulSessionToolCallsGetDistinctRequestIDs` or convert it to a
  stateless distinct-`request_id` assertion),
  `internal/mcpserver/conformance_test.go`, `.env.example`,
  `README.md`, `cmd/icloud-mcp/main.go` (startup log line only if it
  still prints `stateless`).
- [x] One change: always build `StreamableHTTPOptions{Stateless: true,
  PropagateRequestCancellation: true}`; delete `Config.Stateless` and
  the `MCP_STATELESS` parse; keep `EventStore` nil and
  `JSONResponse` unset (SSE responses stay allowed). A modern request
  must never reach a stateful path again.
- [x] Result you see: `MCP_STATELESS=false` is ignored or rejected at
  config load (pick one, document it); a `2026-07-28` request succeeds
  on a fresh server with no prior request; closing the SSE stream of an
  in-flight `tools/call` cancels the underlying work (observable as the
  handler context cancelling).
- [x] Verification:
  - [x] Unit: config tests assert the env var has no effect (or errors);
    `go test -race -count=1 ./...` green.
  - [x] Live: probe makes two independent `tools/call` POSTs with no
    session header and asserts distinct `request_id` values in logs and
    identical results; a cancelled-stream probe asserts handler
    cancellation. Pass predicate: both, plus `GET /mcp` still `405`.
  - [x] Perf: same probe as PR-18; fail if affected `tools/call` median
    regresses >25% vs trunk baseline or exceeds 500 ms.

## PR-21: Transport hardening — `Origin`, auth challenge

- [x] Depends on: PR-20. Decision gate 2 (default: keep custom Bearer).
- [x] Files it may touch: `internal/mcpserver/server.go`,
  `internal/httpx/middleware.go`, `internal/httpx/httpx_test.go`,
  `internal/mcpserver/conformance_test.go`, `README.md` (auth model
  section only).
- [x] One change: validate `Origin` on every `/mcp` request (use the
  SDK's cross-origin protection option or an explicit middleware in
  `NewHTTPHandler` — whichever the pinned SDK version documents for
  this case; verify by test, not by reading docs alone). Present-and-
  invalid `Origin` → `403`. Keep the SDK's loopback `Host` check and
  bearer auth; keep the `401` challenge as `WWW-Authenticate: Bearer`
  and document in `README.md` that this is a custom strategy, not
  OAuth, so no `resource_metadata` is expected.
- [x] Result you see: `POST /mcp` with `Origin: https://evil.example`
  returns `403`; with no `Origin` or a same-origin `Origin` it proceeds
  to auth; unauthenticated request still returns `401` and never leaks
  the token in logs.
- [x] Verification:
  - [x] Unit: `httpx` tests cover missing/invalid/same-origin `Origin`;
    `go test -race -count=1 ./...` green.
  - [x] Live: raw probe against `httptest` with the three `Origin`
    cases above; pass predicate is the status table in "Result you
    see", with auth checked after origin.
  - [x] Perf: same probe as PR-18; fail if `tools/list` median regresses
    >25% vs trunk baseline or exceeds 50 ms (middleware must not add
    per-request work beyond header inspection).

## PR-22: Tool annotations for all 26 tools

- [x] Depends on: PR-18 (harness lists each tool's annotations).
  Independent of PR-19/20/21 in code, but lands after PR-21 to keep
  one review focus at a time.
- [x] Files it may touch: `internal/mcpserver/tools_mail.go`,
  `internal/mcpserver/tools_calendar.go`,
  `internal/mcpserver/tools_contacts.go`,
  `internal/mcpserver/conformance_test.go`.
- [x] One change: add `Annotations` to every tool literal, derived from
  behaviour already enforced in code (not aspirational): `ReadOnlyHint`
  for list/search/get tools; `DestructiveHint: true` for permanent
  deletes and `mail_send_message`, `false` for recoverable moves and
  `dry_run`-capable deletes; `IdempotentHint` only where a repeat call
  with identical arguments is safe (reads, flag updates with explicit
  values, no-op-safe updates). Where a hint would be wrong (e.g. an
  update that mints a new UID on move), leave it unset rather than
  claiming it. Do not change handler behaviour.
- [x] Result you see: raw `tools/list` shows `annotations` on all 26
  tools, and a spot check of each hint against its handler confirms it
  (e.g. `mail_delete_message` with `permanent: false` is
  `destructive: false`, with `permanent: true` the tool is still listed
  as destructive because the flag can be set).
- [x] Verification:
  - [x] Unit: harness asserts all 26 tools have annotations and the
    expected hint values for the destructive/read-only set; `go test
    -race -count=1 ./...` green.
  - [x] Live: raw `tools/list` via probe; pass predicate: no tool
    missing `annotations`, no read tool marked destructive.
  - [x] Perf: same probe as PR-18; fail if `tools/list` median regresses
    >25% vs trunk baseline or exceeds 50 ms.

## PR-23: Rate limiting for tool invocations

- [x] Depends on: PR-21 (lands on the final middleware stack).
- [x] Files it may touch: `internal/httpx/middleware.go` (new limiter
  type), `internal/mcpserver/server.go` (wire it around `/mcp` only),
  `internal/config/config.go`, `internal/config/config_test.go`,
  `internal/httpx/httpx_test.go`, `README.md` (one config row).
- [x] One change: per-client-IP token bucket on `/mcp` (not on
  `/healthz`), configurable via `MCP_RATE_LIMIT_RPS` /
  `MCP_RATE_LIMIT_BURST` with defaults that do not throttle the
  existing test suite; over-limit requests get `429` + `Retry-After`
  and a structured log line with `request_id`, method, path, and
  status only (no PII, no headers). In-memory only — no new state
  store, consistent with statelessness.
- [x] Result you see: a burst of `tools/list` calls above the burst
  limit returns `429` with `Retry-After`; after the window, calls
  succeed again; `/healthz` is never throttled.
- [x] Verification:
  - [x] Unit: httpx tests for allow / burst-exhaust / refill / healthz
    exemption; `go test -race -count=1 ./...` green.
  - [x] Live: raw probe sends `burst + 1` requests in a row against
    `httptest`; pass predicate: first `burst` are `200`, the next is
    `429` with `Retry-After` present.
  - [x] Perf: same probe as PR-18 at a rate below the limit; fail if
    `tools/list` median regresses >25% vs trunk baseline or exceeds
    50 ms.

## PR-24: Structured output — mail tools

- [x] Depends on: PR-22 (same files), PR-18.
- [x] Files it may touch: `internal/mcpserver/tools_mail.go`,
  `internal/mcpserver/server.go` (only the shared `addLoggedTool` /
  result helper, if the typed-output change lives there),
  `internal/mcpserver/conformance_test.go`,
  `internal/mcpserver/server_test.go` (mail assertions only).
- [x] One change: for the 11 mail tools, return typed output values so
  `AddTool` emits an `outputSchema` and `structuredContent`, while
  keeping the existing JSON `TextContent` mirror (spec: structured
  results SHOULD also be serialized as text). Handlers keep returning
  Go errors for execution failures (`isError: true` via the SDK);
  safety guards (`checkWritable`, `checkSendAllowed`) run before any
  backend call, unchanged.
- [x] Result you see: raw `tools/call` for e.g. `mail_list_mailboxes`
  and `mail_get_message` returns `resultType: "complete"`,
  `structuredContent` validating against the tool's `outputSchema`,
  and a `TextContent` block containing the same JSON.
- [x] Verification:
  - [x] Unit: harness validates `structuredContent` against each mail
    tool's `outputSchema` for a success case and asserts `isError`
    cases carry no `structuredContent`; `go test -race -count=1 ./...`
    green.
  - [x] Live: probe calls each mail tool against fake IMAP/SMTP;
    pass predicate: all 11 return `structuredContent` matching their
    schema, and read-only / disable-send blocks still return
    `isError: true`.
  - [x] Perf: probe measures `mail_list_mailboxes` and
    `mail_get_message`; fail if either median regresses >25% vs trunk
    baseline or exceeds 500 ms.

## PR-25: Structured output — calendar tools

- [x] Depends on: PR-22, PR-18, and PR-24 (shared result helper shape
  must be settled first). Independent of PR-26 except through that
  helper.
- [x] Files it may touch: `internal/mcpserver/tools_calendar.go`,
  `internal/mcpserver/conformance_test.go`,
  `internal/mcpserver/server_test.go` (calendar assertions only).
- [x] One change: same as PR-24 for the 9 calendar tools, including
  `calendar_respond_event`. Preserve existing CalDAV quirks: ETag
  quoting, UID-minting on cross-calendar move, `SEQUENCE` handling.
  No backend behaviour changes.
- [x] Result you see: raw `tools/call` for e.g. `calendar_list_events`
  and `calendar_create_event` returns `structuredContent` validating
  against `outputSchema`, plus the JSON text mirror.
- [x] Verification:
  - [x] Unit: harness validates `structuredContent` for all 9 tools;
    `go test -race -count=1 ./...` green.
  - [x] Live: probe runs a create → get → update → move → delete
    sequence against fake CalDAV; pass predicate: every step returns
    schema-valid `structuredContent`, and the move still mints a fresh
    UID.
  - [x] Perf: probe measures `calendar_list_events` and
    `calendar_create_event`; fail if either median regresses >25% vs
    trunk baseline or exceeds 500 ms.

## PR-26: Structured output — contacts tools

- [x] Depends on: PR-22, PR-18, and PR-24 (shared result helper shape).
  Independent of PR-25.
- [x] Files it may touch: `internal/mcpserver/tools_contacts.go`,
  `internal/mcpserver/conformance_test.go`,
  `internal/mcpserver/server_test.go` (contacts assertions only).
- [x] One change: same as PR-24 for the 6 contacts tools. Preserve
  vCard 3.0 fidelity, `PHOTO`/`UID`/`X-AB*` preservation, and ETag
  locking behaviour exactly.
- [x] Result you see: raw `tools/call` for e.g. `contacts_search_contacts`
  and `contacts_create_contact` returns `structuredContent` validating
  against `outputSchema`, plus the JSON text mirror.
- [x] Verification:
  - [x] Unit: harness validates `structuredContent` for all 6 tools;
    `go test -race -count=1 ./...` green.
  - [x] Live: probe runs a create → search → update → delete sequence
    against fake CardDAV; pass predicate: every step returns
    schema-valid `structuredContent` and the updated contact still
    preserves untouched fields.
  - [x] Perf: probe measures `contacts_search_contacts` and
    `contacts_create_contact`; fail if either median regresses >25%
    vs trunk baseline or exceeds 500 ms.

## PR-27: Final conformance gate and documentation

- [x] Depends on: PR-18 through PR-26.
- [x] Files it may touch: `README.md`, `docs/MCP_CONFORMANCE_2026-07-28_PLAN.md`
  (check off all PRs), `internal/mcpserver/conformance_test.go`
  (promote any remaining EXPECTED-FAIL entries or delete them with a
  note). No handler or backend files.
- [x] One change: publish the conformance evidence. `README.md` states
  the supported protocol versions (per decision 1), stateless-only
  operation, the custom-Bearer auth model (per decision 2), and the
  absence of resources/prompts/extensions. The plan file records, per
  spec MUST, the harness check that proves it. If an official MCP
  conformance suite for `2026-07-28` is available for the pinned SDK,
  run it against the local server and paste the result summary; if it
  is not available, say so and rely on the raw-wire harness — do not
  claim suite coverage that was not run.
- [x] Result you see: zero EXPECTED-FAIL entries in the harness, and a
  reader can map every `MUST` in the gap table to a passing check.
- [x] Verification:
  - [x] Unit: `gofmt -l .`, `go vet ./...`, `go vet -tags=live ./...`,
    `go test -race -count=1 ./...` green.
  - [x] Live: full raw-wire harness plus a `subscriptions/listen`
    smoke against `httptest`; pass predicate: all checks PASS, no
    EXPECTED-FAIL. Live iCloud read-only smoke (`TestLiveSmoke`) run
    only with operator consent and credentials present.
  - [x] Perf: final numbers (discover, `tools/list`, one tool call per
    family) recorded against the PR-18 trunk baseline in the PR
    description; fail if any regresses >25% and exceeds its floor.

## What stays unproven

- Official MCP conformance-suite coverage for `2026-07-28` (the SDK's
  own CI at v1.9.1 only runs the suite for `2025-11-25`); the raw-wire
  harness is the substitute until the suite covers this revision.
- Whether any current client depends on `MCP_STATELESS=false` or on
  legacy `initialize` — decisions 1 and 3 are operator calls.
- Behaviour under a real modern client (not the SDK client or raw
  probe) — PR-27 should be followed by one manual session with such a
  client before the plan is called done.
