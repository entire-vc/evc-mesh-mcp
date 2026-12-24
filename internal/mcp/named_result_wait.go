package mcp

import (
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

var namedResultSHA = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// resultWaitBody validates only the wire shape. The API checks workspace,
// source ownership and receiver rights transactionally. Exact result bindings
// must never pass through ParseString (which coerces types) or trimming.
func resultWaitBody(request mcpsdk.CallToolRequest, taskID string) (map[string]any, string) {
	args := request.GetArguments()
	allowed := map[string]bool{
		"task_id": true, "on": true, "target_task_id": true,
		"result_name": true, "result_head_sha": true, "result_preview_ref": true, "result_publisher_id": true,
		"note": true, "session_id": true, "turn_id": true,
	}
	for key := range args {
		if !allowed[key] {
			return nil, key + " is not allowed on=result"
		}
	}
	body := map[string]any{"on": "result"}
	for _, key := range []string{"target_task_id", "result_name", "result_head_sha", "result_preview_ref", "result_publisher_id"} {
		value, ok := args[key].(string)
		if !ok || strings.TrimSpace(value) == "" {
			return nil, key + " is required and must be a non-empty string"
		}
		body[key] = value
	}
	source := body["target_task_id"].(string)
	if !namedResultUUID(source) {
		return nil, "target_task_id must be a source task UUID"
	}
	sourceHex := strings.ReplaceAll(source, "-", "")
	if strings.EqualFold(taskID, source) || (len(taskID) >= 6 && len(taskID) <= 12 && strings.HasPrefix(strings.ToLower(sourceHex), strings.ToLower(taskID))) {
		return nil, "target_task_id must differ from task_id (no self-wait)"
	}
	if !namedResultUUID(body["result_publisher_id"].(string)) {
		return nil, "result_publisher_id must be the source owner's UUID"
	}
	if utf8.RuneCountInString(body["result_name"].(string)) > 500 {
		return nil, "result_name must contain 1–500 characters"
	}
	if !namedResultSHA.MatchString(body["result_head_sha"].(string)) {
		return nil, "result_head_sha must be a full lowercase 40- or 64-hex SHA"
	}
	preview := body["result_preview_ref"].(string)
	if utf8.RuneCountInString(preview) > 2048 || !namedResultPreview(preview) {
		return nil, "result_preview_ref must be an exact https URL with a hostname or artifact:UUID, max 2048 characters"
	}
	for _, key := range []string{"note", "session_id", "turn_id"} {
		if value, exists := args[key]; exists {
			if _, ok := value.(string); !ok {
				return nil, key + " must be a string"
			}
		}
	}
	if note := strings.TrimSpace(mcpsdk.ParseString(request, "note", "")); note != "" {
		body["note"] = note
	}
	return body, ""
}

func namedResultUUID(value string) bool {
	id, err := uuid.Parse(value)
	return len(value) == 36 && err == nil && id != uuid.Nil
}

func namedResultPreview(value string) bool {
	if strings.HasPrefix(value, "artifact:") {
		return namedResultUUID(strings.TrimPrefix(value, "artifact:"))
	}
	u, err := url.Parse(value)
	return err == nil && u.Scheme == "https" && u.Hostname() != ""
}
