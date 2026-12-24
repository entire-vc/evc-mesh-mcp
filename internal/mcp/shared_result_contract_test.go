package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

const sharedFixtureSHA = "a80afe7df04282097d08e1ef7fe7cf693448560f28133f8b0927fe4bad2a5c7d"

func sharedFixture(t *testing.T) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("testdata/shared_result_wire_v2.json")
	if err != nil || sharedHash(raw) != sharedFixtureSHA {
		t.Fatal("API fixture pin changed", err)
	}
	v, err := sharedJSONValue(raw)
	if err != nil {
		t.Fatal(err)
	}
	m := sharedMap(v)
	if m["design_sha256"] != sharedResultDesignSHA256 || sharedNumber(m["version"]) != 2 || sharedNumber(m["wire_version"]) != 1 {
		t.Fatal("wrong design/wire version")
	}
	return m
}
func sharedClone(v any) any { b, _ := json.Marshal(v); c, _ := sharedJSONValue(b); return c }

func TestSharedResultAPIFixture(t *testing.T) {
	f := sharedFixture(t)
	cases := []struct {
		key   string
		rule  sharedRule
		valid func(map[string]any) bool
	}{
		{"stage_request", sharedStage, func(m map[string]any) bool { return sharedFilesValid(m, "files") }},
		{"staged", sharedStaged, nil}, {"preview", sharedPreview, sharedPreviewValid}, {"preview_content", sharedContent, nil},
		{"consent_request", sharedConsent, nil}, {"grant_mutation", sharedGrantMutation, nil},
		{"disclosure", sharedDisclosure, sharedDisclosureValid}, {"activated", sharedDisclosure, sharedDisclosureValid}, {"revoked", sharedDisclosure, sharedDisclosureValid},
		{"receipt", sharedReceipt, sharedReceiptValid}, {"sealed_receipt", sharedReceipt, sharedReceiptValid},
		{"accepted_wait", sharedAcceptedWait, nil}, {"capabilities_disabled", sharedCapability, nil},
	}
	for _, c := range cases {
		t.Run(c.key, func(t *testing.T) {
			v := f[c.key]
			valid := func(v any) bool { return c.rule.check(v) && (c.valid == nil || c.valid(sharedMap(v))) }
			if !valid(v) {
				t.Fatal("positive API golden rejected")
			}
			sharedMutateSchema(t, v, c.rule.schema, valid)
		})
	}
	p := sharedMap(f["preview"])
	if sharedValueDigest(p["envelope"]) != f["envelope_sha256"] || string(appendSharedJSON(nil, p["envelope"])) != f["envelope_canonical"] {
		t.Fatal("canonical API envelope changed")
	}
	a := sharedMap(f["preview_content"])
	artifact := sharedMap(sharedMap(p["envelope"])["manifest"].([]any)[0])
	if !sharedContentValid(a, artifact) {
		t.Fatal("exact content rejected")
	}
	for _, field := range []string{"artifact_id", "sha256", "size_bytes", "content_base64"} {
		m := sharedMap(sharedClone(a))
		m[field] = sharedMap(f["staged"])["export_id"]
		if sharedContentValid(m, artifact) {
			t.Fatalf("unbound content accepted: %s", field)
		}
	}
}

// Every present nested field gets a null mutation; every required field is
// removed; every object gets an unknown private key. The root must refuse all
// mutations, with the original fixture as the positive control each time.
func sharedMutateSchema(t *testing.T, original any, schema map[string]any, valid func(any) bool) {
	t.Helper()
	var walk func(any, map[string]any, func(any) any)
	walk = func(v any, s map[string]any, rebuild func(any) any) {
		switch s["type"] {
		case "object":
			m := sharedMap(v)
			props := s["properties"].(map[string]any)
			required := map[string]bool{}
			for _, k := range s["required"].([]string) {
				required[k] = true
			}
			unknown := sharedMap(sharedClone(m))
			unknown["private-source-canary"] = "secret"
			if valid(rebuild(unknown)) {
				t.Fatal("unknown field accepted")
			}
			for k, child := range m {
				copy := sharedMap(sharedClone(m))
				copy[k] = nil
				if valid(rebuild(copy)) {
					t.Fatalf("null %s accepted", k)
				}
				for _, wrong := range []any{[]any{}, false, map[string]any{}, json.Number("1.5")} {
					kind := props[k].(map[string]any)["type"]
					if _, ok := wrong.([]any); ok && kind == "array" {
						continue
					}
					if _, ok := wrong.(map[string]any); ok && kind == "object" {
						continue
					}
					if _, ok := wrong.(bool); ok && kind == "boolean" {
						continue
					}
					c := sharedMap(sharedClone(m))
					c[k] = wrong
					if valid(rebuild(c)) {
						t.Fatalf("mistyped %s accepted", k)
					}
				}
				if required[k] {
					delete(copy, k)
					if valid(rebuild(copy)) {
						t.Fatalf("missing %s accepted", k)
					}
				}
				childKey := k
				walk(child, props[k].(map[string]any), func(replacement any) any {
					c := sharedMap(sharedClone(m))
					c[childKey] = replacement
					return rebuild(c)
				})
			}
		case "array":
			for i, child := range v.([]any) {
				index := i
				walk(child, s["items"].(map[string]any), func(replacement any) any { c := sharedClone(v).([]any); c[index] = replacement; return rebuild(c) })
			}
		}
	}
	walk(original, schema, func(v any) any { return v })
}

func TestSharedResultCapabilityDiscovery(t *testing.T) {
	for _, mode := range []string{"enabled", "default", "capability-off", "exposure-off", "no-session", "missing", "disabled", "unknown", "wrong-version", "wrong-limits"} {
		t.Run(mode, func(t *testing.T) {
			calls := 0
			f := sharedFixture(t)
			u := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.URL.Path != "/api/v1/shared-result-capabilities" {
					t.Error("capability fallback", r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				if mode == "missing" {
					w.WriteHeader(404)
					return
				}
				m := sharedMap(sharedClone(f["capabilities_disabled"]))
				m["enabled"] = mode != "disabled"
				if mode == "unknown" {
					m["private-source-canary"] = "secret"
				}
				if mode == "wrong-version" {
					m["version"] = json.Number("2")
				}
				if mode == "wrong-limits" {
					m["max_files"] = json.Number("9")
				}
				_ = json.NewEncoder(w).Encode(m)
			}))
			defer u.Close()
			cfg := ServerConfig{Profile: ProfileCore, RESTClient: NewRESTClient(u.URL, "synthetic-test-key"), Session: &AgentSession{AgentID: uuid.New()}, SharedResultCapability: mode != "capability-off" && mode != "default", SharedResultExposure: mode != "exposure-off" && mode != "default"}
			if mode == "no-session" {
				cfg.Session = nil
			}
			s := NewServer(cfg)
			tools := s.MCPServer().ListTools()
			for _, spec := range sharedTools {
				_, exists := tools[spec.name]
				if exists != (mode == "enabled") {
					t.Fatal("incorrect tool exposure", spec.name)
				}
				if exists {
					if _, ok := toolKinds[spec.name]; !ok {
						t.Fatal("missing annotation")
					}
				}
			}
			raw, _ := json.Marshal(tools["wait_for"].Tool)
			if strings.Contains(string(raw), "shared_result") != (mode == "enabled") {
				t.Fatal("incorrect shared wait discovery", string(raw))
			}
			if (mode == "default" || mode == "capability-off" || mode == "exposure-off" || mode == "no-session") && calls != 0 {
				t.Fatal("disabled flag caused network request")
			}
			a := sharedMap(sharedClone(f["wait_request"]))
			a["task_id"] = sharedMap(f["receipt"])["task_id"]
			if mode != "enabled" {
				r, _ := s.handleWaitFor(context.Background(), sharedRequest(t, a))
				if !r.IsError {
					t.Fatal("disabled runtime allowed wait")
				}
			}
		})
	}
}

func TestSharedResultRejectsRedirectAndRawResponse(t *testing.T) {
	h := sharedHTTP(t, false)
	spec := sharedTools[1]
	args := sharedToolArgs(h.fixture, spec)
	if sharedCall(t, h, spec.name, args).IsError {
		t.Fatal("positive preview refused")
	}
	fetched := 0
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fetched++ }))
	defer destination.Close()
	h.redirect = destination.URL + "/private-source-canary"
	if !sharedCall(t, h, spec.name, args).IsError || fetched != 0 {
		t.Fatal("redirect followed")
	}
	h.redirect = ""
	for _, value := range []any{map[string]any{"task": map[string]any{"comments": "private-source-canary"}}, map[string]any{"version": 1, "private-source-canary": "secret"}, nil} {
		if value == nil {
			value = []any{}
		}
		h.override = value
		r := sharedCall(t, h, spec.name, args)
		if !r.IsError || strings.Contains(fmt.Sprint(r), "private-source-canary") {
			t.Fatal("raw response escaped boundary")
		}
	}
}

func TestSharedResultRuntimeUnknownArgumentsAndNoFallback(t *testing.T) {
	for _, spec := range sharedTools {
		t.Run(spec.name, func(t *testing.T) {
			h := sharedHTTP(t, spec.receiver)
			a := sharedToolArgs(h.fixture, spec)
			if sharedCall(t, h, spec.name, a).IsError {
				t.Fatal("positive control refused")
			}
			for _, mutation := range []string{"unknown", "missing-id", "null-id", "wrong-request"} {
				m := sharedMap(sharedClone(a))
				switch mutation {
				case "unknown":
					m["private-source-canary"] = "secret"
				case "missing-id":
					delete(m, spec.id)
				case "null-id":
					m[spec.id] = nil
				case "wrong-request":
					m["request"] = map[string]any{"issuer_id": "private-source-canary"}
				}
				before := len(h.calls)
				r := sharedCall(t, h, spec.name, m)
				if !r.IsError || strings.Contains(fmt.Sprint(r), "private-source-canary") {
					t.Fatal("invalid arguments exposed")
				}
				if len(h.calls) != before+1 {
					t.Fatal("invalid args reached resource endpoint")
				}
			}
		})
	}
	h := sharedHTTP(t, true)
	for _, on := range []string{"card", "manual", "result", "mr"} {
		a := sharedMap(sharedClone(h.fixture["wait_request"]))
		a["task_id"] = sharedMap(h.fixture["receipt"])["task_id"]
		a["on"] = on
		before := len(h.calls)
		if !sharedCall(t, h, "wait_for", a).IsError || len(h.calls) != before {
			t.Fatal("shared result downgraded", on)
		}
	}
}

func TestSharedResultTransportInt64AndEpoch(t *testing.T) {
	h := sharedHTTP(t, true)
	f := h.fixture
	huge := json.Number("9007199254740993")
	a := sharedMap(sharedClone(f["wait_request"]))
	a["task_id"] = sharedMap(f["receipt"])["task_id"]
	sharedMap(a["shared_result_binding"])["result_revision"] = huge
	accepted := sharedMap(sharedClone(f["accepted_wait"]))
	w := sharedMap(accepted["wait"])
	sharedMap(w["shared_result_binding"])["result_revision"] = huge
	sharedMap(w["shared_result_snapshot"])["authorization_epoch"] = huge
	w["checkout_generation"] = huge
	h.override = accepted
	r := sharedCall(t, h, "wait_for", a)
	if r.IsError {
		t.Fatal("large integer positive control refused", r)
	}
	if !strings.Contains(fmt.Sprint(r), "9007199254740993") || !sharedEqual(h.bodies[0]["shared_result_binding"], a["shared_result_binding"]) {
		t.Fatal("int64 lost")
	}
	// An exact authorization epoch travels unchanged in mutation and result.
	spec := sharedTools[4]
	args := sharedToolArgs(f, spec)
	sharedMap(args["request"])["expected_authorization_epoch"] = huge
	active := sharedMap(sharedClone(f["activated"]))
	active["authorization_epoch"] = huge
	h.override = active
	if sharedCall(t, h, spec.name, args).IsError || sharedMap(h.bodies[len(h.bodies)-1])["expected_authorization_epoch"] != huge {
		t.Fatal("epoch lost")
	}
}

func TestSharedResultContentLimitsAndManifest(t *testing.T) {
	f := sharedFixture(t)
	s := sharedMap(f["stage_request"])
	files, allowed := []any{}, []any{}
	for i := 0; i < sharedResultMaxFiles; i++ {
		name := fmt.Sprintf("file-%d.txt", i)
		allowed = append(allowed, name)
		files = append(files, map[string]any{"safe_name": name, "media_type": "text/plain", "content_base64": base64.StdEncoding.EncodeToString(make([]byte, sharedResultMaxBytes/sharedResultMaxFiles))})
	}
	s["files"], sharedMap(s["scope"])["allowed_files"] = files, allowed
	if !sharedStage.check(s) || !sharedFilesValid(s, "files") {
		t.Fatal("8 files / 1 MiB positive control rejected")
	}
	files[0].(map[string]any)["content_base64"] = base64.StdEncoding.EncodeToString(make([]byte, sharedResultMaxBytes/sharedResultMaxFiles+1))
	if sharedFilesValid(s, "files") {
		t.Fatal("aggregate overflow accepted")
	}
	for _, name := range []string{"../x", "a/b", "a\\b", ".", "..", "a\x00b", "a\nb", strings.Repeat("a", 256)} {
		if sharedName.check(name) {
			t.Fatal("unsafe name accepted")
		}
	}
	p := sharedMap(f["preview"])
	env := sharedMap(p["envelope"])
	for _, field := range []string{"outcome", "provenance", "scope", "result_revision"} {
		m := sharedMap(sharedClone(p))
		e := sharedMap(m["envelope"])
		switch field {
		case "outcome":
			e[field] = "rejected"
		case "result_revision":
			e[field] = json.Number("9007199254740993")
		default:
			e[field] = sharedClone(env[field])
			sharedMap(e[field])["version"] = json.Number("2")
		}
		if sharedPreviewValid(m) {
			t.Fatal("digest substitution accepted", field)
		}
	}
	manifest := env["manifest"].([]any)
	env["manifest"] = append(manifest, sharedClone(manifest[0]))
	if sharedEnvelopeValid(env) {
		t.Fatal("duplicate artifact accepted")
	}
}

// The HTTP fixture is only the true external transport boundary. These tests
// prove MCP routing, exact serialization and refusal/redaction; they do not
// stand in for API DB/authority/consent integration tests.
type sharedHTTPFixture struct {
	server             *Server
	fixture            map[string]any
	calls              []string
	bodies             []map[string]any
	status             int
	override           any
	redirect           string
	capabilityOverride any
	capabilityStatus   int
}

func sharedHTTP(t *testing.T, receiver bool) *sharedHTTPFixture {
	t.Helper()
	h := &sharedHTTPFixture{fixture: sharedFixture(t)}
	u := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.calls = append(h.calls, r.Method+" "+r.URL.Path)
		if r.Header.Get("X-Agent-Key") != "synthetic-test-key" {
			t.Error("missing exact auth transport")
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/shared-result-capabilities" {
			if h.capabilityStatus != 0 {
				w.WriteHeader(h.capabilityStatus)
				return
			}
			m := sharedMap(sharedClone(h.fixture["capabilities_disabled"]))
			m["enabled"] = true
			var value any = m
			if h.capabilityOverride != nil {
				value = h.capabilityOverride
			}
			_ = json.NewEncoder(w).Encode(value)
			return
		}
		if r.Method == http.MethodPost {
			if !namedResultUUID(r.Header.Get(idempotencyKeyHeader)) {
				t.Error("missing UUID idempotency key")
			}
			raw, _ := ioReadAllTest(r)
			b, e := sharedJSONValue(raw)
			if e != nil {
				t.Error(e)
			}
			h.bodies = append(h.bodies, sharedMap(b))
		}
		if h.redirect != "" {
			w.Header().Set("Location", h.redirect)
			w.WriteHeader(http.StatusFound)
			return
		}
		if h.status != 0 {
			w.WriteHeader(h.status)
			_, _ = w.Write([]byte(`{"message":"private-source-canary","source_task":{"comments":["secret"]}}`))
			return
		}
		var value any
		switch {
		case strings.HasSuffix(r.URL.Path, "/result-exports") && r.Method == http.MethodPost:
			value = h.fixture["staged"]
		case strings.HasSuffix(r.URL.Path, "/wait"):
			value = h.fixture["accepted_wait"]
		case strings.HasSuffix(r.URL.Path, "/disclosures"):
			value = h.fixture["disclosure"]
		case strings.HasSuffix(r.URL.Path, "/activate"):
			value = h.fixture["activated"]
		case strings.HasSuffix(r.URL.Path, "/revoke"):
			value = h.fixture["revoked"]
		case strings.Contains(r.URL.Path, "/content/") || strings.Contains(r.URL.Path, "/preview-content/"):
			value = h.fixture["preview_content"]
		case strings.HasPrefix(r.URL.Path, "/api/v1/result-exports/"):
			value = h.fixture["preview"]
		case strings.HasPrefix(r.URL.Path, "/api/v1/result-disclosures/"):
			value = h.fixture["activated"]
		default:
			t.Error("unexpected source read", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		if h.override != nil {
			value = h.override
		}
		_ = json.NewEncoder(w).Encode(value)
	}))
	t.Cleanup(u.Close)
	binding := sharedMap(sharedMap(h.fixture["arm"])["shared_result_binding"])
	actor := binding["publisher_id"].(string)
	if receiver {
		actor = binding["receiver_id"].(string)
	}
	h.server = NewServer(ServerConfig{Session: &AgentSession{AgentID: uuid.MustParse(actor)}, RESTClient: NewRESTClient(u.URL, "synthetic-test-key"), Profile: ProfileCore, SharedResultCapability: true, SharedResultExposure: true})
	return h
}
func ioReadAllTest(r *http.Request) ([]byte, error) { defer r.Body.Close(); return io.ReadAll(r.Body) }
func sharedRequest(t *testing.T, args any) mcpsdk.CallToolRequest {
	t.Helper()
	raw, _ := json.Marshal(args)
	var req mcpsdk.CallToolRequest
	b := append([]byte(`{"params":{"name":"synthetic","arguments":`), raw...)
	b = append(b, []byte(`}}`)...)
	if err := json.Unmarshal(b, &req); err != nil {
		t.Fatal(err)
	}
	return req
}
func sharedCall(t *testing.T, h *sharedHTTPFixture, name string, args any) *mcpsdk.CallToolResult {
	t.Helper()
	var result *mcpsdk.CallToolResult
	var err error
	if name == "wait_for" {
		result, err = h.server.handleWaitFor(context.Background(), sharedRequest(t, args))
	} else {
		for _, spec := range sharedTools {
			if spec.name == name {
				result, err = h.server.handleSharedResultTool(context.Background(), sharedRequest(t, args), spec)
				break
			}
		}
	}
	if err != nil || result == nil {
		t.Fatal("unexpected handler error", err)
	}
	return result
}
func sharedToolArgs(f map[string]any, spec sharedTool) map[string]any {
	p := sharedMap(f["preview"])
	d := sharedMap(f["disclosure"])
	id := p["envelope"].(map[string]any)["export_id"]
	if spec.id == "task_id" {
		id = sharedMap(p["envelope"])["source_task_id"]
	}
	if spec.id == "disclosure_id" {
		id = d["disclosure_id"]
	}
	a := map[string]any{spec.id: id}
	if spec.request != nil {
		key := "grant_mutation"
		if spec.name == "stage_result_export" {
			key = "stage_request"
		}
		if spec.name == "authorize_result_disclosure" {
			key = "consent_request"
		}
		a["request"], a["idempotency_key"] = f[key], "00000011-0000-4000-8000-000000000001"
	}
	if spec.artifact {
		a["artifact_id"] = sharedMap(f["preview_content"])["artifact_id"]
	}
	if spec.receiver {
		a["shared_result_binding"] = sharedMap(f["arm"])["shared_result_binding"]
	}
	return a
}

func TestSharedResultToolsTransportRoundtrip(t *testing.T) {
	for _, spec := range sharedTools {
		t.Run(spec.name, func(t *testing.T) {
			h := sharedHTTP(t, spec.receiver)
			a := sharedToolArgs(h.fixture, spec)
			r := sharedCall(t, h, spec.name, a)
			if r.IsError {
				t.Fatalf("positive control refused: %+v", r)
			}
			if spec.request != nil && !sharedEqual(h.bodies[0], a["request"]) {
				t.Fatal("mutation fields changed")
			}
			if len(h.server.MCPServer().ListTools()) == 0 {
				t.Fatal("empty registration")
			}
			if strings.Contains(fmt.Sprint(r), "source_task\"") || strings.Contains(fmt.Sprint(r), "private-source-canary") {
				t.Fatal("raw source leaked")
			}
		})
	}
}

func TestSharedResultDisabledRevoke(t *testing.T) {
	for _, mode := range []string{"disabled", "missing", "unknown", "wrong-version", "local-off", "no-session", "unauthorized"} {
		t.Run(mode, func(t *testing.T) {
			h := sharedHTTP(t, false)
			var spec sharedTool
			for _, tool := range sharedTools {
				if tool.name == "revoke_result_disclosure" {
					spec = tool
				}
			}
			a := sharedToolArgs(h.fixture, spec)
			if r := sharedCall(t, h, spec.name, a); r.IsError {
				t.Fatal("enabled revoke positive control refused", r)
			}
			before := len(h.bodies)
			h.capabilityOverride = sharedClone(h.fixture["capabilities_disabled"])
			switch mode {
			case "missing":
				h.capabilityStatus = http.StatusNotFound
			case "unknown":
				sharedMap(h.capabilityOverride)["private-source-canary"] = "secret"
			case "wrong-version":
				sharedMap(h.capabilityOverride)["version"] = json.Number("2")
			case "local-off":
				h.server.sharedResults = false
			case "no-session":
				h.server.session = nil
			case "unauthorized":
				h.status = http.StatusForbidden
			}
			r := sharedCall(t, h, spec.name, a)
			if r.IsError != (mode != "disabled") {
				t.Fatalf("incorrect disabled revoke result: %+v", r)
			}
			calls := len(h.bodies) - before
			wantCalls := 0
			if mode == "disabled" || mode == "unauthorized" {
				wantCalls = 1
			}
			if calls != wantCalls {
				t.Fatalf("API revoke mutations = %d, want %d", calls, wantCalls)
			}
			if mode == "disabled" && !sharedEqual(h.bodies[before], a["request"]) {
				t.Fatal("disabled revoke changed exact digest/epoch request")
			}
			if mode == "unauthorized" && strings.Contains(fmt.Sprint(r), "private-source-canary") {
				t.Fatal("disabled revoke leaked API authorization error")
			}
		})
	}
}

func TestSharedResultDisabledRejectsNewOperationsAndContent(t *testing.T) {
	for _, spec := range sharedTools {
		if spec.name == "revoke_result_disclosure" {
			continue
		}
		t.Run(spec.name, func(t *testing.T) {
			h := sharedHTTP(t, spec.receiver)
			a := sharedToolArgs(h.fixture, spec)
			if sharedCall(t, h, spec.name, a).IsError {
				t.Fatal("enabled positive control refused")
			}
			h.capabilityOverride = sharedClone(h.fixture["capabilities_disabled"])
			before := len(h.calls)
			if !sharedCall(t, h, spec.name, a).IsError || len(h.calls) != before+1 || h.calls[before] != "GET /api/v1/shared-result-capabilities" {
				t.Fatal("disabled operation reached API beyond capability check")
			}
		})
	}
	h := sharedHTTP(t, true)
	a := sharedMap(sharedClone(h.fixture["wait_request"]))
	task := sharedMap(h.fixture["receipt"])["task_id"].(string)
	a["task_id"] = task
	if sharedCall(t, h, "wait_for", a).IsError {
		t.Fatal("enabled wait positive control refused")
	}
	h.server.checkouts.Store(task, "synthetic-token")
	h.capabilityOverride = sharedClone(h.fixture["capabilities_disabled"])
	before := len(h.calls)
	if !sharedCall(t, h, "wait_for", a).IsError || len(h.calls) != before+1 {
		t.Fatal("disabled arm reached API or succeeded")
	}
	if _, exists := h.server.checkouts.Load(task); !exists {
		t.Fatal("disabled arm released checkout")
	}
}

func TestSharedResultWaitAcceptedAndRedaction(t *testing.T) {
	h := sharedHTTP(t, true)
	f := h.fixture
	a := sharedMap(sharedClone(f["wait_request"]))
	a["task_id"] = sharedMap(f["receipt"])["task_id"]
	task := a["task_id"].(string)
	h.server.checkouts.Store(task, "synthetic-token")
	r := sharedCall(t, h, "wait_for", a)
	if r.IsError {
		t.Fatal("positive wait refused", r)
	}
	if _, ok := h.server.checkouts.Load(task); ok {
		t.Fatal("accepted wait checkout retained")
	}
	if !sharedEqual(h.bodies[0], f["wait_request"]) {
		t.Fatal("session/binding changed")
	}
	if strings.Contains(fmt.Sprint(r), "synthetic shared result") {
		t.Fatal("ordinary outcome note escaped receiver projection")
	}
	key := sharedWaitIdempotency(task, "receiver", h.bodies[0])
	if !namedResultUUID(key) || key != sharedWaitIdempotency(task, "receiver", h.bodies[0]) {
		t.Fatal("unstable key")
	}
	var logs bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(old)
	for _, status := range []int{400, 403, 404, 409, 500} {
		h.status = status
		h.server.checkouts.Store(task, "synthetic-token")
		r = sharedCall(t, h, "wait_for", a)
		if !r.IsError || strings.Contains(fmt.Sprint(r), "private-source-canary") {
			t.Fatal("unsafe error", r)
		}
		if _, ok := h.server.checkouts.Load(task); !ok {
			t.Fatal("refusal released checkout")
		}
	}
	if strings.Contains(logs.String(), "private-source-canary") {
		t.Fatal("error body logged")
	}
	h.status = 0
	for _, field := range []string{"agent_id", "receiver_session_id", "checkout_generation", "shared_result_binding", "shared_result_snapshot", "private-source-canary"} {
		m := sharedMap(sharedClone(f["accepted_wait"]))
		w := sharedMap(m["wait"])
		w[field] = "private-source-canary"
		h.override = m
		if !sharedCall(t, h, "wait_for", a).IsError {
			t.Fatal("unbound receipt accepted", field)
		}
	}
}

func TestSharedResultReceiverProjectionRefusals(t *testing.T) {
	h := sharedHTTP(t, true)
	spec := sharedTools[len(sharedTools)-1]
	args := sharedToolArgs(h.fixture, spec)
	if sharedCall(t, h, spec.name, args).IsError {
		t.Fatal("positive receiver bytes refused")
	}
	for _, mutation := range []string{"foreign", "sibling", "no-consent", "unknown", "digest", "revoked", "authorized"} {
		t.Run(mutation, func(t *testing.T) {
			a := sharedMap(sharedClone(args))
			h.override = nil
			h.status = 0
			switch mutation {
			case "foreign":
				sharedMap(a["shared_result_binding"])["receiver_id"] = "00000012-0000-4000-8000-000000000001"
			case "sibling":
				a["artifact_id"] = "00000012-0000-4000-8000-000000000001"
			case "no-consent":
				h.status = 404
			case "revoked":
				h.override = h.fixture["revoked"]
			case "authorized":
				h.override = h.fixture["disclosure"]
			default:
				d := sharedMap(sharedClone(h.fixture["activated"]))
				if mutation == "unknown" {
					sharedMap(d["envelope"])["private-source-canary"] = "secret"
				} else {
					d["envelope_sha256"] = strings.Repeat("f", 64)
				}
				h.override = d
			}
			before := len(h.calls)
			r := sharedCall(t, h, spec.name, a)
			if !r.IsError || strings.Contains(fmt.Sprint(r), "private-source-canary") {
				t.Fatal("unsafe projection accepted")
			}
			for _, route := range h.calls[before:] {
				if strings.Contains(route, "/content/") {
					t.Fatal("invalid grant fetched content")
				}
			}
		})
	}
}
