package mcp

import (
	"context"
	"fmt"
	"strconv"

	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

// ============================================================================
// 24. register_sub_agent
// ============================================================================

func (s *Server) handleRegisterSubAgent(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	name := mcpsdk.ParseString(request, "name", "")
	if name == "" {
		return errResult("name is required")
	}

	agentType := mcpsdk.ParseString(request, "agent_type", "")
	if agentType == "" {
		return errResult("agent_type is required")
	}

	capabilities := mcpsdk.ParseStringMap(request, "capabilities", nil)

	result, err := s.getRESTClient(ctx).RegisterSubAgent(
		ctx,
		session.WorkspaceID.String(),
		session.AgentID.String(),
		name,
		agentType,
		capabilities,
	)
	if err != nil {
		return errResult("failed to register sub-agent: %v", err)
	}

	return jsonResult(result)
}

// ============================================================================
// 25. list_sub_agents
// ============================================================================

func (s *Server) handleListSubAgents(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	// agent_id defaults to the calling agent.
	agentID := mcpsdk.ParseString(request, "agent_id", "")
	if agentID == "" {
		agentID = session.AgentID.String()
	}

	recursive := mcpsdk.ParseBoolean(request, "recursive", false)

	agents, err := s.getRESTClient(ctx).ListSubAgents(ctx, agentID, recursive)
	if err != nil {
		return errResult("failed to list sub-agents: %v", err)
	}

	return jsonResult(map[string]any{
		"agents": agents,
		"count":  len(agents),
	})
}

// ============================================================================
// 26. get_my_rules
// ============================================================================

func (s *Server) handleGetMyRules(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	wsID := session.WorkspaceID.String()
	projectID := mcpsdk.ParseString(request, "project_id", "")

	var path string
	if projectID != "" {
		path = fmt.Sprintf("/api/v1/projects/%s/rules/effective", projectID)
	} else {
		path = fmt.Sprintf("/api/v1/workspaces/%s/rules/effective", wsID)
	}

	result, err := s.getRESTClient(ctx).GetEffectiveRules(ctx, path)
	if err != nil {
		return errResult("failed to get rules: %v", err)
	}

	rules, _ := result["items"].([]interface{})
	summary := buildRulesSummary(rules)

	return jsonResult(map[string]any{
		"rules":   rules,
		"summary": summary,
		"count":   len(rules),
	})
}

// ============================================================================
// 27. get_project_rules
// ============================================================================

func (s *Server) handleGetProjectRules(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	projectID := mcpsdk.ParseString(request, "project_id", "")
	if projectID == "" {
		return errResult("project_id is required")
	}

	result, err := s.getRESTClient(ctx).GetEffectiveRules(ctx, fmt.Sprintf("/api/v1/projects/%s/rules", projectID))
	if err != nil {
		return errResult("failed to get project rules: %v", err)
	}

	return jsonResult(result)
}

// buildRulesSummary generates a plain-English summary of effective rules for LLMs.
func buildRulesSummary(rules []interface{}) string {
	if len(rules) == 0 {
		return "No governance rules apply to you in this context."
	}

	summary := fmt.Sprintf("%d rule(s) apply: ", len(rules))
	for i, r := range rules {
		rMap, ok := r.(map[string]interface{})
		if !ok {
			continue
		}
		name, _ := rMap["name"].(string)
		enforcement, _ := rMap["enforcement"].(string)
		if i > 0 {
			summary += "; "
		}
		summary += fmt.Sprintf("%s (%s)", name, enforcement)
	}
	return summary
}

// ============================================================================
// 28. get_team_directory
// ============================================================================

func (s *Server) handleGetTeamDirectory(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	result, err := s.getRESTClient(ctx).GetTeamDirectory(ctx, session.WorkspaceID.String())
	if err != nil {
		return errResult("failed to get team directory: %v", err)
	}

	if mcpsdk.ParseBoolean(request, "full", false) {
		return jsonResult(result)
	}
	return jsonResult(compactTeamDirectory(result))
}

// teamDirectoryZoneChars caps the project column (responsibility_zone) in
// the compact directory to one line. A live probe put the zone column at 54%
// of the whole compact payload — 200 CHARS is up to 400 BYTES of UTF-8
// Russian, and team growth multiplied it. 60 chars still name the zone; the
// full text is a full=true field.
const teamDirectoryZoneChars = 60

// teamDirectoryColumns are the row-array columns compactTeamDirectory emits
// for both "agents" and "humans", in this order.
var teamDirectoryColumns = []string{"id", "name", "role", "project", "status"}

// compactTeamDirectory trims the full team-directory dump (~35 fields per
// agent: heartbeat text, capabilities map, accepts_from, three timestamps,
// is_home/is_stale, parent_agent_id, working_hours, ...) to a row-array
// table of the fields routing decisions actually use: identity (id/name),
// role, project/zone, and status. Full profiles remain one full=true call
// away.
//
// "status" is computed_status, not the raw status field — get_team_directory's
// own status lies (liveness is computed_status + heartbeat age, not
// status), so surfacing the trustworthy field under a
// plain "status" column here is a deliberate correction, not an oversight.
func compactTeamDirectory(full map[string]any) map[string]any {
	out := map[string]any{
		"workspace": full["workspace"],
		"columns":   teamDirectoryColumns,
		"agents":    compactTeamDirectoryRows(full["agents"]),
		"humans":    compactTeamDirectoryRows(full["humans"]),
		"note":      "Compact rows: id/name/role/project/status (project = responsibility_zone, one line ≤60 chars; status = computed_status). full=true returns full profiles.",
	}
	return out
}

func compactTeamDirectoryRows(members any) [][]any {
	items, _ := members.([]any)
	rows := make([][]any, 0, len(items))
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		status, _ := m["computed_status"].(string)
		if status == "" {
			status, _ = m["status"].(string)
		}
		var zone any = m["responsibility_zone"]
		if z, ok := zone.(string); ok {
			zone = firstLineTruncated(z, teamDirectoryZoneChars)
		}
		rows = append(rows, []any{
			m["id"],
			m["name"],
			m["role"],
			zone,
			status,
		})
	}
	return rows
}

// ============================================================================
// 29. get_assignment_rules
// ============================================================================

func (s *Server) handleGetAssignmentRules(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	projectID := mcpsdk.ParseString(request, "project_id", "")
	if projectID == "" {
		return errResult("project_id is required")
	}

	result, err := s.getRESTClient(ctx).GetAssignmentRules(ctx, projectID)
	if err != nil {
		return errResult("failed to get assignment rules: %v", err)
	}

	return jsonResult(result)
}

// ============================================================================
// 30. get_workflow_rules
// ============================================================================

func (s *Server) handleGetWorkflowRules(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	projectID := mcpsdk.ParseString(request, "project_id", "")
	if projectID == "" {
		return errResult("project_id is required")
	}

	result, err := s.getRESTClient(ctx).GetWorkflowRules(ctx, projectID)
	if err != nil {
		return errResult("failed to get workflow rules: %v", err)
	}

	return jsonResult(result)
}

// ============================================================================
// 31. update_agent_profile
// ============================================================================

func (s *Server) handleUpdateAgentProfile(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	args := request.GetArguments()
	body := map[string]any{}

	if _, ok := args["role"]; ok {
		body["role"] = mcpsdk.ParseString(request, "role", "")
	}
	if caps := parseStringSlice(request, "capabilities"); len(caps) > 0 {
		body["capabilities"] = caps
	}
	if _, ok := args["responsibility_zone"]; ok {
		body["responsibility_zone"] = mcpsdk.ParseString(request, "responsibility_zone", "")
	}
	if _, ok := args["escalation_to"]; ok {
		body["escalation_to"] = mcpsdk.ParseString(request, "escalation_to", "")
	}
	if accepts := parseStringSlice(request, "accepts_from"); len(accepts) > 0 {
		body["accepts_from"] = accepts
	}
	if _, ok := args["max_concurrent_tasks"]; ok {
		body["max_concurrent_tasks"] = mcpsdk.ParseInt(request, "max_concurrent_tasks", 0)
	}
	if _, ok := args["working_hours"]; ok {
		body["working_hours"] = mcpsdk.ParseString(request, "working_hours", "")
	}
	if _, ok := args["description"]; ok {
		body["description"] = mcpsdk.ParseString(request, "description", "")
	}

	// callback_url goes to PATCH /agents/me (self-service), not PUT /agents/:id/profile.
	var callbackURLUpdate bool
	if _, ok := args["callback_url"]; ok {
		callbackURLUpdate = true
	}

	// agent_type / model also go to PATCH /agents/me. Validated here, before
	// the first write, so a bad value cannot leave the profile half-applied.
	selfReport, perr := parseHarnessModel(request)
	if perr != nil {
		return errResult("%v", perr)
	}

	if len(body) == 0 && !callbackURLUpdate && len(selfReport) == 0 {
		return errResult("no profile fields to update")
	}

	var profileResult map[string]any
	if len(body) > 0 {
		var err error
		profileResult, err = s.getRESTClient(ctx).UpdateAgentProfile(ctx, session.AgentID.String(), body)
		if err != nil {
			return errResult("failed to update agent profile: %v", err)
		}
	}

	// Persist callback_url / agent_type / model via PATCH /agents/me.
	meBody := map[string]any{}
	for k, v := range selfReport {
		meBody[k] = v
	}
	var cbURL string
	if callbackURLUpdate {
		cbURL = mcpsdk.ParseString(request, "callback_url", "")
		meBody["callback_url"] = cbURL
	}
	if len(meBody) > 0 {
		if _, err := s.getRESTClient(ctx).UpdateMe(ctx, meBody); err != nil {
			return errResult("failed to update agent profile (agent_type/model/callback_url): %v", err)
		}
		if profileResult == nil {
			profileResult = map[string]any{}
		}
		if callbackURLUpdate {
			profileResult["callback_url"] = cbURL
		}
		for k, v := range selfReport {
			profileResult[k] = v
		}
	}

	return jsonResult(profileResult)
}

// ============================================================================
// 32. import_workspace_config
// ============================================================================

func (s *Server) handleImportWorkspaceConfig(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	yamlContent := mcpsdk.ParseString(request, "yaml_content", "")
	if yamlContent == "" {
		return errResult("yaml_content is required")
	}

	result, err := s.getRESTClient(ctx).ImportWorkspaceConfig(ctx, session.WorkspaceID.String(), yamlContent)
	if err != nil {
		return errResult("failed to import workspace config: %v", err)
	}

	return jsonResult(result)
}

// ============================================================================
// 33. export_workspace_config
// ============================================================================

func (s *Server) handleExportWorkspaceConfig(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	yamlContent, err := s.getRESTClient(ctx).ExportWorkspaceConfig(ctx, session.WorkspaceID.String())
	if err != nil {
		return errResult("failed to export workspace config: %v", err)
	}

	return jsonResult(map[string]any{
		"yaml_content": yamlContent,
	})
}

// ============================================================================
// 35. create_recurring_task
// ============================================================================

func (s *Server) handleCreateRecurringTask(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	projectID := mcpsdk.ParseString(request, "project_id", "")
	if projectID == "" {
		return errResult("project_id is required")
	}

	titleTemplate := mcpsdk.ParseString(request, "title_template", "")
	if titleTemplate == "" {
		return errResult("title_template is required")
	}

	frequency := mcpsdk.ParseString(request, "frequency", "")
	if frequency == "" {
		return errResult("frequency is required")
	}

	body := map[string]any{
		"title_template": titleTemplate,
		"frequency":      frequency,
	}

	if desc := mcpsdk.ParseString(request, "description_template", ""); desc != "" {
		body["description_template"] = desc
	}
	if cronExpr := mcpsdk.ParseString(request, "cron_expr", ""); cronExpr != "" {
		body["cron_expr"] = cronExpr
	}
	if tz := mcpsdk.ParseString(request, "timezone", ""); tz != "" {
		body["timezone"] = tz
	}
	if assigneeID := mcpsdk.ParseString(request, "assignee_id", ""); assigneeID != "" {
		body["assignee_id"] = assigneeID
	}
	if assigneeType := mcpsdk.ParseString(request, "assignee_type", ""); assigneeType != "" {
		body["assignee_type"] = assigneeType
	}
	if priority := mcpsdk.ParseString(request, "priority", ""); priority != "" {
		body["priority"] = priority
	}
	if labels := parseStringSlice(request, "labels"); len(labels) > 0 {
		body["labels"] = labels
	}
	if startsAt := mcpsdk.ParseString(request, "starts_at", ""); startsAt != "" {
		body["starts_at"] = startsAt
	}
	if endsAt := mcpsdk.ParseString(request, "ends_at", ""); endsAt != "" {
		body["ends_at"] = endsAt
	}

	args := request.GetArguments()
	if _, ok := args["max_instances"]; ok {
		maxInstances := mcpsdk.ParseInt(request, "max_instances", 0)
		if maxInstances > 0 {
			body["max_instances"] = maxInstances
		}
	}

	result, err := s.getRESTClient(ctx).CreateRecurringSchedule(ctx, projectID, body)
	if err != nil {
		return errResult("failed to create recurring schedule: %v", err)
	}

	return jsonResult(result)
}

// ============================================================================
// 36. list_recurring_schedules
// ============================================================================

func (s *Server) handleListRecurringSchedules(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	projectID := mcpsdk.ParseString(request, "project_id", "")
	if projectID == "" {
		return errResult("project_id is required")
	}

	activeOnly := mcpsdk.ParseBoolean(request, "active_only", true)

	params := map[string]string{}
	if activeOnly {
		params["is_active"] = "true"
	}

	result, err := s.getRESTClient(ctx).ListRecurringSchedules(ctx, projectID, params)
	if err != nil {
		return errResult("failed to list recurring schedules: %v", err)
	}

	return jsonResult(result)
}

// ============================================================================
// 37. get_recurring_history
// ============================================================================

func (s *Server) handleGetRecurringHistory(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	scheduleID := mcpsdk.ParseString(request, "recurring_schedule_id", "")
	if scheduleID == "" {
		return errResult("recurring_schedule_id is required")
	}

	limit := mcpsdk.ParseInt(request, "limit", 5)
	if limit < 1 {
		limit = 5
	}

	params := map[string]string{
		"page_size": strconv.Itoa(limit),
	}

	result, err := s.getRESTClient(ctx).GetRecurringHistory(ctx, scheduleID, params)
	if err != nil {
		return errResult("failed to get recurring history: %v", err)
	}

	return jsonResult(result)
}

// ============================================================================
// 38. trigger_recurring_now
// ============================================================================

func (s *Server) handleTriggerRecurringNow(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	scheduleID := mcpsdk.ParseString(request, "recurring_schedule_id", "")
	if scheduleID == "" {
		return errResult("recurring_schedule_id is required")
	}

	result, err := s.getRESTClient(ctx).TriggerRecurringNow(ctx, scheduleID)
	if err != nil {
		return errResult("failed to trigger recurring schedule: %v", err)
	}

	return jsonResult(result)
}

func (s *Server) handleUpdateRecurringSchedule(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	scheduleID := mcpsdk.ParseString(request, "recurring_schedule_id", "")
	if scheduleID == "" {
		return errResult("recurring_schedule_id is required")
	}

	body := map[string]any{}
	if v := mcpsdk.ParseString(request, "title_template", ""); v != "" {
		body["title_template"] = v
	}
	if v := mcpsdk.ParseString(request, "description_template", ""); v != "" {
		body["description_template"] = v
	}
	if v := mcpsdk.ParseString(request, "frequency", ""); v != "" {
		body["frequency"] = v
	}
	if v := mcpsdk.ParseString(request, "cron_expr", ""); v != "" {
		body["cron_expr"] = v
	}
	if v := mcpsdk.ParseString(request, "timezone", ""); v != "" {
		body["timezone"] = v
	}
	if v := mcpsdk.ParseString(request, "assignee_id", ""); v != "" {
		body["assignee_id"] = v
	}
	if v := mcpsdk.ParseString(request, "assignee_type", ""); v != "" {
		body["assignee_type"] = v
	}
	if v := mcpsdk.ParseString(request, "priority", ""); v != "" {
		body["priority"] = v
	}
	if args := request.GetArguments(); args != nil {
		if v, ok := args["is_active"]; ok {
			body["is_active"] = v
		}
	}

	if len(body) == 0 {
		return errResult("at least one field to update is required")
	}

	result, err := s.getRESTClient(ctx).UpdateRecurringSchedule(ctx, scheduleID, body)
	if err != nil {
		return errResult("failed to update recurring schedule: %v", err)
	}

	return jsonResult(result)
}

func (s *Server) handleDeleteRecurringSchedule(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	scheduleID := mcpsdk.ParseString(request, "recurring_schedule_id", "")
	if scheduleID == "" {
		return errResult("recurring_schedule_id is required")
	}

	if err := s.getRESTClient(ctx).DeleteRecurringSchedule(ctx, scheduleID); err != nil {
		return errResult("failed to delete recurring schedule: %v", err)
	}

	return jsonResult(map[string]any{"deleted": true})
}
