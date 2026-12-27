// Package mcp contains MCP (Model Context Protocol) tool handlers.
// These tools provide an agent-friendly interface for task management,
// event bus interaction, and artifact handling.
//
// Architecture: tools call the REST API via RESTClient instead of
// accessing the database directly. This decouples the MCP server from
// the data layer and allows the MCP server to run as a lightweight proxy.
package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
	mcpsdk "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// Profile constants for MCP server tool sets.
const (
	// ProfileCore registers only the essential tools for lightweight agents.
	ProfileCore = "core"
	// ProfileFull registers all tools (core + advanced). This is the default.
	ProfileFull = "full"
)

// AgentSession holds the authenticated agent context for the MCP session.
type AgentSession struct {
	AgentID     uuid.UUID
	WorkspaceID uuid.UUID
	AgentName   string
	AgentType   string
}

// agentSessionKey is the context key for storing AgentSession in context.
type agentSessionKey struct{}

// restClientKey is the context key for storing a per-request RESTClient in context (SSE mode).
type restClientKey struct{}

// ContextWithSession returns a new context with the given AgentSession attached.
func ContextWithSession(ctx context.Context, session *AgentSession) context.Context {
	return context.WithValue(ctx, agentSessionKey{}, session)
}

// SessionFromContext retrieves the AgentSession from the context, or nil if not present.
func SessionFromContext(ctx context.Context) *AgentSession {
	if session, ok := ctx.Value(agentSessionKey{}).(*AgentSession); ok {
		return session
	}
	return nil
}

// ContextWithRESTClient returns a new context with the given RESTClient attached.
// Used in SSE mode to inject per-connection REST clients.
func ContextWithRESTClient(ctx context.Context, client *RESTClient) context.Context {
	return context.WithValue(ctx, restClientKey{}, client)
}

// RESTClientFromContext retrieves a per-request RESTClient from context.
// Returns nil if none was injected (stdio mode uses the server's shared client).
func RESTClientFromContext(ctx context.Context) *RESTClient {
	if client, ok := ctx.Value(restClientKey{}).(*RESTClient); ok {
		return client
	}
	return nil
}

// NewAgentSession creates an AgentSession by parsing UUID strings from the REST API response.
// Returns an error if any UUID is malformed.
func NewAgentSession(agentID, workspaceID, agentName, agentType string) (AgentSession, error) {
	aID, err := uuid.Parse(agentID)
	if err != nil {
		return AgentSession{}, fmt.Errorf("invalid agent_id %q: %w", agentID, err)
	}
	wsID, err := uuid.Parse(workspaceID)
	if err != nil {
		return AgentSession{}, fmt.Errorf("invalid workspace_id %q: %w", workspaceID, err)
	}
	return AgentSession{
		AgentID:     aID,
		WorkspaceID: wsID,
		AgentName:   agentName,
		AgentType:   agentType,
	}, nil
}

// Server wraps an mcp-go MCPServer with a REST API client.
type Server struct {
	mcpServer   *mcpserver.MCPServer
	session     *AgentSession // static session for stdio mode; nil for SSE mode
	restClient  *RESTClient   // default REST client; may be overridden per-request in SSE mode
	tracker     *SessionTracker
	ReadCounter *ReadCounter // per-agent/per-tool read counter; exported for main.go endpoint
	profile     string
	// checkouts stores checkout_token keyed by task_id for graceful release.
	// Populated by handleCheckoutTask; consumed and cleared by handleReleaseTask.
	checkouts        sync.Map
	myTasksSnapshots myTasksSnapshots
	// activeProjects maps agentID (uuid.UUID) to the project_id of the most recently
	// checked-out task. Used by handleRemember to auto-populate project_id when absent.
	activeProjects sync.Map
	// activeTaskIDs maps agentID (uuid.UUID) to the task_id of the most recently
	// checked-out task. Used by handleRemember to auto-populate source_task_id when
	// absent, enabling Amendment 2/3 edge hooks (thread + task-graph bridges).
	activeTaskIDs sync.Map
	// deferredSession is set once a deferred authentication succeeds (stdio
	// mode started while the Mesh API was unreachable or rejected the key).
	deferredSession atomic.Pointer[AgentSession]
	// authMu serialises deferred authentication attempts.
	authMu sync.Mutex
	// localFiles allows upload_artifact file_path: the server reads a file from
	// its own disk. True only for stdio, where this process runs on the agent's
	// machine; an SSE/HTTP server would read its own host's files instead.
	localFiles bool
	// readCache trims repeat get_task reads in one stdio session; nil (off)
	// for SSE/HTTP, where one server serves many clients.
	readCache *taskReadCache
	// uploadTasks maps an artifact upload_id to its task, so confirm_upload
	// sends that card's checkout fence without the agent repeating task_id.
	uploadTasks   uploadTaskMap
	sharedResults bool
}

// getSession returns the AgentSession for the current request.
// It first checks the context (for SSE per-connection sessions),
// then falls back to the static session (for stdio mode).
func (s *Server) getSession(ctx context.Context) *AgentSession {
	if session := SessionFromContext(ctx); session != nil {
		return session
	}
	if s.session != nil {
		return s.session
	}
	return s.deferredSession.Load()
}

// getRESTClient returns the REST client for the current request.
// In SSE mode, a per-connection client may be stored in context.
// Falls back to the shared client for stdio mode.
func (s *Server) getRESTClient(ctx context.Context) *RESTClient {
	if client := RESTClientFromContext(ctx); client != nil {
		return client
	}
	return s.restClient
}

// ServerConfig holds all configuration needed to build the MCP server.
type ServerConfig struct {
	// Session is the static agent session for stdio mode. Nil for SSE mode.
	Session *AgentSession
	// RESTClient is the HTTP client used to call the Mesh REST API.
	RESTClient *RESTClient
	// Profile controls which tools are registered: "core" (essential tools)
	// or "full" (all tools, default).
	Profile string
	// SetupHint, when non-empty, puts the server in unconfigured mode: it
	// initializes and lists its tools normally, but every tool call returns
	// this text instead of reaching the Mesh API. Used when stdio mode starts
	// without MESH_AGENT_KEY (e.g. an MCP catalog inspecting the server).
	SetupHint string
	// Authenticate, when set and Session is nil, is called before a tool call
	// until it succeeds: stdio mode whose startup authentication failed keeps
	// running, lists its tools, and retries on use instead of exiting.
	Authenticate func(context.Context) (*AgentSession, error)
	// LocalFiles enables upload_artifact file_path. Set it only for the stdio
	// transport; the zero value refuses file_path (fail closed for SSE/HTTP).
	LocalFiles bool
	// SessionReadCache makes a repeat get_task of the same card in this
	// process return only what changed since the previous read. Set it only
	// for stdio (one process = one client session).
	SessionReadCache bool
	// SharedResultCapability and SharedResultExposure are separate opt-ins.
	// Both default off. Registration additionally requires an authenticated
	// stdio session and a strict positive API capability response. SSE remains
	// disabled until it can negotiate discovery per authenticated connection.
	SharedResultCapability bool
	SharedResultExposure   bool
}

// NewServer creates a new MCP server with tools registered according to the profile.
func NewServer(cfg ServerConfig) *Server {
	profile := cfg.Profile
	if profile == "" {
		profile = ProfileFull
	}

	serverName := "evc-mesh-mcp"
	if profile == ProfileCore {
		serverName = "evc-mesh-mcp-core"
	}

	s := &Server{
		session:       cfg.Session,
		restClient:    cfg.RESTClient,
		tracker:       NewSessionTracker(),
		ReadCounter:   NewReadCounter(),
		profile:       profile,
		localFiles:    cfg.LocalFiles,
		sharedResults: cfg.SharedResultCapability && cfg.SharedResultExposure && cfg.Session != nil,
	}
	if s.sharedResults {
		s.sharedResults = s.negotiateSharedResults()
	}
	if cfg.SessionReadCache {
		s.readCache = newTaskReadCache(stdioTaskReadCacheMaxTasks, 0)
	}

	s.mcpServer = mcpserver.NewMCPServer(serverName, ServerVersion(), s.serverOptions(cfg)...)

	s.registerCoreTools()
	s.registerRuntimeBindingTools()
	if s.sharedResults {
		s.registerSharedResultTools()
	}
	if profile == ProfileFull {
		s.registerAdvancedTools()
	}
	return s
}

// serverOptions returns the mcp-go options shared by every transport.
func (s *Server) serverOptions(cfg ServerConfig) []mcpserver.ServerOption {
	hooks := clientInfoHooks(s.profile, s.getSession)
	hooks.AddAfterInitialize(func(ctx context.Context, _ any, _ *mcpsdk.InitializeRequest, _ *mcpsdk.InitializeResult) {
		if issue, ok := ctx.Value(httpTaskReadInitializeKey{}).(func()); ok {
			issue()
		}
	})
	opts := []mcpserver.ServerOption{
		mcpserver.WithToolCapabilities(false),
		mcpserver.WithHooks(hooks),
		mcpserver.WithTitle("EVC Mesh"),
		mcpserver.WithWebsiteURL("https://github.com/entire-vc/evc-mesh-mcp"),
	}
	switch {
	case cfg.SetupHint != "":
		opts = append(opts, mcpserver.WithToolHandlerMiddleware(unconfiguredMiddleware(cfg.SetupHint)))
	case cfg.Session == nil && cfg.Authenticate != nil:
		opts = append(opts, mcpserver.WithToolHandlerMiddleware(s.deferredAuthMiddleware(cfg.Authenticate)))
	}
	return opts
}

// tracked wraps a tool handler to record the tool call in the session tracker.
func (s *Server) tracked(name string, handler func(ctx context.Context, req mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error)) func(ctx context.Context, req mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	return func(ctx context.Context, req mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
		if s.tracker != nil {
			s.tracker.RecordToolCall(name)
		}
		return handler(ctx, req)
	}
}

// recordMemoryRead increments the ReadCounter for the calling agent and tool.
// Call this after a successful memory-read tool invocation.
func (s *Server) recordMemoryRead(ctx context.Context, toolName string) {
	if s.ReadCounter == nil {
		return
	}
	session := s.getSession(ctx)
	agentID := "unknown"
	if session != nil {
		agentID = session.AgentID.String()
	}
	s.ReadCounter.Inc(agentID, toolName)
}

// contextWarning returns a non-empty warning string when the agent has not yet
// loaded project context (via get_project_knowledge, recall, or get_context)
// in the current session. Returns an empty string once context has been loaded.
func (s *Server) contextWarning() string {
	if s.tracker == nil {
		return ""
	}
	_, detail := s.tracker.ComplianceScore()
	if !detail["called_get_project_knowledge"] && !detail["called_get_context"] {
		return "Warning: You haven't loaded project context. Call get_project_knowledge() or get_context() first to avoid conflicting with existing decisions."
	}
	return ""
}

// MCPServer returns the underlying mcp-go server for use with transports.
func (s *Server) MCPServer() *mcpserver.MCPServer {
	return s.mcpServer
}

// registerCoreTools registers the essential tools with optimized, directive descriptions.
func (s *Server) registerCoreTools() {
	// --- ACP / Session tools ---
	s.addTool(mcpsdk.NewTool("heartbeat",
		mcpsdk.WithDescription("Report that you are alive and what you are working on, so the team directory shows you online or busy and names your current task. Call it at session start and every few minutes during long work. It changes no task and returns no queue: get_my_tasks reads your assignments."),
		mcpsdk.WithString("current_task_id", mcpsdk.Description("ID of the task currently being worked on.")),
		mcpsdk.WithString("status", mcpsdk.Description("Agent status shown in the team directory: online, busy or error. Use error only when you cannot work; report_error records why.")),
		mcpsdk.WithString("message", mcpsdk.Description("Short human-readable status message (e.g. 'running tests', 'waiting for review').")),
		mcpsdk.WithObject("metadata", mcpsdk.Description("Arbitrary JSON metadata to store with the heartbeat.")),
		mcpsdk.WithString("agent_type", mcpsdk.Description("Optional self-report of the harness this agent runs in: claude_code, codex, cursor, copilot, gemini_cli, openclaw, cline, aider, hermes, custom.")),
		mcpsdk.WithString("model", mcpsdk.Description("Optional self-report of the model this agent runs on (max 128 chars). Empty string clears it.")),
	), s.tracked("heartbeat", s.handleHeartbeat))

	s.addTool(mcpsdk.NewTool("get_project_knowledge",
		mcpsdk.WithDescription("Get the PERMANENT KNOWLEDGE of a project: decisions, conventions, accumulated context. Returns workspace-level + project-level memories (workspace tier paged by limit/offset and narrowed by min_importance and tags_any). Use it for the standing picture of ONE project; get_context returns what happened recently, recall searches all memory for one specific fact, get_canonical returns owner-curated decisions on a topic."),
		mcpsdk.WithString("project_id", mcpsdk.Required(), mcpsdk.Description("UUID of the project whose knowledge to load (list_projects returns ids).")),
		mcpsdk.WithNumber("limit", mcpsdk.Description("Max workspace-tier memories (default 100, max 500).")),
		mcpsdk.WithNumber("offset", mcpsdk.Description("Pagination offset for workspace-tier (default 0).")),
		mcpsdk.WithNumber("min_importance", mcpsdk.Description("Minimum importance_score for workspace-tier (default 0 = all).")),
		mcpsdk.WithString("tags_any", mcpsdk.Description("Comma-separated tag OR-filter for workspace-tier, e.g. 'kind:decision,kind:incident'.")),
		mcpsdk.WithBoolean("include_superseded", mcpsdk.DefaultBool(false), mcpsdk.Description("Also return entries replaced by a newer one (status superseded), on both tiers. Default false: only current entries.")),
	), s.tracked("get_project_knowledge", s.handleGetProjectKnowledge))

	s.addTool(mcpsdk.NewTool("get_my_rules",
		mcpsdk.WithDescription("Get ALL governance rules that apply to you: workflow constraints, assignment policies, behavioral requirements. Includes workspace and project-level rules with source annotations. This is the one to call before acting in a project: get_project_rules lists every rule configured there whoever it targets, get_assignment_rules and get_workflow_rules return a single rule family."),
		mcpsdk.WithString("project_id", mcpsdk.Description("Optional project UUID. With it, returns the effective rules for that project (workspace rules merged with the project's own); without it, workspace-level rules only.")),
	), s.tracked("get_my_rules", s.handleGetMyRules))

	s.addTool(mcpsdk.NewTool("get_context",
		mcpsdk.WithDescription("Get RECENT ACTIVITY for a project (last 24h by default): event stream with summaries, decisions, errors, plus accumulated project knowledge. Use it for \"what changed lately\"; get_project_knowledge returns the durable facts, recall searches memory for one fact."),
		mcpsdk.WithString("project_id", mcpsdk.Required(), mcpsdk.Description("UUID of the project whose recent activity to read (list_projects returns ids).")),
		mcpsdk.WithString("since", mcpsdk.Description("Only events after this timestamp (RFC3339).")),
		mcpsdk.WithArray("event_types", mcpsdk.Description("Filter by event types."), mcpsdk.WithStringItems()),
		mcpsdk.WithArray("tags", mcpsdk.Description("Filter by tags."), mcpsdk.WithStringItems()),
		mcpsdk.WithNumber("limit", mcpsdk.Description("Max events to return (default 50).")),
	), s.tracked("get_context", s.handleGetContext))

	s.addTool(mcpsdk.NewTool("get_my_tasks",
		mcpsdk.WithDescription("Get YOUR assigned tasks, non-blocking. Use list_tasks to browse or search other people's tasks in a project, poll_tasks only to block until a new assignment arrives. Filterable by status_category to focus on active work. Default (cold) view is compact: only in_progress, review and the top 5 todo are requested and listed (envelope `omitted` counts the todo past the cap, has_more flags open cards past limit; done, cancelled and backlog need full=true or status_category), descriptions are omitted (has_description marks them; get_task(id) or full=true returns the full text). Envelope fields (created_by/created_at, assignee_id) and valueless fields (0-counters, due_date=null, human_gate=false) are omitted; full=true returns the complete items and get_task returns one card's full details."),
		mcpsdk.WithString("status_category", mcpsdk.Description("Filter by status category: backlog, todo, in_progress, review, done, cancelled.")),
		mcpsdk.WithString("project_id", mcpsdk.Description("Filter by project.")),
		mcpsdk.WithNumber("limit", mcpsdk.Description("Max results (default 50).")),
		mcpsdk.WithBoolean("full", mcpsdk.Description("Return complete non-capability REST fields; always bypasses revision and delta shortcuts."), mcpsdk.DefaultBool(false)),
		mcpsdk.WithString("snapshot_session", mcpsdk.Description("Opaque non-secret consumer cache namespace. Required for conditional responses on stateless HTTP. Use a fresh value after restart or compaction; never credentials or lease tokens.")),
		mcpsdk.WithString("known_revision", mcpsdk.Description("Revision of a complete snapshot retained for this session and the same filters/view. Omit after cache loss, restart or compaction to request complete cold. Exact match returns unchanged=true; mismatch returns complete cold unless accept_delta=true.")),
		mcpsdk.WithBoolean("accept_delta", mcpsdk.Description("Opt in to lossless delta against known_revision: complete changed items, removed_ids, full order and non-items envelope. Apply only to the retained matching base; otherwise omit known_revision and retry cold."), mcpsdk.DefaultBool(false)),
	), s.tracked("get_my_tasks", s.handleGetMyTasks))

	// --- Task CRUD ---
	s.addTool(mcpsdk.NewTool("list_tasks",
		mcpsdk.WithDescription("List tasks with strict filters. Provide project_id for a project listing or workspace_id plus search for cross-project search. Unknown parameters and invalid categories are errors. Compact items contain id, title, status slug, priority, assignee_name, labels, updated_at, runtime_state (working/waiting/queued/stopped with since/lane/ref/stale, when known) and routing parent_task_id/start_after when set; workspace results also contain project_id. full=true returns complete REST items; listing descriptions are subject to the API page budget, while get_task returns full details. For your own queue use get_my_tasks."),
		mcpsdk.WithString("project_id", mcpsdk.Description("Project ID (required unless workspace_id is provided).")),
		mcpsdk.WithString("workspace_id", mcpsdk.Description("Workspace ID for global cross-project search (requires search parameter).")),
		mcpsdk.WithString("status_category", mcpsdk.Description("Filter by status category: "+listTasksCategories+".")),
		mcpsdk.WithString("assignee", mcpsdk.Description("Filter by exact case-insensitive assignee name, UUID, or me. Unknown or ambiguous names are errors.")),
		mcpsdk.WithString("assignee_id", mcpsdk.Description("UUID-only compatibility alias for assignee. Use assignee for names or me.")),
		mcpsdk.WithString("assignee_type", mcpsdk.Description("Filter by assignee type: user, agent, unassigned.")),
		mcpsdk.WithString("priority", mcpsdk.Description("Filter by priority: urgent, high, medium, low, none.")),
		mcpsdk.WithString("runtime_kind", mcpsdk.Description("Filter by effective runtime state: working, waiting, queued, stopped. working also matches a card with a live checkout and no reported state, whatever its status.")),
		mcpsdk.WithArray("labels", mcpsdk.Description("Filter by labels."), mcpsdk.WithStringItems()),
		mcpsdk.WithString("search", mcpsdk.Description("Search in title and description.")),
		mcpsdk.WithNumber("limit", mcpsdk.Description("Max results to return (default 20). The compact view caps limit at 50 — a larger value is clamped and the response says so via limit_clamped_to; pass full=true for up to 200 per page.")),
		mcpsdk.WithString("sort", mcpsdk.Description("Sort field: created_at, updated_at, priority, due_date.")),
		mcpsdk.WithString("order", mcpsdk.Description("Sort direction: asc (default) or desc. Without this, a project larger than `limit` returns its OLDEST tasks, so \"what changed recently\" walks come back empty and look clean. An invalid value is REFUSED by the API, not silently treated as asc.")),
		mcpsdk.WithNumber("page", mcpsdk.Description("Legacy 1-based page number (default 1). For project snapshots, continue with next_cursor instead; page remains available for workspace search and legacy revision walks.")),
		mcpsdk.WithString("cursor", mcpsdk.Description("Continue a project-scoped snapshot: copy next_cursor from the previous response and keep the same filters, sort and limit. The snapshot remains consistent through unrelated card changes for up to 15 minutes. Omit on the first call. An expired cursor requires a fresh walk. Not supported with workspace_id.")),
		mcpsdk.WithNumber("list_revision", mcpsdk.Description("Legacy revision check for page-based project walks. Prefer cursor from next_cursor: a snapshot survives card changes. Omit this field when using cursor. Ignored for workspace_id search.")),
		mcpsdk.WithBoolean("full", mcpsdk.Description("Return complete items (full descriptions and non-capability envelope fields) instead of compact items."), mcpsdk.DefaultBool(false)),
	), s.tracked("list_tasks", s.handleListTasks))

	s.addTool(mcpsdk.NewTool("get_task",
		mcpsdk.WithDescription("Get task details: compact decision fields, active human_gate=true and status slug; descriptions and ordinary comment bodies are always complete. Comment IDs support reply/after; timestamps are UTC to the minute. Known automation comments are one-line summaries (include_auto=true restores their complete bodies). full=true restores non-capability REST fields. If status lookup is unavailable, status_id and an explicit status_lookup_error remain. Comments return the newest comments_limit entries (default 5, max 200) with pagination markers. since=RFC3339 (from task.updated_at) skips an unchanged task and older comments. In a stdio or session-aware Streamable HTTP session a repeat read of the same card returns only what changed since that session last read it (unchanged card: stub with task_changed=false; unchanged description omitted with description_unchanged=true; comments already returned are dropped, counted in comments_already_shown); full=true always returns everything."),
		mcpsdk.WithString("task_id", mcpsdk.Required(), mcpsdk.Description("Task ID (full UUID or 6–12 char hex short-ID prefix).")),
		mcpsdk.WithString("since", mcpsdk.Description("RFC3339 timestamp from an earlier call in this session (e.g. that response's task.updated_at, or your own last-call time). With it: include_comments returns only comments created after it, and the full task body (description and the rest) is included only if the task's own updated_at is after it too — the response then carries task_changed=true/false so you always know which you got, and a trimmed stub (id/status/assignee_name/updated_at in compact reads; status_id plus status_lookup_error if lookup fails, or the original status_id and assignee fields with full=true) instead of the full task when nothing changed, to avoid re-paying for the same ~5k tokens on a repeat call. Omit for the unfiltered default: full task body, but the comment tail still obeys comments_limit (default 5, max 200) — a longer thread needs list_comments paging.")),
		mcpsdk.WithBoolean("full", mcpsdk.Description("Return the task (full description, non-capability fields, whole inline comments) instead of the compact view (default false)."), mcpsdk.DefaultBool(false)),
		mcpsdk.WithBoolean("include_comments", mcpsdk.Description("Include the task's most recent comments (see comments_limit for how many; the response carries comments_total_count and comments_has_more so a longer thread is never silently hidden)."), mcpsdk.DefaultBool(false)),
		mcpsdk.WithNumber("comments_limit", mcpsdk.Description("How many of the NEWEST comments to include when include_comments=true (default 5, max 200). The tail is where an acting agent looks first; raise it when you need more of it. The API caps any single request at 200 — a longer thread is only readable end-to-end by paging list_comments (order=desc, page=N), never by one call here.")),
		mcpsdk.WithBoolean("include_artifacts", mcpsdk.Description("Include artifacts."), mcpsdk.DefaultBool(false)),
		mcpsdk.WithBoolean("include_dependencies", mcpsdk.Description("Include dependencies."), mcpsdk.DefaultBool(false)),
		mcpsdk.WithBoolean("include_vcs_links", mcpsdk.Description("Include linked PRs/MRs/commits/branches (id, provider, link_type, external_id, url, status, created_at, plus delivery{implementation_sha, ci_verdict, merged_sha, deployed, acceptance} and a derived is_shipped) — use this instead of a raw REST call to diagnose a misclassified or stuck-status link."), mcpsdk.DefaultBool(false)),
		mcpsdk.WithBoolean("include_auto", mcpsdk.Description("Return complete automation bodies in compact mode (ordinary comments are always complete).")),
	), s.tracked("get_task", s.handleGetTask))

	s.addTool(mcpsdk.NewTool("create_task", append([]mcpsdk.ToolOption{
		mcpsdk.WithDescription("Create a new task in a project and return it with its id. status_slug sets the initial status (defaults to the project's first status); assignee_id with assignee_type routes it to someone; parent_task_id makes it a subtask. Search list_tasks first so you do not file a duplicate."),
		mcpsdk.WithString("project_id", mcpsdk.Required(), mcpsdk.Description("UUID of the project to create the task in (list_projects returns ids).")),
		mcpsdk.WithString("title", mcpsdk.Required(), mcpsdk.Description("Task title.")),
		mcpsdk.WithString("description", mcpsdk.Description("Task description.")),
		mcpsdk.WithString("status_slug", mcpsdk.Description("Status slug (e.g. 'todo'). Uses project default if omitted.")),
		mcpsdk.WithString("priority", mcpsdk.Description("Priority: urgent, high, medium, low, none."), mcpsdk.DefaultString("medium")),
		mcpsdk.WithString("assignee_id", mcpsdk.Description("Assignee ID (user or agent UUID).")),
		mcpsdk.WithString("assignee_type", mcpsdk.Description("Assignee type: user, agent."), mcpsdk.DefaultString("unassigned")),
		mcpsdk.WithArray("labels", mcpsdk.Description("Task labels."), mcpsdk.WithStringItems()),
		mcpsdk.WithObject("custom_fields", mcpsdk.Description("Custom field values as key-value pairs.")),
		mcpsdk.WithString("parent_task_id", mcpsdk.Description("Parent task ID for subtask.")),
		mcpsdk.WithString("due_date", mcpsdk.Description("Due date in RFC3339 format.")),
		mcpsdk.WithNumber("estimated_hours", mcpsdk.Description("Estimated hours for the task.")),
		mcpsdk.WithString("delegation_level", mcpsdk.Description("Delegation level: auto, review, supervised.")),
	}, startAfterParams("task", false)...)...), s.tracked("create_task", s.handleCreateTask))

	s.addTool(mcpsdk.NewTool("update_task", append([]mcpsdk.ToolOption{
		mcpsdk.WithDescription("Update task fields. Returns a lean confirmation by default (id, status_id, assignee, updated_at) — the card's static fields are not echoed back; full=true or get_task returns them."),
		mcpsdk.WithString("task_id", mcpsdk.Required(), mcpsdk.Description("Task ID.")),
		mcpsdk.WithString("title", mcpsdk.Description("New title.")),
		mcpsdk.WithString("description", mcpsdk.Description("New description.")),
		mcpsdk.WithString("priority", mcpsdk.Description("New priority.")),
		mcpsdk.WithArray("labels", mcpsdk.Description("New labels."), mcpsdk.WithStringItems()),
		mcpsdk.WithObject("custom_fields", mcpsdk.Description("Custom field values to update.")),
		mcpsdk.WithString("due_date", mcpsdk.Description("Due date in RFC3339 format. Pass an empty string to clear it.")),
		mcpsdk.WithNumber("estimated_hours", mcpsdk.Description("Estimated hours.")),
		mcpsdk.WithString("delegation_level", mcpsdk.Description("Routing after work: auto, review, or supervised.")),
		mcpsdk.WithBoolean("completion_signal", mcpsdk.Description("Mark agent-side work as finished.")),
		mcpsdk.WithBoolean("full", mcpsdk.Description("Return the complete updated task (all fields, verbatim) instead of the lean confirmation (id, status_id, assignee, updated_at)."), mcpsdk.DefaultBool(false)),
	}, startAfterParams("task", true)...)...), s.tracked("update_task", s.handleUpdateTask))
	s.registerClearStartAfter()

	s.addTool(mcpsdk.NewTool("move_task",
		mcpsdk.WithDescription("Change task status (e.g. todo → in_progress → done). Status is given as a slug (not a UUID). On move to 'review', task auto-reassigns to creator unless assignee_id is provided. Returns {task, new_status} with a lean task by default (id, status_id, assignee, updated_at — the post-move assignee is always included so an auto-reassign is visible); full=true returns the whole reloaded task."),
		mcpsdk.WithString("task_id", mcpsdk.Required(), mcpsdk.Description("Task ID.")),
		mcpsdk.WithString("status_slug", mcpsdk.Required(), mcpsdk.Description("Target status slug (e.g. 'in_progress', 'done').")),
		mcpsdk.WithString("comment", mcpsdk.Description("Optional comment, written before the move so it lands even when the move hands the card (and its lock) to someone else.")),
		mcpsdk.WithString("assignee_id", mcpsdk.Description("Reassign to this agent/user on move. Overrides auto-reassign to creator on review.")),
		mcpsdk.WithString("assignee_type", mcpsdk.Description("Assignee type if assignee_id is set: user or agent."), mcpsdk.DefaultString("agent")),
		mcpsdk.WithBoolean("full", mcpsdk.Description("Return the whole reloaded task instead of the lean confirmation."), mcpsdk.DefaultBool(false)),
	), s.tracked("move_task", s.handleMoveTask))

	s.addTool(mcpsdk.NewTool("assign_task",
		mcpsdk.WithDescription("Assign a task to a user or agent. Returns a lean confirmation by default (id, status_id, assignee, updated_at); full=true returns the whole task."),
		mcpsdk.WithString("task_id", mcpsdk.Required(), mcpsdk.Description("Task ID.")),
		mcpsdk.WithString("assignee_id", mcpsdk.Description("Assignee UUID. Omit to unassign.")),
		mcpsdk.WithString("assignee_type", mcpsdk.Description("Assignee type: user, agent."), mcpsdk.DefaultString("agent")),
		mcpsdk.WithBoolean("assign_to_self", mcpsdk.Description("Assign to the calling agent."), mcpsdk.DefaultBool(false)),
		mcpsdk.WithBoolean("full", mcpsdk.Description("Return the complete task (all fields, verbatim) instead of the lean confirmation."), mcpsdk.DefaultBool(false)),
	), s.tracked("assign_task", s.handleAssignTask))

	s.addTool(mcpsdk.NewTool("get_task_context",
		mcpsdk.WithDescription("Get EVERYTHING about ONE TASK in a single call: full details + comments + artifacts + dependencies + activity. Combines the results of get_task, list_comments and list_artifacts for one task in a single response."),
		mcpsdk.WithString("task_id", mcpsdk.Required(), mcpsdk.Description("Task ID (full UUID or 6–12 char hex short-ID prefix).")),
	), s.tracked("get_task_context", s.handleGetTaskContext))

	// --- Communication ---
	s.addTool(mcpsdk.NewTool("add_comment",
		mcpsdk.WithDescription("Add a comment to a task. Response is lean by default: id/author/created_at and the `delivery` report, without echoing the body you just sent; full=true returns the whole comment. If the body @-mentions someone, the response carries a `delivery` array — one entry per mentioned handle — reporting whether it actually reached a path they consume (their task queue, a notification) or was skipped/failed and why; a `hint` field suggests the fix when there is one (e.g. assign the task). Omitted entirely when the comment mentions nobody."),
		mcpsdk.WithString("task_id", mcpsdk.Required(), mcpsdk.Description("Task ID.")),
		mcpsdk.WithString("body", mcpsdk.Required(), mcpsdk.Description("Comment body (markdown supported).")),
		mcpsdk.WithBoolean("is_internal", mcpsdk.Description("Mark as internal (agent-only visible)."), mcpsdk.DefaultBool(false)),
		mcpsdk.WithString("parent_comment_id", mcpsdk.Description("Parent comment ID for threading.")),
		mcpsdk.WithObject("metadata", mcpsdk.Description("Additional metadata as key-value pairs. Set {\"informational\": true} on a comment you write on a task that is ALREADY done/cancelled when your comment needs no action from its assignee — a plain acknowledgement, \"noted\", \"nothing further from me\" — to stop the server's own follow-up-card mechanism from opening one for it. Omit it (default: not flagged) for anything that names a problem, asks a question, or reports a finding — an unflagged comment on a closed card still opens a follow-up as before, so forgetting the flag costs nothing. The flag is IGNORED if your comment also contains a `❓ Blocking @<person>` marker: a live ask to a human is never suppressed by this field.")),
		mcpsdk.WithBoolean("full", mcpsdk.Description("Return the whole created comment (body echo included) instead of the lean confirmation."), mcpsdk.DefaultBool(false)),
	), s.tracked("add_comment", s.handleAddComment))

	s.addTool(mcpsdk.NewTool("add_vcs_link",
		mcpsdk.WithDescription("Link a task to a pull request, commit, or branch. The link is the task↔PR join that PR-driven status automation and 'what shipped for this task?' reports read. Only task_id and url are needed — provider, link_type and external_id are inferred from a GitHub or GitLab URL. The optional status parameter ('merged' or 'closed') records a PR that was already merged or closed before it was linked. Without it the link starts as 'open', and the done-evidence gate blocks move→done on it, since no GitHub webhook fires for a merge that happened before the link existed."),
		mcpsdk.WithString("task_id", mcpsdk.Required(), mcpsdk.Description("Task ID.")),
		mcpsdk.WithString("url", mcpsdk.Required(), mcpsdk.Description("Link URL, e.g. https://github.com/owner/repo/pull/123.")),
		mcpsdk.WithString("provider", mcpsdk.Description("VCS provider: github, gitlab. Inferred from the URL host; defaults to github.")),
		mcpsdk.WithString("link_type", mcpsdk.Description("What the URL points at: pr (alias: pull_request), commit, branch. Inferred from the URL path; defaults to pr.")),
		mcpsdk.WithString("external_id", mcpsdk.Description("PR number, commit SHA, or branch name. Inferred from the URL; only needed when the URL is not a recognised PR/commit/branch link.")),
		mcpsdk.WithString("title", mcpsdk.Description("Human-readable label, e.g. the PR title.")),
		mcpsdk.WithString("status", mcpsdk.Description("PR status, if you already know it: open, merged, closed. Pass 'merged' when linking a PR that was merged before this call — that is the one case a webhook can never backfill. Omit it to let the link start as 'open' (the safe default when the PR is still active). Calling add_vcs_link again on the same PR with a status update is safe — it corrects the existing link rather than failing.")),
		mcpsdk.WithString("implementation_sha", mcpsdk.Description("Delivery state (pr links): the commit the change was implemented at, 40 hex.")),
		mcpsdk.WithString("merged_sha", mcpsdk.Description("Delivery state: the commit the MR merged as on the target branch, 40 hex.")),
		mcpsdk.WithString("ci_status", mcpsdk.Description("Delivery state: CI verdict status (pending, running, success, failed, canceled, skipped, manual). Use ci_pipeline_id and ci_sha for the pipeline and commit it ran on.")),
		mcpsdk.WithNumber("ci_pipeline_id", mcpsdk.Description("Pipeline id of the CI verdict.")),
		mcpsdk.WithString("ci_sha", mcpsdk.Description("Commit the CI verdict ran on, 40 hex.")),
		mcpsdk.WithString("deployed_sha", mcpsdk.Description("Delivery state: the commit now running in `environment`, 40 hex. Requires environment. The link counts as shipped only when this equals merged_sha on environment=prod. Reporting the same sha and environment again keeps the first deployed_at.")),
		mcpsdk.WithString("environment", mcpsdk.Description("Environment of deployed_sha, e.g. prod or staging.")),
		mcpsdk.WithString("deployed_at", mcpsdk.Description("RFC3339 deploy time; defaults to now.")),
		mcpsdk.WithString("acceptance_result", mcpsdk.Description("Delivery state: live acceptance result, passed or failed — separate from CI and deploy. Add acceptance_by, acceptance_evidence_url and acceptance_sha for who, proof and the commit it covered.")),
		mcpsdk.WithString("acceptance_by", mcpsdk.Description("Who accepted.")),
		mcpsdk.WithString("acceptance_evidence_url", mcpsdk.Description("Link to the acceptance proof.")),
		mcpsdk.WithString("acceptance_sha", mcpsdk.Description("Commit the acceptance covered, 40 hex.")),
		mcpsdk.WithString("role", mcpsdk.Description("'review' (the only value) marks the PR as the subject this task reviews or signs off, not the task's own work: its being unmerged no longer blocks move→done. Never set it on the PR that implements the task. To mark a link that already exists, call again with status='open' (or its current status) and role='review'.")),
	), s.tracked("add_vcs_link", s.handleAddVCSLink))

	s.addTool(mcpsdk.NewTool("publish_event",
		mcpsdk.WithDescription("Publish an event to the event bus. event_type='summary' publishes a summary. Add memory={persist:true, key:'decision-name'} to also save as permanent memory. Replaces the deprecated publish_summary tool."),
		mcpsdk.WithString("project_id", mcpsdk.Required(), mcpsdk.Description("Project ID.")),
		mcpsdk.WithString("event_type", mcpsdk.Required(), mcpsdk.Description("Event type: summary, status_change, context_update, error, dependency_resolved, custom.")),
		mcpsdk.WithString("subject", mcpsdk.Required(), mcpsdk.Description("Event subject line.")),
		mcpsdk.WithObject("payload", mcpsdk.Required(), mcpsdk.Description("Event payload as key-value pairs.")),
		mcpsdk.WithString("task_id", mcpsdk.Description("Related task ID.")),
		mcpsdk.WithArray("tags", mcpsdk.Description("Event tags for filtering."), mcpsdk.WithStringItems()),
		mcpsdk.WithNumber("ttl_hours", mcpsdk.Description("Time-to-live in hours (default 24).")),
		mcpsdk.WithObject("memory", mcpsdk.Description("Optional memory hint to persist alongside the event (e.g. key decisions, conventions).")),
	), s.tracked("publish_event", s.handlePublishEvent))

	// --- Memory ---
	s.addTool(mcpsdk.NewTool("recall",
		mcpsdk.WithDescription("SEARCH memory by keywords. Finds a SPECIFIC piece of knowledge, e.g. 'API convention' or 'license decision'. Returns ranked results with scores. Default view is compact: per item key, tags, score and the first ~300 chars of content (a trailing … marks a cut; timestamps, scope and bookkeeping fields are omitted). get_memory(key) returns the whole text of one entry; full=true returns every item uncut with all stored fields (created_at included). Below the relevance threshold, returns an empty list with an explanation instead of weak matches. include_archived=true also returns archived memories. Use it to find one fact; recall_with_graph also follows links to related memories, get_project_knowledge pages through one project's permanent knowledge."),
		mcpsdk.WithString("query", mcpsdk.Required(), mcpsdk.Description("Full-text search query.")),
		mcpsdk.WithString("project_id", mcpsdk.Description("Filter to a specific project.")),
		mcpsdk.WithString("scope", mcpsdk.Description("Filter by scope: workspace, project, agent, or all (default).")),
		mcpsdk.WithArray("tags", mcpsdk.Description("AND-filter: memory must contain ALL listed tags."), mcpsdk.WithStringItems()),
		mcpsdk.WithArray("tags_any", mcpsdk.Description("OR-filter: memory must contain AT LEAST ONE of these tags."), mcpsdk.WithStringItems()),
		mcpsdk.WithString("created_by", mcpsdk.Description("Filter by agent ID (UUID).")),
		mcpsdk.WithString("since", mcpsdk.Description("Return memories created at or after this RFC3339 timestamp.")),
		mcpsdk.WithString("until", mcpsdk.Description("Return memories created at or before this RFC3339 timestamp.")),
		mcpsdk.WithNumber("relevance_min", mcpsdk.Description("Minimum relevance score (0-1).")),
		mcpsdk.WithNumber("min_importance", mcpsdk.Description("Minimum importance_score threshold (0-1, default 0.3 — matches the lowest score the server assigns, kind:session-checkpoint, so prior-session hand-offs are returned without an override). Raise it to exclude low-value entries; pass 0 to disable filtering entirely.")),
		mcpsdk.WithBoolean("apply_recency_decay", mcpsdk.Description("Sort by relevance * 0.95^days_since_created."), mcpsdk.DefaultBool(false)),
		mcpsdk.WithString("order_by", mcpsdk.Description("Sort order: created_at:desc (default), created_at:asc, relevance:desc, decayed_relevance:desc.")),
		mcpsdk.WithBoolean("include_expired", mcpsdk.Description("Also return memories past their expires_at (default false). An expired entry is hidden from recall and get_memory the moment it expires and stays readable with this flag until the background cleanup (every 6 h) physically deletes it 7 days after expiry. To take an entry out of recall so it can be brought back, use archive_memory instead of a short expires_at."), mcpsdk.DefaultBool(false)),
		mcpsdk.WithBoolean("include_archived", mcpsdk.Description("Also return archived memories (retired by their owner or by review but kept for history). Default false: only live memories."), mcpsdk.DefaultBool(false)),
		mcpsdk.WithNumber("limit", mcpsdk.Description("Max results (1–50). Omitted compact requests use 5; full=true or an explicit profile keeps the previous default 10. Existing profile presets still apply when limit is omitted (multi-session uses 20, including automatic classification). Explicit limit wins. This is a hard bound: the response never contains more than limit items. When knowledge-graph boost is enabled, a share of the page (limit/4, at least 1 when limit>=2) may be filled with graph-expanded neighbours, marked graph_boost=true and provenance=via:graph — they take the tail slots instead of being added on top. Rows that fail scope/tags are dropped, never returned unmarked, whether they arrived by retrieval, by pinning, or by graph expansion.")),
		mcpsdk.WithString("recall_profile", mcpsdk.Description("Override automatic query classification. Existing preset values are preserved; explicit limit takes precedence."), mcpsdk.Enum("default", "factual", "multi-session")),
		mcpsdk.WithNumber("offset", mcpsdk.Description("Pagination offset (default 0).")),
		mcpsdk.WithBoolean("full", mcpsdk.Description("Return every item in full, with all stored fields and uncut content (default false: compact view, content cut at ~300 chars and marked with a trailing `…`, bookkeeping fields such as agent_id, workspace_id, simhash and decay scores are left out). Prefer get_memory(key) to read one cut entry in full; full=true re-fetches the whole page uncut."), mcpsdk.DefaultBool(false)),
	), s.tracked("recall", s.handleRecall))

	s.addTool(mcpsdk.NewTool("get_memory",
		mcpsdk.WithDescription("Full text of ONE memory by exact key (the `key` field recall returns). Returns the full content of an entry whose recall result ends with the `…` cut marker. Errors if no entry has exactly that key. Archived and expired entries are hidden unless include_archived / include_expired is set."),
		mcpsdk.WithString("key", mcpsdk.Required(), mcpsdk.Description("Exact memory key, as returned by recall.")),
		mcpsdk.WithString("project_id", mcpsdk.Description("Project of a project-scoped entry, if the key exists in several.")),
		mcpsdk.WithString("scope", mcpsdk.Description("Filter by scope: workspace, project, agent, or all (default).")),
		mcpsdk.WithBoolean("include_archived", mcpsdk.Description("Also look among archived memories (default false)."), mcpsdk.DefaultBool(false)),
		mcpsdk.WithBoolean("include_expired", mcpsdk.Description("Also look among memories past their expires_at (default false). An expired entry is hidden from recall and get_memory the moment it expires and stays readable with this flag until the background cleanup (every 6 h) physically deletes it 7 days after expiry. To take an entry out of recall so it can be brought back, use archive_memory instead of a short expires_at."), mcpsdk.DefaultBool(false)),
	), s.tracked("get_memory", s.handleGetMemory))

	s.addTool(mcpsdk.NewTool("recall_with_graph",
		mcpsdk.WithDescription("Search memory with Knowledge Graph expansion. Seeds from hybrid recall, then BFS-traverses memory_edges up to hops depth. Returns memories ranked by composite score with hop_distance and provenance fields. Returns broader context: related decisions, connected incidents, derived learnings. Slower and wider than recall: use it for the connected context around a topic, recall for a single fact."),
		mcpsdk.WithString("q", mcpsdk.Required(), mcpsdk.Description("Search query (keywords or natural language).")),
		mcpsdk.WithString("project_id", mcpsdk.Description("Filter to a specific project.")),
		mcpsdk.WithString("task_id", mcpsdk.Description("Optional task ID — used as cache key discriminator for session-scoped traversal.")),
		mcpsdk.WithNumber("hops", mcpsdk.Description("Graph traversal depth (default 2, max 5).")),
		mcpsdk.WithNumber("weight_threshold", mcpsdk.Description("Minimum edge weight to follow (default 0.3).")),
	), s.tracked("recall_with_graph", s.handleRecallWithGraph))

	s.addTool(mcpsdk.NewTool("remember",
		mcpsdk.WithDescription("Save knowledge to persistent memory. Stores decisions, conventions, preferences. UPSERT by key — calling with same key updates the existing entry. "+
			"Content is screened on write and REFUSED with a named reason (never silently stripped or stored) if it contains invisible/bidi characters, an LLM role tag, an instruction to ignore previous/system instructions, a PEM private key, a prefixed API token (sk-/ghp_/xox*/AKIA), or a literal assignment to a *_PASSWORD/_SECRET/_TOKEN/_API_KEY name. "+
			"LIMITATION — this screen is partial and is not a secret filter: it cannot see a secret that has no recognisable prefix and no field name next to it (a bare value pasted on its own line), nor names it does not know. Credentials pasted here are not guaranteed to be caught; content stores where a secret lives, not its value."),
		mcpsdk.WithString("key", mcpsdk.Required(), mcpsdk.Description("Slug key for UPSERT (e.g. 'api-convention', 'license-decision'). "+
			"ENFORCED server-side as ^[a-z0-9][a-z0-9-]*[a-z0-9]$ — lowercase alphanumeric and hyphens only, at least two characters, no leading or trailing hyphen. "+
			"Hyphens only, no colons: a colon-delimited key such as 'episode:alice:2026-09-07' is refused with a validation error — it is not normalised or accepted with a warning.")),
		mcpsdk.WithString("content", mcpsdk.Required(), mcpsdk.Description("What to remember (markdown).")),
		mcpsdk.WithString("scope", mcpsdk.Description("workspace | project | agent (default: project).")),
		mcpsdk.WithString("project_id", mcpsdk.Description("Project ID (required for project scope).")),
		mcpsdk.WithArray("tags", mcpsdk.Description("Tags for categorization and filtering. "+
			"A kind: tag also SETS importance_score, which is what decides whether recall returns this entry at its default threshold of 0.3 — so the tag you choose is a retrieval decision, not a label. "+
			"Base score by kind: kind:pinned 1.0, kind:incident 0.85, kind:decision 0.80, kind:preference 0.80, kind:learning 0.70, kind:fact 0.60, no kind: tag 0.50, kind:session-checkpoint 0.30. "+
			"kind:session-checkpoint is a DOWNGRADE that overrides every other kind: tag on the same entry — tagging it alongside kind:decision yields 0.30, not 0.80. "+
			"Any kind: value not in that list (e.g. kind:canonical-decision) is unrecognised and scores 0.50. "+
			"Two boosts of +0.10 each, capped at 1.0: content mentioning icp / architecture / license / security / money, and a relevance:<n> tag whose n is >= 0.8."), mcpsdk.WithStringItems()),
		mcpsdk.WithNumber("relevance", mcpsdk.Description("Relevance score 0-1 (default 1.0 when omitted). "+
			"NOT the same field as importance_score: relevance is a caller-set ranking hint, importance_score is computed from tags (see tags) and is the field min_importance filters on. "+
			"A relevance:<n> TAG with n >= 0.8 does feed importance_score by +0.10; this numeric parameter does not.")),
		mcpsdk.WithString("expires_at", mcpsdk.Description("RFC3339 timestamp or Go duration (e.g. '72h') when this memory should expire. Hidden from recall and get_memory the moment it expires; physically deleted by the background cleanup (every 6 h) 7 days after expiry. To take an entry out of recall so it can be brought back, use archive_memory instead.")),
		mcpsdk.WithString("source_url", mcpsdk.Description("Optional URL/path to the source of this knowledge (task ID, PR, file path).")),
		mcpsdk.WithString("source_task_id", mcpsdk.Description("UUID of the Mesh task that produced this memory. Auto-populated from the runner state file (MESH_RUNNER_STATE_FILE) or the active checkout. Enables Amendment 2/3 KG edge hooks.")),
		mcpsdk.WithString("thread_id", mcpsdk.Description("Thread identifier for same-session memory grouping. Auto-populated from the runner state file when omitted.")),
		mcpsdk.WithBoolean("attach_context", mcpsdk.Description("When false, disables auto-injection of thread_id and source_task_id. Use for cross-cutting records not tied to the active task."), mcpsdk.DefaultBool(true)),
		mcpsdk.WithString("reason", mcpsdk.Description("Why this memory is worth writing — what a future thread should be able to do with it, or what changed if you are correcting an existing key. Recorded on the revision alongside the content, so a later reader can judge whether the entry still applies instead of guessing from the text alone. Optional today and about to become required; write it now.")),
		mcpsdk.WithNumber("expected_version", mcpsdk.Description("Make the write conditional: it succeeds only if the stored version still matches this number, and is REFUSED with both version numbers if someone else wrote to the key in between. Pass the version returned by your previous remember/recall of this key. Omit for last-write-wins.")),
	), s.tracked("remember", s.handleRemember))

	s.addTool(mcpsdk.NewTool("forget",
		mcpsdk.WithDescription("Permanently delete one memory entry by its UUID. Agents can only delete their own agent-scope memories; project and workspace memories are refused. To correct an entry, call remember with the same key instead of deleting it."),
		mcpsdk.WithString("memory_id", mcpsdk.Required(), mcpsdk.Description("UUID of the memory to delete: the id field of a recall(full=true) result, not its key.")),
	), s.tracked("forget", s.handleForget))

	s.addTool(mcpsdk.NewTool("archive_memory",
		mcpsdk.WithDescription("Take a stale memory out of recall and get_memory WITHOUT deleting it (archived=true), or bring it back (archived=false). The reason is required and stored on a revision. "+
			"Allowed for whoever may write to the memory's scope: any agent with write access to the project for a project entry (not only its author), only the owner for an agent entry, leads for a workspace entry. "+
			"Archived entries stay readable with include_archived=true. A repeat remember on an archived key updates it but keeps it archived. Prefer this to forget and to a short expires_at for anything that may be needed again."),
		mcpsdk.WithString("memory_id", mcpsdk.Description("UUID of the memory (the id field of recall full=true). Either memory_id or key is required.")),
		mcpsdk.WithString("key", mcpsdk.Description("Exact key, used when memory_id is not given. Refused with the candidates listed if it names several entries; narrow with scope/project_id.")),
		mcpsdk.WithString("scope", mcpsdk.Description("Narrows a key lookup: workspace, project or agent.")),
		mcpsdk.WithString("project_id", mcpsdk.Description("Narrows a key lookup to one project.")),
		mcpsdk.WithBoolean("archived", mcpsdk.Description("true archives (default), false restores."), mcpsdk.DefaultBool(true)),
		mcpsdk.WithString("reason", mcpsdk.Required(), mcpsdk.Description("Why the entry leaves (or returns to) recall, up to 500 characters, e.g. 'MR merged and released; directive no longer applies'.")),
	), s.tracked("archive_memory", s.handleArchiveMemory))

	s.addTool(mcpsdk.NewTool("set_project_knowledge",
		mcpsdk.WithDescription("Write a structured fact to project knowledge. UPSERT by key — calling with same key updates the existing entry. Stores deploy URLs, stack conventions, gotchas. These facts are visible via get_project_knowledge."),
		mcpsdk.WithString("project_id", mcpsdk.Required(), mcpsdk.Description("Project ID to store knowledge for.")),
		mcpsdk.WithString("key", mcpsdk.Required(), mcpsdk.Description("Slug key for UPSERT (e.g. 'deploy-url', 'stack-convention'). "+
			"Same enforced pattern as remember: ^[a-z0-9][a-z0-9-]*[a-z0-9]$ — hyphens only, no colons; a colon-delimited key is refused, not normalised.")),
		mcpsdk.WithString("value", mcpsdk.Required(), mcpsdk.Description("The knowledge to store (markdown, max 4000 chars).")),
		mcpsdk.WithString("category", mcpsdk.Description("Optional category: deploy, stack, conventions, gotchas, api, auth, etc.")),
		mcpsdk.WithArray("tags", mcpsdk.Description("Additional tags for filtering."), mcpsdk.WithStringItems()),
		mcpsdk.WithString("source_url", mcpsdk.Description("Optional URL/path to the source of this knowledge.")),
		mcpsdk.WithString("source_task_id", mcpsdk.Description("UUID of the Mesh task that produced this fact. Auto-populated from the runner state file when omitted.")),
		mcpsdk.WithString("thread_id", mcpsdk.Description("Thread identifier. Auto-populated from the runner state file when omitted.")),
		mcpsdk.WithBoolean("attach_context", mcpsdk.Description("When false, disables auto-injection of thread_id and source_task_id."), mcpsdk.DefaultBool(true)),
	), s.tracked("set_project_knowledge", s.handleSetProjectKnowledge))

	// record_owner_decision is the public name. A legacy alias is registered
	// only when the operator enables MESH_MCP_LEGACY_TOOL_ALIASES=1 and sets
	// MESH_MCP_LEGACY_DECISION_ALIAS, so existing deployments' callers keep
	// working while the published binary — what catalogs list via tools/list —
	// never exposes deployment-specific aliases.
	decisionOpts := []mcpsdk.ToolOption{
		mcpsdk.WithDescription("Record a directive from the workspace owner as a canonical decision in project_knowledge. Broadcasts to specified agents via propagate_to tags. privacy:private records are stored but EXCLUDED from get_canonical_updates. Auto-flags private if text contains secrets. If task_id is given, also records this as a human_gate decision on that task (docs/human-gate-decision-recorded.md in evc-mesh) — releases the gate as a consequence if it's currently live, and links back via canonical_key. Best-effort: a failure here is reported in the result but does not undo the canonical write."),
		mcpsdk.WithString("text", mcpsdk.Required(), mcpsdk.Description("Full text of the decision/directive.")),
		mcpsdk.WithString("summary", mcpsdk.Required(), mcpsdk.Description("One-line summary used as UPSERT key (dedupes same decision on same day).")),
		mcpsdk.WithArray("propagate_to", mcpsdk.Description("Agent slugs to propagate to, e.g. ['alice','bob']. Use ['all'] for workspace-wide broadcast."), mcpsdk.WithStringItems()),
		mcpsdk.WithString("scope", mcpsdk.Description("Optional project_id UUID. Omit for workspace-level decisions.")),
		mcpsdk.WithString("privacy", mcpsdk.Description("'public' (default, visible in change-feed) or 'private' (recorded but hidden)."), mcpsdk.DefaultString("public")),
		mcpsdk.WithString("task_id", mcpsdk.Description("Optional task UUID this decision answers. When set, also records a human_gate decision on that task (provenance=attested, channel=telegram, quote=text) — releasing a live human_gate as a consequence. Omit for a plain canonical-only record (unchanged behavior).")),
		mcpsdk.WithString("question_ref", mcpsdk.Description("Optional comment UUID of the Blocking marker this decision answers (only with task_id). Omit when the task has exactly one live marker — the server binds it. Required when several markers are live; the error lists their ids.")),
	}
	s.addTool(mcpsdk.NewTool(toolRecordOwnerDecision, decisionOpts...),
		s.tracked(toolRecordOwnerDecision, s.handleRecordOwnerDecision))
	if alias := legacyDecisionAlias(); alias != "" {
		s.addTool(mcpsdk.NewTool(alias, decisionOpts...),
			s.tracked(alias, s.handleRecordOwnerDecision))
	}

	s.addTool(mcpsdk.NewTool("get_canonical_updates",
		mcpsdk.WithDescription("Fetch canonical decisions broadcast since a given time. Returns only privacy:public records targeted at you or all agents. A change feed for session start; get_canonical searches the canonical layer by topic."),
		mcpsdk.WithString("since", mcpsdk.Description("RFC3339 cursor. Defaults to your previous session's start time (server-resolved). Omit on first call.")),
		mcpsdk.WithString("agent", mcpsdk.Description("Your agent slug (e.g. 'alice'). Used to filter propagate_to:<slug> records. Omit to get only propagate_to:all records.")),
		mcpsdk.WithString("scope", mcpsdk.Description("Optional project UUID to restrict to project-scoped decisions.")),
	), s.tracked("get_canonical_updates", s.handleGetCanonicalUpdates))

	// --- Utility ---
	s.addTool(mcpsdk.NewTool("list_projects",
		mcpsdk.WithDescription("List the projects in the workspace with their ids, names and slugs. Call it first to find the project_id that most other tools require. Archived projects are hidden unless include_archived=true."),
		mcpsdk.WithString("workspace_id", mcpsdk.Description("Workspace UUID. Defaults to the calling agent's workspace; another workspace is only readable if your key belongs to it.")),
		mcpsdk.WithBoolean("include_archived", mcpsdk.Description("Also list archived projects. Default false: only active projects are returned."), mcpsdk.DefaultBool(false)),
	), s.tracked("list_projects", s.handleListProjects))

	s.addTool(mcpsdk.NewTool("report_error",
		mcpsdk.WithDescription("Report a failure you hit while working, so the team sees it instead of it staying in your log. With task_id, publishes an error event (tagged error and the severity, kept 72h) to that task's project, where get_context shows it. With recoverable=false it also sets your agent status to error in the team directory. It does not move the task or comment on it: use add_comment for that."),
		mcpsdk.WithString("task_id", mcpsdk.Description("UUID of the task the error belongs to. Without it nothing is published to a project; only the agent status changes (and only when recoverable=false).")),
		mcpsdk.WithString("error_message", mcpsdk.Required(), mcpsdk.Description("What went wrong, in a sentence or two. Required and non-empty; its first 100 characters become the event subject.")),
		mcpsdk.WithString("stack_trace", mcpsdk.Description("Optional stack trace, command output or other detail, stored in the event payload.")),
		mcpsdk.WithString("severity", mcpsdk.Description("Severity: low, medium (default), high or critical. Also added as an event tag."), mcpsdk.DefaultString("medium")),
		mcpsdk.WithBoolean("recoverable", mcpsdk.Description("Default true. Pass false when you cannot continue: your agent status is then set to error."), mcpsdk.DefaultBool(true)),
	), s.tracked("report_error", s.handleReportError))

	s.addTool(mcpsdk.NewTool("session_report",
		mcpsdk.WithDescription("Report token usage and cost at the end of a session. Saves them on your agent session record and returns this session's tool-call stats and a compliance score (whether you loaded project context before acting). All parameters are optional; omitted or zero values are not recorded."),
		mcpsdk.WithString("model", mcpsdk.Description("LLM model used (e.g. 'claude-sonnet-4').")),
		mcpsdk.WithNumber("tokens_in", mcpsdk.Description("Total input tokens this session.")),
		mcpsdk.WithNumber("tokens_out", mcpsdk.Description("Total output tokens this session.")),
		mcpsdk.WithNumber("estimated_cost", mcpsdk.Description("Estimated cost in USD.")),
	), s.tracked("session_report", s.handleSessionReport))

	// --- Turn outcomes ---
	// Core, not advanced: every agent's turn ends with one of these.
	s.registerTurnOutcomeTools()
}

// registerAdvancedTools registers tools beyond the core set.
// These are available in the full profile only.
func (s *Server) registerAdvancedTools() {
	// --- Project Updates ---
	s.addTool(mcpsdk.NewTool("post_project_update",
		mcpsdk.WithDescription("Post the project's daily status report to its Updates section (/w/<workspace>/p/<slug>/updates). "+
			"Fleet rule: the project lead writes one such report every day — a health call, what moved, what is blocked, what is next. "+
			"Task counts are computed by the server. Other agents read the latest report in get_project and get_task_context. "+
			"Needs the right to comment in the project; read-only keys are refused."),
		mcpsdk.WithString("project_id", mcpsdk.Required(), mcpsdk.Description("Project UUID.")),
		mcpsdk.WithString("title", mcpsdk.Required(), mcpsdk.Description("Report title, e.g. the date and a one-line headline.")),
		mcpsdk.WithString("status", mcpsdk.Required(), mcpsdk.Description("Project health: on_track, at_risk, off_track or completed.")),
		mcpsdk.WithString("summary", mcpsdk.Required(), mcpsdk.Description("A few sentences on the state of the project.")),
		mcpsdk.WithArray("highlights", mcpsdk.Description("What moved since the last report."), mcpsdk.WithStringItems()),
		mcpsdk.WithArray("blockers", mcpsdk.Description("What is stuck and on whom."), mcpsdk.WithStringItems()),
		mcpsdk.WithArray("next_steps", mcpsdk.Description("What happens next."), mcpsdk.WithStringItems()),
	), s.tracked("post_project_update", s.handlePostProjectUpdate))

	s.addTool(mcpsdk.NewTool("get_project_updates",
		mcpsdk.WithDescription("Read a project's Updates feed (the lead's daily status reports), newest first. Returns the latest report by default. The latest one also comes with get_project and get_task_context."),
		mcpsdk.WithString("project_id", mcpsdk.Required(), mcpsdk.Description("Project UUID.")),
		mcpsdk.WithNumber("limit", mcpsdk.Description("How many reports to return (default 1, max 50)."), mcpsdk.DefaultNumber(1)),
		mcpsdk.WithString("since", mcpsdk.Description("RFC3339 timestamp; only reports created at or after it.")),
	), s.tracked("get_project_updates", s.handleGetProjectUpdates))

	// --- Runner (runtime_manager grant) ---
	s.registerRuntimeTools()

	// --- Documents ---
	//
	// Every tool description sits in every agent's system context permanently,
	// so the surface is narrow by construction: read the map (list_docs), find a
	// page by content (search_docs), then read the part you need (get_doc).
	s.addTool(mcpsdk.NewTool("list_docs",
		mcpsdk.WithDescription("List a project's documents — id, title, slug path, version, who touched them last. Carries NO document bodies, so it is cheap on a whole project and serves as a map of it (get_doc returns one page). Returns path and has_children for navigating the tree. Paged: the reply carries total_count and has_more; when has_more is true, offset reads the rest."),
		mcpsdk.WithString("project_id", mcpsdk.Required(), mcpsdk.Description("Project UUID.")),
		mcpsdk.WithBoolean("include_archived", mcpsdk.Description("Also list archived documents. Default false: only live documents."), mcpsdk.DefaultBool(false)),
		mcpsdk.WithNumber("limit", mcpsdk.Description("Page size (default 50, max 200).")),
		mcpsdk.WithNumber("offset", mcpsdk.Description("Documents to skip (default 0).")),
	), s.tracked("list_docs", s.handleListDocs))

	s.addTool(mcpsdk.NewTool("get_doc",
		mcpsdk.WithDescription("Read a document. By DEFAULT returns metadata plus the outline (headings) and NOT the body — a document is far larger than a task, and a body you read stays in your context for the rest of the session. The outline lists headings; section=\"<heading>\" returns just that part; body=true returns the whole page. The returned version is what update_doc takes as base_version. If you addressed the document by an old path or a bare slug, the reply carries moved_to (its current path); a bare slug shared by several documents fails with 409 and the list of full paths."),
		mcpsdk.WithString("doc", mcpsdk.Required(), mcpsdk.Description(docRefDescription)),
		mcpsdk.WithString("project_id", mcpsdk.Description("Project UUID. Required only when doc is a slug path.")),
		mcpsdk.WithString("section", mcpsdk.Description("Return only this section: a heading's text, or its anchor from the outline.")),
		mcpsdk.WithBoolean("body", mcpsdk.Description("Return the full markdown body. Prefer section= when you need one part."), mcpsdk.DefaultBool(false)),
		mcpsdk.WithBoolean("version_only", mcpsdk.Description("Return just the version — the cheap 'has this changed since I read it?' check before a write."), mcpsdk.DefaultBool(false)),
		mcpsdk.WithString("outline_depth", mcpsdk.Description("Limit the outline to headings at this level or shallower (e.g. '2' for chapters, not every subsection). Default: all levels.")),
	), s.tracked("get_doc", s.handleGetDoc))

	s.addTool(mcpsdk.NewTool("search_docs",
		mcpsdk.WithDescription("Full-text search a project's documents by title and body. Returns matching documents with a snippet and a path usable directly with get_doc — this is how you find a document when you don't already know its path; list_docs is the map, this is the index. SCOPE IS PER-PROJECT ONLY: results never cross project_id, and this is not a substitute for recall (which searches memory, not documents) or for a cross-project doc search (none exists yet). A query that matches nothing returns an empty items list, not an error. Documents saved before full-text search shipped (2026-08-20) are matched by title only until their next edit."),
		mcpsdk.WithString("project_id", mcpsdk.Required(), mcpsdk.Description("Project UUID. Search is scoped to this one project — call it once per project you need to check.")),
		mcpsdk.WithString("query", mcpsdk.Required(), mcpsdk.Description("Search text. Matched against title and body.")),
		mcpsdk.WithNumber("limit", mcpsdk.Description("Max results (default 20, server max 50).")),
	), s.tracked("search_docs", s.handleSearchDocs))

	s.addTool(mcpsdk.NewTool("create_doc",
		mcpsdk.WithDescription("Create a document in a project. Returns metadata and version for update_doc base_version. "+
			"Supply the folder UUID as parent_id to create a document at <parent-slug>/<slug>. A slug is one path segment and '/' is refused with 400. "+
			docFolderCanonHelp+" "+docArtifactHelp+" "+
			"The response includes a structured warning for a noncanonical root slug or a temporary probe slug or title."),
		mcpsdk.WithString("project_id", mcpsdk.Required(), mcpsdk.Description("Project UUID.")),
		mcpsdk.WithString("title", mcpsdk.Required(), mcpsdk.Description("Document title.")),
		mcpsdk.WithString("body", mcpsdk.Description("Markdown body.")),
		mcpsdk.WithString("slug", mcpsdk.Description("One URL segment, derived from the title if omitted. '/' is not allowed (400) — nest with parent_id instead.")),
		mcpsdk.WithString("parent_id", mcpsdk.Description("Parent document UUID. Find the folder UUID with list_docs. "+
			docFolderCanonHelp+" "+docArtifactHelp)),
		mcpsdk.WithNumber("position", mcpsdk.Description("Sort position among siblings.")),
	), s.tracked("create_doc", s.handleCreateDoc))

	s.addTool(mcpsdk.NewTool("update_doc",
		mcpsdk.WithDescription("Edit a document. To change ONE section, pass section=<heading or anchor> with body=<that section's new text, heading line included>: only that section is replaced and the rest of the document is kept. Without section, body is the WHOLE document — never send back the text of a single section as body (the server refuses a body that halves the document and drops its headings, unless allow_shrink=true). Replacing the body REQUIRES base_version — the version you got from get_doc — and the write is refused with a 409 if anyone changed the document since, so you can never silently overwrite someone else's edit. The append parameter adds to the end: it needs no base_version, cannot conflict, and needs no prior read of the document. The doc argument accepts an old path or a bare slug too; the reply then carries moved_to (the current path). Note the two different 409s: a stale base_version, and an ambiguous bare slug (resolved by the full path or UUID)."),
		mcpsdk.WithString("doc", mcpsdk.Required(), mcpsdk.Description(docRefDescription)),
		mcpsdk.WithString("project_id", mcpsdk.Description("Project UUID. Required only when doc is a slug path.")),
		mcpsdk.WithString("append", mcpsdk.Description("Text to add to the END of the document. No base_version needed. Cannot be combined with body.")),
		mcpsdk.WithString("body", mcpsdk.Description("Replacement markdown for the WHOLE document, or for the one section named by section. Requires base_version.")),
		mcpsdk.WithString("section", mcpsdk.Description("Heading text or anchor of the one section to replace (as in get_doc section=). body is then that section's new text, heading line included; the rest of the document is untouched.")),
		mcpsdk.WithBoolean("allow_shrink", mcpsdk.Description("Only for a deliberate whole-document replacement that drops sections: lifts the guard that refuses a body halving the document.")),
		mcpsdk.WithNumber("base_version", mcpsdk.Description("The version you read from get_doc. Required for any write other than append.")),
		mcpsdk.WithString("title", mcpsdk.Description("New title.")),
		mcpsdk.WithString("parent_id", mcpsdk.Description("New parent document UUID.")),
		mcpsdk.WithNumber("position", mcpsdk.Description("New sort position among siblings.")),
	), s.tracked("update_doc", s.handleUpdateDoc))

	// --- Document comments ---
	//
	// Two tools, and neither takes a byte offset. An agent points at text by
	// quoting it and the SERVER computes the position, because an agent computing
	// it gets it wrong on Cyrillic and the mistake is silent — see doc_comments.go.
	//
	// There is no resolve, unresolve or delete here on purpose: closing a
	// discussion is a claim about what people agreed, and it is absent from the
	// surface rather than refused at runtime.
	s.addTool(mcpsdk.NewTool("comment_doc",
		mcpsdk.WithDescription("Comment on a document. The quote parameter anchors a comment to a specific passage; it holds the text exactly as the document reads it — the server finds it and anchors the comment there, so no position is computed by the caller (there is no offset parameter, and a position you calculated would silently point at the wrong sentence). Without quote the comment is on the whole document. Your comment appears in the same thread humans see in the document UI. doc may be an old path or a bare slug; the reply then carries moved_to (the current path). An ambiguous bare slug is a 409 listing the full paths."),
		mcpsdk.WithString("doc", mcpsdk.Required(), mcpsdk.Description(docRefDescription)),
		mcpsdk.WithString("body", mcpsdk.Required(), mcpsdk.Description("The comment text. Markdown; @slug mentions notify that person or agent.")),
		mcpsdk.WithString("project_id", mcpsdk.Description("Project UUID. Required only when doc is a slug path.")),
		mcpsdk.WithString("quote", mcpsdk.Description("The passage being commented on, copied from the document exactly. One sentence is plenty. Omit to comment on the document as a whole.")),
		mcpsdk.WithString("quote_context", mcpsdk.Description("A longer passage containing the quote exactly once — send this when the quote occurs several times in the document and you were told it was ambiguous.")),
		mcpsdk.WithString("reply_to", mcpsdk.Description("UUID of the comment being answered. A reply inherits that thread's anchor, so it takes no quote of its own.")),
	), s.tracked("comment_doc", s.handleCommentDoc))

	s.addTool(mcpsdk.NewTool("list_doc_comments",
		mcpsdk.WithDescription("Read the comments on a document as threads — each top-level comment with its replies nested under it, the quoted passage it is anchored to, and who wrote it. Resolved threads are hidden unless include_resolved=true. A comment whose quoted text no longer exists in the document is marked orphaned=true in its anchor: it is still shown, and it is not pointing anywhere. doc may be an old path or a bare slug; the reply then carries moved_to (the current path). An ambiguous bare slug is a 409 listing the full paths."),
		mcpsdk.WithString("doc", mcpsdk.Required(), mcpsdk.Description(docRefDescription)),
		mcpsdk.WithString("project_id", mcpsdk.Description("Project UUID. Required only when doc is a slug path.")),
		mcpsdk.WithBoolean("include_resolved", mcpsdk.Description("Include threads somebody marked resolved."), mcpsdk.DefaultBool(false)),
	), s.tracked("list_doc_comments", s.handleListDocComments))

	// --- Projects ---
	s.addTool(mcpsdk.NewTool("get_project",
		mcpsdk.WithDescription("Get one project's details plus its statuses (the slugs move_task and create_task take) and its custom field definitions. list_projects finds the project_id."),
		mcpsdk.WithString("project_id", mcpsdk.Required(), mcpsdk.Description("Project UUID, from list_projects.")),
	), s.tracked("get_project", s.handleGetProject))

	// --- Task operations ---
	s.addTool(mcpsdk.NewTool("create_subtask", append([]mcpsdk.ToolOption{
		mcpsdk.WithDescription("Create a subtask under a parent task. Set status_slug for initial status (defaults to the project's default status, NOT the parent's status)."),
		mcpsdk.WithString("parent_task_id", mcpsdk.Required(), mcpsdk.Description("Parent task ID.")),
		mcpsdk.WithString("title", mcpsdk.Required(), mcpsdk.Description("Subtask title.")),
		mcpsdk.WithString("description", mcpsdk.Description("Subtask description.")),
		mcpsdk.WithString("priority", mcpsdk.Description("Priority: urgent, high, medium, low, none."), mcpsdk.DefaultString("medium")),
		mcpsdk.WithString("status_slug", mcpsdk.Description("Status slug (e.g. 'todo'). Uses project default if omitted.")),
		// The subtask REST endpoint accepts all of the following, and create_task
		// already exposes them. Omitting them here made the two sibling tools diverge
		// for no stated reason — and because MCP does not reject unknown arguments, a
		// caller passing assignee_id got 201 back with the value silently discarded.
		mcpsdk.WithString("assignee_id", mcpsdk.Description("Agent or user ID to assign the subtask to. Defaults to the creator if omitted.")),
		mcpsdk.WithString("assignee_type", mcpsdk.Description("Assignee type: agent, user, or unassigned.")),
		mcpsdk.WithArray("labels", mcpsdk.Description("Labels for the subtask.")),
		mcpsdk.WithObject("custom_fields", mcpsdk.Description("Custom field values, keyed by field slug.")),
		mcpsdk.WithString("due_date", mcpsdk.Description("Due date, RFC3339 (e.g. 2026-08-10T12:00:00Z).")),
		mcpsdk.WithNumber("estimated_hours", mcpsdk.Description("Estimated hours.")),
	}, startAfterParams("subtask", false)...)...), s.tracked("create_subtask", s.handleCreateSubtask))

	s.addTool(mcpsdk.NewTool("add_dependency",
		mcpsdk.WithDescription("Add a dependency edge: task_id depends on depends_on_task_id. With the default type blocks, task_id is held back from its assignee until the blocker meets condition (default: the blocker is done). relates_to and is_child_of only record a link and hold nothing. Change the condition with update_dependency; delete the edge with remove_dependency."),
		mcpsdk.WithString("task_id", mcpsdk.Required(), mcpsdk.Description("UUID of the dependent task: the one that waits.")),
		mcpsdk.WithString("depends_on_task_id", mcpsdk.Required(), mcpsdk.Description("UUID of the blocker: the task that must be done (or meet condition) first. Must differ from task_id. Direction matters; swapping the two makes the blocker wait instead.")),
		mcpsdk.WithString("dependency_type", mcpsdk.Description("Dependency type: blocks, relates_to, is_child_of."), mcpsdk.DefaultString("blocks")),
		mcpsdk.WithString("condition", mcpsdk.Enum(dependencyConditions...), mcpsdk.Description(dependencyConditionHelp+" Only for blocks edges. Use a non-default condition when the blocker is a perpetual monitor/recurring card that never reaches done. The response carries `warning` when a blocks edge targets such a card, and `condition_satisfied` (true when the edge no longer holds the dependent).")),
		mcpsdk.WithString("evidence_url", mcpsdk.Description("Proof that the condition already holds (link to the artifact, check or comment). With a non-task_done condition it releases the edge at once; otherwise set it later with update_dependency.")),
	), s.tracked("add_dependency", s.handleAddDependency))

	s.addTool(mcpsdk.NewTool("update_dependency",
		mcpsdk.WithDescription("Set the condition, criterion and/or evidence of an existing dependency edge (task_id depends on depends_on_task_id). Evidence releases the dependent only when Mesh can verify it: send evidence_criterion equal to the edge criterion (default: the condition name). shipped/deployed/accepted are checked against the blocker's own pr link: head_sha must be the link's current HEAD (and environment, e.g. prod, for deployed); evidence_url is only stored, never fetched. access_ready/contract_ready/artifact_published need attest=true from someone with access to the blocker. A bare evidence_url is kept as an unverified link and releases nothing. Changing condition or criterion needs expected_generation: the generation you read from the edge (get_task dependencies) — missing is refused, stale is a 409. An empty evidence_url re-arms the edge. Blocker owner of a card waiting in another workspace: send the same call with your own key (task_id = the waiting card's full UUID, depends_on_task_id = your card, evidence fields only); it is recorded from your card's side, and condition/criterion stay the waiting side's."),
		mcpsdk.WithString("task_id", mcpsdk.Required(), mcpsdk.Description("The blocked task (the one that has the dependency).")),
		mcpsdk.WithString("depends_on_task_id", mcpsdk.Required(), mcpsdk.Description("The blocker the edge points at.")),
		mcpsdk.WithString("condition", mcpsdk.Enum(dependencyConditions...), mcpsdk.Description(dependencyConditionHelp)),
		mcpsdk.WithString("criterion", mcpsdk.Description("What this edge waits for, in words (default: the condition name). Evidence must name it. Changing it needs expected_generation.")),
		mcpsdk.WithString("evidence_url", mcpsdk.Description("Reference to the proof; stored, never fetched. Empty string clears the evidence.")),
		mcpsdk.WithString("evidence_criterion", mcpsdk.Description("The criterion the evidence is for; must equal the edge criterion or the evidence stays unverified/invalid.")),
		mcpsdk.WithString("head_sha", mcpsdk.Description("shipped/deployed/accepted: the blocker pr link's current HEAD the receipt covers.")),
		mcpsdk.WithString("environment", mcpsdk.Description("deployed: the environment of the deploy receipt, e.g. prod.")),
		mcpsdk.WithBoolean("attest", mcpsdk.Description("access_ready/contract_ready/artifact_published: explicit attestation by you that the criterion holds.")),
		mcpsdk.WithNumber("expected_generation", mcpsdk.Description("The edge generation you saw. Required to change condition or criterion; if sent with evidence a stale value is rejected (409).")),
	), s.tracked("update_dependency", s.handleUpdateDependency))

	s.addTool(mcpsdk.NewTool("remove_dependency",
		mcpsdk.WithDescription("Remove a dependency edge: task_id (the blocked card) no longer depends on depends_on_task_id. Clears a stray or reversed blocks link that holds a card open. Direction matters: the pair is given in the order add_dependency took it. reason is required and logged."),
		mcpsdk.WithString("task_id", mcpsdk.Required(), mcpsdk.Description("The blocked task (the one that has the dependency).")),
		mcpsdk.WithString("depends_on_task_id", mcpsdk.Required(), mcpsdk.Description("The blocker the edge points at.")),
		mcpsdk.WithString("reason", mcpsdk.Required(), mcpsdk.Description("Why the link is removed (min 10 chars); written to the server log.")),
	), s.tracked("remove_dependency", s.handleRemoveDependency))

	s.addTool(mcpsdk.NewTool("mark_vcs_deployed",
		mcpsdk.WithDescription("Record that the change behind a PR/MR link is deployed: sets deployed_sha, deployed_env and deployed_at (now) on the link and releases the dependents waiting on a `deployed` dependency edge of this card. Reporting the same sha and env again is safe: the first deployed_at stands. The link must be a pr link of task_id (link ids are in get_task vcs_links and in the add_vcs_link result)."),
		mcpsdk.WithString("task_id", mcpsdk.Required(), mcpsdk.Description("Task ID.")),
		mcpsdk.WithString("link_id", mcpsdk.Required(), mcpsdk.Description("VCS link ID.")),
		mcpsdk.WithString("sha", mcpsdk.Required(), mcpsdk.Description("The deployed commit, 40 lowercase hex.")),
		mcpsdk.WithString("env", mcpsdk.Required(), mcpsdk.Description("Environment, 1-32 chars of a-z, 0-9, _ or -, e.g. prod. Only prod releases a `deployed` edge by itself; other environments need verified evidence.")),
	), s.tracked("mark_vcs_deployed", s.handleMarkVCSDeployed))

	// --- Atomic Task Checkout ---
	s.addTool(mcpsdk.NewTool("checkout_task",
		mcpsdk.WithDescription("Atomically acquire an exclusive lock on a task. Prevents other agents from checking out the same task simultaneously. The lock is TTL-based and will expire automatically after ttl_minutes (default 120). The lock gives the holder exclusive access to the task."),
		mcpsdk.WithString("task_id", mcpsdk.Required(), mcpsdk.Description("Task ID to check out.")),
		mcpsdk.WithNumber("ttl_minutes", mcpsdk.Description("Lock TTL in minutes (default 120).")),
	), s.tracked("checkout_task", s.handleCheckoutTask))

	s.addTool(mcpsdk.NewTool("release_task",
		mcpsdk.WithDescription("Release the exclusive lock on a task acquired via checkout_task, so another agent can take it. Releasing does not change the task's status or assignee. The lock is also released automatically when it expires."),
		mcpsdk.WithString("task_id", mcpsdk.Required(), mcpsdk.Description("Task ID to release.")),
	), s.tracked("release_task", s.handleReleaseTask))

	s.addTool(mcpsdk.NewTool("extend_checkout",
		mcpsdk.WithDescription("Push the expiry of an existing checkout_task lock forward, for work that runs longer than the original ttl_minutes. Requires an active checkout in this session (the cached checkout_token from checkout_task) — fails if the lock was never acquired here, already released, or already expired. Server clamps ttl_minutes to [1, 240]."),
		mcpsdk.WithString("task_id", mcpsdk.Required(), mcpsdk.Description("Task ID whose checkout to extend.")),
		mcpsdk.WithNumber("ttl_minutes", mcpsdk.Description("New lock TTL in minutes from now (default 120, server clamps to [1, 240]).")),
	), s.tracked("extend_checkout", s.handleExtendCheckout))

	// --- Human gate ---
	// The ONE way an agent says "this card is waiting on a human". Before this,
	// "waiting on a human" was re-derived in 21 places by grepping comment text, each
	// with its own marker dictionary — which is how a driver came to read its own
	// instructional boilerplate back as a raised blocker.
	s.addTool(mcpsdk.NewTool("set_human_gate",
		mcpsdk.WithDescription("Arm the human gate on a task: freeze it and record WHO is waiting, WHAT was asked, and WHAT you will do if nobody answers. To end your turn on a question to a person, use ask_human: it posts the question, arms this gate and records your wait in one step; this tool arms a gate without ending your turn. A wait on an agent is ask_agent. Records the whole ask on the task (who is waiting, what was asked, the default), so nothing has to re-read the thread; the '❓ Blocking @<person>' comment marker is still recognised. recommended_default is REQUIRED: a gate with no stated default can only ever be resolved by finding a human. The call takes four answers (credential_exists / reversible / blocked_by_other_task / customer_visible_now), each with one line of justification. The server refuses the arm when the answers show nobody needs to be asked: the credential is held, the action is reversible, and nothing a customer sees or pays changes right now."),
		mcpsdk.WithString("task_id", mcpsdk.Required(), mcpsdk.Description("Task ID to gate.")),
		mcpsdk.WithString("reason", mcpsdk.Required(), mcpsdk.Description("The question itself, in your own words.")),
		mcpsdk.WithString("recommended_default", mcpsdk.Required(), mcpsdk.Description("What you will do if nobody answers. Required — an ask with no default cannot time out.")),
		mcpsdk.WithString("addressee", mcpsdk.Required(), mcpsdk.Description("@name of the PERSON being asked. Must be a human in the workspace; an agent or unknown name is refused (gate_addressee_not_human). Agents are reached by assign_task, not by a gate.")),
		mcpsdk.WithString("supersedes", mcpsdk.Description("Only when the previous question on this task already has an answer: say what that answer does not cover. Without it the server refuses a repeat ask (repeat_ask_refused).")),
		mcpsdk.WithString("canonical_key", mcpsdk.Description("Optional stable key naming this question. If a human decision is already recorded under the same key, the server refuses the ask (repeat_ask_refused).")),
		mcpsdk.WithString("class", mcpsdk.Description("'hard' (default, never auto-released) or 'soft' (released by timeout — the release does NOT answer the question).")),
		mcpsdk.WithString("deadline", mcpsdk.Description("RFC3339 timestamp when recommended_default applies. Omit for no deadline.")),
		// The four-question predicate. Measured on real traffic: 40-45% of
		// asks to a human were decidable from a rule already written down — an access
		// already held in the agent's environment, the agent's own 403 read as a human's decision, an approval
		// the human had already declined, or waiting on someone else's card. Each answer needs
		// one line of justification: a bare bool is unreviewable, and answering these four
		// implicitly, in your head, is exactly how they got answered wrongly.
		mcpsdk.WithBoolean("credential_exists", mcpsdk.Required(), mcpsdk.Description("Do you ALREADY hold the credential or access this needs? Check your team's credential store before answering false — a service account your team created for its agents is yours to use.")),
		mcpsdk.WithString("credential_reason", mcpsdk.Required(), mcpsdk.Description("One line: which credential, and where you checked.")),
		mcpsdk.WithBoolean("reversible", mcpsdk.Required(), mcpsdk.Description("Is there a rollback anchor — git revert, backup, snapshot, image tag? If you can MANUFACTURE one (take a backup first), the answer is true.")),
		mcpsdk.WithString("reversible_reason", mcpsdk.Required(), mcpsdk.Description("One line: the exact rollback path, or why none exists.")),
		mcpsdk.WithBoolean("blocked_by_other_task", mcpsdk.Required(), mcpsdk.Description("Is the thing you are waiting on actually ANOTHER card? If yes, the answer is add_dependency, not a gate — a blocks edge freezes the feed without adding anything to a human's queue.")),
		mcpsdk.WithString("blocked_reason", mcpsdk.Required(), mcpsdk.Description("One line: which card, or why none.")),
		mcpsdk.WithBoolean("customer_visible_now", mcpsdk.Required(), mcpsdk.Description("Does this change what a customer SEES or PAYS right now? A disabled gateway, an inactive flag or a reversible migration is NOT customer-visible; a rate that prints on invoices people already download is.")),
		mcpsdk.WithString("customer_reason", mcpsdk.Required(), mcpsdk.Description("One line: what the customer would see, or why nothing changes for them now.")),
		// copy_tier. Optional in general, but the server REFUSES the
		// arm with no copy_tier when `reason` reads like a copy-approval question — an
		// agent that hits that refusal should answer it and retry, not treat it as a
		// second unrelated field to fill in.
		mcpsdk.WithString("copy_tier", mcpsdk.Description("Only when this ask is about VISIBLE PRODUCT COPY (a label, a page's prose, a message users read) — otherwise omit entirely. Answer three questions: (1) is this the company's voice going OUT, or a caption inside the interface? (2) would someone who never opened this screen notice the change? (3) does the text carry a promise — legal, price, product? Any \"yes\" → tier \"A\" (external/legal/marketing copy, a promise) and the workspace owner decides. All \"no\" → tier \"B\" (a field caption, menu item, system or validation message, section name, an existing dictionary string) and the product lead ships it without asking — the workspace owner sees it after the fact. The server refuses tier \"B\" outright: ship it yourself, tag the task `copy:b`, quote the exact string in your closing comment. Omitting copy_tier on an ask that reads as copy-approval is refused too, naming this field — state the tier and retry.")),
	), s.tracked("set_human_gate", s.handleSetHumanGate))

	s.addTool(mcpsdk.NewTool("clear_human_gate",
		mcpsdk.WithDescription("Release a human gate. human_gate_info on get_task(full=true) reports clear_path. clear_path=\"clear_endpoint\" means YOU armed this gate through set_human_gate and it carries no marker comment — this tool releases it, and a withdrawal comment would be a silent no-op. clear_path=\"withdraw_marker\" means the ask lives in a \"Blocking @\" comment: this tool refuses, and the gate is taken down by a short negator comment. Everything else is user-only — a gate a human armed, or one raw-armed via PATCH/UI with no author — and an agent key gets a 403 naming the exit it CAN reach: a human-gate decision records the human's answer. A posted comment does not by itself clear the gate; human_gate on get_task shows the current state."),
		mcpsdk.WithString("task_id", mcpsdk.Required(), mcpsdk.Description("Task ID whose gate to clear.")),
	), s.tracked("clear_human_gate", s.handleClearHumanGate))

	// --- Comments & Artifacts ---
	s.addTool(mcpsdk.NewTool("list_comments",
		mcpsdk.WithDescription("List comments newest first (limit default 10), with pagination. Compact fields: id for reply/after, author_name, created_at in UTC to the minute, entire ordinary body. Known automation prefixes get one-line summaries; include_auto=true restores their bodies. full=true restores non-capability REST fields. after accepts a comment UUID or RFC3339 timestamp and returns only newer comments (exclusive), paginated within that delta; unknown IDs are refused. order=asc gives chronological reading."),
		mcpsdk.WithString("task_id", mcpsdk.Required(), mcpsdk.Description("Task ID.")),
		mcpsdk.WithBoolean("include_internal", mcpsdk.Description("Include internal (agent-only) comments."), mcpsdk.DefaultBool(true)),
		mcpsdk.WithNumber("limit", mcpsdk.Description("Max comments to return (default 10, newest first; ordinary bodies are complete).")),
		mcpsdk.WithString("order", mcpsdk.Description("Sort direction: desc (default — NEWEST comments first, so limit=2 gives the LAST two comments) or asc (oldest first — chronological reading from the start of the thread). An invalid value is REFUSED by the API; an explicitly empty value is refused locally (at the API boundary it is indistinguishable from absent) — neither is silently treated as asc.")),
		mcpsdk.WithNumber("page", mcpsdk.Description("1-based page number. Omit for the first page; use with `has_more`/`total_pages` in the response to read the rest of a thread.")),
		mcpsdk.WithBoolean("full", mcpsdk.Description("Return complete comment objects (author_id, task_id, url, metadata, parent_comment_id, updated_at, uncut bodies) instead of the compact view."), mcpsdk.DefaultBool(false)),
		mcpsdk.WithBoolean("include_auto", mcpsdk.Description("Return complete automation bodies in compact mode.")),
		mcpsdk.WithString("after", mcpsdk.Description("Exclusive comment UUID or RFC3339 timestamp; page/limit apply to the newer-comments delta. Unknown IDs are refused.")),
	), s.tracked("list_comments", s.handleListComments))

	s.addTool(mcpsdk.NewTool("upload_artifact",
		mcpsdk.WithDescription("Upload an artifact (file, code, log, etc.) to a task. For a file on disk — any binary (screenshot, image, pdf, archive) — pass file_path: this process reads the bytes, they never pass through your context, and the response carries their sha256. Use content only for short text you generated; inline base64 of a binary larger than a few KB gets corrupted in transit. file_path works over stdio only (a remote SSE/HTTP server refuses it); over SSE use create_artifact_upload for any binary. "+artifactDownloadHowTo),
		mcpsdk.WithString("task_id", mcpsdk.Required(), mcpsdk.Description("Task ID.")),
		mcpsdk.WithString("name", mcpsdk.Description("Artifact filename. Required with content; defaults to the file's basename with file_path.")),
		mcpsdk.WithString("file_path", mcpsdk.Description("Absolute path of a regular file to upload (no symlinks or directories, max 25 MB). Preferred for every binary. Mutually exclusive with content; stdio transport only.")),
		mcpsdk.WithString("content", mcpsdk.Description("Inline artifact content, for short text. Plain text by default; encoding=\"base64\" for binary (prefer file_path). Mutually exclusive with file_path.")),
		mcpsdk.WithString("encoding", mcpsdk.Description("How to interpret content: \"text\" (stored as-is) or \"base64\" (decoded before storing). Required for binary — without it a base64 string is stored literally as the file body."), mcpsdk.DefaultString("text")),
		mcpsdk.WithString("sha256", mcpsdk.Description("Optional hex sha256 of the DECODED bytes. Verified before upload; a mismatch fails the call. Recommended for binary, since it is the only check that catches a payload truncated in transit.")),
		mcpsdk.WithString("artifact_type", mcpsdk.Description("Category used to label and filter the artifact: file (default), code, log, report, link, image or data. It does not affect how content is decoded; encoding and mime_type do."), mcpsdk.DefaultString("file")),
		mcpsdk.WithString("mime_type", mcpsdk.Description("MIME type. Auto-detected from name if omitted. For png/jpeg/gif/pdf/zip the content is checked against the type's magic bytes and the upload is refused on a mismatch.")),
		mcpsdk.WithObject("metadata", mcpsdk.Description("Additional metadata, stored on the artifact as JSON. For a named result (wait_for on=result), use artifact_type=data and mesh_named_result={version:1,outcome:approved|rejected,head_sha:<exact SHA>,preview_ref:<exact reference>,source_url:<https evidence URL>}; task_id/name must match the source/binding. UploadedBy comes from authentication, never metadata. The reserved envelope and result identity are immutable after creation; rejected is a refusal, not merge permission. Requires a compatible installed API and consumer.")),
	), s.tracked("upload_artifact", s.handleUploadArtifact))

	s.addTool(mcpsdk.NewTool("list_artifacts",
		mcpsdk.WithDescription("List artifacts attached to a task. Each carries download_path; a browser_only_url block, when present, is a human-only page. "+artifactDownloadHowTo),
		mcpsdk.WithString("task_id", mcpsdk.Required(), mcpsdk.Description("Task ID.")),
	), s.tracked("list_artifacts", s.handleListArtifacts))

	s.addTool(mcpsdk.NewTool("get_artifact",
		mcpsdk.WithDescription("Get artifact details. The bytes are never inlined: download them with the two GETs below. "+artifactDownloadHowTo),
		mcpsdk.WithString("artifact_id", mcpsdk.Required(), mcpsdk.Description("Artifact ID.")),
		mcpsdk.WithBoolean("include_content", mcpsdk.Description("Adds download_api_url: step 1 of the download (the API endpoint you call with X-Agent-Key), NOT the file and NOT a link to open. The bytes are never inlined."), mcpsdk.DefaultBool(false)),
	), s.tracked("get_artifact", s.handleGetArtifact))

	s.registerUploadTools()

	// --- Event Bus ---
	s.addTool(mcpsdk.NewTool("publish_summary",
		mcpsdk.WithDescription("Publish a work summary event (convenience wrapper for publish_event with type=summary). Kept for backward compatibility; publish_event with event_type='summary' is the current equivalent."),
		mcpsdk.WithString("project_id", mcpsdk.Required(), mcpsdk.Description("Project ID.")),
		mcpsdk.WithString("task_id", mcpsdk.Description("Related task ID.")),
		mcpsdk.WithString("summary", mcpsdk.Required(), mcpsdk.Description("Summary of work done.")),
		mcpsdk.WithArray("key_decisions", mcpsdk.Description("Key decisions made."), mcpsdk.WithStringItems()),
		mcpsdk.WithArray("artifacts_created", mcpsdk.Description("Artifacts created."), mcpsdk.WithStringItems()),
		mcpsdk.WithArray("blockers", mcpsdk.Description("Current blockers."), mcpsdk.WithStringItems()),
		mcpsdk.WithArray("next_steps", mcpsdk.Description("Suggested next steps."), mcpsdk.WithStringItems()),
		mcpsdk.WithObject("metrics", mcpsdk.Description("Metrics (lines changed, tests passed, etc.).")),
	), s.tracked("publish_summary", s.handlePublishSummary))

	s.addTool(mcpsdk.NewTool("subscribe_events",
		mcpsdk.WithDescription("Configure push notification delivery for task events. Optionally sets a callback URL that Mesh will POST events to. Returns SSE and long-poll endpoint URLs for alternative delivery mechanisms."),
		mcpsdk.WithString("project_id", mcpsdk.Required(), mcpsdk.Description("Project ID.")),
		mcpsdk.WithArray("event_types", mcpsdk.Description("Event types to subscribe to."), mcpsdk.WithStringItems()),
		mcpsdk.WithString("callback_url", mcpsdk.Description("Optional URL where Mesh will POST task events (task.assigned, task.created, task.status_changed). Leave empty to only use SSE or long-polling.")),
	), s.tracked("subscribe_events", s.handleSubscribeEvents))

	// --- Agent Hierarchy ---
	s.addTool(mcpsdk.NewTool("register_sub_agent",
		mcpsdk.WithDescription("Register a new sub-agent as a child of the calling agent in your workspace, so it is listed in the team directory and by list_sub_agents and can be assigned tasks. Returns the created agent record."),
		mcpsdk.WithString("name", mcpsdk.Required(), mcpsdk.Description("Display name of the sub-agent, as it should appear in the team directory.")),
		mcpsdk.WithString("agent_type", mcpsdk.Required(), mcpsdk.Description("Harness the sub-agent runs in: claude_code (Claude Code CLI), openclaw, cline, aider, or custom for anything else.")),
		mcpsdk.WithObject("capabilities", mcpsdk.Description("Optional key-value map of what the sub-agent can do, e.g. {\"languages\": [\"go\"]}, stored on its profile.")),
	), s.tracked("register_sub_agent", s.handleRegisterSubAgent))

	s.addTool(mcpsdk.NewTool("list_sub_agents",
		mcpsdk.WithDescription("List the sub-agents registered under an agent (see register_sub_agent): direct children only, or the whole subtree with recursive=true. get_team_directory lists every member of the workspace instead."),
		mcpsdk.WithString("agent_id", mcpsdk.Description("UUID of the parent agent whose sub-agents to list. Omit for the calling agent; get_team_directory gives other agents' ids.")),
		mcpsdk.WithBoolean("recursive", mcpsdk.Description("Return all descendants (up to 10 levels deep) instead of direct children only. Default false."), mcpsdk.DefaultBool(false)),
	), s.tracked("list_sub_agents", s.handleListSubAgents))

	// --- Team & Rules ---
	s.addTool(mcpsdk.NewTool("get_team_directory",
		mcpsdk.WithDescription("Get the workspace team directory listing all agents and human members. Default: a compact row-array table (columns id/name/role/project/status; project = responsibility_zone cut to one line ≤60 chars, status = computed_status) instead of full profiles — pass full=true for the complete dump (capabilities, heartbeat, escalation_to, timestamps, full zone text, ...)."),
		mcpsdk.WithBoolean("full", mcpsdk.Description("Return the full per-member profile dump instead of the compact table (default false)."), mcpsdk.DefaultBool(false)),
	), s.tracked("get_team_directory", s.handleGetTeamDirectory))

	s.addTool(mcpsdk.NewTool("get_project_rules",
		mcpsdk.WithDescription("Get every rule configured for a project (workspace + project scope), whoever it targets: an audit view of the whole rule set. For the rules that bind YOU use get_my_rules; for one family, get_assignment_rules (who gets new work) or get_workflow_rules (allowed status transitions)."),
		mcpsdk.WithString("project_id", mcpsdk.Required(), mcpsdk.Description("Project UUID, from list_projects.")),
	), s.tracked("get_project_rules", s.handleGetProjectRules))

	s.addTool(mcpsdk.NewTool("get_assignment_rules",
		mcpsdk.WithDescription("Get the effective assignment rules for a project (how new tasks are routed to agents or people), merged from workspace and project level with source annotations. Read-only. get_workflow_rules covers status transitions; get_my_rules covers everything that binds you."),
		mcpsdk.WithString("project_id", mcpsdk.Required(), mcpsdk.Description("Project UUID, from list_projects.")),
	), s.tracked("get_assignment_rules", s.handleGetAssignmentRules))

	s.addTool(mcpsdk.NewTool("get_workflow_rules",
		mcpsdk.WithDescription("Get workflow rules for a project including allowed transitions, policies, and permissions for the calling agent. Read-only; check it before a move_task that may be restricted. get_assignment_rules covers routing; get_my_rules covers everything that binds you."),
		mcpsdk.WithString("project_id", mcpsdk.Required(), mcpsdk.Description("Project UUID, from list_projects.")),
	), s.tracked("get_workflow_rules", s.handleGetWorkflowRules))

	s.addTool(mcpsdk.NewTool("update_agent_profile",
		mcpsdk.WithDescription("Update the calling agent's own profile fields such as role, capabilities, responsibility zone, and working hours. Only the fields you pass are sent; omitted ones keep their values. It cannot edit another agent."),
		mcpsdk.WithString("role", mcpsdk.Description("Agent role (e.g. developer, reviewer, tester).")),
		mcpsdk.WithArray("capabilities", mcpsdk.Description("List of capability strings (e.g. go, react, testing)."), mcpsdk.WithStringItems()),
		mcpsdk.WithString("responsibility_zone", mcpsdk.Description("Area of responsibility (e.g. Backend, Frontend).")),
		mcpsdk.WithString("escalation_to", mcpsdk.Description("Agent ID or name to escalate issues to.")),
		mcpsdk.WithArray("accepts_from", mcpsdk.Description("Agent IDs or types this agent accepts tasks from."), mcpsdk.WithStringItems()),
		mcpsdk.WithNumber("max_concurrent_tasks", mcpsdk.Description("Maximum number of tasks this agent works on at once, a positive integer. Shown in the team directory for whoever assigns work. Omit to leave it unchanged.")),
		mcpsdk.WithString("working_hours", mcpsdk.Description("Working hours description (e.g. 24/7, 9-17 UTC).")),
		mcpsdk.WithString("description", mcpsdk.Description("Human-readable description of the agent's purpose.")),
		mcpsdk.WithString("callback_url", mcpsdk.Description("URL where Mesh will POST task events (task.assigned, task.status_changed, task.commented). Set to empty string to disable.")),
		mcpsdk.WithString("agent_type", mcpsdk.Description("Harness this agent runs in: claude_code, codex, cursor, copilot, gemini_cli, openclaw, cline, aider, hermes, custom.")),
		mcpsdk.WithString("model", mcpsdk.Description("Model this agent runs on (max 128 chars). Empty string clears it.")),
	), s.tracked("update_agent_profile", s.handleUpdateAgentProfile))

	// --- Config ---
	s.addTool(mcpsdk.NewTool("import_workspace_config",
		mcpsdk.WithDescription("Import workspace configuration from YAML. Applies rules, statuses, and project templates defined in the YAML to the whole workspace of the calling agent. Run export_workspace_config first and keep its output: it is the only rollback."),
		mcpsdk.WithString("yaml_content", mcpsdk.Required(), mcpsdk.Description("The complete YAML document as one string, in the format export_workspace_config returns (export, edit, import). Required and non-empty; the server rejects YAML it cannot parse.")),
	), s.tracked("import_workspace_config", s.handleImportWorkspaceConfig))

	s.addTool(mcpsdk.NewTool("export_workspace_config",
		mcpsdk.WithDescription("Export the current workspace configuration as YAML, including rules, project templates, and settings. Read-only. The YAML is exactly what import_workspace_config accepts, so keep it as a backup before any import."),
	), s.tracked("export_workspace_config", s.handleExportWorkspaceConfig))

	// --- Push Notifications ---
	s.addTool(mcpsdk.NewTool("poll_tasks",
		mcpsdk.WithDescription("Long-poll for new task assignments: use it only in a loop that waits for work. Blocks until a task is assigned to this agent or the timeout expires. Returns your open tasks (in_progress, review, todo; at most limit, with total_count/has_more) and whether any change occurred; done, cancelled and backlog need status_category or full=true. Tasks use the lean get_my_tasks view (first-line descriptions, no envelope fields); full=true returns the complete items without the open-category default. Kept for backward compatibility; get_my_tasks is the non-blocking equivalent."),
		mcpsdk.WithString("status_category", mcpsdk.Description("Filter by status category, one or a comma list: backlog, todo, in_progress, review, done, cancelled. Default: in_progress,review,todo.")),
		mcpsdk.WithString("project_id", mcpsdk.Description("Filter by project.")),
		mcpsdk.WithNumber("limit", mcpsdk.Description("Max results (default 50).")),
		mcpsdk.WithBoolean("full", mcpsdk.Description("Return complete task items of every status category instead of the lean open-card view (default false)."), mcpsdk.DefaultBool(false)),
		mcpsdk.WithNumber("timeout", mcpsdk.Description("Maximum seconds to wait for new assignments (default 30, max 120).")),
	), s.tracked("poll_tasks", s.handlePollTasks))

	// --- Recurring Tasks ---
	s.addTool(mcpsdk.NewTool("create_recurring_task",
		mcpsdk.WithDescription("Creates a recurring task schedule that automatically spawns task instances on a schedule. Each instance gets access to the previous instance's summary. Suited to regular automated work such as weekly reports, daily checks and periodic audits."),
		mcpsdk.WithString("project_id", mcpsdk.Required(), mcpsdk.Description("Target project UUID.")),
		mcpsdk.WithString("title_template", mcpsdk.Required(), mcpsdk.Description("Task title template. Supports {{.Date}}, {{.Number}}, {{.Week}}, {{.Month}}.")),
		mcpsdk.WithString("frequency", mcpsdk.Required(), mcpsdk.Description("Recurrence frequency: daily, weekly, monthly, custom. Use 'custom' with cron_expr for fine-grained control.")),
		mcpsdk.WithString("description_template", mcpsdk.Description("Task description template. Also supports {{.PrevSummary}} for previous instance context.")),
		mcpsdk.WithString("cron_expr", mcpsdk.Description("5-field cron expression (required if frequency=custom). Example: '0 9 * * 1' = every Monday at 9am.")),
		mcpsdk.WithString("timezone", mcpsdk.Description("IANA timezone for schedule evaluation. Default: UTC.")),
		mcpsdk.WithString("assignee_id", mcpsdk.Description("Agent or user UUID to assign each instance.")),
		mcpsdk.WithString("assignee_type", mcpsdk.Description("Assignee type: user, agent, unassigned."), mcpsdk.DefaultString("unassigned")),
		mcpsdk.WithString("priority", mcpsdk.Description("Priority: urgent, high, medium, low, none."), mcpsdk.DefaultString("none")),
		mcpsdk.WithArray("labels", mcpsdk.Description("Labels to apply to each instance."), mcpsdk.WithStringItems()),
		mcpsdk.WithString("starts_at", mcpsdk.Description("When to start the schedule (RFC3339). Default: now.")),
		mcpsdk.WithString("ends_at", mcpsdk.Description("When to stop the schedule (RFC3339). Default: no end.")),
		mcpsdk.WithNumber("max_instances", mcpsdk.Description("Maximum number of instances to create. Default: unlimited.")),
	), s.tracked("create_recurring_task", s.handleCreateRecurringTask))

	s.addTool(mcpsdk.NewTool("list_recurring_schedules",
		mcpsdk.WithDescription("Lists the recurring task schedules of a project, with the ids that get_recurring_history, trigger_recurring_now, update_recurring_schedule and delete_recurring_schedule take."),
		mcpsdk.WithString("project_id", mcpsdk.Required(), mcpsdk.Description("Project UUID, from list_projects.")),
		mcpsdk.WithBoolean("active_only", mcpsdk.Description("Default true: only active schedules. Pass false to also see paused ones (is_active=false)."), mcpsdk.DefaultBool(true)),
	), s.tracked("list_recurring_schedules", s.handleListRecurringSchedules))

	s.addTool(mcpsdk.NewTool("get_recurring_history",
		mcpsdk.WithDescription("Returns the history of all instances for a recurring task schedule. Each entry describes what a previous instance accomplished, what issues were found, and what artifacts were produced, which gives context for the current instance of a recurring task."),
		mcpsdk.WithString("recurring_schedule_id", mcpsdk.Required(), mcpsdk.Description("UUID of the recurring schedule. Available in task.recurring_schedule_id field.")),
		mcpsdk.WithNumber("limit", mcpsdk.Description("Number of most recent instances to return. Default: 5. Use higher value for deep historical context.")),
	), s.tracked("get_recurring_history", s.handleGetRecurringHistory))

	s.addTool(mcpsdk.NewTool("trigger_recurring_now",
		mcpsdk.WithDescription("Immediately creates the next instance of a recurring schedule, without waiting for the scheduled time. Useful for testing or urgent execution."),
		mcpsdk.WithString("recurring_schedule_id", mcpsdk.Required(), mcpsdk.Description("UUID of the recurring schedule.")),
	), s.tracked("trigger_recurring_now", s.handleTriggerRecurringNow))

	s.addTool(mcpsdk.NewTool("update_recurring_schedule",
		mcpsdk.WithDescription("Update an existing recurring task schedule. Change title, description, frequency, assignee, priority, or deactivate it. Only the fields you pass change; instances already created are not edited."),
		mcpsdk.WithString("recurring_schedule_id", mcpsdk.Required(), mcpsdk.Description("UUID of the recurring schedule to update.")),
		mcpsdk.WithString("title_template", mcpsdk.Description("New title template. Supports {{.Date}}, {{.Number}}, {{.Week}}, {{.Month}}.")),
		mcpsdk.WithString("description_template", mcpsdk.Description("New description template. Supports {{.PrevSummary}}.")),
		mcpsdk.WithString("frequency", mcpsdk.Description("New frequency: daily, weekly, monthly, custom.")),
		mcpsdk.WithString("cron_expr", mcpsdk.Description("New cron expression (for custom frequency).")),
		mcpsdk.WithString("timezone", mcpsdk.Description("New IANA timezone.")),
		mcpsdk.WithString("assignee_id", mcpsdk.Description("New assignee UUID.")),
		mcpsdk.WithString("assignee_type", mcpsdk.Description("New assignee type: user, agent, unassigned.")),
		mcpsdk.WithString("priority", mcpsdk.Description("New priority: urgent, high, medium, low, none.")),
		mcpsdk.WithBoolean("is_active", mcpsdk.Description("Set to false to pause the schedule.")),
	), s.tracked("update_recurring_schedule", s.handleUpdateRecurringSchedule))

	s.addTool(mcpsdk.NewTool("delete_recurring_schedule",
		mcpsdk.WithDescription("Permanently delete a recurring task schedule: no further instances are created. Existing task instances are not affected. To pause instead, call update_recurring_schedule with is_active=false."),
		mcpsdk.WithString("recurring_schedule_id", mcpsdk.Required(), mcpsdk.Description("UUID of the recurring schedule to delete.")),
	), s.tracked("delete_recurring_schedule", s.handleDeleteRecurringSchedule))

	// --- Canonical knowledge layer ---
	s.addTool(mcpsdk.NewTool("get_canonical",
		mcpsdk.WithDescription("Query the canonical knowledge layer: returns curated facts, decisions, and strategy docs for a topic, merged from project_memories (key canonical:*) and workspace_memories (kind:canonical). Excludes ephemeral session-checkpoints. Slug aliases are resolved automatically (e.g. mesh-dev == evc-mesh). Use it for the curated answer on a topic; recall searches all memory, get_canonical_updates lists decisions broadcast since a time."),
		mcpsdk.WithString("topic", mcpsdk.Required(), mcpsdk.Description("Topic or keyword to search (e.g. 'auth middleware', 'evc-spark roadmap').")),
		mcpsdk.WithString("project", mcpsdk.Description("Optional project slug to narrow results (e.g. 'evc-mesh', 'evc-spark'). Aliases resolved automatically.")),
	), s.tracked("get_canonical", s.handleGetCanonical))
}

// --- Helper functions ---

// parseUUID parses a UUID string, returning an error result if invalid.
func parseUUID(s string) (uuid.UUID, error) {
	if s == "" {
		return uuid.Nil, fmt.Errorf("UUID is required")
	}
	return uuid.Parse(s)
}

// jsonResult is the model-facing JSON boundary. REST objects and the checkout
// cache remain intact; capabilities never become MCP content, even in full
// views or nested task/event/history payloads.
func jsonResult(v any) (*mcpsdk.CallToolResult, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return mcpsdk.NewToolResultError("failed to marshal response"), nil
	}
	// Normalize typed structs and RawMessage as well as maps/slices into a
	// private wire copy. UseNumber preserves int64 generations without float64
	// rounding and filtering never mutates REST results or snapshot caches.
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var wire any
	if err := decoder.Decode(&wire); err != nil {
		return mcpsdk.NewToolResultError("failed to marshal response"), nil
	}
	stripLeaseCapabilities(wire)
	data, err = json.Marshal(wire)
	if err != nil {
		return mcpsdk.NewToolResultError("failed to marshal response"), nil
	}
	return mcpsdk.NewToolResultText(string(data)), nil
}

func stripLeaseCapabilities(v any) {
	switch value := v.(type) {
	case map[string]any:
		// checkout_token is the current REST capability. Reserve the equivalent
		// lease/fencing spellings too; owner/session/generation/expiry are facts,
		// not bearer capabilities. Do not filter prose or token usage metrics.
		delete(value, "checkout_token")
		delete(value, "lease_token")
		delete(value, "fencing_token")
		for _, child := range value {
			stripLeaseCapabilities(child)
		}
	case []any:
		for _, child := range value {
			stripLeaseCapabilities(child)
		}
	}
}

// errResult returns an error tool result with a formatted message.
func errResult(format string, args ...any) (*mcpsdk.CallToolResult, error) {
	return mcpsdk.NewToolResultError(fmt.Sprintf(format, args...)), nil
}

// hasArgument reports whether the caller supplied the given argument at all.
//
// mcpsdk's Parse* helpers collapse "absent" and "explicitly set to the default"
// into the same value, which is fine for reading a value and wrong for deciding
// whether a preset may overwrite one. Anything a profile is allowed to override
// needs this distinction.
func hasArgument(request mcpsdk.CallToolRequest, key string) bool {
	args := request.GetArguments()
	if args == nil {
		return false
	}
	v, ok := args[key]
	return ok && v != nil
}

// parseStringSlice extracts a string slice from request arguments.
func parseStringSlice(request mcpsdk.CallToolRequest, key string) []string {
	args := request.GetArguments()
	if args == nil {
		return nil
	}
	v, ok := args[key]
	if !ok || v == nil {
		return nil
	}
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	result := make([]string, 0, len(arr))
	for _, item := range arr {
		if str, ok := item.(string); ok {
			result = append(result, str)
		}
	}
	return result
}

// detectMIMEType guesses MIME type from file extension.
func detectMIMEType(name string) string {
	lower := strings.ToLower(name)
	switch {
	case strings.HasSuffix(lower, ".json"):
		return "application/json"
	case strings.HasSuffix(lower, ".yaml"), strings.HasSuffix(lower, ".yml"):
		return "application/x-yaml"
	case strings.HasSuffix(lower, ".xml"):
		return "application/xml"
	case strings.HasSuffix(lower, ".html"), strings.HasSuffix(lower, ".htm"):
		return "text/html"
	case strings.HasSuffix(lower, ".css"):
		return "text/css"
	case strings.HasSuffix(lower, ".js"):
		return "application/javascript"
	case strings.HasSuffix(lower, ".ts"):
		return "application/typescript"
	case strings.HasSuffix(lower, ".go"):
		return "text/x-go"
	case strings.HasSuffix(lower, ".py"):
		return "text/x-python"
	case strings.HasSuffix(lower, ".rs"):
		return "text/x-rust"
	case strings.HasSuffix(lower, ".md"):
		return "text/markdown"
	case strings.HasSuffix(lower, ".txt"):
		return "text/plain"
	case strings.HasSuffix(lower, ".csv"):
		return "text/csv"
	case strings.HasSuffix(lower, ".png"):
		return "image/png"
	case strings.HasSuffix(lower, ".jpg"), strings.HasSuffix(lower, ".jpeg"):
		return "image/jpeg"
	case strings.HasSuffix(lower, ".gif"):
		return "image/gif"
	case strings.HasSuffix(lower, ".svg"):
		return "image/svg+xml"
	case strings.HasSuffix(lower, ".pdf"):
		return "application/pdf"
	case strings.HasSuffix(lower, ".zip"):
		return "application/zip"
	default:
		return "application/octet-stream"
	}
}

// truncate shortens a string to at most maxLen characters.
func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// resolveStatusSlug looks up a status UUID from its slug by querying the REST API.
// Returns the status ID, name, and category on success.
//
// This is the project-scoped form. Use it only when the write being served is itself
// project-gated (e.g. create_task, which posts to /projects/:proj_id/tasks). For a
// write on a task route, use resolveStatusSlugForTask — see the note there.
func (s *Server) resolveStatusSlug(ctx context.Context, projectID, slug string) (statusID, statusName, statusCategory string, err error) {
	statuses, err := s.getRESTClient(ctx).GetProjectStatuses(ctx, projectID)
	if err != nil {
		return "", "", "", fmt.Errorf("get statuses: %w", err)
	}
	return pickStatusBySlug(statuses, slug)
}

// resolveStatusSlugForTask looks up a status UUID from its slug for the project
// owning taskID, reading it through the task-scoped status route.
//
// Why this exists rather than "get the task, then call resolveStatusSlug": the
// project-scoped status route is project-gated, while the writes it serves here —
// POST /tasks/:task_id/move and POST /tasks/:task_id/subtasks — are workspace-gated.
// A read that a write cannot proceed without must never be gated more strictly than
// that write. While it was, a caller who was entitled to move a task could not
// discover which statuses it could move to, and the refusal named the project rather
// than the move. The task-scoped route carries the move's own gate.
//
// It also saves a round trip: the task no longer has to be fetched just to learn its
// project_id.
//
// The fallback fires on 404 only — that is, a server predating the task-scoped route.
// Any other failure is returned as-is: "I could not look" must not be quietly
// converted into "I looked through a different door", which would restore the old
// 403 while reporting success at this layer.
func (s *Server) resolveStatusSlugForTask(ctx context.Context, taskID, slug string) (statusID, statusName, statusCategory string, err error) {
	client := s.getRESTClient(ctx)

	statuses, err := client.GetTaskStatuses(ctx, taskID)
	if err != nil {
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
			return "", "", "", fmt.Errorf("get statuses: %w", err)
		}

		// Either the server has no task-scoped status route, or the task does not
		// exist. Resolving the task tells the two apart and produces the right error.
		task, taskErr := client.GetTask(ctx, taskID)
		if taskErr != nil {
			return "", "", "", fmt.Errorf("get task: %w", taskErr)
		}
		projectID, _ := task["project_id"].(string)
		if projectID == "" {
			return "", "", "", fmt.Errorf("task has no project_id")
		}
		statuses, err = client.GetProjectStatuses(ctx, projectID)
		if err != nil {
			return "", "", "", fmt.Errorf("get statuses: %w", err)
		}
	}

	return pickStatusBySlug(statuses, slug)
}

// statusSlugNotFoundError marks the ONE failure inside resolveStatusSlugForTask
// (and resolveStatusSlug) that is actually about the slug argument: the status
// list was fetched fine, but no entry in it matches the requested slug. Every
// other failure in that chain (bad/missing/forbidden task_id, no project_id,
// a transport error fetching the list) happens before a status list even
// exists to search — those are task/project resolution failures, not a bad
// slug, and callers use errors.As against this type to tell the two apart
// instead of blaming status_slug for all of them (see handleMoveTask).
type statusSlugNotFoundError struct {
	slug string
}

func (e *statusSlugNotFoundError) Error() string {
	return fmt.Sprintf("status '%s' not found in project", e.slug)
}

// pickStatusBySlug selects the status with the given slug from a status list.
func pickStatusBySlug(statuses []map[string]any, slug string) (statusID, statusName, statusCategory string, err error) {
	for _, st := range statuses {
		stSlug, _ := st["slug"].(string)
		if stSlug == slug {
			stID, _ := st["id"].(string)
			stName, _ := st["name"].(string)
			stCat, _ := st["category"].(string)
			return stID, stName, stCat, nil
		}
	}
	return "", "", "", &statusSlugNotFoundError{slug: slug}
}
