package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	mcpserver "github.com/entire-vc/evc-mesh-mcp/internal/mcp"
	sdkserver "github.com/mark3labs/mcp-go/server"
)

// fakeMeshAPI accepts exactly one agent key on /api/v1/agents/me.
func fakeMeshAPI(t *testing.T, goodKey string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/agents/me" || r.Header.Get("X-Agent-Key") != goodKey {
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":           "11111111-1111-1111-1111-111111111111",
			"workspace_id": "22222222-2222-2222-2222-222222222222",
			"name":         "probe",
			"agent_type":   "agent",
		})
	}))
}

func postRPC(t *testing.T, url, key, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if key != "" {
		req.Header.Set("X-Agent-Key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// The streamable endpoints must enforce the same agent-key auth as /sse and
// serve each profile's own tool set.
func TestStreamableHTTP_AuthAndProfiles(t *testing.T) {
	const key = "agk_good"
	api := fakeMeshAPI(t, key)
	defer api.Close()

	cache := &agentSessionCache{apiURL: api.URL}
	rc := mcpserver.NewRESTClient(api.URL, "")
	full := mcpserver.NewServer(mcpserver.ServerConfig{RESTClient: rc, Profile: mcpserver.ProfileFull})
	core := mcpserver.NewServer(mcpserver.ServerConfig{RESTClient: rc, Profile: mcpserver.ProfileCore})
	ctxFn := func(ctx context.Context, r *http.Request) context.Context {
		s, err := cache.GetOrAuthenticate(ctx, extractAgentKeyFromRequest(r))
		if err != nil {
			return ctx
		}
		return mcpserver.ContextWithSession(ctx, s)
	}
	opts := []sdkserver.StreamableHTTPOption{sdkserver.WithStateLess(true), sdkserver.WithHTTPContextFunc(ctxFn)}
	mux := http.NewServeMux()
	mux.Handle(streamablePath, requireAgentKey(cache, nil, "t", sdkserver.NewStreamableHTTPServer(full.MCPServer(), opts...)))
	mux.Handle(coreBasePath, requireAgentKey(cache, nil, "t", sdkserver.NewStreamableHTTPServer(core.MCPServer(), opts...)))
	ts := httptest.NewServer(mux)
	defer ts.Close()

	initMsg := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`
	if code, _ := postRPC(t, ts.URL+streamablePath, "", initMsg); code != http.StatusUnauthorized {
		t.Errorf("no key: got %d, want 401", code)
	}
	if code, _ := postRPC(t, ts.URL+streamablePath, "agk_bad", initMsg); code != http.StatusForbidden {
		t.Errorf("bad key: got %d, want 403", code)
	}
	if code, _ := postRPC(t, ts.URL+streamablePath+"?agent_key="+key, "", initMsg); code != http.StatusBadRequest {
		t.Errorf("key in query string: got %d, want 400", code)
	}
	code, body := postRPC(t, ts.URL+streamablePath, key, initMsg)
	if code != http.StatusOK || !strings.Contains(body, `"serverInfo"`) {
		t.Fatalf("good key initialize: %d %s", code, body)
	}

	count := func(path string) int {
		code, body := postRPC(t, ts.URL+path, key, `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
		if code != http.StatusOK {
			t.Fatalf("tools/list %s: %d %s", path, code, body)
		}
		return strings.Count(body, `"inputSchema"`)
	}
	nFull, nCore := count(streamablePath), count(coreBasePath)
	if nCore == 0 || nCore >= nFull {
		t.Errorf("core=%d full=%d tools; core must be non-empty and strictly smaller", nCore, nFull)
	}
}

func TestStreamableHTTPGetTaskDelta(t *testing.T) {
	const taskID = "33333333-3333-3333-3333-333333333333"
	const initMsg = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`
	for _, path := range []string{streamablePath, coreBasePath} {
		t.Run(path, func(t *testing.T) {
			var changed atomic.Bool
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				key := r.Header.Get("X-Agent-Key")
				if key == "" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				switch r.URL.Path {
				case "/api/v1/agents/me":
					agent, workspace := "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
					switch key {
					case "agk_a", "agk_a_rotated":
					case "agk_b":
						agent = "44444444-4444-4444-4444-444444444444"
					case "agk_other_workspace":
						workspace = "55555555-5555-5555-5555-555555555555"
					default:
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"id": agent, "workspace_id": workspace, "name": key, "agent_type": "agent"})
				case "/api/v1/tasks/" + taskID:
					title := "initial"
					if changed.Load() {
						title = "updated"
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"id": taskID, "title": title, "description": "task body", "status": "in_progress", "updated_at": "2026-01-01T00:00:00Z"})
				case "/api/v1/tasks/" + taskID + "/comments":
					_, _ = io.WriteString(w, `{"items":[{"id":"comment-1","body":"comment body","created_at":"2026-01-01T00:00:00Z"}],"total_count":1}`)
				default:
					http.NotFound(w, r)
				}
			}))
			defer api.Close()

			cfg, _, _ := newTestSSEConfig(t, api.URL, "", "")
			mux, _, closeSSE := buildSSEMuxes(cfg)
			defer closeSSE()

			request := func(handler http.Handler, method, key, session, body string) *httptest.ResponseRecorder {
				t.Helper()
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Accept", "application/json, text/event-stream")
				r.Header.Set("X-Agent-Key", key)
				if session != "" {
					r.Header.Set("Mcp-Session-Id", session)
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				if w.Code != http.StatusOK {
					t.Fatalf("%s: HTTP %d: %s", method, w.Code, w.Body)
				}
				return w
			}

			read := func(handler http.Handler, key, session, options string, modern bool) (map[string]any, map[string]any) {
				t.Helper()
				meta := ""
				if modern {
					meta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}},`
				}
				body := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{` + meta + `"name":"get_task","arguments":{"task_id":"` + taskID + `","include_comments":true` + options + `}}}`
				w := request(handler, http.MethodPost, key, session, body)
				var rpc struct {
					Result struct {
						IsError bool
						Content []struct{ Text string }
					}
				}
				if err := json.Unmarshal(w.Body.Bytes(), &rpc); err != nil || rpc.Result.IsError || len(rpc.Result.Content) != 1 {
					t.Fatalf("get_task: %s (decode: %v)", w.Body, err)
				}
				var result map[string]any
				if err := json.Unmarshal([]byte(rpc.Result.Content[0].Text), &result); err != nil {
					t.Fatal(err)
				}
				task, ok := result["task"].(map[string]any)
				if !ok {
					t.Fatalf("missing task: %v", result)
				}
				return result, task
			}

			checkFull := func(handler http.Handler, key, session, options string) {
				t.Helper()
				result, task := read(handler, key, session, options, false)
				comments, _ := result["comments"].([]any)
				if task["description"] != "task body" || len(comments) != 1 || result["task_changed"] != nil || result["comments_already_shown"] != nil {
					t.Fatalf("expected full read: %v", result)
				}
			}

			w := request(mux, http.MethodPost, "agk_a", "", initMsg)
			session := w.Header().Get("Mcp-Session-Id")
			if session == "" || !strings.Contains(w.Body.String(), "serverInfo") {
				t.Fatalf("initialize must issue a session ID: %s", w.Body)
			}
			checkFull(mux, "agk_a", session, "")
			result, task := read(mux, "agk_a_rotated", session, "", false)
			if result["task_changed"] != false || result["comments_already_shown"] != float64(1) || task["description"] != nil {
				t.Fatalf("expected unchanged delta: %v", result)
			}

			otherSession := request(mux, http.MethodPost, "agk_a", "", initMsg).Header().Get("Mcp-Session-Id")
			if otherSession == "" || otherSession == session {
				t.Fatalf("new handshake must issue a distinct session ID: %q", otherSession)
			}
			checkFull(mux, "agk_a", otherSession, "")

			modern := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r.Header.Set("Mcp-Protocol-Version", "2026-07-28")
				r.Header.Set("Mcp-Method", "tools/call")
				r.Header.Set("Mcp-Name", "get_task")
				mux.ServeHTTP(w, r)
			})
			result, task = read(modern, "agk_a", session, "", true)
			if task["description"] != "task body" || result["task_changed"] != nil || result["comments_already_shown"] != nil {
				t.Fatalf("modern protocol must ignore legacy session ID: %v", result)
			}

			checkFull(mux, "agk_b", session, "")
			checkFull(mux, "agk_other_workspace", session, "")
			checkFull(mux, "agk_a", session, `,"full":true`)
			checkFull(mux, "agk_a", "", "")
			checkFull(mux, "agk_a", "", "")

			result, _ = read(mux, "agk_a", session, `,"since":"2025-12-01T00:00:00Z"`, false)
			if result["task_changed"] != true || result["comments_already_shown"] != nil {
				t.Fatalf("expected explicit since response: %v", result)
			}

			changed.Store(true)
			result, task = read(mux, "agk_a", session, "", false)
			if result["task_changed"] != true || result["description_unchanged"] != true || task["title"] != "updated" || task["description"] != nil {
				t.Fatalf("expected changed task delta: %v", result)
			}

			restarted, _, closeRestarted := buildSSEMuxes(cfg)
			defer closeRestarted()
			checkFull(restarted, "agk_a", session, "")

			request(mux, http.MethodDelete, "agk_b", session, "")
			result, _ = read(mux, "agk_a", session, "", false)
			if result["task_changed"] != false {
				t.Fatalf("agent B terminated agent A's cache: %v", result)
			}
			request(mux, http.MethodDelete, "agk_a", session, "")
			checkFull(mux, "agk_a", session, "")
		})
	}
}
