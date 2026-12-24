package mcp

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

// ============================================================================
// 8. create_subtask
// ============================================================================

func (s *Server) handleCreateSubtask(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	parentTaskID := mcpsdk.ParseString(request, "parent_task_id", "")
	if parentTaskID == "" {
		return errResult("parent_task_id is required")
	}

	title := mcpsdk.ParseString(request, "title", "")
	if title == "" {
		return errResult("title is required")
	}

	body := map[string]any{
		"title":    title,
		"priority": mcpsdk.ParseString(request, "priority", "medium"),
	}
	if desc := mcpsdk.ParseString(request, "description", ""); desc != "" {
		body["description"] = desc
	}
	// Forward the rest of what POST /tasks/:task_id/subtasks accepts, mirroring
	// handleCreateTask field for field. assignee_id matters most: our convention is that a
	// subtask is owned by whoever will do the work, not by whoever split the parent
	// task up — and until this was forwarded, following that convention produced the
	// exact outcome it prevents, silently, because MCP ignores undeclared arguments.
	if assigneeID := mcpsdk.ParseString(request, "assignee_id", ""); assigneeID != "" {
		body["assignee_id"] = assigneeID
		// Only send a type alongside an id; the API defaults a bare type to "agent",
		// so emitting one unconditionally would mistype an unassigned subtask.
		body["assignee_type"] = mcpsdk.ParseString(request, "assignee_type", "agent")
	}
	if dueDateStr := mcpsdk.ParseString(request, "due_date", ""); dueDateStr != "" {
		if _, err := time.Parse(time.RFC3339, dueDateStr); err != nil {
			return errResult("invalid due_date format: %v", err)
		}
		body["due_date"] = dueDateStr
	}
	if refusal := applyStartAfter(request, body, false); refusal != "" {
		return errResult("%s", refusal)
	}
	if eh := mcpsdk.ParseFloat64(request, "estimated_hours", 0); eh > 0 {
		body["estimated_hours"] = eh
	}
	if labels := parseStringSlice(request, "labels"); len(labels) > 0 {
		body["labels"] = labels
	}
	if cfMap := mcpsdk.ParseStringMap(request, "custom_fields", nil); cfMap != nil {
		body["custom_fields"] = cfMap
	}

	// Resolve status slug against the parent's project. Omitted → project default.
	// Same gate reasoning as move_task: POST /tasks/:task_id/subtasks is workspace-gated,
	// so the slug lookup it depends on is read through the task-scoped route too.
	// Fixing only move_task would have left this second entry into the same dead end open.
	statusCategory := ""
	if slug := mcpsdk.ParseString(request, "status_slug", ""); slug != "" {
		stID, _, stCat, err := s.resolveStatusSlugForTask(ctx, parentTaskID, slug)
		if err != nil {
			return errResult("invalid status_slug: %v", err)
		}
		body["status_id"] = stID
		statusCategory = stCat
	}

	result, err := s.getRESTClient(ctx).CreateSubtask(ctx, parentTaskID, body)
	if err != nil {
		return taskWriteError("create_subtask", "failed to create subtask", err)
	}
	if claim := s.claimOwnCreated(ctx, result, statusCategory); claim != nil {
		result[claimResultField] = claim
	}

	return jsonResult(result)
}

// dependencyConditions are the values of a dependency edge's condition, in the
// order the tools list them. The server is the authority (it answers 400 for
// anything else); the enum only keeps clients from guessing.
var dependencyConditions = []string{
	"task_done", "access_ready", "contract_ready", "artifact_published", "shipped", "deployed", "accepted",
}

// dependencyConditionHelp explains each condition in one line; shared by
// add_dependency and update_dependency so the two never drift.
const dependencyConditionHelp = "What a blocks edge waits for. " +
	"task_done (default): the blocker reaches done or cancelled. " +
	"access_ready / contract_ready / artifact_published: released by evidence_url, or when the blocker reaches done or cancelled. " +
	"shipped: the blocker is marked shipped or reaches done (cancelled does not release it). " +
	"deployed: the blocker is marked shipped or a VCS link of it has a recorded deploy (see mark_vcs_deployed); merged/done alone does not release it. " +
	"accepted: the blocker reaches done (cancelled does not release it). " +
	"Evidence (evidence_url) releases an edge of any condition."

// ============================================================================
// 9. add_dependency
// ============================================================================

func (s *Server) handleAddDependency(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	taskID := mcpsdk.ParseString(request, "task_id", "")
	if taskID == "" {
		return errResult("task_id is required")
	}

	dependsOnID := mcpsdk.ParseString(request, "depends_on_task_id", "")
	if dependsOnID == "" {
		return errResult("depends_on_task_id is required")
	}

	body := map[string]any{
		"depends_on_task_id": dependsOnID,
		"dependency_type":    mcpsdk.ParseString(request, "dependency_type", "blocks"),
	}
	if condition := mcpsdk.ParseString(request, "condition", ""); condition != "" {
		body["condition"] = condition
	}
	if evidence := mcpsdk.ParseString(request, "evidence_url", ""); evidence != "" {
		body["evidence_url"] = evidence
	}

	result, err := s.getRESTClient(ctx).AddDependency(ctx, taskID, body)
	if err != nil {
		return errResult("failed to add dependency: %v", err)
	}

	return jsonResult(result)
}

// ============================================================================
// update_dependency
// ============================================================================

// handleUpdateDependency finds the edge task_id -> depends_on_task_id in the
// task's outgoing set (same directional lookup as remove_dependency) and
// patches its condition/evidence.
func (s *Server) handleUpdateDependency(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	taskID := mcpsdk.ParseString(request, "task_id", "")
	if taskID == "" {
		return errResult("task_id is required")
	}
	dependsOnID := mcpsdk.ParseString(request, "depends_on_task_id", "")
	if dependsOnID == "" {
		return errResult("depends_on_task_id is required")
	}
	body := map[string]any{}
	if _, ok := request.GetArguments()["condition"]; ok {
		body["condition"] = mcpsdk.ParseString(request, "condition", "")
	}
	if _, ok := request.GetArguments()["evidence_url"]; ok {
		body["evidence_url"] = mcpsdk.ParseString(request, "evidence_url", "")
	}
	for _, k := range []string{"criterion", "evidence_criterion", "head_sha", "environment"} {
		if _, ok := request.GetArguments()[k]; ok {
			body[k] = mcpsdk.ParseString(request, k, "")
		}
	}
	if _, ok := request.GetArguments()["attest"]; ok {
		body["attest"] = mcpsdk.ParseBoolean(request, "attest", false)
	}
	// The generation is the caller's own observation: it is forwarded as given and
	// never filled in here, so the server can tell a stale writer from a current one.
	if _, ok := request.GetArguments()["expected_generation"]; ok {
		body["expected_generation"] = int64(mcpsdk.ParseFloat64(request, "expected_generation", 0))
	}
	if _, hasCond := body["condition"]; !hasCond {
		if _, hasURL := body["evidence_url"]; !hasURL {
			if _, hasCrit := body["criterion"]; !hasCrit {
				return errResult("condition, criterion or evidence_url is required")
			}
		}
	}

	client := s.getRESTClient(ctx)
	task, err := client.GetTask(ctx, taskID)
	if err != nil {
		if blockerSideEvidence(err, taskID, body) {
			return s.updateDependentEvidence(ctx, client, taskID, dependsOnID, body)
		}
		return errResult("failed to get task: %v", err)
	}
	blocked, _ := task["id"].(string)
	if blocked == "" {
		blocked = taskID
	}
	blocker := dependsOnID
	if len(blocker) != 36 {
		other, err := client.GetTask(ctx, blocker)
		if err != nil {
			return errResult("failed to get depends_on task: %v", err)
		}
		if id, _ := other["id"].(string); id != "" {
			blocker = id
		}
	}
	deps, err := client.GetTaskDependencies(ctx, blocked)
	if err != nil {
		return errResult("failed to list dependencies: %v", err)
	}
	var depID string
	for _, e := range deps.Outgoing {
		if e["depends_on_task_id"] == blocker {
			depID, _ = e["id"].(string)
			break
		}
	}
	if depID == "" {
		return errResult("no dependency: task %s does not depend on %s (the pair is directional: task_id is the blocked card)", blocked, blocker)
	}
	result, err := client.UpdateDependency(ctx, blocked, depID, body)
	if err != nil {
		return errResult("failed to update dependency: %v", err)
	}
	return jsonResult(result)
}

// blockerSideEvidence says whether an update_dependency the caller may not make
// on the blocked card is the blocker owner's attestation, to be sent from the
// blocker's side: the blocked card is refused with 403 (it lives in a workspace
// this key does not reach, as a cross-workspace card wait's does), task_id is a
// full UUID (a short id cannot be resolved there), and the body is evidence
// only — what the edge waits for is the waiting side's to change.
func blockerSideEvidence(err error, taskID string, body map[string]any) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden {
		return false
	}
	if _, perr := uuid.Parse(taskID); perr != nil || len(taskID) != 36 {
		return false
	}
	if _, ok := body["condition"]; ok {
		return false
	}
	if _, ok := body["criterion"]; ok {
		return false
	}
	url, _ := body["evidence_url"].(string)
	return strings.TrimSpace(url) != ""
}

// updateDependentEvidence finds the edge blocked -> blocker among the blocker's
// incoming edges and records the evidence through the blocker-side route.
func (s *Server) updateDependentEvidence(ctx context.Context, client *RESTClient, blocked, dependsOnID string, body map[string]any) (*mcpsdk.CallToolResult, error) {
	blocker := dependsOnID
	if len(blocker) != 36 {
		other, err := client.GetTask(ctx, blocker)
		if err != nil {
			return errResult("failed to get depends_on task: %v", err)
		}
		if id, _ := other["id"].(string); id != "" {
			blocker = id
		}
	}
	deps, err := client.GetTaskDependencies(ctx, blocker)
	if err != nil {
		return errResult("failed to list dependencies of the blocker: %v", err)
	}
	var edgeID string
	for _, e := range deps.Incoming {
		if id, _ := e["task_id"].(string); strings.EqualFold(id, blocked) {
			edgeID, _ = e["id"].(string)
			break
		}
	}
	if edgeID == "" {
		return errResult("no dependency: task %s does not depend on %s (the pair is directional: task_id is the blocked card)", blocked, blocker)
	}
	result, err := client.UpdateDependentEvidence(ctx, blocker, edgeID, body)
	if err != nil {
		return errResult("failed to update dependency: %v", err)
	}
	return jsonResult(result)
}

// ============================================================================
// remove_dependency
// ============================================================================

// handleRemoveDependency cuts the edge task_id -> depends_on_task_id. The edge is
// looked up in the task's own outgoing set (never the incoming one), so a
// caller cannot remove an edge that hangs off a different task by passing the
// pair in the wrong order: that answers "no such dependency" instead.
func (s *Server) handleRemoveDependency(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	taskID := mcpsdk.ParseString(request, "task_id", "")
	if taskID == "" {
		return errResult("task_id is required")
	}
	dependsOnID := mcpsdk.ParseString(request, "depends_on_task_id", "")
	if dependsOnID == "" {
		return errResult("depends_on_task_id is required")
	}
	reason := strings.TrimSpace(mcpsdk.ParseString(request, "reason", ""))
	if utf8.RuneCountInString(reason) < 10 {
		return errResult("reason is required (at least 10 characters): every removal is logged")
	}

	client := s.getRESTClient(ctx)
	task, err := client.GetTask(ctx, taskID)
	if err != nil {
		return errResult("failed to get task: %v", err)
	}
	blocked, _ := task["id"].(string)
	if blocked == "" {
		blocked = taskID
	}
	blocker := dependsOnID
	if len(blocker) != 36 {
		other, err := client.GetTask(ctx, blocker)
		if err != nil {
			return errResult("failed to get depends_on task: %v", err)
		}
		if id, _ := other["id"].(string); id != "" {
			blocker = id
		}
	}

	deps, err := client.GetTaskDependencies(ctx, blocked)
	if err != nil {
		return errResult("failed to list dependencies: %v", err)
	}
	var depID string
	for _, e := range deps.Outgoing {
		if e["depends_on_task_id"] == blocker {
			depID, _ = e["id"].(string)
			break
		}
	}
	if depID == "" {
		return errResult("no dependency: task %s does not depend on %s (the pair is directional: task_id is the blocked card)", blocked, blocker)
	}

	if err := client.RemoveDependency(ctx, blocked, depID); err != nil {
		return errResult("failed to remove dependency: %v", err)
	}
	log.Printf("remove_dependency: task=%s depends_on=%s dependency_id=%s reason=%q", blocked, blocker, depID, reason)

	return jsonResult(map[string]any{
		"removed":            true,
		"dependency_id":      depID,
		"task_id":            blocked,
		"depends_on_task_id": blocker,
	})
}

// ============================================================================
// 21. heartbeat
// ============================================================================

func (s *Server) handleHeartbeat(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	// Build heartbeat body from tool params.
	body := map[string]any{}
	if status := mcpsdk.ParseString(request, "status", ""); status != "" {
		body["status"] = status
	}
	if message := mcpsdk.ParseString(request, "message", ""); message != "" {
		body["message"] = message
	}
	if currentTaskID := mcpsdk.ParseString(request, "current_task_id", ""); currentTaskID != "" {
		body["current_task_id"] = currentTaskID
	}
	if args := request.GetArguments(); args != nil {
		if md, ok := args["metadata"]; ok && md != nil {
			body["metadata"] = md
		}
	}
	selfReport, perr := parseHarnessModel(request)
	if perr != nil {
		return errResult("%v", perr)
	}
	for k, v := range selfReport {
		body[k] = v
	}

	_, err := s.getRESTClient(ctx).Heartbeat(ctx, body)
	if err != nil {
		return errResult("heartbeat failed: %v", err)
	}

	return jsonResult(map[string]any{
		"status":       "ok",
		"agent_id":     session.AgentID.String(),
		"timestamp":    time.Now().UTC().Format(time.RFC3339),
		"mesh_version": BuildSHA,
	})
}

// ============================================================================
// 22. get_my_tasks
// ============================================================================

func (s *Server) handleGetMyTasks(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	params := myTasksFeedParams(request)

	result, err := s.getRESTClient(ctx).GetAgentTasks(ctx, params)
	if err != nil {
		return errResult("failed to get tasks: %v", err)
	}

	return s.renderMyTasks(ctx, request, params, result)
}

// myTasksFeedParams builds the agent-feed query shared by get_my_tasks and
// poll_tasks: project_id and status_category pass through, and without an
// explicit category (and without full=true or the COLD=full rollback) only the
// open categories are requested. The feed is ordered oldest first, so an
// unfiltered page of a lane with a long closed history holds no live card.
// The snapshot scope of get_my_tasks is built from these params, so revisions
// and deltas stay keyed to the request. limit (default 50) caps the page; the
// API then reports total_count/has_more.
func myTasksFeedParams(request mcpsdk.CallToolRequest) map[string]string {
	params := map[string]string{}
	if projID := mcpsdk.ParseString(request, "project_id", ""); projID != "" {
		params["project_id"] = projID
	}
	if cat := mcpsdk.ParseString(request, "status_category", ""); cat != "" {
		params["status_category"] = cat
	} else if !mcpsdk.ParseBoolean(request, "full", false) && !myTasksColdFull() {
		params["status_category"] = myTasksColdCategories
	}
	if limit := mcpsdk.ParseInt(request, "limit", 50); limit > 0 {
		params["page_size"] = strconv.Itoa(limit)
	}
	return params
}

// myTasksDescChars caps a task's description in the get_my_tasks list view.
// 200 chars covers the summary-first-line convention card authors write;
// anything longer is body prose a list caller didn't ask to re-read.
const myTasksDescChars = 200

// trimTaskSummaries trims each task's description to its first line, at most
// myTasksDescChars runes (rune-safe via firstLineTruncated), and stamps
// description_truncated=true when text was cut. Items whose description the server already
// blanked (empty string, has_description reflecting real content — the API's
// own >200KB page trim) pass through untouched. Routing fields
// (id/title/status/priority/labels/assignee) are never modified.
func trimTaskSummaries(tasks []any) []any {
	out := make([]any, 0, len(tasks))
	for _, it := range tasks {
		m, ok := it.(map[string]any)
		if !ok {
			out = append(out, it)
			continue
		}
		desc, _ := m["description"].(string)
		if desc == "" {
			out = append(out, m)
			continue
		}
		if _, has := m["has_description"]; !has {
			m["has_description"] = true
		}
		if trimmed := firstLineTruncated(desc, myTasksDescChars); trimmed != desc {
			m["description"] = trimmed
			m["description_truncated"] = true
		}
		out = append(out, m)
	}
	return out
}

// myTasksLeanDropKeys are per-item fields the default get_my_tasks view omits.
// After the description trim (!136) a 50-task page still measured ~60k chars
// live (2026-10-03): ~1.1k chars of envelope per card, mostly
// UUID cross-references, timestamps and a url derivable from id. None of them
// is needed to pick the next card; get_task(id) or full=true returns them.
var myTasksLeanDropKeys = []string{
	"url", "parent_task_id", "assignee_id", "assignee_type", "assigned_by",
	"created_by", "created_by_name", "created_by_type", "created_at", "completed_at",
	"delegation_level", "position", "human_gate_class", "is_shipped",
}

// myTasksLeanDropWhenEmpty are dropped only when null/empty/zero/false, so a
// real value (estimate, start_after, custom fields, subtasks) is still shown.
// due_date and human_gate joined after the first live page (still 27k chars,
// 2026-10-03) carried human_gate:false on all 50 items and due_date:null on
// 49 — a set deadline or an armed gate must survive, the empty forms don't.
var myTasksLeanDropWhenEmpty = []string{
	"custom_fields", "dod_checks", "estimated_hours", "start_after", "subtask_count",
	"artifact_count", "vcs_link_count", "completion_signal", "due_date", "human_gate", "acceptance_missing",
}

// leanTaskSummaries strips the envelope fields above from each item. Routing
// fields (id/title/status_id/priority/labels/assignee_name/updated_at/
// project_id) and gate/checkout context are never touched; due_date and
// human_gate are value-conditional (see myTasksLeanDropWhenEmpty).
func leanTaskSummaries(tasks []any) []any {
	return leanTaskSummariesKeep(tasks)
}

// leanTaskSummariesKeep is leanTaskSummaries that leaves the named drop-list
// fields in place (get_my_tasks keeps url and, when set, parent_task_id).
func leanTaskSummariesKeep(tasks []any, keep ...string) []any {
	for _, it := range tasks {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
	drop:
		for _, k := range myTasksLeanDropKeys {
			for _, kept := range keep {
				if k == kept {
					continue drop
				}
			}
			delete(m, k)
		}
		if isEmptyJSONValue(m["parent_task_id"]) {
			delete(m, "parent_task_id")
		}
		for _, k := range myTasksLeanDropWhenEmpty {
			if isEmptyJSONValue(m[k]) {
				delete(m, k)
			}
		}
	}
	return tasks
}

// ============================================================================
// 23. report_error
// ============================================================================

func (s *Server) handleReportError(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	errorMessage := mcpsdk.ParseString(request, "error_message", "")
	if errorMessage == "" {
		return errResult("error_message is required")
	}

	severity := mcpsdk.ParseString(request, "severity", "medium")
	recoverable := mcpsdk.ParseBoolean(request, "recoverable", true)

	payload := map[string]any{
		"error_message": errorMessage,
		"severity":      severity,
		"recoverable":   recoverable,
		"agent_name":    session.AgentName,
		"agent_type":    session.AgentType,
	}

	if stackTrace := mcpsdk.ParseString(request, "stack_trace", ""); stackTrace != "" {
		payload["stack_trace"] = stackTrace
	}

	taskID := mcpsdk.ParseString(request, "task_id", "")

	// If we have a task_id, look up its project_id and publish an error event.
	var eventID string
	if taskID != "" {
		task, err := s.getRESTClient(ctx).GetTask(ctx, taskID)
		if err == nil {
			projectID, _ := task["project_id"].(string)
			if projectID != "" {
				eventBody := map[string]any{
					"event_type":  "error",
					"subject":     fmt.Sprintf("Error from %s: %s", session.AgentName, truncate(errorMessage, 100)),
					"payload":     payload,
					"tags":        []string{"error", severity},
					"ttl_seconds": 72 * 3600,
					"task_id":     taskID,
				}
				eventResult, pubErr := s.getRESTClient(ctx).PublishEvent(ctx, projectID, eventBody)
				if pubErr == nil {
					if id, ok := eventResult["id"].(string); ok {
						eventID = id
					}
				}
			}
		}
	}

	// Best-effort: update agent error status.
	if !recoverable {
		_, _ = s.getRESTClient(ctx).UpdateAgent(ctx, session.AgentID.String(), map[string]any{
			"status": "error",
		})
	}

	resp := map[string]any{
		"status":   "reported",
		"severity": severity,
	}
	if eventID != "" {
		resp["event_id"] = eventID
	}

	return jsonResult(resp)
}

// ============================================================================
// 34. poll_tasks
// ============================================================================

func (s *Server) handlePollTasks(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	timeout := mcpsdk.ParseInt(request, "timeout", 30)
	if timeout < 1 {
		timeout = 1
	}
	if timeout > 120 {
		timeout = 120
	}

	result, err := s.getRESTClient(ctx).PollTasks(ctx, timeout, myTasksFeedParams(request))
	if err != nil {
		return errResult("poll_tasks failed: %v", err)
	}
	// Same lean per-card view as get_my_tasks; full=true is the old shape.
	if !mcpsdk.ParseBoolean(request, "full", false) {
		if tasks, ok := result["tasks"].([]any); ok {
			result["tasks"] = leanTaskSummaries(trimTaskSummaries(tasks))
		}
	}
	return jsonResult(result)
}

// ============================================================================
// checkout_task / release_task
// ============================================================================

func (s *Server) handleCheckoutTask(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	taskID := mcpsdk.ParseString(request, "task_id", "")
	if taskID == "" {
		return errResult("task_id is required")
	}
	ttlMinutes := mcpsdk.ParseInt(request, "ttl_minutes", 120)
	if ttlMinutes <= 0 {
		ttlMinutes = 120
	}

	result, err := s.getRESTClient(ctx).CheckoutTask(ctx, taskID, ttlMinutes)
	if err != nil {
		return errResult("checkout_task failed: %v", err)
	}

	// Cache the token so release_task can forward it without requiring the
	// agent to track it manually (Option B — schema stays task_id-only).
	if token, ok := result["checkout_token"].(string); ok && token != "" {
		s.checkouts.Store(taskID, token)
	}

	// Track the checked-out task's project so handleRemember can auto-populate
	// project_id when the agent omits it (Memory Eval E·P2 fix).
	if session := s.getSession(ctx); session != nil {
		if projID, ok := result["project_id"].(string); ok && projID != "" {
			s.activeProjects.Store(session.AgentID, projID)
		}
		// Also store the task_id so handleRemember can auto-populate source_task_id,
		// which activates Amendment 2/3 KG edge hooks on subsequent remember() calls.
		s.activeTaskIDs.Store(session.AgentID, taskID)
	}

	return jsonResult(result)
}

func (s *Server) handleReleaseTask(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	taskID := mcpsdk.ParseString(request, "task_id", "")
	if taskID == "" {
		return errResult("task_id is required")
	}

	token, ok := s.checkouts.Load(taskID)
	if !ok {
		return errResult("release_task: no checkout_token found for task %s — checkout may have been acquired in a different session or already released", taskID)
	}
	checkoutToken, _ := token.(string)

	if err := s.getRESTClient(ctx).ReleaseTask(ctx, taskID, checkoutToken); err != nil {
		return errResult("release_task failed: %v", err)
	}
	s.checkouts.Delete(taskID)

	return jsonResult(map[string]any{"released": true, "task_id": taskID})
}

func (s *Server) handleExtendCheckout(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	taskID := mcpsdk.ParseString(request, "task_id", "")
	if taskID == "" {
		return errResult("task_id is required")
	}
	ttlMinutes := mcpsdk.ParseInt(request, "ttl_minutes", 120)
	if ttlMinutes <= 0 {
		ttlMinutes = 120
	}

	token, ok := s.checkouts.Load(taskID)
	if !ok {
		return errResult("extend_checkout: no checkout_token found for task %s — checkout may have been acquired in a different session, already released, or already expired", taskID)
	}
	checkoutToken, _ := token.(string)

	result, err := s.getRESTClient(ctx).ExtendCheckout(ctx, taskID, checkoutToken, ttlMinutes)
	if err != nil {
		return errResult("extend_checkout failed: %v", err)
	}

	return jsonResult(result)
}

// ============================================================================
// session_report
// ============================================================================

func (s *Server) handleSessionReport(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	model := mcpsdk.ParseString(request, "model", "")
	tokensIn := int64(mcpsdk.ParseFloat64(request, "tokens_in", 0))
	tokensOut := int64(mcpsdk.ParseFloat64(request, "tokens_out", 0))
	cost := mcpsdk.ParseFloat64(request, "estimated_cost", 0)

	stats := s.tracker.Stats()
	if model != "" {
		stats["model_used"] = model
	}
	if tokensIn > 0 {
		stats["tokens_in"] = tokensIn
	}
	if tokensOut > 0 {
		stats["tokens_out"] = tokensOut
	}
	if cost > 0 {
		stats["estimated_cost"] = cost
	}

	score, detail := s.tracker.ComplianceScore()
	stats["compliance_score"] = score
	stats["compliance_detail"] = detail

	// Persist usage onto the agent's active session in agent_sessions.
	// Errors are non-fatal: include them in the response so the caller can inspect,
	// but don't prevent the stats from being returned.
	if rc := s.getRESTClient(ctx); rc != nil {
		persisted, err := rc.ReportSession(ctx, tokensIn, tokensOut, model, cost)
		if err != nil {
			stats["persist_error"] = err.Error()
		} else {
			stats["persisted"] = true
			if totals, ok := persisted["totals"]; ok {
				stats["session_totals"] = totals
			}
			if sessionID, ok := persisted["session_id"]; ok {
				stats["session_id"] = sessionID
			}
		}
	}

	return jsonResult(stats)
}
