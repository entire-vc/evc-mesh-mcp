package mcp

import (
	"context"

	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

// ============================================================================
// 1. list_projects
// ============================================================================

func (s *Server) handleListProjects(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	wsIDStr := mcpsdk.ParseString(request, "workspace_id", "")
	includeArchived := mcpsdk.ParseBoolean(request, "include_archived", false)

	wsID := session.WorkspaceID.String()
	if wsIDStr != "" {
		wsID = wsIDStr
	}

	result, err := s.getRESTClient(ctx).ListProjects(ctx, wsID, includeArchived)
	if err != nil {
		return errResult("failed to list projects: %v", err)
	}

	return jsonResult(result)
}

// ============================================================================
// 2. get_project
// ============================================================================

func (s *Server) handleGetProject(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	projectID := mcpsdk.ParseString(request, "project_id", "")
	if projectID == "" {
		return errResult("project_id is required")
	}

	project, err := s.getRESTClient(ctx).GetProject(ctx, projectID)
	if err != nil {
		return errResult("failed to get project: %v", err)
	}

	statuses, err := s.getRESTClient(ctx).GetProjectStatuses(ctx, projectID)
	if err != nil {
		return errResult("failed to list statuses: %v", err)
	}

	fields, err := s.getRESTClient(ctx).GetProjectCustomFields(ctx, projectID)
	if err != nil {
		return errResult("failed to list custom fields: %v", err)
	}

	out := map[string]any{
		"project":       project,
		"statuses":      statuses,
		"custom_fields": fields,
	}
	if block := s.latestProjectUpdateBlock(ctx, projectID); block != nil {
		out["latest_update"] = block
	}
	return jsonResult(out)
}
