# 📇 iCloud Contacts MCP — Live Agent Shakedown & Telemetry Audit

This standalone playbook verifies all **6 hardened iCloud Contacts tools** end-to-end against live Apple iCloud CardDAV using **Hermes Agent** while you observe **zero-PII structured Docker logs** in a second terminal.

It validates four dimensions in one self-cleaning run:
1. **Correctness** — deterministic discovery, pagination, Apple group filtering, vCard 3.0 creation (person + company-only), yearless birthdays (`--MM-DD` ↔ `X-APPLE-OMIT-YEAR=1604`), custom labels, multi-token/phone-digit search, non-destructive partial patches, `\;` escape hygiene, orphaned `X-ABLABEL` pruning, and org-only `FN` sync.
2. **Safety & Concurrency** — `dry_run` previews, ETag `If-Match` conflict detection, explicit `confirm_name` deletion guard, collection-path rejection, no-op/blank-item validation, and zero residue after cleanup.
3. **Efficiency** — CardDAV pod caching (no spurious 404 pod rediscovery), scoped-prop searches (no `PHOTO` blob downloads), server-side UID `PropFilter` lookups, fast local validation (`< 5 ms`), and lean `response_bytes` / `approx_tokens`.
4. **Privacy** — strictly zero-PII Docker telemetry (no contact names, emails, phones, birthdays, notes, queries, or `dav_body` anywhere in container logs).

> **Safety prerequisite:** Confirm `ICLOUD_READ_ONLY` is `false` (or unset) in `.env` before running Phases 2–5. Every test contact created during this run is prefixed with `[GAUNTLET]` and deleted in Phase 5.

---

## 1. Pre-Flight Operator Setup

Run these commands in **Terminal 1** from the repository root (`/home/abolinger/dev/icloud-mcp`):

```bash
# 1. Rebuild and restart the container with the latest hardened Contacts code
docker compose up -d --build

# 2. Verify all four iCloud protocols (especially CardDAV pod discovery)
docker compose run --rm icloud-mcp --check
# Expect: [PASS] Contacts CardDAV: pod pXX-contacts.icloud.com:443, <N> address books found

# 3. Verify container health
docker compose ps
curl -s http://127.0.0.1:${MCP_PORT:-18420}/healthz
```

Refresh Hermes Agent so it picks up the updated tool schemas (new pagination, `include_groups`, `etag`, `dry_run`, `uid`, and `confirm_name` parameters):

```bash
# Verify the live server advertises all 26 updated tools
hermes mcp test icloud

# Restart the Hermes messaging gateway so it reloads tool schemas (or start a fresh CLI session)
hermes gateway restart
```

In **Terminal 2**, open a live telemetry stream and keep it visible while Hermes executes Phases 1–5:

```bash
docker compose logs -f --since 1m icloud-mcp
```

*(Tip: `icloud-mcp` logs in `slog` `text` format by default (`MCP_LOG_FORMAT=text`), or JSON if `MCP_LOG_FORMAT=json`. All audit commands in Phase 6 work with the default text format.)*

---

## 2. How to Read Docker Telemetry for Efficiency & Privacy

Every tool invocation emits one `mcp tool call` line (linked via `request_id` to any `carddav diagnostic` or `large mcp tool response` warning for the same call):

| Log Field | Meaning | Healthy Baseline | Red Flag |
|---|---|---|---|
| `request_id` | Fresh per-tool-call correlation ID | Unique on every tool call; pairs `mcp tool call` with any `carddav diagnostic` | Reused across separate tool calls |
| `tool` | MCP tool name (`contacts_*`) | Matches the exact phase step | Unexpected extra retries or unrequested tools |
| `outcome` | `ok`, `error`, or `blocked` | `ok` on valid ops; `error` on Phase 1/4/5 negative tests; `blocked` only if `ICLOUD_READ_ONLY=true` | `error` on a valid Phase 1–3/5 step |
| `duration_ms` | End-to-end tool latency (ms) | Local validation: `< 5 ms`<br>Cached GET/PUT/DELETE: `150–700 ms`<br>Cold discovery or search: `300–1500 ms` | `> 5000 ms`, or a 404 GET taking `> 1000 ms` (indicates spurious pod rediscovery) |
| `response_bytes` / `approx_tokens` | Serialized MCP payload size & `bytes / 4` estimate | Single contact / delete: `300–1,500 B` (`75–375 tok`)<br>Paginated search (`limit=2–5`): `600–3,500 B` (`150–875 tok`) | `large mcp tool response` warning (`>= 32768 B` / `~8192 tok`) on a paginated search or single GET, or base64 `PHOTO` data |
| `error_kind` | Zero-PII error category (`validation`, `confirmation_required`, `group_protected`, `conflict`, `not_found`, `read_only`, `unauthorized`, `upstream_4xx`, `upstream_5xx`, `transport`, `decode_partial`, `timeout`, `canceled`, `internal`) | Exact expected kind for each Phase 1/4/5 negative check | Any `upstream_5xx`, `transport`, `unauthorized`, or `internal` |
| `dav_method` / `dav_status` / `dav_conditions` | Upstream CardDAV method (`GET`/`PUT`/`DELETE`/`REPORT`), HTTP status, and XML error condition tags (e.g. `valid-address-data`) | `GET`/`404` on intentional missing-card tests; `PUT`/`412` if concurrent race occurs | `dav_body` ever appearing (must NEVER exist), or unexpected `400`/`500` |
| `event` (on `carddav diagnostic`) | Protocol lifecycle events: `carddav_operation_failed`, `carddav_pod_rediscovery_triggered`, `carddav_scoped_props_fallback`, `carddav_transient_400_retry`, `carddav_partial_decode_warning` | **0** `carddav_pod_rediscovery_triggered` events on 404s | `carddav_pod_rediscovery_triggered` firing on a missing `.vcf` 404 |

**Privacy invariant:** Logs must **NEVER** contain `dav_body`, contact names, emails, phone numbers, birthdays, street addresses, notes, or search query strings.

---

## 3. Instructions for Hermes Agent (Copy-Paste Kickoff)

Paste this system briefing into Hermes Agent before starting Phase 1 (or hand Hermes this entire document and tell it to run Phases 1–5):

> **Shakedown Rules for Hermes Agent:**
> 1. Use **ONLY** the `icloud` MCP Contacts tools (`contacts_list_address_books`, `contacts_search_contacts`, `contacts_get_contact`, `contacts_create_contact`, `contacts_update_contact`, `contacts_delete_contact`). Do not use shell tools, Mail tools, or Calendar tools.
> 2. **Strict blast-radius rule:** Prefix every test contact you create with `[GAUNTLET]`. **NEVER** update or delete any pre-existing real contact or Apple Contacts group card.
> 3. Execute **Phases 1 through 5 in exact order**. Do not skip negative tests in Phase 4—they intentionally trigger guardrails.
> 4. Record and carry forward the exact values returned by the server (`BOOK_PATH`, `A_PATH`, `A_UID`, `A_ETAG_1..3`, `B_PATH`, `B_UID`, `B_ETAG_1..2`).
> 5. After each phase, output a concise **Pass/Fail Scoreboard** listing each check, the exact fields/errors returned, and PASS/FAIL. Stop immediately and report if any real contact would be affected or if Phase 5 cleanup leaves residue.

---

## 4. Six Self-Cleaning Test Phases

### Phase 1: Discovery, Pagination, Apple Group Filtering & Fast 404 (Read-Only)

**Prompt to paste to Hermes:**

> Run **Phase 1 (Read-Only Discovery, Pagination, Group Filtering & Fast 404)**:
> 1. Call `contacts_list_address_books`. Record the first writable (`read_only` false/omitted) address book path as `BOOK_PATH`.
> 2. Call `contacts_search_contacts` with `limit: 2, offset: 0` (leave `include_groups` omitted). Record `count`, `total_matched`, `has_more`, `next_offset`, and verify none of the returned contacts have `is_group: true`.
> 3. If `has_more` is `true`, call `contacts_search_contacts` with `limit: 2, offset: <next_offset>` and confirm the second page has zero overlap with page 1 and preserves alphabetical ordering.
> 4. Call `contacts_search_contacts` with `include_groups: true, limit: 20` and report whether any Apple group cards (`is_group: true`) exist on this account (confirming they were hidden by default in Step 2).
> 5. **Fast 404 by path:** Call `contacts_get_contact` with `contact_path: "<BOOK_PATH>nonexistent-gauntlet-404.vcf"` (joining cleanly with one `/`). Expect a clean `not_found` error.
> 6. **Fast 404 by UID:** Call `contacts_get_contact` with `uid: "00000000-0000-4000-8000-000000000404"` and `address_book_path: "<BOOK_PATH>"`. Expect a clean `not_found` error.
>
> Report the Phase 1 Pass/Fail Scoreboard (do not print personal details of real contacts—only counts, flags, and `BOOK_PATH`).

**Expected tool behavior:**
- `contacts_list_address_books` returns address books sorted deterministically by `name` then `path`.
- Pagination returns accurate `count`, `total_matched`, `has_more`, `next_offset` with disjoint pages and `is_group` excluded by default.
- Both missing-resource lookups fail cleanly with `not_found`.

**What to watch in Docker logs (Terminal 2):**
- `contacts_list_address_books`: `outcome=ok`, `result_count>=1`.
- `contacts_search_contacts`: `outcome=ok`, compact `response_bytes` / `approx_tokens` (`limit=2` should be well under 3 KB). Note if `carddav_scoped_props_fallback` is absent (means iCloud honored scoped props and skipped downloading `PHOTO` blobs).
- Step 5 (`contacts_get_contact` missing `.vcf`): `outcome=error`, `error_kind=not_found`, `carddav diagnostic` with `dav_method=GET dav_status=404`, **zero** `event=carddav_pod_rediscovery_triggered`, and fast latency (`< 700 ms`).

---

### Phase 2: vCard 3.0 Create (Person + Company-Only), Yearless Birthday (`--12-10`), Custom Labels & Multi-Token/Multi-Field Search

**Prompt to paste to Hermes:**

> Run **Phase 2 (Create Person + Company-Only, Yearless Birthday, Custom Labels & Multi-Field Search)**:
> 1. Create **Contact A (Person)** using `contacts_create_contact` with:
>    - `address_book_path`: `<BOOK_PATH>`
>    - `given_name`: `"[GAUNTLET] Ada"`
>    - `family_name`: `"Lovelace-Test"`
>    - `nickname`: `"Countess-Canary"`
>    - `organization`: `"Analytical Engine Labs"`
>    - `title`: `"Chief Algorithmist"`
>    - `birthday`: `"--12-10"`
>    - `emails`: `[{"type": "work", "value": "ada.gauntlet.canary@example.invalid"}, {"type": "other", "label": "Lab Dispatch", "value": "dispatch.gauntlet@example.invalid"}]`
>    - `phones`: `[{"type": "mobile", "value": "+1 (555) 019-2834"}, {"label": "SatPhone", "value": "+1-555-019-9901"}]`
>    - `addresses`: `[{"type": "work", "label": "Engine Room", "street": "10 Babbage Way", "city": "London", "region": "LDN", "postal_code": "SW1A 1AA", "country": "UK"}]`
>    - `urls`: `["https://gauntlet-canary.example.invalid/ada"]`
>    - `note`: `"Line 1; semicolon check; alpha-gauntlet-token"`
>    Save `A_PATH`, `A_UID`, and `A_ETAG_1`. Verify `full_name == "[GAUNTLET] Ada Lovelace-Test"`, `birthday == "--12-10"`, non-empty `etag`, `has_photo` false/omitted, `is_group` false/omitted, and the mobile phone normalized to `type: "cell"`.
> 2. Create **Contact B (Company-Only)** using `contacts_create_contact` with ONLY:
>    - `address_book_path`: `<BOOK_PATH>`
>    - `organization`: `"[GAUNTLET] Babbage Foundry Co."`
>    - `emails`: `[{"type": "work", "value": "ops.gauntlet.canary@example.invalid"}]`
>    - `phones`: `[{"type": "work", "value": "+1 (555) 014-7721"}]`
>    (Do NOT pass `given_name`, `family_name`, or `full_name`.) Save `B_PATH`, `B_UID`, and `B_ETAG_1`. Verify `full_name == "[GAUNTLET] Babbage Foundry Co."` and non-empty `etag`.
> 3. **Round-trip read by UID:** Call `contacts_get_contact` with `uid: "<A_UID>"`, `address_book_path: "<BOOK_PATH>"`. Verify `birthday == "--12-10"` (not `1604-12-10`), `phones` has `cell` + custom label `SatPhone`, `emails` has custom label `Lab Dispatch`, `addresses` has `Engine Room`, and `note` is literally `"Line 1; semicolon check; alpha-gauntlet-token"` (no `\;` artifacts).
> 4. **Round-trip read by path:** Call `contacts_get_contact` with `contact_path: "<B_PATH>"`. Verify org-only fields and `etag`.
> 5. **Multi-token & multi-field search checks** (call `contacts_search_contacts` with `address_book_path: "<BOOK_PATH>"` for each):
>    - `query: "Ada SatPhone SW1A"` → must match Contact A (`FN` + `X-ABLABEL` + `ADR`).
>    - `query: "Countess-Canary alpha-gauntlet-token"` → must match Contact A (`NICKNAME` + `NOTE`).
>    - `query: "5550192834"` → must match Contact A (phone-digit normalization).
>    - `query: "Babbage 5550147721"` → must match Contact B (`ORG` + normalized `TEL`).
>
> Report the Phase 2 Pass/Fail Scoreboard with exact `A_PATH`, `A_UID`, `A_ETAG_1`, `B_PATH`, `B_UID`, and `B_ETAG_1`.

**Expected tool behavior:**
- `contacts_create_contact` creates valid vCard 3.0 cards with `If-None-Match: *`, encodes `--12-10` with `X-APPLE-OMIT-YEAR=1604`, maps `mobile` → `CELL`, and sets `X-ABSHOWAS:COMPANY` on Contact B.
- `contacts_get_contact` by `uid` resolves Contact A cleanly via server-side `PropFilter` (with automatic fallback if needed) and decodes `--12-10` back without exposing `1604`.
- All 4 search queries return their exact target contact.

**What to watch in Docker logs (Terminal 2):**
- Both `contacts_create_contact` calls: `outcome=ok`, non-zero `email_count`/`phone_count`/`address_count`.
- `contacts_get_contact` by UID: `by_uid=true`, `outcome=ok`, fast single-card latency.
- **Privacy check:** Visually confirm none of `Ada`, `Lovelace`, `Babbage`, `example.invalid`, `555`, `SatPhone`, or `alpha-gauntlet-token` appear in Terminal 2!

---

### Phase 3: `dry_run` Update Preview, Non-Destructive Partial Patch, Escaping/Label Hygiene & Org-Only `FN` Sync

**Prompt to paste to Hermes:**

> Run **Phase 3 (`dry_run` Update, Non-Destructive Patch, Label/Escaping Hygiene & Org-Only `FN` Sync)**:
> 1. **`dry_run` preview on Contact A:** Call `contacts_update_contact` with `contact_path: "<A_PATH>"`, `etag: "<A_ETAG_1>"`, `dry_run: true`, `title: "Principal Algorithmist (Preview)"`. Verify `dry_run: true` and previewed `title`. Then call `contacts_get_contact(contact_path: "<A_PATH>")` and confirm `title` is STILL `"Chief Algorithmist"` and `etag` is STILL `<A_ETAG_1>`.
> 2. **Non-destructive partial patch on Contact A:** Call `contacts_update_contact` with `contact_path: "<A_PATH>"`, `etag: "<A_ETAG_1>"`, `title: "Principal Algorithmist"`, `emails: [{"type": "work", "value": "ada.updated.gauntlet@example.invalid"}]` (omit `phones`, `addresses`, `birthday`, `urls`, `nickname`, and `note`). Save the new `etag` as `A_ETAG_2` and verify `A_ETAG_2 != A_ETAG_1`.
> 3. **Verify preservation & orphaned `X-ABLABEL` pruning on Contact A:**
>    - Call `contacts_get_contact(contact_path: "<A_PATH>")` and verify: `title == "Principal Algorithmist"`, `emails` has only the updated work email, while untouched `phones` (with `SatPhone`), `addresses` (with `Engine Room`), `birthday == "--12-10"`, `urls`, `nickname == "Countess-Canary"`, and `note == "Line 1; semicolon check; alpha-gauntlet-token"` (no `\;` or `\\;` drift!) are all intact.
>    - Call `contacts_search_contacts(address_book_path: "<BOOK_PATH>", query: "Ada Lab Dispatch")` → MUST return **0 matches** (proving the replaced email's orphaned `itemN.X-ABLABEL:Lab Dispatch` was pruned!).
>    - Call `contacts_search_contacts(address_book_path: "<BOOK_PATH>", query: "Ada SatPhone")` → MUST still return **1 match** (proving untouched phone labels were preserved!).
> 4. **Second note round-trip escaping check on Contact A:** Call `contacts_update_contact` with `contact_path: "<A_PATH>"`, `etag: "<A_ETAG_2>"`, `note: "Updated; second; pass"`. Save `A_ETAG_3` (verify `A_ETAG_3 != A_ETAG_2`). Re-fetch Contact A and confirm `note` is literally `"Updated; second; pass"`.
> 5. **Org-only `FN` sync on Contact B:** Call `contacts_update_contact` with `contact_path: "<B_PATH>"`, `etag: "<B_ETAG_1>"`, `organization: "[GAUNTLET] Babbage Foundry & Steam"` (do NOT pass `full_name`). Verify returned `full_name` automatically synced to `"[GAUNTLET] Babbage Foundry & Steam"` while email and phone remain intact. Save `B_ETAG_2` (verify `B_ETAG_2 != B_ETAG_1`).
>
> Report the Phase 3 Pass/Fail Scoreboard with `A_ETAG_2`, `A_ETAG_3`, and `B_ETAG_2`.

**Expected tool behavior:**
- `dry_run: true` returns the patched preview without issuing a CardDAV `PUT` or changing the server ETag.
- Real updates rotate the ETag, preserve untouched properties, prune orphaned `itemN.X-ABLABEL` / `X-ABADR` entries for replaced collections, avoid `\;` → `\\;` escaping corruption, and auto-sync `FN` on org-only contacts when `organization` changes.

**What to watch in Docker logs (Terminal 2):**
- `contacts_update_contact` calls show `outcome=ok`, `fields_updated` matching the exact count of patched fields, and `dry_run=true` on Step 1.
- Every update returns a fresh ETag with compact `response_bytes` (`< 1,500 B`).

---

### Phase 4: Safety & Concurrency Guardrails (Negative Tests)

**Prompt to paste to Hermes:**

> Run **Phase 4 (Safety & Concurrency Guardrails — all calls below MUST be rejected cleanly)**:
> 1. **Stale ETag on update (`conflict`):** Call `contacts_update_contact` with `contact_path: "<A_PATH>"`, `etag: "<A_ETAG_1>"` (deliberately stale!), `title: "Should Be Rejected"`. Expect an ETag `conflict` error.
> 2. **No-op update (`validation`):** Call `contacts_update_contact` with ONLY `contact_path: "<A_PATH>"` (no fields). Expect a `validation` error ("at least one field to update is required").
> 3. **Invalid birthday (`validation`):** Call `contacts_update_contact` with `contact_path: "<A_PATH>"`, `etag: "<A_ETAG_3>"`, `birthday: "2026-02-30"`. Expect a `validation` error (and confirm the error message does NOT echo `"2026-02-30"`).
> 4. **Blank email anti-wipe guard (`validation`):** Call `contacts_update_contact` with `contact_path: "<A_PATH>"`, `etag: "<A_ETAG_3>"`, `emails: [{"type": "work", "value": "   "}]`. Expect a `validation` error (`emails[0].value is required`).
> 5. **Delete missing `confirm_name` (`confirmation_required`):** Call `contacts_delete_contact` with `contact_path: "<A_PATH>"` (omit `dry_run` and `confirm_name`). Expect a `confirmation_required` error.
> 6. **Delete wrong `confirm_name` (`confirmation_required`):** Call `contacts_delete_contact` with `contact_path: "<A_PATH>"`, `confirm_name: "Wrong Name"`. Expect a `confirmation_required` error.
> 7. **Collection-path delete rejection (`validation`):** Call `contacts_delete_contact` with `contact_path: "<BOOK_PATH>"` (collection path ending in `/`), `dry_run: true`. Expect a `validation` error rejecting collection paths.
> 8. **Integrity check:** Call `contacts_get_contact(contact_path: "<A_PATH>")` and verify Contact A still exists with `title == "Principal Algorithmist"`, `etag == "<A_ETAG_3>"`, and its updated email intact.
>
> Report the Phase 4 Pass/Fail Scoreboard with the exact error returned by each guardrail.

**Expected tool behavior:**
- All 7 negative calls fail cleanly with the exact guardrail error and mutate **nothing** on iCloud.
- *(Note: `error_kind` is emitted in Docker server logs; the MCP client receives concise plain-text error messages.)*
- *(Note: `contacts_delete_contact` also enforces `ErrGroupProtected` / `error_kind=group_protected` against Apple Contacts group cards; do not test deletion on real user group cards.)*
- *(Hermes pacing tip: Hermes's MCP gateway circuit breaker counts consecutive error responses—even expected negative-test errors—and may briefly pause the server for ~30–60s if all 7 negative calls run back-to-back. Interleave a read call like `contacts_get_contact` every 2–3 negative tests, or wait for the cooldown if it trips.)*

**What to watch in Docker logs (Terminal 2):**
- Exact `error_kind` sequence across the 7 calls:
  1. `error_kind=conflict`
  2. `error_kind=validation` (`duration_ms < 5`)
  3. `error_kind=validation` (`duration_ms < 5`, raw `"2026-02-30"` omitted from error text)
  4. `error_kind=validation` (`duration_ms < 5`)
  5. `error_kind=confirmation_required` (`duration_ms < 5` — fast-fails before any network fetch)
  6. `error_kind=confirmation_required`
  7. `error_kind=validation` (`duration_ms < 5`)
- Notice that local validation and missing-`confirm_name` guards short-circuit in milliseconds with **zero** CardDAV network traffic.

---

### Phase 5: Explicitly Authorized Safe Delete & Zero-Residue Verification

**Prompt to paste to Hermes:**

> Run **Phase 5 (Explicitly Authorized Safe Delete & Zero-Residue Cleanup)** — you are explicitly authorized to delete ONLY the two `[GAUNTLET]` test contacts created in Phase 2 (`A_PATH` and `B_UID`):
> 1. **`dry_run` delete preview on Contact A:** Call `contacts_delete_contact` with `contact_path: "<A_PATH>"`, `dry_run: true`. Verify `deleted: false`, `dry_run: true`, `full_name: "[GAUNTLET] Ada Lovelace-Test"`, `etag: "<A_ETAG_3>"`, `is_group` false/omitted.
> 2. **Stale ETag delete block (`conflict`):** Call `contacts_delete_contact` with `contact_path: "<A_PATH>"`, `etag: "<A_ETAG_1>"` (stale!), `confirm_name: "[GAUNTLET] Ada Lovelace-Test"`. Expect a `conflict` error.
> 3. **Authorized delete of Contact A by `contact_path`:** Call `contacts_delete_contact` with `contact_path: "<A_PATH>"`, `etag: "<A_ETAG_3>"`, `confirm_name: "[GAUNTLET] Ada Lovelace-Test"`. Verify `deleted: true`.
> 4. **Authorized delete of Contact B by `uid`:** Call `contacts_delete_contact` with `uid: "<B_UID>"`, `address_book_path: "<BOOK_PATH>"`, `etag: "<B_ETAG_2>"`, `confirm_name: "[GAUNTLET] Babbage Foundry & Steam"`. Verify `deleted: true`.
> 5. **Final Zero-Residue Verification:**
>    - Call `contacts_search_contacts(query: "[GAUNTLET]")` → MUST return `count: 0, total_matched: 0`.
>    - Call `contacts_get_contact(contact_path: "<A_PATH>")` → MUST return `not_found`.
>    - Call `contacts_get_contact(uid: "<B_UID>", address_book_path: "<BOOK_PATH>")` → MUST return `not_found`.
>
> Report the Phase 5 Pass/Fail Scoreboard and a final overall Phases 1–5 summary.

**Expected tool behavior:**
- `dry_run: true` previews deletion without removing the card.
- Stale ETag blocks deletion even when `confirm_name` matches.
- Both authorized deletes succeed (by `contact_path` and by `uid`), and post-delete verification confirms zero `[GAUNTLET]` residue on iCloud.

**What to watch in Docker logs (Terminal 2):**
- Step 2 logs `outcome=error error_kind=conflict`.
- Steps 3 & 4 log `outcome=ok`.
- Step 5's two 404 checks log `error_kind=not_found` with **zero** `carddav_pod_rediscovery_triggered` events.

---

### Phase 6: Post-Run Docker Telemetry, Efficiency & Zero-PII Privacy Audit (Operator Terminal)

After Hermes reports Phase 5 complete, run these read-only audit commands in **Terminal 1** (adjust `--since 30m` to match your run duration):

#### 6.1 Outcome & `error_kind` Breakdown
Verify every `error_kind` matches an expected Phase 1/4/5 test case and that zero `upstream_5xx`, `transport`, `unauthorized`, or `internal` errors occurred:

```bash
docker compose logs --no-log-prefix --since 30m icloud-mcp \
  | grep 'tool=contacts_' \
  | awk '{
      tool=""; out=""; kind="";
      for (i=1; i<=NF; i++) {
        if ($i ~ /^tool=/) tool=$i;
        if ($i ~ /^outcome=/) out=$i;
        if ($i ~ /^error_kind=/) kind=$i;
      }
      printf "%-32s %-14s %s\n", tool, out, (kind ? kind : "error_kind=none")
    }' \
  | sort | uniq -c
```

#### 6.2 Latency & Token Budget Efficiency Summary
Inspect per-call latency, response size, and estimated token cost, and confirm no `large mcp tool response` warnings fired:

```bash
docker compose logs --no-log-prefix --since 30m icloud-mcp \
  | grep 'tool=contacts_' \
  | awk '{
      tool=""; out=""; dur=""; bytes=""; tok="";
      for (i=1; i<=NF; i++) {
        if ($i ~ /^tool=/) tool=$i;
        if ($i ~ /^outcome=/) out=$i;
        if ($i ~ /^duration_ms=/) dur=$i;
        if ($i ~ /^response_bytes=/) bytes=$i;
        if ($i ~ /^approx_tokens=/) tok=$i;
      }
      printf "%-34s %-14s %-18s %-20s %s\n", tool, out, dur, bytes, tok
    }'

echo "--- Large response / fallback / partial-decode warnings (expect empty) ---"
docker compose logs --no-log-prefix --since 30m icloud-mcp \
  | grep -E 'large mcp tool response|carddav_scoped_props_fallback|carddav_partial_decode_warning' || true
```

#### 6.3 Spurious 404 Pod Rediscovery Check (Must Be 0 Matches)
Confirm missing `.vcf` 404s in Phases 1 & 5 did **not** invalidate the cached CardDAV pod session:

```bash
docker compose logs --no-log-prefix --since 30m icloud-mcp \
  | grep 'carddav_pod_rediscovery_triggered' \
  && echo "FAIL: spurious pod rediscovery occurred" \
  || echo "PASS: 0 pod rediscovery triggers"
```

#### 6.4 Zero-PII Privacy Audit (Must Be 0 Matches)
Search the container logs for every synthetic `[GAUNTLET]` canary value and for `dav_body`. **Any match is a privacy failure:**

```bash
docker compose logs --no-log-prefix --since 30m icloud-mcp \
  | grep -iE 'GAUNTLET|Lovelace|Countess-Canary|Analytical Engine|Babbage|example\.invalid|019-2834|019-9901|014-7721|5550192834|5550147721|SatPhone|Lab Dispatch|Engine Room|SW1A|alpha-gauntlet-token|1604-12-10|--12-10|2026-02-30|Principal Algorithmist|dav_body' \
  && echo "FAIL: PII or dav_body leaked into Docker logs!" \
  || echo "PASS: 0 PII / dav_body matches in Docker logs"
```

---

## 5. Final Sign-Off Checklist

- [ ] **Phase 1:** Deterministic address book listing, disjoint pagination, Apple groups excluded by default, fast 404s with `0` pod rediscoveries.
- [ ] **Phase 2:** Person + Company-only vCard 3.0 created, `--12-10` yearless birthday round-trips cleanly, `mobile` → `cell`, custom labels preserved, all 4 multi-token/phone-digit searches matched.
- [ ] **Phase 3:** `dry_run` preview did not mutate server state; partial patch rotated ETag, preserved untouched fields, pruned orphaned `Lab Dispatch` `X-ABLABEL`, kept `SatPhone` label & semicolon notes intact without `\;` drift, and auto-synced org-only `FN`.
- [ ] **Phase 4:** All 7 safety/concurrency guardrails rejected cleanly (`conflict`, 4× `validation` in `< 5 ms`, 2× `confirmation_required`) with zero mutation.
- [ ] **Phase 5:** `dry_run` delete preview worked, stale ETag blocked delete, path + UID authorized deletes succeeded, and `[GAUNTLET]` search returned `0` contacts.
- [ ] **Phase 6:** Telemetry shows expected `error_kind` breakdown, lean `approx_tokens`, `0` spurious pod rediscoveries, and `0` PII / `dav_body` log matches.
