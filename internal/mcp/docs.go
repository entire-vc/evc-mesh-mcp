package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/google/uuid"
	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

// Documents: list_docs and get_doc.
//
// The whole point of these two tools is what they do NOT return. A document is
// an order of magnitude larger than a task, and an agent that reads a page to
// answer a question about one paragraph pays for the whole page for the rest of
// its session. So the body is never returned unless it was asked for by name,
// and "asked for by name" has three grades: one section, or the whole thing, or
// neither.
//
// Everything here is a projection over the REST API — no shape is invented, and
// unknown fields are passed through rather than enumerated (see stripKeys).

// docListNoiseKeys are dropped from every document in a list.
//
// `body` should never appear on a list response at all — the API populates it
// only for single-document reads. It is dropped anyway, defensively: a future
// server that starts including it would otherwise silently turn the cheap call
// into the expensive one, and nothing in the tool would notice. This is the
// guarantee "a listing carries no bodies" made structural instead of assumed.
//
// `storage_key` is an internal object-storage address. It is not useful to an
// agent and not something to hand out.
var docListNoiseKeys = []string{"body", "storage_key"}

// headingNoiseKeys are dropped from every heading in an outline.
//
// They are byte offsets into the markdown, and an agent has no use for one: the
// entire design of this feature is that agents address text by heading or by
// quotation and the SERVER computes offsets, precisely because an agent
// computing them gets them wrong (the Cyrillic case that returned 475 for a
// correct answer of 853). Carrying them would be paying context for a number
// nobody may act on. The span they describe survives as size_bytes.
var headingNoiseKeys = []string{"start", "end", "line"}

// stripKeys removes the named keys from a copy of m, leaving everything else —
// including fields this build has never heard of — untouched.
//
// A drop-list rather than an allow-list, and that is the whole point: an
// allow-list silently deletes any field a newer server adds, so the tool would
// have to be released in lockstep with the API to keep working. A
// changed /dependencies response broke get_task for the entire workspace for exactly
// that class of reason. Passing unknown fields through costs nothing and means a
// server ahead of this binary degrades to "extra data" instead of "missing data".
func stripKeys(m map[string]any, keys []string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	for _, k := range keys {
		delete(out, k)
	}
	return out
}

// asMapSlice coerces a decoded JSON array into []map[string]any, skipping
// anything that is not an object. Tolerant on purpose: a malformed or
// unexpected element is ignored rather than failing the whole read.
func asMapSlice(v any) []map[string]any {
	raw, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// asString returns m[key] as a string, or "" if absent or not a string.
func asString(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// asInt returns m[key] as an int. JSON numbers decode as float64 through
// map[string]any; both are accepted so the helper does not depend on which
// decoder produced the map.
func asInt(m map[string]any, key string) (int, bool) {
	switch n := m[key].(type) {
	case float64:
		return int(n), true
	case int:
		return n, true
	case json.Number:
		if i, err := strconv.Atoi(n.String()); err == nil {
			return i, true
		}
	}
	return 0, false
}

// documentPaths computes the slug path of every document in a project — the
// "architecture/adr/adr-004" form that get_doc accepts in place of a uuid.
//
// The API returns each document's slug and parent_id but not its path, because a
// path is a property of the tree rather than of the row. Walking parents here
// keeps that one call body-free; resolving a path by asking the server for each
// candidate document would download a markdown page per probe.
//
// A document whose parent is missing from the set (an unreadable parent, or a
// page beyond the last one fetched) is keyed by its own slug alone, so it stays
// addressable instead of vanishing.
func documentPaths(docs []map[string]any) map[string]string {
	slugByID := make(map[string]string, len(docs))
	parentByID := make(map[string]string, len(docs))
	for _, d := range docs {
		id := asString(d, "id")
		if id == "" {
			continue
		}
		slugByID[id] = asString(d, "slug")
		if p, ok := d["parent_id"].(string); ok {
			parentByID[id] = p
		}
	}

	paths := make(map[string]string, len(docs))
	for id := range slugByID {
		segments := []string{}
		// Bounded by the number of documents: a cycle in parent_id, which the
		// schema should prevent but this code must survive, terminates here
		// instead of hanging the agent's session.
		seen := make(map[string]bool, 8)
		for cur := id; cur != "" && !seen[cur] && len(segments) <= len(slugByID); {
			seen[cur] = true
			slug, known := slugByID[cur]
			if !known {
				break
			}
			segments = append([]string{slug}, segments...)
			cur = parentByID[cur]
		}
		paths[id] = strings.Join(segments, "/")
	}
	return paths
}

// fetchProjectDocuments pulls every page of a project's document list.
//
// The tool's job is to be a map of what exists, and a map that stops at the
// first 200 rows is a map with the edges cut off — the caller cannot tell a
// short project from a truncated one. Pages are capped so a runaway server
// cannot spin here; the cap is reported to the caller rather than hidden.
func (s *Server) fetchProjectDocuments(ctx context.Context, projectID string, includeArchived bool) ([]map[string]any, bool, error) {
	const (
		pageSize = 200
		maxPages = 25
	)

	client := s.getRESTClient(ctx)
	all := []map[string]any{}

	for page := 1; page <= maxPages; page++ {
		params := map[string]string{
			"page":      strconv.Itoa(page),
			"page_size": strconv.Itoa(pageSize),
		}
		if includeArchived {
			params["include_archived"] = "true"
		}

		resp, err := client.ListDocuments(ctx, projectID, params)
		if err != nil {
			return nil, false, err
		}

		items := asMapSlice(resp["items"])
		all = append(all, items...)

		hasMore, _ := resp["has_more"].(bool)
		if !hasMore || len(items) == 0 {
			return all, false, nil
		}
	}

	return all, true, nil
}

// ============================================================================
// search_docs
// ============================================================================

func (s *Server) handleSearchDocs(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	projectID := mcpsdk.ParseString(request, "project_id", "")
	if projectID == "" {
		return errResult("project_id is required")
	}
	query := mcpsdk.ParseString(request, "query", "")
	if query == "" {
		return errResult("query is required")
	}
	limit := mcpsdk.ParseInt(request, "limit", 0)

	resp, err := s.getRESTClient(ctx).SearchDocuments(ctx, projectID, query, limit)
	if err != nil {
		return errResult("search_docs failed: %v", err)
	}
	hits := asMapSlice(resp["items"])

	// A hit carries no parent_id (it is a search result, not a tree node), so
	// resolving each one's path means walking the same tree list_docs walks.
	// includeArchived=true: search itself does not exclude archived documents,
	// and a hit with no path would be unusable with get_doc.
	docs, truncated, err := s.fetchProjectDocuments(ctx, projectID, true)
	if err != nil {
		return errResult("search_docs: failed to resolve result paths: %v", err)
	}
	paths := documentPaths(docs)

	items := make([]map[string]any, 0, len(hits))
	for _, h := range hits {
		item := make(map[string]any, len(h)+1)
		for k, v := range h {
			item[k] = v
		}
		id := asString(h, "id")
		if p, ok := paths[id]; ok && p != "" {
			item["path"] = p
		} else {
			// The project listing didn't cover this id — either it was cut off
			// by the page cap (see truncated below), or, less likely, a race
			// between the search and the listing. Fall back to the bare slug
			// rather than leaving path silently absent: get_doc resolves a bare
			// slug when it is unambiguous.
			item["path"] = asString(h, "slug")
		}
		items = append(items, item)
	}

	out := map[string]any{
		"items": items,
		"count": len(items),
	}
	if truncated {
		out["path_resolution_truncated"] = true
		out["note"] = "the project's document tree is larger than the page cap used to resolve paths; some result paths above may be a bare slug instead of the full path"
	}

	return jsonResult(out)
}

// ============================================================================
// list_docs
// ============================================================================

// list_docs paging: the default keeps a reply small, the cap stops a caller
// from asking for the whole project in one go again.
const (
	docListDefaultLimit = 50
	docListMaxLimit     = 200
)

func (s *Server) handleListDocs(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	projectID := mcpsdk.ParseString(request, "project_id", "")
	if projectID == "" {
		return errResult("project_id is required")
	}
	includeArchived := mcpsdk.ParseBoolean(request, "include_archived", false)

	docs, truncated, err := s.fetchProjectDocuments(ctx, projectID, includeArchived)
	if err != nil {
		return errResult("failed to list documents: %v", err)
	}

	paths := documentPaths(docs)

	hasChildren := make(map[string]bool, len(docs))
	for _, d := range docs {
		if p, ok := d["parent_id"].(string); ok && p != "" {
			hasChildren[p] = true
		}
	}

	// Paths and has_children above are computed over the WHOLE listing — a
	// child's path needs its ancestors, which may sit on another page — and only
	// then is the output sliced. The slice is what keeps a big project from
	// arriving as one 100k-character reply.
	limit := mcpsdk.ParseInt(request, "limit", docListDefaultLimit)
	if limit <= 0 {
		limit = docListDefaultLimit
	}
	limit = min(limit, docListMaxLimit)
	offset := max(mcpsdk.ParseInt(request, "offset", 0), 0)
	total := len(docs)
	end := min(offset+limit, total)
	page := docs[min(offset, total):end]

	items := make([]map[string]any, 0, len(page))
	for _, d := range page {
		item := stripKeys(d, docListNoiseKeys)
		id := asString(d, "id")
		item["path"] = paths[id]
		item["has_children"] = hasChildren[id]
		items = append(items, item)
	}

	out := map[string]any{
		"items":       items,
		"count":       len(items),
		"total_count": total,
		"limit":       limit,
		"offset":      offset,
		"has_more":    end < total,
	}
	if truncated {
		// Named, not swallowed: a listing that quietly stopped early reads
		// exactly like a complete one.
		out["truncated"] = true
		out["note"] = "listing stopped at the page cap; some documents are not shown"
	}

	return jsonResult(out)
}

// ============================================================================
// get_doc
// ============================================================================

// docRefDescription is the `doc` argument of every tool that addresses an
// existing document. One text so the four tools cannot drift apart on what a
// path reference survives.
const docRefDescription = "Document UUID, or a slug path like 'architecture/adr/adr-004' (a path also needs project_id). " +
	"A path survives the document being moved: the old path still resolves, and so does a bare slug " +
	"('adr-004') when exactly one live document in the project has it. When the reference was not the live path, " +
	"the reply carries moved_to — the document's current path; use that from now on. A bare slug shared by " +
	"several documents is a 409 ('Ambiguous document slug') listing the full paths: pick one and repeat the call " +
	"with the full path or the UUID. The UUID never changes."

// resolveDocRef turns the tool's `doc` argument into a document uuid. A uuid is
// returned as-is; anything else is treated as a slug path and resolved by the
// server (GET .../documents/by-path/...), which owns the rules: a live path, then
// the old path of a document that was moved, then a bare slug that names exactly
// one live document at any depth. movedTo is the document's current path when the
// reference was not its live path (empty otherwise) — the caller should surface
// it so the reference can be corrected.
func (s *Server) resolveDocRef(ctx context.Context, ref, projectID string) (docID, movedTo string, err error) {
	if _, perr := uuid.Parse(ref); perr == nil {
		return ref, "", nil
	}

	if projectID == "" {
		return "", "", fmt.Errorf("%q is not a uuid, so it is read as a slug path — pass project_id to resolve it", ref)
	}

	want := strings.Trim(strings.TrimSpace(ref), "/")
	doc, gerr := s.getRESTClient(ctx).GetDocumentByPath(ctx, projectID, want)
	if gerr != nil {
		var apiErr *APIError
		if errors.As(gerr, &apiErr) {
			switch apiErr.StatusCode {
			case http.StatusNotFound:
				return "", "", fmt.Errorf("no document at path %q in this project", want)
			case http.StatusConflict:
				detail, _ := apiErr.Body["details"].(string)
				return "", "", fmt.Errorf("%q is ambiguous — pass the full path or the uuid. %s", want, detail)
			}
		}
		return "", "", fmt.Errorf("failed to resolve path: %w", gerr)
	}

	id, _ := doc["id"].(string)
	if id == "" {
		return "", "", fmt.Errorf("failed to resolve path %q: the server returned no document id", want)
	}
	movedTo, _ = doc["moved_to"].(string)
	return id, movedTo, nil
}

// withMovedTo stamps the redirect onto a tool reply, so a caller who addressed a
// document by an old path or a bare slug is told where it lives now.
func withMovedTo(out map[string]any, movedTo string) map[string]any {
	if movedTo != "" && out != nil {
		out["moved_to"] = movedTo
	}
	return out
}

// maxDefaultHeadings bounds the outline returned by a default get_doc.
//
// An outline's cost scales with the NUMBER of headings, not with the length of
// the body, and those come apart badly: a 50KB page of ordinary prose has a few
// dozen headings and costs well under a kilobyte, but the same 50KB chopped into
// 80 short sections costs more than ten. Without a bound, "the cheap read" is
// only cheap on documents that happen to be shaped kindly — which is exactly the
// kind of default that passes its test and then surprises somebody in
// production.
//
// Truncation is reported rather than silent, and it costs the caller nothing:
// every section remains reachable by name through section=, and outline_depth
// surveys a deep document top-down.
const maxDefaultHeadings = 40

// trimOutline drops byte offsets from each heading and replaces the span they
// describe with size_bytes, so an agent can still judge whether a section is
// worth reading without reading it.
//
// depth > 0 keeps only headings at that level or shallower — the way a printed
// table of contents shows chapters before it shows every subsection.
func trimOutline(headings []map[string]any, depth int) []map[string]any {
	out := make([]map[string]any, 0, len(headings))
	for _, h := range headings {
		if depth > 0 {
			if level, ok := asInt(h, "level"); ok && level > depth {
				continue
			}
		}
		trimmed := stripKeys(h, headingNoiseKeys)
		start, okStart := asInt(h, "start")
		end, okEnd := asInt(h, "end")
		if okStart && okEnd && end >= start {
			trimmed["size_bytes"] = end - start
		}
		out = append(out, trimmed)
	}
	return out
}

func (s *Server) handleGetDoc(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	ref := mcpsdk.ParseString(request, "doc", "")
	if ref == "" {
		return errResult("doc is required (a document uuid, or a slug path with project_id)")
	}
	projectID := mcpsdk.ParseString(request, "project_id", "")
	wantBody := mcpsdk.ParseBoolean(request, "body", false)
	section := strings.TrimSpace(mcpsdk.ParseString(request, "section", ""))
	versionOnly := mcpsdk.ParseBoolean(request, "version_only", false)

	docID, movedTo, err := s.resolveDocRef(ctx, ref, projectID)
	if err != nil {
		return errResult("%v", err)
	}

	client := s.getRESTClient(ctx)

	// One section. Checked before `body` so that asking for both is not silently
	// resolved into the expensive one.
	if section != "" {
		resp, err := client.GetDocumentSection(ctx, docID, section)
		if err != nil {
			return errResult("failed to read section %q: %v", section, err)
		}
		if h, ok := resp["heading"].(map[string]any); ok {
			resp["heading"] = stripKeys(h, headingNoiseKeys)
		}
		return jsonResult(withMovedTo(resp, movedTo))
	}

	// The whole page, because it was asked for by name.
	if wantBody {
		resp, err := client.GetDocument(ctx, docID)
		if err != nil {
			return errResult("failed to read document: %v", err)
		}
		return jsonResult(withMovedTo(stripKeys(resp, []string{"storage_key"}), movedTo))
	}

	outline, err := client.GetDocumentOutline(ctx, docID)
	if err != nil {
		return errResult("failed to read document outline: %v", err)
	}

	// version_only: the cheapest question there is — "has this changed since I
	// read it?" — answered without the outline it was computed alongside.
	if versionOnly {
		out := withMovedTo(stripKeys(outline, []string{"outline"}), movedTo)
		return jsonResult(out)
	}

	depth := 0
	if d, err := strconv.Atoi(mcpsdk.ParseString(request, "outline_depth", "0")); err == nil {
		depth = d
	}

	headings := trimOutline(asMapSlice(outline["outline"]), depth)

	out := withMovedTo(stripKeys(outline, nil), movedTo)
	out["body_omitted"] = true
	hint := "body not returned by default. Read one section with section=\"<heading or anchor>\", or the whole page with body=true."

	if len(headings) > maxDefaultHeadings {
		out["outline_total"] = len(headings)
		out["outline_truncated"] = true
		headings = headings[:maxDefaultHeadings]
		hint += fmt.Sprintf(" Outline truncated to the first %d of %d headings —"+
			" narrow it with outline_depth=1|2, or read a section by name with section=.",
			maxDefaultHeadings, out["outline_total"])
	}

	out["outline"] = headings
	out["hint"] = hint

	return jsonResult(out)
}

// ============================================================================
// create_doc
// ============================================================================

const (
	canonicalDocFolders = "specs, decisions, plans, research, reports, guides, e2e, registry, archive"
	docFolderCanonHelp  = "Use a canonical folder (" + canonicalDocFolders + ") for project documents. " +
		"The project root is reserved for those folders and state or product-state."
	docArtifactHelp = "Use upload_artifact on the task for one-off diffs, logs, probes, and screenshots."
)

var (
	allowedDocRootSlugs = strings.Split(canonicalDocFolders+", state, product-state", ", ")
	probeDocPattern     = regexp.MustCompile(`(?i)^zz[-_]|delete\s*me|^(ac\d+|f\d+)[-_]probe|\bselftest\b`)
)

func isValidExtraDocRootSlug(slug string) bool {
	if slug == "" || strings.Contains(slug, "/") {
		return false
	}
	for _, r := range slug {
		if unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

// effectiveAllowedDocRootSlugs returns the default allowed root slugs plus any
// operator-configured extras from MESH_MCP_EXTRA_DOC_ROOT_SLUGS (comma-separated).
// Invalid entries (empty, containing '/', or containing whitespace) are ignored.
func effectiveAllowedDocRootSlugs() []string {
	out := make([]string, 0, len(allowedDocRootSlugs))
	out = append(out, allowedDocRootSlugs...)
	extra := strings.TrimSpace(os.Getenv("MESH_MCP_EXTRA_DOC_ROOT_SLUGS"))
	if extra == "" {
		return out
	}
	for _, raw := range strings.Split(extra, ",") {
		slug := strings.ToLower(strings.TrimSpace(raw))
		if slug == "" {
			continue
		}
		if !isValidExtraDocRootSlug(slug) {
			log.Printf("WARNING: ignoring invalid MESH_MCP_EXTRA_DOC_ROOT_SLUGS entry %q", raw)
			continue
		}
		if slices.Contains(out, slug) {
			continue
		}
		out = append(out, slug)
	}
	return out
}

func (s *Server) handleCreateDoc(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	projectID := mcpsdk.ParseString(request, "project_id", "")
	if projectID == "" {
		return errResult("project_id is required")
	}
	title := strings.TrimSpace(mcpsdk.ParseString(request, "title", ""))
	if title == "" {
		return errResult("title is required")
	}

	payload := map[string]any{
		"title": title,
		"body":  mcpsdk.ParseString(request, "body", ""),
	}
	requestSlug := mcpsdk.ParseString(request, "slug", "")
	if requestSlug != "" {
		payload["slug"] = requestSlug
	}
	parentID := mcpsdk.ParseString(request, "parent_id", "")
	if parentID != "" {
		payload["parent_id"] = parentID
	}
	if hasArgument(request, "position") {
		payload["position"] = int(mcpsdk.ParseFloat64(request, "position", 0))
	}

	doc, err := s.getRESTClient(ctx).CreateDocument(ctx, projectID, payload)
	if err != nil {
		return errResult("failed to create document: %v", err)
	}

	// The body is dropped from the reply: the caller wrote it, so echoing it back
	// spends context on text they already have. `version` is kept and is the
	// point of the reply — it is what the next update_doc passes as base_version,
	// so a create followed by an edit needs no read in between.
	result := stripKeys(doc, docListNoiseKeys)
	slug := asString(doc, "slug")
	if slug == "" {
		slug = requestSlug
	}
	allowedRootSlugs := effectiveAllowedDocRootSlugs()
	switch {
	case probeDocPattern.MatchString(slug) || probeDocPattern.MatchString(title):
		result["warning"] = map[string]any{
			"code":               "probe_document",
			"message":            "Document created. Its slug or title matches a temporary probe pattern.",
			"allowed_root_slugs": allowedRootSlugs,
			"next_step":          docArtifactHelp + " Archive the temporary document after saving the artifact.",
		}
	case parentID == "" && !slices.Contains(allowedRootSlugs, strings.ToLower(slug)):
		result["warning"] = map[string]any{
			"code":               "noncanonical_root_document",
			"message":            "Document created at the project root with a noncanonical slug.",
			"allowed_root_slugs": allowedRootSlugs,
			"next_step": "Find the canonical folder UUID with list_docs. Move the document with update_doc using its id as doc, " +
				"the folder UUID as parent_id, and the returned version as base_version. " + docArtifactHelp,
		}
	}
	return jsonResult(result)
}

// ============================================================================
// update_doc
// ============================================================================

// conflictResult renders a 409 from a conditional write.
//
// Returned as an ERROR, because the single most important fact is what actually
// happened to the caller's text — a caller that misreads this will either
// believe an edit landed that did not, or redo an edit that already did. The
// server distinguishes three causes under one status code, and they need
// different recipes: a plain version race (retry with the version given,
// append is a safe alternative), a copy that fell behind its Team Relay
// original (append does NOT help — it would still build on the stale copy;
// the fix is to re-open and re-apply, once the refresh TTL has elapsed —
// re-opening inside it re-fetches nothing and conflicts again), and a write
// that already reached Team
// Relay (nothing to retry — redoing it would duplicate the text). Collapsing
// all three into the version-race wording is what used to send a caller stuck
// on the second case back through `append`, straight into the same conflict.
func conflictResult(apiErr *APIError) (*mcpsdk.CallToolResult, error) {
	code := ""
	if apiErr.Body != nil {
		code = asString(apiErr.Body, "code")
		if code == "" {
			// apierror.Error carries the HTTP status in "code" (a number) and the
			// machine code in "error_code".
			code = asString(apiErr.Body, "error_code")
		}
	}

	switch code {
	case "document_slug_taken":
		return errResult("409 slug taken — NOTHING WAS WRITTEN. "+
			"A live document with this slug already exists in the target folder (server: %s). This is not a "+
			"version conflict: retrying with another base_version will fail the same way. "+
			"Rename or move one of the two documents, pick another slug, or delete "+
			"the other document if it is an empty duplicate.", apiErr.Message)
	case "external_source_conflict":
		sourcePath := "unknown"
		if apiErr.Body != nil {
			if v := asString(apiErr.Body, "source_path"); v != "" {
				sourcePath = v
			}
		}
		return errResult("409 external source conflict — NOTHING WAS WRITTEN, on either side. "+
			"%s is a copy of a Team Relay document, and the original changed since you opened it. "+
			"Re-reading this copy does not by itself show the new original — it is only refreshed "+
			"from the source when the document is re-opened, and only once the project's sync "+
			"interval has elapsed (5 minutes by default). Re-open it (get_doc), re-apply your "+
			"change on top of the refreshed text, and save again — but if the re-opened text still "+
			"looks unchanged, you are inside that interval and the copy has not been re-fetched "+
			"yet: wait it out and re-open again, because saving on top of the stale copy conflicts "+
			"exactly the same way. Do not retry with append either: the conflict is with the "+
			"external source, not with a version number, so appending to the stale copy fails the "+
			"same way.",
			sourcePath)
	case "external_source_write_landed":
		sourcePath := "unknown"
		if apiErr.Body != nil {
			if v := asString(apiErr.Body, "source_path"); v != "" {
				sourcePath = v
			}
		}
		return errResult("409 external write landed — your change WAS SAVED, to %s on Team Relay. "+
			"Only this Mesh copy is behind; it catches up on its own the next time the document is "+
			"opened, once the project's sync interval has elapsed. Do not re-apply your change or "+
			"retry the write — it is already on the source, and retrying would duplicate it there.",
			sourcePath)
	default:
		current := "unknown"
		hasCurrent := false
		if apiErr.Body != nil {
			if v, ok := asInt(apiErr.Body, "current_version"); ok {
				current = strconv.Itoa(v)
				hasCurrent = true
			}
		}
		if code != "document_version_conflict" && !hasCurrent {
			// Some other 409 (the server named no version): claiming a version race
			// here sends the caller to retry with a number that does not exist.
			return errResult("409 conflict — NOTHING WAS WRITTEN. The server refused the write and "+
				"it is not a version conflict (no current_version was given): %s", apiErr.Message)
		}
		return errResult("409 version conflict — NOTHING WAS WRITTEN. "+
			"The document is now at version %s; somebody else wrote to it after you read it. "+
			"Re-read it (get_doc, or get_doc version_only=true), re-apply your change on top of "+
			"the current text, and retry with base_version=%s. "+
			"Do not retry with the same base_version — it will conflict again. "+
			"If you are only adding to the end, use append instead: it needs no base_version and cannot conflict.",
			current, current)
	}
}

func (s *Server) handleUpdateDoc(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	ref := mcpsdk.ParseString(request, "doc", "")
	if ref == "" {
		return errResult("doc is required (a document uuid, or a slug path with project_id)")
	}
	projectID := mcpsdk.ParseString(request, "project_id", "")

	hasAppend := hasArgument(request, "append")
	hasBody := hasArgument(request, "body")
	hasBase := hasArgument(request, "base_version")

	// Replace and append are different intentions, and guessing which one was
	// meant is how the wrong text ends up in a document. The server refuses this
	// too; refusing here saves the round trip and can say it more usefully.
	if hasAppend && hasBody {
		return errResult("send either body (replace the whole document) or append (add to the end), not both")
	}

	payload := map[string]any{}
	if hasBody {
		payload["body"] = mcpsdk.ParseString(request, "body", "")
	}
	if hasAppend {
		payload["append_body"] = mcpsdk.ParseString(request, "append", "")
	}
	if hasArgument(request, "section") {
		if !hasBody {
			return errResult("section needs body: the new text of that section, heading line included, " +
				"exactly as get_doc section=... returned it. The rest of the document is left untouched.")
		}
		payload["section"] = mcpsdk.ParseString(request, "section", "")
	}
	if hasArgument(request, "allow_shrink") {
		payload["allow_shrink"] = mcpsdk.ParseBoolean(request, "allow_shrink", false)
	}
	if hasArgument(request, "title") {
		payload["title"] = mcpsdk.ParseString(request, "title", "")
	}
	if hasArgument(request, "parent_id") {
		payload["parent_id"] = mcpsdk.ParseString(request, "parent_id", "")
	}
	if hasArgument(request, "position") {
		payload["position"] = int(mcpsdk.ParseFloat64(request, "position", 0))
	}

	if len(payload) == 0 {
		return errResult("nothing to write: pass body, append, title, parent_id or position")
	}

	// The gate this tool exists to hold.
	//
	// The API accepts a PATCH with no base_version and writes unconditionally —
	// deliberately, because the existing editor sends exactly that and predates
	// the version column. That leniency is right for a human typing in a browser
	// and wrong for an agent: it means one forgetful call silently overwrites
	// somebody else's edit, which is the accident this whole feature was built
	// after. So the requirement lives here, where the agent-facing surface is,
	// and the server keeps its compatibility.
	//
	// An append is exempt because it cannot destroy an edit it never read: two
	// appends both land. Requiring a version there would force a caller to read a
	// whole document just to add a line to the end.
	if !hasBase && !hasAppend {
		return errResult("base_version is required: an unconditional write can silently overwrite " +
			"somebody else's edit. Read the document first (get_doc, or get_doc version_only=true for " +
			"just the number) and pass the version you saw. To add to the end without reading, use " +
			"append instead — it needs no base_version.")
	}
	if hasBase {
		// Passed through even alongside append: an append normally retries through
		// a conflict, and sending a version is how a caller says "tell me instead".
		payload["base_version"] = int(mcpsdk.ParseFloat64(request, "base_version", 0))
	}

	docID, movedTo, err := s.resolveDocRef(ctx, ref, projectID)
	if err != nil {
		return errResult("%v", err)
	}

	doc, err := s.getRESTClient(ctx).UpdateDocument(ctx, docID, payload)
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusConflict {
			return conflictResult(apiErr)
		}
		return errResult("failed to update document: %v", err)
	}

	return jsonResult(withMovedTo(stripKeys(doc, docListNoiseKeys), movedTo))
}
