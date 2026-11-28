# icloud-mcp — Tool Usability / Performance Report

Observed during a single real session (2026-11-28): bulk-searching and preparing a bulk
deletion of ~849 messages across six senders. Everything below is from actual observation;
nothing is speculative. Message contents, addresses, and subjects are intentionally not
quoted here.

Environment: Streamable HTTP MCP server at 127.0.0.1:18420 (stateless mode), Go SDK
`modelcontextprotocol/go-sdk`, iCloud IMAP. One agent (CLI) driving the tools end to end.

## What took so long

1. Context exhaustion and forced re-fetches. Each search page (up to 100 messages) returns
   45-50 KB of JSON. The full dataset for the six senders is ~100-150 KB of tool payload
   before any deletion happens. After context compression, page-1 result sets were lost,
   forcing repeated re-runs of the same searches (TikTok Shop, Rotten Tomatoes, ecobee,
   TP-Link, HBO Max, Fanatics). The tool offers no compact "UIDs only" mode, no
   `lite`/fields selector, and no streaming path to disk.
2. Hand-rolled pagination. Every sender needs a manual `before=<last-date>` walk. HBO Max
   needed 4 pages, Fanatics 3. Each additional page is an extra tool call, an extra parse,
   and an extra context-pressure event.
3. No truncation signal. A page of `limit=100` returns `count=100` whether that was the
   entire sender history or just the first page. There is no `has_more`, `next_before`,
   or total count. Determining "is this complete?" requires an expensive extra call with a
   `before` window, which is why page-2+ searches were needed at all.
4. Re-fetch storm. Because results were lost across context compaction, the same searches
   were run 2-3 times. Mitigation (persisting large outputs to files, then reading them
   back) helped only for the one 90-message page that spilled over to disk.

## Problems observed, by area

### Search tool (`mail_search_messages`)
- No `has_more`/cursor field. IMAP-side slicing (see internal/mail/operations.go:
  sort descending by UID, slice to limit) makes "exactly N=limit" indistinguishable from
  "at least N". Two sender identities needed manual multi-page probing to discover this.
- Boundary inconsistency. Date filters (`since`/`before`) are parsed as UTC-midnight and
  applied server-side, while page-slicing is by UID. The two can disagree at the boundary
  (e.g. a message dated exactly `before=2023-05-11` lands in page 1 but is excluded from
  page 2), so a hand-rolled walk can double-count or skip a boundary message. Paginating
  by UID (`before_uid`, not `before_date`) would remove this class of error entirely.
- Sort by UID, not by date. UID-descending is usually equivalent to date-descending, but
  messages that were moved into the mailbox later can arrive out of order relative to
  `since`/`before` filters. Document or correct this.
- Double-encoded result format. The MCP result is a text content block containing a JSON
  string (`{"result": "{...}"}`) rather than a structured JSON payload. Callers must parse
  one layer more than the tool output looks like. Ugly for humans and agents alike.
- Header-fetch cost. Every page does `BODY.PEEK` for LIST-UNSUBSCRIBE / LIST-ID on every
  returned message (~100 IMAP fetches per page). For a 849-message cleanup this is ~849
  header fetches before any deletion step. A `lite` mode (UID + date + flags, no
  newsletter-header peek) would cut cost and payload substantially.
- Overlap fetch: `count` is returned as the number of messages returned, which is also
  what callers will read as "total". Misleading without the truncation flag.

### Delete tool (`mail_delete_message`)
- UID-list-only API. No dry-run, no preflight preview, no filter-based delete
  ("delete all emails from sender X"), no job-level confirmation. The caller must hold and
  pass ~849 UIDs inline; a mistaken UID set is permanent-ish (to-Deleted-Messages) or
  expunged.
- No per-UID outcome. The result is `{"deleted": true, "uids": [...], "permanent": ...}` —
  it does not say how many UIDs were actually deleted or which ones failed. A partial
  failure (e.g. one vanished message) is indistinguishable from full success.
- No sender-scope validation. The tool cannot check that the UIDs in the batch actually
  belong to the intended sender(s), which is the exact class of error the deletion
  workflow is trying to prevent.

### MCP session transport (untested in this session, believed to be the bug being fixed)
- One unsubscribe write failed mid-flight with an apparent transport-session expiry.
  Recovery was re-invoking the same read-only search, which revived the session.
  Root cause is NOT yet pinned down — flagged here for the fix, not asserted.
- No retry/backoff behavior or documented recovery procedure. An agent that loses the
  transport session mid-write should be told to re-invoke the same read-only search and
  retry; ideally the tool should do this transparently.
- TO BE VERIFIED after the fix: re-run a real end-to-end tool call and confirm no
  session-expiry errors remain.

### MCP transport (for the full 849-message workflow)
- No progressive/streaming delete option. For large deletes, two round-trips
  (search-then-delete) mean the agent holds a very large UID list in context. A
  `mail_delete_by_filter` (or even an echo-only "will delete N messages from sender X"
  dry-run) would remove the need to enumerate UIDs in-context.
- No progress reporting. A 4-page HBO Max walk spans 400+ header fetches and 200 KB of
  payload; the agent has no signal of how much is left.

## Suggested fixes (for the bug fix, not applied)
1. Add a `has_more` / `next_before_uid` cursor to `mail_search_messages` (or reverse-paginate
   by UID with a `before_uid` cursor). This alone removes the single-page-count ambiguity.
2. Add a `uids_only`/lite mode (UID + date, no headers, no `is_newsletter`). Keep the
   default rich mode for get-detail flows.
3. Paginate by UID, not by date. Replace `since`/`before` with `before_uid`/`since_uid`
   or add an explicit `uid_order` + window.
4. Add per-UID outcome to `mail_delete_message` (`{deleted: N, failed: [...]}`) and a
   sender-scope check (optional `from` on the delete call).
5. Add a dry-run / `preview` mode to `mail_delete_message`.
6. Document the session-expiry recovery (re-invoke read-only search) and make the server
   transparently reconnect.
7. Consider a `mail_delete_by_filter` variant for the bulk workflow.

## Not exercised / caveats
- Nothing in this report is based on a successful deletion. In this session, all UIDs
  were enumerated but no deletion call was made (the task was paused). The delete-tool
  section is derived from code inspection and observed error surface, not from a live
  delete test.
- The exact transport-expiry root cause is unknown; no reproduction attempt was made in
  this doc.
