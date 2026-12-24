package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

// ============================================================================
// Memory tools
// ============================================================================

func (s *Server) handleRecall(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	query := mcpsdk.ParseString(request, "query", "")
	if query == "" {
		return errResult("query is required")
	}

	scope := mcpsdk.ParseString(request, "scope", "")
	projectID := mcpsdk.ParseString(request, "project_id", "")
	tags := parseStringSlice(request, "tags")
	tagsAny := parseStringSlice(request, "tags_any")
	limit, full, explicitProfile, err := recallPageArgs(request)
	if err != nil {
		return errResult("invalid recall arguments: %v", err)
	}
	offset := mcpsdk.ParseInt(request, "offset", 0)
	createdBy := mcpsdk.ParseString(request, "created_by", "")
	since := mcpsdk.ParseString(request, "since", "")
	until := mcpsdk.ParseString(request, "until", "")
	relevanceMin := mcpsdk.ParseFloat64(request, "relevance_min", 0)
	// 0.3, not 0.4: this fallback must match the server's defaultMinImportance,
	// which is itself pinned to the LOWEST score the server mints
	// (kind:session-checkpoint = 0.30). At 0.4 this line silently defeated that
	// server default for every agent — ParseFloat64 FILLS THE FIELD IN, so the
	// request always carried min_importance and the server's "caller omitted it"
	// branch could never run. Measured on prod 2026-09-06: 89 of 2527 active
	// memories sat below 0.4 and all 89 were session-checkpoints, i.e. the one
	// class written for the next session to read was invisible to a plain
	// recall().
	//
	// ⚠️ This is a SECOND copy of a default that the server also owns, which is
	// a known drift class. The structural fix is for
	// this client to send nothing when the caller said nothing and let the server
	// decide; that needs ImportanceMin to become a pointer through the shared
	// request builder, so it is filed separately rather than smuggled in here.
	minImportance := mcpsdk.ParseFloat64(request, "min_importance", recallDefaultMinImportance)
	applyDecay := mcpsdk.ParseBoolean(request, "apply_recency_decay", false)
	orderBy := mcpsdk.ParseString(request, "order_by", "")
	includeExpired := mcpsdk.ParseBoolean(request, "include_expired", false)
	includeArchived := mcpsdk.ParseBoolean(request, "include_archived", false)
	// Classify the query and apply profile-specific parameter presets.
	// An explicit recall_profile param overrides the auto-classifier.
	profile := ClassifyQuery(query)
	if explicitProfile != "" {
		profile = explicitProfile
	}
	pp := GetProfileParams(profile)
	if pp.ApplyDecay {
		applyDecay = true
	}
	// Same rule as order_by and limit below, and it was the one param that still
	// broke it: a preset fills in what the caller left unsaid, it does not overrule
	// what the caller said. Without the hasArgument guard an explicit
	// min_importance was silently replaced whenever the classifier picked a profile
	// that carries one — `factual` sets 0.5, so a caller asking for 0.3 got 0.5 and
	// no session-checkpoints, with nothing in the response to say why.
	//
	// Measured through the real stdio path 2026-09-06 on one query: explicit
	// min_importance=0.3 returned 0 checkpoints (preset won), the same query under
	// the default profile returned 3.
	minImportance = resolveProfileMinImportance(pp.MinImportance, minImportance,
		hasArgument(request, "min_importance"))
	// Same rule as the limit below, and for the same reason: a preset fills in
	// what the caller left unsaid, it does not overrule what the caller said.
	// This one was still an unconditional override — `factual` sets
	// "relevance:desc", so a caller who explicitly asked for
	// "decayed_relevance:desc" had it silently rewritten whenever the query
	// happened to be short and contain a UUID, a path or an env-var name.
	//
	// Harmless until 2026-08-09: that order_by armed nothing on the recall path.
	// evc-mesh#540 made "decayed_relevance:desc" arm time decay by itself, so
	// from that day the rewrite silently drops decay the caller asked for.
	orderBy = resolveProfileOrderBy(pp.OrderBy, orderBy)
	// A profile may widen the page only when the caller did not ask for a size.
	// Overriding an explicit limit made the parameter unpredictable: the same
	// recall(limit=6) returned 6 or 20 rows depending on whether the query text
	// happened to trip a keyword in the multi-session classifier, and nothing in
	// the response explained the difference.
	if pp.Limit > 0 && !hasArgument(request, "limit") {
		limit = pp.Limit
	}

	rp := RecallMemoriesParams{
		Query:             query,
		WorkspaceID:       session.WorkspaceID.String(),
		ProjectID:         projectID,
		Scope:             scope,
		Tags:              tags,
		TagsAny:           tagsAny,
		CreatedBy:         createdBy,
		Since:             since,
		Until:             until,
		RelevanceMin:      relevanceMin,
		ImportanceMin:     minImportance,
		ApplyRecencyDecay: applyDecay,
		HalfLifeDays:      pp.HalfLifeDays,
		OrderBy:           orderBy,
		IncludeExpired:    includeExpired,
		IncludeArchived:   includeArchived,
		Limit:             limit,
		Offset:            offset,
	}
	if pp.IncludeSuperseded {
		falseVal := false
		rp.ExcludeSuperseded = &falseVal
	}

	// The server owns the whole selection: candidate rerank, noise gate, graph
	// admission and trim all run before it writes read feedback, and only for the
	// IDs on the returned page. Reordering, dropping or appending rows here would
	// leave feedback on rows the caller never sees, so this handler only formats.
	// There is deliberately no fallback to /memories/search on an older API.
	result, err := s.getRESTClient(ctx).RecallFinal(ctx, rp, os.Getenv("RECALL_GRAPH_ENABLED") == "true")
	if err != nil {
		return errResult("recall failed: %v", err)
	}
	if items, _ := result["items"].([]any); len(items) == 0 {
		result["explanation"] = "no candidate cleared the server's relevance gates — returning empty instead of the weakest matches; " +
			"try a more specific query, or widen scope/project_id"
	}

	// Compact view by default: every item is cut to the fields a reader acts on
	// and ~recallContentChars of content (flagged when cut). full=true returns
	// the server's items untouched; get_memory(key) fetches one entry whole.
	if !full {
		if items, ok := result["items"].([]any); ok {
			result["items"] = compactRecallItems(items)
		}
	}

	s.recordMemoryRead(ctx, "recall")
	return jsonResult(result)
}

// get_memory scans at most getMemoryPages pages of getMemoryPageSize results.
const (
	getMemoryPageSize = 50
	getMemoryPages    = 4
)

// handleGetMemory returns the full text of ONE memory by exact key. It reads
// GET /memories/by-key, which honours include_archived and include_expired; an
// API without that route gets the older search-and-match lookup. The relevance
// gate of handleRecall is deliberately not applied (a known key is not a
// search), nor is the importance floor.
func (s *Server) handleGetMemory(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}
	key := mcpsdk.ParseString(request, "key", "")
	if key == "" {
		return errResult("key is required")
	}
	projectID := mcpsdk.ParseString(request, "project_id", "")
	scope := mcpsdk.ParseString(request, "scope", "")
	includeArchived := mcpsdk.ParseBoolean(request, "include_archived", false)
	includeExpired := mcpsdk.ParseBoolean(request, "include_expired", false)

	items, err := s.getRESTClient(ctx).GetMemoriesByKey(ctx, MemoryByKeyParams{
		WorkspaceID:     session.WorkspaceID.String(),
		Key:             key,
		Scope:           scope,
		ProjectID:       projectID,
		IncludeArchived: includeArchived,
		IncludeExpired:  includeExpired,
		Limit:           20,
	})
	switch {
	case err == nil:
		// Live rows come first, so the first exact match is the entry at the key.
		for _, it := range items {
			if m, ok := it.(map[string]any); ok && m["key"] == key {
				s.recordMemoryRead(ctx, "get_memory")
				return jsonResult(m)
			}
		}
		return errResult("%s", getMemoryNotFound(key, includeArchived, includeExpired))
	case isRouteMissing(err):
		return s.getMemoryBySearch(ctx, session, key, projectID, scope, includeArchived, includeExpired)
	default:
		return errResult("get_memory failed: %v", err)
	}
}

func getMemoryNotFound(key string, includeArchived, includeExpired bool) string {
	msg := fmt.Sprintf("no memory with key %q found", key)
	var hidden []string
	if !includeArchived {
		hidden = append(hidden, "include_archived=true")
	}
	if !includeExpired {
		hidden = append(hidden, "include_expired=true")
	}
	if len(hidden) > 0 {
		msg += " (archived and expired entries are hidden: retry with " + strings.Join(hidden, " / ") + "; or recall to search by words)"
	} else {
		msg += " (try recall to search by words)"
	}
	return msg
}

// isRouteMissing reports an API that predates a route: 404 or 405 from echo's
// router, as opposed to an error the route itself returned.
func isRouteMissing(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusMethodNotAllowed)
}

// getMemoryBySearch is the lookup for an API without /memories/by-key: recall
// on the key and pick the entry whose key matches exactly, paging because the
// key is a query like any other. Bounded (getMemoryPages x getMemoryPageSize)
// so a typo cannot scan forever.
func (s *Server) getMemoryBySearch(ctx context.Context, session *AgentSession, key, projectID, scope string, includeArchived, includeExpired bool) (*mcpsdk.CallToolResult, error) {
	// A key is an address, not a search: a superseded entry is still the entry at
	// that key, so the server default (exclude superseded) must not hide it.
	includeSuperseded := false
	for page := 0; page < getMemoryPages; page++ {
		result, err := s.getRESTClient(ctx).RecallMemories(ctx, RecallMemoriesParams{
			Query:             key,
			WorkspaceID:       session.WorkspaceID.String(),
			ProjectID:         projectID,
			Scope:             scope,
			ImportanceMin:     0,
			IncludeArchived:   includeArchived,
			IncludeExpired:    includeExpired,
			ExcludeSuperseded: &includeSuperseded,
			Limit:             getMemoryPageSize,
			Offset:            page * getMemoryPageSize,
		})
		if err != nil {
			return errResult("get_memory failed: %v", err)
		}
		items, _ := result["items"].([]any)
		for _, it := range items {
			if m, ok := it.(map[string]any); ok && m["key"] == key {
				s.recordMemoryRead(ctx, "get_memory")
				return jsonResult(m)
			}
		}
		if len(items) < getMemoryPageSize {
			break // last page
		}
	}
	return errResult("%s", getMemoryNotFound(key, includeArchived, includeExpired))
}

func (s *Server) handleRecallWithGraph(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}
	query := mcpsdk.ParseString(request, "q", "")
	if query == "" {
		return errResult("q (query) is required")
	}
	projectID := mcpsdk.ParseString(request, "project_id", "")
	taskID := mcpsdk.ParseString(request, "task_id", "")
	hops := int(mcpsdk.ParseFloat64(request, "hops", 2))
	weightThreshold := mcpsdk.ParseFloat64(request, "weight_threshold", 0.3)

	result, err := s.getRESTClient(ctx).RecallWithGraph(ctx, RecallWithGraphParams{
		Query:           query,
		WorkspaceID:     session.WorkspaceID.String(),
		ProjectID:       projectID,
		TaskID:          taskID,
		Hops:            hops,
		WeightThreshold: weightThreshold,
	})
	if err != nil {
		return errResult("recall_with_graph failed: %v", err)
	}
	return jsonResult(result)
}

func (s *Server) handleRemember(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	key := mcpsdk.ParseString(request, "key", "")
	content := mcpsdk.ParseString(request, "content", "")
	if key == "" || content == "" {
		return errResult("key and content are required")
	}

	scope := mcpsdk.ParseString(request, "scope", "project")
	projectID := mcpsdk.ParseString(request, "project_id", "")
	tags := parseStringSlice(request, "tags")
	relevance := mcpsdk.ParseFloat64(request, "relevance", 0)
	expiresAt := mcpsdk.ParseString(request, "expires_at", "")
	sourceURL := mcpsdk.ParseString(request, "source_url", "")
	sourceTaskID := mcpsdk.ParseString(request, "source_task_id", "")
	threadID := mcpsdk.ParseString(request, "thread_id", "")
	attachContext := mcpsdk.ParseBoolean(request, "attach_context", true)
	reason := mcpsdk.ParseString(request, "reason", "")
	// 0 means "not supplied": versions start at 1, so no real expectation can
	// be zero, and treating 0 as an expectation would turn an omitted argument
	// into a conditional write that always conflicts.
	expectedVersion := int(mcpsdk.ParseFloat64(request, "expected_version", 0))

	// A chat token writes only its chat's project memory: the API refuses any
	// other scope or project (chat_scope_denied) and fills in the chat's project
	// itself. Pin the request here so the model's guess of a scope or project id
	// cannot turn "remember this" into a refused write.
	if s.getRESTClient(ctx).UsesChatToken() {
		scope, projectID = "project", ""
	}

	// Auto-populate project_id from the most recently checked-out task when the
	// agent omits it. This fixes the Memory Eval E·P2 issue where 99% of episodic
	// entries had project_id=NULL because agents didn't pass it explicitly.
	//
	// Gated to scope=="project" only (F3): identity now follows
	// declared scope (workspace -> (ws,key), project -> (ws,project,key)) since
	// evc-mesh#444/memory_service.go:488 narrowed the server-side twin of this
	// same auto-stamp the same way. Without this gate, a workspace-scope
	// remember() from inside a checked-out task silently gets a project_id it
	// never asked for, which is exactly the drift a one-off collapse had to
	// clean up once (582 rows) and started regressing again within 2h of that
	// cleanup (2 rows) because only the server side had been fixed.
	if projectID == "" && scope == "project" && !s.getRESTClient(ctx).UsesChatToken() {
		if stored, ok := s.activeProjects.Load(session.AgentID); ok {
			if pid, ok2 := stored.(string); ok2 {
				projectID = pid
			}
		}
	}
	// Auto-populate source_task_id + thread_id when attach_context=true (default).
	// Priority: runner side-channel file (survives MCP restart) → sync.Map fallback.
	// Pass attach_context=false for cross-cutting records not tied to the active task.
	if attachContext {
		rTaskID, rThreadID := readRunnerContext()
		if sourceTaskID == "" {
			if rTaskID != "" {
				sourceTaskID = rTaskID
			} else if stored, ok := s.activeTaskIDs.Load(session.AgentID); ok {
				if tid, ok2 := stored.(string); ok2 {
					sourceTaskID = tid
				}
			}
		}
		if threadID == "" {
			threadID = rThreadID
		}
	}

	body := map[string]any{
		"workspace_id": session.WorkspaceID.String(),
		"key":          key,
		"content":      content,
		"scope":        scope,
		"tags":         tags,
		"source_type":  "agent",
	}
	if projectID != "" {
		body["project_id"] = projectID
	}
	if relevance > 0 {
		body["relevance"] = relevance
	}
	if expiresAt != "" {
		body["expires_at"] = expiresAt
	}
	if sourceURL != "" {
		body["source_url"] = sourceURL
	}
	if sourceTaskID != "" {
		body["source_task_id"] = sourceTaskID
	}
	if threadID != "" {
		body["thread_id"] = threadID
	}
	if reason != "" {
		body["reason"] = reason
	}
	if expectedVersion > 0 {
		body["expected_version"] = expectedVersion
	}

	result, err := s.getRESTClient(ctx).Remember(ctx, body)
	if err != nil {
		return errResult("remember failed: %v", err)
	}

	return jsonResult(result)
}

func (s *Server) handleSetProjectKnowledge(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	projectID := mcpsdk.ParseString(request, "project_id", "")
	if projectID == "" {
		return errResult("project_id is required")
	}
	key := mcpsdk.ParseString(request, "key", "")
	if key == "" {
		return errResult("key is required")
	}
	value := mcpsdk.ParseString(request, "value", "")
	if value == "" {
		return errResult("value is required")
	}

	category := mcpsdk.ParseString(request, "category", "")
	tags := parseStringSlice(request, "tags")
	sourceURL := mcpsdk.ParseString(request, "source_url", "")
	sourceTaskID := mcpsdk.ParseString(request, "source_task_id", "")
	threadID := mcpsdk.ParseString(request, "thread_id", "")
	attachContext := mcpsdk.ParseBoolean(request, "attach_context", true)

	if attachContext {
		rTaskID, rThreadID := readRunnerContext()
		if sourceTaskID == "" {
			if rTaskID != "" {
				sourceTaskID = rTaskID
			} else if stored, ok := s.activeTaskIDs.Load(session.AgentID); ok {
				if tid, ok2 := stored.(string); ok2 {
					sourceTaskID = tid
				}
			}
		}
		if threadID == "" {
			threadID = rThreadID
		}
	}

	body := map[string]any{
		"key":         key,
		"value":       value,
		"source_type": "agent",
	}
	if category != "" {
		body["category"] = category
	}
	if len(tags) > 0 {
		body["tags"] = tags
	}
	if sourceURL != "" {
		body["source_url"] = sourceURL
	}
	if sourceTaskID != "" {
		body["source_task_id"] = sourceTaskID
	}
	if threadID != "" {
		body["thread_id"] = threadID
	}

	result, err := s.getRESTClient(ctx).SetProjectKnowledge(ctx, projectID, body)
	if err != nil {
		return errResult("set_project_knowledge failed: %v", err)
	}

	return jsonResult(result)
}

func (s *Server) handleGetProjectKnowledge(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	projectID := mcpsdk.ParseString(request, "project_id", "")
	if projectID == "" {
		return errResult("project_id is required")
	}

	limit := mcpsdk.ParseInt(request, "limit", 100)
	offset := mcpsdk.ParseInt(request, "offset", 0)
	minImportance := mcpsdk.ParseFloat64(request, "min_importance", 0)
	tagsAny := mcpsdk.ParseString(request, "tags_any", "")
	includeSuperseded := mcpsdk.ParseBoolean(request, "include_superseded", false)

	result, err := s.getRESTClient(ctx).GetProjectKnowledge(ctx, projectID, limit, offset, minImportance, tagsAny, includeSuperseded)
	if err != nil {
		return errResult("get_project_knowledge failed: %v", err)
	}

	s.recordMemoryRead(ctx, "get_project_knowledge")
	return jsonResult(result)
}

func (s *Server) handleForget(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	memoryID := mcpsdk.ParseString(request, "memory_id", "")
	if memoryID == "" {
		return errResult("memory_id is required")
	}

	if err := s.getRESTClient(ctx).ForgetMemory(ctx, memoryID); err != nil {
		return errResult("forget failed: %v", err)
	}

	return jsonResult(map[string]any{"deleted": true})
}

// handleArchiveMemory takes a memory out of default recall and get_memory
// without deleting it, or brings it back. Addressed by memory_id, or by key
// (narrowed by scope/project_id) when the key names exactly one entry.
func (s *Server) handleArchiveMemory(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}
	reason := strings.TrimSpace(mcpsdk.ParseString(request, "reason", ""))
	if reason == "" {
		return errResult("reason is required: say why this memory leaves (or returns to) recall")
	}
	archived := mcpsdk.ParseBoolean(request, "archived", true)
	memoryID := strings.TrimSpace(mcpsdk.ParseString(request, "memory_id", ""))
	key := strings.TrimSpace(mcpsdk.ParseString(request, "key", ""))
	client := s.getRESTClient(ctx)

	if memoryID == "" {
		if key == "" {
			return errResult("memory_id or key is required")
		}
		items, err := client.GetMemoriesByKey(ctx, MemoryByKeyParams{
			WorkspaceID: session.WorkspaceID.String(),
			Key:         key,
			Scope:       mcpsdk.ParseString(request, "scope", ""),
			ProjectID:   mcpsdk.ParseString(request, "project_id", ""),
			// Restoring needs the archived row; an expired one may be archived too.
			IncludeArchived: true,
			IncludeExpired:  true,
			Limit:           20,
		})
		if err != nil {
			if isRouteMissing(err) {
				return errResult("archive_memory by key needs a newer API; pass memory_id (the id field of recall full=true)")
			}
			return errResult("archive_memory: key lookup failed: %v", err)
		}
		var matches []map[string]any
		for _, it := range items {
			if m, ok := it.(map[string]any); ok && m["key"] == key {
				matches = append(matches, m)
			}
		}
		switch len(matches) {
		case 0:
			return errResult("no memory with key %q found", key)
		case 1:
			memoryID, _ = matches[0]["id"].(string)
		default:
			lines := make([]string, 0, len(matches))
			for _, m := range matches {
				lines = append(lines, fmt.Sprintf("memory_id=%v scope=%v project_id=%v archived=%v", m["id"], m["scope"], m["project_id"], m["archived"]))
			}
			return errResult("key %q names %d memories; pass memory_id, or narrow with scope/project_id:\n%s", key, len(matches), strings.Join(lines, "\n"))
		}
		if memoryID == "" {
			return errResult("archive_memory: the key lookup returned no id")
		}
	}

	result, err := client.SetMemoryArchived(ctx, memoryID, archived, reason)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusMethodNotAllowed {
			return errResult("archive_memory needs a newer API: %v", err)
		}
		return errResult("archive_memory failed: %v", err)
	}
	if m, ok := result["memory"].(map[string]any); ok {
		result["memory"] = compactArchivedMemory(m)
	}
	return jsonResult(result)
}

// compactArchivedMemory keeps the fields a caller needs to confirm which entry
// changed; the full text is one get_memory away.
func compactArchivedMemory(m map[string]any) map[string]any {
	out := map[string]any{}
	for _, f := range []string{"id", "key", "scope", "project_id", "agent_id", "archived", "version", "expires_at", "updated_at"} {
		if v, ok := m[f]; ok && v != nil {
			out[f] = v
		}
	}
	return out
}
