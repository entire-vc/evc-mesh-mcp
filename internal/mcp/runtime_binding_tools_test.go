package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

const (
	runtimeTestWorkspace = "10000000-0000-4000-8000-000000000001"
	runtimeTestOwner     = "10000000-0000-4000-8000-000000000002"
	runtimeTestScope     = `"workspace_id":"` + runtimeTestWorkspace + `","resource_owner_workspace_id":"` + runtimeTestOwner + `","binding_ref":"review/worker-b"`
	runtimeTestPath      = "/api/v1/workspaces/" + runtimeTestWorkspace + "/runtime/bindings/review%2Fworker-b"
	runtimeTestPermit    = `{"task_id":"10000000-0000-4000-8000-000000000003","reviewer_id":"10000000-0000-4000-8000-000000000004","profile_id":"preferred","request_id":"10000000-0000-4000-8000-000000000005"}`
	runtimeTestReserve   = `{"idempotency_key":"review-attempt-1","profile_id":"preferred","task_id":"10000000-0000-4000-8000-000000000003","checkout_generation":9007199254740993,"checkout_request_id":"10000000-0000-4000-8000-000000000005","worker_ref":"worker-1","expected_catalog_revision":5,"expected_catalog_digest":"catalog-digest","expected_admission_revision":7,"expected_profile_revision":"profile-revision","expected_pool_set_digest":"pool-set-digest","ttl_seconds":60}`
)

func TestRuntimeBindingToolsProxy(t *testing.T) {
	runtimeTestReserveBody := strings.TrimSuffix(runtimeTestReserve, "}") + `,"ops_prechange":true}`
	tests := []struct {
		name, tool, method, suffix, input, wantRequest, response string
		status                                                   int
	}{
		{"binding capability", "get_runtime_binding", "GET", "", "", "", `{"ops_prechange_reservation_v1":true,"revision":8}`, 200},
		{"older binding", "get_runtime_binding", "GET", "", "", "", `{"revision":7}`, 200},
		{"binding denied", "get_runtime_binding", "GET", "", "", "", `{"error_code":"forbidden","message":"binding is not permitted"}`, 403},
		{"permit", "assign_runtime_ops_prechange", "POST", "/ops-prechange-assignments", runtimeTestPermit, runtimeTestPermit, `{"generation":9007199254740993,"expires_at":"2026-12-16T18:00:00Z"}`, 200},
		{"permit denied", "assign_runtime_ops_prechange", "POST", "/ops-prechange-assignments", runtimeTestPermit, runtimeTestPermit, `{"error_code":"forbidden","details":"ops_prechange_source_owner_required"}`, 403},
		{"reservation created", "reserve_runtime_ops_prechange", "POST", "/reservations", runtimeTestReserve, runtimeTestReserveBody, `{"fence":9007199254740993,"state":"reserved"}`, 201},
		{"reservation replay", "reserve_runtime_ops_prechange", "POST", "/reservations", runtimeTestReserve, runtimeTestReserveBody, `{"fence":9007199254740993,"state":"reserved"}`, 200},
		{"reservation mismatch", "reserve_runtime_ops_prechange", "POST", "/reservations", runtimeTestReserve, runtimeTestReserveBody, `{"error_code":"forbidden","details":"ops_prechange_assignment_mismatch"}`, 403},
		{"reservation source changed", "reserve_runtime_ops_prechange", "POST", "/reservations", runtimeTestReserve, runtimeTestReserveBody, `{"error_code":"conflict","details":"ops_prechange_source_changed"}`, 409},
		{"reservation permit expired", "reserve_runtime_ops_prechange", "POST", "/reservations", runtimeTestReserve, runtimeTestReserveBody, `{"error_code":"internal_error","details":"ops_prechange_assignment_expired"}`, 410},
	}
	for _, profile := range []string{ProfileCore, ProfileFull} {
		for _, tc := range tests {
			t.Run(profile+"/"+tc.name, func(t *testing.T) {
				upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != tc.method || r.URL.EscapedPath() != runtimeTestPath+tc.suffix {
						t.Errorf("upstream route = %s %s", r.Method, r.URL.EscapedPath())
					}
					if r.URL.RawQuery != "resource_owner_workspace_id="+runtimeTestOwner {
						t.Errorf("upstream query = %s", r.URL.RawQuery)
					}
					if profile == ProfileCore {
						if r.Header.Get("X-Agent-Key") != "synthetic-stdio" || r.Header.Get("Authorization") != "" {
							t.Error("request did not use the stdio agent session")
						}
					} else if r.Header.Get("Authorization") != "Bearer "+OAuthAccessTokenPrefix+"synthetic" || r.Header.Get("X-Agent-Key") != "" {
						t.Error("request did not use the per-connection session")
					}
					raw, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
					}
					if tc.wantRequest == "" {
						if len(raw) != 0 {
							t.Error("GET sent a body")
						}
					} else {
						assertRuntimeBindingJSON(t, string(raw), tc.wantRequest)
					}
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.response)
				}))
				defer upstream.Close()

				ctx := context.Background()
				config := ServerConfig{Profile: profile, RESTClient: NewRESTClient(upstream.URL, "synthetic-stdio")}
				if profile == ProfileFull {
					ctx = ContextWithRESTClient(ctx, NewRESTClient(upstream.URL, OAuthAccessTokenPrefix+"synthetic"))
				}
				server := NewServer(config)
				if _, ok := server.MCPServer().ListTools()[tc.tool]; !ok {
					t.Fatalf("%s is missing from %s tools/list", tc.tool, profile)
				}
				args := "{" + runtimeTestScope
				if tc.input != "" {
					args += "," + strings.TrimPrefix(strings.TrimSuffix(tc.input, "}"), "{")
				}
				res := callRuntimeBindingRPC(t, ctx, server, tc.tool, args+"}")
				if res.IsError != (tc.status >= 400) {
					t.Errorf("isError = %v for status %d", res.IsError, tc.status)
				}
				assertRuntimeBindingJSON(t, runtimeBindingToolText(t, res), fmt.Sprintf(`{"http_status":%d,"body":%s}`, tc.status, tc.response))
			})
		}
	}
}

func TestRuntimeBindingToolsRejectInvalidArguments(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("invalid arguments reached the upstream API")
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer upstream.Close()
	s := NewServer(ServerConfig{Profile: ProfileCore, RESTClient: NewRESTClient(upstream.URL, "synthetic-stdio")})

	tests := []struct{ name, tool, args, message string }{
		{"missing owner", "get_runtime_binding", `{"workspace_id":"` + runtimeTestWorkspace + `","binding_ref":"worker-b"}`, "resource_owner_workspace_id"},
		{"invalid workspace", "get_runtime_binding", `{` + strings.Replace(runtimeTestScope, runtimeTestWorkspace, "none", 1) + `}`, "workspace_id"},
		{"invalid binding", "get_runtime_binding", `{` + strings.Replace(runtimeTestScope, "review/worker-b", "..", 1) + `}`, "binding_ref"},
		{"path segment", "get_runtime_binding", `{` + strings.Replace(runtimeTestScope, "review/worker-b", "review/../../other", 1) + `}`, "binding_ref"},
		{"unknown parameter", "get_runtime_binding", `{` + runtimeTestScope + `,"path":"/agents/me"}`, "unexpected"},
		{"missing reviewer", "assign_runtime_ops_prechange", `{` + runtimeTestScope + `,"task_id":"10000000-0000-4000-8000-000000000003","profile_id":"preferred","request_id":"10000000-0000-4000-8000-000000000005"}`, "reviewer_id"},
		{"missing generation", "reserve_runtime_ops_prechange", `{` + runtimeTestScope + "," + strings.TrimPrefix(strings.Replace(runtimeTestReserve, `"checkout_generation":9007199254740993,`, "", 1), "{"), "checkout_generation"},
		{"fractional generation", "reserve_runtime_ops_prechange", `{` + runtimeTestScope + "," + strings.TrimPrefix(strings.Replace(runtimeTestReserve, "9007199254740993", "1.5", 1), "{"), "invalid"},
		{"ordinary reservation", "reserve_runtime_ops_prechange", `{` + runtimeTestScope + "," + strings.TrimPrefix(strings.TrimSuffix(runtimeTestReserve, "}"), "{") + `,"ops_prechange":false}`, "unexpected"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := callRuntimeBindingRPC(t, context.Background(), s, tc.tool, tc.args)
			if msg := runtimeBindingToolText(t, res); !res.IsError || !strings.Contains(msg, tc.message) {
				t.Errorf("expected tool error mentioning %q, got %q", tc.message, msg)
			}
		})
	}
}

func callRuntimeBindingRPC(t *testing.T, ctx context.Context, s *Server, tool, args string) *mcpsdk.CallToolResult {
	t.Helper()
	raw := json.RawMessage(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, tool, args))
	msg := s.MCPServer().HandleMessage(ctx, raw)
	resp, ok := msg.(mcpsdk.JSONRPCResponse)
	if !ok {
		t.Fatalf("expected MCP tool response, got %T: %v", msg, msg)
	}
	result, ok := resp.Result.(*mcpsdk.CallToolResult)
	if !ok {
		t.Fatalf("expected tool result, got %T", resp.Result)
	}
	return result
}

func runtimeBindingToolText(t *testing.T, res *mcpsdk.CallToolResult) string {
	t.Helper()
	if len(res.Content) != 1 {
		t.Fatalf("expected one content item, got %d", len(res.Content))
	}
	content, ok := res.Content[0].(mcpsdk.TextContent)
	if !ok {
		t.Fatalf("expected text content, got %T", res.Content[0])
	}
	return content.Text
}

func assertRuntimeBindingJSON(t *testing.T, got, want string) {
	t.Helper()
	canonical := func(raw string) string {
		t.Helper()
		var value any
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.UseNumber()
		if err := decoder.Decode(&value); err != nil {
			t.Errorf("invalid JSON: %v", err)
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Error(err)
		}
		return string(encoded)
	}
	if g, w := canonical(got), canonical(want); g != w {
		t.Errorf("JSON = %s, want %s", g, w)
	}
}
