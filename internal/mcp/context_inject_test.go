package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

func buildRememberRequest(args map[string]any) mcpsdk.CallToolRequest {
	req := mcpsdk.CallToolRequest{}
	req.Params.Arguments = args
	return req
}

func buildSetProjectKnowledgeRequest(args map[string]any) mcpsdk.CallToolRequest {
	req := mcpsdk.CallToolRequest{}
	req.Params.Arguments = args
	return req
}

func setupContextInjectServer(t *testing.T) (*Server, *httptest.Server, chan map[string]any) {
	t.Helper()
	received := make(chan map[string]any, 4)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		received <- body
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/memories":
			_ = json.NewEncoder(w).Encode(map[string]any{"id": uuid.New().String()})
		case r.Method == http.MethodPost:
			// set_project_knowledge: POST /api/v1/projects/:id/knowledge
			_ = json.NewEncoder(w).Encode(map[string]any{"key": "test"})
		default:
			http.NotFound(w, r)
		}
	}))

	server := &Server{
		restClient: NewRESTClient(srv.URL, "test-key"),
		tracker:    NewSessionTracker(),
	}

	return server, srv, received
}

// writeRunnerStateFile writes a side-channel file to a temp dir and sets MESH_RUNNER_STATE_FILE.
func writeRunnerStateFile(t *testing.T, taskID, threadID string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "current.json")
	data, _ := json.Marshal(map[string]string{
		"task_id":   taskID,
		"thread_id": threadID,
	})
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("writeRunnerStateFile: %v", err)
	}
	t.Setenv(runnerStateFileEnv, path)
	return path
}

func agentCtx(agentID uuid.UUID) context.Context {
	return ContextWithSession(context.Background(), &AgentSession{
		AgentID:     agentID,
		WorkspaceID: uuid.New(),
	})
}

// TestRemember_AutoPopulatesFromRunnerStateFile verifies that source_task_id and thread_id
// are injected from MESH_RUNNER_STATE_FILE when the caller omits them.
func TestRemember_AutoPopulatesFromRunnerStateFile(t *testing.T) {
	server, srv, received := setupContextInjectServer(t)
	defer srv.Close()

	taskID := uuid.New().String()
	threadID := uuid.New().String()
	writeRunnerStateFile(t, taskID, threadID)

	ctx := agentCtx(uuid.New())
	req := buildRememberRequest(map[string]any{
		"key":     "test-key",
		"content": "test content",
	})
	if _, err := server.handleRemember(ctx, req); err != nil {
		t.Fatalf("handleRemember: %v", err)
	}

	body := <-received
	if got, ok := body["source_task_id"].(string); !ok || got != taskID {
		t.Errorf("source_task_id: want %q, got %q", taskID, body["source_task_id"])
	}
	if got, ok := body["thread_id"].(string); !ok || got != threadID {
		t.Errorf("thread_id: want %q, got %q", threadID, body["thread_id"])
	}
}

// TestRemember_ExplicitValueWins verifies that an explicitly-provided source_task_id
// and thread_id override the runner state file content.
func TestRemember_ExplicitValueWins(t *testing.T) {
	server, srv, received := setupContextInjectServer(t)
	defer srv.Close()

	writeRunnerStateFile(t, uuid.New().String(), uuid.New().String())

	explicitTaskID := uuid.New().String()
	explicitThreadID := uuid.New().String()

	ctx := agentCtx(uuid.New())
	req := buildRememberRequest(map[string]any{
		"key":            "test-key",
		"content":        "test content",
		"source_task_id": explicitTaskID,
		"thread_id":      explicitThreadID,
	})
	if _, err := server.handleRemember(ctx, req); err != nil {
		t.Fatalf("handleRemember: %v", err)
	}

	body := <-received
	if got := body["source_task_id"].(string); got != explicitTaskID {
		t.Errorf("source_task_id: want %q, got %q", explicitTaskID, got)
	}
	if got := body["thread_id"].(string); got != explicitThreadID {
		t.Errorf("thread_id: want %q, got %q", explicitThreadID, got)
	}
}

// TestRemember_AttachContextFalse verifies that attach_context=false suppresses auto-inject.
func TestRemember_AttachContextFalse(t *testing.T) {
	server, srv, received := setupContextInjectServer(t)
	defer srv.Close()

	writeRunnerStateFile(t, uuid.New().String(), uuid.New().String())

	ctx := agentCtx(uuid.New())
	req := buildRememberRequest(map[string]any{
		"key":            "test-key",
		"content":        "test content",
		"attach_context": false,
	})
	if _, err := server.handleRemember(ctx, req); err != nil {
		t.Fatalf("handleRemember: %v", err)
	}

	body := <-received
	if _, present := body["source_task_id"]; present {
		t.Errorf("source_task_id should be absent when attach_context=false, got %q", body["source_task_id"])
	}
	if _, present := body["thread_id"]; present {
		t.Errorf("thread_id should be absent when attach_context=false, got %q", body["thread_id"])
	}
}

// TestSetProjectKnowledge_AutoPopulatesFromRunnerStateFile verifies that source_task_id
// and thread_id are injected into set_project_knowledge calls from the side-channel.
func TestSetProjectKnowledge_AutoPopulatesFromRunnerStateFile(t *testing.T) {
	server, srv, received := setupContextInjectServer(t)
	defer srv.Close()

	taskID := uuid.New().String()
	threadID := uuid.New().String()
	writeRunnerStateFile(t, taskID, threadID)

	projectID := uuid.New().String()
	ctx := agentCtx(uuid.New())
	req := buildSetProjectKnowledgeRequest(map[string]any{
		"project_id": projectID,
		"key":        "test-fact",
		"value":      "test value",
	})
	if _, err := server.handleSetProjectKnowledge(ctx, req); err != nil {
		t.Fatalf("handleSetProjectKnowledge: %v", err)
	}

	body := <-received
	if got, ok := body["source_task_id"].(string); !ok || got != taskID {
		t.Errorf("source_task_id: want %q, got %q", taskID, body["source_task_id"])
	}
	if got, ok := body["thread_id"].(string); !ok || got != threadID {
		t.Errorf("thread_id: want %q, got %q", threadID, body["thread_id"])
	}
}

// TestRemember_ProjectIDAutoPopulate_APPLIESForProjectScope is the positive
// control for the F3 fix: the auto-populate must still fire for the
// (default) scope=="project" case it was built for.
func TestRemember_ProjectIDAutoPopulate_APPLIESForProjectScope(t *testing.T) {
	server, srv, received := setupContextInjectServer(t)
	defer srv.Close()

	agentID := uuid.New()
	storedProjectID := uuid.New().String()
	server.activeProjects.Store(agentID, storedProjectID)

	ctx := agentCtx(agentID)
	req := buildRememberRequest(map[string]any{
		"key":     "test-key",
		"content": "test content",
		"scope":   "project",
	})
	if _, err := server.handleRemember(ctx, req); err != nil {
		t.Fatalf("handleRemember: %v", err)
	}

	body := <-received
	if got, ok := body["project_id"].(string); !ok || got != storedProjectID {
		t.Errorf("project_id: want %q (auto-populated), got %q", storedProjectID, body["project_id"])
	}
}

// TestRemember_ProjectIDAutoPopulate_NotForWorkspaceScope is the F3
// regression test: a workspace-scope remember() must NOT get a project_id
// stamped from the checked-out task, even though one is tracked for the
// agent. Before the fix this silently partitioned a workspace-wide fact by
// project, which is exactly the drift a one-off collapse had to clean up
// (582 rows) and which started regressing again within 2h of that cleanup
// because only the server-side twin of this auto-stamp (memory_service.go:488)
// had been scope-gated.
func TestRemember_ProjectIDAutoPopulate_NotForWorkspaceScope(t *testing.T) {
	server, srv, received := setupContextInjectServer(t)
	defer srv.Close()

	agentID := uuid.New()
	server.activeProjects.Store(agentID, uuid.New().String())

	ctx := agentCtx(agentID)
	req := buildRememberRequest(map[string]any{
		"key":     "test-key",
		"content": "test content",
		"scope":   "workspace",
	})
	if _, err := server.handleRemember(ctx, req); err != nil {
		t.Fatalf("handleRemember: %v", err)
	}

	body := <-received
	if got, present := body["project_id"]; present {
		t.Errorf("project_id must be absent on a workspace-scope remember(), got %q", got)
	}
}

// TestRemember_FallbackToSyncMap verifies that when MESH_RUNNER_STATE_FILE is absent,
// source_task_id is populated from the activeTaskIDs sync.Map (checkout-tracking).
func TestRemember_FallbackToSyncMap(t *testing.T) {
	server, srv, received := setupContextInjectServer(t)
	defer srv.Close()

	t.Setenv(runnerStateFileEnv, "") // ensure no file

	agentID := uuid.New()
	storedTaskID := uuid.New().String()
	server.activeTaskIDs.Store(agentID, storedTaskID)

	ctx := agentCtx(agentID)
	req := buildRememberRequest(map[string]any{
		"key":     "test-key",
		"content": "test content",
	})
	if _, err := server.handleRemember(ctx, req); err != nil {
		t.Fatalf("handleRemember: %v", err)
	}

	body := <-received
	if got, ok := body["source_task_id"].(string); !ok || got != storedTaskID {
		t.Errorf("source_task_id fallback: want %q, got %q", storedTaskID, body["source_task_id"])
	}
}

func TestRemember_WhitespaceStateFileFallsBackToSyncMap(t *testing.T) {
	server, srv, received := setupContextInjectServer(t)
	defer srv.Close()

	writeRunnerStateFile(t, "   ", "\t\n ")

	agentID := uuid.New()
	storedTaskID := uuid.New().String()
	server.activeTaskIDs.Store(agentID, storedTaskID)

	ctx := agentCtx(agentID)
	req := buildRememberRequest(map[string]any{
		"key":     "test-key",
		"content": "test content",
	})
	if _, err := server.handleRemember(ctx, req); err != nil {
		t.Fatalf("handleRemember: %v", err)
	}

	body := <-received
	if got, ok := body["source_task_id"].(string); !ok || got != storedTaskID {
		t.Errorf("source_task_id: want fallback %q, got %v", storedTaskID, body["source_task_id"])
	}
	if _, present := body["thread_id"]; present {
		t.Errorf("thread_id must be absent when state file value is whitespace, got %q", body["thread_id"])
	}
}

func TestRemember_RejectsNonRegularStateFile(t *testing.T) {
	dir := t.TempDir()
	realPath := filepath.Join(dir, "real.json")
	data, _ := json.Marshal(map[string]string{
		"task_id":   uuid.New().String(),
		"thread_id": uuid.New().String(),
	})
	if err := os.WriteFile(realPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, "link.json")
	if err := os.Symlink(realPath, linkPath); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		setup func(t *testing.T) string
	}{
		{"symlink", func(t *testing.T) string { return linkPath }},
		{"directory", func(t *testing.T) string { return dir }},
		{"fifo", func(t *testing.T) string { return makeTestFIFO(t, dir) }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.setup(t)
			server, srv, received := setupContextInjectServer(t)
			defer srv.Close()

			t.Setenv(runnerStateFileEnv, path)
			ctx := agentCtx(uuid.New())
			req := buildRememberRequest(map[string]any{
				"key":     "test-key",
				"content": "test content",
			})
			if _, err := server.handleRemember(ctx, req); err != nil {
				t.Fatalf("handleRemember: %v", err)
			}

			body := <-received
			if _, present := body["source_task_id"]; present {
				t.Errorf("%s state file must not inject source_task_id, got %v", tc.name, body["source_task_id"])
			}
			if _, present := body["thread_id"]; present {
				t.Errorf("%s state file must not inject thread_id, got %v", tc.name, body["thread_id"])
			}
		})
	}
}

func TestOpenRegularNoFollow(t *testing.T) {
	dir := t.TempDir()
	regularPath := filepath.Join(dir, "regular.json")
	if err := os.WriteFile(regularPath, []byte(`{"task_id":"ok"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := openRegularNoFollow(regularPath, maxRunnerStateBytes)
	if err != nil {
		t.Fatalf("valid regular file rejected: %v", err)
	}
	_ = f.Close()

	t.Run("static_fifo_nonblocking", func(t *testing.T) {
		fifoPath := makeTestFIFO(t, dir)
		done := make(chan error, 1)
		go func() {
			opened, openErr := openRegularNoFollow(fifoPath, maxRunnerStateBytes)
			if opened != nil {
				_ = opened.Close()
			}
			done <- openErr
		}()
		select {
		case openErr := <-done:
			if openErr == nil {
				t.Fatal("openRegularNoFollow(fifo) succeeded, want error")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("openRegularNoFollow(fifo) blocked on static FIFO")
		}
	})
}

func TestRemember_RejectsOversizedStateFile(t *testing.T) {
	server, srv, received := setupContextInjectServer(t)
	defer srv.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "oversized.json")
	padding := strings.Repeat("x", int(maxRunnerStateBytes)+1024)
	payload, _ := json.Marshal(map[string]string{
		"task_id":   uuid.New().String(),
		"thread_id": uuid.New().String(),
		"pad":       padding,
	})
	if err := os.WriteFile(path, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(runnerStateFileEnv, path)

	ctx := agentCtx(uuid.New())
	req := buildRememberRequest(map[string]any{
		"key":     "test-key",
		"content": "test content",
	})
	if _, err := server.handleRemember(ctx, req); err != nil {
		t.Fatalf("handleRemember: %v", err)
	}

	body := <-received
	if _, present := body["source_task_id"]; present {
		t.Errorf("oversized state file must not inject source_task_id, got %v", body["source_task_id"])
	}
	if _, present := body["thread_id"]; present {
		t.Errorf("oversized state file must not inject thread_id, got %v", body["thread_id"])
	}
}
