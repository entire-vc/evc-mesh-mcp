package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestListTasksTool_ExposesListRevisionParam pins the schema half of the fix:
// list_tasks' input schema previously had no list_revision field at all, so an
// agent could not pass one back even though the REST API (entire-vc/evc-mesh
// #710, ADR-0004) already validates it and the tool could already read one back
// on a response (pass-through on read was never broken — only the write side
// was unreachable).
func TestListTasksTool_ExposesListRevisionParam(t *testing.T) {
	server := NewServer(ServerConfig{})

	tool, ok := server.MCPServer().ListTools()["list_tasks"]
	if !ok {
		t.Fatal("list_tasks tool is not registered")
	}
	props := tool.Tool.InputSchema.Properties

	raw, present := props["list_revision"]
	if !present {
		t.Fatal("list_tasks must accept list_revision, otherwise no agent can send it back on a follow-up page")
	}
	spec, _ := raw.(map[string]any)
	desc, _ := spec["description"].(string)
	if strings.TrimSpace(desc) == "" {
		t.Error("list_revision needs a description: an undocumented parameter is one nobody passes")
	}

	for _, req := range tool.Tool.InputSchema.Required {
		if req == "list_revision" {
			t.Error("list_revision must stay optional — a fresh walk (page 1) has no prior revision to send")
		}
	}
}

func TestListTasksTool_SnapshotCursorRoundTrip(t *testing.T) {
	projectID := uuid.NewString()
	cursor := uuid.NewString() + ":1"
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("cursor") == "" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{{"id": "first"}}, "next_cursor": cursor, "has_more": true,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{{"id": "second"}}, "has_more": false,
		})
	}))
	defer srv.Close()
	s := &Server{restClient: NewRESTClient(srv.URL, "test-key"), tracker: NewSessionTracker()}
	first, err := s.handleListTasks(context.Background(), requestWith(map[string]any{
		"project_id": projectID, "limit": 1, "full": true,
	}))
	if err != nil || first.IsError {
		t.Fatalf("first page failed: %v, %v", err, first)
	}
	var page map[string]any
	if err := json.Unmarshal([]byte(resultText(t, first)), &page); err != nil {
		t.Fatal(err)
	}
	if page["next_cursor"] != cursor {
		t.Fatalf("cursor lost from response: %v", page)
	}
	second, err := s.handleListTasks(context.Background(), requestWith(map[string]any{
		"project_id": projectID, "limit": 1, "full": true, "cursor": page["next_cursor"], "list_revision": 7,
	}))
	if err != nil || second.IsError {
		t.Fatalf("continuation failed: %v, %v", err, second)
	}
	if len(queries) != 2 || queries[0] != "page_size=1&snapshot=true" || !strings.Contains(queries[1], "cursor=") || strings.Contains(queries[1], "list_revision") {
		t.Fatalf("snapshot query contract: %v", queries)
	}
	if !strings.Contains(resultText(t, second), "second") {
		t.Fatal("continuation payload missing")
	}
}

// TestListTasksTool_RevisionRoundTrip exercises the full round trip through the
// actual MCP tool handler (handleListTasks), not just the REST client in
// isolation: a first list_tasks call, extracting list_revision from its
// response, reusing it on a second call against matching server state
// (succeeds), and then a case where the server state has since moved on — the
// tool call must surface the REST API's 410 list_revision_stale as an MCP
// error result, not a silent 200.
func TestListTasksTool_RevisionRoundTrip(t *testing.T) {
	projectID := uuid.New().String()
	const currentRevision = int64(7)

	var gotFirstCallQuery, gotSecondCallQuery string
	sawStaleRequest := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/projects/"+projectID+"/tasks" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")

		listRevision := r.URL.Query().Get("list_revision")
		switch listRevision {
		case "":
			// Page 1 of a fresh walk: no revision sent, server stamps the
			// response with the project's current counter.
			gotFirstCallQuery = r.URL.RawQuery
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items":         []map[string]any{{"id": "task-1", "title": "first page"}},
				"total_count":   2,
				"list_revision": currentRevision,
			})
		case "7":
			// Follow-up page of the same walk, revision still matches —
			// server serves it normally (200), echoing the same revision.
			gotSecondCallQuery = r.URL.RawQuery
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items":         []map[string]any{{"id": "task-2", "title": "second page"}},
				"total_count":   2,
				"list_revision": currentRevision,
			})
		default:
			// Any other value: the caller's cursor no longer matches the
			// project's current task_list_revision — mirrors the real
			// server's HTTP 410 body shape (entire-vc/evc-mesh#710).
			sawStaleRequest = true
			w.WriteHeader(http.StatusGone)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": "list_revision_stale",
				"message": "task_list_revision changed since this cursor was issued " +
					"(had 3, now 7); retry from page=1 without list_revision",
				"requested_revision": 3,
				"current_revision":   currentRevision,
			})
		}
	}))
	defer srv.Close()

	server := &Server{restClient: NewRESTClient(srv.URL, "test-key"), tracker: NewSessionTracker()}
	ctx := context.Background()

	// --- Call 1: fresh walk, no list_revision sent. ---
	firstResult, err := server.handleListTasks(ctx, requestWith(map[string]any{
		"project_id": projectID,
	}))
	if err != nil {
		t.Fatalf("call 1 (fresh walk): transport error: %v", err)
	}
	if firstResult.IsError {
		t.Fatalf("call 1 (fresh walk): unexpected error result: %s", resultText(t, firstResult))
	}
	if gotFirstCallQuery != "page_size=20&snapshot=true" {
		t.Fatalf("call 1: expected no list_revision on the fresh-walk request, got query %q", gotFirstCallQuery)
	}

	var firstPage struct {
		ListRevision int64 `json:"list_revision"`
	}
	if err := json.Unmarshal([]byte(resultText(t, firstResult)), &firstPage); err != nil {
		t.Fatalf("call 1: could not decode response JSON: %v", err)
	}
	if firstPage.ListRevision != currentRevision {
		t.Fatalf("call 1: response list_revision = %d, want %d (pass-through on read must still work)",
			firstPage.ListRevision, currentRevision)
	}

	// --- Call 2: follow-up page, echoing back the revision from call 1. This is
	// the actual gap under test — before this fix there was no schema field to
	// carry firstPage.ListRevision back out to the tool caller. ---
	secondResult, err := server.handleListTasks(ctx, requestWith(map[string]any{
		"project_id":    projectID,
		"list_revision": firstPage.ListRevision,
	}))
	if err != nil {
		t.Fatalf("call 2 (matching revision): transport error: %v", err)
	}
	if secondResult.IsError {
		t.Fatalf("call 2 (matching revision): unexpected error result: %s", resultText(t, secondResult))
	}
	if gotSecondCallQuery == "" || !strings.Contains(gotSecondCallQuery, "list_revision=7") {
		t.Fatalf("call 2: expected list_revision=7 threaded through to the REST query, got %q", gotSecondCallQuery)
	}

	// --- Call 3: stale revision — the project moved on since call 1's snapshot.
	// The tool must surface the 410 as an MCP error result, not a silent 200. ---
	staleResult, err := server.handleListTasks(ctx, requestWith(map[string]any{
		"project_id":    projectID,
		"list_revision": 3,
	}))
	if err != nil {
		t.Fatalf("call 3 (stale revision): transport error: %v", err)
	}
	if !sawStaleRequest {
		t.Fatal("call 3: server never saw a request with the stale list_revision — param wasn't sent")
	}
	if !staleResult.IsError {
		t.Fatalf("call 3 (stale revision): expected an MCP error result (410 must not be swallowed as success), got: %s",
			resultText(t, staleResult))
	}
	msg := resultText(t, staleResult)
	for _, want := range []string{"list_revision", "retry from page=1 without list_revision"} {
		if !strings.Contains(msg, want) {
			t.Errorf("call 3: error message = %q, expected it to mention %q — the 410's message body "+
				"must reach the caller, not be replaced with a generic failure", msg, want)
		}
	}
}

func TestListTasksTool_ExposesSnapshotCursor(t *testing.T) {
	tool := coreTool(t, "list_tasks")
	if _, ok := tool.InputSchema.Properties["cursor"]; !ok {
		t.Fatal("list_tasks must accept next_cursor from a snapshot page")
	}
}

func TestHandOff_SchemaRequiresWhy(t *testing.T) {
	tool := coreTool(t, "hand_off")
	if !isRequired(tool, "why") {
		t.Fatal("hand_off.why must be required")
	}
}

// A compact page can cut inside an API page. Its continuation must point at
// the first omitted snapshot row, including on the last server-side page.
func TestListTasksSnapshot_CompactCutKeepsEveryRowReachable(t *testing.T) {
	items := []any{}
	for i := 0; i < 20; i++ {
		items = append(items, map[string]any{"id": i, "title": strings.Repeat("x", 250)})
	}
	page := map[string]any{"items": items, "snapshot_cursor": "snapshot-id:20", "has_more": false}
	capListTasksPage(page, 20, 2, "")
	kept := len(page["items"].([]any))
	if kept >= 20 || kept < 1 {
		t.Fatalf("expected partial compact page, got %d", kept)
	}
	want := "snapshot-id:" + fmt.Sprint(20+kept)
	if page["next_cursor"] != want {
		t.Fatalf("next_cursor=%v, want %s", page["next_cursor"], want)
	}
	if page["has_more"] != true {
		t.Fatal("omitted rows require has_more even on the final API page")
	}
	next, ok := page["next"].(map[string]any)
	if !ok || next["cursor"] != want {
		t.Fatalf("next=%v, want a snapshot cursor", page["next"])
	}
}

// Exercise the transport and compact view together, following only the public
// next_cursor until every original row has been returned exactly once.
func TestListTasksSnapshot_CompactWalkContract(t *testing.T) {
	for _, tc := range []struct {
		name     string
		count    int
		metadata bool
	}{
		{"multiple_pages", 40, true},
		{"request_and_next_cursor_without_metadata", 40, false},
		{"first_page_is_last", 12, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id := uuid.NewString()
			items := make([]map[string]any, tc.count)
			for i := range items {
				items[i] = map[string]any{"id": fmt.Sprint(i), "title": strings.Repeat("x", 250)}
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				offset := 0
				if cursor := r.URL.Query().Get("cursor"); cursor != "" {
					parts := strings.Split(cursor, ":")
					if len(parts) != 2 || parts[0] != id {
						http.Error(w, "wrong snapshot", http.StatusBadRequest)
						return
					}
					var err error
					offset, err = strconv.Atoi(parts[1])
					if err != nil || offset < 0 || offset >= len(items) {
						http.Error(w, "invalid offset", http.StatusBadRequest)
						return
					}
				} else if r.URL.Query().Get("snapshot") != "true" {
					http.Error(w, "snapshot required", http.StatusBadRequest)
					return
				}
				if r.URL.Query().Get("page_size") != "20" {
					http.Error(w, "page size changed", http.StatusBadRequest)
					return
				}
				end := min(offset+20, len(items))
				page := map[string]any{"items": items[offset:end], "total_count": len(items), "has_more": end < len(items)}
				if tc.metadata {
					page["snapshot_cursor"] = fmt.Sprintf("%s:%d", id, offset)
				}
				if end < len(items) {
					page["next_cursor"] = fmt.Sprintf("%s:%d", id, end)
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(page)
			}))
			defer srv.Close()
			s := &Server{restClient: NewRESTClient(srv.URL, "test-key"), tracker: NewSessionTracker()}
			cursor := ""
			got := []string{}
			finished := false
			for call := 0; call <= tc.count; call++ {
				result, err := s.handleListTasks(context.Background(), requestWith(map[string]any{
					"project_id": uuid.Nil.String(), "limit": 20, "cursor": cursor,
				}))
				if err != nil || result.IsError {
					t.Fatalf("call %d: %v, %v", call, err, result)
				}
				var page struct {
					Items      []struct{ ID string } `json:"items"`
					NextCursor string                `json:"next_cursor"`
				}
				if err := json.Unmarshal([]byte(resultText(t, result)), &page); err != nil {
					t.Fatal(err)
				}
				for _, item := range page.Items {
					got = append(got, item.ID)
				}
				cursor = page.NextCursor
				if cursor == "" {
					finished = true
					break
				}
			}
			if !finished || len(got) != tc.count {
				t.Fatalf("walk finished=%v returned %d/%d rows: %v", finished, len(got), tc.count, got)
			}
			for i, row := range got {
				if row != fmt.Sprint(i) {
					t.Fatalf("row %d=%s; duplicate, omission or reordering", i, row)
				}
			}
		})
	}
}
