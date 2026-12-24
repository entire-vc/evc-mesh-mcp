package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/google/uuid"
	mcpsdk "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

const runtimeBindingRefPattern = `^[a-zA-Z0-9][a-zA-Z0-9._:/-]{0,199}$`

var runtimeBindingRef = regexp.MustCompile(runtimeBindingRefPattern)

type runtimeBindingScope struct {
	WorkspaceID     string `json:"workspace_id"`
	ResourceOwnerID string `json:"resource_owner_workspace_id"`
	BindingRef      string `json:"binding_ref"`
}

type opsPrechangePermitRequest struct {
	TaskID     uuid.UUID `json:"task_id"`
	ReviewerID uuid.UUID `json:"reviewer_id"`
	ProfileID  string    `json:"profile_id"`
	RequestID  uuid.UUID `json:"request_id"`
}

type opsPrechangeReservationRequest struct {
	IdempotencyKey            string    `json:"idempotency_key"`
	ProfileID                 string    `json:"profile_id"`
	TaskID                    uuid.UUID `json:"task_id"`
	CheckoutGeneration        int64     `json:"checkout_generation"`
	CheckoutRequestID         uuid.UUID `json:"checkout_request_id"`
	WorkerRef                 string    `json:"worker_ref"`
	ExpectedCatalogRevision   int64     `json:"expected_catalog_revision"`
	ExpectedCatalogDigest     string    `json:"expected_catalog_digest"`
	ExpectedAdmissionRevision int64     `json:"expected_admission_revision"`
	ExpectedProfileRevision   string    `json:"expected_profile_revision"`
	ExpectedPoolSetDigest     string    `json:"expected_pool_set_digest"`
	TTLSeconds                int       `json:"ttl_seconds"`
}

func (s *Server) getRuntimeBinding(ctx context.Context, req mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	var scope runtimeBindingScope
	if err := req.BindArguments(&scope); err != nil {
		return errResult("invalid binding arguments")
	}
	return s.runtimeBindingResult(ctx, scope, http.MethodGet, "", nil)
}

func (s *Server) assignRuntimeOpsPrechange(ctx context.Context, req mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	var args struct {
		runtimeBindingScope
		opsPrechangePermitRequest
	}
	if err := req.BindArguments(&args); err != nil {
		return errResult("invalid ops-prechange assignment arguments")
	}
	return s.runtimeBindingResult(ctx, args.runtimeBindingScope, http.MethodPost, "/ops-prechange-assignments", args.opsPrechangePermitRequest)
}

func (s *Server) reserveRuntimeOpsPrechange(ctx context.Context, req mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	var args struct {
		runtimeBindingScope
		opsPrechangeReservationRequest
	}
	if err := req.BindArguments(&args); err != nil {
		return errResult("invalid ops-prechange reservation arguments")
	}
	body := struct {
		opsPrechangeReservationRequest
		OpsPrechange bool `json:"ops_prechange"`
	}{args.opsPrechangeReservationRequest, true}
	return s.runtimeBindingResult(ctx, args.runtimeBindingScope, http.MethodPost, "/reservations", body)
}

func (s *Server) runtimeBindingResult(ctx context.Context, scope runtimeBindingScope, method, suffix string, request any) (*mcpsdk.CallToolResult, error) {
	workspace, err := uuid.Parse(scope.WorkspaceID)
	if err != nil || workspace == uuid.Nil {
		return errResult("workspace_id must be a nonzero UUID")
	}
	owner, err := uuid.Parse(scope.ResourceOwnerID)
	if err != nil || owner == uuid.Nil {
		return errResult("resource_owner_workspace_id must be a nonzero UUID")
	}
	if !runtimeBindingRef.MatchString(scope.BindingRef) {
		return errResult("invalid binding_ref")
	}
	for _, segment := range strings.Split(scope.BindingRef, "/") {
		if segment == "." || segment == ".." {
			return errResult("invalid binding_ref path segment")
		}
	}
	query := url.Values{"resource_owner_workspace_id": {owner.String()}}
	path := "/api/v1/workspaces/" + workspace.String() + "/runtime/bindings/" + url.PathEscape(scope.BindingRef) + suffix + "?" + query.Encode()

	client := s.getRESTClient(ctx)
	if client == nil {
		return errResult("Mesh REST client unavailable")
	}
	resp, err := client.do(ctx, method, path, request)
	if err != nil {
		return errResult("runtime binding API request failed")
	}
	defer func() { _ = resp.Body.Close() }()

	reply := struct {
		HTTPStatus int             `json:"http_status"`
		Body       json.RawMessage `json:"body"`
		Message    string          `json:"message,omitempty"`
	}{HTTPStatus: resp.StatusCode}
	decodeErr := json.NewDecoder(resp.Body).Decode(&reply.Body)
	if decodeErr != nil {
		reply.Message = "Runtime binding API returned no JSON response"
	}
	// The API carries the specific reservation refusal in body.details, even
	// when body.error_code is generic. Keep both and preserve int64 receipts.
	result, err := jsonResult(reply)
	if result != nil && (resp.StatusCode < 200 || resp.StatusCode >= 300 || decodeErr != nil) {
		result.IsError = true
	}
	return result, err
}

func (s *Server) registerRuntimeBindingTools() {
	text := func(name, description string) mcpsdk.ToolOption {
		return mcpsdk.WithString(name, mcpsdk.Required(), mcpsdk.Description(description))
	}
	integer := func(name, description string, options ...mcpsdk.PropertyOption) mcpsdk.ToolOption {
		return mcpsdk.WithNumber(name, append([]mcpsdk.PropertyOption{
			mcpsdk.Required(), mcpsdk.Description(description),
			func(property map[string]any) { property["type"] = "integer" },
		}, options...)...)
	}
	add := func(name, description string, handler mcpserver.ToolHandlerFunc, extra ...mcpsdk.ToolOption) {
		options := []mcpsdk.ToolOption{
			mcpsdk.WithDescription(description + " Returns http_status and the API's JSON body. On refusal inspect body.error_code and body.details."),
			text("workspace_id", "UUID of the binding's receiving workspace."),
			text("resource_owner_workspace_id", "UUID of the workspace owning the runtime connection."),
			mcpsdk.WithString("binding_ref", mcpsdk.Required(), mcpsdk.Description("Reviewer binding reference as configured in the runtime catalog."), mcpsdk.Pattern(runtimeBindingRefPattern)),
		}
		tool := mcpsdk.NewTool(name, append(options, extra...)...)
		tool.InputSchema.AdditionalProperties = false
		s.addTool(tool, s.tracked(name, func(ctx context.Context, req mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
			args := req.GetArguments()
			for _, key := range tool.InputSchema.Required {
				if args[key] == nil {
					return errResult("%s is required", key)
				}
			}
			if len(args) != len(tool.InputSchema.Required) {
				return errResult("unexpected runtime binding arguments")
			}
			return handler(ctx, req)
		}))
	}

	add("get_runtime_binding", "Read a runtime binding with your current session. Check body.ops_prechange_reservation_v1 for independent ops pre-change review support and use the returned revisions for reservation.", s.getRuntimeBinding)
	add("assign_runtime_ops_prechange", "Issue an independent ops pre-change review permit as the source task assignee. Reuse the same request_id when retrying the same attempt. The API checks the source owner and reviewer binding.", s.assignRuntimeOpsPrechange,
		text("task_id", "UUID of the active source ops task."),
		text("reviewer_id", "UUID of the independent reviewer bound to the receiving workspace."),
		text("profile_id", "Admitted runtime profile for this reviewer."),
		text("request_id", "New UUID for this review attempt. Keep it when retrying."),
	)
	add("reserve_runtime_ops_prechange", "Request capacity for independent ops pre-change review as the bound reviewer using the permit's request ID and generation. Reuse the idempotency key and all arguments for a replay of the same request.", s.reserveRuntimeOpsPrechange,
		text("idempotency_key", "Reservation attempt key. Keep it when retrying the same request."),
		text("profile_id", "Runtime profile named by the permit."),
		text("task_id", "Source ops task UUID named by the permit."),
		integer("checkout_generation", "Generation returned by the permit."),
		text("checkout_request_id", "Request UUID returned by the permit."),
		text("worker_ref", "Controller-local worker slot reference."),
		integer("expected_catalog_revision", "Catalog revision returned by the binding read."),
		text("expected_catalog_digest", "Catalog digest returned by the binding read."),
		integer("expected_admission_revision", "Admission revision for the selected profile and task."),
		text("expected_profile_revision", "Revision of the admitted profile from the binding projection."),
		text("expected_pool_set_digest", "Digest of the server-derived pool set for the selected profile."),
		integer("ttl_seconds", "Seconds before an unconsumed reservation expires (10–900).", mcpsdk.Min(10), mcpsdk.Max(900)),
	)
}
