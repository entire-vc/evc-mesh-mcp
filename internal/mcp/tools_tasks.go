package mcp

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

// ============================================================================
// 3. list_tasks
// ============================================================================

func (s *Server) handleListTasks(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	if err := validateListTasksArguments(request); err != nil {
		return errResult("%v", err)
	}
	projectID := mcpsdk.ParseString(request, "project_id", "")
	workspaceID := mcpsdk.ParseString(request, "workspace_id", "")

	if projectID == "" && workspaceID == "" {
		return errResult("project_id or workspace_id is required")
	}

	params := map[string]string{}
	if cat := mcpsdk.ParseString(request, "status_category", ""); cat != "" {
		params["status_category"] = cat
	}
	if assignee, err := s.listTasksAssignee(ctx, request); err != nil {
		return errResult("%v", err)
	} else if assignee != "" {
		params["assignee_id"] = assignee
	}

	if search := mcpsdk.ParseString(request, "search", ""); search != "" {
		params["search"] = search
	}
	if at := mcpsdk.ParseString(request, "assignee_type", ""); at != "" {
		params["assignee_type"] = at
	}
	if p := mcpsdk.ParseString(request, "priority", ""); p != "" {
		params["priority"] = p
	}
	if rk := mcpsdk.ParseString(request, "runtime_kind", ""); rk != "" {
		params["runtime_kind"] = rk
	}
	if labels := parseStringSlice(request, "labels"); len(labels) > 0 {
		params["labels"] = labels[0] // API supports single label filter
	}
	if sort := mcpsdk.ParseString(request, "sort", ""); sort != "" {
		params["sort_by"] = sort
	}
	// `order` and `page` were absent from this tool's schema entirely, not
	// merely dropped in transit — the REST layer has honoured `sort_dir`/`order`
	// and `page` all along (pagination.Params). The visible cost was not a
	// missing convenience: a project larger than `limit` answered every
	// "what changed in the last day" walk with its OLDEST tasks and an
	// otherwise well-formed envelope, so the caller read "nothing changed".
	// Worse, that envelope reports total_pages, advertising pages this tool
	// gave no way to reach.
	//
	// Deliberately NOT validated here. The API already refuses a bad direction
	// by name, and a second copy of that rule in this layer is one more thing
	// to drift out of step with it.
	if order := mcpsdk.ParseString(request, "order", ""); order != "" {
		params["order"] = order
	}
	if page := mcpsdk.ParseInt(request, "page", 0); page > 0 {
		params["page"] = strconv.Itoa(page)
	}

	limit := mcpsdk.ParseInt(request, "limit", 20)
	full := mcpsdk.ParseBoolean(request, "full", false)
	// Compact view: the compact view caps the page at
	// listTasksCompactLimitCeiling items. A live probe measured limit=200
	// handing back 118k chars of lean items — the single biggest list_tasks
	// response in the workspace — while no routing decision needs 200 cards at
	// once. full=true keeps the API's own 200 ceiling, and a clamped call
	// says so in the response (limit_clamped_to) so paging math stays honest.
	limitClamped := false
	if !full && limit > listTasksCompactLimitCeiling {
		limit = listTasksCompactLimitCeiling
		limitClamped = true
	}
	if limit > 0 {
		params["page_size"] = strconv.Itoa(limit)
	}
	if listRevision := mcpsdk.ParseInt64(request, "list_revision", 0); listRevision != 0 {
		params["list_revision"] = strconv.FormatInt(listRevision, 10)
	}

	cursor := mcpsdk.ParseString(request, "cursor", "")
	if cursor != "" && workspaceID != "" {
		return errResult("cursor is only supported with project_id")
	}
	if cursor != "" {
		params["cursor"] = cursor
		delete(params, "list_revision")
	} else if workspaceID == "" && mcpsdk.ParseInt(request, "page", 1) <= 1 && params["list_revision"] == "" {
		params["snapshot"] = "true"
	}

	// workspace_id path: global search across all projects.
	if workspaceID != "" {
		result, err := s.getRESTClient(ctx).SearchTasks(ctx, workspaceID, params)
		if err != nil {
			return errResult("failed to search tasks: %v", err)
		}
		page, err := s.compactListTasksPage(ctx, result, full, "")
		if err != nil {
			return errResult("%v", err)
		}
		if limitClamped {
			noteLimitClamp(page)
		}
		if !full {
			capListTasksPage(page, limit, mcpsdk.ParseInt(request, "page", 1), "")
		}
		return jsonResult(page)
	}

	result, err := s.getRESTClient(ctx).ListTasks(ctx, projectID, params)
	if err != nil {
		return errResult("failed to list tasks: %v", err)
	}

	page, err := s.compactListTasksPage(ctx, result, full, projectID)
	if err != nil {
		return errResult("%v", err)
	}
	if limitClamped {
		noteLimitClamp(page)
	}
	if !full {
		capListTasksPage(page, limit, mcpsdk.ParseInt(request, "page", 1), cursor)
	}
	return jsonResult(page)
}

// listTasksCompactLimitCeiling is the per-page item ceiling in list_tasks'
// default (compact) view. full=true restores the API's own 200-item page.
const listTasksCompactLimitCeiling = 50

// noteLimitClamp stamps the clamp onto a response page so a caller paging
// with a larger limit sees why their pages shrank instead of silently
// overlapping.
func noteLimitClamp(page map[string]any) {
	page["limit_clamped_to"] = listTasksCompactLimitCeiling
	page["limit_note"] = fmt.Sprintf(
		"compact view caps limit at %d; pass full=true for up to 200 per page",
		listTasksCompactLimitCeiling)
}

// ============================================================================
// 4. get_task
// ============================================================================

func (s *Server) handleGetTask(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	taskID := mcpsdk.ParseString(request, "task_id", "")
	if taskID == "" {
		return errResult("task_id is required")
	}

	var since time.Time
	sinceSet := false
	if sinceStr := mcpsdk.ParseString(request, "since", ""); sinceStr != "" {
		t, err := time.Parse(time.RFC3339, sinceStr)
		if err != nil {
			return errResult("invalid since format, expected RFC3339 (e.g. 2026-09-30T12:00:00Z): %v", err)
		}
		since = t
		sinceSet = true
	}

	// Validated before any request: the task GET of an include_comments read
	// is marked as not counted (X-Mesh-Tool), so the comments GET that books
	// the call must follow it.
	includeComments := mcpsdk.ParseBoolean(request, "include_comments", false)
	commentsLimit := mcpsdk.ParseInt(request, "comments_limit", defaultTaskCommentsLimit)
	if includeComments && (commentsLimit < 1 || commentsLimit > maxTaskCommentsLimit) {
		return errResult("comments_limit must be between 1 and %d, got %d", maxTaskCommentsLimit, commentsLimit)
	}

	taskCtx := ctx
	if includeComments {
		taskCtx = withMeshTool(ctx, meshToolGetTaskWithComments)
	}
	task, err := s.getRESTClient(ctx).GetTask(taskCtx, taskID)
	if err != nil {
		return errResult("failed to get task: %v", err)
	}

	// Child reads below must go through the canonical UUID from the resolved
	// task object, not the caller's raw task_id. GetTask maps a 6-12 hex
	// short-ID prefix onto the task via /tasks/by-short-id/:prefix, but the
	// sub-resource routes are not uniform in what they accept: /dependencies
	// parses the path id as a strict UUID and answers 400 "invalid task_id"
	// for the short form (live red 02.10: get_task('<short id>',
	// include_dependencies=true) on a task whose UUID form works). Using the
	// resolved id everywhere makes every include_* uniform no matter what
	// each backend route tolerates on its own.
	resolvedID, _ := task["id"].(string)
	if resolvedID == "" {
		// Malformed backend response (no id on the task object): keep the
		// historical behaviour for full-UUID callers rather than fail closed.
		resolvedID = taskID
	}

	// Default view drops envelope fields; descriptions are always complete.
	// full=true keeps the complete REST object. Applied before the
	// since-branching so both the plain and the changed-since paths return
	// the same shape.
	full := mcpsdk.ParseBoolean(request, "full", false)
	if !full {
		s.compactTaskStatus(ctx, task, resolvedID)
		leanGetTaskView(task)
	}

	resp := map[string]any{}

	// Without `since`, behave exactly as before: the full task, every call.
	// With it, the caller already paid for the static fields (description
	// and the rest) in an earlier call this session — only repay that cost
	// when the task's own updated_at proves something on it actually
	// changed; otherwise hand back task_changed=false and a trimmed stub
	// instead of the full object. 1004 of 4940 get_task calls 23-26.09 were
	// a repeat of the same task in the same session, paying full price for
	// zero new information.
	// Without either, a stdio session's repeat read of the same card returns
	// only what changed since this session last read it (taskReadCache);
	// full=true always returns everything.
	var readCache *taskReadPlan
	if s.readCache != nil && !full && !sinceSet {
		readCache = s.readCache.plan(resolvedID)
	}
	if readCache != nil {
		readCache.applyTask(task, resp)
	} else if !sinceSet {
		resp["task"] = task
	} else if taskChangedSince(task, since) {
		resp["task"] = task
		resp["task_changed"] = true
	} else {
		resp["task"] = taskDeltaStub(task)
		resp["task_changed"] = false
	}

	if includeComments {
		// The default tail length is small on purpose: self-reports of 20
		// lanes (03.10) named re-reading whole threads as the top context cost
		// — one get_task(include_comments=true) on a busy card handed back the
		// newest 50 comments whole (~100KB on the worst cards measured). The
		// last few comments carry the state an agent needs before acting; the
		// full thread stays one explicit comments_limit away, and
		// comments_total_count/comments_has_more always say how much is hidden.
		page, err := s.getRESTClient(ctx).GetTaskComments(withMeshTool(ctx, meshToolGetTask), resolvedID, commentsLimit)
		if err != nil {
			if !markPartialFailure(resp, "comments", err) {
				return errResult("failed to list comments: %v", err)
			}
		} else {
			var itemCount int
			if items, ok := page["items"]; ok {
				arr, _ := items.([]any)
				if sinceSet {
					arr = commentsSince(arr, since)
				}
				if readCache != nil {
					var dropped int
					arr, dropped = readCache.filterComments(arr, mcpsdk.ParseBoolean(request, "include_auto", false))
					if dropped > 0 {
						resp["comments_already_shown"] = dropped
					}
				}
				// Inline comments share the list_comments compact shape in the
				// compact default view: id/author_name/created_at/
				// complete body. full=true returns complete REST objects.
				if !full {
					arr = compactCommentItems(arr, mcpsdk.ParseBoolean(request, "include_auto", false))
				}
				resp["comments"] = arr
				itemCount = len(arr)
			} else {
				resp["comments"] = []any{}
			}
			// Propagate the truncation envelope REST already returns (total_count,
			// has_more) — the old code discarded both, which is exactly what made
			// a truncated response indistinguishable from a complete one. Ported
			// from entire-vc/evc-mesh — see GetTaskComments
			// above for why this repo needs its own copy of the fix.
			totalCount, _ := page["total_count"].(float64)
			hasMore, _ := page["has_more"].(bool)
			resp["comments_total_count"] = int(totalCount)
			resp["comments_has_more"] = hasMore
			if hasMore {
				resp["comments_truncated"] = true
				resp["comments_note"] = fmt.Sprintf(
					"showing the last %d of %d comments; raise comments_limit (max %d) for more of the tail, or read the rest by paging list_comments(task_id, order=desc, page=N) — a thread longer than %d cannot be fetched in one call",
					itemCount, int(totalCount), maxTaskCommentsLimit, maxTaskCommentsLimit)
			}
		}
	}

	if mcpsdk.ParseBoolean(request, "include_artifacts", false) {
		page, err := s.getRESTClient(ctx).GetTaskArtifacts(ctx, resolvedID)
		if err != nil {
			if !markPartialFailure(resp, "artifacts", err) {
				return errResult("failed to list artifacts: %v", err)
			}
		} else {
			var itemCount int
			if items, ok := page["items"]; ok {
				resp["artifacts"] = shapeArtifactList(items)
				if arr, ok := items.([]any); ok {
					itemCount = len(arr)
				}
			} else {
				resp["artifacts"] = []any{}
			}
			// Same envelope-stripping pattern as comments: artifacts already list
			// newest-first by default, so the ordering half of the comments bug
			// doesn't apply here, but a task with more artifacts than
			// DefaultPageSize still silently lost the rest without this.
			totalCount, _ := page["total_count"].(float64)
			hasMore, _ := page["has_more"].(bool)
			resp["artifacts_total_count"] = int(totalCount)
			resp["artifacts_has_more"] = hasMore
			if hasMore {
				resp["artifacts_truncated"] = true
				resp["artifacts_note"] = fmt.Sprintf(
					"showing %d of %d artifacts; call list_artifacts(task_id, page_size=200) or page through /artifacts for the rest",
					itemCount, int(totalCount))
			}
		}
	}

	if mcpsdk.ParseBoolean(request, "include_dependencies", false) {
		deps, err := s.getRESTClient(ctx).GetTaskDependencies(ctx, resolvedID)
		if err != nil {
			if !markPartialFailure(resp, "dependencies", err) {
				return errResult("failed to list dependencies: %v", err)
			}
		} else {
			// dependencies = this task's own blockers (outgoing), matching the
			// semantics callers historically got from the bare-array response.
			resp["dependencies"] = deps.Outgoing
			resp["dependencies_incoming"] = deps.Incoming
			if !full {
				resp["dependencies"] = compactDependencies(deps.Outgoing, false)
				resp["dependencies_incoming"] = compactDependencies(deps.Incoming, true)
			}
		}
	}

	if mcpsdk.ParseBoolean(request, "include_vcs_links", false) {
		page, err := s.getRESTClient(ctx).GetTaskVCSLinks(ctx, resolvedID)
		if err != nil {
			if !markPartialFailure(resp, "vcs_links", err) {
				return errResult("failed to list vcs links: %v", err)
			}
		} else {
			// REST returns {"vcs_links": [...], "count": N} — no pagination
			// envelope to strip (unlike comments/artifacts), the endpoint
			// always returns the full set.
			if links, ok := page["vcs_links"]; ok {
				resp["vcs_links"] = links
			} else {
				resp["vcs_links"] = []any{}
			}
		}
	}

	if readCache != nil {
		readCache.commit()
	}
	return jsonResult(resp)
}

// taskChangedSince reports whether task's own updated_at is after since. A
// missing or unparsable updated_at fails open (returns true): never suppress
// data we can't actually judge as stale, only ever suppress data we can
// positively confirm is unchanged.
func taskChangedSince(task map[string]any, since time.Time) bool {
	raw, _ := task["updated_at"].(string)
	if raw == "" {
		return true
	}
	t, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return true
	}
	return t.After(since)
}

// taskDeltaStub is what get_task(since=...) returns in place of the full task
// when taskChangedSince says nothing changed: enough to confirm identity and
// re-anchor the caller's next `since`, without repaying for the static
// fields (description, custom_fields, ...) it already has from an earlier
// call this session.
func taskDeltaStub(task map[string]any) map[string]any {
	stub := map[string]any{}
	for _, f := range []string{"id", "status", "status_id", "status_lookup_error", "assignee_id", "assignee_name", "checked_out_by", "human_gate", "runtime_state", "updated_at"} {
		if v, ok := task[f]; ok {
			stub[f] = v
		}
	}
	return stub
}

// defaultTaskCommentsLimit is how many of the newest comments
// get_task(include_comments=true) inlines by default. Self-reports of 20 lanes
// (03.10) named re-reading whole threads as the top context cost:
// the previous default (the server's 50, whole) put ~100KB into a lane's
// context on the worst cards. The tail is where an acting agent looks first;
// comments_total_count/comments_has_more keep the hidden rest visible.
const defaultTaskCommentsLimit = 5

// leanGetTaskView removes envelope fields, preserving all decision text.
func leanGetTaskView(task map[string]any) {
	keep := map[string]bool{}
	for _, k := range []string{"id", "title", "status", "status_id", "status_lookup_error", "priority", "assignee_name", "labels", "parent_task_id", "start_after", "start_after_origin", "start_after_receipt_id", "version", "updated_at", "description", "human_gate", "custom_fields", "dod_checks", "runtime_state"} {
		keep[k] = true
	}
	// version is what clear_start_after compares against; without a date it
	// is noise.
	if isEmptyJSONValue(task["start_after"]) {
		keep["version"] = false
	}
	for k := range task {
		if !keep[k] || (isEmptyJSONValue(task[k]) && k != "description" && k != "id" && k != "title") {
			delete(task, k)
		}
	}
}

// maxTaskCommentsLimit bounds the explicit "give me more of the tail" escape
// hatch to what the API's own page cap serves in one request — a thread
// longer than this is only readable end-to-end by paging list_comments,
// never by one get_task call.
const maxTaskCommentsLimit = 200

// leanMutationTaskFields is what a mutation response keeps by default: enough
// to confirm the write landed and see where the card now routes (status,
// assignee — including move-to-review's auto-reassign), nothing else. The
// description and the other static fields are the fat the caller either just
// sent (update_task) or can get with one get_task — echoing them on every
// mutation cost ~1.5k chars per call.
var leanMutationTaskFields = []string{
	"id", "status_id", "assignee_id", "assignee_type", "assignee_name", "updated_at",
}

// leanMutationTask projects a full task object onto the fields above.
func leanMutationTask(task map[string]any) map[string]any {
	lean := map[string]any{}
	for _, f := range leanMutationTaskFields {
		if v, ok := task[f]; ok {
			lean[f] = v
		}
	}
	return lean
}

// statusArgPresent reports whether the caller passed a non-empty `status`
// argument. No task tool accepts `status` — create_task/update_task read only
// status_slug — but it's the shorter, more natural name for an LLM caller to
// type. It used to be dropped silently, so create_task(status="backlog")
// reported success while the card landed in the project's default status: the
// call looked executed and wasn't. An empty string counts as absent, matching
// how these handlers treat every other optional string; a non-string value
// (number, object) counts as present — the caller clearly meant something.
func statusArgPresent(request mcpsdk.CallToolRequest) bool {
	args := request.GetArguments()
	if args == nil {
		return false
	}
	v, ok := args["status"]
	if !ok || v == nil {
		return false
	}
	s, isString := v.(string)
	return !isString || s != ""
}

// ============================================================================
// 5. create_task
// ============================================================================

func (s *Server) handleCreateTask(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	projectID := mcpsdk.ParseString(request, "project_id", "")
	if projectID == "" {
		return errResult("project_id is required")
	}

	title := mcpsdk.ParseString(request, "title", "")
	if title == "" {
		return errResult("title is required")
	}

	body := map[string]any{
		"title":         title,
		"assignee_type": mcpsdk.ParseString(request, "assignee_type", "unassigned"),
		"priority":      mcpsdk.ParseString(request, "priority", "medium"),
	}

	// `status` is not a parameter of this tool — refuse it loudly instead of
	// dropping it (see statusArgPresent). Not accepted as an alias either: a
	// caller that means status_slug should send status_slug, and an explicit
	// status_slug wins over a stray `status` sent alongside it.
	if statusArgPresent(request) && mcpsdk.ParseString(request, "status_slug", "") == "" {
		return errResult(`unknown parameter "status": use status_slug`)
	}

	// Checked before the status lookup below: a malformed start_after must
	// cost no request at all.
	if refusal := applyStartAfter(request, body, false); refusal != "" {
		return errResult("%s", refusal)
	}

	// Resolve status slug to status_id, and guard against creating in review status.
	statusCategory := ""
	if slug := mcpsdk.ParseString(request, "status_slug", ""); slug != "" {
		stID, _, stCat, err := s.resolveStatusSlug(ctx, projectID, slug)
		if err != nil {
			return errResult("invalid status_slug: %v", err)
		}
		if strings.EqualFold(stCat, "review") {
			return errResult("Cannot create task in review status. Use 'todo' or 'in_progress'. Review is for tasks with completed work awaiting check.")
		}
		body["status_id"] = stID
		statusCategory = stCat
	}
	// If no status_slug provided, REST API will use project default.

	if desc := mcpsdk.ParseString(request, "description", ""); desc != "" {
		body["description"] = desc
	}
	if assigneeID := mcpsdk.ParseString(request, "assignee_id", ""); assigneeID != "" {
		body["assignee_id"] = assigneeID
	}
	if parentTaskID := mcpsdk.ParseString(request, "parent_task_id", ""); parentTaskID != "" {
		body["parent_task_id"] = parentTaskID
	}
	if dueDateStr := mcpsdk.ParseString(request, "due_date", ""); dueDateStr != "" {
		if _, err := time.Parse(time.RFC3339, dueDateStr); err != nil {
			return errResult("invalid due_date format: %v", err)
		}
		body["due_date"] = dueDateStr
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
	if dl := mcpsdk.ParseString(request, "delegation_level", ""); dl != "" {
		body["delegation_level"] = dl
	}

	result, err := s.getRESTClient(ctx).CreateTask(ctx, projectID, body)
	if err != nil {
		return taskWriteError("create_task", "failed to create task", err)
	}
	if claim := s.claimOwnCreated(ctx, result, statusCategory); claim != nil {
		result[claimResultField] = claim
	}

	if warn := s.contextWarning(); warn != "" {
		result["_mesh_warning"] = warn
	}

	return jsonResult(result)
}

// ============================================================================
// 6. update_task
// ============================================================================

func (s *Server) handleUpdateTask(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	taskID := mcpsdk.ParseString(request, "task_id", "")
	if taskID == "" {
		return errResult("task_id is required")
	}

	args := request.GetArguments()
	body := map[string]any{}

	// Same refusal as create_task (see statusArgPresent), but without
	// create_task's status_slug carve-out: update_task has no status_slug
	// parameter at all — status transitions are move_task's job — so there is
	// nothing for a stray `status` to lose to, and a caller hedging with both
	// spellings must be stopped just as hard. Checked before the field loop
	// below so the other fields cannot be patched while the status change is
	// quietly dropped.
	if statusArgPresent(request) {
		return errResult(`unknown parameter "status": use status_slug via move_task (update_task cannot change status)`)
	}

	if _, ok := args["title"]; ok {
		body["title"] = mcpsdk.ParseString(request, "title", "")
	}
	if _, ok := args["description"]; ok {
		body["description"] = mcpsdk.ParseString(request, "description", "")
	}
	if _, ok := args["priority"]; ok {
		body["priority"] = mcpsdk.ParseString(request, "priority", "")
	}
	if _, ok := args["labels"]; ok {
		body["labels"] = parseStringSlice(request, "labels")
	}
	if _, ok := args["custom_fields"]; ok {
		cfMap := mcpsdk.ParseStringMap(request, "custom_fields", nil)
		if cfMap != nil {
			body["custom_fields"] = cfMap
		}
	}
	// due_date uses the presence-check (`args[...]; ok`), not the `!= ""`
	// pattern the other date-ish fields below still use: an update that clears
	// a date is a real, agent-reachable action, and `!= ""` cannot represent
	// "caller sent an explicit empty value to clear it", only "field omitted".
	// An empty string reaches the API as `"due_date":""`, which
	// flexTime.UnmarshalJSON treats the same as JSON null: wasSet=true,
	// Time=nil — an explicit clear, not a silent no-op.
	if _, ok := args["due_date"]; ok {
		dueDateStr := mcpsdk.ParseString(request, "due_date", "")
		if dueDateStr != "" {
			if _, err := time.Parse(time.RFC3339, dueDateStr); err != nil {
				return errResult("invalid due_date format: %v", err)
			}
		}
		body["due_date"] = dueDateStr
	}
	// start_after is the exception: an empty value is refused, not sent as a
	// clear — an agent clears it with clear_start_after (compare-and-clear).
	if refusal := applyStartAfter(request, body, true); refusal != "" {
		return errResult("%s", refusal)
	}
	if _, ok := args["estimated_hours"]; ok {
		eh := mcpsdk.ParseFloat64(request, "estimated_hours", 0)
		body["estimated_hours"] = eh
	}
	// delegation_level is settable at creation but was unsettable afterwards — an
	// asymmetry with no rationale, so a task's routing could never be corrected.
	if dl := mcpsdk.ParseString(request, "delegation_level", ""); dl != "" {
		body["delegation_level"] = dl
	}
	// completion_signal is documented in the domain as "set by an agent to indicate
	// agent-side work is done" — agent-facing by design, and unreachable until now.
	if _, ok := args["completion_signal"]; ok {
		body["completion_signal"] = mcpsdk.ParseBoolean(request, "completion_signal", false)
	}

	if len(body) == 0 {
		return errResult("no fields to update")
	}

	result, err := s.getRESTClient(ctx).UpdateTask(ctx, taskID, body)
	if err != nil {
		return taskWriteError("update_task", "failed to update task", err)
	}

	if !mcpsdk.ParseBoolean(request, "full", false) {
		return jsonResult(leanMutationTask(result))
	}
	return jsonResult(result)
}

// ============================================================================
// 7. move_task
// ============================================================================

func (s *Server) handleMoveTask(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	taskID := mcpsdk.ParseString(request, "task_id", "")
	if taskID == "" {
		return errResult("task_id is required")
	}

	statusSlug := mcpsdk.ParseString(request, "status_slug", "")
	if statusSlug == "" {
		return errResult("status_slug is required")
	}

	// Resolve slug to status ID (move_task to review is intentionally allowed).
	// Read through the task-scoped route: it carries the same workspace gate as the
	// move itself, so a caller entitled to the transition is entitled to the lookup.
	// The project-scoped route would refuse a workspace member who is not a member of
	// the task's project, with a 403 naming the project rather than the move.
	//
	// resolveStatusSlugForTask fails for two very different reasons, and the message
	// must name whichever field actually caused it (measured live 2026-08-20: an
	// invalid task_id produced "invalid status_slug: get statuses: ... invalid
	// task_id", blaming the one argument that was fine). A statusSlugNotFoundError
	// means the status list was fetched fine and the slug just isn't in it — that
	// really is a status_slug problem. Anything else failed before a status list
	// existed to search, which only happens when task_id couldn't be resolved.
	stID, stName, _, err := s.resolveStatusSlugForTask(ctx, taskID, statusSlug)
	if err != nil {
		var notFound *statusSlugNotFoundError
		if errors.As(err, &notFound) {
			return errResult("invalid status_slug: %v", err)
		}
		return errResult("invalid task_id: %v", err)
	}

	// source names the producer in the server's activity_log; without it every
	// MCP move is recorded as a plain "api" call, indistinguishable from the
	// Runner or a script under the same agent key.
	moveBody := map[string]any{
		"status_id": stID,
		"source":    moveSourceMCP,
	}
	// Optional explicit assignee — overrides auto-reassign on review.
	if assigneeID := mcpsdk.ParseString(request, "assignee_id", ""); assigneeID != "" {
		moveBody["assignee_id"] = assigneeID
		moveBody["assignee_type"] = mcpsdk.ParseString(request, "assignee_type", "agent")
	}

	// The comment is written BEFORE the move. A move can end this turn's lock
	// in the same write (a reassignment with MESH_REASSIGN_RELEASES_CHECKOUT,
	// a status that releases the checkout), and a comment sent after it would
	// be refused by the fence: a reviewer's verdict returned with
	// move_task(todo, assignee_id=<author>, comment=<verdict>) was lost that
	// way. Written first, it lands under the live lock.
	commentStored := false
	if commentBody := mcpsdk.ParseString(request, "comment", ""); commentBody != "" {
		client := s.getRESTClient(ctx)
		commentReq := map[string]any{"body": commentBody, "is_internal": false}
		// Keyed: retrying the same move_task after a refused move replays this
		// comment instead of posting it twice.
		key := client.writeKey("move_task_comment", taskID, commentReq)
		cerr := s.fencedWrite(ctx, "move_task", taskID, false, func(ctx context.Context) error {
			_, err := client.AddCommentKeyed(ctx, taskID, commentReq, key)
			return err
		})
		switch {
		case isFenceRefusal(cerr):
			// The lock is already gone (or the task changed): nothing more
			// is written, the move included.
			return errResult("task not moved: its comment was refused: %v", cerr)
		case cerr == nil:
			commentStored = true
		}
		// Any other comment failure stays best-effort: the move goes on.
	}

	err = s.fencedWrite(ctx, "move_task", taskID, false, func(ctx context.Context) error {
		return s.getRESTClient(ctx).MoveTask(ctx, taskID, moveBody)
	})
	if err != nil {
		prefix := "failed to move task"
		if commentStored {
			prefix = "comment stored, but failed to move task (retry the same call: the comment is not posted twice)"
		}
		if refusal := gateRefusalText(err); refusal != "" {
			return errResult("%s: %v (%s)", prefix, err, refusal)
		}
		return errResult("%s: %v", prefix, err)
	}

	// Return updated task. The reload stays even in the lean view: the move
	// endpoint answers only {"status":"ok"}, so the post-move assignee — which
	// move-to-review's auto-reassign can change — is unknowable without it.
	updatedTask, err := s.getRESTClient(ctx).GetTask(ctx, taskID)
	if err != nil {
		return errResult("task moved but failed to reload: %v", err)
	}

	if !mcpsdk.ParseBoolean(request, "full", false) {
		updatedTask = leanMutationTask(updatedTask)
	}
	return jsonResult(map[string]any{
		"task":       updatedTask,
		"new_status": map[string]any{"id": stID, "slug": statusSlug, "name": stName},
	})
}

// moveSourceMCP is the producer this server declares on POST /tasks/:id/move.
const moveSourceMCP = "mcp"

// ============================================================================
// 10. assign_task
// ============================================================================

func (s *Server) handleAssignTask(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	taskID := mcpsdk.ParseString(request, "task_id", "")
	if taskID == "" {
		return errResult("task_id is required")
	}

	body := map[string]any{}
	assignToSelf := mcpsdk.ParseBoolean(request, "assign_to_self", false)

	if assignToSelf {
		body["assignee_id"] = session.AgentID.String()
		body["assignee_type"] = "agent"
	} else {
		assigneeID := mcpsdk.ParseString(request, "assignee_id", "")
		if assigneeID != "" {
			body["assignee_id"] = assigneeID
			body["assignee_type"] = mcpsdk.ParseString(request, "assignee_type", "agent")
		} else {
			body["assignee_type"] = "unassigned"
		}
	}

	result, err := s.getRESTClient(ctx).AssignTask(ctx, taskID, body)
	if err != nil {
		return errResult("failed to assign task: %v", err)
	}

	if !mcpsdk.ParseBoolean(request, "full", false) {
		return jsonResult(leanMutationTask(result))
	}
	return jsonResult(result)
}
