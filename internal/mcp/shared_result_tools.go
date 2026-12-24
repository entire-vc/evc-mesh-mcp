package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/google/uuid"
	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

// Transport errors, status bodies, redirect locations and decoder details are
// deliberately collapsed. None of the generic source serializers/error paths
// are reachable from these endpoints.
func (c *RESTClient) sharedJSON(ctx context.Context, method, path string, body any, key string, rule sharedRule) (map[string]any, error) {
	if c == nil || c.httpClient == nil {
		return nil, errSharedWire
	}
	var payload []byte
	if body != nil {
		var err error
		payload, err = json.Marshal(body)
		if err != nil {
			return nil, errSharedWire
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bytes.NewReader(payload))
	if err != nil || c.setAuth(req) != nil {
		return nil, errSharedWire
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set(idempotencyKeyHeader, key)
	}
	applyFenceHeaders(ctx, req)
	applyMeshToolHeader(ctx, req)
	c.applyForwardedHeaders(req)
	// Copy only the HTTP client, never RESTClient's mutex/retry state. A
	// redirect must not forward the agent credential or fetch a source URL.
	client := *c.httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, errSharedWire
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, errSharedWire
	}
	ct, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || ct != "application/json" {
		return nil, errSharedWire
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2*sharedResultMaxBytes+1))
	if err != nil {
		return nil, errSharedWire
	}
	v, err := sharedJSONValue(raw)
	if err != nil || !rule.check(v) {
		return nil, errSharedWire
	}
	return sharedMap(v), nil
}

func (s *Server) sharedCapabilityAvailable(ctx context.Context) bool {
	return s.sharedCapabilityAllows(ctx, false)
}

func (s *Server) sharedCapabilityAllows(ctx context.Context, revoke bool) bool {
	if !s.sharedResults || s.getSession(ctx) == nil {
		return false
	}
	m, err := s.getRESTClient(ctx).sharedJSON(ctx, http.MethodGet, "/api/v1/shared-result-capabilities", nil, "", sharedCapability)
	// A known disabled capability still permits owner-authorized revocation.
	// This grants no new disclosure/content access: the revoke endpoint performs
	// its normal authority, digest and epoch checks, and returns no envelope.
	return err == nil && (m["enabled"] == true || revoke)
}

type sharedTool struct {
	name, description, id string
	request               *sharedRule
	artifact, receiver    bool
}

var sharedTools = []sharedTool{
	{"stage_result_export", "Stage an immutable, scoped owner-result export with inline exact file bytes. Requires publisher source authority. Does not release the checkout.", "task_id", &sharedStage, false, false},
	{"preview_result_export", "Read the exact staged envelope and verified digests as publisher or disclosure authority before consent.", "export_id", nil, false, false},
	{"preview_result_export_content", "Read and verify exact bytes from this export's approved manifest as publisher or disclosure authority before consent. No source URL or redirect.", "export_id", nil, true, false},
	{"authorize_result_disclosure", "Authorize this exact preview for an explicit receiver and receiver task using the provisioned owner authority and consent decision. Does not release the checkout.", "export_id", &sharedConsent, false, false},
	{"publish_result_disclosure", "Activate the exact owner-authorized disclosure. Requires current publisher authority and epoch. Does not release the checkout.", "disclosure_id", &sharedGrantMutation, false, false},
	{"revoke_result_disclosure", "Revoke the exact disclosure using current issuer authority and epoch. Does not release the checkout.", "disclosure_id", &sharedGrantMutation, false, false},
	{"get_result_disclosure", "Read only the authenticated receiver's exact consented envelope projection. Requires its complete binding; no source task read.", "disclosure_id", nil, false, true},
	{"get_result_disclosure_content", "Read and verify an active disclosure's exact manifest bytes as its receiver, without a source URL or redirect.", "disclosure_id", nil, true, true},
}

func (t sharedTool) arguments() sharedRule {
	fields := map[string]sharedRule{t.id: sharedUUID}
	if t.request != nil {
		fields["request"], fields["idempotency_key"] = *t.request, sharedUUID
	}
	if t.artifact {
		fields["artifact_id"] = sharedUUID
	}
	if t.receiver {
		fields["shared_result_binding"] = sharedBindingRule
	}
	return sharedObject(fields)
}

func (s *Server) registerSharedResultTools() {
	for _, spec := range sharedTools {
		spec := spec
		raw, _ := json.Marshal(spec.arguments().schema)
		tool := mcpsdk.NewToolWithRawSchema(spec.name, spec.description, json.RawMessage(raw))
		s.addTool(tool, s.tracked(spec.name, func(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			return s.handleSharedResultTool(ctx, request, spec)
		}))
	}
}

func sharedRefusal() (*mcpsdk.CallToolResult, error) {
	return errResult("shared_result unavailable or invalid request/response")
}

func (s *Server) handleSharedResultTool(ctx context.Context, request mcpsdk.CallToolRequest, spec sharedTool) (*mcpsdk.CallToolResult, error) {
	if !s.sharedCapabilityAllows(ctx, spec.name == "revoke_result_disclosure") {
		return sharedRefusal()
	}
	var args map[string]any
	if sharedResultArguments(request, &args) != nil || !spec.arguments().check(args) {
		return sharedRefusal()
	}
	id := args[spec.id].(string)
	body := sharedMap(args["request"])
	key, _ := args["idempotency_key"].(string)
	client := s.getRESTClient(ctx)
	get := func(path string, rule sharedRule) (map[string]any, error) {
		return client.sharedJSON(ctx, http.MethodGet, path, nil, "", rule)
	}
	var result map[string]any
	var err error
	switch spec.name {
	case "stage_result_export":
		if !sharedFilesValid(body, "files") || !sharedProvenanceValid(sharedMap(body["provenance"])) {
			return sharedRefusal()
		}
		err = s.fencedWrite(ctx, spec.name, id, false, func(ctx context.Context) error {
			result, err = client.sharedJSON(ctx, http.MethodPost, "/api/v1/tasks/"+id+"/result-exports", body, key, sharedStaged)
			return err
		})
	case "preview_result_export", "preview_result_export_content":
		result, err = get("/api/v1/result-exports/"+id, sharedPreview)
		if err != nil || !sharedPreviewValid(result) || sharedMap(result["envelope"])["export_id"] != id {
			return sharedRefusal()
		}
		if spec.artifact {
			result, err = s.sharedContentFor(ctx, result, "/api/v1/result-exports/"+id+"/preview-content/", args["artifact_id"].(string))
		}
	case "authorize_result_disclosure", "publish_result_disclosure", "revoke_result_disclosure":
		path, state := "/api/v1/result-exports/"+id+"/disclosures", "authorized"
		if spec.name == "publish_result_disclosure" {
			path, state = "/api/v1/result-disclosures/"+id+"/activate", "active"
		}
		if spec.name == "revoke_result_disclosure" {
			path, state = "/api/v1/result-disclosures/"+id+"/revoke", "revoked"
		}
		result, err = client.sharedJSON(ctx, http.MethodPost, path, body, key, sharedDisclosure)
		if err != nil || !sharedDisclosureValid(result) || result[spec.id] != id || result["state"] != state || result["envelope_sha256"] != body["envelope_sha256"] || result["scope_sha256"] != body["scope_sha256"] {
			return sharedRefusal()
		}
		if spec.name == "authorize_result_disclosure" {
			for _, field := range []string{"receiver_id", "receiver_task_id", "expected_receiver_generation"} {
				if result[field] != body[field] {
					return sharedRefusal()
				}
			}
		} else {
			epoch, expected := sharedNumber(result["authorization_epoch"]), sharedNumber(body["expected_authorization_epoch"])
			if (state == "active" && epoch != expected) || (state == "revoked" && epoch <= expected) {
				return sharedRefusal()
			}
		}
	case "get_result_disclosure", "get_result_disclosure_content":
		binding := sharedMap(args["shared_result_binding"])
		if binding["receiver_id"] != s.getSession(ctx).AgentID.String() {
			return sharedRefusal()
		}
		result, err = get("/api/v1/result-disclosures/"+id, sharedDisclosure)
		if err != nil || !sharedDisclosureValid(result) || result["disclosure_id"] != id || result["receiver_id"] != binding["receiver_id"] || result["state"] == "revoked" || !sharedDisclosureBinds(result, binding) {
			return sharedRefusal()
		}
		if spec.artifact {
			if result["state"] != "active" {
				return sharedRefusal()
			}
			result, err = s.sharedContentFor(ctx, result, "/api/v1/result-disclosures/"+id+"/content/", args["artifact_id"].(string))
		}
	default:
		return sharedRefusal()
	}
	if err != nil {
		return sharedRefusal()
	}
	// Already closed, cross-validated data only; no generic API/source result.
	return mcpsdk.NewToolResultText(string(appendSharedJSON(nil, result))), nil
}

func sharedDisclosureBinds(d, b map[string]any) bool {
	e := sharedMap(d["envelope"])
	for _, field := range []string{"source_task_id", "export_id", "result_name", "result_revision", "head_sha", "preview_ref", "publisher_id"} {
		if b[field] != e[field] {
			return false
		}
	}
	return b["scope_sha256"] == d["scope_sha256"] && b["envelope_sha256"] == d["envelope_sha256"]
}

func (s *Server) sharedContentFor(ctx context.Context, preview map[string]any, path, artifactID string) (map[string]any, error) {
	var artifact map[string]any
	for _, v := range sharedMap(preview["envelope"])["manifest"].([]any) {
		a := sharedMap(v)
		if a["export_artifact_id"] == artifactID {
			artifact = a
			break
		}
	}
	if artifact == nil {
		return nil, errSharedWire
	}
	content, err := s.getRESTClient(ctx).sharedJSON(ctx, http.MethodGet, path+artifactID, nil, "", sharedContent)
	if err != nil || !sharedContentValid(content, artifact) {
		return nil, errSharedWire
	}
	return content, nil
}

func (s *Server) handleSharedResultWait(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	if !s.sharedCapabilityAvailable(ctx) {
		return sharedRefusal()
	}
	receiver := s.getSession(ctx).AgentID.String()
	taskID, body, err := sharedResultWaitBody(request, receiver)
	if err != nil {
		return sharedRefusal()
	}
	// The exact session/binding supply a durable UUID, independent of the
	// float-based SDK argument decoding and process-local key books.
	key := sharedWaitIdempotency(taskID, receiver, body)
	var result map[string]any
	err = s.fencedWrite(ctx, "wait_for", taskID, false, func(ctx context.Context) error {
		result, err = s.getRESTClient(ctx).sharedJSON(ctx, http.MethodPost, "/api/v1/tasks/"+taskID+"/wait", body, key, sharedAcceptedWait)
		return err
	})
	if err != nil || !sharedAcceptedValid(result, taskID, receiver, body) {
		return sharedRefusal()
	}
	s.checkouts.Delete(taskID)
	// The API's ordinary outcome note is outside the consented envelope. It
	// can contain generated source summaries; never forward it to a receiver.
	delete(sharedMap(result["outcome"]), "note")
	return mcpsdk.NewToolResultText(string(appendSharedJSON(nil, result))), nil
}

func sharedWaitIdempotency(taskID, receiver string, body map[string]any) string {
	raw, _ := json.Marshal(body)
	canonical, _ := canonicalSharedJSON(raw)
	return uuid.NewSHA1(uuid.NameSpaceOID, append([]byte("mesh.shared_result.wait.v1\x00"+taskID+"\x00"+receiver+"\x00"), canonical...)).String()
}

// Keep negotiation bounded during startup. Missing/old API is disabled and
// never inferred from the presence of v12 result tools.
func (s *Server) negotiateSharedResults() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return s.sharedCapabilityAvailable(ctx)
}
