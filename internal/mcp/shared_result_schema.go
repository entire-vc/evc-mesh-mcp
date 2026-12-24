package mcp

import (
	"encoding/base64"
	"encoding/json"
	"mime"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// One closed schema drives validation and tool discovery. The JSON parser runs
// first, preserving int64 and rejecting duplicate keys and lossy Unicode.
type sharedRule struct {
	schema map[string]any
	check  func(any) bool
}

func sharedString(test func(string) bool) sharedRule {
	return sharedRule{map[string]any{"type": "string"}, func(v any) bool { s, ok := v.(string); return ok && test(s) }}
}
func sharedText(max int) sharedRule {
	r := sharedString(func(s string) bool { return strings.TrimSpace(s) != "" && utf8.RuneCountInString(s) <= max })
	r.schema["minLength"], r.schema["maxLength"] = 1, max
	return r
}
func sharedEnum(values ...string) sharedRule {
	r := sharedString(func(s string) bool {
		for _, v := range values {
			if s == v {
				return true
			}
		}
		return false
	})
	r.schema["enum"] = values
	return r
}
func sharedInt(min, max int64) sharedRule {
	return sharedRule{map[string]any{"type": "integer", "minimum": min, "maximum": max}, func(v any) bool {
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		i, err := n.Int64()
		return err == nil && i >= min && i <= max
	}}
}
func sharedArray(item sharedRule, max int) sharedRule {
	return sharedRule{map[string]any{"type": "array", "items": item.schema, "maxItems": max}, func(v any) bool {
		a, ok := v.([]any)
		if !ok || len(a) > max {
			return false
		}
		for _, e := range a {
			if !item.check(e) {
				return false
			}
		}
		return true
	}}
}
func sharedObject(fields map[string]sharedRule, optional ...string) sharedRule {
	opts := map[string]bool{}
	for _, key := range optional {
		opts[key] = true
	}
	props := map[string]any{}
	required := []string{}
	for key, rule := range fields {
		props[key] = rule.schema
		if !opts[key] {
			required = append(required, key)
		}
	}
	sort.Strings(required)
	return sharedRule{map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}, func(v any) bool {
		m, ok := v.(map[string]any)
		if !ok {
			return false
		}
		for key, value := range m {
			rule, exists := fields[key]
			if !exists || !rule.check(value) {
				return false
			}
		}
		for key := range fields {
			if _, exists := m[key]; !exists && !opts[key] {
				return false
			}
		}
		return true
	}}
}

const sharedMaxInt = int64(1<<63 - 1)

var (
	sharedVersion    = sharedInt(1, 1)
	sharedPositive   = sharedInt(1, sharedMaxInt)
	sharedUUID       = sharedString(namedResultUUID)
	sharedSHA        = sharedString(namedResultSHA.MatchString)
	sharedDigestRule = sharedString(sharedDigest)
	sharedPreviewRef = sharedString(func(s string) bool { return len(s) <= 2048 && namedResultPreview(s) })
	sharedOutcome    = sharedEnum("approved", "rejected")
	sharedName       = sharedString(func(s string) bool {
		if strings.TrimSpace(s) == "" || s == "." || s == ".." || utf8.RuneCountInString(s) > 255 || strings.ContainsAny(s, "/\\") {
			return false
		}
		for _, c := range s {
			if unicode.IsControl(c) {
				return false
			}
		}
		return true
	})
	sharedMedia = sharedString(func(s string) bool {
		mediaType, params, err := mime.ParseMediaType(s)
		if err != nil || mediaType != s || strings.Count(mediaType, "/") != 1 || len(params) != 0 {
			return false
		}
		if s == "" || len(s) > 255 {
			return false
		}
		for _, c := range s {
			if c < 32 || c > 126 {
				return false
			}
		}
		return true
	})
	sharedBase64 = sharedString(func(s string) bool {
		b, err := base64.StdEncoding.Strict().DecodeString(s)
		return err == nil && len(b) <= sharedResultMaxBytes && base64.StdEncoding.EncodeToString(b) == s
	})
	sharedScope      = sharedObject(map[string]sharedRule{"version": sharedVersion, "purpose": sharedEnum("owner_result"), "allowed_files": sharedArray(sharedName, sharedResultMaxFiles)})
	sharedProvenance = sharedObject(map[string]sharedRule{"version": sharedVersion, "records": sharedArray(sharedObject(map[string]sharedRule{
		"kind": sharedEnum("contract", "implementation", "review", "owner_decision", "installation"), "record_id": sharedUUID, "outcome": sharedOutcome, "head_sha": sharedSHA,
	}, "head_sha"), 32)})
	sharedFile     = sharedObject(map[string]sharedRule{"safe_name": sharedName, "media_type": sharedMedia, "content_base64": sharedBase64})
	sharedArtifact = sharedObject(map[string]sharedRule{"export_artifact_id": sharedUUID, "safe_name": sharedName, "media_type": sharedMedia, "size": sharedInt(0, sharedResultMaxBytes), "content_sha256": sharedDigestRule})
	sharedStage    = sharedObject(map[string]sharedRule{
		"version": sharedVersion, "result_name": sharedText(500), "result_revision": sharedPositive, "head_sha": sharedSHA, "preview_ref": sharedPreviewRef,
		"scope": sharedScope, "outcome": sharedOutcome, "provenance": sharedProvenance, "files": sharedArray(sharedFile, sharedResultMaxFiles),
	})
	sharedEnvelope = sharedObject(map[string]sharedRule{
		"version": sharedVersion, "export_id": sharedUUID, "source_task_id": sharedUUID, "source_project_id": sharedUUID, "workspace_id": sharedUUID, "publisher_id": sharedUUID,
		"source_assignee_generation": sharedPositive, "result_name": sharedText(500), "result_revision": sharedPositive, "head_sha": sharedSHA, "preview_ref": sharedPreviewRef,
		"scope": sharedScope, "outcome": sharedOutcome, "provenance": sharedProvenance, "manifest": sharedArray(sharedArtifact, sharedResultMaxFiles),
	})
	sharedStaged  = sharedObject(map[string]sharedRule{"version": sharedVersion, "export_id": sharedUUID, "envelope_sha256": sharedDigestRule, "scope_sha256": sharedDigestRule})
	sharedPreview = sharedObject(map[string]sharedRule{"version": sharedVersion, "envelope_sha256": sharedDigestRule, "scope_sha256": sharedDigestRule, "envelope": sharedEnvelope})
	sharedContent = sharedObject(map[string]sharedRule{"version": sharedVersion, "artifact_id": sharedUUID, "content_base64": sharedBase64, "sha256": sharedDigestRule, "size_bytes": sharedInt(0, sharedResultMaxBytes)})
	sharedConsent = sharedObject(map[string]sharedRule{
		"version": sharedVersion, "envelope_sha256": sharedDigestRule, "scope_sha256": sharedDigestRule, "receiver_id": sharedUUID, "receiver_task_id": sharedUUID,
		"expected_receiver_generation": sharedPositive, "owner_decision_id": sharedUUID, "supersedes_grant_id": sharedUUID,
	}, "supersedes_grant_id")
	sharedGrantMutation = sharedObject(map[string]sharedRule{"version": sharedVersion, "envelope_sha256": sharedDigestRule, "scope_sha256": sharedDigestRule, "expected_authorization_epoch": sharedPositive})
	sharedDisclosure    = sharedObject(map[string]sharedRule{
		"version": sharedVersion, "envelope_sha256": sharedDigestRule, "scope_sha256": sharedDigestRule, "receiver_id": sharedUUID, "receiver_task_id": sharedUUID, "expected_receiver_generation": sharedPositive,
		"disclosure_id": sharedUUID, "export_id": sharedUUID, "state": sharedEnum("authorized", "active", "revoked"), "authorization_epoch": sharedPositive,
		"authority_generation": sharedPositive, "owner_consent_receipt_id": sharedUUID, "envelope": sharedEnvelope,
	}, "envelope")
	sharedCapability = sharedObject(map[string]sharedRule{
		"version": sharedVersion, "capability": sharedEnum("shared_result"), "enabled": {map[string]any{"type": "boolean"}, func(v any) bool { _, ok := v.(bool); return ok }},
		"canonicalization": sharedEnum("mesh_shared_result_v1"), "max_content_bytes": sharedInt(sharedResultMaxBytes, sharedResultMaxBytes), "max_files": sharedInt(sharedResultMaxFiles, sharedResultMaxFiles),
	})
)

func sharedMap(v any) map[string]any { m, _ := v.(map[string]any); return m }
func sharedNumber(v any) int64       { n, _ := v.(json.Number); i, _ := n.Int64(); return i }
func sharedValueDigest(v any) string { return sharedHash(appendSharedJSON(nil, v)) }

// Cross-field checks bind the whole envelope and the exact sorted manifest;
// schema-valid siblings and unrelated bytes cannot be substituted.
func sharedEnvelopeValid(m map[string]any) bool {
	if !sharedEnvelope.check(m) {
		return false
	}
	return sharedProvenanceValid(sharedMap(m["provenance"])) && sharedFilesValid(m, "manifest")
}
func sharedProvenanceValid(m map[string]any) bool {
	seen := map[string]bool{}
	for _, value := range m["records"].([]any) {
		id := sharedMap(value)["record_id"].(string)
		if seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}
func sharedFilesValid(m map[string]any, key string) bool {
	allowed := sharedMap(m["scope"])["allowed_files"].([]any)
	names := map[string]bool{}
	for _, n := range allowed {
		s := n.(string)
		if names[s] {
			return false
		}
		names[s] = true
	}
	files := m[key].([]any)
	if len(names) != len(files) {
		return false
	}
	var total int64
	lastID := ""
	for _, f := range files {
		file := sharedMap(f)
		name := file["safe_name"].(string)
		if !names[name] {
			return false
		}
		delete(names, name)
		if key == "manifest" {
			id := file["export_artifact_id"].(string)
			if id <= lastID {
				return false
			}
			lastID = id
			total += sharedNumber(file["size"])
		} else {
			data, _ := base64.StdEncoding.Strict().DecodeString(file["content_base64"].(string))
			total += int64(len(data))
		}
	}
	return total <= sharedResultMaxBytes
}
func sharedPreviewValid(m map[string]any) bool {
	e := sharedMap(m["envelope"])
	return sharedEnvelopeValid(e) && sharedValueDigest(e) == m["envelope_sha256"] && sharedValueDigest(e["scope"]) == m["scope_sha256"]
}
func sharedDisclosureValid(m map[string]any) bool {
	if !sharedDisclosure.check(m) {
		return false
	}
	if m["state"] == "revoked" {
		_, present := m["envelope"]
		return !present
	}
	return sharedPreviewValid(m) && sharedMap(m["envelope"])["export_id"] == m["export_id"] && sharedMap(m["envelope"])["source_task_id"] != m["receiver_task_id"]
}
func sharedContentValid(m, artifact map[string]any) bool {
	if !sharedContent.check(m) || artifact == nil {
		return false
	}
	b, _ := base64.StdEncoding.Strict().DecodeString(m["content_base64"].(string))
	return m["artifact_id"] == artifact["export_artifact_id"] && m["sha256"] == artifact["content_sha256"] && m["size_bytes"] == artifact["size"] && sharedNumber(m["size_bytes"]) == int64(len(b)) && sharedHash(b) == m["sha256"]
}
