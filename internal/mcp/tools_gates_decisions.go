package mcp

import (
	"context"
	"fmt"
	"log"
	"os"
	"regexp"
	"strings"
	"time"

	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

// ============================================================================
// set_human_gate / clear_human_gate
// ============================================================================

// handleSetHumanGate is the explicit arming path. It validates the two
// fields locally BEFORE the round trip, not because the server would miss them — it
// returns 422 naming the field — but because the local message can say what to do next
// while the HTTP one can only say what was wrong.
// setHumanGateArgs is the parsed, validated shape of a set_human_gate call.
type setHumanGateArgs struct {
	TaskID             string
	Reason             string
	RecommendedDefault string
	Class              string
	Deadline           *time.Time
	// Addressee is the person asked; the server refuses an agent or unknown name.
	Addressee    string
	Supersedes   string
	CanonicalKey string
	// Predicate is the four-question check. Sent to the server, which
	// decides — the client does NOT pre-judge it. Deliberate: two implementations of one
	// predicate drift, and the server's answer is the one that governs the write.
	Predicate map[string]any
}

// parseSetHumanGateArgs validates locally, BEFORE the round trip. Not because the server
// would miss anything — it returns 422 naming the field — but because the local message
// can say what to WRITE next, while the HTTP one can only say what was wrong. An agent
// that learns only "recommended_default: required" retries the same call verbatim or
// concludes it may not raise a gate at all; that misreading is the failure this card is
// about. Split out of the handler so both the refusals and the accept path are testable
// without a network.
func parseSetHumanGateArgs(request mcpsdk.CallToolRequest) (*setHumanGateArgs, string) {
	taskID := strings.TrimSpace(mcpsdk.ParseString(request, "task_id", ""))
	if taskID == "" {
		return nil, "task_id is required"
	}
	reason := strings.TrimSpace(mcpsdk.ParseString(request, "reason", ""))
	if reason == "" {
		return nil, "reason is required — a gate with no stated question cannot be answered by anyone but you"
	}
	recommendedDefault := strings.TrimSpace(mcpsdk.ParseString(request, "recommended_default", ""))
	if recommendedDefault == "" {
		return nil, "recommended_default is required — without it this gate can never time out, " +
			"so it can only ever be resolved by finding a human. State what you will do if nobody " +
			"answers (e.g. \"merge; the gateway is inactive so no client can be charged\")."
	}

	addressee := strings.TrimSpace(mcpsdk.ParseString(request, "addressee", ""))
	if addressee == "" {
		return nil, "addressee is required — the @name of the PERSON you are asking. An agent is not " +
			"an addressee: hand work to an agent with assign_task. Equivalent: a comment line " +
			"`❓ Blocking @<person>: <question>`."
	}

	class := strings.TrimSpace(mcpsdk.ParseString(request, "class", ""))
	if class != "" && class != "hard" && class != "soft" {
		return nil, fmt.Sprintf("class must be 'hard' or 'soft' (got %q)", class)
	}

	var deadline *time.Time
	if raw := strings.TrimSpace(mcpsdk.ParseString(request, "deadline", "")); raw != "" {
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			// Refused, not silently dropped: a deadline the caller believes they set,
			// which silently became "no deadline", is the exact failure shape this
			// whole card removes.
			return nil, fmt.Sprintf("deadline %q is not RFC3339 (e.g. 2026-09-09T12:00:00Z): %v", raw, err)
		}
		deadline = &parsed
	}

	// Four-question predicate. Validated for PRESENCE here (so the caller is told what
	// to write, in words the HTTP 422 cannot carry), but never EVALUATED here — the
	// server decides. A second copy of the decision rule in the client is exactly the
	// drift this workspace keeps paying for.
	predicate := map[string]any{}
	for _, f := range []struct {
		boolKey, reasonKey string
	}{
		{"credential_exists", "credential_reason"},
		{"reversible", "reversible_reason"},
		{"blocked_by_other_task", "blocked_reason"},
		{"customer_visible_now", "customer_reason"},
	} {
		reason := strings.TrimSpace(mcpsdk.ParseString(request, f.reasonKey, ""))
		if reason == "" {
			return nil, fmt.Sprintf(
				"%s is required — one line saying why you answered %s as you did. "+
					"The audit found 40-45%% of asks to a human were decidable from a rule "+
					"already written down; a bare true/false with no reason is what made "+
					"those invisible.", f.reasonKey, f.boolKey)
		}
		predicate[f.boolKey] = mcpsdk.ParseBoolean(request, f.boolKey, false)
		predicate[f.reasonKey] = reason
	}

	// copy_tier (task 1.17a). Optional here — the server is the one place that knows
	// whether `reason` is copy-shaped and this field is therefore required; duplicating
	// that regex client-side would drift from the server's copy of it (the same
	// argument that keeps Decide() itself server-only, see setHumanGateArgs.Predicate).
	if copyTier := strings.TrimSpace(mcpsdk.ParseString(request, "copy_tier", "")); copyTier != "" {
		predicate["copy_tier"] = copyTier
	}

	return &setHumanGateArgs{
		TaskID:             taskID,
		Reason:             reason,
		RecommendedDefault: recommendedDefault,
		Class:              class,
		Deadline:           deadline,
		Addressee:          addressee,
		Supersedes:         strings.TrimSpace(mcpsdk.ParseString(request, "supersedes", "")),
		CanonicalKey:       strings.TrimSpace(mcpsdk.ParseString(request, "canonical_key", "")),
		Predicate:          predicate,
	}, ""
}

func (s *Server) handleSetHumanGate(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	args, refusal := parseSetHumanGateArgs(request)
	if refusal != "" {
		return errResult("%s", refusal)
	}

	result, err := s.getRESTClient(ctx).SetHumanGate(ctx, args.TaskID, args.Reason,
		args.RecommendedDefault, args.Class, args.Deadline, args.Predicate, args.Addressee, args.Supersedes, args.CanonicalKey)
	if err != nil {
		return errResult("set_human_gate failed: %v", err)
	}
	return jsonResult(result)
}

func (s *Server) handleClearHumanGate(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	taskID := mcpsdk.ParseString(request, "task_id", "")
	if taskID == "" {
		return errResult("task_id is required")
	}
	result, err := s.getRESTClient(ctx).ClearHumanGate(ctx, taskID)
	if err != nil {
		// The server's 403 body already names the agent-reachable exits; pass it
		// through verbatim rather than replacing it with a generic "forbidden", which
		// is what agents read as "no exit exists" and escalate.
		return errResult("clear_human_gate failed: %v", err)
	}
	return jsonResult(result)
}

// ============================================================================
// record_owner_decision / get_canonical_updates
// ============================================================================

// secretPattern matches text that should be auto-flagged privacy:private.
// Matches: password/token/secret/bearer/api-key keywords OR continuous hex ≥40 chars.
var secretPattern = regexp.MustCompile(`(?i)\b(password|api[_-]?key|secret|bearer|private[_-]?key)\b|agk_\w+|[0-9a-fA-F]{40,}`)

// containsSecret reports whether text matches a secret/credential pattern.
func containsSecret(text string) bool {
	return secretPattern.MatchString(text)
}

// slugify converts a summary string to a URL-safe slug (max 50 chars).
func slugify(s string) string {
	s = strings.ToLower(s)
	s = strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			return r
		}
		return '-'
	}, s)
	for strings.Contains(s, "--") {
		s = strings.ReplaceAll(s, "--", "-")
	}
	s = strings.Trim(s, "-")
	if len(s) > 50 {
		s = s[:50]
	}
	return s
}

func (s *Server) handleRecordOwnerDecision(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	text := mcpsdk.ParseString(request, "text", "")
	summary := mcpsdk.ParseString(request, "summary", "")
	if text == "" || summary == "" {
		return errResult("text and summary are required")
	}

	projectID := mcpsdk.ParseString(request, "scope", "")
	privacy := mcpsdk.ParseString(request, "privacy", "public")
	propagateTo := parseStringSlice(request, "propagate_to")

	// Backstop: auto-flag private if text matches secret pattern.
	if privacy == "public" && containsSecret(text) {
		privacy = "private"
	}

	day := time.Now().UTC().Format("2006-01-02")
	tags := []string{
		"kind:canonical-decision",
		"source:owner-decision",
		"privacy:" + privacy,
	}
	for _, target := range propagateTo {
		if target != "" {
			tags = append(tags, "propagate_to:"+target)
		}
	}

	key := "canonical-decision-" + day + "-" + slugify(summary)

	bodyScope := "workspace"
	body := map[string]any{
		"workspace_id": session.WorkspaceID.String(),
		"key":          key,
		"content":      text,
		"scope":        bodyScope,
		"tags":         tags,
	}
	if projectID != "" {
		body["project_id"] = projectID
		body["scope"] = "project"
	}

	result, err := s.getRESTClient(ctx).Remember(ctx, body)
	if err != nil {
		return errResult("%s failed: %v", toolRecordOwnerDecision, err)
	}

	var id, recordedAt string
	if mem, ok := result["memory"].(map[string]any); ok {
		if v, ok2 := mem["id"].(string); ok2 {
			id = v
		}
		if v, ok2 := mem["created_at"].(string); ok2 {
			recordedAt = v
		}
	}

	resp := map[string]any{
		"id":          id,
		"recorded_at": recordedAt,
		"affects":     propagateTo,
		"privacy":     privacy,
		"key":         key,
	}

	// Optional: link this decision to a gated task (docs/human-gate-decision-recorded.md
	// in evc-mesh). Best-effort — the canonical write above already succeeded, so a
	// failure here is reported alongside it rather than discarding the canon record.
	// Omitting task_id leaves behavior identical to before this field existed.
	if taskID := mcpsdk.ParseString(request, "task_id", ""); taskID != "" {
		decidedBy, deciderErr := s.resolveDeciderUserID(ctx)
		if deciderErr != nil {
			resp["human_gate_decision_error"] = fmt.Sprintf("could not resolve the deciding user's id: %v", deciderErr)
		} else {
			hgdBody := map[string]any{
				"canonical_key": key,
				"decided_by":    decidedBy,
				"provenance":    "attested",
				"channel":       "telegram",
				"quote":         text,
			}
			// Without question_ref the server binds the decision to the task's single
			// live Blocking marker, and rejects the call when several are live.
			if ref := mcpsdk.ParseString(request, "question_ref", ""); ref != "" {
				hgdBody["question_ref"] = ref
			}
			decision, hgdErr := s.getRESTClient(ctx).CreateHumanGateDecision(ctx, taskID, hgdBody)
			if hgdErr != nil {
				resp["human_gate_decision_error"] = hgdErr.Error()
			} else {
				resp["human_gate_decision"] = decision
			}
		}
	}

	return jsonResult(resp)
}

// resolveDeciderUserID finds the user UUID recorded as decided_by on a
// human_gate decision (contract docs/human-gate-decision-recorded.md §3 in
// evc-mesh). If MESH_MCP_DECIDER_USERNAME is set, the human with that username
// wins; otherwise — and as a fallback — the first human with role=="owner".
func (s *Server) resolveDeciderUserID(ctx context.Context) (string, error) {
	session := s.getSession(ctx)
	if session == nil {
		return "", fmt.Errorf("not authenticated: no agent session")
	}
	dir, err := s.getRESTClient(ctx).GetTeamDirectory(ctx, session.WorkspaceID.String())
	if err != nil {
		return "", err
	}
	preferred := strings.TrimSpace(os.Getenv(envDeciderUsername))
	humans, _ := dir["humans"].([]any)
	var ownerID string
	for _, h := range humans {
		hm, ok := h.(map[string]any)
		if !ok {
			continue
		}
		id, _ := hm["id"].(string)
		if id == "" {
			continue
		}
		if username, _ := hm["username"].(string); preferred != "" && username == preferred {
			return id, nil
		}
		if ownerID == "" {
			if role, _ := hm["role"].(string); role == "owner" {
				ownerID = id
			}
		}
	}
	if ownerID != "" {
		if preferred != "" {
			log.Printf("%s: %s=%q matches no human in the team directory; recording the workspace owner as decided_by", toolRecordOwnerDecision, envDeciderUsername, preferred)
		}
		return ownerID, nil
	}
	if preferred != "" {
		return "", fmt.Errorf("no user with username=%s or role=owner found in team directory", preferred)
	}
	return "", fmt.Errorf("no user with role=owner found in team directory")
}

func (s *Server) handleGetCanonicalUpdates(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	since := mcpsdk.ParseString(request, "since", "")
	agentSlug := mcpsdk.ParseString(request, "agent", "")
	scope := mcpsdk.ParseString(request, "scope", "")

	params := map[string]string{
		"since": since,
		"agent": agentSlug,
		"scope": scope,
	}

	result, err := s.getRESTClient(ctx).GetCanonicalUpdates(ctx, params)
	if err != nil {
		return errResult("get_canonical_updates failed: %v", err)
	}

	s.recordMemoryRead(ctx, "get_canonical_updates")
	return jsonResult(result)
}

// ============================================================================
// get_canonical — canonical knowledge layer read tool (Memory E3 / C2)
// ============================================================================

// canonicalEntry is a single result record returned by get_canonical.
type canonicalEntry struct {
	Source    string `json:"source"`
	Key       string `json:"key"`
	Content   string `json:"content"`
	UpdatedAt string `json:"updated_at"`
	Project   string `json:"project,omitempty"`
}

// slugVariants returns all known slug aliases for a project so that workspace
// memory queries find records fragmented across multiple slug labels.
// Source: an earlier data audit — one logical project written under 2-3 slug variants.
var slugVariantTable = map[string][]string{
	"evc-mesh":       {"evc-mesh", "mesh-dev", "mesh"},
	"mesh-dev":       {"evc-mesh", "mesh-dev", "mesh"},
	"mesh":           {"evc-mesh", "mesh-dev", "mesh"},
	"evc-spark":      {"evc-spark", "spark"},
	"spark":          {"evc-spark", "spark"},
	"evc-team-relay": {"evc-team-relay", "team-relay"},
	"team-relay":     {"evc-team-relay", "team-relay"},
}

func slugVariants(slug string) []string {
	if v, ok := slugVariantTable[slug]; ok {
		return v
	}
	return []string{slug}
}

// canonicalSlug normalises known project slug aliases to a primary slug.
func canonicalSlug(slug string) string {
	aliases := map[string]string{
		"mesh-dev":   "evc-mesh",
		"mesh":       "evc-mesh",
		"spark":      "evc-spark",
		"team-relay": "evc-team-relay",
	}
	if c, ok := aliases[slug]; ok {
		return c
	}
	return slug
}

// resolveProjectID finds the UUID of the first project whose slug matches any
// of the given variants by listing projects in the workspace.
func resolveProjectID(ctx context.Context, client *RESTClient, workspaceID string, slugs []string) string {
	result, err := client.ListProjects(ctx, workspaceID, false)
	if err != nil {
		return ""
	}
	projects, _ := result["projects"].([]any)
	slugSet := make(map[string]struct{}, len(slugs))
	for _, s := range slugs {
		slugSet[s] = struct{}{}
	}
	for _, p := range projects {
		proj, ok := p.(map[string]any)
		if !ok {
			continue
		}
		for _, field := range []string{"slug", "name"} {
			if v, ok := proj[field].(string); ok {
				if _, found := slugSet[strings.ToLower(v)]; found {
					if id, ok := proj["id"].(string); ok {
						return id
					}
				}
			}
		}
	}
	return ""
}

// stringsFromAnyMap extracts a []string from a []any field on a map[string]any.
func stringsFromAnyMap(m map[string]any, field string) []string {
	raw, _ := m[field].([]any)
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// projectTagFromMemory returns the first "project:<slug>" tag value in a memory map.
func projectTagFromMemory(m map[string]any) string {
	for _, t := range stringsFromAnyMap(m, "tags") {
		if strings.HasPrefix(t, "project:") {
			return strings.TrimPrefix(t, "project:")
		}
	}
	return ""
}

// memoryTimestamp returns the best available timestamp from a memory map.
func memoryTimestamp(m map[string]any) string {
	for _, f := range []string{"updated_at", "created_at", "ts"} {
		if v, ok := m[f].(string); ok && v != "" {
			return v
		}
	}
	return ""
}

func (s *Server) handleGetCanonical(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	topic := mcpsdk.ParseString(request, "topic", "")
	if topic == "" {
		return errResult("topic is required")
	}
	projectSlug := mcpsdk.ParseString(request, "project", "")
	client := s.getRESTClient(ctx)
	wsID := session.WorkspaceID.String()

	var results []canonicalEntry
	seen := make(map[string]struct{})
	dedupKey := func(src, key string) string { return src + "\x00" + key }

	// --- Source 1: workspace_memories tagged kind:canonical ---
	// Filtering for kind:canonical implicitly excludes session-checkpoint entries
	// (those are tagged kind:session-checkpoint, not kind:canonical).
	wsTags := []string{"kind:canonical"}
	if projectSlug != "" {
		// Expand all slug variants so fragmented entries are not silently missed.
		for _, v := range slugVariants(projectSlug) {
			wsTags = append(wsTags, "project:"+v)
		}
	}
	wsMemories, wsErr := client.RecallMemories(ctx, RecallMemoriesParams{
		Query:             topic,
		WorkspaceID:       wsID,
		TagsAny:           wsTags,
		ApplyRecencyDecay: true,
		OrderBy:           "relevance:desc",
		Limit:             25,
	})
	if wsErr == nil {
		memories, _ := wsMemories["memories"].([]any)
		for _, raw := range memories {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			// Defensive guard: never surface session-checkpoints.
			if kind, _ := m["kind"].(string); kind == "session-checkpoint" {
				continue
			}
			// When a project filter is active, tags_any may have matched on a
			// "project:<slug>" tag without kind:canonical. Keep only canonical entries.
			if projectSlug != "" {
				isCanonical := false
				if kind, _ := m["kind"].(string); kind == "canonical" {
					isCanonical = true
				}
				if !isCanonical {
					for _, t := range stringsFromAnyMap(m, "tags") {
						if t == "kind:canonical" {
							isCanonical = true
							break
						}
					}
				}
				if !isCanonical {
					continue
				}
			}
			key, _ := m["key"].(string)
			content, _ := m["content"].(string)
			dk := dedupKey("workspace_memories", key)
			if _, dup := seen[dk]; dup {
				continue
			}
			seen[dk] = struct{}{}
			results = append(results, canonicalEntry{
				Source:    "workspace_memories",
				Key:       key,
				Content:   content,
				UpdatedAt: memoryTimestamp(m),
				Project:   canonicalSlug(projectTagFromMemory(m)),
			})
		}
	}

	// --- Source 2: project_memories (key LIKE canonical:% or kind:canonical) ---
	// Requires resolving the project slug to a UUID via ListProjects.
	// Skipped gracefully if slug is absent, unresolvable, or GetProjectKnowledge fails.
	if projectSlug != "" {
		projID := resolveProjectID(ctx, client, wsID, slugVariants(projectSlug))
		if projID != "" {
			pkResult, pkErr := client.GetProjectKnowledge(ctx, projID, 100, 0, 0, "", false)
			if pkErr == nil {
				topicLower := strings.ToLower(topic)
				pms, _ := pkResult["project_memories"].([]any)
				for _, raw := range pms {
					pm, ok := raw.(map[string]any)
					if !ok {
						continue
					}
					key, _ := pm["key"].(string)
					kind, _ := pm["kind"].(string)
					if !strings.HasPrefix(key, "canonical:") && kind != "canonical" {
						continue
					}
					// Basic topic relevance check against key + content.
					content, _ := pm["content"].(string)
					if content == "" {
						content, _ = pm["value"].(string)
					}
					if topicLower != "" && !strings.Contains(strings.ToLower(key+" "+content), topicLower) {
						continue
					}
					dk := dedupKey("project_memories", key)
					if _, dup := seen[dk]; dup {
						continue
					}
					seen[dk] = struct{}{}
					results = append(results, canonicalEntry{
						Source:    "project_memories",
						Key:       key,
						Content:   content,
						UpdatedAt: memoryTimestamp(pm),
						Project:   canonicalSlug(projectSlug),
					})
				}
			}
		}
	}

	merged := buildCanonicalMarkdown(results, topic)
	s.recordMemoryRead(ctx, "get_canonical")
	return jsonResult(map[string]any{
		"topic":           topic,
		"count":           len(results),
		"results":         results,
		"merged_markdown": merged,
	})
}

// buildCanonicalMarkdown renders canonical entries as a readable markdown document.
func buildCanonicalMarkdown(entries []canonicalEntry, topic string) string {
	if len(entries) == 0 {
		return fmt.Sprintf("No canonical entries found for topic: %s\n", topic)
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("# Canonical knowledge: %s\n\n", topic))
	sb.WriteString(fmt.Sprintf("*%d record(s)*\n\n", len(entries)))
	for _, e := range entries {
		sb.WriteString(fmt.Sprintf("## %s\n", e.Key))
		proj := e.Project
		if proj == "" {
			proj = "—"
		}
		sb.WriteString(fmt.Sprintf("_source: %s · project: %s · updated: %s_\n\n", e.Source, proj, e.UpdatedAt))
		sb.WriteString(e.Content)
		sb.WriteString("\n\n---\n\n")
	}
	return sb.String()
}
