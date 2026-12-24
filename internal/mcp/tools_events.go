package mcp

import (
	"context"
	"fmt"
	"strconv"
	"time"

	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

// ============================================================================
// 16. publish_event
// ============================================================================

func (s *Server) handlePublishEvent(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	projectID := mcpsdk.ParseString(request, "project_id", "")
	if projectID == "" {
		return errResult("project_id is required")
	}

	eventType := mcpsdk.ParseString(request, "event_type", "")
	if eventType == "" {
		return errResult("event_type is required")
	}

	subject := mcpsdk.ParseString(request, "subject", "")
	if subject == "" {
		return errResult("subject is required")
	}

	payload := mcpsdk.ParseStringMap(request, "payload", nil)
	if payload == nil {
		payload = map[string]any{}
	}

	ttlHours := mcpsdk.ParseInt(request, "ttl_hours", 24)

	body := map[string]any{
		"event_type":  eventType,
		"subject":     subject,
		"payload":     payload,
		"ttl_seconds": ttlHours * 3600,
	}

	if taskID := mcpsdk.ParseString(request, "task_id", ""); taskID != "" {
		body["task_id"] = taskID
	}
	if tags := parseStringSlice(request, "tags"); len(tags) > 0 {
		body["tags"] = tags
	}

	// Parse optional memory hint — passed through to the API for persistence.
	if memoryHint := request.GetArguments()["memory"]; memoryHint != nil {
		body["memory_hint"] = memoryHint
	}

	result, err := s.getRESTClient(ctx).PublishEvent(ctx, projectID, body)
	if err != nil {
		return errResult("failed to publish event: %v", err)
	}

	if warn := s.contextWarning(); warn != "" {
		result["_mesh_warning"] = warn
	}

	return jsonResult(result)
}

// ============================================================================
// 17. publish_summary
// ============================================================================

func (s *Server) handlePublishSummary(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	projectID := mcpsdk.ParseString(request, "project_id", "")
	if projectID == "" {
		return errResult("project_id is required")
	}

	summary := mcpsdk.ParseString(request, "summary", "")
	if summary == "" {
		return errResult("summary is required")
	}

	payload := map[string]any{
		"summary":    summary,
		"agent_name": session.AgentName,
		"agent_type": session.AgentType,
	}

	if kd := parseStringSlice(request, "key_decisions"); len(kd) > 0 {
		payload["key_decisions"] = kd
	}
	if ac := parseStringSlice(request, "artifacts_created"); len(ac) > 0 {
		payload["artifacts_created"] = ac
	}
	if bl := parseStringSlice(request, "blockers"); len(bl) > 0 {
		payload["blockers"] = bl
	}
	if ns := parseStringSlice(request, "next_steps"); len(ns) > 0 {
		payload["next_steps"] = ns
	}
	if metrics := mcpsdk.ParseStringMap(request, "metrics", nil); metrics != nil {
		payload["metrics"] = metrics
	}

	body := map[string]any{
		"event_type":  "summary",
		"subject":     fmt.Sprintf("Work summary from %s", session.AgentName),
		"payload":     payload,
		"tags":        []string{"summary", session.AgentName},
		"ttl_seconds": 24 * 3600,
	}

	if taskID := mcpsdk.ParseString(request, "task_id", ""); taskID != "" {
		body["task_id"] = taskID
	}

	result, err := s.getRESTClient(ctx).PublishEvent(ctx, projectID, body)
	if err != nil {
		return errResult("failed to publish summary: %v", err)
	}

	return jsonResult(result)
}

// ============================================================================
// 18. get_context
// ============================================================================

func (s *Server) handleGetContext(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	projectID := mcpsdk.ParseString(request, "project_id", "")
	if projectID == "" {
		return errResult("project_id is required")
	}

	params := map[string]string{}

	limit := mcpsdk.ParseInt(request, "limit", 50)
	if limit > 0 {
		params["page_size"] = strconv.Itoa(limit)
	}

	// The schema advertises `since` as an RFC3339 lower bound and the handler used to
	// drop it, so a caller narrowing the window silently got the default one instead.
	// The API spells the same filter `date_from` (listEventsQuery.DateFrom).
	if since := mcpsdk.ParseString(request, "since", ""); since != "" {
		if _, err := time.Parse(time.RFC3339, since); err != nil {
			return errResult("invalid since format, expected RFC3339: %v", err)
		}
		params["date_from"] = since
	}

	if eventTypes := parseStringSlice(request, "event_types"); len(eventTypes) > 0 {
		params["event_type"] = eventTypes[0]
	}

	if tags := parseStringSlice(request, "tags"); len(tags) > 0 {
		params["tags"] = tags[0]
	}

	result, err := s.getRESTClient(ctx).GetContext(ctx, projectID, params)
	if err != nil {
		return errResult("failed to get context: %v", err)
	}

	// Normalize to match expected format with events + count.
	resp := map[string]any{}
	if items, ok := result["items"]; ok {
		count := 0
		if arr, ok := items.([]any); ok {
			count = len(arr)
		}
		resp["events"] = items
		resp["count"] = count
	} else {
		// Pass through as-is if the response is already in the expected shape.
		for k, v := range result {
			resp[k] = v
		}
	}

	// Also fetch project knowledge and merge it (non-fatal if it fails).
	knowledge, knowledgeErr := s.getRESTClient(ctx).GetProjectKnowledge(ctx, projectID, 100, 0, 0, "", false)
	if knowledgeErr == nil {
		// Prefer the "items" slice if present, otherwise embed the full response.
		if items, ok := knowledge["items"]; ok {
			resp["project_knowledge"] = items
		} else {
			resp["project_knowledge"] = knowledge
		}
	}
	// knowledgeErr is intentionally ignored — context events are still useful without it.

	s.recordMemoryRead(ctx, "get_context")
	return jsonResult(resp)
}

// ============================================================================
// 19. get_task_context
// ============================================================================

func (s *Server) handleGetTaskContext(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	taskID := mcpsdk.ParseString(request, "task_id", "")
	if taskID == "" {
		return errResult("task_id is required")
	}

	// Resolve a 6–12 hex short-ID prefix onto the task first, exactly like
	// get_task: the /tasks/:id/context route parses the path id as a strict
	// UUID and answers 400 "invalid task_id" for the short form (live red
	// 02.10: get_task_context('<short id>')). Full UUIDs skip the
	// extra hop; unknown and ambiguous prefixes surface the resolver's own
	// verdict as a normal tool error without any context read.
	resolvedID := taskID
	if len(taskID) != 36 {
		resolved, err := s.getRESTClient(ctx).GetTask(ctx, taskID)
		if err != nil {
			return errResult("failed to get task context: %v", err)
		}
		if id, _ := resolved["id"].(string); id != "" {
			resolvedID = id
		}
	}

	result, err := s.getRESTClient(ctx).GetTaskContext(ctx, resolvedID)
	if err != nil {
		return errResult("failed to get task context: %v", err)
	}

	// If the task is part of a recurring series, enrich the response with
	// schedule info and previous instance summary from the history endpoint.
	task, _ := result["task"].(map[string]any)
	if task != nil {
		if scheduleID, ok := task["recurring_schedule_id"].(string); ok && scheduleID != "" {
			// Fetch the most recent instances (page_size=2: current + previous).
			history, histErr := s.getRESTClient(ctx).GetRecurringHistory(ctx, scheduleID, map[string]string{
				"page_size": "2",
			})
			if histErr == nil {
				instanceNumber, _ := task["recurring_instance_number"].(float64)
				recurringBlock := map[string]any{
					"schedule_id":     scheduleID,
					"instance_number": int(instanceNumber),
					"history_url":     fmt.Sprintf("/api/v1/recurring/%s/history", scheduleID),
				}

				// Extract previous_instance from history items (skip current instance).
				if items, ok := history["items"].([]any); ok {
					for _, item := range items {
						inst, ok := item.(map[string]any)
						if !ok {
							continue
						}
						instNum, _ := inst["instance_number"].(float64)
						if int(instNum) < int(instanceNumber) {
							recurringBlock["previous_instance"] = inst
							break
						}
					}
				}

				result["recurring"] = recurringBlock
			}
		}
	}

	if task != nil {
		if projectID, _ := task["project_id"].(string); projectID != "" {
			if block := s.latestProjectUpdateBlock(ctx, projectID); block != nil {
				result["project_update"] = block
			}
		}
	}

	if arts, ok := result["artifacts"]; ok {
		shapeArtifactList(arts)
	}
	s.recordMemoryRead(ctx, "get_task_context")
	return jsonResult(result)
}

// ============================================================================
// 20. subscribe_events
// ============================================================================

func (s *Server) handleSubscribeEvents(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	projectID := mcpsdk.ParseString(request, "project_id", "")
	eventTypes := parseStringSlice(request, "event_types")
	callbackURL := mcpsdk.ParseString(request, "callback_url", "")

	// If callback_url is provided, persist it on the agent via PATCH /agents/me (self-service, no admin RBAC).
	if callbackURL != "" {
		client := s.getRESTClient(ctx)
		_, err := client.UpdateMe(ctx, map[string]any{
			"callback_url": callbackURL,
		})
		if err != nil {
			return errResult("failed to set callback_url: %v", err)
		}
	}

	baseURL := s.getRESTClient(ctx).BaseURL()

	return jsonResult(map[string]any{
		"status":       "configured",
		"agent_id":     session.AgentID.String(),
		"project_id":   projectID,
		"event_types":  eventTypes,
		"callback_url": callbackURL,
		"push_endpoints": map[string]any{
			"sse":       baseURL + "/api/v1/agents/me/events/stream",
			"long_poll": baseURL + "/api/v1/agents/me/tasks/poll?timeout=30",
		},
		"message": "Push notifications configured. Available mechanisms: (1) callback_url — Mesh POSTs events to your URL, (2) SSE — connect to events/stream for real-time, (3) long-poll — call tasks/poll or use the poll_tasks MCP tool to block until new assignment.",
	})
}
