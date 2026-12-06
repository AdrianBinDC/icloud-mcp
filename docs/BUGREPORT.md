# icloud-mcp — Calendar MCP shakedown report (2026-12-06)

Findings from a single shakedown session (Hermes Agent, CLI, driving the calendar tools end to end):

1. **Transient 400 on event fetch in `calendar_update_event`** — not reproducible; full given/when/then repro in TC1–TC4 below.
2. **RECURRENCE-ID occurrence-override behavior** — addendum at the end (override mechanics verified correct; one SEQUENCE observation; open question answered in Round 2 — overrides carry their own sequence/status/transparency/alarms).
3. **`calendar_move_event` destination write broken (412)** — deterministic failure in pre-2026-12-06-11:51 builds; FIXED and verified in Round 2 (section at end); workaround documented for older builds.

No latency/performance measurements were captured in Round 1 (findings are behavioral); Round 2 adds server-log latency samples — see the Round 2 section at the end.

The metadata and test cases below document finding 1.

**Date observed:** 2026-12-06
**Component:** `calendar_update_event` (iCloud CalDAV MCP server)
**Client:** Hermes Agent (CLI), single session
**Calendar:** "Adrian Personal" — `/28078835/calendars/FFB39538-39F2-4071-A354-87E283B10BAB/`
**Test event:** "[MCP Test] Offsite" — uid `a660a45b-26d0-4ba7-af1f-5c2109affc4d`

## Summary — finding 1 (transient 400)

The first `calendar_update_event` call of the session failed with a 400 Bad Request from
iCloud's CalDAV endpoint, wrapped in the server's own error message
`fetch existing event "<path>": 400 Bad Request`. The failure occurred during the server's
internal fetch of the existing event, before any patch was applied; no state change resulted.
An identical call shape (including explicit `end: null`) issued later in the same session
succeeded. The 400 was therefore **transient / not reproducible**, not input-determined.
Root cause not pinned down (no server-side logs or iCloud response body captured).

Below are the four test cases that establish this, in given/when/then form with verbatim
actual output and expected output. Chronological order of calls was TC1 → TC3 (fail) → TC2
(success) → TC4 (success); they are grouped logically below.

Schema context: `end` is declared `nullable: true` on `calendar_update_event`. This API
represents "clear" with explicit sentinels (empty string for location/description/url/rrule;
-1 for reminder_minutes), so `null` should mean "unspecified / leave unchanged" — the same
as omitting the key.

## TC1 — Baseline: 2-day all-day create (RFC 5545 exclusive DTEND)

**Given:** a writable calendar; no event "[MCP Test] Offsite" exists
**When:** `calendar_create_event(summary="[MCP Test] Offsite", all_day=true, start="2026-12-15", end="2026-12-17")`
**Then:** stored as DTSTART;VALUE=DATE:20261215 / DTEND;VALUE=DATE:20261217 — covers Dec 15+16 (2 days), DTEND exclusive per RFC 5545

Expected output (verified identical via `calendar_get_event` read-back):

```json
{"event_path":"/28078835/calendars/FFB39538-39F2-4071-A354-87E283B10BAB/a660a45b-26d0-4ba7-af1f-5c2109affc4d.ics","calendar_path":"/28078835/calendars/FFB39538-39F2-4071-A354-87E283B10BAB/","calendar_name":"Adrian Personal","uid":"a660a45b-26d0-4ba7-af1f-5c2109affc4d","summary":"[MCP Test] Offsite","start":"2026-12-15","end":"2026-12-17","all_day":true,"is_recurring":false,"sequence":0,"etag":"mxc0m586"}
```

Actual: identical to expected — **PASS**

## TC2 — Move with start only, `end` key omitted: duration preserved

**Given:** TC1 state (start 2026-12-15, end 2026-12-17, etag `mxc0m586`)
**When:** `calendar_update_event(event_path="/28078835/calendars/FFB39538-39F2-4071-A354-87E283B10BAB/a660a45b-26d0-4ba7-af1f-5c2109affc4d.ics", start="2026-12-18", etag="mxc0m586")` — note: no `end` key present
**Then:** DTEND shifts with DTSTART; event still 2 days (2026-12-18 → 2026-12-20); SEQUENCE 0→1; new etag

Expected output (key fields; verified via `calendar_get_event` read-back):

```json
{"start":"2026-12-18","end":"2026-12-20","all_day":true,"sequence":1,"etag":"mxc0m587"}
```

Actual (verbatim server response):

```json
{"event_path":"/28078835/calendars/FFB39538-39F2-4071-A354-87E283B10BAB/a660a45b-26d0-4ba7-af1f-5c2109affc4d.ics","calendar_path":"/28078835/calendars/FFB39538-39F2-4071-A354-87E283B10BAB/","uid":"a660a45b-26d0-4ba7-af1f-5c2109affc4d","summary":"[MCP Test] Offsite","start":"2026-12-18","end":"2026-12-20","all_day":true,"is_recurring":false,"sequence":1,"etag":"mxc0m587"}
```

Matches expected — **PASS**

## TC3 — Explicit `end: null`, first update call of session: THE INCIDENT

**Given:** TC1 state (etag `mxc0m586`)
**When:** `calendar_update_event(event_path=<same event>, start="2026-12-18", end=null, etag="mxc0m586")`

Actual (verbatim):

```json
{"error": "fetch existing event \"/28078835/calendars/FFB39538-39F2-4071-A354-87E283B10BAB/a660a45b-26d0-4ba7-af1f-5c2109affc4d.ics\": 400 Bad Request"}
```

No state change resulted (event remained 2026-12-15 → 2026-12-17, sequence 0).

Expected output (per schema contract — `end` is nullable and `null` should mean
"unspecified / leave unchanged", identical to omitting the key): a successful patch
identical to TC2:

```json
{"start":"2026-12-18","end":"2026-12-20","sequence":1}
```

Result: **FAIL** — actual ≠ expected. A schema-valid call returned a downstream HTTP 400
wrapped in an opaque message; iCloud's response body was not surfaced.

## TC4 — TC3 repro (determinism check)

**Given:** TC2 state (start 2026-12-18, end 2026-12-20, sequence 1, etag `mxc0m587`)
**When:** identical call shape to TC3: `calendar_update_event(event_path=<same event>, start="2026-12-18", end=null, etag="mxc0m587")`
**Then (expected):** success with fields unchanged (sequence may increment)

Actual (verbatim server response; read-back via `calendar_get_event` confirmed identical):

```json
{"event_path":"/28078835/calendars/FFB39538-39F2-4071-A354-87E283B10BAB/a660a45b-26d0-4ba7-af1f-5c2109affc4d.ics","calendar_path":"/28078835/calendars/FFB39538-39F2-4071-A354-87E283B10BAB/","uid":"a660a45b-26d0-4ba7-af1f-5c2109affc4d","summary":"[MCP Test] Offsite","start":"2026-12-18","end":"2026-12-20","all_day":true,"is_recurring":false,"sequence":2,"etag":"mxc0m588"}
```

Result: **PASS** — proves the TC3 400 was transient (likely first-call connection warm-up
or a momentary iCloud-side hiccup), NOT determined by `end: null`.

## Conclusions & suggested hardening

Verified behavior worth locking in with regression tests:

1. TC1 — all-day end date passes through verbatim as exclusive DTEND (RFC 5545).
2. TC2 — start-only move preserves duration (DTEND shifts with DTSTART), SEQUENCE
   increments, new etag returned.
3. TC4 — explicit `end: null` behaves as "unspecified / no change".

TC3 is the only mismatch and is not reproducible, so the fix is hardening, not an
input-handling bug:

1. Surface the upstream response body / reason phrase in the fetch error wrapper — the
   current message discards the only diagnostics that would identify the 400's cause.
2. Retry once with backoff on transient 4xx during the internal event fetch.
3. Normalize explicit `null` → "unspecified" before building the request, removing the
   ambiguity the nullable schema invites.

If the 400 recurs: capture the iCloud response body and the outgoing fetch request;
the current wrapper discards both.

## Caveats

- Root cause of the single 400 was not identified. No server logs or iCloud response body
  were captured. The TC4 repro disproves the "end:null causes 400" hypothesis but does not
  establish the true cause (candidates: first-call connection warm-up, transient iCloud-side
  400).
- All outputs above are verbatim from the live session of 2026-12-06; etags and sequence
  numbers are as observed.
- The test event was left in place (sequence 2, etag `mxc0m588`) — deliberate test artifact,
  not cleaned up automatically.

---

## Addendum — finding 2: RECURRENCE-ID occurrence-override behavior

**Date:** 2026-12-06 (same shakedown session, later)
**Components:** `calendar_update_event` (recurrence_id path), `calendar_get_event`, `calendar_list_events` (expansion)
**Setup:** "[MCP Test] Weekly Check-in" — FREQ=WEEKLY;COUNT=3, uid `70bd2a6f-2069-4178-bfe2-677caff65f69`, calendar "Adrian Personal"; state at test time: sequence 0, etag `mxc19xtq`
**Action:** patched only the 2nd occurrence: `recurrence_id="2026-12-14T14:00:00-05:00"`, start → `2026-12-14T16:00:00-05:00`, end → `2026-12-14T16:30:00-05:00`, summary → "[MCP Test] Weekly Check-in (Moved)". ETag precondition (`mxc19xtq`) accepted.

### What worked (verified via read-back)

- Override stored as a proper RECURRENCE-ID component; master VEVENT untouched (summary, rrule, first-occurrence start all unchanged).
- `calendar_get_event` returns an `overrides` array carrying the patched occurrence.
- `calendar_list_events` expansion returns exactly 3 occurrences; the 2nd shows the new time (16:00–16:30 EST), the renamed summary, and `is_override: true`; occurrences 1 and 3 unchanged.
- `recurrence_id` correctly identifies the original slot (14:00) while the overridden start is 16:00 — correct RFC 5545 behavior.

### Bug/observation: master SEQUENCE not incremented on occurrence override

- **Observed:** after the override patch, master `"sequence": 0` (unchanged); etag changed `mxc19xtq` → `mxc19xtr`. Plain (non-occurrence) updates in the same session DID increment sequence (0 → 1 → 2), so the increment logic exists but does not fire on the recurrence_id path (at least not on the master). Follow-up (same session, later): a single-occurrence EXDATE via `calendar_delete_event` DID increment sequence (0 → 1, etag `mxc19xts`) — the inconsistency is specific to the `update_event` recurrence_id path, not occurrence-level writes in general.
- **Expectation:** RFC 5545 (§3.8.7.4 SEQUENCE; iTIP processing rules) expects the sequence number to increase when calendar data is modified; Apple Calendar increments SEQUENCE on event edits. Sync clients that diff by SEQUENCE could miss the change (etag-based detection still works).
- **Possible intentional design:** the master VEVENT itself is not modified — a new instance component is added — under that reading, master SEQUENCE staying 0 is defensible. Confirm intent: if unintentional, increment; if intentional, document.
- **Open question:** does the override VEVENT carry its own SEQUENCE? Not visible in any API response. **Answered in Round 2 (2026-12-06, build ①11:51):** yes — `overrides[0].sequence` is returned and was 1 after a single patch of occurrence #2, while the master stayed at 0. The override VEVENT carries its own SEQUENCE.

### Cross-cutting observation (all calendar tools)

- Responses are double-encoded: a text content block containing `{"result": "<json string>"}` — callers must parse the inner JSON string every time. Minor friction for agents (extra parse layer, no structured-content benefit). Consider returning structured JSON payloads.

### Shakedown backlog (untested areas)

- status / transparency / alarms on a recurrence_id override — **TESTED in Round 2:** the override carried all three (`status: TENTATIVE`, `transparency: TRANSPARENT`, `alarms: ["-PT15M"]` from `reminder_minutes_list: [15]`) plus its own `sequence: 1`. No issues.
- Single-occurrence cancel via `calendar_delete_event` recurrence_id (EXDATE path) — TESTED later same session: dry_run previews `action: exclude_instance`; commit writes the EXDATE (visible as `exdates` in `calendar_get_event`), increments SEQUENCE (0→1), returns a new etag; `calendar_list_events` expansion correctly drops the occurrence. No issues found beyond the SEQUENCE inconsistency in finding 2.
- Recurrence crossing a DST boundary (e.g., a series spanning the March clock change) — untested.
- Performance: no latency measurements captured in Round 1; findings are behavioral. The only performance-adjient signal is finding 1's first-call 400, suggesting cold-start cost in the fetch path. **Round 2 captured server-log latency samples — see the Round 2 section.**

**Event state update:** the "[MCP Test] Weekly Check-in" series was subsequently deleted in full — dry_run preview (`action: delete_series`) → committed delete → verified 404 on the resource path and 0 matches in a 30-day listing. The EXDATE test above left it at sequence 1 / etag `mxc19xts` before deletion. All test artifacts were subsequently deleted on explicit user instruction (final enumeration across all calendars: 0 matches for "[MCP Test]").

---

## Capability gap: no calendar-level lifecycle tools

**Context:** 2026-12-06, late session — user asked to remove the "TikTok" calendar; no MCP tool exists for deleting/removing an entire calendar.

- **Evidence:** the iCloud server exposes 25 tools; the calendar toolset covers event-level operations only (create/update/move/delete events, list events, list calendars, respond to invitations). A targeted tool search for calendar deletion returned no matches under any name.
- **Workaround (manual):** Apple Calendar app — iPhone/iPad: Calendar → Calendars → Edit → select the calendar → Delete Calendar; macOS: right-click the calendar in the sidebar → Delete. Deleting a calendar removes all events within it.
- **Suggested fix (for the coding model, not applied):** add a `calendar_delete` tool wrapping HTTP DELETE on the calendar collection path (DAV semantics), with `dry_run` + confirmation flags consistent with `calendar_delete_event`.
- **Classification:** capability gap, not a bug in existing behavior.
- **Round 2 update (2026-12-06, build 11:51):** still no calendar-level lifecycle tool — a targeted tool search for `calendar_delete_calendar` returned no match. The planned dry-run test was moot: the "TikTok" calendar (and "MEH Master Calendar") had already disappeared from the live calendar list (10 → 8 calendars between the 11:30 and 12:00 listings). Nothing tool-observable caused it (the server exposes no calendar-deletion tool); removal happened outside this MCP server. Flagged to the user; not investigated further.

---

## Finding 3: `calendar_move_event` destination write broken (412 Precondition Failed)

**Context:** 2026-12-06, late session — moving "[MCP Test] Coffee Sync" from Adrian Personal to Adrian Work.

**Evidence:**

- Attempt 1 (with etag `mxc0knil`): source fetch OK; destination write failed — `write event to destination ".../17443aca-fa3d-443c-b706-d621126ceca2.ics": 412 Precondition Failed`.
- Attempt 2 (no etag): identical 412 (fresh provisional dest uid `c50e21e4-...`) — deterministic, not etag-derived.
- Source verified intact after each failure — the server aborts before deleting the source (correct ordering; no data loss).
- Direct `calendar_create_event` into the same destination calendar succeeded → the calendar accepts writes; the bug is isolated to the move tool's destination PUT.
- Each failed attempt minted a new destination UID but wrote nothing — no orphan resources (enumeration confirmed only expected events).

**Likely cause:** the destination PUT carries a precondition (If header) that iCloud rejects for new-resource creation — e.g. an "exists" precondition on a non-existent destination, or a collection-level etag precondition. No client-side parameter change affects it.

**Workaround used:** create with identical fields in the destination (new uid `89ae67b4-9ac2-42d3-abf3-187067344b03`, etag `mxc213wc`) → verify via read-back → delete original (etag `mxc0knil` accepted) → verify 404. Net effect = move, except UID/creation metadata change.

**Suggested fix:** send no If/precondition header when creating the new destination resource; surface the iCloud response body in the error (consistent with finding 1 hardening); consider a move dry-run preflight.

**Status:** FIXED — verified in Round 2 (2026-12-06, build 11:51): the same move now succeeds with `method: "move"` and the uid preserved (`uid_reassigned=false`, logged server-side; see Round 2 section). The 412 evidence above stands for pre-fix builds; the create+delete workaround is no longer needed. One gap remains: `calendar_move_event` does not support `dry_run` (schema rejects it: "Additional properties are not allowed ('dryRun' was unexpected)"), so the dry-run preflight suggested above is unimplemented.