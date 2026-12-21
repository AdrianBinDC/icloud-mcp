package mcpserver

// Raw-wire conformance harness for the 2026-07-28 protocol revision.
//
// Every probe below POSTs hand-built JSON-RPC bodies to /mcp over HTTP —
// no SDK client — so header, _meta, status-code, resultType, and cache-hint
// regressions are visible. Checks that fail on the current server are
// recorded in expectedFail with a pointer to the fixing issue; an
// expected-fail check that starts passing fails the test, so the marker
// must be removed in the same PR that fixes the gap (see #30 for the
// zero-expected-fail gate).

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/AdrianBinDC/icloud-mcp/internal/config"
)

const (
	confVersion = "2026-07-28"
	confToken   = "test-bearer-token"
)

// expectedFail maps check name -> fixing issue. Empty after #30.
// No expected-fail entries remain: every gap in the plan's gap table maps to
// a passing check below (final gate #30).
var expectedFail = map[string]string{}

// expectedAnnotations pins the hint values for every tool. A nil
// destructive pointer means the tool must not set destructiveHint at all
// (the SDK default is true, so presence matters).
var expectedAnnotations = map[string]struct {
	readOnly, idempotent bool
	destructive          *bool
}{
	"mail_list_mailboxes":         {readOnly: true, idempotent: true},
	"mail_search_messages":        {readOnly: true, idempotent: true},
	"mail_get_message":            {idempotent: true, destructive: boolPtr(false)},
	"mail_send_message":           {destructive: boolPtr(true)},
	"mail_create_draft":           {destructive: boolPtr(false)},
	"mail_update_flags":           {idempotent: true, destructive: boolPtr(false)},
	"mail_move_message":           {destructive: boolPtr(false)},
	"mail_delete_message":         {destructive: boolPtr(true)},
	"mail_delete_by_filter":       {destructive: boolPtr(true)},
	"mail_move_by_filter":         {destructive: boolPtr(false)},
	"mail_unsubscribe":            {destructive: boolPtr(false)},
	"calendar_list_calendars":     {readOnly: true, idempotent: true},
	"calendar_list_events":        {readOnly: true, idempotent: true},
	"calendar_get_event":          {readOnly: true, idempotent: true},
	"calendar_create_event":       {destructive: boolPtr(false)},
	"calendar_update_event":       {destructive: boolPtr(false)},
	"calendar_delete_event":       {destructive: boolPtr(true)},
	"calendar_move_event":         {destructive: boolPtr(false)},
	"calendar_delete_calendar":    {destructive: boolPtr(true)},
	"calendar_respond_event":      {destructive: boolPtr(false)},
	"contacts_list_address_books": {readOnly: true, idempotent: true},
	"contacts_search_contacts":    {readOnly: true, idempotent: true},
	"contacts_get_contact":        {readOnly: true, idempotent: true},
	"contacts_create_contact":     {destructive: boolPtr(false)},
	"contacts_update_contact":     {destructive: boolPtr(false)},
	"contacts_delete_contact":     {destructive: boolPtr(true)},
}

func confMeta(version string) map[string]any {
	return map[string]any{
		"io.modelcontextprotocol/protocolVersion":    version,
		"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "conformance-probe", "version": "1.0.0"},
		"io.modelcontextprotocol/clientCapabilities": map[string]any{},
	}
}

func confBody(t *testing.T, id any, method string, params map[string]any) []byte {
	t.Helper()
	msg := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if id != nil {
		msg["id"] = id
	}
	data, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal probe body: %v", err)
	}
	return data
}

func confParams(meta map[string]any, extra map[string]any) map[string]any {
	params := map[string]any{}
	if meta != nil {
		params["_meta"] = meta
	}
	for k, v := range extra {
		params[k] = v
	}
	return params
}

type confResponse struct {
	status int
	header http.Header
	raw    []byte
	// messages holds one decoded JSON-RPC message per data: event / JSON body.
	messages []map[string]any
}

func (r confResponse) first(t *testing.T) map[string]any {
	t.Helper()
	if len(r.messages) == 0 {
		t.Fatalf("no JSON-RPC message in response (status %d, body %q)", r.status, r.raw)
	}
	return r.messages[0]
}

func (r confResponse) result(t *testing.T) map[string]any {
	t.Helper()
	msg := r.first(t)
	if err, ok := msg["error"]; ok {
		t.Fatalf("unexpected JSON-RPC error: %v (body %q)", err, r.raw)
	}
	res, ok := msg["result"].(map[string]any)
	if !ok {
		t.Fatalf("missing result object (body %q)", r.raw)
	}
	return res
}

func (r confResponse) rpcError(t *testing.T) map[string]any {
	t.Helper()
	msg := r.first(t)
	err, ok := msg["error"].(map[string]any)
	if !ok {
		t.Fatalf("expected JSON-RPC error, got %q", r.raw)
	}
	return err
}

// doRaw posts a hand-built JSON-RPC body to /mcp with the given headers
// (Authorization is always set from confToken unless overridden).
func doRaw(t *testing.T, ts *httptest.Server, body []byte, headers map[string]string) confResponse {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build probe request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+confToken)
	for k, v := range headers {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("probe POST: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read probe response: %v", err)
	}
	out := confResponse{status: resp.StatusCode, header: resp.Header, raw: raw}
	for _, line := range strings.Split(string(raw), "\n") {
		if after, ok := strings.CutPrefix(line, "data: "); ok {
			var m map[string]any
			if err := json.Unmarshal([]byte(after), &m); err == nil {
				out.messages = append(out.messages, m)
			}
		}
	}
	if len(out.messages) == 0 && len(raw) > 0 {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err == nil {
			out.messages = []map[string]any{m}
		}
	}
	return out
}

func modernHeaders(method, name string) map[string]string {
	h := map[string]string{
		"MCP-Protocol-Version": confVersion,
		"Mcp-Method":           method,
	}
	if name != "" {
		h["Mcp-Name"] = name
	}
	return h
}

func checkErrf(format string, args ...any) error { return fmt.Errorf(format, args...) }

func requireStatus(r confResponse, want int) error {
	if r.status != want {
		return checkErrf("HTTP status = %d, want %d (body %q)", r.status, want, r.raw)
	}
	return nil
}

func requireResultType(res map[string]any) error {
	if got, _ := res["resultType"].(string); got != "complete" {
		return checkErrf("resultType = %q, want %q", got, "complete")
	}
	return nil
}

func requireServerInfoMeta(res map[string]any) error {
	meta, _ := res["_meta"].(map[string]any)
	info, _ := meta["io.modelcontextprotocol/serverInfo"].(map[string]any)
	if name, _ := info["name"].(string); name != ServerName {
		return checkErrf("_meta.serverInfo.name = %q, want %q", name, ServerName)
	}
	return nil
}

func requireCacheHints(res map[string]any) error {
	if got, _ := res["ttlMs"].(float64); got != 300000 {
		return checkErrf("ttlMs = %v, want 300000", res["ttlMs"])
	}
	if got, _ := res["cacheScope"].(string); got != "public" {
		return checkErrf("cacheScope = %q, want public", got)
	}
	return nil
}

func TestConformanceModernProtocol(t *testing.T) {
	ts, _ := setupTestServer(t, nil)

	meta := confMeta(confVersion)
	discoverBody := confBody(t, 1, "server/discover", confParams(meta, nil))
	listToolsBody := confBody(t, 2, "tools/list", confParams(meta, nil))

	checks := []struct {
		name string
		run  func() error
	}{
		{"discover/valid", func() error {
			r := doRaw(t, ts, discoverBody, modernHeaders("server/discover", ""))
			if err := requireStatus(r, http.StatusOK); err != nil {
				return err
			}
			res := r.result(t)
			if err := requireResultType(res); err != nil {
				return err
			}
			if err := requireServerInfoMeta(res); err != nil {
				return err
			}
			versions, _ := res["supportedVersions"].([]any)
			found := false
			for _, v := range versions {
				if v == confVersion {
					found = true
				}
			}
			if !found {
				return checkErrf("supportedVersions %v missing %s", versions, confVersion)
			}
			return nil
		}},
		{"discover/server-options", func() error {
			r := doRaw(t, ts, discoverBody, modernHeaders("server/discover", ""))
			if err := requireStatus(r, http.StatusOK); err != nil {
				return err
			}
			res := r.result(t)
			if err := requireCacheHints(res); err != nil {
				return err
			}
			if got, _ := res["instructions"].(string); got == "" {
				return checkErrf("instructions missing or empty")
			}
			caps, _ := res["capabilities"].(map[string]any)
			if _, ok := caps["logging"]; ok {
				return checkErrf("capabilities advertises deprecated logging: %v", caps["logging"])
			}
			tools, _ := caps["tools"].(map[string]any)
			if got, _ := tools["listChanged"].(bool); got {
				return checkErrf("capabilities.tools.listChanged = true, want false")
			}
			if _, ok := caps["resources"]; ok {
				return checkErrf("capabilities advertises out-of-scope resources")
			}
			if _, ok := caps["prompts"]; ok {
				return checkErrf("capabilities advertises out-of-scope prompts")
			}
			return nil
		}},
		{"meta/missing-protocol-version", func() error {
			m := confMeta(confVersion)
			delete(m, "io.modelcontextprotocol/protocolVersion")
			r := doRaw(t, ts, confBody(t, 3, "server/discover", confParams(m, nil)), modernHeaders("server/discover", ""))
			if err := requireStatus(r, http.StatusBadRequest); err != nil {
				return err
			}
			if code, _ := r.rpcError(t)["code"].(float64); code != -32602 {
				return checkErrf("error code = %v, want -32602", r.rpcError(t)["code"])
			}
			return nil
		}},
		{"meta/missing-client-capabilities", func() error {
			m := confMeta(confVersion)
			delete(m, "io.modelcontextprotocol/clientCapabilities")
			r := doRaw(t, ts, confBody(t, 4, "server/discover", confParams(m, nil)), modernHeaders("server/discover", ""))
			if err := requireStatus(r, http.StatusBadRequest); err != nil {
				return err
			}
			if code, _ := r.rpcError(t)["code"].(float64); code != -32602 {
				return checkErrf("error code = %v, want -32602", r.rpcError(t)["code"])
			}
			return nil
		}},
		{"meta/unsupported-version", func() error {
			r := doRaw(t, ts, confBody(t, 5, "server/discover", confParams(confMeta("2099-01-01"), nil)),
				map[string]string{"MCP-Protocol-Version": "2099-01-01", "Mcp-Method": "server/discover"})
			if err := requireStatus(r, http.StatusBadRequest); err != nil {
				return err
			}
			errObj := r.rpcError(t)
			if code, _ := errObj["code"].(float64); code != -32022 {
				return checkErrf("error code = %v, want -32022", errObj["code"])
			}
			data, _ := errObj["data"].(map[string]any)
			supported, _ := data["supported"].([]any)
			if len(supported) == 0 {
				return checkErrf("unsupported-version error carries no supported list: %v", errObj)
			}
			return nil
		}},
		{"headers/method-mismatch", func() error {
			r := doRaw(t, ts, discoverBody, map[string]string{
				"MCP-Protocol-Version": confVersion,
				"Mcp-Method":           "tools/list",
			})
			if err := requireStatus(r, http.StatusBadRequest); err != nil {
				return err
			}
			if code, _ := r.rpcError(t)["code"].(float64); code != -32020 {
				return checkErrf("error code = %v, want -32020", r.rpcError(t)["code"])
			}
			return nil
		}},
		{"headers/name-mismatch", func() error {
			call := confBody(t, 6, "tools/call", confParams(meta, map[string]any{
				"name":      "mail_list_mailboxes",
				"arguments": map[string]any{},
			}))
			r := doRaw(t, ts, call, modernHeaders("tools/call", "mail_search_messages"))
			if err := requireStatus(r, http.StatusBadRequest); err != nil {
				return err
			}
			if code, _ := r.rpcError(t)["code"].(float64); code != -32020 {
				return checkErrf("error code = %v, want -32020", r.rpcError(t)["code"])
			}
			return nil
		}},
		{"method/unknown", func() error {
			r := doRaw(t, ts, confBody(t, 7, "no/such-method", confParams(meta, nil)), modernHeaders("no/such-method", ""))
			if err := requireStatus(r, http.StatusNotFound); err != nil {
				return err
			}
			if code, _ := r.rpcError(t)["code"].(float64); code != -32601 {
				return checkErrf("error code = %v, want -32601", r.rpcError(t)["code"])
			}
			return nil
		}},
		{"transport/get-405", func() error {
			req, err := http.NewRequest(http.MethodGet, ts.URL+"/mcp", nil)
			if err != nil {
				t.Fatalf("build GET: %v", err)
			}
			req.Header.Set("Authorization", "Bearer "+confToken)
			req.Header.Set("Accept", "application/json, text/event-stream")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("GET /mcp: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			_, _ = io.Copy(io.Discard, resp.Body)
			if resp.StatusCode != http.StatusMethodNotAllowed {
				return checkErrf("GET /mcp status = %d, want 405", resp.StatusCode)
			}
			if resp.Header.Get("Allow") != "POST" {
				return checkErrf("GET /mcp Allow = %q, want POST", resp.Header.Get("Allow"))
			}
			return nil
		}},
		{"transport/notification-202", func() error {
			body := confBody(t, nil, "notifications/cancelled", map[string]any{
				"requestId": 99, "reason": "conformance probe",
			})
			r := doRaw(t, ts, body, modernHeaders("notifications/cancelled", ""))
			if err := requireStatus(r, http.StatusAccepted); err != nil {
				return err
			}
			if len(r.raw) != 0 {
				return checkErrf("notification response body = %q, want empty", r.raw)
			}
			return nil
		}},
		{"tools/list/cache-hints", func() error {
			r := doRaw(t, ts, listToolsBody, modernHeaders("tools/list", ""))
			if err := requireStatus(r, http.StatusOK); err != nil {
				return err
			}
			res := r.result(t)
			if err := requireResultType(res); err != nil {
				return err
			}
			return requireCacheHints(res)
		}},
		{"tools/list/annotations", func() error {
			r := doRaw(t, ts, listToolsBody, modernHeaders("tools/list", ""))
			if err := requireStatus(r, http.StatusOK); err != nil {
				return err
			}
			tools, _ := r.result(t)["tools"].([]any)
			if len(tools) != len(expectedAnnotations) {
				return checkErrf("tools/list returned %d tools, want %d", len(tools), len(expectedAnnotations))
			}
			for _, tv := range tools {
				tool, _ := tv.(map[string]any)
				name, _ := tool["name"].(string)
				want, ok := expectedAnnotations[name]
				if !ok {
					return checkErrf("unexpected tool %q", name)
				}
				ann, _ := tool["annotations"].(map[string]any)
				if ann == nil {
					return checkErrf("tool %s missing annotations", name)
				}
				if got, _ := ann["readOnlyHint"].(bool); got != want.readOnly {
					return checkErrf("%s readOnlyHint = %v, want %v", name, got, want.readOnly)
				}
				if got, _ := ann["idempotentHint"].(bool); got != want.idempotent {
					return checkErrf("%s idempotentHint = %v, want %v", name, got, want.idempotent)
				}
				gotD, present := ann["destructiveHint"].(bool)
				switch {
				case want.destructive == nil && present:
					return checkErrf("%s destructiveHint present (%v), want unset", name, gotD)
				case want.destructive != nil && !present:
					return checkErrf("%s destructiveHint missing, want %v", name, *want.destructive)
				case want.destructive != nil && gotD != *want.destructive:
					return checkErrf("%s destructiveHint = %v, want %v", name, gotD, *want.destructive)
				}
			}
			return nil
		}},
		{"tools/list/output-schemas", func() error {
			r := doRaw(t, ts, listToolsBody, modernHeaders("tools/list", ""))
			if err := requireStatus(r, http.StatusOK); err != nil {
				return err
			}
			tools, _ := r.result(t)["tools"].([]any)
			var missing []string
			for _, tv := range tools {
				tool, _ := tv.(map[string]any)
				if _, ok := tool["outputSchema"]; !ok {
					missing = append(missing, fmt.Sprint(tool["name"]))
				}
			}
			if len(missing) > 0 {
				return checkErrf("tools missing outputSchema: %s", strings.Join(missing, ", "))
			}
			return nil
		}},
		{"tools/call/error-is-isError", func() error {
			call := confBody(t, 8, "tools/call", confParams(meta, map[string]any{
				"name":      "mail_get_message",
				"arguments": map[string]any{"mailbox": "INBOX", "uid": 424242},
			}))
			r := doRaw(t, ts, call, modernHeaders("tools/call", "mail_get_message"))
			if err := requireStatus(r, http.StatusOK); err != nil {
				return err
			}
			res := r.result(t)
			if isErr, _ := res["isError"].(bool); !isErr {
				return checkErrf("expected isError:true result, got %q", r.raw)
			}
			if _, ok := res["structuredContent"]; ok {
				return checkErrf("error result must not carry structuredContent")
			}
			return nil
		}},
		{"tools/call/structured-output", func() error {
			call := confBody(t, 9, "tools/call", confParams(meta, map[string]any{
				"name":      "mail_list_mailboxes",
				"arguments": map[string]any{"include_counts": false},
			}))
			r := doRaw(t, ts, call, modernHeaders("tools/call", "mail_list_mailboxes"))
			if err := requireStatus(r, http.StatusOK); err != nil {
				return err
			}
			res := r.result(t)
			if err := requireResultType(res); err != nil {
				return err
			}
			sc, ok := res["structuredContent"].(map[string]any)
			if !ok {
				return checkErrf("structuredContent missing or not an object: %q", r.raw)
			}
			if _, ok := sc["mailboxes"]; !ok {
				return checkErrf("structuredContent missing mailboxes: %v", sc)
			}
			// TextContent mirror must carry the same JSON.
			content, _ := res["content"].([]any)
			if len(content) == 0 {
				return checkErrf("expected TextContent mirror alongside structuredContent")
			}
			text, _ := content[0].(map[string]any)["text"].(string)
			var mirrored map[string]any
			if err := json.Unmarshal([]byte(text), &mirrored); err != nil {
				return checkErrf("TextContent mirror is not JSON: %v", err)
			}
			if _, ok := mirrored["mailboxes"]; !ok {
				return checkErrf("TextContent mirror missing mailboxes: %s", text)
			}
			return nil
		}},
		{"origin/invalid", func() error {
			r := doRaw(t, ts, listToolsBody, map[string]string{
				"MCP-Protocol-Version": confVersion,
				"Mcp-Method":           "tools/list",
				"Origin":               "https://evil.example",
			})
			if err := requireStatus(r, http.StatusForbidden); err != nil {
				return err
			}
			return nil
		}},
		{"origin/same-origin", func() error {
			// Same-origin Origin (host matches) proceeds past OriginGuard.
			r := doRaw(t, ts, listToolsBody, map[string]string{
				"MCP-Protocol-Version": confVersion,
				"Mcp-Method":           "tools/list",
				"Origin":               "http://" + strings.TrimPrefix(ts.URL, "http://"),
			})
			if err := requireStatus(r, http.StatusOK); err != nil {
				return err
			}
			return nil
		}},
		{"stateless/independent-calls", func() error {
			// Two independent modern calls on a fresh server, no
			// Mcp-Session-Id anywhere, must both succeed identically.
			var first string
			for _, id := range []any{11, 12} {
				call := confBody(t, id, "tools/call", confParams(meta, map[string]any{
					"name":      "mail_list_mailboxes",
					"arguments": map[string]any{"include_counts": false},
				}))
				r := doRaw(t, ts, call, modernHeaders("tools/call", "mail_list_mailboxes"))
				if err := requireStatus(r, http.StatusOK); err != nil {
					return err
				}
				if r.header.Get("Mcp-Session-Id") != "" {
					return checkErrf("stateless response set Mcp-Session-Id: %q", r.header.Get("Mcp-Session-Id"))
				}
				if isErr, _ := r.result(t)["isError"].(bool); isErr {
					return checkErrf("tools/call returned isError")
				}
				text := fmt.Sprint(r.first(t)["result"])
				if first == "" {
					first = text
				} else if text != first {
					return checkErrf("independent stateless calls returned different results")
				}
			}
			return nil
		}},
		{"auth/missing-token", func() error {
			r := doRaw(t, ts, listToolsBody, map[string]string{
				"MCP-Protocol-Version": confVersion,
				"Mcp-Method":           "tools/list",
				"Authorization":        "",
			})
			if err := requireStatus(r, http.StatusUnauthorized); err != nil {
				return err
			}
			if got := r.header.Get("WWW-Authenticate"); got != "Bearer" {
				return checkErrf("WWW-Authenticate = %q, want Bearer", got)
			}
			return nil
		}},
	}

	for _, c := range checks {
		t.Run(c.name, func(t *testing.T) {
			err := c.run()
			fixing, expected := expectedFail[c.name]
			switch {
			case err != nil && expected:
				t.Logf("EXPECTED-FAIL %s (fixed by %s): %v", c.name, fixing, err)
			case err != nil:
				t.Fatalf("FAIL %s: %v", c.name, err)
			case expected:
				t.Fatalf("PASS %s but still marked expected-fail for %s: remove the marker", c.name, fixing)
			default:
				t.Logf("PASS %s", c.name)
			}
		})
	}
}

// TestConformancePerfBaseline records the median for server/discover and
// tools/list (20 iterations each). The harness itself must not move it;
// later PRs compare against the numbers recorded in the #21 PR description.
func TestConformancePerfBaseline(t *testing.T) {
	ts, _ := setupTestServer(t, nil)
	meta := confMeta(confVersion)
	probe := func(t *testing.T, id any, method string) {
		t.Helper()
		var durations []time.Duration
		for range 20 {
			start := time.Now()
			r := doRaw(t, ts, confBody(t, id, method, confParams(meta, nil)), modernHeaders(method, ""))
			if r.status != http.StatusOK {
				t.Fatalf("%s probe status = %d, want 200", method, r.status)
			}
			durations = append(durations, time.Since(start))
		}
		slices.Sort(durations)
		t.Logf("perf %s median=%v min=%v max=%v (n=20)", method, durations[len(durations)/2], durations[0], durations[len(durations)-1])
	}
	probe(t, 1, "server/discover")
	probe(t, 2, "tools/list")
}

// TestConformancePerfToolCalls logs the median of one representative
// tools/call per family (10 iterations each) for final-gate comparison
// against the #21 trunk baseline. Floors: 500 ms per affected tool call.
func TestConformancePerfToolCalls(t *testing.T) {
	ts, _ := setupTestServer(t, nil)
	meta := confMeta(confVersion)
	probes := []struct {
		name string
		args map[string]any
	}{
		{"mail_list_mailboxes", map[string]any{"include_counts": false}},
		{"calendar_list_events", map[string]any{"start": "2026-12-01", "end": "2026-12-31", "timezone": "UTC"}},
		{"contacts_search_contacts", map[string]any{"query": "", "limit": 10}},
	}
	for _, p := range probes {
		var durations []time.Duration
		for range 10 {
			start := time.Now()
			r := doRaw(t, ts, confBody(t, 50, "tools/call", confParams(meta, map[string]any{
				"name": p.name, "arguments": p.args,
			})), modernHeaders("tools/call", p.name))
			if r.status != http.StatusOK {
				t.Fatalf("%s status = %d (body %q)", p.name, r.status, r.raw)
			}
			durations = append(durations, time.Since(start))
		}
		slices.Sort(durations)
		t.Logf("perf %s median=%v min=%v max=%v (n=10)", p.name, durations[len(durations)/2], durations[0], durations[len(durations)-1])
	}
}

// TestConformanceMailStructuredOutput validates structuredContent + the
// TextContent JSON mirror for representative mail tools against the fake
// IMAP backend.
func TestConformanceMailStructuredOutput(t *testing.T) {
	ts, _ := setupTestServer(t, nil)
	meta := confMeta(confVersion)
	cases := []struct {
		id   int
		name string
		args map[string]any
	}{
		{id: 21, name: "mail_list_mailboxes", args: map[string]any{"include_counts": false}},
		{id: 22, name: "mail_search_messages", args: map[string]any{"mailbox": "INBOX", "limit": 10}},
		{id: 23, name: "mail_get_message", args: map[string]any{"mailbox": "INBOX", "uid": 1}},
		{id: 24, name: "mail_delete_by_filter", args: map[string]any{"mailbox": "INBOX", "from": "example.com", "dry_run": true, "max_messages": 10}},
	}
	for _, tc := range cases {
		call := confBody(t, tc.id, "tools/call", confParams(meta, map[string]any{
			"name": tc.name, "arguments": tc.args,
		}))
		r := doRaw(t, ts, call, modernHeaders("tools/call", tc.name))
		if r.status != http.StatusOK {
			t.Fatalf("%s status = %d (body %q)", tc.name, r.status, r.raw)
		}
		res := r.result(t)
		if err := requireResultType(res); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if _, ok := res["structuredContent"]; !ok {
			t.Fatalf("%s: missing structuredContent", tc.name)
		}
		content, _ := res["content"].([]any)
		if len(content) == 0 {
			t.Fatalf("%s: missing TextContent mirror", tc.name)
		}
		text, _ := content[0].(map[string]any)["text"].(string)
		var mirrored, structured map[string]any
		if err := json.Unmarshal([]byte(text), &mirrored); err != nil {
			t.Fatalf("%s: TextContent mirror not JSON: %v", tc.name, err)
		}
		structured, _ = res["structuredContent"].(map[string]any)
		if structured == nil {
			t.Fatalf("%s: structuredContent not an object", tc.name)
		}
		// Mirror and structuredContent must describe the same payload.
		m1, _ := json.Marshal(mirrored)
		m2, _ := json.Marshal(structured)
		if string(m1) != string(m2) {
			t.Fatalf("%s: TextContent mirror differs from structuredContent", tc.name)
		}
	}
}

// confStructuredResult asserts a tools/call response carries
// resultType=complete, structuredContent, and a TextContent mirror with
// identical JSON, returning the structured payload.
func confStructuredResult(t *testing.T, r confResponse, name string) map[string]any {
	t.Helper()
	if r.status != http.StatusOK {
		t.Fatalf("%s status = %d (body %q)", name, r.status, r.raw)
	}
	res := r.result(t)
	if err := requireResultType(res); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	structured, ok := res["structuredContent"].(map[string]any)
	if !ok {
		t.Fatalf("%s: structuredContent missing or not an object: %q", name, r.raw)
	}
	content, _ := res["content"].([]any)
	if len(content) == 0 {
		t.Fatalf("%s: missing TextContent mirror", name)
	}
	text, _ := content[0].(map[string]any)["text"].(string)
	var mirrored map[string]any
	if err := json.Unmarshal([]byte(text), &mirrored); err != nil {
		t.Fatalf("%s: TextContent mirror not JSON: %v", name, err)
	}
	m1, _ := json.Marshal(mirrored)
	m2, _ := json.Marshal(structured)
	if string(m1) != string(m2) {
		t.Fatalf("%s: TextContent mirror differs from structuredContent", name)
	}
	return structured
}

// TestConformanceCalendarStructuredOutput runs a create -> get -> update ->
// move -> delete sequence against the fake CalDAV backend, asserting
// schema-valid structuredContent (the SDK validates against the inferred
// outputSchema) at every step.
func TestConformanceCalendarStructuredOutput(t *testing.T) {
	ts, _ := setupTestServer(t, nil)
	meta := confMeta(confVersion)
	call := func(id int, name string, args map[string]any) map[string]any {
		t.Helper()
		return confStructuredResult(t, doRaw(t, ts, confBody(t, id, "tools/call",
			confParams(meta, map[string]any{"name": name, "arguments": args})), modernHeaders("tools/call", name)), name)
	}

	created := call(31, "calendar_create_event", map[string]any{
		"calendar_path": "/calendars/home/",
		"summary":       "ZZ-MCP-CONFORMANCE-FAKE Event",
		"start":         "2026-12-15",
		"end":           "2026-12-16",
		"all_day":       true,
	})
	eventPath, _ := created["event_path"].(string)
	if eventPath == "" {
		t.Fatalf("create: no event_path in %v", created)
	}
	uid, _ := created["uid"].(string)

	got := call(32, "calendar_get_event", map[string]any{"event_path": eventPath})
	if got["uid"] != uid {
		t.Fatalf("get: uid = %v, want %v", got["uid"], uid)
	}

	updated := call(33, "calendar_update_event", map[string]any{
		"event_path": eventPath, "summary": "ZZ-MCP-CONFORMANCE-FAKE Event (updated)",
	})
	if updated["summary"] != "ZZ-MCP-CONFORMANCE-FAKE Event (updated)" {
		t.Fatalf("update: summary = %v", updated["summary"])
	}

	moved := call(34, "calendar_move_event", map[string]any{
		"event_path": eventPath, "destination_calendar_path": "/calendars/work/",
	})
	destPath, _ := moved["destination_event_path"].(string)
	if !moved["moved"].(bool) || destPath == "" {
		t.Fatalf("move: moved=%v destination=%q", moved["moved"], destPath)
	}

	deleted := call(35, "calendar_delete_event", map[string]any{"event_path": destPath})
	if !deleted["deleted"].(bool) {
		t.Fatalf("delete: deleted = %v, want true", deleted["deleted"])
	}

	// Read-only tools too.
	if sc := call(36, "calendar_list_calendars", map[string]any{}); sc["calendars"] == nil {
		t.Fatalf("list_calendars: missing calendars in %v", sc)
	}
	if sc := call(37, "calendar_list_events", map[string]any{"start": "2026-12-01", "end": "2026-12-31", "timezone": "UTC"}); sc["events"] == nil {
		t.Fatalf("list_events: missing events in %v", sc)
	}
}

// TestConformanceContactsStructuredOutput runs create -> search -> update ->
// delete against the fake CardDAV backend, asserting structuredContent at
// every step and that the update preserves untouched fields.
func TestConformanceContactsStructuredOutput(t *testing.T) {
	ts, _ := setupTestServer(t, nil)
	meta := confMeta(confVersion)
	call := func(id int, name string, args map[string]any) map[string]any {
		t.Helper()
		return confStructuredResult(t, doRaw(t, ts, confBody(t, id, "tools/call",
			confParams(meta, map[string]any{"name": name, "arguments": args})), modernHeaders("tools/call", name)), name)
	}

	created := call(41, "contacts_create_contact", map[string]any{
		"given_name":  "ZZ",
		"family_name": "MCP-CONFORMANCE-FAKE",
		"emails":      []map[string]any{{"type": "WORK", "value": "zz-conformance-fake@example.invalid"}},
	})
	contactPath, _ := created["contact_path"].(string)
	etag, _ := created["etag"].(string)
	if contactPath == "" || etag == "" {
		t.Fatalf("create: missing contact_path/etag in %v", created)
	}
	if created["full_name"] != "ZZ MCP-CONFORMANCE-FAKE" {
		t.Fatalf("create: full_name = %v", created["full_name"])
	}

	found := call(42, "contacts_search_contacts", map[string]any{"query": "zz-conformance-fake@example.invalid", "limit": 10})
	contactsList, _ := found["contacts"].([]any)
	if len(contactsList) != 1 {
		t.Fatalf("search: %d matches, want 1 (%v)", len(contactsList), found)
	}

	updated := call(43, "contacts_update_contact", map[string]any{
		"contact_path": contactPath, "etag": etag, "title": "Conformance Probe",
	})
	if updated["title"] != "Conformance Probe" {
		t.Fatalf("update: title = %v", updated["title"])
	}
	emails, _ := updated["emails"].([]any)
	if len(emails) != 1 {
		t.Fatalf("update must preserve untouched emails, got %v", updated["emails"])
	}

	got := call(44, "contacts_get_contact", map[string]any{"contact_path": contactPath})
	if got["title"] != "Conformance Probe" {
		t.Fatalf("get: title = %v", got["title"])
	}

	deleted := call(45, "contacts_delete_contact", map[string]any{
		"contact_path": contactPath, "confirm_name": "ZZ MCP-CONFORMANCE-FAKE",
	})
	if !deleted["deleted"].(bool) {
		t.Fatalf("delete: deleted = %v, want true", deleted["deleted"])
	}
	if sc := call(46, "contacts_list_address_books", map[string]any{}); sc["address_books"] == nil {
		t.Fatalf("list_address_books: missing address_books in %v", sc)
	}
}

// TestConformanceRateLimit verifies burst+1 raw POSTs against a low-burst
// server: the first burst are 200, the next is 429 with Retry-After, and
// /healthz is never throttled.
func TestConformanceRateLimit(t *testing.T) {
	ts, _ := setupTestServer(t, func(cfg *config.Config) {
		cfg.RateLimitRPS = 1
		cfg.RateLimitBurst = 2
	})
	meta := confMeta(confVersion)
	for i := 1; i <= 2; i++ {
		r := doRaw(t, ts, confBody(t, i, "tools/list", confParams(meta, nil)), modernHeaders("tools/list", ""))
		if r.status != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200 (body %q)", i, r.status, r.raw)
		}
	}
	r := doRaw(t, ts, confBody(t, 3, "tools/list", confParams(meta, nil)), modernHeaders("tools/list", ""))
	if r.status != http.StatusTooManyRequests {
		t.Fatalf("burst+1 status = %d, want 429 (body %q)", r.status, r.raw)
	}
	if r.header.Get("Retry-After") == "" {
		t.Fatal("429 response missing Retry-After header")
	}
	for range 5 {
		resp, err := http.Get(ts.URL + "/healthz")
		if err != nil {
			t.Fatalf("healthz: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("healthz status = %d, want 200 (healthz must not be rate-limited)", resp.StatusCode)
		}
	}
}

// TestConformanceSubscriptionsListenAck verifies that a subscriptions/listen
// requesting toolsListChanged is acknowledged first with the field omitted
// (the tool set is static and listChanged is false) and subscriptionId set.
func TestConformanceSubscriptionsListenAck(t *testing.T) {
	ts, _ := setupTestServer(t, nil)
	body := confBody(t, 42, "subscriptions/listen", confParams(confMeta(confVersion), map[string]any{
		"notifications": map[string]any{"toolsListChanged": true},
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/mcp", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("build listen request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+confToken)
	req.Header.Set("MCP-Protocol-Version", confVersion)
	req.Header.Set("Mcp-Method", "subscriptions/listen")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("subscriptions/listen: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("subscriptions/listen status = %d, want 200 (body %q)", resp.StatusCode, raw)
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if after, ok := strings.CutPrefix(line, "data: "); ok {
			var msg map[string]any
			if err := json.Unmarshal([]byte(after), &msg); err != nil {
				t.Fatalf("decode SSE event: %v", err)
			}
			if msg["method"] != "notifications/subscriptions/acknowledged" {
				t.Fatalf("first event method = %v, want notifications/subscriptions/acknowledged", msg["method"])
			}
			params, _ := msg["params"].(map[string]any)
			if params == nil {
				t.Fatalf("ack missing params: %v", msg)
			}
			if got, _ := params["_meta"].(map[string]any)["io.modelcontextprotocol/subscriptionId"].(float64); got != 42 {
				t.Fatalf("ack subscriptionId = %v, want 42", params["_meta"])
			}
			notifs, _ := params["notifications"].(map[string]any)
			if _, present := notifs["toolsListChanged"]; present {
				t.Fatalf("ack must omit toolsListChanged (listChanged=false), got %v", notifs)
			}
			return
		}
	}
	t.Fatal("no SSE data event on subscriptions/listen stream")
}
