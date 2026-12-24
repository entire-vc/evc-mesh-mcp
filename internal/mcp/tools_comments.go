package mcp

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

// ============================================================================
// 11. add_comment
// ============================================================================

func (s *Server) handleAddComment(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	taskID := mcpsdk.ParseString(request, "task_id", "")
	if taskID == "" {
		return errResult("task_id is required")
	}

	body := mcpsdk.ParseString(request, "body", "")
	if body == "" {
		return errResult("body is required")
	}

	reqBody := map[string]any{
		"body":        body,
		"is_internal": mcpsdk.ParseBoolean(request, "is_internal", false),
	}

	if parentID := mcpsdk.ParseString(request, "parent_comment_id", ""); parentID != "" {
		reqBody["parent_comment_id"] = parentID
	}

	if metaMap := mcpsdk.ParseStringMap(request, "metadata", nil); metaMap != nil {
		metaBytes, err := json.Marshal(metaMap)
		if err == nil {
			reqBody["metadata"] = json.RawMessage(metaBytes)
		}
	}

	client := s.getRESTClient(ctx)
	key := client.writeKey("add_comment", taskID, reqBody)
	var result map[string]any
	err := s.fencedWrite(ctx, "add_comment", taskID, false, func(ctx context.Context) (err error) {
		result, err = client.AddCommentKeyed(ctx, taskID, reqBody, key)
		return err
	})
	if err != nil {
		return errResult("failed to create comment: %v", err)
	}
	if reused, _ := result["idempotent_reused"].(bool); reused {
		return jsonResult(result)
	}

	if !mcpsdk.ParseBoolean(request, "full", false) {
		replayed, _ := result["idempotent_replayed"].(bool)
		return jsonResult(markReplayed(leanCommentResult(result), replayed))
	}
	return jsonResult(result)
}

// ============================================================================
// 11a. add_vcs_link
// ============================================================================

func (s *Server) handleAddVCSLink(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	taskID := mcpsdk.ParseString(request, "task_id", "")
	if taskID == "" {
		return errResult("task_id is required")
	}

	rawURL := mcpsdk.ParseString(request, "url", "")
	if rawURL == "" {
		return errResult("url is required")
	}

	// Everything below the URL is inferred unless the caller overrides it.
	facts := parseVCSURL(rawURL)

	provider := mcpsdk.ParseString(request, "provider", "")
	if provider == "" {
		provider = facts.Provider
	}
	if provider == "" {
		provider = "github"
	}

	linkType := mcpsdk.ParseString(request, "link_type", "")
	if linkType == "" {
		linkType = facts.LinkType
	}
	if linkType == "" {
		linkType = vcsLinkTypePR
	}
	linkType = normalizeVCSLinkType(linkType)

	externalID := mcpsdk.ParseString(request, "external_id", "")
	if externalID == "" {
		externalID = facts.ExternalID
	}
	if externalID == "" {
		return errResult(
			"could not infer external_id from url %q — pass external_id explicitly "+
				"(the PR number, commit SHA, or branch name)", rawURL)
	}

	reqBody := map[string]any{
		"provider":    strings.ToLower(provider),
		"link_type":   linkType,
		"external_id": externalID,
		"url":         rawURL,
	}

	if title := mcpsdk.ParseString(request, "title", ""); title != "" {
		reqBody["title"] = title
	}

	// status has no inferred default here — a caller who does not state it
	// gets whatever the API defaults to (open, for PR links). It exists so a
	// PR that was already merged before this call links it can be recorded
	// as such immediately: no GitHub webhook will ever arrive for a merge
	// that predates the link, so without this the row is stuck unresolvable
	// forever and the done-evidence gate blocks the task on it
	// permanently.
	if status := mcpsdk.ParseString(request, "status", ""); status != "" {
		reqBody["status"] = normalizeVCSLinkStatus(status)
	}

	patch, perr := vcsDeliveryPatch(request)
	if perr != "" {
		return errResult("%s", perr)
	}

	result, err := s.getRESTClient(ctx).AddVCSLink(ctx, taskID, reqBody)
	if err != nil {
		return errResult("failed to add VCS link: %v", err)
	}

	// Delivery facts go through the metadata PATCH (validated and idempotent
	// per key server-side), so re-running add_vcs_link with the same values
	// is a no-op rather than a rewrite.
	if len(patch) > 0 {
		linkID, _ := result["id"].(string)
		if linkID == "" {
			return errResult("link created but its id is missing from the response; delivery state not recorded")
		}
		patched, err := s.getRESTClient(ctx).PatchVCSLinkMetadata(ctx, taskID, linkID, patch)
		if err != nil {
			return errResult("link added (id %s) but recording delivery state failed: %v", linkID, err)
		}
		return jsonResult(patched)
	}

	return jsonResult(result)
}

// handleMarkVCSDeployed records a deploy on a pr link through the dedicated
// endpoint; the server validates sha and env.
func (s *Server) handleMarkVCSDeployed(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}
	taskID := strings.TrimSpace(mcpsdk.ParseString(request, "task_id", ""))
	linkID := strings.TrimSpace(mcpsdk.ParseString(request, "link_id", ""))
	sha := strings.TrimSpace(mcpsdk.ParseString(request, "sha", ""))
	env := strings.TrimSpace(mcpsdk.ParseString(request, "env", ""))
	for name, v := range map[string]string{"task_id": taskID, "link_id": linkID, "sha": sha, "env": env} {
		if v == "" {
			return errResult("%s is required", name)
		}
	}
	result, err := s.getRESTClient(ctx).MarkVCSLinkDeployed(ctx, taskID, linkID, sha, env)
	if err != nil {
		return errResult("failed to mark VCS link deployed: %v", err)
	}
	return jsonResult(result)
}

// vcsDeliveryPatch collects the optional delivery-state parameters of
// add_vcs_link into a metadata patch. The second return value is a
// user-facing error when a group is incomplete.
func vcsDeliveryPatch(request mcpsdk.CallToolRequest) (map[string]any, string) {
	patch := map[string]any{}
	for param, key := range map[string]string{
		"implementation_sha": "implementation_sha",
		"merged_sha":         "merged_sha",
	} {
		if v := strings.TrimSpace(mcpsdk.ParseString(request, param, "")); v != "" {
			patch[key] = v
		}
	}
	if st := strings.TrimSpace(mcpsdk.ParseString(request, "ci_status", "")); st != "" {
		ci := map[string]any{"status": st}
		if id := mcpsdk.ParseInt(request, "ci_pipeline_id", 0); id > 0 {
			ci["pipeline_id"] = id
		}
		if sha := strings.TrimSpace(mcpsdk.ParseString(request, "ci_sha", "")); sha != "" {
			ci["sha"] = sha
		}
		patch["ci_verdict"] = ci
	}
	dsha := strings.TrimSpace(mcpsdk.ParseString(request, "deployed_sha", ""))
	env := strings.TrimSpace(mcpsdk.ParseString(request, "environment", ""))
	if dsha != "" || env != "" {
		if dsha == "" || env == "" {
			return nil, "deployed_sha and environment must be given together"
		}
		dep := map[string]any{"sha": dsha, "environment": env}
		if at := strings.TrimSpace(mcpsdk.ParseString(request, "deployed_at", "")); at != "" {
			dep["at"] = at
		}
		patch["deployed"] = dep
	}
	if res := strings.TrimSpace(mcpsdk.ParseString(request, "acceptance_result", "")); res != "" {
		acc := map[string]any{"result": res}
		for param, key := range map[string]string{"acceptance_by": "by", "acceptance_evidence_url": "evidence_url", "acceptance_sha": "sha"} {
			if v := strings.TrimSpace(mcpsdk.ParseString(request, param, "")); v != "" {
				acc[key] = v
			}
		}
		patch["acceptance"] = acc
	}
	// The server accepts only "review" and stamps who set it.
	if role := strings.TrimSpace(mcpsdk.ParseString(request, "role", "")); role != "" {
		patch["role"] = role
	}
	return patch, ""
}

// ============================================================================
// 12. list_comments
// ============================================================================

// defaultListCommentsLimit: the newest 10 comments are what an agent acts on;
// list_comments averaged 6.6k / p95 24.9k per call at the old default of 50.
// Bodies stay whole; has_more/total_pages say how much is hidden.
const defaultListCommentsLimit = 10

func (s *Server) handleListComments(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	taskID := mcpsdk.ParseString(request, "task_id", "")
	if taskID == "" {
		return errResult("task_id is required")
	}

	params := map[string]string{}
	includeInternal := mcpsdk.ParseBoolean(request, "include_internal", true)
	if includeInternal {
		params["include_internal"] = "true"
	}

	limit := mcpsdk.ParseInt(request, "limit", defaultListCommentsLimit)
	if limit > 0 {
		params["page_size"] = strconv.Itoa(limit)
	}

	// The server's own default (sort_dir=asc) made limit=N return the OLDEST N
	// comments — an agent asking for "the last 3" of a thread got the wrong end
	// (live red 03.10: limit=2 on a 17-comment thread returned comments 1-2),
	// so the only safe way to catch up on a thread was reading all of it.
	// Default to the newest end; an explicit order still wins, and a non-empty
	// garbage value is forwarded for the API to refuse (the list_tasks `order`
	// precedent — never silently normalize a direction the caller named).
	// An EXPLICIT order="" is refused HERE rather than forwarded: at the HTTP
	// boundary `sort_dir=` is indistinguishable from an absent sort_dir, and
	// the backend gate (evc-mesh rejectBadSortDir) deliberately reads an empty
	// direction as "caller declined" and defaults to asc — the OLDEST end
	// again, silently. hasArgument is the only place left that can tell
	// explicit-empty from absent, so the refusal lives in this layer (the
	// get_task comments_limit local-refusal precedent).
	if hasArgument(request, "order") {
		order := mcpsdk.ParseString(request, "order", "")
		if order == "" {
			return errResult("order must be \"asc\" or \"desc\"")
		}
		params["sort_dir"] = order
	} else {
		params["sort_dir"] = "desc"
	}

	// `page` was declared nowhere and read nowhere: every call landed on page 1
	// regardless of what the caller passed, silently, while total_pages/has_more
	// in the response looked like a working pager. This is the tool
	// READ-BEFORE-ACT tells every agent to page through for a truncated thread.
	if page := mcpsdk.ParseInt(request, "page", 0); page > 0 {
		params["page"] = strconv.Itoa(page)
	}

	var result map[string]any
	var err error
	if hasArgument(request, "after") {
		after := mcpsdk.ParseString(request, "after", "")
		if after == "" {
			return errResult("after must be a comment UUID or RFC3339 timestamp")
		}
		result, err = s.commentsAfter(ctx, taskID, after, params)
	} else {
		result, err = s.getRESTClient(ctx).ListComments(ctx, taskID, params)
	}
	if err != nil {
		return errResult("failed to list comments: %v", err)
	}

	// Compact view by default: the REST page carries 12
	// fields per comment — a live probe measured
	// 1.6k chars per comment, most of it author_id/task_id/url/metadata the
	// caller already knows or never uses. The compact item keeps what a
	// reader acts on; full=true returns the page untouched.
	if !mcpsdk.ParseBoolean(request, "full", false) {
		result = leanCommentsPage(result, mcpsdk.ParseBoolean(request, "include_auto", false))
	}

	return jsonResult(result)
}

// compactComment retains cursor/reply id and all ordinary text. Only known
// automation prefixes are summarized, with include_auto restoring their bodies.
func compactComment(m map[string]any, includeAuto ...bool) map[string]any {
	out := make(map[string]any, 4)
	for _, f := range []string{"id", "author_name", "created_at", "body"} {
		if v, ok := m[f]; ok {
			out[f] = v
		}
	}
	if stamp, ok := out["created_at"].(string); ok {
		if t, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
			out["created_at"] = t.UTC().Format("2006-01-02T15:04Z")
		}
	}
	if len(includeAuto) == 0 || !includeAuto[0] {
		// A server-authored comment (webhook, gate notices) is automatic by
		// author, whatever its prefix; the prefix list covers agent-written ones.
		sysAuthor := m["author_type"] == "system"
		if body, ok := out["body"].(string); ok && (sysAuthor || isAutomaticComment(body)) {
			out["body"] = strings.Join(strings.Fields(strings.SplitN(body, "\n", 2)[0]), " ")
			out["auto_summary"] = true
		}
	}
	return out
}

func isAutomaticComment(body string) bool {
	// Case-insensitive: the server writes "🤖 Auto:", the list below is lower-case.
	body = strings.ToLower(body)
	for _, prefix := range []string{"[runner] ✅ completed", "[balancer]", "🔀 **fleet-balancer сменил исполнителя:", "🤖 auto:", "🔒 auto:", "🔓 auto:", "INTAKE:", "[INTAKE]", "🔀 INTAKE-DECOMPOSE", "🔼 INTAKE-PROMOTE", "🏁 INTAKE-PARENT-CLOSE"} {
		if strings.HasPrefix(body, strings.ToLower(prefix)) {
			return true
		}
	}
	return false
}

// compactCommentItems projects every item; non-map entries pass through.
func compactCommentItems(items []any, includeAuto ...bool) []any {
	out := make([]any, len(items))
	for i, it := range items {
		if m, ok := it.(map[string]any); ok {
			out[i] = compactComment(m, includeAuto...)
		} else {
			out[i] = it
		}
	}
	return out
}

// commentsPageKeepFields is the envelope allow-list for the compact
// list_comments view: the pager (and nothing else) — paging is how a thread
// longer than `limit` is read.
var commentsPageKeepFields = []string{
	"page", "page_size", "total_count", "total_pages", "has_more", "list_revision",
}

// leanCommentsPage applies the compact view to a REST comments page.
func leanCommentsPage(result map[string]any, includeAuto ...bool) map[string]any {
	out := make(map[string]any, len(commentsPageKeepFields)+1)
	for _, k := range commentsPageKeepFields {
		if v, ok := result[k]; ok {
			out[k] = v
		}
	}
	if items, ok := result["items"].([]any); ok {
		out["items"] = compactCommentItems(items, includeAuto...)
	} else if items, ok := result["items"]; ok {
		out["items"] = items
	} else {
		out["items"] = []any{}
	}
	return out
}

// leanCommentFields is what an add_comment response keeps by default. The fat
// part of a comment echo is the body — the one thing the caller provably
// already has, having just written it. delivery/hint stay: they are the
// mention-delivery contract (did the @-mention actually reach a path its
// target consumes) and are both small and un-derivable.
var leanCommentFields = []string{
	"id", "task_id", "parent_comment_id",
	"author_id", "author_name", "author_type",
	"is_internal", "created_at", "delivery", "hint",
	// gate_receipt: what the server did with a withdrawal-shaped comment on a gated
	// task (cleared / no_op / not_owner / stale + next_action). Un-derivable, small.
	"gate_receipt",
}

// leanCommentResult projects a created comment onto the fields above.
func leanCommentResult(comment map[string]any) map[string]any {
	lean := map[string]any{}
	for _, f := range leanCommentFields {
		if v, ok := comment[f]; ok {
			lean[f] = v
		}
	}
	return lean
}

// commentsSince keeps only comments created after since. A comment with a
// missing or unparsable created_at fails open (kept, not dropped) — the same
// asymmetry as taskChangedSince: a filter that silently drops content it
// couldn't judge is worse than one that over-returns.
func commentsSince(items []any, since time.Time) []any {
	out := make([]any, 0, len(items))
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			out = append(out, it)
			continue
		}
		raw, _ := m["created_at"].(string)
		if raw == "" {
			out = append(out, it)
			continue
		}
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			out = append(out, it)
			continue
		}
		if t.After(since) {
			out = append(out, it)
		}
	}
	return out
}
