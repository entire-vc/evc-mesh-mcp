package mcp

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func resultWaitArgs() map[string]any {
	return map[string]any{
		"task_id": uuid.NewString(), "on": "result", "target_task_id": uuid.NewString(),
		"result_name": " Review decision — exact name ", "result_head_sha": strings.Repeat("a1", 20),
		"result_preview_ref":  "https://preview.example.com/review?q=A%2Fb#section",
		"result_publisher_id": uuid.NewString(), "session_id": "receiver-session", "turn_id": "turn-2",
		"note": "Wait for this decision while its source stays open",
	}
}

// These extend the existing HTTP transport contract fixture. They check the
// real MCP handler/client's bytes and refusal handling, not API storage or ACLs.
func TestWaitForResult_SendsExactBindingAndPreservesReceipt(t *testing.T) {
	for _, preview := range []string{"https://preview.example.com/review?q=A%2Fb#section", "artifact:" + uuid.NewString()} {
		for _, sha := range []string{strings.Repeat("a1", 20), strings.Repeat("b2", 32)} {
			args := resultWaitArgs()
			args["result_preview_ref"], args["result_head_sha"] = preview, sha
			body := maps.Clone(args)
			delete(body, "task_id")
			wait := maps.Clone(body)
			delete(wait, "on")
			wait["kind"], wait["id"] = "result", uuid.NewString()
			payload := map[string]any{"released": true, "wait": wait}
			server, calls := turnOutcomeServer(t, http.StatusOK, payload)
			server.checkouts.Store(args["task_id"], "token")
			res := callOutcome(server.handleWaitFor, args)
			if res.IsError || len(*calls) != 1 {
				t.Fatalf("result wait: %s; requests: %v", resultText(t, res), *calls)
			}
			if got := (*calls)[0]; got.route != "POST /api/v1/tasks/"+args["task_id"].(string)+"/wait" || !reflect.DeepEqual(got.body, body) {
				t.Fatalf("binding changed: %+v; want %+v", got, body)
			}
			var receipt map[string]any
			if err := json.Unmarshal([]byte(resultText(t, res)), &receipt); err != nil || !reflect.DeepEqual(receipt, payload) {
				t.Fatalf("receipt changed: %v, %v", receipt, err)
			}
			if _, ok := server.checkouts.Load(args["task_id"]); ok {
				t.Fatal("accepted released receipt must clear the cached checkout")
			}
		}
	}
}

func TestWaitForResult_RefusesMalformedBindingBeforeRequest(t *testing.T) {
	bad := map[string][]any{
		"target_task_id":      {nil, "", "bad", uuid.Nil.String()},
		"result_name":         {nil, "", " \t", 42, strings.Repeat("я", 501)},
		"result_head_sha":     {nil, "", strings.Repeat("a", 39), strings.Repeat("b", 41), strings.Repeat("C", 40), strings.Repeat("g", 64), " " + strings.Repeat("a", 40)},
		"result_preview_ref":  {nil, "", "http://preview.example.com", "https:///missing-host", "https://", "artifact:bad", "artifact:" + uuid.Nil.String(), " https://preview.example.com", "https://preview.example.com/" + strings.Repeat("x", 2048)},
		"result_publisher_id": {nil, "", "bad", uuid.Nil.String(), 42},
	}
	for key, values := range bad {
		for _, value := range values {
			args := resultWaitArgs()
			args[key] = value
			assertResultWaitRefused(t, args, key)
		}
		args := resultWaitArgs()
		delete(args, key)
		assertResultWaitRefused(t, args, key)
	}
	args := resultWaitArgs()
	args["target_task_id"] = args["task_id"]
	assertResultWaitRefused(t, args, "target_task_id")
	args["task_id"] = strings.ReplaceAll(args["target_task_id"].(string), "-", "")[:8]
	assertResultWaitRefused(t, args, "target_task_id")
}

func assertResultWaitRefused(t *testing.T, args map[string]any, field string) {
	t.Helper()
	server, calls := turnOutcomeServer(t, http.StatusOK, map[string]any{"released": true})
	server.checkouts.Store(args["task_id"], "token")
	res := callOutcome(server.handleWaitFor, args)
	if !res.IsError || !strings.Contains(resultText(t, res), field) || len(*calls) != 0 {
		t.Fatalf("%s must be refused without a request: %s; requests: %v", field, resultText(t, res), *calls)
	}
	if _, ok := server.checkouts.Load(args["task_id"]); !ok {
		t.Fatal("local refusal must preserve the checkout")
	}
}

func TestWaitForResult_RefusesStrayArgumentsIncludingExplicitDefaults(t *testing.T) {
	for _, key := range []string{"target_condition", "criterion", "vcs_link_id", "provider", "project_path", "mr_iid", "pipeline_id", "required_jobs", "until", "after_sha", "after_pipeline_id", "after_status", "registration", "registration_ref", "until_at", "event_ref", "source", "why", "result_typo"} {
		for _, value := range []any{nil, "", false, 0, []any{}} {
			args := resultWaitArgs()
			args[key] = value
			assertResultWaitRefused(t, args, key)
		}
	}
	for _, on := range []string{"card", "mr", "pipeline", "time", "merge", "registered", "manual"} {
		for _, key := range []string{"result_name", "result_head_sha", "result_preview_ref", "result_publisher_id", "result_typo"} {
			for _, value := range []any{nil, "", 42} {
				assertResultWaitRefused(t, map[string]any{"task_id": uuid.NewString(), "on": on, key: value}, key)
			}
		}
	}
}

func TestWaitForResult_NameAndPreviewBounds(t *testing.T) {
	args := resultWaitArgs()
	args["result_name"] = strings.Repeat("я", 500)
	args["result_preview_ref"] = "https://preview.example.com/" + strings.Repeat("x", 2048-len("https://preview.example.com/"))
	server, calls := turnOutcomeServer(t, http.StatusOK, map[string]any{"released": true})
	res := callOutcome(server.handleWaitFor, args)
	if res.IsError || len(*calls) != 1 {
		t.Fatalf("boundary values refused: %s", resultText(t, res))
	}
}

func TestWaitForResult_OldAPIRefusalNeverFallsBack(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity, http.StatusNotImplemented} {
		server, calls := turnOutcomeServer(t, status, map[string]any{"error_code": "invalid_target", "error": "on must be card, mr, pipeline, time", "details": "result observer not installed"})
		args := resultWaitArgs()
		server.checkouts.Store(args["task_id"], "token")
		res := callOutcome(server.handleWaitFor, args)
		if !res.IsError || len(*calls) != 1 || (*calls)[0].body["on"] != "result" {
			t.Fatalf("refusal was retried or converted: %s, %v", resultText(t, res), *calls)
		}
		for _, want := range []string{fmt.Sprintf("wait_for refused: %d invalid_target:", status), "on must be card", "result observer not installed"} {
			if !strings.Contains(resultText(t, res), want) {
				t.Errorf("missing refusal %q: %s", want, resultText(t, res))
			}
		}
		if _, ok := server.checkouts.Load(args["task_id"]); !ok {
			t.Fatal("API refusal released cached checkout")
		}
	}
}

func TestWaitForResult_SchemaAndHelp(t *testing.T) {
	tool := coreTool(t, "wait_for")
	for _, key := range []string{"target_task_id", "result_name", "result_head_sha", "result_preview_ref", "result_publisher_id"} {
		prop, ok := tool.InputSchema.Properties[key].(map[string]any)
		if !ok || prop["type"] != "string" || !strings.Contains(prop["description"].(string), "on=result") {
			t.Errorf("missing result property/help %s: %v", key, prop)
		}
		if isRequired(tool, key) {
			t.Errorf("%s must be required only for on=result", key)
		}
	}
	for _, want := range []string{"on=result", "no blocks", "approved", "rejected", "upload_artifact"} {
		if !strings.Contains(tool.Description, want) {
			t.Errorf("missing help %q", want)
		}
	}
	// Assert the schema clients actually receive, including string constraints.
	raw, err := json.Marshal(tool)
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		InputSchema struct {
			Properties map[string]struct {
				Enum      []string `json:"enum"`
				MinLength int      `json:"minLength"`
				MaxLength int      `json:"maxLength"`
				Pattern   string   `json:"pattern"`
			} `json:"properties"`
		} `json:"inputSchema"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	props := schema.InputSchema.Properties
	if !strings.Contains(strings.Join(props["on"].Enum, ","), "result") || props["result_name"].MinLength != 1 || props["result_name"].MaxLength != 500 || props["result_preview_ref"].MaxLength != 2048 || props["result_head_sha"].Pattern == "" {
		t.Fatalf("result constraints missing from serialized schema: %s", raw)
	}
}

func TestUploadArtifact_NamedResultEnvelopeUsesExistingTransport(t *testing.T) {
	for _, outcome := range []string{"approved", "rejected"} {
		envelope := map[string]any{"mesh_named_result": map[string]any{
			"version": float64(1), "outcome": outcome, "head_sha": strings.Repeat("a1", 20),
			"preview_ref": "https://preview.example.com/review?q=A%2Fb#section", "source_url": "https://evidence.example.com/decision",
		}}
		got := captureUpload(t, map[string]any{"task_id": uuid.NewString(), "name": "review decision", "artifact_type": "data", "content": "decision evidence", "metadata": envelope})
		var decoded map[string]any
		if err := json.Unmarshal([]byte(got.fields["metadata"]), &decoded); err != nil || !reflect.DeepEqual(decoded, envelope) {
			t.Fatalf("reserved envelope changed: %v, %v", decoded, err)
		}
		if got.fields["name"] != "review decision" || got.fields["artifact_type"] != "data" {
			t.Fatalf("result identity changed: %v", got.fields)
		}
		if _, present := got.fields["uploaded_by"]; present {
			t.Fatal("publisher must come from authentication")
		}
	}
}
