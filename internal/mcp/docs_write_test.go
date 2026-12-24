package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

// docStore is a fake Mesh API that implements the document write contract the
// real server implements: a monotonic version, a conditional write that refuses
// with 409 and does NOT write, and an append that retries through a conflict
// instead of failing.
//
// It is a model of the server, so a test against it proves the CLIENT's half
// only. The server's half is proved separately against the live API — see the
// task thread. Written out rather than stubbed because the behaviours that
// matter here are exactly the ones a stub would paper over.
type docStore struct {
	mu      sync.Mutex
	body    string
	title   string
	slug    string
	parent  any
	version int
	docID   string
	server  *httptest.Server

	// forcedConflict, when set, makes every PATCH return this 409 body instead
	// of writing — a way to simulate a conflict class the version-mismatch
	// check below cannot produce (external_source_conflict,
	// external_source_write_landed), which the real API returns for reasons
	// unrelated to base_version.
	forcedConflict map[string]any

	// lastPatch is the last PATCH payload, for tests that assert on what the
	// tool forwarded rather than on what the fake did with it.
	lastPatch map[string]any
}

func newDocStore(t *testing.T, body string) *docStore {
	t.Helper()
	st := &docStore{body: body, title: "Doc", slug: "doc", version: 1, docID: uuid.New().String()}

	st.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.Method == http.MethodPost {
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			st.mu.Lock()
			defer st.mu.Unlock()
			st.title, _ = req["title"].(string)
			st.body, _ = req["body"].(string)
			st.parent = req["parent_id"]
			st.version = 1
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(st.snapshot())
			return
		}

		if r.Method == http.MethodPatch {
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			st.mu.Lock()
			defer st.mu.Unlock()
			st.lastPatch = req

			if st.forcedConflict != nil {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(st.forcedConflict)
				return
			}

			appendText, isAppend := req["append_body"].(string)
			base, hasBase := req["base_version"].(float64)

			if hasBase && int(base) != st.version {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code":            "document_version_conflict",
					"current_version": st.version,
					"message":         "Document was modified since you read it",
				})
				return
			}

			switch {
			case isAppend:
				st.body += appendText
			default:
				if b, ok := req["body"].(string); ok {
					st.body = b
				}
			}
			if t, ok := req["title"].(string); ok {
				st.title = t
			}
			st.version++
			_ = json.NewEncoder(w).Encode(st.snapshot())
			return
		}

		st.mu.Lock()
		defer st.mu.Unlock()
		_ = json.NewEncoder(w).Encode(st.snapshot())
	}))
	t.Cleanup(st.server.Close)
	return st
}

// snapshot must be called with the lock held.
func (st *docStore) snapshot() map[string]any {
	return map[string]any{
		"id": st.docID, "title": st.title, "version": st.version,
		"body": st.body, "storage_key": "s3://bucket/" + st.docID,
		"slug": st.slug, "parent_id": st.parent,
	}
}

func (st *docStore) read() (string, int) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.body, st.version
}

func (st *docStore) newServer() *Server {
	return &Server{
		restClient: NewRESTClient(st.server.URL, "test-key"),
		tracker:    NewSessionTracker(),
		session:    &AgentSession{AgentID: uuid.New(), WorkspaceID: uuid.New()},
	}
}

// callTool returns the result without failing on IsError, so error paths can be
// asserted on directly.
func callTool(t *testing.T, fn func(context.Context, mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error), args map[string]any) (string, bool) {
	t.Helper()
	req := mcpsdk.CallToolRequest{}
	req.Params.Arguments = args
	result, err := fn(context.Background(), req)
	if err != nil {
		t.Fatalf("tool returned a transport error: %v", err)
	}
	return result.Content[0].(mcpsdk.TextContent).Text, result.IsError
}

// AC1: create_doc creates a document.
func TestCreateDoc_CreatesAndReturnsVersion(t *testing.T) {
	st := newDocStore(t, "")

	text, isErr := callTool(t, st.newServer().handleCreateDoc, map[string]any{
		"project_id": uuid.New().String(),
		"title":      "ADR 005",
		"body":       "# ADR 005\n\nТело документа.\n",
	})
	if isErr {
		t.Fatalf("create_doc failed: %s", text)
	}

	var out map[string]any
	_ = json.Unmarshal([]byte(text), &out)
	if out["version"] == nil {
		t.Errorf("create_doc did not return a version, so the caller cannot edit without a read: %v", out)
	}
	if _, present := out["body"]; present {
		t.Errorf("create_doc echoed the body back, spending context on text the caller already has: %v", out)
	}
	body, _ := st.read()
	if !strings.Contains(body, "Тело документа") {
		t.Errorf("document was not stored: %q", body)
	}
}

func TestCreateDoc_FolderCanonWarning(t *testing.T) {
	t.Setenv("MESH_MCP_EXTRA_DOC_ROOT_SLUGS", "")
	allowed := []string{
		"specs", "decisions", "plans", "research", "reports", "guides",
		"e2e", "registry", "archive", "state", "product-state",
	}
	const rootWarning = "noncanonical_root_document"
	const probeWarning = "probe_document"
	type warningCase struct {
		name, title, slug, savedSlug, code string
		nested                             bool
	}
	tests := []warningCase{
		{name: "derived noncanonical root", title: "Sprint notes", savedSlug: "sprint-notes", code: rootWarning},
		{name: "saved slug wins over request", slug: "state", savedSlug: "state-2", code: rootWarning},
		{name: "fallback to requested root slug", slug: "sprint-notes", code: rootWarning},
		{name: "fallback to canonical slug ignores case", slug: "STATE"},
		{name: "nested document", savedSlug: "sprint-notes", nested: true},
		{name: "zz prefix", savedSlug: "ZZ_temp", code: probeWarning},
		{name: "delete me in canonical root title", title: "Please DELETE   ME", savedSlug: "state", code: probeWarning},
		{name: "ac probe in title", title: "AC21-probe results", savedSlug: "reports", code: probeWarning},
		{name: "f probe below folder", savedSlug: "f3_probe-results", nested: true, code: probeWarning},
		{name: "selftest below folder", title: "Run SelfTest today", savedSlug: "summary", nested: true, code: probeWarning},
		{name: "selftest substring below folder", title: "SelfTesting guide", savedSlug: "summary", nested: true},
		{name: "probe in fallback slug", slug: "zz-probe", code: probeWarning},
	}
	allowedJSON := make([]any, 0, len(allowed))
	for _, slug := range allowed {
		tests = append(tests, warningCase{name: "canonical " + slug, savedSlug: slug})
		allowedJSON = append(allowedJSON, slug)
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := newDocStore(t, "")
			st.mu.Lock()
			st.slug = tt.savedSlug
			st.mu.Unlock()
			srv := st.newServer()
			title := tt.title
			if title == "" {
				title = "Document"
			}
			const body = "# Saved document"
			args := map[string]any{"project_id": uuid.NewString(), "title": title, "body": body}
			if tt.slug != "" {
				args["slug"] = tt.slug
			}
			if tt.nested {
				args["parent_id"] = uuid.NewString()
			}
			out := callDocsTool(t, srv.handleCreateDoc, args)
			if out["id"] != st.docID || out["version"] != float64(1) || out["slug"] != tt.savedSlug {
				t.Fatalf("unexpected create metadata: %v", out)
			}
			if _, present := out["body"]; present {
				t.Errorf("create echoed the body: %v", out)
			}

			saved, err := srv.restClient.GetDocument(context.Background(), st.docID)
			if err != nil {
				t.Fatalf("read document after create: %v", err)
			}
			if saved["body"] != body || saved["title"] != title || saved["parent_id"] != args["parent_id"] {
				t.Fatalf("create did not persist the requested document: %v", saved)
			}

			value, present := out["warning"]
			if tt.code == "" {
				if present {
					t.Errorf("unexpected warning: %v", value)
				}
				return
			}
			warning, ok := value.(map[string]any)
			if !ok || warning["code"] != tt.code {
				t.Fatalf("warning = %v, want object with code %q", value, tt.code)
			}
			if !reflect.DeepEqual(warning["allowed_root_slugs"], allowedJSON) {
				t.Errorf("allowed_root_slugs = %v, want %v", warning["allowed_root_slugs"], allowed)
			}
			if asString(warning, "message") == "" {
				t.Errorf("empty warning message: %v", warning)
			}
			nextStep := asString(warning, "next_step")
			if !strings.Contains(nextStep, "upload_artifact") {
				t.Errorf("warning should direct temporary material to upload_artifact: %q", nextStep)
			}
			if tt.code == rootWarning && (!strings.Contains(nextStep, "update_doc") ||
				!strings.Contains(nextStep, "parent_id") || !strings.Contains(nextStep, "base_version")) {
				t.Errorf("warning should explain how to move the document: %q", nextStep)
			}
		})
	}
}

func TestCreateDoc_ExtraDocRootSlugsEnv(t *testing.T) {
	t.Run("noncanonical root slug warns by default", func(t *testing.T) {
		t.Setenv("MESH_MCP_EXTRA_DOC_ROOT_SLUGS", "")
		st := newDocStore(t, "")
		st.mu.Lock()
		st.slug = "custom-share"
		st.mu.Unlock()
		out := callDocsTool(t, st.newServer().handleCreateDoc, map[string]any{
			"project_id": uuid.NewString(),
			"title":      "Custom share",
			"body":       "# Body",
		})
		w, ok := out["warning"].(map[string]any)
		if !ok || w["code"] != "noncanonical_root_document" {
			t.Fatalf("expected noncanonical_root_document warning, got %v", out["warning"])
		}
	})

	t.Run("configured extra root slugs are allowed without warning and invalid ones ignored", func(t *testing.T) {
		t.Setenv("MESH_MCP_EXTRA_DOC_ROOT_SLUGS", "custom-share, Team-Notes , invalid/path , has space , state, ")
		st := newDocStore(t, "")
		st.mu.Lock()
		st.slug = "custom-share"
		st.mu.Unlock()
		out := callDocsTool(t, st.newServer().handleCreateDoc, map[string]any{
			"project_id": uuid.NewString(),
			"title":      "Custom share",
			"body":       "# Body",
		})
		if _, present := out["warning"]; present {
			t.Fatalf("expected no warning for configured extra slug, got %v", out["warning"])
		}

		// Invalid extra slugs (containing '/' or whitespace) must not be accepted.
		for _, badSlug := range []string{"invalid/path", "has space"} {
			stBad := newDocStore(t, "")
			stBad.mu.Lock()
			stBad.slug = badSlug
			stBad.mu.Unlock()
			outBad := callDocsTool(t, stBad.newServer().handleCreateDoc, map[string]any{
				"project_id": uuid.NewString(),
				"title":      "Bad slug",
				"body":       "# Body",
			})
			wBad, ok := outBad["warning"].(map[string]any)
			if !ok || wBad["code"] != "noncanonical_root_document" {
				t.Fatalf("invalid extra slug %q should warn, got %v", badSlug, outBad["warning"])
			}
		}

		// Other noncanonical slugs still warn and advertise only valid extra slugs.
		st2 := newDocStore(t, "")
		st2.mu.Lock()
		st2.slug = "random-root"
		st2.mu.Unlock()
		out2 := callDocsTool(t, st2.newServer().handleCreateDoc, map[string]any{
			"project_id": uuid.NewString(),
			"title":      "Random root",
			"body":       "# Body",
		})
		w, ok := out2["warning"].(map[string]any)
		if !ok || w["code"] != "noncanonical_root_document" {
			t.Fatalf("expected warning for unconfigured root slug, got %v", out2["warning"])
		}
		gotSlugs, _ := w["allowed_root_slugs"].([]any)
		var asStrings []string
		for _, s := range gotSlugs {
			if str, ok := s.(string); ok {
				asStrings = append(asStrings, str)
			}
		}
		joined := strings.Join(asStrings, ",")
		if !strings.Contains(joined, "custom-share") || !strings.Contains(joined, "team-notes") {
			t.Errorf("allowed_root_slugs = %v, want configured extra slugs included", asStrings)
		}
		if strings.Contains(joined, "invalid/path") || strings.Contains(joined, "has space") {
			t.Errorf("allowed_root_slugs = %v, must not include invalid entries", asStrings)
		}
	})
}

// AC2: a write with the right base_version lands and moves the version on.
func TestUpdateDoc_ConditionalWriteSucceedsAndBumpsVersion(t *testing.T) {
	st := newDocStore(t, "original\n")

	text, isErr := callTool(t, st.newServer().handleUpdateDoc, map[string]any{
		"doc": st.docID, "base_version": 1, "body": "rewritten\n",
	})
	if isErr {
		t.Fatalf("conditional write failed: %s", text)
	}
	body, version := st.read()
	if body != "rewritten\n" || version != 2 {
		t.Errorf("after write: body=%q version=%d, want \"rewritten\\n\" and 2", body, version)
	}
}

// AC3, the load-bearing negative control: the loser of a race must not write.
//
// Asserted on the BODY, not on the status code — a 409 that wrote and a 409 that
// did not look identical from the status alone, and it is the write that matters.
func TestUpdateDoc_StaleBaseVersionIsRefusedAndNothingIsWritten(t *testing.T) {
	st := newDocStore(t, "original\n")
	server := st.newServer()

	if _, isErr := callTool(t, server.handleUpdateDoc, map[string]any{
		"doc": st.docID, "base_version": 1, "body": "first writer won\n",
	}); isErr {
		t.Fatal("the first write should have succeeded")
	}
	afterFirst, versionAfterFirst := st.read()

	text, isErr := callTool(t, server.handleUpdateDoc, map[string]any{
		"doc": st.docID, "base_version": 1, "body": "second writer must not land\n",
	})
	if !isErr {
		t.Fatalf("stale write was accepted: %s", text)
	}

	afterSecond, versionAfterSecond := st.read()
	if afterSecond != afterFirst {
		t.Errorf("the refused write changed the document: %q -> %q", afterFirst, afterSecond)
	}
	if versionAfterSecond != versionAfterFirst {
		t.Errorf("the refused write moved the version: %d -> %d", versionAfterFirst, versionAfterSecond)
	}
	if strings.Contains(afterSecond, "must not land") {
		t.Errorf("the losing writer's text reached the document: %q", afterSecond)
	}
}

// AC4: the conflict carries the current version, and retrying with it works.
func TestUpdateDoc_ConflictCarriesCurrentVersionAndRetrySucceeds(t *testing.T) {
	st := newDocStore(t, "original\n")
	server := st.newServer()

	_, _ = callTool(t, server.handleUpdateDoc, map[string]any{
		"doc": st.docID, "base_version": 1, "body": "first\n",
	})
	text, isErr := callTool(t, server.handleUpdateDoc, map[string]any{
		"doc": st.docID, "base_version": 1, "body": "second\n",
	})
	if !isErr {
		t.Fatal("expected a conflict")
	}
	// The number has to be usable without re-reading the document — a conflict a
	// caller cannot act on turns into a loop of blind retries.
	if !strings.Contains(text, "base_version=2") {
		t.Errorf("conflict did not name the version to retry with: %s", text)
	}
	if !strings.Contains(text, "NOTHING WAS WRITTEN") {
		t.Errorf("conflict does not make it unmistakable that no write happened: %s", text)
	}

	if _, isErr := callTool(t, server.handleUpdateDoc, map[string]any{
		"doc": st.docID, "base_version": 2, "body": "second, rebased\n",
	}); isErr {
		t.Fatal("retry with the version from the conflict should have succeeded")
	}
	if body, _ := st.read(); body != "second, rebased\n" {
		t.Errorf("retry did not land: %q", body)
	}
}

// AC5: append needs no version and leaves everything before it untouched.
func TestUpdateDoc_AppendNeedsNoVersionAndPreservesPrefix(t *testing.T) {
	st := newDocStore(t, "# Doc\n\nоригинальный текст\n")

	text, isErr := callTool(t, st.newServer().handleUpdateDoc, map[string]any{
		"doc": st.docID, "append": "\n## Отчёт\n\nдописано\n",
	})
	if isErr {
		t.Fatalf("append without base_version was refused: %s", text)
	}
	body, _ := st.read()
	if !strings.HasPrefix(body, "# Doc\n\nоригинальный текст\n") {
		t.Errorf("append disturbed the text before it: %q", body)
	}
	if !strings.HasSuffix(body, "дописано\n") {
		t.Errorf("appended text is not at the end: %q", body)
	}
}

// Two concurrent appends, through the tool, both land.
//
// ⚠️ Read what this does and does not prove. The fake store serializes every
// PATCH under one mutex, so an append can never lose a race INSIDE it — against
// this fake the assertion cannot fail on server behaviour, and citing it as
// proof that "concurrent appends are safe" would be citing a probe that cannot
// fail.
//
// What it does prove is the client's half, which is not nothing: that the tool
// forwards two appends as two independent appends — no client-side read-modify-
// write, no shared cached version, no serialization that would turn the second
// into an overwrite of the first. Break that (say, by having update_doc read the
// document and resend the whole body) and this test fails.
//
// The system-level property — that the SERVER's append survives a real race —
// is M1's, it cannot be proved from here, and it is verified against the live
// API instead. See the task thread for that run.
func TestUpdateDoc_ConcurrentAppendsBothLand(t *testing.T) {
	st := newDocStore(t, "start\n")
	server := st.newServer()

	var wg sync.WaitGroup
	for _, text := range []string{"ОДИН\n", "ДВА\n"} {
		wg.Add(1)
		go func(payload string) {
			defer wg.Done()
			req := mcpsdk.CallToolRequest{}
			req.Params.Arguments = map[string]any{"doc": st.docID, "append": payload}
			_, _ = server.handleUpdateDoc(context.Background(), req)
		}(text)
	}
	wg.Wait()

	body, version := st.read()
	if !strings.Contains(body, "ОДИН") || !strings.Contains(body, "ДВА") {
		t.Errorf("an append was lost: the tool is not forwarding the two appends independently: %q", body)
	}
	if !strings.HasPrefix(body, "start\n") {
		t.Errorf("concurrent appends damaged the original text: %q", body)
	}
	if version != 3 {
		t.Errorf("version = %d after two appends, want 3", version)
	}
}

// AC7: a body write with no base_version is refused rather than written.
//
// The API itself accepts this and writes unconditionally, on purpose, because
// the existing browser editor sends exactly that. The refusal therefore has to
// live in the tool — otherwise one forgetful call silently overwrites somebody
// else's edit, which is the accident the feature was built after.
func TestUpdateDoc_MissingBaseVersionIsRefused(t *testing.T) {
	st := newDocStore(t, "original\n")

	text, isErr := callTool(t, st.newServer().handleUpdateDoc, map[string]any{
		"doc": st.docID, "body": "written with no version at all\n",
	})
	if !isErr {
		t.Fatalf("a versionless body write was accepted: %s", text)
	}
	if !strings.Contains(text, "base_version is required") {
		t.Errorf("refusal does not say what is missing: %s", text)
	}
	if !strings.Contains(text, "append") {
		t.Errorf("refusal does not point at the cheaper alternative: %s", text)
	}

	body, version := st.read()
	if body != "original\n" || version != 1 {
		t.Errorf("the refused write reached the document: body=%q version=%d", body, version)
	}
}

// A title-only edit is still a write and still needs a version — otherwise the
// gate is bypassed by simply not sending a body.
func TestUpdateDoc_TitleOnlyWriteAlsoNeedsBaseVersion(t *testing.T) {
	st := newDocStore(t, "original\n")

	text, isErr := callTool(t, st.newServer().handleUpdateDoc, map[string]any{
		"doc": st.docID, "title": "renamed with no version",
	})
	if !isErr {
		t.Fatalf("a versionless title write was accepted: %s", text)
	}
	if !strings.Contains(text, "base_version is required") {
		t.Errorf("unexpected refusal reason: %s", text)
	}
}

// Replace and append are different intentions; guessing between them is how the
// wrong text ends up in a document.
func TestUpdateDoc_BodyAndAppendTogetherIsRefused(t *testing.T) {
	st := newDocStore(t, "original\n")

	text, isErr := callTool(t, st.newServer().handleUpdateDoc, map[string]any{
		"doc": st.docID, "base_version": 1, "body": "replace\n", "append": "add\n",
	})
	if !isErr {
		t.Fatalf("body+append together was accepted: %s", text)
	}
	if !strings.Contains(text, "not both") {
		t.Errorf("unexpected refusal reason: %s", text)
	}
	if body, _ := st.read(); body != "original\n" {
		t.Errorf("the ambiguous call wrote something: %q", body)
	}
}

// An append that DOES carry a version is asking to be told about conflicts
// rather than retried through them — a legitimate "add to the end only if
// nothing changed".
func TestUpdateDoc_AppendWithStaleVersionConflictsInsteadOfRetrying(t *testing.T) {
	st := newDocStore(t, "original\n")
	server := st.newServer()

	_, _ = callTool(t, server.handleUpdateDoc, map[string]any{
		"doc": st.docID, "base_version": 1, "body": "moved on\n",
	})

	text, isErr := callTool(t, server.handleUpdateDoc, map[string]any{
		"doc": st.docID, "base_version": 1, "append": "should not land\n",
	})
	if !isErr {
		t.Fatalf("append with a stale version should have conflicted: %s", text)
	}
	if body, _ := st.read(); strings.Contains(body, "should not land") {
		t.Errorf("the conflicting append wrote anyway: %q", body)
	}
}

// The bug this task exists to fix: a copy of a Team Relay document whose
// original changed underneath it gets a 409 with code=external_source_conflict
// (found live by an acceptance run that hit exactly this case). The old conflictResult treated every 409 as a plain
// version race and told the caller to retry with append — the very call that
// had just conflicted, closing it into a loop. This asserts on the text the
// caller actually sees: it must name the source that changed and must not
// recommend append.
func TestUpdateDoc_ExternalSourceConflictNamesSourceAndDoesNotSuggestAppend(t *testing.T) {
	st := newDocStore(t, "original\n")
	st.forcedConflict = map[string]any{
		"code": "external_source_conflict",
		"message": "This document is a copy of a Team Relay document, and the original changed " +
			"since you opened it. Nothing was written — your text is unsaved and the original is " +
			"untouched. Re-open the document to load the current original, re-apply your change, " +
			"and save again.",
		"source_path": "_probe/ee1745ce-sync-write-probe.md",
		"base_sha256": "6574a3a9",
	}

	text, isErr := callTool(t, st.newServer().handleUpdateDoc, map[string]any{
		"doc": st.docID, "append": "trying again\n",
	})
	if !isErr {
		t.Fatalf("expected a conflict: %s", text)
	}
	if !strings.Contains(text, "_probe/ee1745ce-sync-write-probe.md") {
		t.Errorf("does not name the source path that changed, so the caller cannot tell what to re-open: %s", text)
	}
	if strings.Contains(text, "use append") {
		t.Errorf("recommends append — the exact call that just conflicted, closing the loop: %s", text)
	}
	if !strings.Contains(strings.ToLower(text), "re-open") {
		t.Errorf("does not tell the caller the actual recovery (re-open, re-apply): %s", text)
	}
	// The recovery is only executable once the copy has actually been re-fetched,
	// and that fetch is TTL-gated server-side (RefreshIfStale returns without a
	// network call inside the project's sync interval, and this refusal path does
	// not advance synced_at). "Re-open and re-apply" without that condition sends
	// a caller who re-opens immediately back onto the same stale copy and into
	// the same 409 — a slower spelling of the loop this test exists to close.
	if !strings.Contains(strings.ToLower(text), "sync interval") {
		t.Errorf("does not say the refresh is gated on the sync interval, so an immediate re-open silently returns the stale copy: %s", text)
	}
}

// A version conflict must keep behaving exactly as before — the two codes must
// not collapse into one branch. Duplicates the assertions already made by
// TestUpdateDoc_ConflictCarriesCurrentVersionAndRetrySucceeds; kept here too so
// this file's conflict-branch tests read as a complete set side by side.
func TestUpdateDoc_VersionConflictStillSuggestsAppend(t *testing.T) {
	st := newDocStore(t, "original\n")
	server := st.newServer()

	_, _ = callTool(t, server.handleUpdateDoc, map[string]any{
		"doc": st.docID, "base_version": 1, "body": "first\n",
	})
	text, isErr := callTool(t, server.handleUpdateDoc, map[string]any{
		"doc": st.docID, "base_version": 1, "body": "second\n",
	})
	if !isErr {
		t.Fatal("expected a conflict")
	}
	if !strings.Contains(text, "base_version=2") {
		t.Errorf("conflict did not name the version to retry with: %s", text)
	}
	if !strings.Contains(text, "use append") {
		t.Errorf("a plain version conflict should still point at append as a cheaper alternative: %s", text)
	}
}

// external_source_write_landed is the sibling case: the edit already reached
// Team Relay, only the Mesh copy is behind. Telling the caller "NOTHING WAS
// WRITTEN" here would be false — the text is safely on the source — and
// telling them to retry would duplicate it there.
func TestUpdateDoc_ExternalSourceWriteLandedDoesNotClaimNothingWasWritten(t *testing.T) {
	st := newDocStore(t, "original\n")
	st.forcedConflict = map[string]any{
		"code": "external_source_write_landed",
		"message": "Your change was saved to Team Relay, but another edit to this document in Mesh " +
			"won the local update, so this copy is behind.",
		"source_path":     "_probe/ee1745ce-sync-write-probe.md",
		"sha256":          "6574a3a9",
		"current_version": 3,
	}

	text, isErr := callTool(t, st.newServer().handleUpdateDoc, map[string]any{
		"doc": st.docID, "append": "trying again\n",
	})
	if !isErr {
		t.Fatalf("expected a conflict result: %s", text)
	}
	if strings.Contains(text, "NOTHING WAS WRITTEN") {
		t.Errorf("claims nothing was written, but the edit already landed on Team Relay: %s", text)
	}
	if !strings.Contains(text, "WAS SAVED") {
		t.Errorf("does not say the write actually landed: %s", text)
	}
	if !strings.Contains(text, "_probe/ee1745ce-sync-write-probe.md") {
		t.Errorf("does not name where it landed: %s", text)
	}
}

// A slug collision on a move is a 409 too, but retrying with another
// base_version cannot help: it must not be rendered as a version race with
// "version unknown".
func TestUpdateDoc_SlugTakenIsNotReportedAsAVersionConflict(t *testing.T) {
	st := newDocStore(t, "original\n")
	st.forcedConflict = map[string]any{
		"code":       409,
		"error_code": "document_slug_taken",
		"message":    "slug is already taken in the target folder",
	}

	text, isErr := callTool(t, st.newServer().handleUpdateDoc, map[string]any{
		"doc": st.docID, "title": "x", "base_version": 1,
	})
	if !isErr {
		t.Fatalf("expected a conflict result: %s", text)
	}
	if !strings.Contains(text, "slug taken") {
		t.Errorf("does not name the slug collision: %s", text)
	}
	if !strings.Contains(text, "slug is already taken in the target folder") {
		t.Errorf("drops the server message: %s", text)
	}
	if strings.Contains(text, "version unknown") || strings.Contains(text, "409 version conflict") || strings.Contains(text, "retry with base_version") {
		t.Errorf("a slug collision is rendered as a version conflict: %s", text)
	}
}

// A 409 that names neither a known code nor a current_version is not a version
// race either; the server's own message is shown instead of "version unknown".
func TestUpdateDoc_UnnamedConflictDoesNotClaimAVersionRace(t *testing.T) {
	st := newDocStore(t, "original\n")
	st.forcedConflict = map[string]any{"code": 409, "error_code": "conflict", "message": "something else is in the way"}

	text, isErr := callTool(t, st.newServer().handleUpdateDoc, map[string]any{
		"doc": st.docID, "title": "x", "base_version": 1,
	})
	if !isErr {
		t.Fatalf("expected a conflict result: %s", text)
	}
	if strings.Contains(text, "unknown") {
		t.Errorf("renders a version race with an unknown version: %s", text)
	}
	if !strings.Contains(text, "something else is in the way") {
		t.Errorf("server message is dropped: %s", text)
	}
}

// The incident path: edit one section. The tool must forward section so the
// server splices it, and must refuse section without body rather than send a
// write that means nothing.
func TestUpdateDoc_SectionIsForwardedAndNeedsBody(t *testing.T) {
	st := newDocStore(t, "## A\n\na\n\n## B\n\nb\n")

	text, isErr := callTool(t, st.newServer().handleUpdateDoc, map[string]any{
		"doc": st.docID, "base_version": 1, "section": "B", "body": "## B\n\nedited\n",
	})
	if isErr {
		t.Fatalf("section write failed: %s", text)
	}
	if st.lastPatch["section"] != "B" || st.lastPatch["body"] != "## B\n\nedited\n" {
		t.Errorf("payload = %v, want section=B and the section body", st.lastPatch)
	}

	st.lastPatch = nil
	text, isErr = callTool(t, st.newServer().handleUpdateDoc, map[string]any{
		"doc": st.docID, "base_version": 2, "section": "B",
	})
	if !isErr || !strings.Contains(text, "section needs body") {
		t.Errorf("section without body: isErr=%v text=%q", isErr, text)
	}
	if st.lastPatch != nil {
		t.Errorf("a refused call must not reach the API, got %v", st.lastPatch)
	}
}

func TestUpdateDoc_AllowShrinkIsForwarded(t *testing.T) {
	st := newDocStore(t, "## A\n\na\n")

	text, isErr := callTool(t, st.newServer().handleUpdateDoc, map[string]any{
		"doc": st.docID, "base_version": 1, "body": "## A\n", "allow_shrink": true,
	})
	if isErr {
		t.Fatalf("write failed: %s", text)
	}
	if st.lastPatch["allow_shrink"] != true {
		t.Errorf("payload = %v, want allow_shrink=true", st.lastPatch)
	}

	callTool(t, st.newServer().handleUpdateDoc, map[string]any{
		"doc": st.docID, "base_version": 2, "body": "## A\n\nb\n",
	})
	if _, present := st.lastPatch["allow_shrink"]; present {
		t.Errorf("allow_shrink must not be sent when the caller did not pass it: %v", st.lastPatch)
	}
}
