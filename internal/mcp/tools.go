// Package-shared helpers for MCP tool handlers.
package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

const maxRunnerStateBytes int64 = 64 << 10

// readRunnerContext reads the per-session side-channel file written by the
// runner on each task feed. The path comes from the MESH_RUNNER_STATE_FILE env
// var set when the session is (re)launched. Returns empty strings on any error,
// non-regular file (symlink/FIFO/device/directory), or oversized payload.
func readRunnerContext() (taskID, threadID string) {
	path := strings.TrimSpace(os.Getenv(runnerStateFileEnv))
	if path == "" {
		return
	}
	f, err := openRegularNoFollow(filepath.Clean(path), maxRunnerStateBytes)
	if err != nil {
		return
	}
	defer f.Close()

	data, err := io.ReadAll(io.LimitReader(f, maxRunnerStateBytes+1))
	if err != nil || int64(len(data)) > maxRunnerStateBytes {
		return
	}
	var ctx struct {
		TaskID   string `json:"task_id"`
		ThreadID string `json:"thread_id"`
	}
	if json.Unmarshal(data, &ctx) != nil {
		return
	}
	return strings.TrimSpace(ctx.TaskID), strings.TrimSpace(ctx.ThreadID)
}

// validAgentTypes mirrors the agent_type enum on the Mesh API. The API is the
// authority; this list only lets a bad value fail before any request is sent
// (update_agent_profile makes up to two writes, a late failure would leave the
// first one applied).
var validAgentTypes = map[string]bool{
	"claude_code": true, "openclaw": true, "cline": true, "aider": true, "custom": true,
	"hermes": true, "codex": true, "cursor": true, "copilot": true, "gemini_cli": true,
}

// agentModelMaxLen mirrors the API limit on the self-reported model string.
// Like the API it is a byte limit (model ids are ASCII); keep the two in step.
const agentModelMaxLen = 128

// parseHarnessModel reads the optional agent_type / model self-report params.
// A supplied agent_type must be a valid enum value (blank included: the
// harness cannot be reset). A blank model is passed through
// as "" (the API clears it back to "not reported").
//
// The model limit is checked AFTER TrimSpace, mirroring the API's
// normalizeAgentModel (evc-mesh agent_handler.go): the value sent is the
// trimmed one, so nothing over the limit ever leaves this client, and raw
// input that trims to size is accepted here exactly as the API accepts it
// over REST. Checking the raw length first would reject values the API
// itself stores — keep this order in sync with the API instead.
func parseHarnessModel(request mcpsdk.CallToolRequest) (fields map[string]any, err error) {
	args := request.GetArguments()
	fields = map[string]any{}
	if _, ok := args["agent_type"]; ok {
		at := strings.TrimSpace(mcpsdk.ParseString(request, "agent_type", ""))
		if !validAgentTypes[at] {
			return nil, fmt.Errorf("invalid agent_type %q", at)
		}
		fields["agent_type"] = at
	}
	if _, ok := args["model"]; ok {
		m := strings.TrimSpace(mcpsdk.ParseString(request, "model", ""))
		if len(m) > agentModelMaxLen {
			return nil, fmt.Errorf("model must be <=%d chars", agentModelMaxLen)
		}
		fields["model"] = m
	}
	return fields, nil
}

func isEmptyJSONValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case string:
		return x == ""
	case bool:
		return !x
	case float64:
		return x == 0
	case map[string]any:
		return len(x) == 0
	case []any:
		return len(x) == 0
	}
	return false
}

// firstLineTruncated returns the first line of s, truncated to at most maxChars
// runes.
func firstLineTruncated(s string, maxChars int) string {
	if nl := strings.IndexByte(s, '\n'); nl >= 0 {
		s = s[:nl]
	}
	r := []rune(s)
	if len(r) > maxChars {
		return string(r[:maxChars])
	}
	return s
}

// markPartialFailure records a failed optional part of a composite read instead
// of discarding the parts that did succeed. Only a throttled (429) part is
// treated this way: it is transient and retriable, and the caller can re-read
// just that part. Any other failure keeps the old behaviour (the call errors).
// The response is flagged incomplete so a missing part is never mistaken for an
// empty one.
func markPartialFailure(resp map[string]any, part string, err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Retry == nil {
		return false
	}
	failed, _ := resp["incomplete_parts"].([]string)
	resp["incomplete_parts"] = append(failed, part)
	resp["incomplete"] = true
	info := map[string]any{
		"error":     "rate_limited",
		"retriable": true,
		"message":   apiErr.Error(),
	}
	if apiErr.Retry.RetryAfterValid {
		info["retry_after_seconds"] = int(apiErr.Retry.RetryAfter.Round(time.Second).Seconds())
		info["retry_at"] = apiErr.Retry.RetryAt.Format(time.RFC3339)
	}
	errs, _ := resp["part_errors"].(map[string]any)
	if errs == nil {
		errs = map[string]any{}
		resp["part_errors"] = errs
	}
	errs[part] = info
	resp["incomplete_note"] = "some requested parts were rate-limited and are missing from this response (see part_errors); re-request get_task for them — the parts present are complete"
	return true
}
