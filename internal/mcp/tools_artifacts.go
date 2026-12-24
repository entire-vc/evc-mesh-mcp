package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"

	mcpsdk "github.com/mark3labs/mcp-go/mcp"
)

// ============================================================================
// 13. upload_artifact
// ============================================================================

func (s *Server) handleUploadArtifact(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	session := s.getSession(ctx)
	if session == nil {
		return errResult("not authenticated: no agent session")
	}

	taskID := mcpsdk.ParseString(request, "task_id", "")
	if taskID == "" {
		return errResult("task_id is required")
	}

	// Two sources for the bytes: inline content (crosses the model's context, so
	// binaries over a few KB get corrupted) or file_path (read by this process,
	// stdio only). Exactly one.
	name := mcpsdk.ParseString(request, "name", "")
	content := mcpsdk.ParseString(request, "content", "")
	filePath := mcpsdk.ParseString(request, "file_path", "")

	var data []byte
	switch {
	case filePath != "" && content != "":
		return errResult("file_path and content are mutually exclusive: pass one of them")
	case filePath != "":
		if !s.localFiles {
			return errResult("%v", errFilePathNotLocal)
		}
		var err error
		if data, err = readArtifactFile(filePath); err != nil {
			return errResult("%v", err)
		}
		if name == "" {
			name = filepath.Base(filePath)
		}
	case content == "":
		return errResult("content or file_path is required")
	}

	if name == "" {
		return errResult("name is required")
	}

	mimeType := mcpsdk.ParseString(request, "mime_type", "")
	if mimeType == "" {
		mimeType = detectMIMEType(name)
	}

	artifactType := mcpsdk.ParseString(request, "artifact_type", "file")

	// metadata was declared on this tool and never read — the schema promised a field
	// the handler dropped. The API stores it verbatim from the "metadata" form field.
	metadataJSON := ""
	if md := mcpsdk.ParseStringMap(request, "metadata", nil); md != nil {
		raw, err := json.Marshal(md)
		if err != nil {
			return errResult("invalid metadata: %v", err)
		}
		metadataJSON = string(raw)
	}

	// Decode before anything else looks at the bytes: everything below reasons
	// about file content, not about the wire encoding it arrived in.
	var err error
	if filePath == "" {
		data, err = decodeArtifactContent(content, mcpsdk.ParseString(request, "encoding", encodingText))
		if err != nil {
			return errResult("%v", err)
		}
	}

	if err = verifyArtifactChecksum(mcpsdk.ParseString(request, "sha256", ""), data); err != nil {
		return errResult("%v", err)
	}

	// Refuse rather than store content that contradicts its declared type. The
	// bug this guards was invisible precisely because the upload succeeded.
	if err = validateArtifactMagic(mimeType, data); err != nil {
		return errResult("%v", err)
	}

	client := s.getRESTClient(ctx)
	key := client.writeKey("upload_artifact", taskID, map[string]any{
		"name": name, "artifact_type": artifactType, "mime_type": mimeType,
		"metadata": metadataJSON, "content_sha256": sha256Hex(data),
	})
	var result map[string]any
	err = s.fencedWrite(ctx, "upload_artifact", taskID, false, func(ctx context.Context) (err error) {
		result, err = client.UploadArtifactKeyed(ctx, taskID, name, artifactType, mimeType, metadataJSON, data, key)
		return err
	})
	if err != nil {
		return errResult("failed to upload artifact: %v", err)
	}
	if reused, _ := result["idempotent_reused"].(bool); reused {
		return jsonResult(result)
	}

	replayed, _ := result["idempotent_replayed"].(bool)
	return jsonResult(markReplayed(withUploadedChecksum(shapeArtifact(result), data), replayed))
}

// ============================================================================
// 14. list_artifacts
// ============================================================================

func (s *Server) handleListArtifacts(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	taskID := mcpsdk.ParseString(request, "task_id", "")
	if taskID == "" {
		return errResult("task_id is required")
	}

	result, err := s.getRESTClient(ctx).ListArtifacts(ctx, taskID)
	if err != nil {
		return errResult("failed to list artifacts: %v", err)
	}

	shapeArtifactList(result)
	return jsonResult(result)
}

// ============================================================================
// 15. get_artifact
// ============================================================================

func (s *Server) handleGetArtifact(ctx context.Context, request mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	artifactID := mcpsdk.ParseString(request, "artifact_id", "")
	if artifactID == "" {
		return errResult("artifact_id is required")
	}

	artifact, err := s.getRESTClient(ctx).GetArtifact(ctx, artifactID)
	if err != nil {
		return errResult("failed to get artifact: %v", err)
	}

	resp := map[string]any{
		"artifact": shapeArtifact(artifact),
	}

	if mcpsdk.ParseBoolean(request, "include_content", false) {
		downloadURL, err := s.getRESTClient(ctx).GetArtifactDownloadURL(ctx, artifactID)
		if err != nil {
			resp["content_error"] = fmt.Sprintf("failed to get download URL: %v", err)
		} else {
			resp["download_api_url"] = downloadURL
		}
	}

	return jsonResult(resp)
}
